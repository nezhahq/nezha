package model

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	pb "github.com/nezhahq/nezha/proto"
)

// The client cache key must not repeat across streams or process restarts.
var dockerEpoch = strconv.FormatInt(time.Now().UnixNano(), 36)
var dockerVersion atomic.Uint64

func nextDockerVersion() string {
	return dockerEpoch + "-" + strconv.FormatUint(dockerVersion.Add(1), 36)
}

type dockerEdit struct {
	Started *int64 `json:"t,omitempty"`
	Name    string `json:"n"`
	State   string `json:"s"`
	Health  string `json:"h"`
}
type dockerPatch struct {
	Epoch   uint64                `json:"e"`
	Sampled int64                 `json:"l"`
	Edit    map[string]dockerEdit `json:"j"`
	Full    []shortDockerRow      `json:"f"`
	Upsert  []shortDockerRow      `json:"u"`
	Remove  []string              `json:"d"`
}

// Build a new candidate first. Deletions must name a current ID, and an ID
// cannot be mutated twice. Validate the entire list before publishing it.
func (p dockerPatch) apply(old []DockerContainer) []DockerContainer {
	if p.Full != nil {
		if p.Upsert != nil || p.Remove != nil || p.Edit != nil {
			return nil
		}
		rows, ok := expandDockerRows(p.Full)
		if !ok {
			return nil
		}
		return validateRows(rows)
	}
	upserts, ok := expandDockerRows(p.Upsert)
	if !ok || old == nil || len(p.Edit) > 512 || len(p.Remove) > 512 {
		return nil
	}
	rows := make(map[string]DockerContainer, len(old))
	seen := map[string]bool{}
	for _, r := range old {
		rows[r.ID] = r
	}
	for _, id := range p.Remove {
		if _, ok := rows[id]; !ok {
			return nil
		}
		delete(rows, id)
		seen[id] = true
	}
	for id, e := range p.Edit {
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
		if !next.heartbeat(r.Data, now) {
			return false
		}
	} else {
		if r.Id <= prev.seq || now.Sub(prev.lastFrame) < 200*time.Millisecond {
			return false
		}
		next.lastFrame = now
		next.receive(r, now)
	}
	next.lastAttempt = now
	ask := next.desynced && now.Sub(next.lastRequest) >= 5*time.Second
	if ask {
		next.lastRequest = now
	}
	h.docker.Store(&next)
	return ask
}

func (s *dockerSnapshot) receive(r *pb.TaskResult, now time.Time) {
	s.Status = "error"
	s.EngineDown = false
	s.scanLate = false
	if !r.Successful && r.Id == s.seq+1 && !s.desynced {
		s.seq = r.Id
		s.EngineDown = r.Data == "engine"
		return
	}
	consecutive := r.Id == s.seq+1 && !s.desynced
	s.desynced = true
	var p dockerPatch
	if !r.Successful || len(r.Data) > 512<<10 || len(r.Data) < 2 || r.Data[0] != '{' || !strictDockerJSON([]byte(r.Data), &p) {
		return
	}
	if p.Full == nil && (!consecutive || (p.Edit == nil && p.Upsert == nil && p.Remove == nil && r.Data != "{}")) {
		return
	}
	rows := p.apply(s.Containers)
	if rows == nil {
		return
	}
	if p.Full != nil {
		s.EventEpoch = p.Epoch
	}
	// Bound agent clock error.
	trusted := p.Sampled >= now.Unix()-10 && p.Sampled <= now.Unix()+10
	if !trusted {
		// An empty restart list is not evidence of zero events. Only a new
		// full checkpoint can attest the entire observation window again.
		// Even a full resync between sentinel ticks must break continuity.
		if s.EventEpoch != 0 {
			s.EventLoss++
		}
		s.EventEpoch = 0
	}
	for i, r := range rows {
		if !trusted {
			rows[i].Started = 0
			rows[i].Crash = false
			rows[i].Restarts = ""
		} else if r.Started > p.Sampled || r.Started > now.Unix() {
			// A bad display timestamp says nothing about separate event evidence.
			rows[i].Started = 0
		}
	}
	s.seq = r.Id
	s.desynced = false
	s.accept(rows, now)
}

func (s *dockerSnapshot) heartbeat(text string, now time.Time) bool {
	if len(text) > 48 {
		return false
	}
	a, rest, ok := strings.Cut(text, ":")
	if !ok {
		return false
	}
	b, mode, ok := strings.Cut(rest, ":")
	if !ok || (mode != "e" && mode != "p") {
		return false
	}
	seq, e1 := strconv.ParseUint(a, 10, 64)
	age, e2 := strconv.ParseUint(b, 10, 32)
	if e1 != nil || e2 != nil || seq < s.seq || seq == 0 {
		return false
	}
	s.Polling = mode == "p"
	s.scanLate = age > 360
	if seq > s.seq || s.desynced {
		s.Status = "error"
		s.EngineDown = false
		s.desynced = true
	} else if !s.scanLate && s.Status == "ready" {
		checked := now.Unix() - int64(age)
		if checked > s.UpdatedAt+1 {
			s.UpdatedAt = checked
		}
	}
	return true
}
