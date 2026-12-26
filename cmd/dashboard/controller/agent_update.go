package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/agentrelease"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/rpc"
	"github.com/nezhahq/nezha/service/singleton"
)

const (
	// lastAgentWithoutDashboardUpdate is the newest agent release that ignores
	// TaskTypeUpgradeFromDashboard. Later agents that do not know the task
	// either are only noticed because they never attach.
	lastAgentWithoutDashboardUpdate = "v2.12.3"

	agentUpdateConcurrency = 10
	agentUpdateTimeout     = 10 * time.Minute
	agentUpdateChunkSize   = 256 << 10
	maxAgentUpdateMessage  = 4 << 10
)

// agentUpdateReplyTimeout bounds how long the request waits for deliveries.
// Common reverse proxies give up after 60 seconds without a response.
var agentUpdateReplyTimeout = 45 * time.Second

var (
	errAgentUpdateInProgress   = errors.New("an update is already being delivered to this server")
	errAgentUpdateUnsupported  = errors.New("the agent is too old to be updated from the dashboard; update it once by other means")
	errAgentReleaseUnavailable = errors.New("the dashboard could not get the agent release")
)

type agentReleaseStore interface {
	Latest(ctx context.Context, repo, goos, goarch string) (*agentrelease.Package, error)
	Acquire(ctx context.Context, pkg *agentrelease.Package) (data []byte, release func(), err error)
}

var (
	agentReleases agentReleaseStore = agentrelease.NewStore()
	// agentUpdatesInProgress holds the IDs of servers with an unfinished delivery.
	agentUpdatesInProgress sync.Map
)

type agentUpdateOutcome struct {
	serverID uint64
	err      error
}

// @Summary Deliver Agent updates from the dashboard
// @Security BearerAuth
// @Description Success means installed or already up to date. Use delivery_id to follow pending servers.
// @Tags auth required
// @Accept json
// @Param request body []uint64 true "Server IDs"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.ForceUpdateResponse]
// @Router /force-update/dashboard [post]
func forceUpdateDashboard(c *gin.Context) (*model.ForceUpdateResponse, error) {
	var ids []uint64
	if err := c.ShouldBindJSON(&ids); err != nil {
		return nil, err
	}
	return updateAgentsFromDashboard(c, ids), nil
}

func (outcome agentUpdateOutcome) report(response *model.ForceUpdateResponse, admin bool) {
	id, err := outcome.serverID, outcome.err
	switch {
	case err == nil:
		response.Success = append(response.Success, id)
	case errors.Is(err, errAgentOffline):
		response.Offline = append(response.Offline, id)
	default:
		if errors.Is(err, errAgentReleaseUnavailable) && !admin {
			// The cause describes the dashboard's own network.
			err = errAgentReleaseUnavailable
		}
		response.Failure = append(response.Failure, id)
		if response.Errors == nil {
			response.Errors = make(map[uint64]string)
		}
		response.Errors[id] = err.Error()
	}
}

// Only deliveries still pending at the first reply need to be tracked.
type pendingAgentUpdates struct {
	userID  uint64
	ids     []uint64
	mu      sync.RWMutex
	results map[uint64]agentUpdateOutcome
}

var pendingDeliveries sync.Map

func trackAgentUpdates(userID uint64, ids []uint64, outcomes <-chan agentUpdateOutcome) string {
	id := rand.Text()
	batch := &pendingAgentUpdates{userID: userID, ids: ids, results: make(map[uint64]agentUpdateOutcome)}
	pendingDeliveries.Store(id, batch)
	go func() {
		for range ids {
			outcome := <-outcomes
			batch.mu.Lock()
			batch.results[outcome.serverID] = outcome
			batch.mu.Unlock()
		}
		time.AfterFunc(10*time.Minute, func() { pendingDeliveries.Delete(id) })
	}()
	return id
}

