package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
)

func TestDockerDeltaAndKeepalive(t *testing.T) {
	s := &Server{}
	InitServer(s)
	stream := &raceProbeStream{}
	s.SetTaskStream(stream)
	s.EnableDockerStream(stream, false)
	now := time.Now()
	send := func(seq uint64, p any) bool {
		now = now.Add(time.Second)
		data, err := json.Marshal(p)
		require.NoError(t, err)
		return s.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Data: string(data), Successful: p != nil}, now)
	}
	beat := func(value string) bool {
		now = now.Add(20 * time.Second)
		return s.ReceiveDocker(stream, &pb.TaskResult{Type: TaskTypeKeepalive, Data: value}, now)
	}
	view := func() DockerInventory { return s.DockerInventory(now) }
	a := shortDockerRow{ID: strings.Repeat("a", 64), Name: "one", Image: "repo:1", State: "running"}
	b := shortDockerRow{ID: strings.Repeat("b", 64), Name: "two", Image: "repo:1", State: "exited"}
	full := map[string]any{"f": []shortDockerRow{a}}
	require.False(t, send(1, full))
	version := view().Version
	require.NotEmpty(t, version)
	for range 10 {
		require.False(t, beat("1:20:e"))
	}
	require.Equal(t, "ready", view().Status)
	require.Equal(t, version, view().Version)
	beat("1:361:p")
	require.Equal(t, "stale", view().Status)
	require.True(t, view().Polling)
	beat("1:1:e")
	require.Equal(t, "ready", view().Status)
	require.False(t, send(2, map[string]any{"u": []shortDockerRow{b}}))
	require.NotEqual(t, version, view().Version)
	require.Len(t, view().Containers, 2)
	require.False(t, send(1, full))
	require.Len(t, view().Containers, 2)
	require.True(t, send(4, map[string]any{"d": []string{a.ID}}))
	require.Equal(t, "error", view().Status)
	require.Len(t, view().Containers, 2)
	require.False(t, send(3, map[string]any{"d": []string{b.ID}}))
	require.Len(t, view().Containers, 2)
	require.True(t, beat("4:1:e"))
	require.False(t, send(5, full))
	require.Equal(t, "ready", view().Status)
	require.Len(t, view().Containers, 1)
	require.False(t, send(6, nil))
	require.Equal(t, "error", view().Status)
	require.False(t, send(7, struct{}{}))
	require.Equal(t, "ready", view().Status)
	require.True(t, beat("8:1:e"))
	require.False(t, send(9, map[string]any{"f": []shortDockerRow{}}))
	require.Empty(t, view().Containers)
	require.NotNil(t, view().Containers)
	require.False(t, send(10, map[string]any{"d": []string{b.ID}}))
	require.Equal(t, "error", view().Status)
	require.False(t, send(11, full))
	before := view()
	require.False(t, send(12, map[string]any{"d": []string{a.ID}, "u": []shortDockerRow{a}}))
	require.Equal(t, before.Containers, view().Containers)
	s.SetTaskStream(&raceProbeStream{})
	require.False(t, send(13, full))
	require.Nil(t, view().Containers)
}

func TestDockerUntrustedClock(t *testing.T) {
	for _, v := range []struct {
		stamp string
		want  int64
	}{{"0", 0}, {"50", 0}, {"500", 0}, {"100", 90}} {
		var snap dockerSnapshot
		data := `{"l":` + v.stamp + `,"f":[{"i":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","n":"app","g":"repo","s":"running","t":90}]}`
		snap.receive(&pb.TaskResult{Id: 1, Successful: true, Data: data}, time.Unix(100, 0))
		if len(snap.Containers) != 1 || snap.Containers[0].Started != v.want {
			t.Fatal(v, snap)
		}
	}
}

func TestDockerClockLossRequiresFullEvidence(t *testing.T) {
	now := time.Unix(100, 0)
	var snap dockerSnapshot
	send := func(data string) {
		snap.receive(&pb.TaskResult{Id: snap.seq + 1, Successful: true, Data: data}, now)
		require.Equal(t, "ready", snap.Status)
	}
	full := func(sample string) {
		send(`{"l":` + sample + `,"e":4,"f":[{"i":"` + strings.Repeat("a", 64) + `","n":"app","g":"repo","s":"running","r":"95"}]}`)
	}
	for _, stamp := range []string{"89", "111"} {
		full("90")
		require.EqualValues(t, 4, snap.EventEpoch)
		send(`{"l":` + stamp + `,"d":[]}`)
		loss := snap.EventLoss
		require.NotZero(t, loss)
		require.Zero(t, snap.EventEpoch)
		require.Empty(t, snap.Containers[0].Restarts)
		send(`{"l":100,"d":[]}`)
		require.Zero(t, snap.EventEpoch)
		full("110")
		require.Equal(t, loss, snap.EventLoss)
		require.EqualValues(t, 4, snap.EventEpoch)
		require.Equal(t, "95", snap.Containers[0].Restarts)
	}
}
