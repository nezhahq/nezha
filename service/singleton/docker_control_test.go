package singleton

import (
	"context"
	"google.golang.org/protobuf/proto"
	"strings"
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
)

func TestRejectStandaloneDockerEdits(t *testing.T) {
	for _, action := range []string{"port", "policy"} {
		op := DockerOperation{ID: strings.Repeat("a", 64), Name: "app", Action: action}
		require.False(t, op.valid(), action)
	}
}

func TestDockerControlInFlight(t *testing.T) {
	scenarios := []string{"metadata", "owner", "epoch", "demoted", "stream", "timeout", "confirmed-refusal", "private-reason", "source", "source-run", "source-demoted", "source-path", "source-index", "edit", "unexpected-source"}
	reasons := []string{"compose_labels", "compose_path", "compose_mismatch", "compose_yaml", "compose_cli", "compose_unsafe"}
	files := []string{"compose.yml", "site override.yaml"}
	for _, scenario := range append(scenarios, reasons...) {
		t.Run(scenario, func(t *testing.T) {
			transfer, cleanup := setupTransferFixture(t)
			t.Cleanup(cleanup)
			replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleAdmin}})
			stream := newCapturedTaskStream()
			s := &model.Server{Common: model.Common{ID: 7, UserID: 8}}
			model.InitServer(s)
			s.SetTaskStream(stream)
			s.EnableDockerStream(stream, true)
			replaceServerSharedForSecurityTest(t, s)
			op := DockerOperation{ID: strings.Repeat("a", 64), Name: "app", Action: "restart"}
			preview := strings.HasPrefix(scenario, "compose_") || scenario == "private-reason"
			now := time.Now()
			data, marshalErr := proto.Marshal(&pb.DockerReport{Full: true, Sampled: now.Unix(), Rows: []*pb.DockerRow{{Id: op.ID, Name: "app", Image: "repo", State: "running", Compose: scenario != "source-run"}}})
			require.NoError(t, marshalErr)
			s.ReceiveDocker(stream, &pb.TaskResult{Successful: true, Id: 1, Type: 0x444f4302, Payload: data}, now)
			loading := strings.HasPrefix(scenario, "source")
			if scenario == "source" {
				// Administrators retain native control during a transfer. Ownership
				// and epoch changes still invalidate an operation in flight.
				transfer.mu.Lock()
				transfer.initiating = map[uint64]bool{7: true}
				transfer.mu.Unlock()
			}
			revision := strings.Repeat("a", 64)
			if scenario == "source-run" {
				op.Action = "run"
			} else if preview || loading || scenario == "edit" {
				op.Action, op.File = "compose", 1
				if scenario == "edit" {
					op.Revision, op.YAML = revision, strings.Repeat("x", 65536)
				}
			} else {
				require.False(t, op.valid(), "a stale preview must not execute")
				op.Confirm = op.Name
				defer clearPause(7, "app")
			}
			type outcome struct {
				reply *DockerReply
				err   error
			}
			done := make(chan outcome, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			go func() {
				r, err := ControlDocker(ctx, 7, 5, "login", op)
				done <- outcome{r, err}
			}()
			var req pb.DockerCommand
			select {
			case task := <-stream.tasks:
				require.NoError(t, proto.Unmarshal(task.Payload, &req))
				require.Equal(t, int32(op.File), req.File)
				require.Empty(t, req.Confirm)
				require.Empty(t, req.Token)
			case <-ctx.Done():
				t.Fatal("task not dispatched")
			}
			switch scenario {
			case "metadata":
				next := &model.Server{Common: s.Common, Name: "renamed"}
				require.True(t, ServerShared.ReplaceMetadata(next))
				s = next
			case "owner":
				s.SetUserID(9)
			case "epoch":
				transfer.mu.Lock()
				transfer.controlEpoch = map[uint64]uint64{7: 1}
				transfer.mu.Unlock()
			case "demoted", "source-demoted":
				UserLock.Lock()
				UserInfoMap[5] = model.UserInfo{Role: model.RoleMember}
				UserLock.Unlock()
			case "stream":
				s.SetTaskStream(newCapturedTaskStream())
			case "timeout":
				cancel()
			}
			if scenario != "timeout" {
				stale, _ := proto.Marshal(&pb.DockerResponse{Request: "stale", Code: "refused"})
				DockerResult(s, stale)
				reply := &pb.DockerResponse{Project: "demo", Service: "web", Affected: []string{"app"}, Request: req.Request, WorkDir: "/opt/stack", Code: "done", Reason: "compose_path", Replicas: 3, Files: files}
				if scenario == "source-path" {
					reply.Files = []string{files[0], "/private/site.yaml"}
				} else if scenario == "source-index" {
					reply.Files = files[:1]
				}
				reply.Yaml, reply.Revision = strings.Repeat("x", 65536), revision
				if scenario == "source-run" {
					reply.Code, reply.Yaml = "source", `{"image":"demo"}`
				} else if loading || scenario == "unexpected-source" {
					reply.Code, reply.Compose = "source", true
				} else if scenario == "edit" {
					reply.Code, reply.Compose, reply.Token = "preview", true, strings.Repeat("a", 32)
				} else if preview || scenario == "confirmed-refusal" {
					reply.Code, reply.Token = "refused", strings.Repeat("a", 32)
					if preview {
						reply.Reason = scenario
					}
					if scenario == "private-reason" {
						reply.Reason = "compose_path: /private/file.yml"
					}
				}
				raw, err := proto.Marshal(reply)
				require.NoError(t, err)
				DockerResult(s, raw)
				if scenario == "stream" {
					cancel()
				}
			}
			result := <-done
			if preview || scenario == "confirmed-refusal" {
				want := &DockerReply{Code: "refused"}
				if strings.HasPrefix(scenario, "compose_") {
					want.Reason = scenario
				}
				require.NoError(t, result.err)
				require.Equal(t, want, result.reply)
				operations.Lock()
				_, planned := operations.plans[s.ID]
				operations.Unlock()
				require.False(t, planned)
				return
			}
			switch scenario {
			case "source-run":
				require.NoError(t, result.err)
				require.Equal(t, &DockerReply{Code: "source", YAML: `{"image":"demo"}`, Revision: revision}, result.reply)
			case "source":
				require.NoError(t, result.err)
				require.Equal(t, 65536, len(result.reply.YAML))
				require.Equal(t, revision, result.reply.Revision)
				require.Equal(t, files, result.reply.Files)
				require.Equal(t, "/opt/stack", result.reply.WorkDir)
				require.Equal(t, 3, result.reply.Replicas)
				require.Empty(t, result.reply.Reason)
			case "source-demoted", "source-path", "source-index", "unexpected-source":
				require.Error(t, result.err)
				require.Nil(t, result.reply)
			case "edit":
				require.NoError(t, result.err)
				require.Empty(t, result.reply.YAML)
				require.Empty(t, result.reply.Revision)
				require.Empty(t, result.reply.Files)
				require.Empty(t, result.reply.WorkDir)
				require.Equal(t, 3, result.reply.Replicas)
				op.Token = result.reply.Token
				require.NotEmpty(t, op.Token)
				_, err := ControlDocker(ctx, 7, 5, "other", op)
				require.Error(t, err)
				op.File = 0
				_, err = ControlDocker(ctx, 7, 5, "login", op)
				require.Error(t, err)
				op.File = 1
				op.YAML = "changed"
				_, err = ControlDocker(ctx, 7, 5, "login", op)
				require.Error(t, err)
				operations.Lock()
				delete(operations.plans, 7)
				operations.Unlock()
			case "metadata":
				require.NoError(t, result.err)
				require.Equal(t, &DockerReply{Code: "done"}, result.reply)
			case "timeout":
				require.NoError(t, result.err)
				require.Equal(t, &DockerReply{Code: "uncertain"}, result.reply)
			default:
				require.True(t, result.reply == nil || result.reply.Code != "done")
			}
		})
	}
}

