package singleton

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	pb "github.com/nezhahq/nezha/proto"
	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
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
			for _, status := range []string{"offline", "pending", "stale", "error", "limit"} {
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

func TestDockerRestartEvidenceAcrossReports(t *testing.T) {
	server := &model.Server{}
	model.InitServer(server)
	stream := newCapturedTaskStream()
	server.SetTaskStream(stream)
	server.EnableDockerStream(stream, false)
	send := func(seq uint64, at int64, frame *pb.DockerReport) model.DockerInventory {
		frame.Sampled = at
		data, err := proto.Marshal(frame)
		require.NoError(t, err)
		now := time.Unix(at, 0)
		require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Successful: frame.Failure == "", Payload: data}, now))
		return server.DockerInventory(now)
	}
	first := send(1, 1000, &pb.DockerReport{Full: true, Epoch: 7})
	require.Equal(t, "ready", first.Status)
	require.Empty(t, first.Containers)
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "app", Image: "sample", State: "running", Restarts: "1001 1002 1003"}
	view := send(2, 1003, &pb.DockerReport{Rows: []*pb.DockerRow{row}})
	require.Len(t, view.Containers, 1)
	rule := &model.Rule{Docker: &model.DockerCondition{Kind: "restart", Count: 3}, Duration: 6}
	var w dockerWatch
	known, bad := w.observe(rule, view, view.Containers[0], time.Unix(1003, 0))
	require.True(t, known && bad)
	w.active = true
	// The failed report and a fresh checkpoint fall between two alert scans.
	send(3, 1004, &pb.DockerReport{Failure: "engine"})
	row.Restarts = ""
	view = send(4, 1006, &pb.DockerReport{Full: true, Epoch: 7, Rows: []*pb.DockerRow{row}})
	for at := int64(1006); at <= 1012; at += 3 {
		known, bad = w.observe(rule, view, view.Containers[0], time.Unix(at, 0))
		require.Equal(t, at == 1012, known)
		require.False(t, bad)
	}
}