// @Summary Get results for previously pending Agent updates
// @Security BearerAuth
// @Description Results expire ten minutes after the last delivery finishes.
// @Tags auth required
// @Param id path string true "Delivery ID"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.ForceUpdateResponse]
// @Router /force-update/dashboard/{id} [get]
func getDashboardUpdate(c *gin.Context) (*model.ForceUpdateResponse, error) {
	value, ok := pendingDeliveries.Load(c.Param("id"))
	if !ok || value.(*pendingAgentUpdates).userID != getUid(c) {
		return nil, errors.New("agent update results unavailable")
	}
	batch := value.(*pendingAgentUpdates)
	response := &model.ForceUpdateResponse{}
	admin := callerIsAdmin(c)
	batch.mu.RLock()
	defer batch.mu.RUnlock()
	for _, id := range batch.ids {
		server, _ := singleton.ServerShared.Get(id)
		if server == nil || !server.HasPermission(c) {
			response.Offline = append(response.Offline, id)
		} else if outcome, done := batch.results[id]; done {
			outcome.report(response, admin)
		} else {
			response.Pending = append(response.Pending, id)
			response.DeliveryID = c.Param("id")
		}
	}
	return response, nil
}

// updateAgentsFromDashboard delivers the newest release to every listed agent
// and reports how far that got within agentUpdateReplyTimeout.
func updateAgentsFromDashboard(c *gin.Context, ids []uint64) *model.ForceUpdateResponse {
	response := &model.ForceUpdateResponse{}
	admin := callerIsAdmin(c)
	var targets []uint64
	for _, id := range model.UniqueIDs(ids) {
		server, _ := singleton.ServerShared.Get(id)
		// Foreign and unknown IDs must look the same, see forceUpdateServer.
		if server == nil || !server.HasPermission(c) || server.GetTaskStream() == nil {
			response.Offline = append(response.Offline, id)
			continue
		}
		if !agentSupportsDashboardUpdate(server) {
			agentUpdateOutcome{id, errAgentUpdateUnsupported}.report(response, admin)
			continue
		}
		if _, busy := agentUpdatesInProgress.LoadOrStore(id, struct{}{}); busy {
			agentUpdateOutcome{id, errAgentUpdateInProgress}.report(response, admin)
			continue
		}
		targets = append(targets, id)
	}

	outcomes := startAgentUpdates(c, targets)
	replyTimeout := time.NewTimer(agentUpdateReplyTimeout)
	defer replyTimeout.Stop()
	unfinished := slices.Clone(targets)
	for len(unfinished) > 0 {
		select {
		case outcome := <-outcomes:
			unfinished = slices.DeleteFunc(unfinished, func(id uint64) bool { return id == outcome.serverID })
			outcome.report(response, admin)
		case <-replyTimeout.C:
			response.Pending = unfinished
			response.DeliveryID = trackAgentUpdates(getUid(c), unfinished, outcomes)
			return response
		case <-c.Request.Context().Done():
			response.Pending = unfinished
			return response
		}
	}
	return response
}

// startAgentUpdates runs the deliveries independently of the request, which may
// well end first. Revoking the token that started them still stops them.
func startAgentUpdates(c *gin.Context, serverIDs []uint64) <-chan agentUpdateOutcome {
	outcomes := make(chan agentUpdateOutcome, len(serverIDs))
	userID := getUid(c)
	ctx, cancel := context.WithCancel(context.Background())
	deregister := registerStreamConnection(c, cancel)
	go func() {
		defer cancel()
		defer deregister()
		var deliveries errgroup.Group
		deliveries.SetLimit(agentUpdateConcurrency)
		for _, id := range serverIDs {
			deliveries.Go(func() error {
				err := updateAgentFromDashboard(ctx, id, userID)
				if err != nil {
					log.Printf("NEZHA>> Updating the agent of server %d from the dashboard failed: %q", id, err.Error())
				}
				agentUpdatesInProgress.Delete(id)
				outcomes <- agentUpdateOutcome{id, err}
				return nil
			})
		}
		_ = deliveries.Wait()
	}()
	return outcomes
}

// agentSupportsDashboardUpdate is true for agents whose version is unknown:
// one that ignores the task fails after agentAttachTimeout.
func agentSupportsDashboardUpdate(server *model.Server) bool {
	host := server.RuntimeSnapshot().Host
	if host == nil {
		return true
	}
	version := "v" + strings.TrimPrefix(strings.TrimSpace(host.Version), "v")
	return !semver.IsValid(version) || semver.Compare(version, lastAgentWithoutDashboardUpdate) > 0
}

