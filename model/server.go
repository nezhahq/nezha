package model

import (
	"errors"
	"log"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-json"
	"gorm.io/gorm"

	pb "github.com/nezhahq/nezha/proto"
)

var runtimeHolderInitMu sync.Mutex
var nextServerReportSequence atomic.Uint64
var nextDDNSRevision atomic.Uint64

// nextServerSnapshotRevision orders the persisted runtime snapshots of
// servers (see ServerSnapshot). It is seeded from the stored snapshots on
// startup so revisions keep increasing across dashboard restarts.
var nextServerSnapshotRevision atomic.Uint64

// SeedServerSnapshotRevision makes later revisions greater than revision.
func SeedServerSnapshotRevision(revision uint64) {
	for {
		current := nextServerSnapshotRevision.Load()
		if current >= revision || nextServerSnapshotRevision.CompareAndSwap(current, revision) {
			return
		}
	}
}

// NextServerSnapshotRevision returns a revision greater than every revision
// handed out or seeded before.
func NextServerSnapshotRevision() uint64 {
	return nextServerSnapshotRevision.Add(1)
}

type Server struct {
	Common

	Name                   string `json:"name"`
	UUID                   string `json:"uuid,omitempty" gorm:"unique"`
	Note                   string `json:"note,omitempty"`           // 管理员可见备注
	PublicNote             string `json:"public_note,omitempty"`    // 公开备注
	DisplayIndex           int    `json:"display_index"`            // 展示排序，越大越靠前
	HideForGuest           bool   `json:"hide_for_guest,omitempty"` // 对游客隐藏
	EnableDDNS             bool   `json:"enable_ddns,omitempty"`    // 启用DDNS
	DDNSProfilesRaw        string `gorm:"default:'[]';column:ddns_profiles_raw" json:"-"`
	OverrideDDNSDomainsRaw string `gorm:"default:'{}';column:override_ddns_domains_raw" json:"-"`

	ddnsRevision        atomic.Uint64
	DDNSProfiles        []uint64            `gorm:"-" json:"ddns_profiles,omitempty" validate:"optional"` // DDNS配置
	OverrideDDNSDomains map[uint64][]string `gorm:"-" json:"override_ddns_domains,omitempty" validate:"optional"`

	Host       *Host      `gorm:"-" json:"host,omitempty"`
	State      *HostState `gorm:"-" json:"state,omitempty"`
	GeoIP      *GeoIP     `gorm:"-" json:"geoip,omitempty"`
	LastActive time.Time  `gorm:"-" json:"last_active,omitempty"`

	// taskStream MUST be accessed only via SetTaskStream / GetTaskStream. Direct
	// field access from outside this file races with the gRPC RequestTask
	// handler that reassigns the stream on every reconnect — a torn read of the
	// two-word interface header would panic on a subsequent .Send call. The
	// atomic.Pointer + holder struct lets us swap the stream lock-free while
	// every reader observes a single, consistent value. The holder also carries
	// the send mutex so CopyFromRunningServer can share it across the old/new
	// *Server objects that briefly co-exist during edit/transfer rotations —
	// otherwise two *Server pointers would hold the same gRPC stream behind
	// two independent mutexes, defeating the "one SendMsg goroutine per stream"
	// invariant grpc-go requires.
	taskStream  atomic.Pointer[taskStreamHolder]
	runtime     atomic.Pointer[serverRuntimeHolder]
	ConfigCache chan any `gorm:"-" json:"-"`

	// taskLogs aggregates this server's task delivery logs across streams.
	taskLogs atomic.Pointer[agentTaskLogSlot]

	PrevTransferInSnapshot  uint64 `gorm:"-" json:"-"` // 上次数据点时的入站使用量
	PrevTransferOutSnapshot uint64 `gorm:"-" json:"-"` // 上次数据点时的出站使用量
}

// taskStreamHolder wraps the interface so atomic.Pointer (which requires a
// concrete pointed-to type) can publish it atomically. The previous bare
// field `TaskStream pb.NezhaService_RequestTaskServer` was a plain interface
// value: two words on the heap (type ptr + data ptr). Concurrent assignment
// produced torn reads detectable by `go test -race` and crashable in production.
//
// sendPermit lives on the holder (not on *Server) so it is bound to the stream
// itself: CopyFromRunningServer shares the same holder pointer with the new
// *Server, and SendTask locks via the holder, guaranteeing serialized SendMsg
// even when old/new *Server objects briefly co-exist during edit/transfer.
type taskStreamHolder struct {
	docker       atomic.Pointer[dockerSnapshot]
	s            pb.NezhaService_RequestTaskServer
	sendPermit   chan struct{}
	failed       chan struct{}
	failOnce     sync.Once
	queueMu      sync.Mutex
	queues       agentTaskQueues
	queueRunning bool
	// serverID and the log settings identify and rate-limit this stream's
	// delivery logs; they are fixed when the stream is published.
	serverID uint64
	logs     *agentTaskLogSlot
	logf     func(format string, v ...any)
	logBurst time.Duration
	logEvery time.Duration
}

type serverRuntimeHolder struct {
	// leaseMu serializes a state stream's updates, disconnect and replacement
	// together with their side effects, which may wait for the database. It is
	// taken before mu, which is never held across a side effect.
	leaseMu    sync.Mutex
	mu         sync.Mutex
	canonical  *Server
	stream     pb.NezhaService_ReportSystemStateServer
	generation uint64
	state      *HostState
	host       *Host
	lastActive time.Time
	// reporting is true once a state stream has delivered a report and turns
	// false when that stream ends, is revoked or the Agent restarts. A newly
	// attached stream does not set it before its first accepted report.
	reporting      bool
	reportSequence uint64
	prevIn         uint64
	prevOut        uint64
	// revision changes whenever host, state or the transfer snapshots change,
	// so a persisted snapshot taken earlier never overwrites a later one.
	revision         uint64
	pendingLowerBoot *lowerBootCandidate
	// countryCode is the country of the Agent's address. It is kept here, not
	// only in Server.GeoIP, so that a snapshot reads it consistently with its
	// revision.
	countryCode string
}