func TestDockerBetweenTicks(t *testing.T) {
	start := time.Unix(1000, 0)
	server := &model.Server{Common: model.Common{ID: 7, UserID: 8}}
	model.InitServer(server)
	stream := newCapturedTaskStream()
	server.SetTaskStream(stream)
	server.EnableDockerStream(stream, false)
	row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "web", Image: "sample", State: "running", Health: "unhealthy"}
	var seq uint64
	report := func(sec int, present bool) model.DockerInventory {
		now := start.Add(time.Duration(sec) * time.Second)
		seq++
		frame := &pb.DockerReport{Full: true, Sampled: now.Unix()}
		if present {
			frame.Rows = []*pb.DockerRow{row}
		}
		raw, err := proto.Marshal(frame)
		require.NoError(t, err)
		require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Id: seq, Type: 0x444f4302, Successful: true, Payload: raw}, now))
		return server.DockerInventory(now)
	}
	view := report(0, true)
	rule := &model.Rule{Docker: &model.DockerCondition{Kind: "unhealthy"}, Duration: 60}
	w := dockerWatch{}
	sample := func(sec int) bool {
		known, bad := w.observe(rule, view, view.Containers[0], start.Add(time.Duration(sec)*time.Second))
		return known && bad
	}
	for sec := 0; sec <= 57; sec += 3 {
		require.False(t, sample(sec))
	}
	row.Health = "healthy"
	report(58, true)
	row.Health = "unhealthy"
	view = report(59, true)
	for sec := 60; sec < 120; sec += 3 {
		require.False(t, sample(sec))
	}
	require.True(t, sample(120))
	// Briefly reappearing under the same name also resets absence.
	rule.Docker.Kind = "missing"
	w.rule = &model.AlertRule{Rules: []*model.Rule{rule}}
	m := dockerMonitor{}
	visit := func(sec int) {
		m.visit(&dockerSample{server: server, view: view}, dockerWatchKey{name: "web"}, &w, model.DockerContainer{}, start.Add(time.Duration(sec)*time.Second))
	}
	view = report(121, false)
	visit(123)
	report(124, true)
	view = report(125, false)
	visit(126)
	require.Equal(t, start.Add(126*time.Second), w.since)

	lease := server.AttachStateStream(alertTestStateStream{})
	defer lease.Clear()
	now := time.Now()
	reportTime := now.Add(-time.Second)
	real := &pb.DockerReport{Full: true, Sampled: reportTime.Unix()}
	b, err := proto.Marshal(real)
	require.NoError(t, err)
	require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Id: seq + 1, Type: 0x444f4302, Successful: true, Payload: b}, reportTime))
	require.True(t, lease.UpdateState(&model.HostState{}, now.Add(-2*model.AlertSampleMaxAge)))
	require.Empty(t, dockerObservation(server).Status)
	// A new report can arrive after the tick starts and before this server is read.
	scanStart := now.Add(-time.Millisecond)
	require.True(t, lease.UpdateState(&model.HostState{}, now))
	require.True(t, server.RuntimeSnapshot().LastActive.After(scanStart))
	require.Equal(t, "ready", dockerObservation(server).Status)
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
	var rows []*pb.DockerRow
	for i := 0; i < 512; i++ {
		rows = append(rows, &pb.DockerRow{Id: fmt.Sprintf("%064x", i+1), Name: fmt.Sprintf("app%03d", i), Image: "sample", State: "running"})
	}
	report := func(seq uint64, at time.Time) {
		data, err := proto.Marshal(&pb.DockerReport{Full: true, Rows: rows, Sampled: at.Unix()})
		require.NoError(t, err)
		require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Successful: true, Payload: data}, at))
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
	require.Equal(t, 512, (*m.skipped.Load())[7])
	for _, a := range rules {
		require.NotNil(t, m.watches[dockerWatchKey{a.ID, 7, "app000"}])
	}
	// A second owner can start monitoring after the first filled the budget.
	var busy dockerMonitor
	busy.tick(rules, now)
	retained := busy.watches[dockerWatchKey{1, 7, "app000"}]
	retained.active = true
	retained.retry = now.Add(time.Hour)
	other, _ := dockerTestServer(t, 8, 9, now)
	replaceServerSharedForSecurityTest(t, server, other)
	UserLock.Lock()
	UserInfoMap[9] = model.UserInfo{Role: model.RoleMember}
	UserLock.Unlock()
	own := *rules[0]
	own.ID, own.UserID = 10, 9
	own.Rules = []*model.Rule{{Type: "docker", Duration: 60, Cover: model.RuleCoverAll, Docker: &model.DockerCondition{Kind: "missing"}}}
	busy.tick(append(rules, &own), now.Add(time.Second))
	require.Len(t, busy.watches, dockerWatchLimit)
	require.Same(t, retained, busy.watches[dockerWatchKey{1, 7, "app000"}])
	require.NotNil(t, busy.watches[dockerWatchKey{10, 8, "web"}])
	require.Zero(t, (*busy.skipped.Load())[8])
	retained = m.watches[dockerWatchKey{1, 7, "app000"}]
	rows[0].Name = "newname"
	report(2, now.Add(3*time.Second))
	coverage = m.tick(rules, now.Add(3*time.Second))
	require.Positive(t, coverage.skipped)
	require.Same(t, retained, m.watches[dockerWatchKey{rules[0].ID, 7, "app000"}])
	coverage = m.tick(rules[:7], now.Add(6*time.Second))
	require.Zero(t, coverage.skipped)
	require.NotNil(t, m.watches[dockerWatchKey{rules[0].ID, 7, "newname"}])
	require.Len(t, m.watches, 7*513)
	// Rebalance while the last baseline is disappearing on the full server.
	var seq uint64 = 2
	for _, otherFirst := range []bool{false, true} {
		var full dockerMonitor
		full.tick(rules[:8], now)
		require.Len(t, full.watches, dockerWatchLimit)
		combined := append(slices.Clone(rules[:8]), &own)
		if otherFirst {
			slices.Reverse(combined)
		}
		saved := rows
		rows = rows[:511]
		seq++
		report(seq, now.Add(time.Duration(seq+1)*time.Second))
		c := full.tick(combined, now.Add(time.Second))
		for _, r := range rules[:8] {
			w := full.watches[dockerWatchKey{r.ID, 7, "app511"}]
			require.NotNil(t, w)
			require.False(t, w.since.IsZero())
		}
		require.Equal(t, 1, c.skipped)
		require.Equal(t, 1, (*full.skipped.Load())[7])
		require.NotNil(t, full.watches[dockerWatchKey{10, 8, "web"}])
		rows = saved
		seq++
		report(seq, now.Add(time.Duration(seq+1)*time.Second))
	}

	// All slots held by pending incidents. Never erase one silently.
	var pending dockerMonitor
	pending.tick(rules[:8], now)
	all := rows
	rows = nil
	report(7, now.Add(8*time.Second))
	noRoom := pending.tick(append(slices.Clone(rules[:8]), &own), now.Add(3*time.Second))
	require.Equal(t, 1, noRoom.skipped)
	require.Equal(t, 1, (*pending.skipped.Load())[8])
	require.Len(t, pending.watches, dockerWatchLimit)
	rows = all
	report(8, now.Add(9*time.Second))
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

