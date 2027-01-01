package model

import (
	"google.golang.org/protobuf/proto"
	"strings"
	"testing"
	"time"

	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerDeltaAndKeepalive(t *testing.T) {
	s := &Server{}
	InitServer(s)
	stream := &raceProbeStream{}
	s.SetTaskStream(stream)
	s.EnableDockerStream(stream, false)
	now := time.Now()
	send := func(seq uint64, p *pb.DockerReport) bool {
		now = now.Add(time.Second)
		if p != nil {
			p.Sampled = now.Unix()
		}
		return s.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Payload: dockerPayload(t, p), Successful: p != nil}, now)
	}
	beat := func(seq uint64, age uint32, poll bool) bool {
		now = now.Add(20 * time.Second)
		return s.ReceiveDocker(stream, &pb.TaskResult{Type: TaskTypeKeepalive, Payload: dockerPayload(t, &pb.DockerHeartbeat{Sequence: seq, Age: age, Polling: poll})}, now)
	}
	view := func() DockerInventory { return s.DockerInventory(now) }
	a := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "one", Image: "repo:1", State: "running"}
	b := &pb.DockerRow{Id: strings.Repeat("b", 64), Name: "two", Image: "repo:1", State: "exited"}
	full := &pb.DockerReport{Full: true, Rows: []*pb.DockerRow{a}}
	require.False(t, send(1, full))
	version := view().Version
	require.NotEmpty(t, version)
	for range 10 {
		require.False(t, beat(1, 20, false))
	}
	require.Equal(t, "ready", view().Status)
	require.Equal(t, version, view().Version)
	beat(1, 361, true)
	require.Equal(t, "stale", view().Status)
	require.True(t, view().Polling)
	beat(1, 1, false)
	require.Equal(t, "ready", view().Status)
	require.False(t, send(2, &pb.DockerReport{Rows: []*pb.DockerRow{b}}))
	require.NotEqual(t, version, view().Version)
	require.Len(t, view().Containers, 2)
	require.False(t, send(1, full))
	require.Len(t, view().Containers, 2)
	require.True(t, send(4, &pb.DockerReport{Removed: []string{a.Id}}))
	require.Equal(t, "error", view().Status)
	require.Len(t, view().Containers, 2)
	require.False(t, send(3, &pb.DockerReport{Removed: []string{b.Id}}))
	require.Len(t, view().Containers, 2)
	require.True(t, beat(4, 1, false))
	require.False(t, send(5, full))
	require.Equal(t, "ready", view().Status)
	require.Len(t, view().Containers, 1)
	require.False(t, send(6, nil))
	require.Equal(t, "error", view().Status)
	require.False(t, send(7, full))
	require.Equal(t, "ready", view().Status)
	require.True(t, beat(8, 1, false))
	require.False(t, send(9, &pb.DockerReport{Full: true, Rows: []*pb.DockerRow{}}))
	require.Empty(t, view().Containers)
	require.NotNil(t, view().Containers)
	require.False(t, send(10, &pb.DockerReport{Removed: []string{b.Id}}))
	require.Equal(t, "error", view().Status)
	require.False(t, send(11, full))
	before := view()
	require.False(t, send(12, &pb.DockerReport{Removed: []string{a.Id}, Rows: []*pb.DockerRow{a}}))
	require.Equal(t, before.Containers, view().Containers)
	s.SetTaskStream(&raceProbeStream{})
	require.False(t, send(13, full))
	require.Nil(t, view().Containers)
}

func dockerPayload(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func TestDockerClockLossRequiresFullEvidence(t *testing.T) {
	now := time.Unix(100, 0)
	var snap dockerSnapshot
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "app", Image: "repo", State: "running", Started: 90, Restarts: "95"}
	send := func(stamp int64, full bool) {
		p := &pb.DockerReport{Sampled: stamp, Full: full, Epoch: 4}
		if full {
			p.Epoch = 4
			p.Rows = []*pb.DockerRow{row}
		}
		snap.receive(&pb.TaskResult{Id: snap.seq + 1, Successful: true, Payload: dockerPayload(t, p)}, now)
		require.Equal(t, "ready", snap.Status)
	}
	for _, stamp := range []int64{0, 89, 111} {
		send(90, true)
		require.EqualValues(t, 4, snap.EventEpoch)
		require.EqualValues(t, 90, snap.Containers[0].Started)
		send(stamp, false)
		loss := snap.EventLoss
		require.NotZero(t, loss)
		require.Zero(t, snap.EventEpoch)
		require.Zero(t, snap.Containers[0].Started)
		require.Empty(t, snap.Containers[0].Restarts)
		send(100, false)
		require.Zero(t, snap.EventEpoch)
		send(110, true)
		require.Equal(t, loss, snap.EventLoss)
		require.EqualValues(t, 4, snap.EventEpoch)
		require.Equal(t, "95", snap.Containers[0].Restarts)
	}
}

