package rpc

import (
	"context"
	"net"
	"time"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

const dockerCapability = "nezha-docker"
const dockerReportV2 = 0x444f4302

// Require an unambiguous handshake on both registration and task stream.
func dockerFeature(ctx context.Context, key, version string) bool {
	values := metadata.ValueFromIncomingContext(ctx, key)
	return len(values) == 1 && values[0] == version
}

func dockerNegotiated(ctx context.Context) bool {
	return singleton.Conf != nil && dockerFeature(ctx, dockerCapability, "2")
}

func dockerHeader(ctx context.Context) metadata.MD {
	if !dockerNegotiated(ctx) {
		return nil
	}
	return metadata.Pairs(dockerCapability, "2", "nezha-docker-control", "1")
}

func offerDocker(c context.Context) {
	if header := dockerHeader(c); header != nil {
		_ = grpc.SetHeader(c, header)
	}
}

type dockerProtocol bool

func protectedDockerPeer(ctx context.Context) bool {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return false
	}
	host, _, _ := net.SplitHostPort(p.Addr.String())
	return net.ParseIP(host).IsLoopback() || p.AuthInfo != nil && p.AuthInfo.AuthType() == "tls"
}

func bindDocker(server *model.Server, stream pb.NezhaService_RequestTaskServer) dockerProtocol {
	ctx := stream.Context()
	if !dockerNegotiated(ctx) {
		return false
	}
	manage := dockerFeature(ctx, "nezha-docker-control", "1") && protectedDockerPeer(ctx)
	var reason string
	if !manage {
		reason = "read_only"
		for _, code := range []string{"proxy", "commands_disabled", "agent_transport"} {
			if dockerFeature(ctx, "nezha-docker-reason", code) {
				reason = code
			}
		}
		if !protectedDockerPeer(ctx) {
			reason = "agent_transport"
		}
	}
	server.EnableDockerStream(stream, manage, reason)
	return true
}

// This adapter only observes results unclaimed by native tasks, MCP and
// service monitoring. Stream identity and owner are checked by the model.
func (protocol dockerProtocol) observe(server *model.Server, stream pb.NezhaService_RequestTaskServer, r *pb.TaskResult) {
	if !protocol {
		return
	}
	switch r.GetType() {
	case singleton.DockerControlType:
		if r.GetId() == 0 && server.CurrentDockerStream(stream) {
			singleton.DockerResult(server, r.Payload)
		}
	case model.TaskTypeKeepalive, dockerReportV2:
		if server.ReceiveDocker(stream, r, time.Now()) {
			// A dropped request is retried on the next mismatched heartbeat.
			_ = server.QueueTask(&pb.Task{Type: dockerReportV2})
		}
	}
}