func TestDockerNotification(t *testing.T) {
	withTestLocalizer(t, "zh_CN")
	now := time.Date(2027, 1, 1, 12, 30, 0, 0, time.UTC)
	server := &model.Server{Common: model.Common{ID: 7}, Name: "demo", GeoIP: &model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.1"}}}
	p := &model.DockerCondition{Kind: "unhealthy"}
	w := dockerWatch{
		rule:       &model.AlertRule{Common: model.Common{ID: 9}, Name: "web\nchecks", Rules: []*model.Rule{{Docker: p}}},
		notifiedID: strings.Repeat("a", 64), incidentStart: now.Add(-65 * time.Second),
	}
	msg := w.message(server, "api", false, now)
	require.Contains(t, msg, "🔴 [告警] Docker · 健康检查失败\n服务器：demo (#7)\n容器：api (aaaaaaaaaaaa)\n告警规则：web checks (#9)\n持续时间：1m5s\n时间：")
	require.NotContains(t, msg, "IP")
	require.Contains(t, w.message(server, "api", true, now), "🟢 [恢复] Docker · 健康检查已通过")
	p.Kind = "engine"
	require.NotContains(t, w.message(server, "", true, now), "容器：")
}

func TestDockerPartialRecovery(t *testing.T) {
	withTestLocalizer(t, "en_US")
	for _, scenario := range []string{"partial", "retry", "removed", "edited", "revoked", "redirect", "saturated"} {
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
			nc.sendForTest = func(n *model.Notification, text string, target *model.Server) error {
				assert.Equal(t, server.ID, target.ID)
				assert.Equal(t, &model.GeoIP{}, target.GeoIP)
				if strings.HasPrefix(text, "🟢 [Resolved]") {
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
			w := &dockerWatch{rule: a, owner: server.GetUserID()}
			k := dockerWatchKey{a.ID, server.ID, "app"}
			now := time.Now()
			step := func(sec int, bad bool) {
				m.mu.Lock()
				m.transition(k, w, server, true, bad, now.Add(time.Duration(sec)*time.Second))
				m.mu.Unlock()
				require.Eventually(t, func() bool {
					m.mu.Lock()
					defer m.mu.Unlock()
					return w.cancel == nil
				}, time.Second, time.Millisecond)
			}
			step(0, true)
			step(3, true)
			require.Equal(t, map[uint64]int{1: 1, 2: 1}, alerts)

			switch scenario {
			case "redirect":
				nc.listMu.Lock()
				nc.groupToIDList[3][1] = &model.Notification{Common: model.Common{ID: 1, UpdatedAt: now}}
				nc.listMu.Unlock()
				step(36, true)
				require.Equal(t, map[uint64]int{1: 2, 2: 2}, alerts)
			case "saturated":
				for range cap(m.slots) {
					m.slots <- struct{}{}
				}
				step(36, false)
				for range cap(m.slots) {
					<-m.slots
				}
				fallthrough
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
			if scenario == "retry" || scenario == "redirect" || scenario == "saturated" {
				recovery = 42
			}
			step(recovery, false)
			step(recovery+3, false)
			step(recovery+6, false)
			switch scenario {
			case "retry", "redirect", "saturated":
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
	k := dockerWatchKey{}
	now := time.Unix(100, 0)
	sample := func(sent, ok bool, at time.Time) {
		w.sending = sent
		w.cancel = func() {}
		w.complete(ok, at)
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

func TestDockerPlannedScaleDown(t *testing.T) {
	const id = 77778
	defer func() { operations.Lock(); delete(operations.pauses, id); operations.Unlock() }()
	names := []string{"web-1", "web-2", "web-3"}
	scope := composeScope{"project", "web", 2, names}
	rule := &model.AlertRule{Rules: []*model.Rule{{Docker: &model.DockerCondition{Kind: "missing"}, Duration: 60}}}
	s := &dockerSample{server: &model.Server{Common: model.Common{ID: id}}, view: model.DockerInventory{Status: "ready"}}
	key := func(name string) dockerWatchKey { return dockerWatchKey{1, id, name} }
	for _, code := range []string{"uncertain", "reverted", "done"} {
		now := time.Now()
		m := dockerMonitor{watches: map[dockerWatchKey]*dockerWatch{}}
		for _, name := range append(names, "db") {
			w := &dockerWatch{rule: rule}
			m.watches[key(name)] = w
			m.visit(s, key(name), w, model.DockerContainer{ID: name}, now)
		}
		for _, name := range names {
			pauseDocker(id, name, false)
		}
		reply := scope.complete(id, &pb.DockerResponse{Code: code, Project: "project", Service: "web", Replicas: 2, Affected: names, Removed: []string{"web-3"}})
		require.Equal(t, code, reply.Code)
		for _, name := range []string{"db", "web-3"} {
			k := key(name)
			m.visit(s, k, m.watches[k], model.DockerContainer{}, now.Add(3*time.Second))
			if name == "web-3" && code == "done" {
				require.NotContains(t, m.watches, k)
			} else {
				require.False(t, m.watches[k].since.IsZero())
			}
		}
	}
}

func dockerTestServer(t *testing.T, id, owner uint64, now time.Time) (*model.Server, func(bool)) {
	server := &model.Server{Common: model.Common{ID: id, UserID: owner}}
	model.InitServer(server)
	lease := server.AttachStateStream(alertTestStateStream{})
	t.Cleanup(func() { lease.Clear() })
	require.True(t, lease.UpdateState(&model.HostState{}, now))
	stream := newCapturedTaskStream()
	server.SetTaskStream(stream)
	server.EnableDockerStream(stream, false)
	var seq uint64
	report := func(present bool) {
		seq++
		frame := &pb.DockerReport{Full: true, Sampled: now.Unix()}
		if present {
			frame.Rows = []*pb.DockerRow{{Id: fmt.Sprintf("%064x", id), Name: "web", Image: "sample", State: "running"}}
		}
		data, err := proto.Marshal(frame)
		require.NoError(t, err)
		require.False(t, server.ReceiveDocker(stream, &pb.TaskResult{Type: 0x444f4302, Id: seq, Successful: true, Payload: data}, now.Add(time.Duration(seq)*time.Second)))
	}
	report(true)
	return server, report
}

func TestDockerExcludedServerDeletion(t *testing.T) {
	condition := &model.DockerCondition{Kind: "missing"}
	old := &model.AlertRule{Rules: []*model.Rule{{Cover: model.RuleCoverAll, Docker: condition, Ignore: map[uint64]bool{8: true}}}}
	next := &model.AlertRule{Rules: []*model.Rule{{Cover: model.RuleCoverAll, Docker: condition}}}
	require.True(t, narrowerDockerScope(old, next, nil))
	require.False(t, narrowerDockerScope(old, next, map[uint64]*model.Server{8: {}}))
}

func TestDockerMonitorRestartAndServerScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	defer sql.Close()
	require.NoError(t, db.AutoMigrate(&model.DockerAlertState{}))
	now := time.Now()
	one, report := dockerTestServer(t, 7, 5, now)
	two, _ := dockerTestServer(t, 8, 5, now)
	replaceServerSharedForSecurityTest(t, one, two)
	replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleMember}})
	rule := &model.AlertRule{Common: model.Common{ID: 1, UserID: 5, UpdatedAt: now}, NotificationGroupID: 3, TriggerMode: 1,
		Rules: []*model.Rule{{Type: "docker", Duration: 60, Docker: &model.DockerCondition{Kind: "missing"}, Cover: model.RuleCoverIgnoreAll, Ignore: map[uint64]bool{7: true, 8: true}}}}
	key := dockerWatchKey{1, 7, "web"}
	m := &dockerMonitor{db: db}
	tick := func(sec int) { m.tick([]*model.AlertRule{rule}, now.Add(time.Duration(sec)*time.Second)) }
	tick(0)
	require.Len(t, m.watches, 2)
	report(false)
	two.SetUserID(6)
	tick(3)
	require.Len(t, m.watches, 1)
	require.NotNil(t, m.watches[key])
	clone := *rule
	clone.UpdatedAt = now.Add(time.Millisecond)
	keep := *rule.Rules[0]
	keep.Ignore = map[uint64]bool{7: true}
	clone.Rules = []*model.Rule{&keep}
	rule = &clone
	tick(6)
	require.NotNil(t, m.watches[key])
	require.Equal(t, now.Add(3*time.Second), m.watches[key].since)
	m = &dockerMonitor{db: db}
	tick(33)
	w := m.watches[key]
	require.NotNil(t, w)
	require.Equal(t, now.Add(33*time.Second), w.since)
	view := one.DockerInventory(now)
	for sec := 36; sec <= 93; sec += 3 {
		known, bad := w.observe(rule.Rules[0], view, model.DockerContainer{AlertRevision: view.LastSeenSeq(key.name, "")}, now.Add(time.Duration(sec)*time.Second))
		require.Equal(t, sec == 93, known && bad)
	}
	w.active, w.dirty = true, true
	w.receipts = map[uint64]dockerReceipt{11: {Revision: now}}
	m.flush()
	m = &dockerMonitor{db: db}
	tick(123)
	w = m.watches[key]
	require.True(t, w.active)
	require.True(t, w.receipts[11].Revision.Equal(now))
	for sec := 126; sec <= 189; sec += 3 {
		tick(sec)
	}
	require.True(t, w.active)
	require.Zero(t, m.serial, "no duplicate delivery or false recovery")
	edited := *rule
	edited.UpdatedAt = now.Add(time.Second)
	rule = &edited
	tick(192)
	require.Empty(t, m.watches)
	report(true)
	tick(195)
	require.Len(t, m.watches, 1)
	// A confirmed deletion may arrive before the monitor's first scan.
	previousDB := DB
	DB = db
	defer func() { DB = previousDB }()
	retireDockerTargets(7, []string{"web"})
	report(false)
	m = &dockerMonitor{db: db}
	tick(198)
	require.Empty(t, m.watches)
	report(true)
	tick(201)
	require.Len(t, m.watches, 1)
	m.tick(nil, now.Add(204*time.Second))
	var n int64
	require.NoError(t, db.Model(&model.DockerAlertState{}).Count(&n).Error)
	require.Zero(t, n)
}

// Simulate a restart between the first acknowledgement and the second reply.
// Recipient order is intentionally unspecified.
func TestDockerInFlightReceiptRestart(t *testing.T) {
	withTestLocalizer(t, "en_US")
	for _, continuing := range []bool{true, false} {
		t.Run(fmt.Sprint("continuing=", continuing), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, db.AutoMigrate(&model.DockerAlertState{}))
			prev, oldCache, oldAlerts := NotificationShared, Cache, Alerts
			defer func() { NotificationShared, Cache, Alerts = prev, oldCache, oldAlerts }()
			Cache = cache.New(time.Minute, 0)
			server := &model.Server{Common: model.Common{ID: 7, UserID: 5}}
			replaceServerSharedForSecurityTest(t, server)
			replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleMember}})
			enabled := true
			a := &model.AlertRule{Common: model.Common{ID: 1, UserID: 5}, Enable: &enabled, NotificationGroupID: 3, TriggerMode: 1, Rules: []*model.Rule{{Type: "docker", Duration: 3, Docker: &model.DockerCondition{Kind: "missing"}}}}
			Alerts = []*model.AlertRule{a}
			nc := newNotificationClassWithItems(&model.Notification{Common: model.Common{ID: 1}}, &model.Notification{Common: model.Common{ID: 2}})
			NotificationShared = nc
			nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 3}}, []uint64{1, 2})
			entered, release := make(chan struct{}), make(chan struct{})
			var first uint64
			var delivered []uint64
			nc.sendForTest = func(n *model.Notification, msg string, _ *model.Server) error {
				if first == 0 {
					first = n.ID
					delivered = append(delivered, n.ID)
					return nil
				}
				close(entered)
				<-release
				return errors.New("interrupted")
			}
			k := dockerWatchKey{a.ID, server.ID, "web"}
			w := &dockerWatch{rule: a, owner: 5, id: strings.Repeat("a", 64)}
			m := &dockerMonitor{db: db, slots: make(chan struct{}, 4), watches: map[dockerWatchKey]*dockerWatch{k: w}}
			wait := func() {
				require.Eventually(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return w.cancel == nil }, time.Second, time.Millisecond)
			}
			m.mu.Lock()
			m.transition(k, w, server, true, true, time.Now())
			m.mu.Unlock()
			select {
			case <-entered:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("no second send")
			}
			next := &dockerMonitor{db: db, slots: make(chan struct{}, 4)}
			err = next.restore(map[uint64]*model.AlertRule{a.ID: a})
			m.mu.Lock()
			m.db = nil
			m.mu.Unlock()
			close(release)
			wait()
			require.NoError(t, err)
			m, w = next, next.watches[k]
			require.NotNil(t, w)
			require.Contains(t, w.receipts, first)
			var recovered []uint64
			nc.sendForTest = func(n *model.Notification, msg string, _ *model.Server) error {
				if strings.HasPrefix(msg, "🟢 [Resolved]") {
					assert.Contains(t, msg, "Container: web (aaaaaaaaaaaa)")
					assert.NotContains(t, msg, "Duration:")
					recovered = append(recovered, n.ID)
				} else {
					delivered = append(delivered, n.ID)
				}
				return nil
			}
			if continuing {
				m.mu.Lock()
				m.transition(k, w, server, true, true, time.Now())
				m.mu.Unlock()
				wait()
				require.ElementsMatch(t, []uint64{1, 2}, delivered)
			}
			m.mu.Lock()
			m.visit(&dockerSample{server: server, view: model.DockerInventory{Status: "ready"}}, k, w, model.DockerContainer{Name: "web", ID: strings.Repeat("b", 64)}, time.Now())
			m.mu.Unlock()
			wait()
			require.ElementsMatch(t, delivered, recovered)
		})
	}
}

