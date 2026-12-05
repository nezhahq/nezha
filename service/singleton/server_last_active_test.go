package singleton

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

func restoreServerLookups(t *testing.T) {
	t.Helper()
	owner, all, admin := model.OwnerServerIDsLookup, model.AllServerIDsLookup, model.OwnerIsAdminLookup
	t.Cleanup(func() {
		model.OwnerServerIDsLookup, model.AllServerIDsLookup, model.OwnerIsAdminLookup = owner, all, admin
	})
}

// A server that has not reported since the dashboard started shows the last
// report time persisted by the online history, but is not reporting.
func TestNewServerClassRestoresPersistedLastActive(t *testing.T) {
	setupOnlineHistoryTestDB(t)
	restoreServerLookups(t)
	require.NoError(t, DB.Exec("INSERT INTO servers (id, name, uuid) VALUES (2, 'server-2', 'online-history-test-2'), (3, 'server-3', 'online-history-test-3')").Error)

	now := time.Now()
	base := now.Add(-time.Hour).Truncate(time.Second)
	sessions := []model.OnlineSession{
		// Server 1: the newest session wins over an older one inserted later.
		{ServerID: 1, StartedAt: base.Add(10 * time.Minute), LastActiveAt: base.Add(20 * time.Minute), EndedAt: base.Add(20 * time.Minute)},
		{ServerID: 1, StartedAt: base, LastActiveAt: base.Add(5 * time.Minute), EndedAt: base.Add(5 * time.Minute)},
		// Server 2: a session left ongoing by a dashboard that stopped.
		{ServerID: 2, StartedAt: base, LastActiveAt: base.Add(30 * time.Minute), Ongoing: true},
	}
	for i := range sessions {
		require.NoError(t, DB.Create(&sessions[i]).Error)
	}

	sc := NewServerClass()
	for id, want := range map[uint64]time.Time{1: base.Add(20 * time.Minute), 2: base.Add(30 * time.Minute)} {
		s, ok := sc.Get(id)
		require.True(t, ok)
		runtime := s.RuntimeSnapshot()
		require.True(t, runtime.LastActive.Equal(want), "server %d: got %v, want %v", id, runtime.LastActive, want)
		require.False(t, runtime.Reporting, "server %d", id)
		require.True(t, s.LastActive.Equal(want), "server %d", id)
	}
	// No online history at all: unchanged, no last report time.
	s, ok := sc.Get(3)
	require.True(t, ok)
	require.True(t, s.RuntimeSnapshot().LastActive.IsZero())
}

// The restored time is the persisted one, never later than the actual last
// report, so a recent one stays recent; a time ahead of the clock is dropped
// so that clients judging online by last_active do not show the server online
// until the clock catches up.
func TestPersistedLastActiveBounds(t *testing.T) {
	setupOnlineHistoryTestDB(t)
	now := time.Now().Truncate(time.Second)

	require.True(t, persistedLastActive(1, now).IsZero())

	future := model.OnlineSession{ServerID: 1, StartedAt: now.Add(-time.Minute), LastActiveAt: now.Add(time.Hour), Ongoing: true}
	require.NoError(t, DB.Create(&future).Error)
	require.True(t, persistedLastActive(1, now).IsZero())

	require.NoError(t, DB.Model(&future).Update("last_active_at", now.Add(-10*time.Second).UTC()).Error)
	restored := persistedLastActive(1, now)
	require.True(t, restored.Equal(now.Add(-10*time.Second)))
	// Same location as times set by reports, so both serialize alike.
	require.Equal(t, time.Local, restored.Location())
	want, err := now.Add(-10 * time.Second).MarshalJSON()
	require.NoError(t, err)
	got, err := restored.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

// Reports after the restart replace the restored time and make the server
// reporting again; it is not reporting before the first report.
func TestRestoredLastActiveIsReplacedByReports(t *testing.T) {
	setupOnlineHistoryTestDB(t)
	restoreServerLookups(t)
	restored := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, DB.Create(&model.OnlineSession{ServerID: 1, StartedAt: restored.Add(-time.Hour), LastActiveAt: restored, EndedAt: restored}).Error)

	sc := NewServerClass()
	s, ok := sc.Get(1)
	require.True(t, ok)
	lease := s.AttachStateStream(&fakeStateStream{})
	runtime := s.RuntimeSnapshot()
	require.False(t, runtime.Reporting)
	require.True(t, runtime.LastActive.Equal(restored))

	reported := time.Now()
	require.True(t, lease.UpdateState(&model.HostState{}, reported))
	runtime = s.RuntimeSnapshot()
	require.True(t, runtime.Reporting)
	require.True(t, runtime.LastActive.Equal(reported))
}

func TestPersistedLastActiveUsesIndex(t *testing.T) {
	setupOnlineHistoryTestDB(t)
	query := DB.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return latestOnlineSession(tx, 1).Pluck("last_active_at", &[]time.Time{})
	})
	plan := queryPlan(t, query)
	require.Contains(t, plan, "idx_online_sessions_server_started", plan)
	require.False(t, strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE"), plan)
}

// An Agent disconnects shortly before the dashboard restarts and has not
// reported since. The restored time is the persisted one (not the later
// disconnect time) and not ahead of the clock, so clients judging online by
// now-last_active <= OnlineActiveWindow stop showing the server online no
// later than they would have without the restart; Reporting is false, so the
// dashboard's own online checks see it offline at once. Its first report after
// the restart replaces the time and makes it reporting again.
func TestRecentDisconnectBeforeRestart(t *testing.T) {
	setupOnlineHistoryTestDB(t)
	restoreServerLookups(t)
	now := time.Now().Truncate(time.Second)
	persisted := now.Add(-15 * time.Second)
	disconnected := now.Add(-10 * time.Second)
	require.NoError(t, DB.Create(&model.OnlineSession{ServerID: 1, StartedAt: now.Add(-time.Hour), LastActiveAt: persisted, EndedAt: disconnected}).Error)

	sc := NewServerClass()
	s, ok := sc.Get(1)
	require.True(t, ok)
	runtime := s.RuntimeSnapshot()
	require.True(t, runtime.LastActive.Equal(persisted), "got %v, want %v", runtime.LastActive, persisted)
	require.False(t, runtime.LastActive.After(time.Now()))
	require.False(t, runtime.Reporting)
	// Clients see it offline once the window after the persisted time ends,
	// before the window after the actual disconnect would have ended.
	require.True(t, runtime.LastActive.Add(model.OnlineActiveWindow).Before(disconnected.Add(model.OnlineActiveWindow)))

	lease := s.AttachStateStream(&fakeStateStream{})
	require.False(t, s.RuntimeSnapshot().Reporting)
	reported := time.Now()
	require.True(t, lease.UpdateState(&model.HostState{}, reported))
	runtime = s.RuntimeSnapshot()
	require.True(t, runtime.Reporting)
	require.True(t, runtime.LastActive.Equal(reported))
}
