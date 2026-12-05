package singleton

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"google.golang.org/grpc/metadata"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
)

type alertTestStateStream struct{}

func (alertTestStateStream) Send(*pb.Receipt) error       { return nil }
func (alertTestStateStream) Recv() (*pb.State, error)     { return nil, context.Canceled }
func (alertTestStateStream) SetHeader(metadata.MD) error  { return nil }
func (alertTestStateStream) SendHeader(metadata.MD) error { return nil }
func (alertTestStateStream) SetTrailer(metadata.MD)       {}
func (alertTestStateStream) Context() context.Context     { return context.Background() }
func (alertTestStateStream) SendMsg(any) error            { return nil }
func (alertTestStateStream) RecvMsg(any) error            { return nil }

func TestAlertSentinelCountsOnlyFreshDistinctMetricReports(t *testing.T) {
	oldStore, oldPrev, oldLast, oldCycle := alertsStore, alertsPrevState, alertsLastMetricSeq, AlertsCycleTransferStatsStore
	alertsStore = map[uint64]map[uint64][]model.TimedAlertPoint{7: {1: nil}}
	alertsPrevState = map[uint64]map[uint64]uint8{7: {}}
	alertsLastMetricSeq = map[uint64]map[uint64]uint64{7: {}}
	AlertsCycleTransferStatsStore = map[uint64]*model.CycleTransferStats{}
	t.Cleanup(func() {
		alertsStore, alertsPrevState, alertsLastMetricSeq, AlertsCycleTransferStatsStore = oldStore, oldPrev, oldLast, oldCycle
	})

	alert := &model.AlertRule{
		Common: model.Common{ID: 7},
		Rules:  []*model.Rule{{Type: "cpu", Max: 80, Duration: 100, Cover: model.RuleCoverAll}},
	}
	server := &model.Server{Common: model.Common{ID: 1}}
	model.InitServer(server)
	lease := server.AttachStateStream(alertTestStateStream{})
	fixedReportTime := time.Now()
	if !lease.UpdateState(&model.HostState{CPU: 99}, fixedReportTime) {
		t.Fatal("state update rejected")
	}
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 1 {
		t.Fatalf("first report produced %d samples, want 1", got)
	}
	for i := 0; i < 100; i++ {
		checkStatusForServer(alert, server)
	}
	if got := len(alertsStore[7][1]); got != 1 {
		t.Fatalf("same report was counted %d times, want 1", got)
	}
	if !lease.Clear() {
		t.Fatal("stream clear rejected")
	}
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 0 {
		t.Fatalf("disconnect retained %d high samples, want 0", got)
	}
	alertsPrevState[7][1] = _RuleCheckFail // incident was active before disconnect
	newLease := server.AttachStateStream(alertTestStateStream{})
	// Distinct reports may share a clock timestamp on coarse-resolution hosts.
	if !newLease.UpdateState(&model.HostState{CPU: 99}, fixedReportTime) {
		t.Fatal("reconnect state update rejected")
	}
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 1 || alertsStore[7][1][0].Values[0] {
		t.Fatalf("reconnect window = %v, want one high sample", alertsStore[7][1])
	}
	if alertsPrevState[7][1] != _RuleCheckFail {
		t.Fatal("incomplete warm-up falsely resolved active incident")
	}
	replacement := &model.Server{Common: model.Common{ID: 1}}
	model.InitServer(replacement)
	replacementLease := replacement.AttachStateStream(alertTestStateStream{})
	if !replacementLease.UpdateState(&model.HostState{CPU: 99}, fixedReportTime) {
		t.Fatal("replacement server state update rejected")
	}
	checkStatusForServer(alert, replacement)
	if got := len(alertsStore[7][1]); got != 2 {
		t.Fatalf("replacement holder reused a report identity; samples=%d", got)
	}
}

func TestAlertSentinelDropsSamplesWhenReconnectingBeforeFirstReport(t *testing.T) {
	oldStore, oldPrev, oldLast, oldCycle := alertsStore, alertsPrevState, alertsLastMetricSeq, AlertsCycleTransferStatsStore
	alertsStore = map[uint64]map[uint64][]model.TimedAlertPoint{7: {1: nil}}
	alertsPrevState = map[uint64]map[uint64]uint8{7: {}}
	alertsLastMetricSeq = map[uint64]map[uint64]uint64{7: {}}
	AlertsCycleTransferStatsStore = map[uint64]*model.CycleTransferStats{}
	t.Cleanup(func() {
		alertsStore, alertsPrevState, alertsLastMetricSeq, AlertsCycleTransferStatsStore = oldStore, oldPrev, oldLast, oldCycle
	})

	alert := &model.AlertRule{
		Common: model.Common{ID: 7},
		Rules:  []*model.Rule{{Type: "cpu", Max: 80, Duration: 100, Cover: model.RuleCoverAll}},
	}
	server := &model.Server{Common: model.Common{ID: 1}}
	model.InitServer(server)
	lease := server.AttachStateStream(alertTestStateStream{})
	if !lease.UpdateState(&model.HostState{CPU: 99}, time.Now()) {
		t.Fatal("state update rejected")
	}
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 1 {
		t.Fatalf("first report produced %d samples, want 1", got)
	}
	if !lease.Clear() {
		t.Fatal("stream clear rejected")
	}
	// The Agent reconnects within the freshness window and has not reported
	// on the new stream yet: the retained report is not fresh data.
	newLease := server.AttachStateStream(alertTestStateStream{})
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 0 {
		t.Fatalf("reconnect before first report retained %d samples, want 0", got)
	}
	if !newLease.UpdateState(&model.HostState{CPU: 99}, time.Now()) {
		t.Fatal("reconnect state update rejected")
	}
	checkStatusForServer(alert, server)
	if got := len(alertsStore[7][1]); got != 1 {
		t.Fatalf("first report after reconnect produced %d samples, want 1", got)
	}
}

