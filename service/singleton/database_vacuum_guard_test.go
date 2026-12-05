package singleton

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// countVacuums replaces execVacuum and counts the VACUUMs that would run.
func countVacuums(t *testing.T, err error) *atomic.Int32 {
	t.Helper()
	var runs atomic.Int32
	originalExec := execVacuum
	execVacuum = func(context.Context) error {
		runs.Add(1)
		return err
	}
	t.Cleanup(func() { execVacuum = originalExec })
	return &runs
}

// The usage tells a full disk (a measured 0) from a free space that cannot
// be read, so the admin page can refuse to compact on a full disk.
func TestDatabaseUsageTellsFullDiskFromUnknown(t *testing.T) {
	newHistoryCleanupTestDB(t)

	diskFreeFunc = func(string) (int64, error) { return 0, nil }
	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.True(t, u.DiskFreeKnown)
	require.Equal(t, int64(0), u.DiskFree)

	diskFreeFunc = func(string) (int64, error) { return 0, errors.New("unknown") }
	u, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, u.DiskFreeKnown)
	require.Equal(t, int64(0), u.DiskFree)

	diskFreeFunc = func(string) (int64, error) { return 5 << 30, nil }
	u, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.True(t, u.DiskFreeKnown)
	require.Equal(t, int64(5<<30), u.DiskFree)
}

// Neither the weekly nor the manual maintenance compacts a database the disk
// cannot hold a compacted copy of.
func TestMaintenanceSkipsVacuumWithoutDiskSpace(t *testing.T) {
	newHistoryCleanupTestDB(t)
	runs := countVacuums(t, nil)
	diskFreeFunc = func(string) (int64, error) { return 0, nil }

	require.NoError(t, PerformMaintenance())
	PerformScheduledMaintenance()
	require.Equal(t, int32(0), runs.Load())

	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	require.NoError(t, PerformMaintenance())
	PerformScheduledMaintenance()
	require.Equal(t, int32(2), runs.Load())
}

// The weekly maintenance runs unattended, so it leaves a VACUUM that would
// lock the dashboard for longer than the busy timeout to the admin; the
// manual maintenance is the admin's choice and still runs it.
func TestScheduledMaintenanceSkipsLongVacuum(t *testing.T) {
	const gib = 1 << 30
	for _, c := range []struct {
		used int64
		long bool
	}{
		{0, false},
		{200 << 20, false},
		{220 << 20, true},
		{4 * gib, true},
	} {
		st := dbFileStats{pageSize: 4096, pageCount: c.used / 4096}
		require.Equal(t, c.long, scheduledVacuumTooLong(st), c)
	}

	newHistoryCleanupTestDB(t)
	runs := countVacuums(t, nil)
	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	PerformScheduledMaintenance()
	require.Equal(t, int32(1), runs.Load(), "a small database is still compacted every week")
}

// The job result is shown to the admin page: an online VACUUM failure names
// the step and points to the log instead of carrying SQLite's error text.
func TestHistoryCleanupFailureHidesInternalErrors(t *testing.T) {
	newHistoryCleanupTestDB(t)
	seedHistory(t, time.Now(), 0)
	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	countVacuums(t, errors.New("injected VACUUM failure"))

	_, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupFailed, job.State)
	require.NotContains(t, job.Error, "injected")
	require.Contains(t, job.Error, "VACUUM failed")
	require.Contains(t, job.Error, "dashboard log")
}
