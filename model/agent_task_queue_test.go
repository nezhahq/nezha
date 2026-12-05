package model

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// setAgentTaskQueueCapacitiesForTest changes the capacities used by streams
// published afterwards and restores the defaults when the test ends.
func setAgentTaskQueueCapacitiesForTest(t *testing.T, conf AgentTaskQueueConf) {
	t.Helper()
	SetAgentTaskQueueCapacities(conf)
	t.Cleanup(func() { SetAgentTaskQueueCapacities(AgentTaskQueueConf{}) })
}

// captureAgentTaskLogs records the delivery logs of streams published
// afterwards, with short aggregation windows.
type capturedAgentTaskLogs struct {
	mu    sync.Mutex
	lines []string
}

func (c *capturedAgentTaskLogs) printf(format string, v ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(format, v...))
}

func (c *capturedAgentTaskLogs) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func captureAgentTaskLogs(t *testing.T, burst, interval time.Duration) *capturedAgentTaskLogs {
	t.Helper()
	captured := &capturedAgentTaskLogs{}
	prevLogf, prevBurst, prevInterval := agentTaskLogf, agentTaskLogBurstDelay, agentTaskLogInterval
	agentTaskLogf, agentTaskLogBurstDelay, agentTaskLogInterval = captured.printf, burst, interval
	t.Cleanup(func() {
		agentTaskLogf, agentTaskLogBurstDelay, agentTaskLogInterval = prevLogf, prevBurst, prevInterval
	})
	return captured
}

// gatedTaskStream blocks the first Send until release is closed and records
// the Data of every sent task in order.
type gatedTaskStream struct {
	pb.NezhaService_RequestTaskServer
	ctx     context.Context
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	sent    []string
}

func newGatedTaskStream() *gatedTaskStream {
	return &gatedTaskStream{ctx: context.Background(), entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *gatedTaskStream) Context() context.Context { return s.ctx }
func (s *gatedTaskStream) Send(task *pb.Task) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, task.GetData())
	return nil
}

func (s *gatedTaskStream) sentData() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

func waitQueueIdle(t *testing.T, server *Server) {
	t.Helper()
	require.Eventually(t, func() bool {
		holder := server.taskStream.Load()
		holder.queueMu.Lock()
		defer holder.queueMu.Unlock()
		return !holder.queueRunning
	}, 3*time.Second, time.Millisecond)
}

type loopbackTaskService struct {
	pb.UnimplementedNezhaServiceServer
	ready chan *Server
}

func (svc *loopbackTaskService) RequestTask(stream pb.NezhaService_RequestTaskServer) error {
	server := &Server{}
	server.SetTaskStream(stream)
	svc.ready <- server
	<-stream.Context().Done()
	return nil
}

// dispatchBurstOverGRPC connects agents over a real gRPC loopback connection,
// queues one probe per service for each of them the way DispatchTask does in
// one wave, and returns how many were rejected as full once all accepted
// tasks have arrived.
func dispatchBurstOverGRPC(t *testing.T, agents, services int) (full int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	svc := &loopbackTaskService{ready: make(chan *Server, agents)}
	grpcServer := grpc.NewServer()
	pb.RegisterNezhaServiceServer(grpcServer, svc)
	go grpcServer.Serve(listener)
	defer grpcServer.Stop()

	var received atomic.Int64
	servers := make([]*Server, 0, agents)
	for range agents {
		conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer conn.Close()
		stream, err := pb.NewNezhaServiceClient(conn).RequestTask(context.Background())
		require.NoError(t, err)
		go func() {
			// Like the agent, never block the receive loop on task execution.
			for {
				if _, err := stream.Recv(); err != nil {
					return
				}
				received.Add(1)
			}
		}()
		servers = append(servers, <-svc.ready)
	}

	probe := &pb.Task{Id: 1, Type: TaskTypeTCPPing, Data: "192.0.2.10:443"}
	admit := func() (func(), error) { return func() {}, nil }
	for range services {
		for _, server := range servers {
			if err := server.QueueTaskGuarded(probe, admit); err != nil {
				require.ErrorIs(t, err, ErrTaskQueueFull)
				full++
			}
		}
	}
	want := int64(agents*services - full)
	require.Eventually(t, func() bool { return received.Load() == want }, 5*time.Second, time.Millisecond)
	return full
}