func TestDockerFailureAcrossGapAndClockCorrection(t *testing.T) {
	s := &Server{}
	InitServer(s)
	stream := &raceProbeStream{}
	s.SetTaskStream(stream)
	s.EnableDockerStream(stream, false)
	now := time.Now()
	send := func(n uint64, p *pb.DockerReport) bool {
		now = now.Add(time.Second)
		return s.ReceiveDocker(stream, &pb.TaskResult{Id: n, Successful: p.Failure == "", Type: 0x444f4302, Payload: dockerPayload(t, p)}, now)
	}
	full := func() *pb.DockerReport { return &pb.DockerReport{Full: true, Epoch: 9, Sampled: now.Unix()} }
	send(1, full())
	send(3, &pb.DockerReport{Failure: "engine"})
	for range 9 {
		now = now.Add(20 * time.Second)
		s.ReceiveDocker(stream, &pb.TaskResult{Type: TaskTypeKeepalive, Payload: dockerPayload(t, &pb.DockerHeartbeat{Sequence: 3})}, now)
		require.True(t, s.DockerInventory(now).EngineDown)
	}
	send(2, full())
	require.True(t, s.DockerInventory(now).EngineDown)
	send(4, &pb.DockerReport{Sampled: now.Unix()})
	require.NotEqual(t, "ready", s.DockerInventory(now).Status)
	send(5, full())
	send(6, &pb.DockerReport{Sampled: now.Unix() - 15})
	require.Zero(t, s.DockerInventory(now).EventEpoch)
	now = now.Add(6 * time.Second)
	require.True(t, send(7, &pb.DockerReport{Sampled: now.Unix()}))
	require.False(t, send(8, &pb.DockerReport{Sampled: now.Unix()}))
	require.False(t, send(9, full()))
	require.EqualValues(t, 9, s.DockerInventory(now).EventEpoch)
}

func TestDockerInterruptionsBeforeAlertTick(t *testing.T) {
	var snap dockerSnapshot
	now := time.Now()
	row := &pb.DockerRow{Id: strings.Repeat("b", 64), Name: "api", Image: "api", State: "running", Health: "unhealthy"}
	send := func(n uint64, rows ...*pb.DockerRow) {
		snap.receive(&pb.TaskResult{Id: n, Successful: true, Payload: dockerPayload(t, &pb.DockerReport{Sampled: now.Unix(), Full: true, Rows: rows})}, now)
	}
	send(1, row)
	send(2, row)
	require.EqualValues(t, 1, snap.Containers[0].AlertRevision)
	row.Health = "healthy"
	send(3, row)
	row.Health = "unhealthy"
	send(4, row)
	require.EqualValues(t, 4, snap.Containers[0].AlertRevision)
	send(5)
	v := snap.DockerInventory
	send(6, row)
	send(7)
	require.EqualValues(t, 5, v.LastSeenSeq("api", ""))
	require.EqualValues(t, 7, snap.LastSeenSeq("api", ""))
}

func TestDockerRateLimitAndClockRefresh(t *testing.T) {
	now := time.Unix(1000, 0)
	s := &Server{}
	InitServer(s)
	stream := &raceProbeStream{}
	s.SetTaskStream(stream)
	s.EnableDockerStream(stream, false)
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "app", Image: "test", State: "running", Health: "unhealthy"}
	send := func(seq uint64, offset int64) bool {
		data := dockerPayload(t, &pb.DockerReport{Full: true, Sampled: now.Unix() + offset, Rows: []*pb.DockerRow{row}})
		return s.ReceiveDocker(stream, &pb.TaskResult{Id: seq, Successful: true, Payload: data}, now)
	}
	beat := func(seq uint64) bool {
		return s.ReceiveDocker(stream, &pb.TaskResult{Type: TaskTypeKeepalive, Payload: dockerPayload(t, &pb.DockerHeartbeat{Sequence: seq})}, now)
	}
	send(1, -1)
	now = now.Add(50 * time.Millisecond)
	row.Health = "healthy"
	require.False(t, send(1, 0))
	require.Equal(t, "ready", s.DockerInventory(now).Status)
	assert.True(t, send(2, 0))
	assert.NotEqual(t, "ready", s.DockerInventory(now.Add(3*time.Second)).Status)
	require.False(t, send(3, 0))
	now = now.Add(time.Second)
	send(4, 0)
	require.Equal(t, "healthy", s.DockerInventory(now).Containers[0].Health)

	row.Crash = true
	sendSkew := func(seq uint64) {
		now = now.Add(time.Second)
		send(seq, -15)
		require.False(t, s.DockerInventory(now).Containers[0].Crash)
	}
	sendSkew(5)
	now = now.Add(20 * time.Second)
	assert.True(t, beat(5))
	require.False(t, beat(5))
	sendSkew(6)
	now = now.Add(6 * time.Second)
	require.False(t, beat(6))
	now = now.Add(5 * time.Minute)
	assert.True(t, beat(6))
	now = now.Add(time.Second)
	row.Started = now.Unix() + 3
	send(7, 3)
	now = now.Add(6 * time.Minute)
	require.False(t, beat(7))
	got := s.DockerInventory(now).Containers[0]
	require.True(t, got.Crash)
	require.Equal(t, row.Started, got.Started)
}
