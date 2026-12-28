package singleton

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

func setupServerSnapshotTest(t *testing.T) {
	t.Helper()
	setupOnlineHistoryTestDB(t)
	restoreServerLookups(t)
	require.NoError(t, DB.AutoMigrate(&model.ServerSnapshot{}, &model.Transfer{}))
	previousServers, previousWriter := ServerShared, ServerSnapshotShared
	ServerSnapshotShared = NewServerSnapshotWriter()
	t.Cleanup(func() { ServerShared, ServerSnapshotShared = previousServers, previousWriter })
}

// restartDashboard loads the servers again the way a dashboard start does.
func restartDashboard(t *testing.T) *model.Server {
	t.Helper()
	ServerShared = NewServerClass()
	ServerSnapshotShared = NewServerSnapshotWriter()
	s, ok := ServerShared.Get(1)
	require.True(t, ok)
	return s
}

func reportHost(t *testing.T, s *model.Server, host model.Host) model.HostReportResult {
	t.Helper()
	result, err := ApplyHostReport(s, &host)
	require.NoError(t, err)
	if result.HostChanged { // as the RPC handler does
		ServerSnapshotShared.MarkDirty(s.ID)
	}
	return result
}

// reportState reports a state. Out must be non-zero as well: the transfer
// snapshots are only taken over from a report while one of them is zero.
func reportState(t *testing.T, lease model.StateStreamLease, s *model.Server, state model.HostState) {
	t.Helper()
	at := time.Now()
	require.True(t, lease.UpdateState(&state, at))
	ServerSnapshotShared.ObserveState(s.ID, at)
}

func recordedTransfer(t *testing.T) (in, out uint64) {
	t.Helper()
	var sum struct{ In, Out uint64 }
	require.NoError(t, DB.Model(&model.Transfer{}).Select("COALESCE(SUM(`in`), 0) AS `in`, COALESCE(SUM(`out`), 0) AS `out`").Where("server_id = ?", 1).Scan(&sum).Error)
	return sum.In, sum.Out
}

func TestServerSnapshotRestoresLastKnownData(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	host := model.Host{Platform: "debian", PlatformVersion: "12", CPU: []string{"Example CPU"}, MemTotal: 8 << 30, DiskTotal: 64 << 30, Arch: "amd64", BootTime: 1000, Version: "1.2.3"}
	reportHost(t, s, host)
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{CPU: 12.5, MemUsed: 2 << 30, DiskUsed: 10 << 30, Uptime: 3600, Load1: 0.5, NetInTransfer: 100, NetOutTransfer: 50})
	_, changed := s.SwapGeoIP(model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.1"}, CountryCode: "de"})
	require.True(t, changed)
	ServerSnapshotShared.MarkDirty(s.ID)
	ServerSnapshotShared.Flush(false)

	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.NotContains(t, row.Host+row.State+row.CountryCode, "192.0.2.1", "IP addresses are not persisted")
	reportedAt := s.RuntimeSnapshot().LastActive
	require.True(t, row.LastActive.Equal(reportedAt), "the snapshot keeps the last report time: got %v, want %v", row.LastActive, reportedAt)

	restored := restartDashboard(t)
	runtime := restored.RuntimeSnapshot()
	require.False(t, runtime.Reporting)
	require.True(t, runtime.LastActive.Equal(reportedAt), "restored from the snapshot without online history")
	require.Equal(t, host, *runtime.Host)
	require.Equal(t, 12.5, runtime.State.CPU)
	require.Equal(t, uint64(3600), runtime.State.Uptime)
	require.Equal(t, uint64(100), runtime.State.NetInTransfer)
	require.Equal(t, "de", restored.GeoIP.CountryCode)
	require.Equal(t, "de", runtime.CountryCode)
	require.Empty(t, restored.GeoIP.IP.Join())
	_, changed = restored.SwapGeoIP(model.GeoIP{CountryCode: "de"})
	require.False(t, changed, "the same country is not written again")
	require.Equal(t, uint64(100), runtime.PrevTransferInSnapshot)
	require.Equal(t, uint64(50), runtime.PrevTransferOutSnapshot)

	// Back online with the same boot time: not treated as an Agent restart.
	result := reportHost(t, restored, host)
	require.True(t, result.Equal)
	require.False(t, result.Restart)
}