type lowerBootCandidate struct {
	bootTime       uint64
	received       time.Time
	reportSequence uint64
}

const (
	// Allow the next periodic Host report (every ten minutes) plus collection delay.
	hostBootTimeConfirmationWindow   = 15 * time.Minute
	hostBootTimeFutureTolerance      = 5 * time.Minute
	hostBootTimeClockStepJitter      = 2
	hostBootTimeUptimeMatchTolerance = 30
	hostBootTimeActiveReportWindow   = 2 * time.Minute
	hostBootTimeWallClockEpoch       = 946684800 // 2000-01-01T00:00:00Z
)

func absDiffUint64(a, b uint64) uint64 {
	if a >= b {
		return a - b
	}
	return b - a
}

func isPlausibleForwardClockAdjustment(holder *serverRuntimeHolder, host *Host, createdAt time.Time) bool {
	if createdAt.Unix() < hostBootTimeWallClockEpoch {
		return false
	}
	if !holder.reporting || holder.state == nil || holder.state.Uptime == 0 || holder.lastActive.IsZero() {
		return false
	}
	if createdAt.Before(holder.lastActive) || createdAt.Sub(holder.lastActive) > hostBootTimeActiveReportWindow {
		return false
	}
	maxPlausible := uint64(createdAt.Add(hostBootTimeFutureTolerance).Unix())
	if host.BootTime > maxPlausible {
		return false
	}
	if host.BootTime-holder.host.BootTime <= hostBootTimeClockStepJitter {
		return true
	}
	lastActiveUnix := holder.lastActive.Unix()
	if lastActiveUnix <= 0 || holder.state.Uptime >= uint64(lastActiveUnix) {
		return false
	}
	estimatedBoot := uint64(lastActiveUnix) - holder.state.Uptime
	if absDiffUint64(holder.host.BootTime, estimatedBoot) > hostBootTimeUptimeMatchTolerance {
		return absDiffUint64(host.BootTime, estimatedBoot) <= hostBootTimeUptimeMatchTolerance
	}
	// The Agent sends State before refreshing its cached boot time in Host.
	// Even if uptime still points to the old boot, a boot well before the
	// last live State cannot be a reboot since that report.
	return host.BootTime+hostBootTimeUptimeMatchTolerance < uint64(lastActiveUnix)
}

func (holder *serverRuntimeHolder) confirmsLowerBoot(bootTime uint64, now time.Time) bool {
	candidate := holder.pendingLowerBoot
	if candidate == nil || bootTime == 0 || candidate.bootTime == 0 ||
		now.Before(candidate.received) || now.Sub(candidate.received) > hostBootTimeConfirmationWindow ||
		absDiffUint64(bootTime, candidate.bootTime) > hostBootTimeClockStepJitter {
		return false
	}
	// Only a State received after the first Host can reflect the new cache.
	if holder.reportSequence == candidate.reportSequence {
		return true
	}
	if !holder.reporting || holder.state == nil || holder.state.Uptime == 0 ||
		holder.lastActive.Unix() <= 0 || holder.state.Uptime >= uint64(holder.lastActive.Unix()) {
		return false
	}
	estimatedBoot := uint64(holder.lastActive.Unix()) - holder.state.Uptime
	return absDiffUint64(bootTime, estimatedBoot) <= hostBootTimeUptimeMatchTolerance
}

type StateStreamLease struct {
	holder     *serverRuntimeHolder
	generation uint64
}

func (lease StateStreamLease) Generation() uint64 {
	return lease.generation
}

type RuntimeHandle struct {
	holder *serverRuntimeHolder
}

type HostReportResult struct {
	ServerID      uint64
	UUID          string
	Applied       bool
	Initial       bool
	Equal         bool
	Stale         bool
	ClockAdjusted bool
	Restart       bool
	// HostChanged reports whether the stored host information changed, so
	// that it has to be persisted again.
	HostChanged bool
	Transfer    Transfer
}

func (s *Server) RuntimeHandle() RuntimeHandle {
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		holder = &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), host: cloneHost(s.Host), lastActive: s.LastActive, prevIn: s.PrevTransferInSnapshot, prevOut: s.PrevTransferOutSnapshot}
		s.runtime.Store(holder)
	}
	runtimeHolderInitMu.Unlock()
	return RuntimeHandle{holder: holder}
}

func (handle RuntimeHandle) ApplyHostReport(host *Host, createdAt time.Time, persist func(Transfer) error) (HostReportResult, error) {
	var withRuntime func(Transfer, RuntimeSnapshot) error
	if persist != nil {
		withRuntime = func(transfer Transfer, _ RuntimeSnapshot) error { return persist(transfer) }
	}
	return handle.ApplyHostReportWithRuntime(host, createdAt, withRuntime)
}

