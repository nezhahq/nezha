package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/agentrelease"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/rpc"
	"github.com/nezhahq/nezha/service/singleton"
)

// updateAgentSim attaches to the stream of every update task and runs agent on it.
type updateAgentSim struct {
	pb.NezhaService_RequestTaskServer
	sent  chan *pb.Task
	agent func(stream *framedPipe)
}

func (*updateAgentSim) Context() context.Context { return context.Background() }

func (s *updateAgentSim) Send(task *pb.Task) error {
	s.sent <- task
	if task.GetType() != model.TaskTypeUpgradeFromDashboard || s.agent == nil {
		return nil
	}
	var target model.AgentUpdateTask
	if err := json.Unmarshal([]byte(task.GetData()), &target); err != nil {
		return err
	}
	dashboardSide, agentSide := newFramedPipe()
	if err := rpc.NezhaHandlerSingleton.AgentConnected(target.StreamID, dashboardSide); err != nil {
		return err
	}
	go s.agent(agentSide)
	return nil
}

type fakeAgentReleases struct {
	pkg       *agentrelease.Package
	data      []byte
	err       error
	requested chan [3]string
	released  chan struct{}
}

func (f *fakeAgentReleases) Latest(_ context.Context, repo, goos, goarch string) (*agentrelease.Package, error) {
	f.requested <- [3]string{repo, goos, goarch}
	return f.pkg, f.err
}

func (f *fakeAgentReleases) Acquire(context.Context, *agentrelease.Package) ([]byte, func(), error) {
	return f.data, func() { f.released <- struct{}{} }, nil
}

// setupAgentUpdateFixture puts server 1, owned by user 100, online with agent
// as its update behaviour, and makes the dashboard offer release 2.13.0.
func setupAgentUpdateFixture(t *testing.T, agent func(*framedPipe)) (*updateAgentSim, *fakeAgentReleases) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	_, reset := setupServerOwnershipFixture(t)
	previousConfig := singleton.Conf
	singleton.Conf = &singleton.ConfigClass{Config: &model.Config{AgentUpdateRepositories: []string{"someone/fork"}}}
	previousHandler, previousReleases := rpc.NezhaHandlerSingleton, agentReleases
	rpc.NezhaHandlerSingleton = rpc.NewNezhaHandler()
	data := bytes.Repeat([]byte("agent archive "), 50_000)
	releases := &fakeAgentReleases{
		pkg:       &agentrelease.Package{Version: "2.13.0", Name: "nezha-agent_linux_amd64.zip", Size: int64(len(data)), SHA256: "checksum"},
		data:      data,
		requested: make(chan [3]string, 8),
		released:  make(chan struct{}, 8),
	}
	agentReleases = releases
	stream := &updateAgentSim{sent: make(chan *pb.Task, 8), agent: agent}
	server, _ := singleton.ServerShared.Get(1)
	server.SetTaskStream(stream)
	t.Cleanup(func() {
		// Deliveries outlive the request; let them end before the globals go.
		require.Eventually(t, func() bool { _, busy := agentUpdatesInProgress.Load(uint64(1)); return !busy }, 5*time.Second, time.Millisecond)
		rpc.NezhaHandlerSingleton, agentReleases = previousHandler, previousReleases
		singleton.Conf = previousConfig
		reset()
	})
	return stream, releases
}

func setReportedAgentVersion(t *testing.T, version string) {
	t.Helper()
	server, _ := singleton.ServerShared.Get(1)
	server.SetHost(&model.Host{Version: version})
}

func runDashboardUpdate(t *testing.T, callerID uint64, role model.Role, token *model.APIToken, ids ...uint64) (model.ForceUpdateResponse, string) {
	t.Helper()
	return runUpdateMode(t, "dashboard", callerID, role, token, ids...)
}

func runUpdateMode(t *testing.T, mode string, callerID uint64, role model.Role, token *model.APIToken, ids ...uint64) (model.ForceUpdateResponse, string) {
	t.Helper()
	path := "/force-update/server?mode=" + mode
	if mode == "dashboard" {
		path = "/force-update/dashboard"
	}
	body, err := json.Marshal(ids)
	require.NoError(t, err)
	return runUpdateRequest(t, http.MethodPost, path, callerID, role, token, body)
}