// Traffic recorded before the restart is not recorded again, whether the
// hourly record runs before the Agent comes back or after.
func TestServerSnapshotDoesNotRecordTrafficTwice(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	host := model.Host{BootTime: 1000}
	reportHost(t, s, host)
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, lease, s, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})
	RecordTransferHourlyUsage(s) // records 200/20 and the advanced snapshots
	reportState(t, lease, s, model.HostState{NetInTransfer: 350, NetOutTransfer: 35})
	ServerSnapshotShared.MarkDirty(s.ID) // e.g. the disconnect
	ServerSnapshotShared.Flush(false)
	in, out := recordedTransfer(t)
	require.Equal(t, [2]uint64{200, 20}, [2]uint64{in, out})

	// Abnormal exit: the hourly record runs before the Agent is back.
	restored := restartDashboard(t)
	RecordTransferHourlyUsage(restored)
	in, out = recordedTransfer(t)
	require.Equal(t, [2]uint64{250, 25}, [2]uint64{in, out}, "only the traffic not recorded yet")

	reportHost(t, restored, host)
	lease = restored.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, restored, model.HostState{NetInTransfer: 400, NetOutTransfer: 40})
	RecordTransferHourlyUsage(restored)
	in, out = recordedTransfer(t)
	require.Equal(t, [2]uint64{300, 30}, [2]uint64{in, out}, "everything the Agent counted since the first report, once")
}

func TestServerSnapshotGracefulShutdown(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	reportHost(t, s, model.Host{BootTime: 1000})
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, lease, s, model.HostState{NetInTransfer: 180, NetOutTransfer: 18, Uptime: 42})
	// What the graceful shutdown does.
	RecordTransferHourlyUsage()
	ServerSnapshotShared.Flush(true)

	restored := restartDashboard(t)
	require.Equal(t, uint64(42), restored.RuntimeSnapshot().State.Uptime)
	RecordTransferHourlyUsage(restored)
	in, _ := recordedTransfer(t)
	require.Equal(t, uint64(80), in)
}

// The Agent restarts while the dashboard is down. Its traffic up to the last
// snapshot is recorded once, even if the dashboard exits right after and
// restarts again.
func TestServerSnapshotAgentRestartedWhileDashboardWasDown(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	reportHost(t, s, model.Host{BootTime: 1000})
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, lease, s, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})
	RecordTransferHourlyUsage(s)
	reportState(t, lease, s, model.HostState{NetInTransfer: 350, NetOutTransfer: 35})
	ServerSnapshotShared.MarkDirty(s.ID)
	ServerSnapshotShared.Flush(false)

	restored := restartDashboard(t)
	result := reportHost(t, restored, model.Host{BootTime: 2000})
	require.True(t, result.Restart)
	in, _ := recordedTransfer(t)
	require.Equal(t, uint64(250), in, "200 hourly + 50 up to the Agent restart")
	require.Zero(t, restored.RuntimeSnapshot().PrevTransferInSnapshot)

	// Abnormal exit before any later flush: the restart was persisted with
	// the transfer, so it is not detected (and recorded) again.
	again := restartDashboard(t)
	require.Equal(t, uint64(2000), again.RuntimeSnapshot().Host.BootTime)
	result = reportHost(t, again, model.Host{BootTime: 2000})
	require.True(t, result.Equal)
	RecordTransferHourlyUsage(again)
	in, _ = recordedTransfer(t)
	require.Equal(t, uint64(250), in)
}

