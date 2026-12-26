package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/rpc"
	"github.com/nezhahq/nezha/service/singleton"
)

// openFsTransferStream owns the task-to-agent IOStream lifecycle. The returned
// cleanup is safe for concurrent callers and shares ownership with cancellation.
func openFsTransferStream(ctx context.Context, serverID uint64, req *model.FsTransferRequest) (io.ReadWriteCloser, func(), error) {
	requireMCP := func() error {
		if singleton.Conf == nil || !singleton.Conf.MCPEnabled() {
			return errors.New("MCP is disabled by the dashboard administrator")
		}
		return nil
	}
	if err := requireMCP(); err != nil {
		return nil, noopStreamCleanup, err
	}
	admit := func() (func(), error) { return singleton.BeginServerControlFromContext(ctx, serverID) }
	return openAgentStream(ctx, serverID, rpc.PurposeMCPTransfer, admit, func(streamID string) (*pb.Task, error) {
		req.StreamID = streamID
		body, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		// Disabling MCP revokes the registered streams, so a switch flipped
		// before this one was registered has to be noticed here.
		if err := requireMCP(); err != nil {
			return nil, err
		}
		return &pb.Task{Type: model.TaskTypeFsTransfer, Data: string(body)}, nil
	})
}