func runUpdateRequest(t *testing.T, method, path string, callerID uint64, role model.Role, token *model.APIToken, body []byte) (model.ForceUpdateResponse, string) {
	t.Helper()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		setAuthUser(c, callerID, role)
		if token != nil {
			c.Set(apiTokenCtxKey, token)
			c.Set(model.CtxKeyAPIToken, token)
		}
	})
	router.POST("/force-update/server", commonHandler(forceUpdateServer))
	router.POST("/force-update/dashboard", commonHandler(forceUpdateDashboard))
	router.GET("/force-update/dashboard/:id", commonHandler(getDashboardUpdate))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(method, path, bytes.NewReader(body)))
	var response struct {
		Error string                    `json:"error"`
		Data  model.ForceUpdateResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return response.Data, response.Error
}

func sendAsAgent(stream *framedPipe, message any) {
	frame, _ := json.Marshal(message)
	_, _ = stream.Write(frame)
}

func requestUpdateAsAgent(stream *framedPipe, version string) (manifest model.AgentUpdateManifest) {
	sendAsAgent(stream, model.AgentUpdateRequest{Version: version, OS: "linux", Arch: "amd64", Repo: "someone/fork"})
	frame, _ := stream.RecvFrame()
	_ = json.Unmarshal(frame, &manifest)
	return manifest
}

func TestDashboardUpdateDeliversRelease(t *testing.T) {
	received := make(chan []byte, 1)
	manifests := make(chan model.AgentUpdateManifest, 1)
	stream, releases := setupAgentUpdateFixture(t, func(stream *framedPipe) {
		manifest := requestUpdateAsAgent(stream, "2.12.4")
		manifests <- manifest
		var archive []byte
		for int64(len(archive)) < manifest.Size {
			chunk, err := stream.RecvFrame()
			if err != nil {
				break
			}
			archive = append(archive, chunk...)
		}
		received <- archive
		sendAsAgent(stream, model.AgentUpdateResult{Installed: true, Version: "2.13.0"})
	})

	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1, 1)
	require.Equal(t, []uint64{1}, response.Success)
	require.Empty(t, response.Failure)
	require.Empty(t, response.Errors)
	require.Equal(t, releases.data, <-received)
	require.Equal(t, model.AgentUpdateManifest{
		Version: "2.13.0", Name: releases.pkg.Name, Size: releases.pkg.Size, SHA256: "checksum",
	}, <-manifests)
	require.Equal(t, [3]string{"someone/fork", "linux", "amd64"}, <-releases.requested)
	<-releases.released
	require.Len(t, stream.sent, 1, "a repeated ID must not start a second delivery")
	require.EqualValues(t, model.TaskTypeUpgradeFromDashboard, (<-stream.sent).GetType())
	require.Zero(t, rpc.NezhaHandlerSingleton.StreamCount(), "the stream must be closed after the delivery")
}

func TestDashboardUpdateSkipsUpToDateAgent(t *testing.T) {
	manifests := make(chan model.AgentUpdateManifest, 1)
	setupAgentUpdateFixture(t, func(stream *framedPipe) { manifests <- requestUpdateAsAgent(stream, "2.13.0") })
	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Success)
	require.Equal(t, model.AgentUpdateManifest{Version: "2.13.0"}, <-manifests)
}