func TestDockerAbsentContinuityAndRestartClock(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, scenario := range []string{"continuous", "limit", "matching-image", "other-image", "ahead", "behind"} {
		t.Run(scenario, func(t *testing.T) {
			server := &model.Server{}
			model.InitServer(server)
			stream := newCapturedTaskStream()
			server.SetTaskStream(stream)
			server.EnableDockerStream(stream, false)
			seq := uint64(0)
			row := &pb.DockerRow{Id: strings.Repeat("a", 64), Name: "web", Image: "api:1", State: "running"}
			send := func(sec int, offset int64, image string) model.DockerInventory {
				seq++
				at := start.Add(time.Duration(sec) * time.Second)
				frame := &pb.DockerReport{Full: true, Sampled: at.Unix() + offset}
				if image == "limit" {
					frame = &pb.DockerReport{Failure: image}
				} else if image != "" {
					row.Image = image
					frame.Rows = []*pb.DockerRow{row}
					if offset != 0 {
						frame.Epoch = 1
						row.Restarts = fmt.Sprintf("%d %d", frame.Sampled-1, frame.Sampled)
					}
				}
				raw, err := proto.Marshal(frame)
				require.NoError(t, err)
				server.ReceiveDocker(stream, &pb.TaskResult{Id: seq, Successful: frame.Failure == "", Payload: raw}, at)
				return server.DockerInventory(at)
			}
			rule := &model.Rule{Duration: 60, Docker: &model.DockerCondition{Kind: "missing", Image: "api:1"}}
			w := dockerWatch{rule: &model.AlertRule{Rules: []*model.Rule{rule}}}
			if scenario == "ahead" || scenario == "behind" {
				offset := int64(8)
				if scenario == "behind" {
					offset = -8
				}
				v := send(0, offset, "api:1")
				rule.Duration, rule.Docker.Kind, rule.Docker.Count = 3, "restart", 2
				for _, sec := range []int{0, 3} {
					known, bad := w.observe(rule, v, v.Containers[0], start.Add(time.Duration(sec)*time.Second))
					require.True(t, known)
					require.Equal(t, sec == 0, bad)
				}
				return
			}
			v := send(-1, 0, "api:1")
			w.observe(rule, v, v.Containers[0], start.Add(-time.Second))
			s := dockerSample{server: server}
			m := dockerMonitor{}
			for sec := 0; sec <= 60; sec += 3 {
				if sec == 60 {
					switch scenario {
					case "limit":
						send(58, 0, "limit")
						send(59, 0, "")
					case "matching-image":
						send(58, 0, "api:1")
						send(59, 0, "api:2")
					case "other-image":
						send(58, 0, "api:3")
						send(59, 0, "api:2")
					}
				}
				img := "api:2"
				if scenario == "limit" {
					img = ""
				}
				s.view = send(sec, 0, img)
				require.Zero(t, s.view.EventEpoch) // Poll-only inventory.
				m.visit(&s, dockerWatchKey{name: "web"}, &w, model.DockerContainer{}, start.Add(time.Duration(sec)*time.Second))
			}
			if scenario == "matching-image" || scenario == "limit" {
				require.Equal(t, start.Add(time.Minute), w.since)
			} else {
				require.Equal(t, start, w.since)
			}
			r := model.DockerContainer{AlertRevision: s.view.LastSeenSeq("web", "api:1")}
			known, bad := w.observe(rule, s.view, r, start.Add(time.Minute))
			require.Equal(t, scenario == "continuous" || scenario == "other-image", known && bad)

		})
	}
}