// A snapshot read before a newer one was written never replaces it.
func TestServerSnapshotKeepsTheNewerRevision(t *testing.T) {
	setupServerSnapshotTest(t)
	newer := model.ServerSnapshot{ServerID: 1, State: `{"uptime":2}`, Revision: 20, UpdatedAt: time.Now()}
	older := model.ServerSnapshot{ServerID: 1, State: `{"uptime":1}`, Revision: 10, UpdatedAt: time.Now()}
	require.NoError(t, upsertServerSnapshots(DB, []model.ServerSnapshot{newer}))
	require.NoError(t, upsertServerSnapshots(DB, []model.ServerSnapshot{older}))
	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.Equal(t, uint64(20), row.Revision)
	require.Equal(t, `{"uptime":2}`, row.State)

	// Revisions keep increasing after a restart.
	restartDashboard(t)
	require.Greater(t, model.NextServerSnapshotRevision(), uint64(20))
}

func TestServerSnapshotStateWritesAreThrottled(t *testing.T) {
	w := NewServerSnapshotWriter()
	start := time.Now()
	w.ObserveState(1, start)
	require.Contains(t, w.dirty, uint64(1))
	delete(w.dirty, 1)
	w.ObserveState(1, start.Add(ServerSnapshotStateInterval-time.Second))
	require.NotContains(t, w.dirty, uint64(1))
	w.ObserveState(1, start.Add(ServerSnapshotStateInterval))
	require.Contains(t, w.dirty, uint64(1))
}

func TestServerSnapshotsOfDeletedServersAreRemoved(t *testing.T) {
	setupServerSnapshotTest(t)
	require.NoError(t, upsertServerSnapshots(DB, []model.ServerSnapshot{
		{ServerID: 1, Revision: 1, UpdatedAt: time.Now()},
		{ServerID: 2, Revision: 2, UpdatedAt: time.Now()},
		{ServerID: 3, Revision: 3, UpdatedAt: time.Now()},
	}))
	DeleteServerSnapshots([]uint64{2})
	var count int64
	require.NoError(t, DB.Model(&model.ServerSnapshot{}).Where("server_id = ?", 2).Count(&count).Error)
	require.Zero(t, count)
	PruneServerSnapshots() // server 3 does not exist
	var ids []uint64
	require.NoError(t, DB.Model(&model.ServerSnapshot{}).Pluck("server_id", &ids).Error)
	require.Equal(t, []uint64{1}, ids)
}

// A failed hourly record must not lose its traffic: neither the next record nor
// one after a restart (via a snapshot written in between) may skip it.
func TestServerSnapshotFailedHourlyRecordIsRecordedLater(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same_process"
		if restart {
			name = "after_restart"
		}
		t.Run(name, func(t *testing.T) {
			setupServerSnapshotTest(t)
			s := restartDashboard(t)
			reportHost(t, s, model.Host{BootTime: 1000})
			lease := s.AttachStateStream(&fakeStateStream{})
			reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
			reportState(t, lease, s, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})

			require.NoError(t, DB.Exec(`CREATE TRIGGER fail_transfer_insert BEFORE INSERT ON transfers
BEGIN SELECT RAISE(ABORT, 'injected transfer failure'); END`).Error)
			RecordTransferHourlyUsage(s)
			require.NoError(t, DB.Exec("DROP TRIGGER fail_transfer_insert").Error)
			in, _ := recordedTransfer(t)
			require.Zero(t, in)
			runtime := s.RuntimeSnapshot()
			require.Equal(t, [2]uint64{100, 10}, [2]uint64{runtime.PrevTransferInSnapshot, runtime.PrevTransferOutSnapshot})
			ServerSnapshotShared.Flush(false)

			if restart {
				s = restartDashboard(t)
			}
			RecordTransferHourlyUsage(s)
			in, out := recordedTransfer(t)
			require.Equal(t, [2]uint64{200, 20}, [2]uint64{in, out})
		})
	}
}

