package singleton

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"google.golang.org/protobuf/proto"
	"maps"
	"regexp"
	"slices"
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
	Token    string `json:"token,omitempty"`
	Confirm  string `json:"confirm,omitempty"`
}
type DockerReply struct {
	Project  string   `json:"project,omitempty"`
	Affected []string `json:"affected,omitempty"`
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	WorkDir  string   `json:"work_dir,omitempty"`
	Service  string   `json:"service,omitempty"`
	Files    []string `json:"files,omitempty"`
	Replicas int      `json:"replicas,omitempty"`
	YAML     string   `json:"yaml,omitempty"`
	Revision string   `json:"revision,omitempty"`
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
	response chan *pb.DockerResponse
}
type dockerTicket struct {
	rebuild            bool
	rename             string
	scope              *composeScope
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

func DockerResult(server *model.Server, raw []byte) {
	r := new(pb.DockerResponse)
	if len(raw) > DockerControlLimit || proto.Unmarshal(raw, r) != nil {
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
	if len(op.ID) != 64 || len(op.Name) > 255 || len(op.Token) > 64 {
		return false
	}
	if op.Action == "compose" || op.Action == "run" && op.File == 0 {
		return op.File >= 0 && op.File < maxComposeFiles && op.Confirm == "" &&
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
		return op.Name != "" && op.Confirm == op.Name && op.Token == ""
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
				case "run":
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
	p := pendingDocker{stream, hex.EncodeToString(nonce[:]), make(chan *pb.DockerResponse, 1)}
	direct := op.Confirm != "" && op.Token == ""
	execute := direct || op.Token != ""
	loading := (op.Action == "compose" || op.Action == "run") && op.YAML == ""
	var key dockerTicket
	if direct {
		op.Confirm = ""
	} else if !loading {
		key = dockerTicket{token: op.Token, digest: op.digest(login), user: user, owner: owner, epoch: epoch, session: v.Session}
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
		key.until, key.scope, key.rename, key.rebuild = plan.until, plan.scope, plan.rename, plan.rebuild
		if key != plan || !now.Before(plan.until) {
			operations.Unlock()
			return nil, invalidDocker
		}
	}
	delete(operations.plans, id)
	operations.pending[id] = p
	operations.Unlock()
	defer func() { operations.Lock(); delete(operations.pending, id); operations.Unlock() }()

	request := &pb.DockerCommand{Request: p.request, Expires: now.Unix() + 8, Id: op.ID, Name: op.Name, Action: op.Action, Token: op.Token, Confirm: op.Confirm, File: int32(op.File), Revision: op.Revision, Yaml: op.YAML}
	raw, err := proto.Marshal(request)
	if err != nil || len(raw) > DockerControlLimit {
		return nil, invalidDocker
	}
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
			if key.scope != nil {
				pauseDockerNames(id, key.scope.members, false)
			} else {
				pauseDocker(id, op.Name, false)
			}
			if key.rebuild {
				// A backup or destination can already exist. Pause observation
				// without retiring any baseline on a speculative name.
				backup := "ndm-" + op.ID[:24]
				if !slices.ContainsFunc(view.Containers, func(r model.DockerContainer) bool { return r.Name == backup }) {
					pauseDocker(id, backup, false)
				}
				if key.rename != "" {
					pauseDocker(id, key.rename, false)
				}
			}
		}
		return rel, nil
	}
	if s.QueueTaskGuarded(&pb.Task{Type: DockerControlType, Payload: raw}, func() (func(), error) { return authorize(true) }) != nil {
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
			if !loading || r.Compose != (op.Action == "compose") || !validSource(r.Yaml, r.Revision) {
				return nil, invalidDocker
			}
			if !r.Compose {
				if !json.Valid([]byte(r.Yaml)) {
					return nil, invalidDocker
				}
				return &DockerReply{Code: "source", YAML: r.Yaml, Revision: r.Revision}, nil
			}
			if r.Replicas < 1 || op.File >= len(r.Files) || len(r.Files) > maxComposeFiles {
				return nil, invalidDocker
			}
			for _, file := range r.Files {
				if len(file) > 255 || !composeBasename.MatchString(file) {
					return nil, invalidDocker
				}
			}
			return &DockerReply{Code: "source", WorkDir: r.WorkDir, Service: r.Service, Compose: true, YAML: r.Yaml, Revision: r.Revision, Files: r.Files, Replicas: int(r.Replicas)}, nil
		case "preview":
			if loading || execute || op.Action == "compose" && (!r.Compose || r.Replicas < 1) ||
				len(r.Token) != 32 || len(r.Before) > 24 || len(r.After) > 24 || !safeValue.MatchString(r.Before+r.After+r.Token) {
				return nil, invalidDocker
			}
			reply := &DockerReply{Code: r.Code, Token: r.Token, Compose: r.Compose}
			if op.Action == "compose" {
				if !validMembers(r.Affected) || !slices.Contains(r.Affected, op.Name) || r.Replicas > 512 || !dockerMemberName.MatchString(r.Project) || !dockerMemberName.MatchString(r.Service) {
					return nil, invalidDocker
				}
				key.scope = &composeScope{r.Project, r.Service, r.Replicas, r.Affected}
				reply.Project, reply.Service, reply.Affected, reply.Replicas = r.Project, r.Service, r.Affected, int(r.Replicas)
			} else {
				if op.Action == "run" {
					var proposed struct {
						Name string `json:"container_name"`
					}
					if json.Unmarshal([]byte(op.YAML), &proposed) != nil || proposed.Name == "" {
						return nil, invalidDocker
					}
					key.rebuild = r.After == "rebuild"
					if proposed.Name != op.Name {
						if !key.rebuild {
							return nil, invalidDocker
						}
						key.rename = proposed.Name
					}
					if !key.matchesRun(op.Name, r) {
						return nil, invalidDocker
					}
				}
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
			if execute && key.scope != nil {
				return key.scope.complete(id, r), nil
			}
			if execute && (r.Code == "refused" || r.Code == "conflict") {
				clearPause(id, op.Name)
			}
			if r.Code == "done" && op.Action == "run" && !key.matchesRun(op.Name, r) {
				return &DockerReply{Code: "uncertain"}, nil
			}
			if r.Code == "done" && (op.Action == "delete" || key.rename != "") {
				pauseDocker(id, op.Name, true)
				retireDockerTargets(id, []string{op.Name})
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

func (ticket dockerTicket) matchesRun(original string, r *pb.DockerResponse) bool {
	if ticket.rename == "" {
		return len(r.Removed)+len(r.Added) == 0
	}
	return len(r.Added) == 1 && r.Added[0] == ticket.rename && validMembers(r.Added) && len(r.Removed) == 1 && r.Removed[0] == original
}

func pauseDocker(id uint64, name string, deleted bool) {
	pauseDockerNames(id, []string{name}, deleted)
}

func pauseDockerNames(id uint64, targets []string, deleted bool) {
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
		for _, name := range targets {
			if _, exists := names[name]; exists || len(names) < 512 {
				names[name] = dockerPause{now.Add(55 * time.Second), deleted}
			}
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

type composeScope struct {
	project, service string
	target           int32
	members          []string
}

var dockerMemberName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]*$")

func validMembers(names []string) bool {
	if len(names) > 512 {
		return false
	}
	seen := map[string]bool{}
	for _, n := range names {
		if len(n) > 255 || !dockerMemberName.MatchString(n) || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// Only a verified change to the previewed service retires missing targets.
func (s *composeScope) complete(id uint64, r *pb.DockerResponse) *DockerReply {
	var retired []string
	defer func() {
		operations.Lock()
		for _, n := range s.members {
			delete(operations.pauses[id], n)
		}
		until := time.Now().Add(55 * time.Second)
		if names := operations.pauses[id]; names != nil {
			for _, n := range retired {
				if len(names) < 512 {
					names[n] = dockerPause{until, true}
				}
			}
		}
		operations.Unlock()
		if len(retired) != 0 {
			retireDockerTargets(id, retired)
		}
	}()
	if r.Code != "done" {
		return &DockerReply{Code: r.Code}
	}
	unknown := &DockerReply{Code: "uncertain"}
	if s.project != r.Project || s.service != r.Service || s.target != r.Replicas || !slices.Equal(s.members, r.Affected) ||
		!validMembers(r.Removed) || !validMembers(r.Added) || len(s.members)-len(r.Removed)+len(r.Added) != int(s.target) {
		return unknown
	}
	for _, n := range r.Removed {
		if !slices.Contains(s.members, n) {
			return unknown
		}
	}
	for _, n := range r.Added {
		if slices.Contains(s.members, n) {
			return unknown
		}
	}
	retired = r.Removed
	return &DockerReply{Code: "done", Project: r.Project, Service: r.Service, Replicas: int(r.Replicas), Affected: r.Affected, Added: r.Added, Removed: r.Removed}
}