// ApplyHostReportWithRuntime is ApplyHostReport whose persist callback also
// receives the runtime state the Agent restart resets to, with the revision it
// gets, so that it can be persisted together with the traffic.
func (handle RuntimeHandle) ApplyHostReportWithRuntime(host *Host, createdAt time.Time, persist func(Transfer, RuntimeSnapshot) error) (HostReportResult, error) {
	if handle.holder == nil || host == nil {
		return HostReportResult{}, errors.New("invalid runtime handle")
	}
	holder := handle.holder
	holder.mu.Lock()
	defer holder.mu.Unlock()
	canonical := holder.canonical
	if canonical == nil {
		return HostReportResult{}, errors.New("runtime handle has no canonical server")
	}
	result := HostReportResult{ServerID: canonical.ID, UUID: canonical.UUID}
	if holder.host == nil {
		holder.pendingLowerBoot = nil
		holder.host = cloneHost(host)
		canonical.Host = cloneHost(host)
		holder.revision = NextServerSnapshotRevision()
		result.Applied = true
		result.Initial = true
		result.HostChanged = true
		return result, nil
	}
	if host.BootTime < holder.host.BootTime {
		futurePoisoned := false
		if createdAt.Unix() >= hostBootTimeWallClockEpoch {
			maxPlausible := uint64(createdAt.Add(hostBootTimeFutureTolerance).Unix())
			futurePoisoned = holder.host.BootTime > maxPlausible && host.BootTime <= maxPlausible
		}
		if futurePoisoned || holder.confirmsLowerBoot(host.BootTime, createdAt) {
			holder.pendingLowerBoot = nil
			holder.host = cloneHost(host)
			canonical.Host = cloneHost(host)
			holder.revision = NextServerSnapshotRevision()
			result.Applied = true
			result.ClockAdjusted = true
			result.HostChanged = true
			return result, nil
		}
		holder.pendingLowerBoot = &lowerBootCandidate{
			bootTime: host.BootTime, received: createdAt, reportSequence: holder.reportSequence,
		}
		result.Stale = true
		return result, nil
	}
	if host.BootTime == holder.host.BootTime {
		holder.pendingLowerBoot = nil
		if !reflect.DeepEqual(holder.host, host) {
			holder.revision = NextServerSnapshotRevision()
			result.HostChanged = true
		}
		holder.host = cloneHost(host)
		canonical.Host = cloneHost(host)
		result.Applied = true
		result.Equal = true
		return result, nil
	}
	holder.pendingLowerBoot = nil
	if isPlausibleForwardClockAdjustment(holder, host, createdAt) {
		holder.host = cloneHost(host)
		canonical.Host = cloneHost(host)
		holder.revision = NextServerSnapshotRevision()
		result.Applied = true
		result.ClockAdjusted = true
		result.HostChanged = true
		return result, nil
	}
	result.Restart = true
	if holder.state != nil {
		result.Transfer = Transfer{Common: Common{CreatedAt: createdAt}, ServerID: canonical.ID, In: holder.state.NetInTransfer - min(holder.state.NetInTransfer, holder.prevIn), Out: holder.state.NetOutTransfer - min(holder.state.NetOutTransfer, holder.prevOut)}
	}
	revision := NextServerSnapshotRevision()
	if persist != nil {
		reset := RuntimeSnapshot{Host: cloneHost(host), State: &HostState{}, CountryCode: holder.countryCode, Revision: revision}
		if err := persist(result.Transfer, reset); err != nil {
			return HostReportResult{}, err
		}
	}
	holder.host = cloneHost(host)
	holder.state = &HostState{}
	holder.lastActive = time.Time{}
	holder.reporting = false
	holder.prevIn, holder.prevOut = 0, 0
	canonical.Host = cloneHost(host)
	canonical.State = &HostState{}
	canonical.LastActive = time.Time{}
	canonical.PrevTransferInSnapshot = 0
	canonical.PrevTransferOutSnapshot = 0
	holder.revision = revision
	result.Applied = true
	result.HostChanged = true
	return result, nil
}

func (lease StateStreamLease) UpdateState(state *HostState, lastActive time.Time) bool {
	return lease.UpdateStateWithSideEffect(state, lastActive, nil)
}

func (lease StateStreamLease) UpdateStateWithSideEffect(state *HostState, lastActive time.Time, sideEffect func() error) bool {
	return lease.updateState(nil, state, lastActive, sideEffect)
}

func (lease StateStreamLease) updateState(receiver *Server, state *HostState, lastActive time.Time, sideEffect func() error) bool {
	if lease.holder == nil {
		return false
	}
	lease.holder.leaseMu.Lock()
	defer lease.holder.leaseMu.Unlock()
	lease.holder.mu.Lock()
	if lease.holder.generation != lease.generation || lease.holder.stream == nil || lease.holder.canonical == nil || (receiver != nil && lease.holder.canonical != receiver) {
		lease.holder.mu.Unlock()
		return false
	}
	canonical := lease.holder.canonical
	canonical.State = cloneHostState(state)
	canonical.LastActive = lastActive
	lease.holder.state = cloneHostState(state)
	lease.holder.lastActive = lastActive
	lease.holder.reporting = true
	if lease.holder.prevIn == 0 || lease.holder.prevOut == 0 {
		lease.holder.prevIn = state.NetInTransfer
		lease.holder.prevOut = state.NetOutTransfer
	}
	canonical.PrevTransferInSnapshot = lease.holder.prevIn
	canonical.PrevTransferOutSnapshot = lease.holder.prevOut
	// Published together with the state it identifies: a snapshot taken during
	// the side effect must not pair this report with its predecessor's sequence.
	lease.holder.reportSequence = nextServerReportSequence.Add(1)
	lease.holder.revision = NextServerSnapshotRevision()
	lease.holder.mu.Unlock()
	if sideEffect != nil {
		if err := sideEffect(); err != nil {
			return false
		}
	}
	return true
}

func (lease StateStreamLease) Clear() bool {
	return lease.clear(nil, nil)
}

// ClearWithSideEffect serializes disconnect persistence with replacement streams.
// The callback must not acquire the runtime holder again.
func (lease StateStreamLease) ClearWithSideEffect(sideEffect func()) bool {
	return lease.clear(nil, sideEffect)
}

