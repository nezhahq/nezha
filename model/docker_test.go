package model

import (
	"strings"
	"testing"
	"time"

	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
)

func TestDockerLifecycle(t *testing.T) {
	s := &Server{}
	InitServer(s)
	s.SetUserID(7)
	now := time.Now()
	stream := &raceProbeStream{}
	s.SetTaskStream(stream)
	view := func() DockerInventory { return s.DockerInventory(now) }
	require.Equal(t, "unavailable", view().Status)
	var seq uint64
	checkpoint := func(data []byte) {
		seq++
		s.ReceiveDocker(stream, &pb.TaskResult{Id: seq, Type: 0x444f4302, Successful: true, Payload: data}, now)
	}
	checkpoint(dockerPayload(t, &pb.DockerReport{Full: true}))
	require.Equal(t, "unavailable", view().Status)
	s.EnableDockerStream(stream, false)
	require.Equal(t, "pending", view().Status)
	a := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "web", Image: "registry:5000/app:1", State: "running"}
	b := &pb.DockerRow{Id: strings.Repeat("b", 64), Name: "cache", Image: "redis:7", State: "paused"}
	report := func(rows ...*pb.DockerRow) {
		now = now.Add(5 * time.Second)
		checkpoint(dockerPayload(t, &pb.DockerReport{Full: true, Rows: rows}))
	}
	report(a)
	report(a, b)
	require.Len(t, view().Containers, 2)
	version := view().Version
	report(b, a)
	require.Equal(t, version, view().Version)
	a.Health = "unhealthy"
	report(a, b)
	require.NotEqual(t, version, view().Version)
	last := view()
	for _, raw := range [][]byte{nil, {0xff}, make([]byte, (512<<10)+1)} {
		now = now.Add(5 * time.Second)
		checkpoint(raw)
		require.Equal(t, "error", view().Status)
		require.Equal(t, last.UpdatedAt, view().UpdatedAt)
		require.Equal(t, last.Containers, view().Containers)
	}
	a.Id = strings.Repeat("c", 64)
	report(a, b)
	require.Equal(t, "ready", view().Status)
	require.NotEqual(t, last.Version, view().Version)
	report(a)
	require.Len(t, view().Containers, 1)
	now = now.Add(91 * time.Second)
	require.Equal(t, "stale", view().Status)
	s.SetUserID(8)
	require.Empty(t, view().Containers)
	s.SetTaskStream(&raceProbeStream{})
	report(a)
	require.Equal(t, "unavailable", view().Status)
	s.SetTaskStream(nil)
	require.Equal(t, "offline", view().Status)
}

func TestDockerReportProjection(t *testing.T) {
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "api", Image: "r/api:1", State: "running"}
	project := func(ok bool, rows ...*pb.DockerRow) []DockerContainer {
		var snap dockerSnapshot
		snap.receive(&pb.TaskResult{Id: 1, Successful: ok, Payload: dockerPayload(t, &pb.DockerReport{Full: true, Rows: rows})}, time.Now())
		return snap.Containers
	}
	require.Len(t, project(true, row), 1)
	require.Nil(t, project(true, row, row))
	require.Nil(t, project(false))
	row.State = "private"
	require.Nil(t, project(true, row))
}