// Host reports without changes do not schedule a write, which would persist the
// latest state ahead of its throttle.
func TestServerSnapshotUnchangedHostDoesNotBypassStateThrottle(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	host := model.Host{BootTime: 1000, Version: "1.0.0"}
	reportHost(t, s, host)
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{Uptime: 1, NetInTransfer: 1, NetOutTransfer: 1})
	ServerSnapshotShared.Flush(false)
	reportState(t, lease, s, model.HostState{Uptime: 2, NetInTransfer: 2, NetOutTransfer: 2})
	require.Empty(t, ServerSnapshotShared.dirty, "within the state throttle")

	result := reportHost(t, s, host)
	require.True(t, result.Equal)
	require.False(t, result.HostChanged)
	require.Empty(t, ServerSnapshotShared.dirty)

	host.Version = "1.0.1"
	require.True(t, reportHost(t, s, host).HostChanged)
	require.Contains(t, ServerSnapshotShared.dirty, uint64(1))
}

// A snapshot write that runs while the hourly record is in flight (here: from
// inside its transaction, right before the traffic insert fails) must not
// persist the transfer snapshots the failed record would have moved to, even
// if the dashboard restarts right after.
func TestServerSnapshotWriteDuringFailedHourlyRecord(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	reportHost(t, s, model.Host{BootTime: 1000})
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, lease, s, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})

	var flushed sync.WaitGroup
	const callback = "test:fail_transfer_insert"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(callback, func(db *gorm.DB) {
		if db.Statement.Table != "transfers" {
			return
		}
		flushed.Add(1)
		go func() {
			defer flushed.Done()
			ServerSnapshotShared.MarkDirty(s.ID)
			ServerSnapshotShared.Flush(false)
		}()
		_ = db.AddError(errors.New("injected transfer failure"))
	}))
	RecordTransferHourlyUsage(s)
	require.NoError(t, DB.Callback().Create().Remove(callback))
	flushed.Wait()

	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.Equal(t, [2]uint64{100, 10}, [2]uint64{uint64(row.PrevTransferIn), uint64(row.PrevTransferOut)})
	in, _ := recordedTransfer(t)
	require.Zero(t, in)

	restored := restartDashboard(t)
	RecordTransferHourlyUsage(restored)
	in, out := recordedTransfer(t)
	require.Equal(t, [2]uint64{200, 20}, [2]uint64{in, out})
}

// An Agent restart handled while the hourly record is in flight settles the
// traffic after it, not a second time from the same snapshots.
func TestServerSnapshotAgentRestartDuringHourlyRecord(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	reportHost(t, s, model.Host{BootTime: 1000})
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, lease, s, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})

	var restarted sync.WaitGroup
	const callback = "test:agent_restart_during_record"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(callback, func(db *gorm.DB) {
		if db.Statement.Table != "transfers" {
			return
		}
		restarted.Add(1)
		go func() {
			defer restarted.Done()
			host := model.Host{BootTime: 2000}
			if _, err := ApplyHostReport(s, &host); err != nil {
				t.Error(err)
			}
		}()
		time.Sleep(50 * time.Millisecond) // give the restart a chance to overtake
	}))
	RecordTransferHourlyUsage(s)
	restarted.Wait()
	require.NoError(t, DB.Callback().Create().Remove(callback))

	in, out := recordedTransfer(t)
	require.Equal(t, [2]uint64{200, 20}, [2]uint64{in, out}, "recorded once")
	require.Zero(t, s.RuntimeSnapshot().PrevTransferInSnapshot)
}

// GeoIP reports change the country while snapshots are written; each snapshot
// reads the country together with its revision (run with -race), and the last
// country reported is the one persisted.
func TestServerSnapshotCountryCodeConcurrentWithFlush(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	reportHost(t, s, model.Host{BootTime: 1000})

	countries := []string{"de", "fr", "jp", "us"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			// What ReportGeoIP does.
			country := countries[i%len(countries)]
			if _, changed := s.SwapGeoIP(model.GeoIP{CountryCode: country}); changed {
				ServerSnapshotShared.MarkDirty(s.ID)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			ServerSnapshotShared.Flush(false)
		}
	}()
	wg.Wait()
	ServerSnapshotShared.Flush(false)

	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.Equal(t, countries[199%len(countries)], row.CountryCode)
	require.Equal(t, s.RuntimeSnapshot().Revision, row.Revision)
}