func updateAgentFromDashboard(ctx context.Context, serverID, userID uint64) error {
	ctx, cancel := context.WithTimeout(ctx, agentUpdateTimeout)
	defer cancel()
	// The delivery may have been queued behind others, so ownership is checked
	// when it starts. Once registered, the stream is revoked with ownership.
	admit := singleton.ServerTaskAdmission(serverID, userID)
	stream, cleanup, err := openAgentStream(ctx, serverID, rpc.PurposeAgentUpdate, admit, func(streamID string) (*pb.Task, error) {
		body, err := json.Marshal(model.AgentUpdateTask{StreamID: streamID})
		return &pb.Task{Type: model.TaskTypeUpgradeFromDashboard, Data: string(body)}, err
	})
	if err != nil {
		return err
	}
	defer cleanup()
	frames, ok := stream.(agentUpdateStream)
	if !ok {
		return errors.New("agent stream does not preserve frames")
	}
	if err := deliverAgentUpdate(ctx, frames); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("agent update was interrupted: %w", ctx.Err())
		}
		return err
	}
	return nil
}

type agentUpdateStream interface {
	io.Writer
	frameReceiver
}

// deliverAgentUpdate is the dashboard side of the exchange described at
// model.AgentUpdateTask.
func deliverAgentUpdate(ctx context.Context, stream agentUpdateStream) error {
	var request model.AgentUpdateRequest
	if err := readAgentUpdateMessage(stream, &request); err != nil {
		return fmt.Errorf("agent did not describe itself: %w", err)
	}
	if request.Error != "" {
		return errors.New("agent refused the update: " + request.Error)
	}
	refuse := func(cause error) error {
		_ = writeAgentUpdateMessage(stream, model.AgentUpdateManifest{Error: errAgentReleaseUnavailable.Error()})
		return fmt.Errorf("%w: %w", errAgentReleaseUnavailable, cause)
	}
	if !semver.IsValid("v"+request.Version) || request.OS == "" || request.Arch == "" {
		return refuse(errors.New("invalid agent version or platform"))
	}
	repo, err := agentrelease.ResolveRepository(request.Source, request.Repo, singleton.Conf.AgentUpdateRepositories)
	if err != nil {
		return refuse(err)
	}
	pkg, err := agentReleases.Latest(ctx, repo, request.OS, request.Arch)
	if err != nil {
		return refuse(err)
	}
	if !pkg.NewerThan(request.Version) {
		return writeAgentUpdateMessage(stream, model.AgentUpdateManifest{Version: pkg.Version})
	}
	data, release, err := agentReleases.Acquire(ctx, pkg)
	if err != nil {
		return refuse(err)
	}
	defer release()

	manifest := model.AgentUpdateManifest{Version: pkg.Version, Name: pkg.Name, Size: pkg.Size, SHA256: pkg.SHA256}
	if err := writeAgentUpdateMessage(stream, manifest); err != nil {
		return err
	}
	for chunk := range slices.Chunk(data, agentUpdateChunkSize) {
		if _, err := stream.Write(chunk); err != nil {
			return fmt.Errorf("send agent release: %w", err)
		}
	}
	var result model.AgentUpdateResult
	if err := readAgentUpdateMessage(stream, &result); err != nil {
		return fmt.Errorf("agent did not confirm the update: %w", err)
	}
	if result.Error != "" {
		return errors.New("agent could not install the update: " + result.Error)
	}
	if !result.Installed || result.Version != pkg.Version {
		return errors.New("agent did not confirm installation of the requested version")
	}
	return nil
}

func readAgentUpdateMessage(stream frameReceiver, message any) error {
	frame, err := stream.RecvFrame()
	if err != nil {
		return err
	}
	if len(frame) > maxAgentUpdateMessage {
		return errors.New("message is too large")
	}
	return json.Unmarshal(frame, message)
}

func writeAgentUpdateMessage(stream io.Writer, message any) error {
	frame, err := json.Marshal(message)
	if err != nil {
		return err
	}
	_, err = stream.Write(frame)
	return err
}