func TestAlertNewIncidentNotMutedByEarlierInflightIncident(t *testing.T) {
	oldCache, oldNotifications := Cache, NotificationShared
	Cache = cache.New(time.Minute, time.Minute)
	n := &model.Notification{Common: model.Common{ID: 601}, Name: "hook"}
	nc := newNotificationClassWithItems(n)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 603}, Name: "alert-test"}, []uint64{n.ID})
	NotificationShared = nc
	t.Cleanup(func() {
		cancelAlertDeliveries(602)
		NotificationShared, Cache = oldNotifications, oldCache
	})
	started := make(chan struct{})
	release := make(chan struct{})
	delivered := make(chan string, 3)
	nc.sendForTest = func(_ *model.Notification, desc string, _ *model.Server) error {
		if desc == "first incident" {
			close(started)
			<-release
		}
		delivered <- desc
		return nil
	}
	alert := &model.AlertRule{
		Common:              model.Common{ID: 602},
		NotificationGroupID: 603,
		TriggerMode:         model.ModeOnetimeTrigger,
	}
	server := &model.Server{Common: model.Common{ID: 604}}
	label := NotificationMuteLabel.ServerIncident(server.ID, alert.ID)
	startAlertDelivery(alert, server, "first incident", label, alertDeliveryIncident)
	<-started
	startAlertDelivery(alert, server, "recovered", NotificationMuteLabel.ServerIncidentResolved(server.ID, alert.ID), alertDeliveryRecovery)
	startAlertDelivery(alert, server, "second incident", label, alertDeliveryIncident)
	close(release)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case message := <-delivered:
			seen[message] = true
		case <-timer.C:
			t.Fatalf("new incident was suppressed after old send completed: %v", seen)
		}
	}
	if !seen["first incident"] || !seen["second incident"] || seen["recovered"] {
		t.Fatalf("unexpected transition deliveries: %v", seen)
	}
	alertDeliveryMu.Lock()
	done := alertDeliveries[alert.ID][server.ID].done
	alertDeliveryMu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("new incident delivery did not finish")
	}
}

func TestSupersededAlertDeliveriesDoNotQueueBehindStalledSend(t *testing.T) {
	oldCache, oldNotifications := Cache, NotificationShared
	Cache = cache.New(time.Minute, time.Minute)
	n := &model.Notification{Common: model.Common{ID: 641}, Name: "hook"}
	nc := newNotificationClassWithItems(n)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 643}, Name: "stalled-test"}, []uint64{n.ID})
	NotificationShared = nc
	t.Cleanup(func() {
		cancelAlertDeliveries(642)
		NotificationShared, Cache = oldNotifications, oldCache
	})
	started := make(chan struct{})
	release := make(chan struct{})
	releaseStalledSend := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseStalledSend)
	delivered := make(chan string, 2)
	nc.sendForTest = func(_ *model.Notification, desc string, _ *model.Server) error {
		if desc == "first incident" {
			close(started)
			<-release
		}
		delivered <- desc
		return nil
	}
	alert := &model.AlertRule{
		Common:              model.Common{ID: 642},
		NotificationGroupID: 643,
		TriggerMode:         model.ModeOnetimeTrigger,
	}
	server := &model.Server{Common: model.Common{ID: 644}}
	current := func() *alertDeliveryEntry {
		alertDeliveryMu.Lock()
		defer alertDeliveryMu.Unlock()
		return alertDeliveries[alert.ID][server.ID]
	}
	startAlertDelivery(alert, server, "first incident", "incident", alertDeliveryIncident)
	<-started
	var entries []*alertDeliveryEntry
	for i := range 20 {
		if i%2 == 0 {
			startAlertDelivery(alert, server, "recovered", "recovery", alertDeliveryRecovery)
		} else {
			startAlertDelivery(alert, server, "next incident", "incident", alertDeliveryIncident)
		}
		entries = append(entries, current())
		// Let the delivery start waiting for the stalled send before the next
		// transition supersedes it.
		time.Sleep(5 * time.Millisecond)
	}
	last := entries[len(entries)-1]
	for _, superseded := range entries[:len(entries)-1] {
		select {
		case <-superseded.done:
		case <-time.After(time.Second):
			t.Fatal("superseded delivery is still queued behind the stalled send")
		}
	}
	select {
	case <-last.done:
		t.Fatal("latest delivery overtook the send that is still running")
	default:
	}
	releaseStalledSend()
	select {
	case <-last.done:
	case <-time.After(time.Second):
		t.Fatal("latest transition was not delivered after the stalled send returned")
	}
	if first, second := <-delivered, <-delivered; first != "first incident" || second != "next incident" {
		t.Fatalf("unexpected deliveries: %q, %q", first, second)
	}
	select {
	case message := <-delivered:
		t.Fatalf("superseded transition was delivered: %q", message)
	default:
	}
}

