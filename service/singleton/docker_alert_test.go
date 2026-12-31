package singleton

import (
	"context"
	"errors"
	"fmt"
	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestDockerWindows(t *testing.T) {
	for _, tt := range []struct {
		kind     string
		duration int
	}{
		{"stopped", 60}, {"unhealthy", 180}, {"missing", 120}, {"engine", 120}, {"restart", 300},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			var w dockerWatch
			rule := &model.Rule{Docker: &model.DockerCondition{Kind: tt.kind, Count: 3}, Duration: uint64(tt.duration)}
			v := model.DockerInventory{Session: "s", Status: "ready", EventEpoch: 1}
			r := model.DockerContainer{ID: "a", State: "running", Health: "healthy"}
			observe := func(sec int) (bool, bool) {
				return w.observe(rule, v, r, time.Unix(1000+int64(sec), 0))
			}
			sample := func(sec int) bool {
				known, bad := observe(sec)
				return known && bad
			}
			require.False(t, sample(-1), "baseline")
			switch tt.kind {
			case "restart":
				r.State = "restarting"
				r.Restarts = "999 1000"
				require.False(t, sample(0), "two")
				r.Restarts = "998 999 1000"
				require.True(t, sample(0), "three")
				for i := 1; i <= 300; i++ {
					sample(i)
				}
				r.State = "running"
				known, bad := observe(301)
				require.True(t, known && !bad, "restart expiry")
				v.EventEpoch = 0
				known, _ = observe(302)
				require.False(t, known, "missing epoch")
				v.EventEpoch, v.Polling = 1, true
				known, _ = observe(302)
				require.False(t, known, "polling")
				return
			case "engine":
				v.Status = "error"
				require.False(t, sample(0), "proxy")
				v.EngineDown = true
			case "missing":
				r = model.DockerContainer{}
			case "stopped":
				r.State = "exited"
				require.False(t, sample(0), "normal")
				r.Crash = true
			case "unhealthy":
				r.Health = ""
				require.False(t, sample(0), "unknown")
				r.Health = "unhealthy"
			}
			for i := 0; i < tt.duration; i++ {
				require.False(t, sample(i), "premature at %d", i)
			}
			require.True(t, sample(tt.duration), "boundary")
			w.active = true
			for _, status := range []string{"offline", "pending", "stale", "error"} {
				v.Status = status
				v.EngineDown = false
				known, _ := observe(tt.duration + 1)
				require.True(t, !known && w.active, "false recovery: %s", status)
			}
			v.Status = "ready"
			r = model.DockerContainer{ID: "b", State: "running", Health: "healthy"}
			known, bad := observe(tt.duration + 2)
			require.True(t, known && !bad, "replacement")
		})
	}
}

func TestDockerClockGapBetweenTicks(t *testing.T) {
	now := time.Unix(100, 0)
	w := dockerWatch{active: true, session: "s", id: "a", last: now.Add(-time.Second), coverage: now.Add(-time.Minute), epoch: 4}
	v := model.DockerInventory{Session: "s", Status: "ready", EventEpoch: 4, EventLoss: 1}
	rule := &model.Rule{Docker: &model.DockerCondition{Kind: "restart", Count: 3}, Duration: 3}
	for i := 0; i <= 3; i++ {
		known, bad := w.observe(rule, v, model.DockerContainer{ID: "a", State: "running"}, now.Add(time.Duration(i)*time.Second))
		require.Equal(t, i == 3, known)
		require.False(t, bad)
		require.True(t, w.active)
	}
}