func TestAgentTaskQueueDeliversSameSecondProbeWave(t *testing.T) {
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	// 71 probes covering 18 agents fire in the same second.
	require.Zero(t, dispatchBurstOverGRPC(t, 18, 71), "the default probe queue must hold a whole wave")
}

func TestAgentTaskQueueFullReportsQueueAndKeepsOtherQueuesOpen(t *testing.T) {
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity, CommandCapacity: MinAgentCommandQueueCapacity})
	stream := newGatedTaskStream()
	server := &Server{}
	server.SetTaskStream(stream)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing, Data: "in-flight"}))
	<-stream.entered

	for range MinAgentProbeQueueCapacity {
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	}
	err := server.QueueTask(&pb.Task{Type: TaskTypeHTTPGet})
	require.ErrorIs(t, err, ErrTaskQueueFull)
	var full *AgentTaskQueueFullError
	require.ErrorAs(t, err, &full)
	require.Equal(t, AgentTaskQueueFullError{Queue: "probe", Depth: MinAgentProbeQueueCapacity, Capacity: MinAgentProbeQueueCapacity}, *full)

	// A probe burst never pushes out commands or keepalives.
	for range MinAgentCommandQueueCapacity {
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeCommand}))
	}
	err = server.QueueTask(&pb.Task{Type: TaskTypeCommand})
	require.ErrorAs(t, err, &full)
	require.Equal(t, AgentTaskQueueFullError{Queue: "command", Depth: MinAgentCommandQueueCapacity, Capacity: MinAgentCommandQueueCapacity}, *full)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeKeepalive}))

	close(stream.release)
	waitQueueIdle(t, server)
	require.Len(t, stream.sentData(), 1+MinAgentProbeQueueCapacity+MinAgentCommandQueueCapacity+1)
}

func TestAgentTaskQueueSendsKeepaliveThenCommandsThenProbes(t *testing.T) {
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	stream := newGatedTaskStream()
	server := &Server{}
	server.SetTaskStream(stream)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing, Data: "in-flight"}))
	<-stream.entered

	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing, Data: "probe-1"}))
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeCommand, Data: "command-1"}))
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeICMPPing, Data: "probe-2"}))
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeKeepalive, Data: "keepalive"}))
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeCommand, Data: "command-2"}))

	close(stream.release)
	waitQueueIdle(t, server)
	require.Equal(t, []string{"in-flight", "keepalive", "command-1", "command-2", "probe-1", "probe-2"}, stream.sentData())
}

func TestAgentTaskQueueCoalescesPendingKeepalives(t *testing.T) {
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	stream := newGatedTaskStream()
	server := &Server{}
	server.SetTaskStream(stream)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing, Data: "in-flight"}))
	<-stream.entered
	for range 5 {
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeKeepalive, Data: "keepalive"}))
	}
	close(stream.release)
	waitQueueIdle(t, server)
	require.Equal(t, []string{"in-flight", "keepalive"}, stream.sentData())

	// Once sent, the next keepalive is queued again.
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeKeepalive, Data: "keepalive"}))
	waitQueueIdle(t, server)
	require.Equal(t, []string{"in-flight", "keepalive", "keepalive"}, stream.sentData())
}

