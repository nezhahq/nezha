package model

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/nezhahq/nezha/proto"
	protobuf "google.golang.org/protobuf/proto"
)

const agentTaskSendTimeout = time.Second

var ErrTaskStreamStalled = errors.New("agent task stream stalled; reconnect required")
var ErrTaskQueueFull = errors.New("agent task queue is full")

// agentTaskQueueKind is one of the bounded per-connection queues. The drain
// worker always sends from the lowest kind that has work, so keepalives and
// scheduled commands are never stuck behind a burst of monitoring probes.
type agentTaskQueueKind int

const (
	agentTaskQueueKeepalive agentTaskQueueKind = iota
	agentTaskQueueCommand
	agentTaskQueueProbe
	agentTaskQueueKindCount
)

func agentTaskQueueKindOf(taskType uint64) agentTaskQueueKind {
	switch taskType {
	case TaskTypeKeepalive:
		return agentTaskQueueKeepalive
	case TaskTypeCommand:
		return agentTaskQueueCommand
	default:
		return agentTaskQueueProbe
	}
}

func (k agentTaskQueueKind) String() string {
	switch k {
	case agentTaskQueueKeepalive:
		return "keepalive"
	case agentTaskQueueCommand:
		return "command"
	default:
		return "probe"
	}
}

// Capacities picked up by every new task stream; SetAgentTaskQueueCapacities
// changes them once at startup. A pending keepalive coalesces new ones, so its
// queue always holds at most one task.
var (
	agentProbeQueueCapacity   atomic.Int64
	agentCommandQueueCapacity atomic.Int64
)

func init() {
	agentProbeQueueCapacity.Store(DefaultAgentProbeQueueCapacity)
	agentCommandQueueCapacity.Store(DefaultAgentCommandQueueCapacity)
}

// SetAgentTaskQueueCapacities applies a validated configuration to the task
// streams of agents that connect afterwards. Zero values select the defaults.
func SetAgentTaskQueueCapacities(conf AgentTaskQueueConf) {
	probe, command := conf.Capacities()
	agentProbeQueueCapacity.Store(int64(probe))
	agentCommandQueueCapacity.Store(int64(command))
}

// AgentTaskQueueFullError reports which queue rejected a task. It matches
// ErrTaskQueueFull with errors.Is.
type AgentTaskQueueFullError struct {
	Queue    string
	Depth    int
	Capacity int
}

func (e *AgentTaskQueueFullError) Error() string {
	return fmt.Sprintf("agent task queue is full (queue=%s depth=%d/%d)", e.Queue, e.Depth, e.Capacity)
}

func (e *AgentTaskQueueFullError) Is(target error) bool { return target == ErrTaskQueueFull }

type queuedAgentTask struct {
	task     *pb.Task
	deadline time.Time
	admit    func() (func(), error)
}

type agentTaskQueue struct {
	items    []queuedAgentTask
	capacity int
}

type agentTaskQueues [agentTaskQueueKindCount]agentTaskQueue

// Delivery problems are logged per connection and queue, aggregated: the first
// event is reported after agentTaskLogBurstDelay so a whole dispatch wave lands
// in one line, later ones at most once per agentTaskLogInterval.
type agentTaskLogKind int

const (
	agentTaskLogFull agentTaskLogKind = iota
	agentTaskLogTimeout
	agentTaskLogFailed
	agentTaskLogKindCount
)

var (
	agentTaskLogBurstDelay = time.Second
	agentTaskLogInterval   = time.Minute
	agentTaskLogf          = log.Printf
)

type agentTaskLogBucket struct {
	pending   int
	capacity  int
	since     time.Time
	lastLog   time.Time
	scheduled bool
	lastErr   error
}

// record counts one event and reports whether the caller must schedule the
// flush, and after how long. The caller holds queueMu.
func (b *agentTaskLogBucket) record(now time.Time, err error, capacity int, burstDelay, interval time.Duration) (time.Duration, bool) {
	if b.pending == 0 {
		b.since = now
	}
	b.pending++
	b.lastErr = err
	b.capacity = capacity
	if b.scheduled {
		return 0, false
	}
	b.scheduled = true
	delay := burstDelay
	if !b.lastLog.IsZero() {
		if wait := b.lastLog.Add(interval).Sub(now); wait > delay {
			delay = wait
		}
	}
	return delay, true
}

func (b *agentTaskLogBucket) take(now time.Time) (int, int, time.Duration, error) {
	count, capacity, window, err := b.pending, b.capacity, now.Sub(b.since), b.lastErr
	b.pending, b.scheduled, b.lastErr = 0, false, nil
	b.lastLog = now
	return count, capacity, window, err
}

// agentTaskLogState holds the log aggregation of one server. It lives on the
// *Server (through agentTaskLogSlot) rather than on a task stream, so an agent
// that reconnects keeps its rate-limit window and a summary still pending for
// the previous stream is merged into the same line. It is created only when
// the server first has something to log. Nothing global refers to it: once a
// deleted server's object and its last stream are gone, it is garbage like
// the rest of that server's runtime state.
type agentTaskLogState struct {
	mu      sync.Mutex
	buckets [agentTaskQueueKindCount][agentTaskLogKindCount]agentTaskLogBucket
}