func (lease StateStreamLease) clear(receiver *Server, sideEffect func()) bool {
	if lease.holder == nil {
		return false
	}
	lease.holder.leaseMu.Lock()
	defer lease.holder.leaseMu.Unlock()
	lease.holder.mu.Lock()
	if lease.holder.generation != lease.generation || lease.holder.stream == nil || lease.holder.canonical == nil || (receiver != nil && lease.holder.canonical != receiver) {
		lease.holder.mu.Unlock()
		return false
	}
	// LastActive is kept so offline servers still show when they last
	// reported; RuntimeSnapshot.Reporting turns false here instead.
	lease.holder.stream = nil
	lease.holder.pendingLowerBoot = nil
	lease.holder.reporting = false
	lease.holder.mu.Unlock()
	if sideEffect != nil {
		sideEffect()
	}
	return true
}

// SetTaskStream publishes the agent's RequestTask stream so other goroutines
// can deliver tasks to the agent. Pass nil to detach (e.g. on disconnect).
func (s *Server) SetTaskStream(stream pb.NezhaService_RequestTaskServer) {
	if stream == nil {
		if old := s.taskStream.Swap(nil); old != nil {
			old.fail()
		}
		return
	}
	if old := s.taskStream.Swap(newTaskStreamHolder(stream, s.ID, s.agentTaskLogSlot())); old != nil {
		old.fail()
	}
}

// adoptTaskStreamHolder publishes an existing holder verbatim. Used by
// CopyFromRunningServer so the new *Server shares the send mutex (and the
// underlying stream identity) with the old *Server.
func (s *Server) adoptTaskStreamHolder(h *taskStreamHolder) {
	s.taskStream.Store(h)
}

// ClearTaskStreamIfCurrent detaches stream only if it is still the published
// RequestTask stream. Disconnect cleanup uses this guard so an old stream
// returning after a reconnect cannot erase the newer live stream.
func (s *Server) ClearTaskStreamIfCurrent(stream pb.NezhaService_RequestTaskServer) bool {
	if stream == nil {
		return false
	}
	for {
		h := s.taskStream.Load()
		if h == nil || h.s != stream {
			return false
		}
		if s.taskStream.CompareAndSwap(h, nil) {
			h.fail()
			return true
		}
	}
}

// GetTaskStream returns the currently-published stream, or nil if the agent
// is offline. Callers MUST capture the return into a local variable before
// using it — re-reading via GetTaskStream() across a Send call reopens the
// race we're trying to close.
func (s *Server) GetTaskStream() pb.NezhaService_RequestTaskServer {
	h := s.taskStream.Load()
	if h == nil {
		return nil
	}
	return h.s
}

// SendTask dispatches a task on the agent's RequestTask stream under the
// holder's send permit so concurrent dispatchers (cron, server-transfer
// ApplyConfig, MCP CallAgent, MCP fs.transfer, force-update, report-config)
// cannot violate grpc-go's "one SendMsg goroutine per stream" rule. Returns
// ErrTaskStreamOffline if the agent has not published a stream yet; callers
// that need to distinguish offline from send failure should branch on that.
//
// The mutex is keyed by holder (= by stream) rather than by *Server so that
// edit/transfer rotations replacing *Server in the singleton map still share
// a single lock across the old and new objects pointing at the same stream.
func (s *Server) SendTask(task *pb.Task) error {
	return s.SendTaskGuarded(task, nil)
}

// SendTaskGuarded holds admission through the actual Send, including transport
// cleanup after timeout, but never through waiting for an agent reply.
func (s *Server) SendTaskGuarded(task *pb.Task, admit func() (func(), error)) error {
	h := s.taskStream.Load()
	if h == nil {
		return ErrTaskStreamOffline
	}
	return h.sendBefore(task, time.Now().Add(agentTaskSendTimeout), admit)
}

// AttachStateStream returns the ownership generation used to serialize state
// writes with reconnect and disconnect cleanup.
func (s *Server) AttachStateStream(stream pb.NezhaService_ReportSystemStateServer) StateStreamLease {
	if stream == nil {
		return StateStreamLease{}
	}
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		candidate := &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), host: cloneHost(s.Host), lastActive: s.LastActive, prevIn: s.PrevTransferInSnapshot, prevOut: s.PrevTransferOutSnapshot}
		if s.runtime.CompareAndSwap(nil, candidate) {
			holder = candidate
		} else {
			holder = s.runtime.Load()
		}
	}
	// leaseMu may be held across a database call: never wait for it under the
	// global runtimeHolderInitMu, which every server's RuntimeSnapshot needs.
	runtimeHolderInitMu.Unlock()
	holder.leaseMu.Lock()
	defer holder.leaseMu.Unlock()
	holder.mu.Lock()
	defer holder.mu.Unlock()
	holder.generation++
	holder.pendingLowerBoot = nil
	holder.stream = stream
	return StateStreamLease{holder: holder, generation: holder.generation}
}

// RevokeStateStream ends the agent's ReportSystemState session from the
// dashboard side. The stream authenticates only when it is opened, so this is
// how a credential that stops being valid is taken away from a stream that is
// already open: the lease handed out by AttachStateStream stops being current
// and can neither update nor clear the runtime state any more.
func (s *Server) RevokeStateStream() {
	holder := s.RuntimeHandle().holder
	holder.mu.Lock()
	defer holder.mu.Unlock()
	holder.generation++
	holder.pendingLowerBoot = nil
	holder.stream = nil
	// LastActive is kept for the same reason as in clear.
	holder.reporting = false
}

func (s *Server) UpdateStateIfCurrent(lease StateStreamLease, state *HostState, lastActive time.Time) bool {
	return s.UpdateStateIfCurrentWithSideEffect(lease, state, lastActive, nil)
}

func (s *Server) UpdateStateIfCurrentWithSideEffect(lease StateStreamLease, state *HostState, lastActive time.Time, sideEffect func() error) bool {
	return lease.updateState(s, state, lastActive, sideEffect)
}

