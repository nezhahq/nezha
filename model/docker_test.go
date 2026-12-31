package model

import (
	"encoding/json"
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
	checkpoint := func(data string) {
		seq++
		s.ReceiveDocker(stream, &pb.TaskResult{Id: seq, Type: 0x444f4302, Successful: true, Data: `{"f":` + data + `}`}, now)
	}
	checkpoint("[]")
	require.Equal(t, "unavailable", view().Status)
	s.EnableDockerStream(stream, false)
	require.Equal(t, "pending", view().Status)
	a := shortDockerRow{ID: strings.Repeat("a", 64), Name: "web", Image: "registry:5000/app:1", State: "running"}
	b := shortDockerRow{ID: strings.Repeat("b", 64), Name: "cache", Image: "redis:7", State: "paused"}
	report := func(rows ...shortDockerRow) {
		now = now.Add(5 * time.Second)
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		checkpoint(string(data))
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
	for _, raw := range []string{"null", "[{}]", strings.Repeat(" ", (512<<10)+1)} {
		now = now.Add(5 * time.Second)
		checkpoint(raw)
		require.Equal(t, "error", view().Status)
		require.Equal(t, last.UpdatedAt, view().UpdatedAt)
		require.Equal(t, last.Containers, view().Containers)
	}
	a.ID = strings.Repeat("c", 64)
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
	row := `{"i":"` + strings.Repeat("a", 64) + `","n":"api","s":"running","g":"r/api:1"}`
	project := func(ok bool, data string) []DockerContainer {
		var snap dockerSnapshot
		snap.receive(&pb.TaskResult{Id: 1, Successful: ok, Data: `{"f":` + data + `}`}, time.Now())
		return snap.Containers
	}
	rows := project(true, "["+row+"]")
	require.Len(t, rows, 1)
	require.Nil(t, project(true, "["+strings.Replace(row, "{", `{"env":"PRIVATE",`, 1)+"]"))
	require.Nil(t, project(true, "["+row+","+row+"]"))
	require.Nil(t, project(false, "[]"))
	require.Nil(t, project(true, "["+strings.Replace(row, "running", "private", 1)+"]"))
}