func TestDockerRestorePublicationAndRetirement(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	defer sql.Close()
	require.NoError(t, db.AutoMigrate(&model.DockerAlertState{}))
	now := time.Now()
	a := &model.AlertRule{Common: model.Common{ID: 1, UserID: 5, UpdatedAt: now}, NotificationGroupID: 3, TriggerMode: 1, Rules: []*model.Rule{{Type: "docker", Duration: 60, Docker: &model.DockerCondition{Kind: "missing"}, Cover: model.RuleCoverIgnoreAll, Ignore: map[uint64]bool{7: true, 8: true}}}}
	next := *a
	next.UpdatedAt = now.Add(time.Second)
	b := *a.Rules[0]
	b.Ignore = map[uint64]bool{8: true}
	next.Rules = []*model.Rule{&b}
	row := model.DockerAlertState{RuleID: 1, ServerID: 8, Name: "web", ContainerID: "old", Owner: 5, Active: true, Revision: next.UpdatedAt.UnixNano(), Receipts: `{"1":{"Revision":"2026-01-01T00:00:00Z","Container":"old"}}`}
	key := dockerWatchKey{1, 8, "web"}
	server, report := dockerTestServer(t, 8, 5, now)
	report(false)
	replaceServerSharedForSecurityTest(t, server)
	replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleMember}})
	t.Run("newer-revision", func(t *testing.T) {
		require.NoError(t, db.Create(&row).Error)
		// Neither a delayed delete nor a stale write may touch the newer revision.
		stale := row
		stale.Revision = a.UpdatedAt.UnixNano()
		stale.Receipts = ""
		old := dockerMonitor{db: db, removed: []model.DockerAlertState{stale}, watches: map[dockerWatchKey]*dockerWatch{key: {rule: a, owner: 5, id: "stale", dirty: true}}}
		old.flush()
		m := dockerMonitor{db: db}
		m.tick([]*model.AlertRule{a}, now)
		m.tick([]*model.AlertRule{&next}, now.Add(3*time.Second))
		require.Contains(t, m.watches, key)
		require.Contains(t, m.watches[key].receipts, uint64(1))
		require.Equal(t, "old", m.watches[key].id)
	})
	t.Run("retry-delete", func(t *testing.T) {
		orig := DB
		DB = db
		oldAlerts := Alerts
		Alerts = []*model.AlertRule{&next}
		defer func() { Alerts = oldAlerts }()
		defer func() {
			DB = orig
			dockerAlerts.watches = nil
			dockerAlerts.db = nil
			dockerAlerts.removed = nil
			dockerAlerts.slots = nil
			dockerAlerts.skipped.Store(nil)
		}()
		require.NoError(t, db.Save(&row).Error)
		require.NoError(t, db.Exec("CREATE TRIGGER block BEFORE DELETE ON docker_alert_states BEGIN SELECT RAISE(ABORT,'DB unavailable'); END").Error)
		retireDockerTargets(8, []string{"web"})
		require.NoError(t, db.Exec("DROP TRIGGER block").Error)
		dockerAlerts.tick([]*model.AlertRule{&next}, now.Add(time.Minute))
		require.Empty(t, dockerAlerts.watches)
		var count int64
		require.NoError(t, db.Model(&model.DockerAlertState{}).Count(&count).Error)
		require.Zero(t, count)
	})
}