func (s *Server) ClearStateStreamIfCurrent(lease StateStreamLease) bool {
	return lease.clear(s, nil)
}

// RuntimeSnapshot is a deep copy of the mutable runtime state.
type RuntimeSnapshot struct {
	State *HostState
	Host  *Host
	GeoIP *GeoIP `json:"-"` // In memory only; never persist an Agent address.
	// LastActive is the time of the last accepted report. It is kept after the
	// state stream ends so offline servers can still show when they last
	// reported; use Reporting to tell whether that time is from a live stream.
	LastActive time.Time
	// Reporting reports whether LastActive comes from a state stream that is
	// still live: it turns false as soon as the stream ends or is revoked (or
	// the Agent restarts), and a reconnecting stream only sets it again with
	// its first accepted report. Online and freshness checks must require it.
	Reporting               bool
	ReportSequence          uint64
	PrevTransferInSnapshot  uint64
	PrevTransferOutSnapshot uint64
	// CountryCode is the country of the Agent's address.
	CountryCode string
	// Revision orders persisted snapshots of this runtime state; it is zero
	// until host, state, country or transfer snapshots change after startup.
	Revision uint64
}

func (s *Server) RuntimeSnapshot() RuntimeSnapshot {
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		candidate := &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), lastActive: s.LastActive, prevIn: s.PrevTransferInSnapshot, prevOut: s.PrevTransferOutSnapshot}
		if s.runtime.CompareAndSwap(nil, candidate) {
			holder = candidate
		} else {
			holder = s.runtime.Load()
		}
	}
	runtimeHolderInitMu.Unlock()
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if holder.canonical == s {
		if holder.state == nil {
			holder.state = cloneHostState(s.State)
		}
		if holder.host == nil {
			holder.host = cloneHost(s.Host)
		}
	}
	var geo *GeoIP
	if s.GeoIP != nil {
		value := *s.GeoIP
		geo = &value
	}
	return RuntimeSnapshot{State: cloneHostState(holder.state), Host: cloneHost(holder.host), GeoIP: geo, LastActive: holder.lastActive, Reporting: holder.reporting, ReportSequence: holder.reportSequence, PrevTransferInSnapshot: holder.prevIn, PrevTransferOutSnapshot: holder.prevOut, CountryCode: holder.countryCode, Revision: holder.revision}
}

func (s *Server) SetTransferSnapshots(inbound, outbound uint64) bool {
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		holder = &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), lastActive: s.LastActive}
		s.runtime.Store(holder)
	}
	runtimeHolderInitMu.Unlock()
	holder.mu.Lock()
	if holder.canonical != s {
		holder.mu.Unlock()
		return false
	}
	holder.prevIn = inbound
	holder.prevOut = outbound
	holder.revision = NextServerSnapshotRevision()
	if holder.canonical != nil {
		holder.canonical.PrevTransferInSnapshot = inbound
		holder.canonical.PrevTransferOutSnapshot = outbound
	}
	holder.mu.Unlock()
	return true
}

func (s *Server) TransferSnapshotDelta() (inbound, outbound, snapshotIn, snapshotOut uint64) {
	snapshot := s.RuntimeSnapshot()
	if snapshot.State == nil {
		return 0, 0, snapshot.PrevTransferInSnapshot, snapshot.PrevTransferOutSnapshot
	}
	return snapshot.State.NetInTransfer, snapshot.State.NetOutTransfer, snapshot.PrevTransferInSnapshot, snapshot.PrevTransferOutSnapshot
}

func (s *Server) TransferDeltaAndAdvance() (inbound, outbound uint64, deltaIn, deltaOut uint64) {
	advance, _, ok := s.PeekTransferAdvance()
	if !ok {
		return 0, 0, 0, 0
	}
	s.ApplyTransferAdvance(advance)
	return advance.In, advance.Out, advance.DeltaIn, advance.DeltaOut
}

// TransferAdvance is the traffic since the transfer snapshots, see
// PeekTransferAdvance.
type TransferAdvance struct {
	In, Out           uint64 // the totals the snapshots move to
	PrevIn, PrevOut   uint64 // the snapshots before
	DeltaIn, DeltaOut uint64
}

// PeekTransferAdvance returns the traffic since the transfer snapshots without
// moving them, together with the runtime state it was computed from. Recording
// the traffic and ApplyTransferAdvance afterwards keep the snapshots in memory
// at what has been recorded, so nothing else persists them ahead of it.
func (s *Server) PeekTransferAdvance() (TransferAdvance, RuntimeSnapshot, bool) {
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		holder = &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), host: cloneHost(s.Host), lastActive: s.LastActive, prevIn: s.PrevTransferInSnapshot, prevOut: s.PrevTransferOutSnapshot}
		s.runtime.Store(holder)
	}
	runtimeHolderInitMu.Unlock()
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if holder.canonical != s || holder.state == nil {
		return TransferAdvance{}, RuntimeSnapshot{}, false
	}
	inbound, outbound := holder.state.NetInTransfer, holder.state.NetOutTransfer
	advance := TransferAdvance{In: inbound, Out: outbound, PrevIn: holder.prevIn, PrevOut: holder.prevOut,
		DeltaIn: inbound - min(inbound, holder.prevIn), DeltaOut: outbound - min(outbound, holder.prevOut)}
	runtime := RuntimeSnapshot{State: cloneHostState(holder.state), Host: cloneHost(holder.host), LastActive: holder.lastActive, Reporting: holder.reporting,
		ReportSequence: holder.reportSequence, PrevTransferInSnapshot: inbound, PrevTransferOutSnapshot: outbound, CountryCode: holder.countryCode, Revision: holder.revision}
	return advance, runtime, true
}