func TestDashboardUpdateReportsAgentProblems(t *testing.T) {
	for name, test := range map[string]struct {
		agent func(*framedPipe)
		want  string
	}{
		"refusal": {func(stream *framedPipe) {
			sendAsAgent(stream, model.AgentUpdateRequest{Error: "disable_command_execute is set on the agent"})
		}, "disable_command_execute"},
		"failed installation": {func(stream *framedPipe) {
			requestUpdateAsAgent(stream, "2.12.4")
			sendAsAgent(stream, model.AgentUpdateResult{Error: "read-only file system"})
		}, "read-only file system"},
		"lost connection": {func(stream *framedPipe) {
			requestUpdateAsAgent(stream, "2.12.4")
			_ = stream.Close()
		}, ""},
		"oversized message": {func(stream *framedPipe) {
			_, _ = stream.Write(bytes.Repeat([]byte(" "), maxAgentUpdateMessage+1))
		}, "too large"},
	} {
		t.Run(name, func(t *testing.T) {
			setupAgentUpdateFixture(t, test.agent)
			response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
			require.Empty(t, response.Success)
			require.Equal(t, []uint64{1}, response.Failure)
			require.NotEmpty(t, response.Errors[1])
			require.Contains(t, response.Errors[1], test.want)
		})
	}
}

// The cause of a failed download describes the dashboard's network, which only
// administrators may see. The agent's log is readable by the agent's owner.
func TestDashboardUpdateHidesDownloadErrorsFromMembers(t *testing.T) {
	manifests := make(chan model.AgentUpdateManifest, 2)
	_, releases := setupAgentUpdateFixture(t, func(stream *framedPipe) { manifests <- requestUpdateAsAgent(stream, "2.12.4") })
	releases.err = errors.New("lookup api.github.com on 10.0.0.53: no such host")

	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, errAgentReleaseUnavailable.Error(), response.Errors[1])
	require.Equal(t, errAgentReleaseUnavailable.Error(), (<-manifests).Error)

	response, _ = runDashboardUpdate(t, 100, model.RoleAdmin, nil, 1)
	require.Contains(t, response.Errors[1], "10.0.0.53")
	require.Equal(t, errAgentReleaseUnavailable.Error(), (<-manifests).Error)
}

func TestDashboardUpdateForeignServerLooksUnknown(t *testing.T) {
	stream, _ := setupAgentUpdateFixture(t, nil)
	setReportedAgentVersion(t, "2.0.0") // Must not surface as "too old" either.
	foreign, _ := runDashboardUpdate(t, 200, model.RoleMember, nil, 1)
	require.Equal(t, model.ForceUpdateResponse{ServerTaskResponse: model.ServerTaskResponse{Offline: []uint64{1}}}, foreign)
	unknown, _ := runDashboardUpdate(t, 200, model.RoleMember, nil, 9999)
	require.Equal(t, model.ForceUpdateResponse{ServerTaskResponse: model.ServerTaskResponse{Offline: []uint64{9999}}}, unknown)
	require.Empty(t, stream.sent)
}

func TestDashboardUpdateRejectsPendingTransferOwner(t *testing.T) {
	server, _ := setupConfigurationLeaseTransfer(t)
	stream := &configurationLeaseTaskStream{sent: make(chan *pb.Task, 1)}
	server.SetTaskStream(stream)
	response, _ := runDashboardUpdate(t, 200, model.RoleMember, nil, server.ID)
	require.Equal(t, []uint64{server.ID}, response.Failure)
	require.Empty(t, stream.sent, "the pending destination must not dispatch an Agent update")
}

func TestDashboardUpdateRequiresCapableAgent(t *testing.T) {
	for version, supported := range map[string]bool{
		"": true, "dev": true, "2.12.4": true, "v2.13.0": true, "3.0.0": true, "2.12.3": false, "v2.12.3": false, "2.1.0": false,
	} {
		server := &model.Server{}
		server.SetHost(&model.Host{Version: version})
		require.Equal(t, supported, agentSupportsDashboardUpdate(server), "version %q", version)
	}

	stream, _ := setupAgentUpdateFixture(t, nil)
	setReportedAgentVersion(t, "2.12.3")
	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Failure)
	require.Equal(t, errAgentUpdateUnsupported.Error(), response.Errors[1])
	require.Empty(t, stream.sent)
}

