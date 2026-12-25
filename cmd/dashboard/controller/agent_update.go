package controller

import (
	"context"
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

// updateAgentsFromDashboard delivers the newest release to every listed agent
// and reports how far that got within agentUpdateReplyTimeout.
func updateAgentsFromDashboard(c *gin.Context, ids []uint64) *model.ForceUpdateResponse {
	response := &model.ForceUpdateResponse{Errors: make(map[uint64]string)}
	fail := func(id uint64, err error) {
		response.Failure = append(response.Failure, id)
		response.Errors[id] = err.Error()
	}

	var targets []uint64
	for _, id := range model.UniqueIDs(ids) {
		server, _ := singleton.ServerShared.Get(id)
		// Foreign and unknown IDs must look the same, see forceUpdateServer.
		if server == nil || !server.HasPermission(c) || server.GetTaskStream() == nil {
			response.Offline = append(response.Offline, id)
			continue
		}
		if !agentSupportsDashboardUpdate(server) {
			fail(id, errAgentUpdateUnsupported)
			continue
		}
		if _, busy := agentUpdatesInProgress.LoadOrStore(id, struct{}{}); busy {
			fail(id, errAgentUpdateInProgress)
			continue
		}
		targets = append(targets, id)
	}

	admin := callerIsAdmin(c)
	outcomes := startAgentUpdates(c, targets)
	replyTimeout := time.NewTimer(agentUpdateReplyTimeout)
	defer replyTimeout.Stop()
	unfinished := slices.Clone(targets)
	for len(unfinished) > 0 {
		select {
		case outcome := <-outcomes:
			unfinished = slices.DeleteFunc(unfinished, func(id uint64) bool { return id == outcome.serverID })
			switch err := outcome.err; {
			case err == nil:
				response.Success = append(response.Success, outcome.serverID)
			case errors.Is(err, errAgentOffline):
				response.Offline = append(response.Offline, outcome.serverID)
			case errors.Is(err, errAgentReleaseUnavailable) && !admin:
				// The cause describes the dashboard's own network.
				fail(outcome.serverID, errAgentReleaseUnavailable)
			default:
				fail(outcome.serverID, err)
			}
		case <-replyTimeout.C:
			response.Pending = unfinished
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
	deregister := registerPATConnection(c, cancel)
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
	pkg, err := agentReleases.Latest(ctx, request.Repo, request.OS, request.Arch)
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
