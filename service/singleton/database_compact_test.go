package singleton

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// seedCompactTestDB stores service history a cleanup would delete (rows past
// any retention and rows of a deleted service), plus free pages to compact.
func seedCompactTestDB(t *testing.T) int64 {
	t.Helper()
	newHistoryCleanupTestDB(t)
	seedHistory(t, time.Now(), 200)
	require.NoError(t, DB.Exec("CREATE TABLE filler (id INTEGER PRIMARY KEY, data TEXT)").Error)
	payload := strings.Repeat("x", 1000)
	for i := 0; i < 1000; i++ {
		require.NoError(t, DB.Exec("INSERT INTO filler (data) VALUES (?)", payload).Error)
	}
	require.NoError(t, DB.Exec("DROP TABLE filler").Error)
	st := stats(t)
	require.Positive(t, st.freePages)
	require.EqualValues(t, autoVacuumNone, st.autoVacuum)
	return historyRowCount(t)
}

func historyRowCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	require.NoError(t, DB.Model(&model.ServiceHistory{}).Count(&n).Error)
	return n
}

// A compaction deletes no row, not even the ones a cleanup always deletes,
// and turns the database incremental.
func TestDatabaseCompactionOnlineDeletesNothing(t *testing.T) {
	rows := seedCompactTestDB(t)
	before := stats(t)

	job, err := StartDatabaseCompaction(model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	require.True(t, job.CompactOnly)
	require.Equal(t, model.HistoryCleanupVacuuming, job.State)
	job = waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.True(t, job.CompactOnly)
	require.True(t, job.Vacuum)
	require.Equal(t, model.HistoryVacuumModeOnline, job.VacuumMode)
	require.Zero(t, job.DeletedRows)
	require.Zero(t, job.RetentionDays)
	require.Positive(t, job.FreedSize)

	require.Equal(t, rows, historyRowCount(t))
	after := stats(t)
	require.Zero(t, after.freePages)
	require.Less(t, after.pageCount, before.pageCount)
	require.EqualValues(t, autoVacuumIncremental, after.autoVacuum)
}

func TestDatabaseCompactionWhileRestartingDeletesNothing(t *testing.T) {
	rows := seedCompactTestDB(t)
	restarts := withRestart(t, true)
	vacuums := countVacuums(t)

	job, err := StartDatabaseCompaction(model.HistoryVacuumModeRestart)
	require.NoError(t, err)
	require.Equal(t, model.HistoryCleanupRestarting, job.State)
	require.Eventually(t, func() bool { return restarts.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	job = currentHistoryJob()
	require.Equal(t, model.HistoryCleanupRestarting, job.State)
	require.True(t, job.CompactOnly)
	require.Zero(t, vacuums.Load())
	require.False(t, dbMaintenanceMu.TryLock(), "the lock is kept until the process exits")

	// The process restarts.
	dbMaintenanceMu.Unlock()
	setHistoryJob(model.HistoryCleanupJob{State: model.HistoryCleanupIdle})
	RunPendingVacuum()
	require.EqualValues(t, 1, vacuums.Load())
	job = currentHistoryJob()
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.True(t, job.CompactOnly)
	require.Zero(t, job.DeletedRows)
	require.Equal(t, rows, historyRowCount(t))
	st := stats(t)
	require.Zero(t, st.freePages)
	require.EqualValues(t, autoVacuumIncremental, st.autoVacuum)

	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, u.VacuumRecommended)
	require.True(t, u.CompactAvailable)
	require.True(t, u.Job.CompactOnly)
}

func TestDatabaseCompactionValidatesRequest(t *testing.T) {
	seedCompactTestDB(t)
	for _, mode := range []string{"", model.HistoryVacuumModeNone, "later"} {
		_, err := StartDatabaseCompaction(mode)
		require.ErrorIs(t, err, ErrInvalidCompactMode, mode)
	}

	withRestart(t, false)
	_, err := StartDatabaseCompaction(model.HistoryVacuumModeRestart)
	require.ErrorIs(t, err, ErrRestartUnavailable)

	require.True(t, dbMaintenanceMu.TryLock())
	_, err = StartDatabaseCompaction(model.HistoryVacuumModeOnline)
	require.ErrorIs(t, err, ErrDatabaseBusy)
	dbMaintenanceMu.Unlock()
	require.Equal(t, model.HistoryCleanupIdle, currentHistoryJob().State)
}

func TestDatabaseCompactionSkipsWithoutDiskSpace(t *testing.T) {
	rows := seedCompactTestDB(t)
	diskFreeFunc = func(string) (int64, error) { return 1, nil }
	before := stats(t)

	_, err := StartDatabaseCompaction(model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, model.HistoryVacuumInsufficientDisk, job.VacuumSkipped)
	require.Equal(t, rows, historyRowCount(t))
	require.Equal(t, before.freePages, stats(t).freePages)
}

// Compaction does not need service history in SQLite (TSDB enabled).
func TestDatabaseCompactionWithoutHistoryTable(t *testing.T) {
	newHistoryCleanupTestDB(t)
	require.NoError(t, DB.Migrator().DropTable(&model.ServiceHistory{}))
	available, err := serviceHistoryAvailable(context.Background())
	require.NoError(t, err)
	require.False(t, available)
	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.True(t, u.CompactAvailable, "the compaction does not depend on service history")

	_, err = StartDatabaseCompaction(model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.EqualValues(t, autoVacuumIncremental, stats(t).autoVacuum)
}

// A compaction while restarting is refused when the disk is known to lack the
// space a full VACUUM needs, like a history cleanup in the same mode: the
// dashboard must not restart only to skip the compaction at startup. Online
// compaction stays available (it is skipped at run time if the space is short).
func TestDatabaseCompactionWhileRestartingChecksDiskSpace(t *testing.T) {
	rows := seedCompactTestDB(t)
	restarts := withRestart(t, true)
	vacuums := countVacuums(t)
	diskFreeFunc = func(string) (int64, error) { return 1, nil }

	_, err := StartDatabaseCompaction(model.HistoryVacuumModeRestart)
	require.ErrorIs(t, err, ErrRestartVacuumInsufficientDisk)
	require.Zero(t, restarts.Load(), "the dashboard must not restart for a compaction it cannot run")
	require.Zero(t, vacuums.Load())
	require.Equal(t, rows, historyRowCount(t))
	require.Equal(t, model.HistoryCleanupIdle, currentHistoryJob().State)
	require.True(t, dbMaintenanceMu.TryLock(), "the refused compaction must release the lock")
	dbMaintenanceMu.Unlock()

	// Enough space: the restart is scheduled as before.
	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	job, err := StartDatabaseCompaction(model.HistoryVacuumModeRestart)
	require.NoError(t, err)
	require.Equal(t, model.HistoryCleanupRestarting, job.State)
	require.Eventually(t, func() bool { return restarts.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	dbMaintenanceMu.Unlock() // the process would exit here
	setHistoryJob(model.HistoryCleanupJob{State: model.HistoryCleanupIdle})
}