func TestDockerCoverageFairAndBounded(t *testing.T) {
	server := &model.Server{Common: model.Common{ID: 7, UserID: 8}}
	model.InitServer(server)
	lease := server.AttachStateStream(alertTestStateStream{})
	defer lease.Clear()
	stream := newCapturedTaskStream()
	server.SetTaskStream(stream)
	server.EnableDockerStream(stream, false)
	replaceServerSharedForSecurityTest(t, server)
	replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleAdmin}})
	now := time.Now()
	require.True(t, lease.UpdateState(&model.HostState{}, now))
	var rows []string
	for i := 0; i < 512; i++ {
		rows = append(rows, fmt.Sprintf(`{"i":"%064x","n":"app%03d","g":"sample","s":"running"}`, i+1, i))
	}
	report := func(seq uint64, at time.Time) {
		data := `{"f":[` + strings.Join(rows, ",") + `]}`
		require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Successful: true, Data: data}, at))
	}
	report(1, now)
	rules := make([]*model.AlertRule, 9)
	for i := range rules {
		rules[i] = &model.AlertRule{Common: model.Common{ID: uint64(i + 1), UserID: 5}, NotificationGroupID: 3, TriggerMode: 1,
			Rules: []*model.Rule{{Type: "docker", Docker: &model.DockerCondition{Kind: "missing"}, Cover: model.RuleCoverIgnoreAll, Ignore: map[uint64]bool{7: true}, Duration: 60}}}
	}
	var m dockerMonitor
	coverage := m.tick(rules, now)
	require.Len(t, m.watches, 4096)
	require.Equal(t, 512, coverage.skipped)
	require.Equal(t, 9, coverage.limited)
	for _, a := range rules {
		require.NotNil(t, m.watches[dockerWatchKey{a, "app000"}])
	}
	retained := m.watches[dockerWatchKey{rules[0], "app000"}]
	retained.active = true
	rows[0] = strings.Replace(rows[0], "app000", "newname", 1)
	report(2, now.Add(3*time.Second))
	coverage = m.tick(rules, now.Add(3*time.Second))
	require.Positive(t, coverage.skipped)
	require.Same(t, retained, m.watches[dockerWatchKey{rules[0], "app000"}])
	coverage = m.tick(rules[:7], now.Add(6*time.Second))
	require.Zero(t, coverage.skipped)
	require.NotNil(t, m.watches[dockerWatchKey{rules[0], "newname"}])
	require.Len(t, m.watches, 7*513)
	// Narrow or unmatched rules must leave spare slots to broad rules.
	for i, filter := range []struct {
		name, image string
		total       int
	}{
		{"app001", "", 512 + 8}, {"", "other", 512},
	} {
		m = dockerMonitor{}
		for _, a := range rules[1:] {
			d := a.Rules[0].Docker
			d.Name, d.Image = filter.name, filter.image
		}
		coverage = m.tick(rules, now.Add(time.Duration(9+3*i)*time.Second))
		require.Zero(t, coverage.skipped)
		require.Len(t, m.watches, filter.total)
	}
	// Remove the rule owner's permissions while the inventory is still live.
	UserLock.Lock()
	UserInfoMap[5] = model.UserInfo{Role: model.RoleMember}
	UserLock.Unlock()
	m.tick(rules, now.Add(15*time.Second))
	require.Empty(t, m.watches)
}