func TestDockerIncidentIDsPerRecipient(t *testing.T) {
	withTestLocalizer(t, "en_US")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	defer sql.Close()
	require.NoError(t, db.AutoMigrate(&model.DockerAlertState{}))
	prev, oldCache, oldAlerts := NotificationShared, Cache, Alerts
	defer func() { NotificationShared, Cache, Alerts = prev, oldCache, oldAlerts }()
	Cache = cache.New(time.Minute, 0)
	server := &model.Server{Common: model.Common{ID: 7, UserID: 5}}
	replaceServerSharedForSecurityTest(t, server)
	replaceUserInfoMapForSecurityTest(t, map[uint64]model.UserInfo{5: {Role: model.RoleAdmin}})
	yes := true
	a := &model.AlertRule{Common: model.Common{ID: 1, UserID: 5}, Enable: &yes, NotificationGroupID: 3, TriggerMode: 1, Rules: []*model.Rule{{Type: "docker", Duration: 3, Docker: &model.DockerCondition{Kind: "unhealthy"}}}}
	Alerts = []*model.AlertRule{a}
	nc := newNotificationClassWithItems(&model.Notification{Common: model.Common{ID: 1}}, &model.Notification{Common: model.Common{ID: 2}})
	NotificationShared = nc
	nc.UpdateGroup(&model.NotificationGroup{Common: model.Common{ID: 3}}, []uint64{1, 2})
	sent := map[uint64][]string{}
	offline := true
	nc.sendForTest = func(n *model.Notification, msg string, _ *model.Server) error {
		prefix := "+"
		if strings.HasPrefix(msg, "🟢") {
			if n.ID == 2 && offline {
				return errors.New("offline")
			}
			prefix = "-"
		}
		_, s, ok := strings.Cut(msg, "Container: web (")
		if assert.True(t, ok) {
			sent[n.ID] = append(sent[n.ID], prefix+s[:12])
		}
		return nil
	}
	k := dockerWatchKey{a.ID, server.ID, "web"}
	w := &dockerWatch{rule: a, owner: 5, id: strings.Repeat("a", 64)}
	m := &dockerMonitor{db: db, slots: make(chan struct{}, 4), watches: map[dockerWatchKey]*dockerWatch{k: w}}
	step := func(bad bool) {
		m.mu.Lock()
		m.transition(k, w, server, true, bad, time.Now())
		m.mu.Unlock()
		require.Eventually(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return w.cancel == nil }, time.Second, time.Millisecond)
	}
	step(true)
	w.id = strings.Repeat("b", 64)
	step(false)
	step(true)
	m = &dockerMonitor{db: db, slots: make(chan struct{}, 4)}
	require.NoError(t, m.restore(map[uint64]*model.AlertRule{1: a}))
	w = m.watches[k]
	require.NotNil(t, w)
	offline = false
	step(false)
	require.Equal(t, []string{"+aaaaaaaaaaaa", "-aaaaaaaaaaaa", "+bbbbbbbbbbbb", "-bbbbbbbbbbbb"}, sent[1])
	require.Equal(t, []string{"+aaaaaaaaaaaa", "-aaaaaaaaaaaa"}, sent[2])
}
