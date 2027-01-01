package model

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	pb "github.com/nezhahq/nezha/proto"
)

type DockerContainer struct {
	AlertRevision uint64      `json:"-"`
	Compose       *bool       `json:"compose,omitempty"`
	Crash         bool        `json:"-"`
	Restarts      string      `json:"-"`
	Mode          string      `json:"network_mode,omitempty"`
	Ports         DockerPorts `json:"ports,omitempty"`
	Created       int64       `json:"created,omitempty"`
	Started       int64       `json:"started,omitempty"`
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	Image         string      `json:"image"`
	State         string      `json:"state"`
	Health        string      `json:"health,omitempty"`
}

type DockerInventory struct {
	CanEdit           bool    `json:"can_edit,omitempty"`
	DisabledReason    string  `json:"disabled_reason,omitempty"`
	MonitoringSkipped int     `json:"monitoring_skipped,omitempty"`
	Manage            bool    `json:"manage,omitempty"`
	Summary           *[4]int `json:"summary,omitempty"`
	EventEpoch        uint64  `json:"-"`
	EventLoss         uint64  `json:"-"`
	EngineRevision    uint64  `json:"-"`
	removed           map[string]uint64
	EngineDown        bool              `json:"-"`
	ServerTime        int64             `json:"server_time,omitempty"`
	Session           string            `json:"-"`
	Version           string            `json:"version,omitempty"`
	Unchanged         bool              `json:"unchanged,omitempty"`
	Polling           bool              `json:"polling,omitempty"`
	Status            string            `json:"status"`
	UpdatedAt         int64             `json:"updated_at"`
	Containers        []DockerContainer `json:"containers"`
}

// Immutable after publication. The holder is replaced on disconnect, and
// shared through edits, so also pin the owner at stream admission.
type dockerSnapshot struct {
	DockerInventory
	owner       uint64
	lastAttempt time.Time
	seq         uint64
	desynced    bool
	needEvents  bool
	clockLoss   bool
	scanLate    bool
	lastFrame   time.Time
	lastRequest time.Time
}

func (s *Server) EnableDockerStream(stream pb.NezhaService_RequestTaskServer, manage bool, reason ...string) {
	if h := s.taskStream.Load(); h != nil && h.s == stream {
		var disabled string
		if len(reason) > 0 {
			disabled = reason[0]
		}
		h.docker.Store(&dockerSnapshot{
			DockerInventory: DockerInventory{Status: "pending", Manage: manage, DisabledReason: disabled},
			owner:           s.GetUserID(), lastAttempt: time.Now(),
		})
	}
}

// Bound byte lengths before matching. Counted repetitions expand into large
// regexp programs during initialization, even with discovery disabled.
var (
	dockerID    = regexp.MustCompile("^[a-f0-9]+$")
	dockerName  = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]*$")
	dockerImage = regexp.MustCompile("^[a-zA-Z0-9_./:@+\\[\\]-]+$")
	dockerState = regexp.MustCompile("^(created|restarting|running|removing|paused|exited|dead)$")
)

// LastSeenSeq tracks a return followed by another removal between alert ticks.
func (v DockerInventory) LastSeenSeq(name string) uint64 { return v.removed[name] }

func (snap *dockerSnapshot) accept(rows []DockerContainer, now time.Time) {
	// Both lists are sorted by name. Advance only the affected alert timers.
	old := snap.Containers
	var removed map[string]uint64
	noteRemoval := func(name string) {
		if removed == nil {
			removed = make(map[string]uint64)
			for k, seq := range snap.removed {
				removed[k] = seq
			}
		}
		if len(removed) >= 512 {
			// Retain every removal from the current report under the inventory bound.
			for k, seq := range removed {
				if seq != snap.seq {
					delete(removed, k)
				}
			}
		}
		removed[name] = snap.seq
	}
	for i, r := range rows {
		for len(old) > 0 && old[0].Name < r.Name {
			noteRemoval(old[0].Name)
			old = old[1:]
		}
		rows[i].AlertRevision = snap.seq
		if len(old) > 0 && old[0].Name == r.Name {
			prev := old[0]
			old = old[1:]
			if snap.Status == "ready" && prev.ID == r.ID && prev.Health == r.Health && prev.State == r.State && prev.Crash == r.Crash {
				rows[i].AlertRevision = prev.AlertRevision
			}
		}
	}
	for _, prev := range old {
		noteRemoval(prev.Name)
	}
	if removed != nil {
		snap.removed = removed
	}
	snap.Status = "ready"
	snap.UpdatedAt = now.Unix()
	if snap.Containers != nil && slices.Equal(snap.Containers, rows) {
		return
	}
	snap.Containers = rows
	snap.Version = nextDockerVersion()
	if snap.Session == "" {
		snap.Session = snap.Version
	}
}

func validateRows(rows []DockerContainer) []DockerContainer {
	if len(rows) > 512 {
		return nil
	}
	ids, names := map[string]bool{}, map[string]bool{}
	size := 0
	for i, r := range rows {
		if len(r.Mode) > 255 || !dockerName.MatchString(strings.TrimPrefix(r.Mode, "container:")) {
			rows[i].Mode = ""
		}
		size += len(r.Ports)
		if size > 512<<10 {
			return nil
		}
		if r.Created < 0 || r.Created > 253402300799 {
			rows[i].Created = 0
		}
		if r.State != "running" || r.Started < rows[i].Created || r.Started > 253402300799 {
			rows[i].Started = 0
		}
		if len(r.ID) != 64 || len(r.Name) > 255 || len(r.Image) > 512 || !dockerID.MatchString(r.ID) || !dockerName.MatchString(r.Name) || !dockerImage.MatchString(r.Image) || !dockerState.MatchString(r.State) || ids[r.ID] || names[r.Name] {
			return nil
		}
		switch r.Health {
		case "", "healthy", "unhealthy", "starting":
		default:
			return nil
		}
		ids[r.ID], names[r.Name] = true, true
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows
}

func (s *Server) DockerInventory(now time.Time) DockerInventory {
	h := s.taskStream.Load()
	if h == nil {
		return DockerInventory{Status: "offline"}
	}
	snap := h.docker.Load()
	if snap == nil || snap.owner != s.GetUserID() {
		return DockerInventory{Status: "unavailable"}
	}
	result := snap.DockerInventory
	if snap.scanLate || now.Sub(snap.lastAttempt) > 90*time.Second {
		result.Status = "stale"
	}
	return result
}

func (s *Server) CurrentDockerStream(stream pb.NezhaService_RequestTaskServer) bool {
	h := s.taskStream.Load()
	return h != nil && h.s == stream
}