// ApplyTransferAdvance moves the transfer snapshots once the traffic of advance
// has been recorded. It does nothing if they changed since the peek.
func (s *Server) ApplyTransferAdvance(advance TransferAdvance) bool {
	holder := s.RuntimeHandle().holder
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if holder.prevIn != advance.PrevIn || holder.prevOut != advance.PrevOut {
		return false
	}
	holder.revision = NextServerSnapshotRevision()
	holder.prevIn, holder.prevOut = advance.In, advance.Out
	if holder.canonical != nil {
		holder.canonical.PrevTransferInSnapshot = advance.In
		holder.canonical.PrevTransferOutSnapshot = advance.Out
	}
	return true
}

func cloneHostState(state *HostState) *HostState {
	if state == nil {
		return nil
	}
	clone := *state
	clone.GPU = slices.Clone(state.GPU)
	clone.Temperatures = slices.Clone(state.Temperatures)
	return &clone
}

func cloneHost(host *Host) *Host {
	if host == nil {
		return nil
	}
	clone := *host
	clone.CPU = slices.Clone(host.CPU)
	clone.GPU = slices.Clone(host.GPU)
	return &clone
}

func (s *Server) SetHost(host *Host) bool {
	runtimeHolderInitMu.Lock()
	holder := s.runtime.Load()
	if holder == nil {
		holder = &serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), lastActive: s.LastActive}
		s.runtime.Store(holder)
	}
	runtimeHolderInitMu.Unlock()
	holder.mu.Lock()
	if holder.canonical != s {
		holder.mu.Unlock()
		return false
	}
	holder.pendingLowerBoot = nil
	holder.host = cloneHost(host)
	holder.revision = NextServerSnapshotRevision()
	if holder.canonical != nil {
		holder.canonical.Host = cloneHost(host)
	}
	holder.mu.Unlock()
	return true
}

// TouchSnapshot gives the runtime state a new revision, so that later snapshot
// writes replace one written with the current revision.
func (s *Server) TouchSnapshot() {
	holder := s.RuntimeHandle().holder
	holder.mu.Lock()
	holder.revision = NextServerSnapshotRevision()
	holder.mu.Unlock()
}

// SwapGeoIP publishes a whole address report under the same lock used by
// RuntimeSnapshot. Only a change of country affects persisted snapshots.
func (s *Server) SwapGeoIP(geo GeoIP) (previous *GeoIP, countryChanged bool) {
	holder := s.RuntimeHandle().holder
	holder.mu.Lock()
	defer holder.mu.Unlock()
	previous, s.GeoIP = s.GeoIP, &geo
	if holder.countryCode != geo.CountryCode {
		holder.countryCode = geo.CountryCode
		holder.revision = NextServerSnapshotRevision()
		return previous, true
	}
	return previous, false
}

// ErrTaskStreamOffline is returned by SendTask when the agent has no
// published RequestTask stream. Defined here (rather than in service/rpc)
// so model-layer callers can branch on it without an import cycle.
var ErrTaskStreamOffline = errors.New("agent task stream offline")

// InitServer prepares a loaded or newly registered server. Host, State, GeoIP
// and the transfer snapshots may already be restored from a persisted
// ServerSnapshot; they are kept then.
func InitServer(s *Server) {
	if s.Host == nil {
		s.Host = &Host{}
	}
	if s.State == nil {
		s.State = &HostState{}
	}
	if s.GeoIP == nil {
		s.GeoIP = &GeoIP{}
	}
	s.ConfigCache = make(chan any, 1)
	// LastActive may be restored from persisted online sessions on startup; it
	// is shown as the last report time but Reporting stays false until the
	// Agent reports again.
	s.runtime.Store(&serverRuntimeHolder{canonical: s, state: cloneHostState(s.State), host: cloneHost(s.Host), lastActive: s.LastActive, prevIn: s.PrevTransferInSnapshot, prevOut: s.PrevTransferOutSnapshot, countryCode: s.GeoIP.CountryCode})
}

// InheritDDNS keeps pending updates valid across metadata edits. Assign the
// revision lazily so loaded servers and newly registered agents behave alike.
func (s *Server) InheritDDNS(old *Server) {
	if old.ddnsRevision.Load() == 0 {
		old.ddnsRevision.CompareAndSwap(0, nextDDNSRevision.Add(1))
	}
	s.ddnsRevision.Store(old.ddnsRevision.Load())
	s.EnableDDNS = old.EnableDDNS
	s.DDNSProfiles, s.DDNSProfilesRaw = old.DDNSProfiles, old.DDNSProfilesRaw
	s.OverrideDDNSDomains, s.OverrideDDNSDomainsRaw = old.OverrideDDNSDomains, old.OverrideDDNSDomainsRaw
}

// SameDDNSBinding compares revisions so removing and restoring a binding
// cannot restart an old worker.
func (s *Server) SameDDNSBinding(old *Server) bool {
	revision := s.ddnsRevision.Load()
	return s == old || (revision != 0 && revision == old.ddnsRevision.Load())
}

func (s *Server) CopyFromRunningServer(old *Server) {
	runtimeHolderInitMu.Lock()
	defer runtimeHolderInitMu.Unlock()
	// Adopt the holder pointer verbatim so the new *Server shares the send
	// mutex AND the stream identity with the old *Server; constructing a fresh
	// holder via SetTaskStream(GetTaskStream()) would give the new object its
	// own mutex, letting two *Server pointers race SendMsg on the same stream
	// during the edit/transfer rotation window.
	s.adoptTaskStreamHolder(old.taskStream.Load())
	// Keep the delivery log rate-limit window across the edit as well.
	s.taskLogs.Store(old.agentTaskLogSlot())
	holder := old.runtime.Load()
	if holder == nil {
		holder = &serverRuntimeHolder{canonical: old, state: cloneHostState(old.State), host: cloneHost(old.Host), lastActive: old.LastActive, prevIn: old.PrevTransferInSnapshot, prevOut: old.PrevTransferOutSnapshot}
		old.runtime.CompareAndSwap(nil, holder)
		holder = old.runtime.Load()
	}
	holder.mu.Lock()
	s.GeoIP = old.GeoIP
	holder.canonical = s
	s.runtime.Store(holder)
	s.State = cloneHostState(holder.state)
	s.Host = cloneHost(holder.host)
	s.LastActive = holder.lastActive
	s.PrevTransferInSnapshot = holder.prevIn
	s.PrevTransferOutSnapshot = holder.prevOut
	holder.mu.Unlock()
	s.ConfigCache = old.ConfigCache
}