func TestAlertRecoveryDeliveryStopsAfterSuccessInAlwaysMode(t *testing.T) {
	oldCache, oldNotifications := Cache, NotificationShared
	Cache = cache.New(time.Minute, time.Minute)
	n := &model.Notification{Common: model.Common{ID: 611}, Name: "hook"}
	nc := newNotificationClassWithItems(n)
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 613}, Name: "recovery-test"}, []uint64{n.ID})
	NotificationShared = nc
	t.Cleanup(func() {
		cancelAlertDeliveries(612)
		NotificationShared, Cache = oldNotifications, oldCache
	})

	delivered := make(chan struct{}, 2)
	nc.sendForTest = func(*model.Notification, string, *model.Server) error {
		delivered <- struct{}{}
		return nil
	}
	alert := &model.AlertRule{
		Common:              model.Common{ID: 612},
		NotificationGroupID: 613,
		TriggerMode:         model.ModeAlwaysTrigger,
	}
	server := &model.Server{Common: model.Common{ID: 614}}
	startAlertDelivery(alert, server, "recovered", "recovery-event", alertDeliveryRecovery)

	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("recovery notification was not delivered")
	}
	alertDeliveryMu.Lock()
	done := alertDeliveries[alert.ID][server.ID].done
	alertDeliveryMu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("successful recovery delivery kept repeating in always mode")
	}
	select {
	case <-delivered:
		t.Fatal("recovery notification was delivered more than once")
	default:
	}
}

func TestServerDeleteCancelsAlertDelivery(t *testing.T) {
	alertDeliveryMu.Lock()
	oldDeliveries := alertDeliveries
	cancel := make(chan struct{})
	alertDeliveries = map[uint64]map[uint64]*alertDeliveryEntry{
		621: {622: {cancel: cancel, done: make(chan struct{})}},
	}
	alertDeliveryMu.Unlock()
	t.Cleanup(func() {
		alertDeliveryMu.Lock()
		alertDeliveries = oldDeliveries
		alertDeliveryMu.Unlock()
	})

	servers := &ServerClass{
		class: class[uint64, *model.Server]{
			list: map[uint64]*model.Server{
				622: {Common: model.Common{ID: 622}, UUID: "delete-alert-worker"},
			},
		},
		uuidToID: map[string]uint64{"delete-alert-worker": 622},
	}
	servers.Delete([]uint64{622})

	select {
	case <-cancel:
	default:
		t.Fatal("server deletion did not cancel its alert delivery")
	}
	alertDeliveryMu.Lock()
	_, retained := alertDeliveries[621]
	alertDeliveryMu.Unlock()
	if retained {
		t.Fatal("server deletion retained an empty alert delivery map")
	}
}

func TestAlwaysAlertContinuesFailureTriggerTasks(t *testing.T) {
	if !shouldRunAlertFailTasks(model.ModeAlwaysTrigger, false) {
		t.Fatal("always mode stopped failure trigger tasks after the initial incident")
	}
	if shouldRunAlertFailTasks(model.ModeOnetimeTrigger, false) {
		t.Fatal("one-time mode repeated failure trigger tasks")
	}
	if !shouldRunAlertFailTasks(model.ModeOnetimeTrigger, true) {
		t.Fatal("one-time mode skipped failure trigger tasks for a new incident")
	}
}

func TestAlertDeliveryRetriesFailureAndStopsAfterSuccess(t *testing.T) {
	cancel := make(chan struct{})
	done := make(chan struct{})
	attempts := 0
	go func() {
		runAlertDelivery(cancel, func() bool {
			attempts++
			return attempts == 2
		}, false, time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		close(cancel)
		t.Fatal("delivery did not retry and finish")
	}
	if attempts != 2 {
		t.Fatalf("got %d attempts, want 2", attempts)
	}
}

func TestAlertDeliveryCancelsAfterRecovery(t *testing.T) {
	cancel := make(chan struct{})
	done := make(chan struct{})
	started := make(chan struct{})
	go func() {
		runAlertDelivery(cancel, func() bool {
			close(started)
			return true
		}, true, time.Millisecond)
		close(done)
	}()
	<-started
	close(cancel)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("recovered incident delivery was not cancelled")
	}
}