func TestComposeRemovalRequiresVerifiedDeployment(t *testing.T) {
	scope := composeScope{"site", "web", 2, []string{"web-1", "web-2", "web-3"}}
	for _, code := range []string{"uncertain", "reverted", "refused", "done"} {
		r := &pb.DockerResponse{Code: code, Project: "site", Service: "web", Replicas: 2, Affected: scope.members, Removed: []string{"web-3"}}
		for _, n := range scope.members {
			pauseDocker(42, n, false)
		}
		require.Equal(t, code, scope.complete(42, r).Code)
		for _, name := range []string{"web-1", "web-2", "web-3", "other"} {
			active, retire := pausedDocker(42, name, time.Now())
			require.Equal(t, code == "done" && name == "web-3", active && retire)
		}
		clearPause(42, "web-3")
		r.Code = "done"
		r.Removed = []string{"other"}
		require.Equal(t, "uncertain", scope.complete(42, r).Code)
	}
}

func TestRunRenameRequiresConfirmedPair(t *testing.T) {
	key := dockerTicket{rename: "new"}
	r := &pb.DockerResponse{Removed: []string{"old"}, Added: []string{"new"}}
	require.True(t, key.matchesRun("old", r))
	require.False(t, key.matchesRun("other", r))
	require.False(t, dockerTicket{}.matchesRun("old", r))
	r.Added[0] = "other"
	require.False(t, key.matchesRun("old", r))
	require.False(t, key.matchesRun("old", &pb.DockerResponse{}))
	require.True(t, dockerTicket{}.matchesRun("old", &pb.DockerResponse{}))
}