func (s *Server) AfterFind(tx *gorm.DB) error {
	if s.DDNSProfilesRaw != "" {
		if err := json.Unmarshal([]byte(s.DDNSProfilesRaw), &s.DDNSProfiles); err != nil {
			log.Println("NEZHA>> Server.AfterFind:", err)
			return nil
		}
	}
	// 重复 profile ID 会让 UpdateDDNS 为同一 profile 重复起 goroutine 外呼
	// （GHSA-8fgr-wx8p-v6q7），读取时收敛历史膨胀数据。
	s.DDNSProfiles = UniqueIDs(s.DDNSProfiles)
	if s.OverrideDDNSDomainsRaw != "" {
		if err := json.Unmarshal([]byte(s.OverrideDDNSDomainsRaw), &s.OverrideDDNSDomains); err != nil {
			log.Println("NEZHA>> Server.AfterFind:", err)
			return nil
		}
	}
	s.OverrideDDNSDomains = PruneOverrideDDNSDomains(s.OverrideDDNSDomains, s.DDNSProfiles)
	return nil
}

// ServerOwnerInfo carries the user-facing identity for Server.UserID. It is
// returned by the lookup function installed by the singleton layer; model
// must not import singleton (cycle), so the dependency flows through a
// package-level function variable instead.
type ServerOwnerInfo struct {
	ID       uint64 `json:"id"`
	Username string `json:"username,omitempty"`
}

// ServerOwnerLookup is installed by singleton at startup to resolve a
// Server.UserID into a display-ready owner record. Returns ok=false when
// the uid does not map to a known user; the caller renders that as an
// "unknown user" placeholder so deleted-user rows stay debuggable. Left nil
// in tests / headless contexts so the JSON simply omits the owner field.
var ServerOwnerLookup func(uid uint64) (ServerOwnerInfo, bool)

// OwnerServerIDsLookup is installed by singleton at startup to enumerate the
// IDs of every in-memory Server whose UserID == ownerUID. It exists so that
// Cron.HasPermission / Service.HasPermission can faithfully replay the
// dispatch-side "CoverAll deny-list must cover every PAT-whitelisted-out
// owner server" rule without depending on controller helpers (model must
// not import service/singleton — cycle).
//
// Left nil in tests / headless contexts; callers MUST treat a nil hook as
// "unknown owner topology" and fall back to a conservative decision (the
// existing model.Cron / model.Service code rejects non-trivial CoverAll
// configs for limited PATs when the hook is nil, matching the historical
// behaviour for empty deny-lists).
var OwnerServerIDsLookup func(ownerUID uint64) []uint64

// OwnerIsAdminLookup reports whether ownerUID is an admin user. When the
// owner is admin the runtime dispatch path (CronTrigger, DispatchTask) gates
// on userIsAdmin(cr.UserID) / userIsAdmin(svc.UserID) and fans out across
// EVERY in-memory server — not just the owner's. DenyListSafeForLimitedPAT
// must mirror that fan-out widening or a limited PAT can pass safety check
// with a deny-list that covers only the admin's own servers while the
// runtime still ships the task to foreign-owned servers.
//
// Left nil in tests / headless contexts; callers fall back to
// "owner-set only" which matches the pre-C1 behaviour.
var OwnerIsAdminLookup func(ownerUID uint64) bool

// AllServerIDsLookup returns every in-memory server ID, regardless of
// owner. It is the system-wide fan-out set the runtime uses for
// admin-owned CoverAll cron/service dispatch and is the only correct
// containment set for a server-limited PAT operating on an admin-owned
// resource. Left nil in tests / headless contexts.
var AllServerIDsLookup func() []uint64

type serverJSON Server

type serverWithOwner struct {
	*serverJSON
	Owner *ServerOwnerInfo `json:"owner,omitempty"`
}

// MarshalJSON projects Server.UserID into a structured owner field on the
// wire. Server.UserID itself stays `json:"-"` (set on Common) so callers
// that do not need owner info pay nothing and members do not accidentally
// receive raw uid integers. The lookup function is consulted only when
// installed; if absent we still emit a minimal {id} record so clients can
// at least distinguish ownership, except for uid=0 which is the legacy
// global-secret pseudo-owner and is best surfaced as such by the caller's
// translation table on the frontend.
func (s *Server) MarshalJSON() ([]byte, error) {
	runtime := s.RuntimeSnapshot()
	copy := s.RuntimeCopy(runtime)
	owner := &ServerOwnerInfo{ID: s.GetUserID()}
	if ServerOwnerLookup != nil {
		if info, ok := ServerOwnerLookup(owner.ID); ok {
			owner.Username = info.Username
		}
	}
	return json.Marshal(serverWithOwner{
		serverJSON: (*serverJSON)(copy),
		Owner:      owner,
	})
}