func TestAgentTaskQueueStallFailsEveryQueueAndLogsOnce(t *testing.T) {
	logs := captureAgentTaskLogs(t, time.Hour, time.Hour)
	stream := &stalledTaskStream{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(stream.release)
	server := &Server{}
	server.ID = 7
	server.SetTaskStream(stream)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	<-stream.entered

	admitted := make(chan struct{}, 8)
	admit := func() (func(), error) { admitted <- struct{}{}; return func() {}, nil }
	require.NoError(t, server.QueueTaskGuarded(&pb.Task{Type: TaskTypeCommand}, admit))
	require.NoError(t, server.QueueTaskGuarded(&pb.Task{Type: TaskTypeTCPPing}, admit))
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeKeepalive}))

	select {
	case <-server.taskStream.Load().failed:
	case <-time.After(3 * time.Second):
		t.Fatal("a send stuck past its deadline did not condemn the stream")
	}
	waitQueueIdle(t, server)
	require.EqualValues(t, 1, stream.sent.Load(), "queued tasks must not be sent on a stalled stream")
	require.Empty(t, admitted, "queued tasks must not be admitted on a stalled stream")
	for _, task := range []*pb.Task{{Type: TaskTypeKeepalive}, {Type: TaskTypeCommand}, {Type: TaskTypeTCPPing}} {
		require.ErrorIs(t, server.QueueTask(task), ErrTaskStreamStalled)
	}
	lines := logs.snapshot()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "agent task stream to server=7 stalled")
}

func TestAgentTaskQueueFullLogIsAggregatedPerQueue(t *testing.T) {
	logs := captureAgentTaskLogs(t, 50*time.Millisecond, 300*time.Millisecond)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity})
	stream := newGatedTaskStream()
	defer close(stream.release)
	server := &Server{}
	server.ID = 12
	server.SetTaskStream(stream)
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	<-stream.entered
	for range MinAgentProbeQueueCapacity {
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	}

	for range 10 {
		require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	}
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 1 }, 200*time.Millisecond, time.Millisecond)
	first := logs.snapshot()[0]
	for _, want := range []string{
		"agent task queue full: server=12 queue=probe depth=16/16, dropped 10 task(s) in the last 1s",
		"agent_task_queue.probe_capacity", "NZ_AGENTTASKQUEUE_PROBECAPACITY", "restart the dashboard",
	} {
		require.Contains(t, first, want)
	}

	// Later drops wait for the interval and are reported together.
	for range 5 {
		require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	}
	time.Sleep(100 * time.Millisecond)
	require.Len(t, logs.snapshot(), 1, "a second line within the interval would flood the log")
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 2 }, 500*time.Millisecond, time.Millisecond)
	require.Contains(t, logs.snapshot()[1], "dropped 5 task(s)")
}

func TestAgentTaskQueueFullLogKeepsWindowAcrossReconnects(t *testing.T) {
	logs := captureAgentTaskLogs(t, 50*time.Millisecond, 300*time.Millisecond)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity})
	server := &Server{}
	server.ID = 21
	var streams []*gatedTaskStream
	defer func() {
		for _, stream := range streams {
			close(stream.release)
		}
	}()
	// connect publishes a new stream for the same server, fills its probe
	// queue and drops one more probe.
	connect := func() {
		stream := newGatedTaskStream()
		streams = append(streams, stream)
		server.SetTaskStream(stream)
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
		<-stream.entered
		for range MinAgentProbeQueueCapacity {
			require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
		}
		require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	}

	// The summary still pending for the old stream also covers the new one.
	connect()
	connect()
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 1 }, 200*time.Millisecond, time.Millisecond)
	require.Contains(t, logs.snapshot()[0], "server=21 queue=probe depth=16/16, dropped 2 task(s)")

	// A reconnect after the line was written does not open a new window.
	connect()
	time.Sleep(100 * time.Millisecond)
	require.Len(t, logs.snapshot(), 1, "a reconnecting agent must not bypass the rate limit")
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 2 }, 500*time.Millisecond, time.Millisecond)
	require.Contains(t, logs.snapshot()[1], "server=21 queue=probe depth=16/16, dropped 1 task(s)")
}

// fillProbeQueue holds one probe in Send and fills the probe queue behind it.
func fillProbeQueue(t *testing.T, server *Server, stream *gatedTaskStream) {
	t.Helper()
	require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	<-stream.entered
	for range MinAgentProbeQueueCapacity {
		require.NoError(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}))
	}
}

func agentTaskLogStateOf(server *Server) *agentTaskLogState {
	if slot := server.taskLogs.Load(); slot != nil {
		return slot.state.Load()
	}
	return nil
}