func TestDockerPartialRecovery(t *testing.T) {
	for _, scenario := range []string{"partial", "retry", "removed", "edited", "revoked"} {
		t.Run(scenario, func(t *testing.T) {
			before, oldCache, oldAlerts := NotificationShared, Cache, Alerts
			defer func() { NotificationShared, Cache, Alerts = before, oldCache, oldAlerts }()
			Cache = cache.New(time.Minute, 0)
			server := &model.Server{Common: model.Common{ID: 7, UserID: 8}}
			replaceServerSharedForSecurityTest(t, server)
			replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleAdmin}})
			enabled := true
			a := &model.AlertRule{Common: model.Common{ID: 1, UserID: 5}, Enable: &enabled, NotificationGroupID: 3, Rules: []*model.Rule{{Type: "docker", Docker: &model.DockerCondition{Kind: "missing"}}}}
			Alerts = []*model.AlertRule{a}
			first := &model.Notification{Common: model.Common{ID: 1}}
			second := &model.Notification{Common: model.Common{ID: 2}}
			nc := newNotificationClassWithItems(first, second)
			NotificationShared = nc
			nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 3}}, []uint64{1, 2})
			alerts, recoveries := map[uint64]int{}, map[uint64]int{}
			nc.sendForTest = func(n *model.Notification, text string, _ *model.Server) error {
				if strings.Contains(text, "RECOVERED") {
					recoveries[n.ID]++
					return nil
				}
				alerts[n.ID]++
				if n.ID == 2 && alerts[n.ID] == 1 {
					return errors.New("offline")
				}
				return nil
			}
			m := dockerMonitor{slots: make(chan struct{}, 4)}
			w := new(dockerWatch)
			k := dockerWatchKey{a, "app"}
			now := time.Now()
			step := func(sec int, bad bool) {
				m.transition(k, w, server, true, bad, now.Add(time.Duration(sec)*time.Second))
				require.Eventually(t, func() bool { return len(m.slots) == 0 }, time.Second, time.Millisecond)
			}
			step(0, true)
			step(3, true)
			require.Equal(t, map[uint64]int{1: 1, 2: 1}, alerts)
			Cache.Flush()
			switch scenario {
			case "retry":
				step(36, true)
				step(39, true)
				require.Equal(t, map[uint64]int{1: 1, 2: 2}, alerts)
			case "removed":
				nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 3}}, []uint64{2})
			case "edited":
				nc.listMu.Lock()
				nc.groupToIDList[3][1] = &model.Notification{Common: model.Common{ID: 1, UpdatedAt: now}}
				nc.listMu.Unlock()
			case "revoked":
				UserLock.Lock()
				delete(UserInfoMap, 5)
				UserLock.Unlock()
			}
			recovery := 6
			if scenario == "retry" {
				recovery = 42
			}
			step(recovery, false)
			step(recovery+3, false)
			step(recovery+6, false)
			switch scenario {
			case "retry":
				require.Equal(t, map[uint64]int{1: 1, 2: 1}, recoveries)
			case "partial":
				require.Equal(t, map[uint64]int{1: 1}, recoveries)
			default:
				require.Empty(t, recoveries)
			}
		})
	}
}
func TestDockerAlertDeliveryGuard(t *testing.T) {
	ctx := context.WithValue(context.Background(), dockerDeliveryKey{}, dockerDelivery{guard: func() bool { return false }})
	require.False(t, dockerDeliveryFrom(ctx).allowed())
	require.True(t, dockerDeliveryFrom(context.Background()).allowed())
	require.Equal(t, 30*time.Second, notificationRetryDelay(0))
	require.Equal(t, 15*time.Minute, notificationRetryDelay(time.Hour))
}

func TestDockerAlertBackoffAndRecovery(t *testing.T) {
	var m dockerMonitor
	w := new(dockerWatch)
	a := &model.AlertRule{Rules: []*model.Rule{{Type: "docker", Docker: &model.DockerCondition{Kind: "engine"}}}}
	k := dockerWatchKey{a, ""}
	now := time.Unix(100, 0)
	sample := func(sent, ok bool, at time.Time) {
		w.sending = sent
		w.cancel = func() {}
		w.result = make(chan bool, 1)
		w.result <- ok
		m.transition(k, w, nil, true, sent, at)
	}
	for _, attempt := range []struct{ at, retry time.Duration }{{0, 30}, {30, 90}} {
		sample(true, false, now.Add(attempt.at*time.Second))
		require.False(t, w.active)
		require.Equal(t, now.Add(attempt.retry*time.Second), w.retry)
	}
	sample(true, true, now.Add(90*time.Second))
	require.True(t, w.active)
	require.Zero(t, w.backoff)
	m.transition(k, w, nil, false, false, now.Add(93*time.Second))
	require.True(t, w.active, "unknown resolved")
	sample(false, true, now.Add(96*time.Second))
	require.False(t, w.active, "recovery")
}

func TestDockerPlannedOperations(t *testing.T) {
	const id = 77777
	defer func() { operations.Lock(); delete(operations.pauses, id); operations.Unlock() }()
	pauseDocker(id, "api", false)
	now := time.Now()
	paused, deleted := pausedDocker(id, "api", now)
	require.True(t, paused && !deleted, "maintenance")
	paused, _ = pausedDocker(id, "worker", now)
	require.False(t, paused, "neighbor")
	paused, _ = pausedDocker(id+1, "api", now)
	require.False(t, paused, "other server")
	paused, _ = pausedDocker(id, "api", now.Add(time.Minute))
	require.False(t, paused, "unbounded")
	pauseDocker(id, "api", true)
	paused, deleted = pausedDocker(id, "api", time.Now())
	require.True(t, paused && deleted, "planned deletion")
	clearPause(id, "api")
	paused, _ = pausedDocker(id, "api", time.Now())
	require.False(t, paused, "refused action")
}