func (s *Server) RuntimeCopy(runtime RuntimeSnapshot) *Server {
	return &Server{
		Common: Common{
			ID:        s.ID,
			CreatedAt: s.CreatedAt,
			UpdatedAt: s.UpdatedAt,
			UserID:    s.GetUserID(),
		},
		Name:                    s.Name,
		UUID:                    s.UUID,
		Note:                    s.Note,
		PublicNote:              s.PublicNote,
		DisplayIndex:            s.DisplayIndex,
		HideForGuest:            s.HideForGuest,
		EnableDDNS:              s.EnableDDNS,
		DDNSProfilesRaw:         s.DDNSProfilesRaw,
		OverrideDDNSDomainsRaw:  s.OverrideDDNSDomainsRaw,
		DDNSProfiles:            slices.Clone(s.DDNSProfiles),
		OverrideDDNSDomains:     s.OverrideDDNSDomains,
		Host:                    runtime.Host,
		State:                   runtime.State,
		GeoIP:                   runtime.GeoIP,
		LastActive:              runtime.LastActive,
		ConfigCache:             s.ConfigCache,
		PrevTransferInSnapshot:  runtime.PrevTransferInSnapshot,
		PrevTransferOutSnapshot: runtime.PrevTransferOutSnapshot,
	}
}

func (s *Server) HasPermission(ctx *gin.Context) bool {
	if !s.Common.HasPermission(ctx) {
		return false
	}
	v, ok := ctx.Get(CtxKeyAPIToken)
	if !ok {
		return true
	}
	tok, ok := v.(APITokenAccessor)
	if !ok || tok == nil {
		return true
	}
	return tok.CanAccessServer(s.GetID())
}

// APITokenWhitelistView is the optional shape an APITokenAccessor can
// implement so DenyListSafeForLimitedPAT can tell unscoped PATs (no
// whitelist → not limited) apart from server-limited ones. Accessors that
// do NOT expose ServerIDs() are treated as potentially limited; the safe
// dispatch path then requires denyList to cover every owner-visible server
// outside what the PAT can reach.
type APITokenWhitelistView interface {
	ServerIDs() []uint64
}

// DenyListSafeForLimitedPAT reports whether a CoverAll/SkipServers deny-list
// keeps a server-limited PAT inside its server_ids whitelist. The runtime
// dispatch path (CronTrigger, DispatchTask) iterates every owner-visible
// server minus denyList; for the PAT to stay contained, every owner server
// outside its whitelist must already appear in denyList. JWT requests and
// PATs with no whitelist are unaffected. Nil OwnerServerIDsLookup forces
// the conservative "reject" branch instead of silently allowing a config
// the runtime would dispatch outside the whitelist.
func DenyListSafeForLimitedPAT(tok APITokenAccessor, ownerUID uint64, denyServers []uint64) bool {
	if tok == nil {
		return true
	}
	if wl, ok := tok.(APITokenWhitelistView); ok && len(wl.ServerIDs()) == 0 {
		return true
	}
	fanout := ownerEffectiveFanoutServerIDs(ownerUID)
	if fanout == nil {
		return false
	}
	denySet := make(map[uint64]struct{}, len(denyServers))
	for _, id := range denyServers {
		denySet[id] = struct{}{}
	}
	for _, id := range fanout {
		if tok.CanAccessServer(id) {
			continue
		}
		if _, denied := denySet[id]; !denied {
			return false
		}
	}
	return true
}

// CoverAllTargetsForLimitedPAT returns the servers a *CoverAll resource
// written by a server-limited PAT reaches now: the owner's fan-out set minus
// denyServers, kept only where the PAT can access the server. ok is false
// when the caller is not a server-limited PAT, so the resource keeps its
// dynamic CoverAll semantics.
//
// GHSA-53gj-x4j5-53vc: DenyListSafeForLimitedPAT only proves containment for
// the servers that exist at write time. The runtime (CronTrigger,
// DispatchTask, alert evaluation) has no PAT context and covers every server
// added later. A limited PAT write must therefore be stored as this explicit
// allow-list, never as CoverAll.
func CoverAllTargetsForLimitedPAT(tok APITokenAccessor, ownerUID uint64, denyServers []uint64) (targets []uint64, ok bool) {
	if tok == nil {
		return nil, false
	}
	if wl, isView := tok.(APITokenWhitelistView); isView && len(wl.ServerIDs()) == 0 {
		return nil, false
	}
	denySet := make(map[uint64]struct{}, len(denyServers))
	for _, id := range denyServers {
		denySet[id] = struct{}{}
	}
	targets = make([]uint64, 0)
	for _, id := range ownerEffectiveFanoutServerIDs(ownerUID) {
		if _, denied := denySet[id]; denied || !tok.CanAccessServer(id) {
			continue
		}
		targets = append(targets, id)
	}
	slices.Sort(targets)
	return slices.Compact(targets), true
}

// ownerEffectiveFanoutServerIDs returns the server set the runtime dispatch
// will actually fan out to for a resource owned by ownerUID. Admin owners
// short-circuit cronCanSendToServer / canSendServiceTask via userIsAdmin,
// so the safe containment set is the WHOLE system, not just the admin's
// own servers. Member owners stay bounded to their own server set.
//
// Returns nil to signal "topology unknown" — callers (DenyListSafeForLimitedPAT)
// fall back to fail-closed in that case, matching the historical conservative
// branch when OwnerServerIDsLookup was nil.
func ownerEffectiveFanoutServerIDs(ownerUID uint64) []uint64 {
	if OwnerIsAdminLookup != nil && OwnerIsAdminLookup(ownerUID) {
		if AllServerIDsLookup == nil {
			return nil
		}
		return AllServerIDsLookup()
	}
	if OwnerServerIDsLookup == nil {
		return nil
	}
	return OwnerServerIDsLookup(ownerUID)
}

func (s *Server) SplitList(x []*Server) ([]*Server, []*Server) {
	pri := func(s *Server) bool {
		return s.DisplayIndex == 0
	}

	i := slices.IndexFunc(x, pri)
	if i == -1 {
		return nil, x
	}

	return x[:i], x[i:]
}