// agentTaskLogSlot is shared by every task stream of one server, including
// across the *Server copies made by CopyFromRunningServer.
type agentTaskLogSlot struct {
	state atomic.Pointer[agentTaskLogState]
}

func (slot *agentTaskLogSlot) get() *agentTaskLogState {
	if state := slot.state.Load(); state != nil {
		return state
	}
	slot.state.CompareAndSwap(nil, &agentTaskLogState{})
	return slot.state.Load()
}

func (s *Server) agentTaskLogSlot() *agentTaskLogSlot {
	if slot := s.taskLogs.Load(); slot != nil {
		return slot
	}
	s.taskLogs.CompareAndSwap(nil, &agentTaskLogSlot{})
	return s.taskLogs.Load()
}

func newTaskStreamHolder(stream pb.NezhaService_RequestTaskServer, serverID uint64, logs *agentTaskLogSlot) *taskStreamHolder {
	holder := &taskStreamHolder{
		s:          stream,
		sendPermit: make(chan struct{}, 1),
		failed:     make(chan struct{}),
		serverID:   serverID,
		logs:       logs,
		logf:       agentTaskLogf,
		logBurst:   agentTaskLogBurstDelay,
		logEvery:   agentTaskLogInterval,
	}
	holder.queues[agentTaskQueueKeepalive].capacity = 1
	holder.queues[agentTaskQueueCommand].capacity = int(agentCommandQueueCapacity.Load())
	holder.queues[agentTaskQueueProbe].capacity = int(agentProbeQueueCapacity.Load())
	return holder
}

func (s *Server) TaskStreamFailure(stream pb.NezhaService_RequestTaskServer) <-chan struct{} {
	holder := s.taskStream.Load()
	if holder == nil || holder.s != stream {
		failed := make(chan struct{})
		close(failed)
		return failed
	}
	return holder.failed
}

func (holder *taskStreamHolder) fail() { holder.failOnce.Do(func() { close(holder.failed) }) }

// markStalled fails the stream because a send outlived its deadline. Only the
// call that actually condemns the stream logs, once per stream.
func (holder *taskStreamHolder) markStalled() {
	holder.failOnce.Do(func() {
		close(holder.failed)
		holder.logf("NEZHA>> agent task stream to server=%d stalled: a send did not finish within %s; dropping its queued tasks and closing the stream so the agent reconnects", holder.serverID, agentTaskSendTimeout)
	})
}

func (holder *taskStreamHolder) sendBefore(task *pb.Task, deadline time.Time, admit func() (func(), error)) error {
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case holder.sendPermit <- struct{}{}:
	case <-holder.failed:
		return ErrTaskStreamStalled
	case <-holder.s.Context().Done():
		return holder.s.Context().Err()
	case <-timer.C:
		return context.DeadlineExceeded
	}
	// Never start queued work after expiry or after another send condemned this stream.
	select {
	case <-holder.failed:
		<-holder.sendPermit
		return ErrTaskStreamStalled
	default:
	}
	if !time.Now().Before(deadline) {
		<-holder.sendPermit
		return context.DeadlineExceeded
	}
	done := make(chan error, 1)
	go func() {
		var err error
		if admit != nil {
			var release func()
			release, err = admit()
			if err == nil {
				defer release()
			}
		}
		if err == nil {
			select {
			case <-holder.failed:
				err = ErrTaskStreamStalled
			default:
				if time.Now().Before(deadline) {
					err = holder.s.Send(task)
				} else {
					err = context.DeadlineExceeded
				}
			}
		}
		<-holder.sendPermit
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-holder.s.Context().Done():
		holder.fail()
		return holder.s.Context().Err()
	case <-timer.C:
		// Keep the permit held until Send exits. No second blocked sender can accumulate.
		// RequestTask observes failed and returns, which cancels the underlying transport.
		holder.markStalled()
		return ErrTaskStreamStalled
	}
}

// QueueTask isolates global probe/keepalive/cron fanout from a stalled agent.
// Each connection has one draining worker and bounded queues; idle workers exit.
func (s *Server) QueueTask(task *pb.Task) error {
	return s.QueueTaskGuarded(task, nil)
}

