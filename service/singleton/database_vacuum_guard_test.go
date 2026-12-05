package singleton

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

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

// The job result is shown to the admin page: an online VACUUM failure names
// the step and points to the log instead of carrying SQLite's error text.
func TestHistoryCleanupFailureHidesInternalErrors(t *testing.T) {
	newHistoryCleanupTestDB(t)
	seedHistory(t, time.Now(), 0)
	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	originalExec := execVacuum
	execVacuum = func(context.Context) error { return errors.New("injected VACUUM failure") }
	t.Cleanup(func() { execVacuum = originalExec })

	_, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupFailed, job.State)
	require.NotContains(t, job.Error, "injected")
	require.Contains(t, job.Error, "VACUUM failed")
	require.Contains(t, job.Error, "dashboard log")
}
