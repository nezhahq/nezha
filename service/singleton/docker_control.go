package singleton

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"sync"
	"time"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
)

const DockerControlType = 0x444f4303
const DockerControlLimit = 400 << 10 // allow JSON escaping for a 64 KiB document
const maxComposeFiles = 64

type DockerOperation struct {
	File     int    `json:"file,omitempty"` // Index in Compose's ordered -f list, never a client path.
	YAML     string `json:"yaml,omitempty"`
	Revision string `json:"revision,omitempty"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Action   string `json:"action"`
	Value    string `json:"value,omitempty"`
	Old      int    `json:"old,omitempty"`
	Token    string `json:"token,omitempty"`
	Confirm  string `json:"confirm,omitempty"`
}
type DockerRequest struct {
	DockerOperation
	Request string
	Expires int64
}
type DockerReply struct {
	Files    []string `json:"files,omitempty"`
	Replicas int      `json:"replicas,omitempty"`
	YAML     string   `json:"yaml,omitempty"`
	Revision string   `json:"revision,omitempty"`
	Request  string   `json:"request,omitempty"`
	Code     string   `json:"code"`
	Token    string   `json:"token,omitempty"`
	Before   string   `json:"before,omitempty"`
	After    string   `json:"after,omitempty"`
	Compose  bool     `json:"compose,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

type pendingDocker struct {
	stream   pb.NezhaService_RequestTaskServer
	request  string
	response chan DockerReply
}
type dockerTicket struct {
	token              string
	digest             [32]byte
	user, owner, epoch uint64
	session            string
	until              time.Time
}
type dockerPause struct {
	until   time.Time
	deleted bool
}

var operations = struct {
	sync.Mutex
	pending map[uint64]pendingDocker
	plans   map[uint64]dockerTicket
	pauses  map[uint64]map[string]dockerPause
}{pending: map[uint64]pendingDocker{}, plans: map[uint64]dockerTicket{}, pauses: map[uint64]map[string]dockerPause{}}
var invalidDocker = errors.New("container operation not available, refresh and preview again")
var revisionPattern = regexp.MustCompile("^[0-9a-f]{64}$")
var safeValue = regexp.MustCompile("^[a-z0-9.-]*$")
var composeBasename = regexp.MustCompile(`(?i)^[^/\\[:cntrl:]]*\.ya?ml$`)

func DockerResult(server *model.Server, raw string) {
	var r DockerReply
	if len(raw) > DockerControlLimit || json.Unmarshal([]byte(raw), &r) != nil {
		return
	}
	operations.Lock()
	defer operations.Unlock()
	if p, ok := operations.pending[server.ID]; ok && p.request == r.Request && server.CurrentDockerStream(p.stream) {
		select {
		case p.response <- r:
		default:
		}
	}
}
func (op DockerOperation) valid() bool {
	if len(op.ID) != 64 || len(op.Name) > 255 || len(op.Token) > 64 || len(op.Value) > 20 || !safeValue.MatchString(op.Value) {
		return false
	}
	if op.Action == "compose" {
		return op.File >= 0 && op.File < maxComposeFiles && op.Old == 0 && op.Value == "" && op.Confirm == "" &&
			(op.YAML == "" && op.Revision == "" && op.Token == "" || validSource(op.YAML, op.Revision))
	}
	if op.File != 0 || op.YAML != "" || op.Revision != "" {
		return false
	}
	switch op.Action {
	case "delete":
		return op.Name != "" && (op.Token == "" && op.Confirm == "" || op.Token != "" && op.Confirm == op.Name)
	case "start", "stop", "restart":
		// Old browser previews do not confirm the target and must never execute.
		return op.Name != "" && op.Confirm == op.Name && op.Token == "" && op.Value == "" && op.Old == 0
	case "policy", "port":
		return op.Confirm == ""
	}
	return false
}
func validSource(yaml, revision string) bool {
	return len(yaml) > 0 && len(yaml) <= 64<<10 && revisionPattern.MatchString(revision)
}

// Never retain a document in a preview ticket. Bind the exact proposal to
// both the browser login and the live Agent session.
func (op DockerOperation) digest(login string) [32]byte {
	op.Confirm, op.Token = "", ""
	data, _ := json.Marshal([]any{login, op})
	return sha256.Sum256(data)
}

func ControlDocker(ctx context.Context, id, user uint64, login string, op DockerOperation) (*DockerReply, error) {
	if login == "" || ctx.Err() != nil || !op.valid() || user == 0 || !userIsAdmin(user) {
		return nil, invalidDocker
	}
	release, s, err := BeginServerControl(id, user, true)
	if err != nil {
		return nil, invalidDocker
	}
	epoch := ServerControlEpoch(id)
	owner := s.GetUserID()
	stream := s.GetTaskStream()
	v := s.DockerInventory(time.Now())
	release()
	valid := func(view model.DockerInventory) bool {
		if !view.Manage || view.Status != "ready" || view.Session == "" || view.Session != v.Session {
			return false
		}
		for _, row := range view.Containers {
			if row.ID == op.ID && row.Name == op.Name {
				switch op.Action {
				case "compose":
					return row.Compose != nil && *row.Compose
				case "delete":
					return row.State == "exited"
				case "policy", "port":
					return row.Compose != nil && !*row.Compose
				}
				return true
			}
		}
		return false
	}
	if stream == nil || !valid(v) {
		return nil, invalidDocker
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, invalidDocker
	}
	p := pendingDocker{stream, hex.EncodeToString(nonce[:]), make(chan DockerReply, 1)}
	direct := op.Confirm != "" && op.Token == ""
	execute := direct || op.Token != ""
	loading := op.Action == "compose" && op.YAML == ""
	var key dockerTicket
	if direct {
		op.Confirm = ""
	} else if !loading {
		key = dockerTicket{op.Token, op.digest(login), user, owner, epoch, v.Session, time.Time{}}
	}
	operations.Lock()
	now := time.Now()
	maps.DeleteFunc(operations.plans, func(_ uint64, plan dockerTicket) bool { return !now.Before(plan.until) })
	if _, ok := operations.pending[id]; ok || len(operations.pending) >= 32 || len(operations.plans) >= 256 && !execute && !loading {
		operations.Unlock()
		return nil, invalidDocker
	}
	if op.Token != "" {
		plan := operations.plans[id]
		key.until = plan.until
		if key != plan {
			operations.Unlock()
			return nil, invalidDocker
		}
	}
	delete(operations.plans, id)
	operations.pending[id] = p
	operations.Unlock()
	defer func() { operations.Lock(); delete(operations.pending, id); operations.Unlock() }()

	request := DockerRequest{op, p.request, now.Unix() + 8}
	raw, _ := json.Marshal(request)
	// A metadata edit replaces the Server pointer but preserves the live
	// stream. Never accept a different session, even after ownership rollback.
	authorize := func(dispatch bool) (func(), error) {
		rel, current, e := BeginServerControl(id, user, true)
		if e != nil {
			return nil, e
		}
		view := current.DockerInventory(time.Now())
		if !current.CurrentDockerStream(stream) || !userIsAdmin(user) || ServerControlEpoch(id) != epoch || current.GetUserID() != owner || view.Session != v.Session || !view.Manage ||
			ctx.Err() != nil || (dispatch || !execute) && !valid(view) ||
			dispatch && time.Now().Unix() >= request.Expires {
			rel()
			return nil, invalidDocker
		}
		if dispatch && execute {
			pauseDocker(id, op.Name, false)
			if op.Action == "port" {
				pauseDocker(id, "ndm-"+op.ID[:24], true)
			}
		}
		return rel, nil
	}
	if s.QueueTaskGuarded(&pb.Task{Type: DockerControlType, Data: string(raw)}, func() (func(), error) { return authorize(true) }) != nil {
		return nil, invalidDocker
	}
	unknown := func() (*DockerReply, error) {
		if execute {
			return &DockerReply{Code: "uncertain"}, nil
		}
		return nil, invalidDocker
	}
	select {
	case <-ctx.Done():
		return unknown()
	case <-time.After(45 * time.Second):
		return unknown()
	case r := <-p.response:
		rel, e := authorize(false)
		if e != nil {
			return unknown()
		}
		defer rel()

		switch r.Code {
		case "source":
			if !loading || !r.Compose || r.Replicas < 1 || op.File >= len(r.Files) || len(r.Files) > maxComposeFiles || !validSource(r.YAML, r.Revision) {
				return nil, invalidDocker
			}
			for _, file := range r.Files {
				if len(file) > 255 || !composeBasename.MatchString(file) {
					return nil, invalidDocker
				}
			}
			return &DockerReply{Code: "source", Compose: true, YAML: r.YAML, Revision: r.Revision, Files: r.Files, Replicas: r.Replicas}, nil
		case "preview":
			if loading || execute || op.Action == "compose" && (!r.Compose || r.Replicas < 1) ||
				len(r.Token) != 32 || len(r.Before) > 24 || len(r.After) > 24 || !safeValue.MatchString(r.Before+r.After+r.Token) {
				return nil, invalidDocker
			}
			reply := &DockerReply{Code: r.Code, Token: r.Token, Compose: r.Compose}
			if op.Action == "compose" {
				reply.Replicas = r.Replicas
			} else {
				reply.Before, reply.After = r.Before, r.After
			}
			key.token = r.Token
			key.until = time.Now().Add(25 * time.Second)
			operations.Lock()
			operations.plans[id] = key
			operations.Unlock()
			return reply, nil
		case "done", "reverted", "uncertain", "refused", "conflict":
			if !execute && r.Code != "refused" && r.Code != "conflict" {
				return nil, invalidDocker
			}
			if execute && (r.Code == "refused" || r.Code == "conflict") {
				clearPause(id, op.Name)
			}
			if r.Code == "done" && op.Action == "delete" {
				pauseDocker(id, op.Name, true)
			}
			if r.Code == "refused" && !execute {
				switch r.Reason {
				case "compose_labels", "compose_path", "compose_mismatch", "compose_yaml", "compose_cli", "compose_unsafe":
					return &DockerReply{Code: r.Code, Reason: r.Reason}, nil
				}
			}
			return &DockerReply{Code: r.Code}, nil
		}
	}
	return nil, invalidDocker
}
func pauseDocker(id uint64, name string, deleted bool) {
	operations.Lock()
	defer operations.Unlock()
	now := time.Now()
	maps.DeleteFunc(operations.pauses, func(_ uint64, names map[string]dockerPause) bool {
		maps.DeleteFunc(names, func(_ string, p dockerPause) bool { return !p.until.After(now) })
		return len(names) == 0
	})
	if operations.pauses[id] == nil && len(operations.pauses) < 256 {
		operations.pauses[id] = make(map[string]dockerPause)
	}
	if names := operations.pauses[id]; names != nil {
		if _, exists := names[name]; exists || len(names) < 64 {
			names[name] = dockerPause{now.Add(55 * time.Second), deleted}
		}
	}
}

func pausedDocker(id uint64, name string, now time.Time) (bool, bool) {
	operations.Lock()
	defer operations.Unlock()
	p := operations.pauses[id][name]
	active := now.Before(p.until)
	return active, active && p.deleted
}

func clearPause(id uint64, name string) {
	operations.Lock()
	defer operations.Unlock()
	delete(operations.pauses[id], name)
}
