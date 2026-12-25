package controller

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/hashicorp/go-uuid"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/rpc"
	"github.com/nezhahq/nezha/service/singleton"
)

const agentAttachTimeout = 30 * time.Second

var (
	errAgentOffline   = errors.New("server offline")
	errAgentNoAttach  = errors.New("agent did not attach within 30s")
	noopStreamCleanup = func() {}
)

// openAgentStream dispatches a task that makes the agent attach to a new
// IOStream and waits for it. admit is held until the task is sent; newTask runs
// under it, after the stream is registered. The returned cleanup is safe for
// concurrent callers and shares ownership with cancellation of ctx.
func openAgentStream(
	ctx context.Context,
	serverID uint64,
	purpose rpc.StreamPurpose,
	admit func() (func(), error),
	newTask func(streamID string) (*pb.Task, error),
) (io.ReadWriteCloser, func(), error) {
	server, _ := singleton.ServerShared.Get(serverID)
	if server == nil || server.GetTaskStream() == nil {
		return nil, noopStreamCleanup, errAgentOffline
	}
	releaseControl, controlErr := admit()
	if controlErr != nil {
		return nil, noopStreamCleanup, controlErr
	}
	releaseAdmission := sync.OnceFunc(releaseControl)
	defer releaseAdmission()
	handler := rpc.NezhaHandlerSingleton

	streamID, err := uuid.GenerateUUID()
	if err != nil {
		return nil, noopStreamCleanup, err
	}
	if err := handler.CreateStreamWithPurpose(streamID, 0, serverID, purpose); err != nil {
		return nil, noopStreamCleanup, err
	}
	// The stream is owned by cleanup until the caller receives it; every failure path releases it.
	cleanup := sync.OnceFunc(func() { _ = handler.CloseStream(streamID) })

	task, err := newTask(streamID)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		cleanup()
		return nil, noopStreamCleanup, err
	}
	if err := server.SendTask(task); err != nil {
		cleanup()
		if errors.Is(err, model.ErrTaskStreamOffline) {
			return nil, noopStreamCleanup, errAgentOffline
		}
		return nil, noopStreamCleanup, err
	}

	releaseAdmission() // Registered streams are now covered by ownership revocation.
	agentStream, ok := handler.WaitForAgent(ctx, streamID, agentAttachTimeout)
	if !ok {
		cleanup()
		return nil, noopStreamCleanup, errAgentNoAttach
	}

	stopWatching := context.AfterFunc(ctx, cleanup)
	return agentStream, func() {
		stopWatching()
		cleanup()
	}, nil
}