func TestAgentTaskLogStateIsAllocatedOnFirstLog(t *testing.T) {
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity})
	stream := newGatedTaskStream()
	defer close(stream.release)
	server := &Server{}
	server.SetTaskStream(stream)
	fillProbeQueue(t, server, stream)
	require.Nil(t, agentTaskLogStateOf(server), "a server with nothing to log must not hold log state")
	require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	require.NotNil(t, agentTaskLogStateOf(server))
}

func TestAgentTaskLogStateFollowsServerCopies(t *testing.T) {
	logs := captureAgentTaskLogs(t, 50*time.Millisecond, time.Hour)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity})
	first, second := newGatedTaskStream(), newGatedTaskStream()
	defer close(first.release)
	defer close(second.release)
	server := &Server{}
	server.ID = 33
	server.SetTaskStream(first)
	fillProbeQueue(t, server, first)
	require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)

	// Editing a server replaces its object; the agent then reconnects to the copy.
	edited := &Server{}
	edited.ID = 33
	edited.CopyFromRunningServer(server)
	edited.SetTaskStream(second)
	fillProbeQueue(t, edited, second)
	require.ErrorIs(t, edited.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	require.Same(t, agentTaskLogStateOf(server), agentTaskLogStateOf(edited))
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 1 }, time.Second, time.Millisecond)
	require.Contains(t, logs.snapshot()[0], "server=33 queue=probe depth=16/16, dropped 2 task(s)")
}

// A deleted server's object can still be reached through its live stream and
// keep logging there, but nothing global keeps its log state: it is freed with
// the object once the stream is gone, after any scheduled summary is written.
func TestAgentTaskLogStateIsFreedWithItsServer(t *testing.T) {
	logs := captureAgentTaskLogs(t, 10*time.Millisecond, 50*time.Millisecond)
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: MinAgentProbeQueueCapacity})
	stream := newGatedTaskStream()
	server := &Server{}
	server.ID = 41
	server.SetTaskStream(stream)
	fillProbeQueue(t, server, stream)
	require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 1 }, time.Second, time.Millisecond)

	// After deletion the old object's stream drops again: still reported, once.
	require.ErrorIs(t, server.QueueTask(&pb.Task{Type: TaskTypeTCPPing}), ErrTaskQueueFull)
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 2 }, time.Second, time.Millisecond)
	require.Contains(t, logs.snapshot()[1], "server=41 queue=probe depth=16/16, dropped 1 task(s)")

	state := weak.Make(agentTaskLogStateOf(server))
	close(stream.release)
	waitQueueIdle(t, server)
	server.SetTaskStream(nil)
	server, stream = nil, nil
	require.Eventually(t, func() bool {
		runtime.GC()
		return state.Value() == nil
	}, 5*time.Second, 10*time.Millisecond, "log state must not outlive its server")
}

func TestAgentTaskLogMessages(t *testing.T) {
	command := agentTaskLogMessage(3, agentTaskQueueCommand, agentTaskLogFull, 32, 4, 61*time.Second, nil)
	require.Equal(t, "NEZHA>> agent task queue full: server=3 queue=command depth=32/32, dropped 4 task(s) in the last 1m1s. Scheduled commands that fire at the same moment exceed the per-agent queue; raise agent_task_queue.command_capacity in config.yaml (or NZ_AGENTTASKQUEUE_COMMANDCAPACITY) and restart the dashboard.", command)

	timeout := agentTaskLogMessage(3, agentTaskQueueProbe, agentTaskLogTimeout, 256, 7, 200*time.Millisecond, context.DeadlineExceeded)
	require.Equal(t, "NEZHA>> agent task delivery to server=3 timed out (queue=probe, 7 task(s) in the last 1s); the dashboard could not send within 1s. This usually means the dashboard host is overloaded or the agent connection is stalling; increasing the queue capacity will not help.", timeout)

	failed := agentTaskLogMessage(3, agentTaskQueueCommand, agentTaskLogFailed, 32, 2, 3*time.Second, errors.New("server access denied"))
	require.Equal(t, "NEZHA>> agent task delivery to server=3 failed (queue=command, 2 task(s) in the last 3s): server access denied", failed)
}