// Servers reporting counters beyond what SQLite stores must not keep the others'
// snapshots and hourly records from being saved, nor their own snapshots.
func TestServerSnapshotOutOfRangeCountersAreIsolated(t *testing.T) {
	setupServerSnapshotTest(t)
	require.NoError(t, DB.Exec("INSERT INTO servers (id, name, uuid) VALUES (2, 'server-2', 'online-history-test-2'), (3, 'server-3', 'online-history-test-3')").Error)
	normal := restartDashboard(t)
	// bigTotals reports totals beyond 2^63 from the start, so its transfer
	// snapshots are that large; bigDelta's traffic since them is.
	bigTotals, ok := ServerShared.Get(2)
	require.True(t, ok)
	bigDelta, ok := ServerShared.Get(3)
	require.True(t, ok)

	const huge = uint64(1) << 63
	leases := map[*model.Server]model.StateStreamLease{}
	for _, s := range []*model.Server{normal, bigTotals, bigDelta} {
		reportHost(t, s, model.Host{BootTime: 1000})
		leases[s] = s.AttachStateStream(&fakeStateStream{})
	}
	reportState(t, leases[normal], normal, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, leases[bigTotals], bigTotals, model.HostState{NetInTransfer: huge + 100, NetOutTransfer: huge + 10})
	reportState(t, leases[bigDelta], bigDelta, model.HostState{NetInTransfer: 100, NetOutTransfer: 10})
	reportState(t, leases[normal], normal, model.HostState{NetInTransfer: 300, NetOutTransfer: 30})
	reportState(t, leases[bigTotals], bigTotals, model.HostState{NetInTransfer: huge + 150, NetOutTransfer: huge + 15})
	reportState(t, leases[bigDelta], bigDelta, model.HostState{NetInTransfer: huge + 100, NetOutTransfer: huge + 10})

	// Snapshots: all are written, counters beyond 2^63 included.
	ServerSnapshotShared.Flush(false)
	var rows []model.ServerSnapshot
	require.NoError(t, DB.Order("server_id").Find(&rows).Error)
	require.Len(t, rows, 3)
	require.Equal(t, uint64(100), uint64(rows[0].PrevTransferIn))
	require.Equal(t, huge+100, uint64(rows[1].PrevTransferIn), "stored without loss")

	// Hourly record: bigDelta's traffic cannot be stored; the others' is, and
	// their snapshots move on.
	RecordTransferHourlyUsage()
	var transfers []model.Transfer
	require.NoError(t, DB.Order("server_id").Find(&transfers).Error)
	require.Len(t, transfers, 2)
	require.Equal(t, [2]uint64{200, 20}, [2]uint64{transfers[0].In, transfers[0].Out})
	require.Equal(t, [2]uint64{50, 5}, [2]uint64{transfers[1].In, transfers[1].Out})
	require.Equal(t, uint64(300), normal.RuntimeSnapshot().PrevTransferInSnapshot)
	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.Equal(t, uint64(300), uint64(row.PrevTransferIn))
	require.Equal(t, uint64(100), bigDelta.RuntimeSnapshot().PrevTransferInSnapshot, "not moved without its record")

	// And it keeps going.
	reportState(t, leases[normal], normal, model.HostState{NetInTransfer: 350, NetOutTransfer: 35})
	RecordTransferHourlyUsage()
	in, _ := recordedTransfer(t)
	require.Equal(t, uint64(250), in)

	// Restoring the snapshots does not break startup, and without new
	// reports the next record finds no traffic for the servers whose traffic
	// was recorded.
	ServerSnapshotShared.Flush(true)
	restartDashboard(t)
	restored, ok := ServerShared.Get(2)
	require.True(t, ok)
	require.Equal(t, huge+150, restored.RuntimeSnapshot().State.NetInTransfer)
	require.Equal(t, huge+150, restored.RuntimeSnapshot().PrevTransferInSnapshot)
	countRecorded := func() int64 {
		var n int64
		require.NoError(t, DB.Model(&model.Transfer{}).Where("server_id IN ?", []uint64{1, 2}).Count(&n).Error)
		return n
	}
	before := countRecorded()
	RecordTransferHourlyUsage()
	require.Equal(t, before, countRecorded())
}

