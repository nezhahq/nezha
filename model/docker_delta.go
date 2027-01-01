package model

import (
	"strconv"
	"sync/atomic"
	"time"

	pb "github.com/nezhahq/nezha/proto"
	"google.golang.org/protobuf/proto"
)

// The client cache key must not repeat across streams or process restarts.
var dockerEpoch = strconv.FormatInt(time.Now().UnixNano(), 36)
var dockerVersion atomic.Uint64

func nextDockerVersion() string {
	return dockerEpoch + "-" + strconv.FormatUint(dockerVersion.Add(1), 36)
}

// Build a new candidate first. Deletions must name a current ID, and an ID
// cannot be mutated twice. Validate the entire list before publishing it.
func applyDocker(p *pb.DockerReport, old []DockerContainer) []DockerContainer {
	upserts, ok := expandDockerRows(p.Rows)
	if !ok {
		return nil
	}
	if p.Full {
		if len(p.Removed)+len(p.Edits) > 0 {
			return nil
		}
		return validateRows(upserts)
	}
	if old == nil || len(p.Edits) > 512 || len(p.Removed) > 512 {
		return nil
	}
	rows := make(map[string]DockerContainer, len(old))
	seen := map[string]bool{}
	for _, r := range old {
		rows[r.ID] = r
	}
	for _, id := range p.Removed {
		if _, ok := rows[id]; !ok {
			return nil
		}
		delete(rows, id)
		seen[id] = true
	}
	for _, e := range p.Edits {
		id := e.Id
		r, ok := rows[id]
		if !ok || seen[id] {
			return nil
		}
		if e.Started != nil {
			r.Started = *e.Started
		}
		r.Name, r.State, r.Health = e.Name, e.State, e.Health
		rows[id] = r
		seen[id] = true
	}
	for _, r := range upserts {
		if seen[r.ID] {
			return nil
		}
		seen[r.ID] = true
		rows[r.ID] = r
	}
	if len(rows) > 512 {
		return nil
	}
	out := make([]DockerContainer, 0, len(rows))
	for _, r := range rows {
		out = append(out, r)
	}
	return validateRows(out)
}

// ReceiveDocker runs on the sole RequestTask receiver. Return true to ask
// for a full checkpoint on a gap. A successful checkpoint can skip a gap;
// stale messages never rewind the stream.
func (s *Server) ReceiveDocker(stream pb.NezhaService_RequestTaskServer, r *pb.TaskResult, now time.Time) bool {
	h := s.taskStream.Load()
	if h == nil || h.s != stream {
		return false
	}
	prev := h.docker.Load()
	if prev == nil || prev.owner != s.GetUserID() {
		return false
	}
	next := *prev
	if r.Type == TaskTypeKeepalive {
		if !next.heartbeat(r.Payload, now) {
			return false
		}
	} else {
		if r.Id <= prev.seq {
			return false
		}
		if now.Sub(prev.lastFrame) < 200*time.Millisecond {
			// A skipped new sequence may contain recovery. Do not keep alerting
			// on the previous snapshot while waiting for the next heartbeat.
			next.outOfSync(r.Id)
		} else {
			next.lastFrame = now
			next.receive(r, now)
		}
	}
	next.lastAttempt = now
	wait := 5 * time.Second
	retryClock := next.clockLoss && next.Status == "ready"
	if retryClock {
		wait = max(wait, next.clockDelay)
	}
	ask := (next.desynced || retryClock) && now.Sub(next.lastRequest) >= wait
	if ask {
		next.lastRequest = now
		if retryClock {
			next.clockDelay = min(2*wait, 5*time.Minute)
		}
	}
	h.docker.Store(&next)
	return ask
}

// A new checkpoint may arrive before the next alert evaluation.
func (s *dockerSnapshot) loseEvents() {
	if s.EventEpoch != 0 {
		s.EventLoss++
		s.EventEpoch = 0
	}
}

func (s *dockerSnapshot) receive(r *pb.TaskResult, now time.Time) {
	priorStatus, wasDown := s.Status, s.EngineDown
	s.Status = "error"
	s.EngineDown = false
	s.scanLate = false
	consecutive := r.Id == s.seq+1 && !s.desynced
	s.desynced = true
	defer func() {
		if wasDown != s.EngineDown {
			s.EngineRevision = r.Id
		}
		if s.desynced {
			s.loseEvents()
		}
	}()
	var p pb.DockerReport
	if len(r.Payload) > 512<<10 || r.Data != "" || proto.Unmarshal(r.Payload, &p) != nil {
		return
	}
	// A failure is self-contained. It cannot supply a baseline for deltas.
	if !r.Successful && !p.Full && len(p.Rows)+len(p.Edits)+len(p.Removed) == 0 && (p.Failure == "engine" || p.Failure == "limit" || p.Failure == "") {
		s.seq = r.Id
		s.desynced = false
		s.EngineDown = p.Failure == "engine"
		if p.Failure == "limit" {
			s.Status = "limit"
		}
		s.loseEvents()
		return
	}
	if !r.Successful || p.Failure != "" || len(r.Payload) == 0 || !p.Full && (!consecutive || priorStatus != "ready") {
		return
	}
	rows := applyDocker(&p, s.Containers)
	if rows == nil {
		return
	}
	if p.Full {
		if !consecutive {
			s.loseEvents()
		}
		s.EventEpoch = p.Epoch
	}
	// Bound agent clock error.
	trusted := p.Sampled >= now.Unix()-10 && p.Sampled <= now.Unix()+10
	if trusted && p.Full {
		s.clockDelay = 0
		s.clockLoss = false
	}
	if priorStatus != "ready" || !consecutive {
		s.gap = r.Id
	}
	s.sampled, s.received = p.Sampled, now
	if !trusted {
		s.clockLoss = true
		// An empty restart list is not evidence of zero events. Only a new
		// full checkpoint can attest the entire observation window again.
		// Even a full resync between sentinel ticks must break continuity.
		s.loseEvents()
	}
	for i, r := range rows {
		if !trusted {
			rows[i].Started = 0
			rows[i].Crash = false
			rows[i].Restarts = ""
		} else if r.Started > p.Sampled {
			// A bad display timestamp says nothing about separate event evidence.
			rows[i].Started = 0
		}
	}
	s.seq = r.Id
	s.desynced = false
	s.Status = priorStatus
	s.accept(rows, now)
}

func (s *dockerSnapshot) outOfSync(seq uint64) {
	s.Status = "error"
	if s.EngineDown {
		s.EngineRevision = seq
	}
	s.EngineDown = false
	s.desynced = true
	s.loseEvents()
}

func (s *dockerSnapshot) heartbeat(payload []byte, now time.Time) bool {
	var beat pb.DockerHeartbeat
	if len(payload) > 48 || proto.Unmarshal(payload, &beat) != nil || beat.Sequence < s.seq || beat.Sequence == 0 {
		return false
	}
	seq, age := beat.Sequence, beat.Age
	s.Polling = beat.Polling
	s.scanLate = age > 360
	if seq > s.seq || s.desynced {
		s.outOfSync(seq)
	} else if !s.scanLate && s.Status == "ready" {
		checked := now.Unix() - int64(age)
		if checked > s.UpdatedAt+1 {
			s.UpdatedAt = checked
		}
	}
	return true
}