func TestDashboardUpdateContinuesAfterReply(t *testing.T) {
	previous := agentUpdateReplyTimeout
	agentUpdateReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { agentUpdateReplyTimeout = previous })
	proceed := make(chan struct{})
	installed := make(chan struct{})
	_, releases := setupAgentUpdateFixture(t, func(stream *framedPipe) {
		<-proceed
		requestUpdateAsAgent(stream, "2.12.4")
		sendAsAgent(stream, model.AgentUpdateResult{Installed: true, Version: "2.13.0"})
		close(installed)
	})

	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Pending)
	require.Empty(t, response.Success)
	require.NotEmpty(t, response.DeliveryID)
	path := "/force-update/dashboard/" + response.DeliveryID
	query := func() model.ForceUpdateResponse {
		status, message := runUpdateRequest(t, http.MethodGet, path, 100, model.RoleMember, nil, nil)
		require.Empty(t, message)
		return status
	}
	require.Equal(t, response, query())
	_, foreign := runUpdateRequest(t, http.MethodGet, path, 200, model.RoleAdmin, nil, nil)
	_, unknown := runUpdateRequest(t, http.MethodGet, "/force-update/dashboard/unknown", 100, model.RoleMember, nil, nil)
	require.NotEmpty(t, unknown)
	require.Equal(t, unknown, foreign)

	response, _ = runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Failure)
	require.Equal(t, errAgentUpdateInProgress.Error(), response.Errors[1])

	close(proceed)
	for _, step := range []<-chan struct{}{installed, releases.released} {
		select {
		case <-step:
		case <-time.After(5 * time.Second):
			t.Fatal("the delivery stopped with the request")
		}
	}
	require.Eventually(t, func() bool { return len(query().Pending) == 0 }, 5*time.Second, time.Millisecond)
	for range 2 {
		require.Equal(t, model.ForceUpdateResponse{ServerTaskResponse: model.ServerTaskResponse{Success: []uint64{1}}}, query())
	}
	token := &model.APIToken{UserID: 100}
	token.SetServerIDs([]uint64{2})
	restricted, message := runUpdateRequest(t, http.MethodGet, path, 100, model.RoleMember, token, nil)
	require.Empty(t, message)
	require.Equal(t, model.ForceUpdateResponse{ServerTaskResponse: model.ServerTaskResponse{Offline: []uint64{1}}}, restricted)
	server, _ := singleton.ServerShared.Get(1)
	server.SetUserID(200)
	require.Equal(t, restricted, query())
}

func TestDashboardUpdateStopsWhenTokenIsRevoked(t *testing.T) {
	previous := agentUpdateReplyTimeout
	agentUpdateReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { agentUpdateReplyTimeout = previous })
	disconnected := make(chan struct{})
	setupAgentUpdateFixture(t, func(stream *framedPipe) {
		_, _ = stream.RecvFrame()
		close(disconnected)
	})
	token := &model.APIToken{ID: 990_001, UserID: 100}
	response, _ := runDashboardUpdate(t, 100, model.RoleMember, token, 1)
	require.Equal(t, []uint64{1}, response.Pending)
	patConnectionRegistryShared.revokeToken(token.ID)
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery survived the revocation of its token")
	}
}

func TestForceUpdateModeSelection(t *testing.T) {
	stream, _ := setupAgentUpdateFixture(t, nil)
	response, _ := runUpdateMode(t, "agent", 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Success)
	require.EqualValues(t, model.TaskTypeUpgrade, (<-stream.sent).GetType())

	_, message := runUpdateMode(t, "carrier-pigeon", 100, model.RoleMember, nil, 1)
	require.Equal(t, "unknown agent update mode", message)
	_, message = runUpdateRequest(t, http.MethodPost, "/force-update/server?mode=dashboard", 100, model.RoleMember, nil, []byte("[1]"))
	require.Equal(t, "unknown agent update mode", message)
	require.Empty(t, stream.sent)
}