// Totals beyond 2^63, already settled (the transfer snapshots equal the
// state), survive a restore unchanged: without new reports, with the same
// totals reported again, and with a small growth, the traffic is exactly what
// the Agent counted since.
func TestServerSnapshotSettledLargeTotalsRoundTrip(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	const huge = uint64(1) << 63
	reportHost(t, s, model.Host{BootTime: 1000})
	lease := s.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, s, model.HostState{NetInTransfer: huge, NetOutTransfer: huge + 1})
	runtime := s.RuntimeSnapshot()
	require.Equal(t, [2]uint64{huge, huge + 1}, [2]uint64{runtime.PrevTransferInSnapshot, runtime.PrevTransferOutSnapshot})
	ServerSnapshotShared.Flush(false)

	restored := restartDashboard(t)
	advance, _, ok := restored.PeekTransferAdvance()
	require.True(t, ok)
	require.Zero(t, advance.DeltaIn, "before the first report")
	require.Zero(t, advance.DeltaOut)

	reportHost(t, restored, model.Host{BootTime: 1000})
	lease = restored.AttachStateStream(&fakeStateStream{})
	reportState(t, lease, restored, model.HostState{NetInTransfer: huge, NetOutTransfer: huge + 1})
	advance, _, _ = restored.PeekTransferAdvance()
	require.Zero(t, advance.DeltaIn, "the same totals reported again")
	require.Zero(t, advance.DeltaOut)
	RecordTransferHourlyUsage(restored)
	in, out := recordedTransfer(t)
	require.Zero(t, in)
	require.Zero(t, out)

	reportState(t, lease, restored, model.HostState{NetInTransfer: huge + 5, NetOutTransfer: huge + 3})
	RecordTransferHourlyUsage(restored)
	in, out = recordedTransfer(t)
	require.Equal(t, [2]uint64{5, 2}, [2]uint64{in, out}, "a small growth")
}

func TestServerSnapshotRecoversFuturePoisonedBootTime(t *testing.T) {
	setupServerSnapshotTest(t)
	s := restartDashboard(t)
	now := time.Now().UTC().Truncate(time.Second)
	futureBoot := uint64(now.Add(8 * time.Hour).Unix())
	realBoot := uint64(now.Add(-1 * time.Hour).Unix())

	reportHost(t, s, model.Host{BootTime: futureBoot, Version: "1.0.0"})
	ServerSnapshotShared.Flush(false)

	restored := restartDashboard(t)
	require.Equal(t, futureBoot, restored.RuntimeSnapshot().Host.BootTime)
	require.Equal(t, "1.0.0", restored.RuntimeSnapshot().Host.Version)

	result := reportHost(t, restored, model.Host{BootTime: realBoot, Version: "2.0.0"})
	require.True(t, result.Applied)
	require.True(t, result.ClockAdjusted)
	require.True(t, result.HostChanged)
	require.False(t, result.Restart)
	require.False(t, result.Stale)
	ServerSnapshotShared.Flush(false)

	var row model.ServerSnapshot
	require.NoError(t, DB.First(&row, "server_id = ?", 1).Error)
	require.Contains(t, row.Host, `"version":"2.0.0"`)

	again := restartDashboard(t)
	require.Equal(t, realBoot, again.RuntimeSnapshot().Host.BootTime)
	require.Equal(t, "2.0.0", again.RuntimeSnapshot().Host.Version)
}