func TestDockerRunMaintenance(t *testing.T) {
	for _, scenario := range []string{"rename", "policy"} {
		t.Run(scenario, func(t *testing.T) {
			rebuild := scenario == "rename"
			_, cleanup := setupTransferFixture(t)
			t.Cleanup(cleanup)
			replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleAdmin}})
			stream := newCapturedTaskStream()
			s := &model.Server{Common: model.Common{ID: 7, UserID: 8}}
			model.InitServer(s)
			s.SetTaskStream(stream)
			s.EnableDockerStream(stream, true)
			replaceServerSharedForSecurityTest(t, s)
			backup := "ndm-" + strings.Repeat("a", 24)
			name, dest, after := backup, backup, "always"
			if rebuild {
				name, dest, after = "api", "api-new", "rebuild"
			}
			defer func() {
				for _, n := range []string{name, dest, backup} {
					clearPause(7, n)
				}
			}()
			op := DockerOperation{Action: "run", Name: name, ID: strings.Repeat("a", 64), Revision: strings.Repeat("b", 64), YAML: `{"container_name":"` + dest + `"}`}
			now := time.Now()
			raw, err := proto.Marshal(&pb.DockerReport{Full: true, Sampled: now.Unix(), Rows: []*pb.DockerRow{{Id: op.ID, Name: name, Image: "repo", State: "running"}}})
			require.NoError(t, err)
			s.ReceiveDocker(stream, &pb.TaskResult{Id: 1, Type: 0x444f4302, Successful: true, Payload: raw}, now)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			for _, code := range []string{"preview", "reverted"} {
				done := make(chan *DockerReply, 1)
				go func() { reply, _ := ControlDocker(ctx, 7, 5, "login", op); done <- reply }()
				var req pb.DockerCommand
				select {
				case task := <-stream.tasks:
					require.NoError(t, proto.Unmarshal(task.Payload, &req))
				case <-ctx.Done():
					t.Fatal("no task")
				}
				resp := &pb.DockerResponse{Request: req.Request, Code: code}
				if code == "preview" {
					resp.Before, resp.After, resp.Token = "no", after, strings.Repeat("b", 32)
					if rebuild {
						resp.Before = "run"
						resp.Added = []string{dest}
						resp.Removed = []string{name}
					}
				} else {
					active, deleted := pausedDocker(7, dest, time.Now())
					require.True(t, active)
					require.False(t, deleted)
					m := dockerMonitor{}
					key := dockerWatchKey{1, 7, dest}
					w := dockerWatch{rule: &model.AlertRule{Rules: []*model.Rule{{Docker: &model.DockerCondition{Kind: "missing"}}}}}
					if !rebuild {
						w.id = op.ID
					}
					m.watches = map[dockerWatchKey]*dockerWatch{key: &w}
					m.visit(&dockerSample{server: s}, key, &w, model.DockerContainer{ID: "temporary"}, time.Now())
					require.Contains(t, m.watches, key)
					if rebuild {
						require.Empty(t, w.id)
					} else {
						require.Equal(t, op.ID, w.id)
					}
				}
				data, err := proto.Marshal(resp)
				require.NoError(t, err)
				DockerResult(s, data)
				reply := <-done
				require.NotNil(t, reply)
				require.Equal(t, code, reply.Code)
				op.Token = reply.Token
			}
		})
	}
}