func TestAgentTaskDeliveryFailuresAreLogged(t *testing.T) {
	logs := captureAgentTaskLogs(t, 20*time.Millisecond, time.Hour)
	stream := newGatedTaskStream()
	close(stream.release)
	server := &Server{}
	server.ID = 5
	server.SetTaskStream(stream)
	deny := func() (func(), error) { return nil, errors.New("server access denied") }
	require.NoError(t, server.QueueTaskGuarded(&pb.Task{Type: TaskTypeCommand}, deny))
	require.NoError(t, server.QueueTaskGuarded(&pb.Task{Type: TaskTypeCommand}, deny))
	require.Eventually(t, func() bool { return len(logs.snapshot()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, "NEZHA>> agent task delivery to server=5 failed (queue=command, 2 task(s) in the last 1s): server access denied", logs.snapshot()[0])
	require.Empty(t, stream.sentData())
}

func TestAgentTaskQueueConfig(t *testing.T) {
	for _, tc := range []struct {
		name         string
		yaml         string
		env          map[string]string
		probe, cmd   int
		errFragments []string
	}{
		{name: "UnsetUsesDefaults", probe: 256, cmd: 32},
		{name: "ZeroUsesDefaults", yaml: "agent_task_queue:\n  probe_capacity: 0\n  command_capacity: 0\n", probe: 256, cmd: 32},
		{name: "Bounds", yaml: "agent_task_queue:\n  probe_capacity: 16\n  command_capacity: 1024\n", probe: 16, cmd: 1024},
		{name: "Environment", env: map[string]string{"NZ_AGENTTASKQUEUE_PROBECAPACITY": "512", "NZ_AGENTTASKQUEUE_COMMANDCAPACITY": "4"}, probe: 512, cmd: 4},
		{name: "ProbeTooLarge", yaml: "agent_task_queue:\n  probe_capacity: 5000\n",
			errFragments: []string{"agent_task_queue.probe_capacity", "NZ_AGENTTASKQUEUE_PROBECAPACITY", "5000", "16-4096", "default 256"}},
		{name: "ProbeBelowOldCapacity", yaml: "agent_task_queue:\n  probe_capacity: 15\n",
			errFragments: []string{"agent_task_queue.probe_capacity", "16-4096"}},
		{name: "NegativeCommand", yaml: "agent_task_queue:\n  command_capacity: -1\n",
			errFragments: []string{"agent_task_queue.command_capacity", "NZ_AGENTTASKQUEUE_COMMANDCAPACITY", "4-1024", "default 32"}},
		{name: "FractionAboveRange", yaml: "agent_task_queue:\n  probe_capacity: 4096.5\n",
			errFragments: []string{"agent_task_queue.probe_capacity", "NZ_AGENTTASKQUEUE_PROBECAPACITY", "4096.5", "not an integer", "16-4096"}},
		{name: "FractionNearZero", yaml: "agent_task_queue:\n  command_capacity: 0.5\n",
			errFragments: []string{"agent_task_queue.command_capacity", "NZ_AGENTTASKQUEUE_COMMANDCAPACITY", "0.5", "not an integer", "4-1024"}},
		{name: "FractionInRange", yaml: "agent_task_queue:\n  probe_capacity: 512.25\n",
			errFragments: []string{"agent_task_queue.probe_capacity", "512.25", "not an integer"}},
		{name: "EnvironmentFraction", env: map[string]string{"NZ_AGENTTASKQUEUE_PROBECAPACITY": "256.5"},
			errFragments: []string{"agent_task_queue.probe_capacity", "NZ_AGENTTASKQUEUE_PROBECAPACITY", "256.5", "not an integer"}},
		{name: "EnvironmentNotANumber", env: map[string]string{"NZ_AGENTTASKQUEUE_COMMANDCAPACITY": "many"},
			errFragments: []string{"agent_task_queue.command_capacity", "NZ_AGENTTASKQUEUE_COMMANDCAPACITY", "not an integer"}},
		{name: "WholeFloat", yaml: "agent_task_queue:\n  probe_capacity: 1024.0\n", probe: 1024, cmd: 32},
		{name: "EmptyValue", yaml: "agent_task_queue:\n  probe_capacity:\n", probe: 256, cmd: 32},
		{name: "EnvironmentTooLarge", env: map[string]string{"NZ_AGENTTASKQUEUE_COMMANDCAPACITY": "2048"},
			errFragments: []string{"agent_task_queue.command_capacity", "NZ_AGENTTASKQUEUE_COMMANDCAPACITY", "2048"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			c := &Config{}
			err := c.Read(newTempConfig(t, "agent_secret_key: none\n"+tc.yaml), nil)
			if tc.errFragments != nil {
				require.Error(t, err, "an out-of-range capacity must stop the dashboard from starting")
				for _, fragment := range tc.errFragments {
					require.Contains(t, err.Error(), fragment)
				}
				return
			}
			require.NoError(t, err)
			probe, cmd := c.AgentTaskQueue.Capacities()
			require.Equal(t, tc.probe, probe)
			require.Equal(t, tc.cmd, cmd)
		})
	}
}

func TestAgentTaskQueueConfigSurvivesSave(t *testing.T) {
	file := newTempConfig(t, "agent_secret_key: none\nagent_task_queue:\n  probe_capacity: 1024\n")
	c := &Config{}
	require.NoError(t, c.Read(file, nil))
	require.NoError(t, c.Save())
	reread := &Config{}
	require.NoError(t, reread.Read(file, nil))
	require.Equal(t, AgentTaskQueueConf{ProbeCapacity: 1024}, reread.AgentTaskQueue)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(data), "command_capacity", "an unset capacity must stay unset so later default changes apply")
}

func TestSetAgentTaskQueueCapacitiesAppliesToNewStreams(t *testing.T) {
	setAgentTaskQueueCapacitiesForTest(t, AgentTaskQueueConf{ProbeCapacity: 100, CommandCapacity: 10})
	server := &Server{}
	server.SetTaskStream(newGatedTaskStream())
	holder := server.taskStream.Load()
	require.Equal(t, 1, holder.queues[agentTaskQueueKeepalive].capacity)
	require.Equal(t, 10, holder.queues[agentTaskQueueCommand].capacity)
	require.Equal(t, 100, holder.queues[agentTaskQueueProbe].capacity)
}

// TestAgentTaskQueueMemoryWhenFull measures the heap held by full probe queues:
// every agent's queue holds the default 256 probes while its first send is
// blocked. The result is documented for operators sizing probe_capacity.
// DispatchTask builds one probe per service and queues a clone per agent;
// a clone shares the immutable target string, so the queue costs the same
// for long and short targets.
func TestAgentTaskQueueMemoryWhenFull(t *testing.T) {
	if testing.Short() {
		t.Skip("memory measurement")
	}
	captureAgentTaskLogs(t, time.Hour, time.Hour)
	const agents = 100
	for _, tc := range []struct {
		name   string
		target string
		limit  int64 // bytes per agent connection
	}{
		{name: "TypicalTarget", target: "203.0.113.10:443", limit: 256 << 10},
		{name: "MaximumTarget", target: strings.Repeat("a", MaxServiceTargetBytes), limit: 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streams := make([]*gatedTaskStream, agents)
			servers := make([]*Server, agents)
			for i := range agents {
				streams[i] = newGatedTaskStream()
				servers[i] = &Server{}
				servers[i].SetTaskStream(streams[i])
			}
			probe := &pb.Task{Id: 1, Type: TaskTypeTCPPing, Data: tc.target}
			before := heapInUse()
			for i, server := range servers {
				require.NoError(t, server.QueueTask(probe)) // held in Send
				<-streams[i].entered
				for range DefaultAgentProbeQueueCapacity {
					require.NoError(t, server.QueueTask(probe))
				}
				require.ErrorIs(t, server.QueueTask(probe), ErrTaskQueueFull)
			}
			perAgent := (heapInUse() - before) / agents
			t.Logf("full probe queue (%d tasks, target %d bytes): %.1f KiB per agent connection", DefaultAgentProbeQueueCapacity, len(tc.target), float64(perAgent)/1024)
			require.Less(t, perAgent, tc.limit)
			for i, stream := range streams {
				close(stream.release)
				waitQueueIdle(t, servers[i])
			}
		})
	}
}

func heapInUse() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}