// QueueTaskGuarded rechecks authorization after waiting for the send permit.
// The lease remains held until the underlying send exits, including timeout cleanup.
// It never blocks: a full queue rejects the task with an error matching
// ErrTaskQueueFull, which the queue itself logs.
func (s *Server) QueueTaskGuarded(task *pb.Task, admit func() (func(), error)) error {
	holder := s.taskStream.Load()
	if holder == nil {
		return ErrTaskStreamOffline
	}
	select {
	case <-holder.failed:
		return ErrTaskStreamStalled
	default:
	}
	kind := agentTaskQueueKindOf(task.GetType())
	holder.queueMu.Lock()
	queue := &holder.queues[kind]
	if kind == agentTaskQueueKeepalive && len(queue.items) > 0 {
		// A keepalive already waiting to be sent serves this one too.
		holder.queueMu.Unlock()
		return nil
	}
	if len(queue.items) >= queue.capacity {
		err := &AgentTaskQueueFullError{Queue: kind.String(), Depth: len(queue.items), Capacity: queue.capacity}
		holder.recordLocked(kind, agentTaskLogFull, err)
		holder.queueMu.Unlock()
		return err
	}
	queue.items = append(queue.items, queuedAgentTask{protobuf.Clone(task).(*pb.Task), time.Now().Add(agentTaskSendTimeout), admit})
	if !holder.queueRunning {
		holder.queueRunning = true
		go holder.drainTasks()
	}
	holder.queueMu.Unlock()
	return nil
}

// nextQueuedTaskLocked pops the oldest task of the highest-priority non-empty
// queue. The caller holds queueMu.
func (holder *taskStreamHolder) nextQueuedTaskLocked() (queuedAgentTask, agentTaskQueueKind, bool) {
	for kind := range agentTaskQueueKindCount {
		queue := &holder.queues[kind]
		if len(queue.items) == 0 {
			continue
		}
		next := queue.items[0]
		queue.items[0] = queuedAgentTask{}
		queue.items = queue.items[1:]
		if len(queue.items) == 0 {
			queue.items = nil // release the backing array after a burst
		}
		return next, kind, true
	}
	return queuedAgentTask{}, 0, false
}

func (holder *taskStreamHolder) drainTasks() {
	for {
		holder.queueMu.Lock()
		next, kind, ok := holder.nextQueuedTaskLocked()
		if !ok {
			holder.queueRunning = false
			holder.queueMu.Unlock()
			return
		}
		holder.queueMu.Unlock()
		err := holder.sendBefore(next.task, next.deadline, next.admit)
		switch {
		case err == nil, errors.Is(err, ErrTaskStreamStalled):
			// A stall is reported once by markStalled, not per queued task.
		case errors.Is(err, context.DeadlineExceeded):
			holder.record(kind, agentTaskLogTimeout, err)
		default:
			holder.record(kind, agentTaskLogFailed, err)
		}
	}
}

func (holder *taskStreamHolder) record(kind agentTaskQueueKind, logKind agentTaskLogKind, err error) {
	holder.queueMu.Lock()
	holder.recordLocked(kind, logKind, err)
	holder.queueMu.Unlock()
}

func (holder *taskStreamHolder) recordLocked(kind agentTaskQueueKind, logKind agentTaskLogKind, err error) {
	state := holder.logs.get()
	state.mu.Lock()
	delay, schedule := state.buckets[kind][logKind].record(time.Now(), err, holder.queues[kind].capacity, holder.logBurst, holder.logEvery)
	state.mu.Unlock()
	if schedule {
		serverID, logf := holder.serverID, holder.logf
		time.AfterFunc(delay, func() { state.flush(serverID, kind, logKind, logf) })
	}
}

func (state *agentTaskLogState) flush(serverID uint64, kind agentTaskQueueKind, logKind agentTaskLogKind, logf func(string, ...any)) {
	state.mu.Lock()
	count, capacity, window, err := state.buckets[kind][logKind].take(time.Now())
	state.mu.Unlock()
	if count == 0 {
		return
	}
	logf("%s", agentTaskLogMessage(serverID, kind, logKind, capacity, count, window, err))
}

func agentTaskLogMessage(serverID uint64, kind agentTaskQueueKind, logKind agentTaskLogKind, capacity, count int, window time.Duration, err error) string {
	if window < time.Second {
		window = time.Second
	}
	window = window.Round(time.Second)
	switch logKind {
	case agentTaskLogFull:
		what, key, env := "Tasks", "", ""
		switch kind {
		case agentTaskQueueProbe:
			what, key, env = "Monitoring probes", agentProbeQueueCapacityKey, agentProbeQueueCapacityEnv
		case agentTaskQueueCommand:
			what, key, env = "Scheduled commands", agentCommandQueueCapacityKey, agentCommandQueueCapacityEnv
		}
		msg := fmt.Sprintf("NEZHA>> agent task queue full: server=%d queue=%s depth=%d/%d, dropped %d task(s) in the last %s. %s that fire at the same moment exceed the per-agent queue",
			serverID, kind, capacity, capacity, count, window, what)
		if key != "" {
			msg += fmt.Sprintf("; raise %s in config.yaml (or %s) and restart the dashboard", key, env)
		}
		return msg + "."
	case agentTaskLogTimeout:
		return fmt.Sprintf("NEZHA>> agent task delivery to server=%d timed out (queue=%s, %d task(s) in the last %s); the dashboard could not send within %s. This usually means the dashboard host is overloaded or the agent connection is stalling; increasing the queue capacity will not help.",
			serverID, kind, count, window, agentTaskSendTimeout)
	default:
		return fmt.Sprintf("NEZHA>> agent task delivery to server=%d failed (queue=%s, %d task(s) in the last %s): %v",
			serverID, kind, count, window, err)
	}
}