func TestDashboardUpdateRequiresInstallationReceipt(t *testing.T) {
	for _, ack := range []string{"null", "{}", `{"unexpected":true}`, `{"version":"2.12.4","os":"linux","arch":"amd64"}`, `{"installed":true}`, `{"installed":true,"version":"2.12.9"}`, `{"installed":false,"version":"2.13.0"}`, `{"installed":true,"version":"2.13.0","error":"failed"}`} {
		t.Run(ack, func(t *testing.T) {
			_, releases := setupAgentUpdateFixture(t, func(s *framedPipe) {
				manifest := requestUpdateAsAgent(s, "2.12.4")
				for n := int64(0); n < manifest.Size; {
					chunk, err := s.RecvFrame()
					if err != nil {
						return
					}
					n += int64(len(chunk))
				}
				_, _ = s.Write([]byte(ack))
			})
			response, msg := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
			require.Empty(t, msg)
			require.Empty(t, response.Success)
			require.Equal(t, []uint64{1}, response.Failure)
			require.Contains(t, response.Errors[1], "install")
			require.Len(t, releases.released, 1)
		})
	}
}

func TestDashboardUpdateValidatesSourceBeforeLookup(t *testing.T) {
	for name, request := range map[string]model.AgentUpdateRequest{
		"empty":              {},
		"missing platform":   {Version: "2.12.4", OS: "linux"},
		"unlisted fork":      {Version: "2.12.4", OS: "linux", Arch: "arm64", Repo: "another/fork"},
		"unsupported source": {Version: "2.12.4", OS: "linux", Arch: "arm64", Source: "other"},
		"wrong host":         {Version: "2.12.4", OS: "linux", Arch: "arm64", Source: "atomgit", Repo: "someone/fork"},
	} {
		t.Run(name, func(t *testing.T) {
			_, releases := setupAgentUpdateFixture(t, func(stream *framedPipe) {
				sendAsAgent(stream, request)
				_, _ = stream.RecvFrame()
			})
			response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
			require.Equal(t, []uint64{1}, response.Failure)
			require.Equal(t, errAgentReleaseUnavailable.Error(), response.Errors[1])
			require.Empty(t, releases.requested)
		})
	}
	_, releases := setupAgentUpdateFixture(t, func(stream *framedPipe) {
		sendAsAgent(stream, model.AgentUpdateRequest{Version: "2.13.0", OS: "linux", Arch: "arm64", Source: "atomgit", Repo: "naiba/nezha-agent"})
		_, _ = stream.RecvFrame()
	})
	response, _ := runDashboardUpdate(t, 100, model.RoleMember, nil, 1)
	require.Equal(t, []uint64{1}, response.Success)
	require.Equal(t, [3]string{"https://atomgit.com/naiba/nezha-agent", "linux", "arm64"}, <-releases.requested)
}

func TestDashboardUpdateResultExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outcomes := make(chan agentUpdateOutcome, 1)
		id := trackAgentUpdates(100, []uint64{1}, outcomes)
		time.Sleep(11 * time.Minute)
		_, ok := pendingDeliveries.Load(id)
		require.True(t, ok, "a running batch must remain available")
		outcomes <- agentUpdateOutcome{1, errAgentOffline}
		synctest.Wait()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		_, ok = pendingDeliveries.Load(id)
		require.False(t, ok)
	})
}

func TestDashboardUpdatePendingFailureRemainsPrivate(t *testing.T) {
	setupAgentUpdateFixture(t, nil)
	outcomes := make(chan agentUpdateOutcome, 1)
	id := trackAgentUpdates(100, []uint64{1}, outcomes)
	outcomes <- agentUpdateOutcome{1, errors.Join(errAgentReleaseUnavailable, errors.New("private download error"))}
	path := "/force-update/dashboard/" + id
	require.Eventually(t, func() bool {
		status, _ := runUpdateRequest(t, http.MethodGet, path, 100, model.RoleAdmin, nil, nil)
		return len(status.Failure) == 1
	}, 5*time.Second, time.Millisecond)
	admin, msg := runUpdateRequest(t, http.MethodGet, path, 100, model.RoleAdmin, nil, nil)
	require.Empty(t, msg)
	require.Contains(t, admin.Errors[1], "private download error")
	member, msg := runUpdateRequest(t, http.MethodGet, path, 100, model.RoleMember, nil, nil)
	require.Empty(t, msg)
	require.Equal(t, []uint64{1}, member.Failure)
	require.Equal(t, errAgentReleaseUnavailable.Error(), member.Errors[1])
	require.Empty(t, member.Pending)
	require.Empty(t, member.DeliveryID)
}
