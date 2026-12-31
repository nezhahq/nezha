package rpc

import (
	"context"
	"google.golang.org/protobuf/proto"
	"net"
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

func TestDockerProtocolIsolation(t *testing.T) {
	seen := map[uint64]bool{}
	if model.IsMCPRPCResult(model.TaskTypeKeepalive) || model.IsServiceSentinelNeeded(model.TaskTypeKeepalive) {
		t.Fatal("native heartbeat was claimed by another dispatcher")
	}
	for _, kind := range []uint64{dockerReportV2, singleton.DockerControlType} {
		if seen[kind] || kind <= model.TaskTypeUpgradeFromDashboard || kind == model.TaskTypeKeepalive || model.IsMCPRPCResult(kind) || model.IsServiceSentinelNeeded(kind) {
			t.Fatalf("upstream collision: %d", kind)
		}
		seen[kind] = true
		dockerProtocol(false).observe(nil, nil, &pb.TaskResult{Type: kind})
	}
	for _, kind := range []uint64{model.TaskTypeCommand, model.TaskTypeExec, model.TaskTypeHTTPGet, 999} {
		// No model access is allowed on unrecognized/native tasks.
		for _, proto := range []dockerProtocol{false, true} {
			proto.observe(nil, nil, &pb.TaskResult{Type: kind})
		}
	}
}

type dockerTaskStream struct {
	pb.NezhaService_RequestTaskServer
	ctx context.Context
}

func (s *dockerTaskStream) Context() context.Context { return s.ctx }

func TestDockerIndependentNegotiation(t *testing.T) {
	old := singleton.Conf
	defer func() { singleton.Conf = old }()
	singleton.Conf = &singleton.ConfigClass{Config: &model.Config{}}
	require.False(t, dockerNegotiated(t.Context()), "native peer")
	node := new(model.Server)
	model.InitServer(node)

	for _, tt := range []struct {
		name, ip string
		extra    []string
		protocol dockerProtocol
		manage   bool
	}{
		{"missing-version", "127.0.0.1", nil, false, false},
		{"active", "127.0.0.1", []string{dockerCapability, "2", "nezha-docker-control", "1"}, true, true},
		{"plaintext", "192.0.2.1", []string{dockerCapability, "2", "nezha-docker-control", "1"}, true, false},
		{"reconnected", "::1", []string{dockerCapability, "2"}, true, false},
		{"duplicate-control", "::1", []string{dockerCapability, "2", "nezha-docker-control", "1", "nezha-docker-control", "1"}, true, false},
		{"duplicate-version", "::1", []string{dockerCapability, "2", dockerCapability, "2"}, false, false},
		{"old-json", "::1", []string{dockerCapability, "1"}, false, false},
		{"unsupported-version", "::1", []string{dockerCapability, "9"}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			md := metadata.Pairs(tt.extra...)
			ctx := metadata.NewIncomingContext(t.Context(), md)
			ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(tt.ip)}})
			require.Equal(t, bool(tt.protocol), len(dockerHeader(ctx)) > 0)
			stream := &dockerTaskStream{ctx: ctx}
			node.SetTaskStream(stream)
			require.Equal(t, tt.protocol, bindDocker(node, stream))
			payload, _ := proto.Marshal(&pb.DockerReport{Full: true, Sampled: time.Now().Unix()})
			tt.protocol.observe(node, stream, &pb.TaskResult{Type: dockerReportV2, Id: 1, Successful: true, Payload: payload})
			view := node.DockerInventory(time.Now())
			require.Equal(t, tt.manage, view.Manage)
			require.Equal(t, bool(tt.protocol), view.Status == "ready")
			require.Equal(t, stream, node.GetTaskStream())
		})
	}
}
