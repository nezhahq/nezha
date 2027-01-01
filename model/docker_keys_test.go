package model

import (
	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestDockerEvidenceAndPortBounds(t *testing.T) {
	p := &pb.DockerPort{Ip: "::1", PrivatePort: 80, PublicPort: 8080, Type: "tcp"}
	a := &pb.DockerRow{Compose: true, Crash: true, Restarts: "12 13", Bindings: &pb.DockerBindings{Ports: []*pb.DockerPort{p}}}
	rows, ok := expandDockerRows([]*pb.DockerRow{a, a, {Restarts: strings.Repeat("1", 193)}})
	require.True(t, ok)
	require.Equal(t, rows[0], rows[1])
	require.True(t, rows[0] == rows[1])
	require.Contains(t, string(rows[0].Ports), `"PublicPort":8080`)
	require.Empty(t, rows[2].Restarts)
	for _, ports := range [][]*pb.DockerPort{{{}}, {{PrivatePort: 88, Type: "tcp", Ip: "private"}}, {{PrivatePort: 65536, Type: "tcp"}}, make([]*pb.DockerPort, 65)} {
		require.Empty(t, validatedBindings(&pb.DockerBindings{Ports: ports}))
	}
}

func TestDockerContinuityAfterEmptySnapshotAndFailure(t *testing.T) {
	now := time.Unix(100, 0)
	var snap dockerSnapshot
	send := func(p *pb.DockerReport) {
		snap.receive(&pb.TaskResult{Successful: p.Failure == "", Payload: dockerPayload(t, p), Id: snap.seq + 1}, now)
	}
	send(&pb.DockerReport{Full: true, Sampled: 100, Epoch: 1})
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), State: "running", Image: "demo", Name: "web", Restarts: "90 93 99"}
	send(&pb.DockerReport{Sampled: 100, Rows: []*pb.DockerRow{row}})
	require.EqualValues(t, 1, snap.EventEpoch)
	require.Equal(t, row.Restarts, snap.Containers[0].Restarts)
	send(&pb.DockerReport{Failure: "limit"})
	require.Equal(t, "limit", snap.Status)
	require.False(t, snap.EngineDown)
	send(&pb.DockerReport{Full: true, Epoch: 4, Sampled: 100, Rows: []*pb.DockerRow{row}})
	require.EqualValues(t, 4, snap.EventEpoch)
	require.NotZero(t, snap.EventLoss)
	loss := snap.EventLoss
	snap.receive(&pb.TaskResult{Successful: true, Id: snap.seq + 1, Payload: []byte{0xff}}, now)
	send(&pb.DockerReport{Full: true, Epoch: 4, Sampled: 100})
	require.Equal(t, loss+1, snap.EventLoss)
}
