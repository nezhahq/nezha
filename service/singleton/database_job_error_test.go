package singleton

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// secretDataDir stands for the host path SQLite and the file system put in
// their errors: it must reach the log, never the job answered to the admin
// page.
const secretDataDir = "/srv/secret-data-dir/sqlite.db"

var errWithPath = fmt.Errorf("disk I/O error: open %s-journal", secretDataDir)

func failVacuumWithPath(t *testing.T) {
	t.Helper()
	original := execVacuum
	execVacuum = func(context.Context) error { return errWithPath }
	t.Cleanup(func() { execVacuum = original })
}

func requireControlledJobError(t *testing.T, job model.HistoryCleanupJob, want string) {
	t.Helper()
	require.Equal(t, model.HistoryCleanupFailed, job.State)
	require.Equal(t, want, job.Error)
	require.NotContains(t, job.Error, secretDataDir)
}

func TestMaintenanceJobErrorsNameTheStepOnly(t *testing.T) {
	t.Run("compaction", func(t *testing.T) {
		seedCompactTestDB(t)
		failVacuumWithPath(t)
		_, err := StartDatabaseCompaction(model.HistoryVacuumModeOnline)
		require.NoError(t, err)
		requireControlledJobError(t, waitHistoryCleanup(t), "VACUUM failed; see the dashboard log for details")
	})

	t.Run("cleanup", func(t *testing.T) {
		newHistoryCleanupTestDB(t)
		f := seedHistory(t, time.Now(), 10)
		failVacuumWithPath(t)
		_, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
		require.NoError(t, err)
		requireControlledJobError(t, waitHistoryCleanup(t),
			fmt.Sprintf("deleted %d rows, but VACUUM failed; see the dashboard log for details", f.deleted))
	})

	t.Run("delete", func(t *testing.T) {
		newHistoryCleanupTestDB(t)
		seedHistory(t, time.Now(), 10)
		require.NoError(t, DB.Exec(fmt.Sprintf(
			"CREATE TRIGGER fail_delete BEFORE DELETE ON service_histories BEGIN SELECT RAISE(ABORT, '%s'); END",
			secretDataDir)).Error)
		_, err := StartHistoryCleanup(7, model.HistoryVacuumModeNone)
		require.NoError(t, err)
		requireControlledJobError(t, waitHistoryCleanup(t),
			"deleted 0 rows, but deleting the rows failed; see the dashboard log for details")
	})

	t.Run("automatic cleanup", func(t *testing.T) {
		newHistoryCleanupTestDB(t)
		setupAutoCleanupConfig(t, "jwt_secret_key: test\nagent_secret_key: agent\nservice_history_retention_days: 7\n")
		seedHistory(t, time.Now(), 10)
		require.NoError(t, DB.Exec(fmt.Sprintf(
			"CREATE TRIGGER fail_delete BEFORE DELETE ON service_histories BEGIN SELECT RAISE(ABORT, '%s'); END",
			secretDataDir)).Error)
		RunAutoHistoryCleanup()
		requireControlledJobError(t, currentAutoHistoryJob(),
			"deleted 0 rows, but deleting the rows failed; see the dashboard log for details")
	})

	t.Run("compaction on restart", func(t *testing.T) {
		newHistoryCleanupTestDB(t)
		path := testDBPath(t)
		failVacuumWithPath(t)
		pending := vacuumMarker{Job: model.HistoryCleanupJob{
			State: model.HistoryCleanupRestarting, CompactOnly: true, Vacuum: true, VacuumMode: model.HistoryVacuumModeRestart,
		}}
		require.NoError(t, writeVacuumMarker(vacuumMarkerPath(path, vacuumPendingFile), pending))
		RunPendingVacuum()
		requireControlledJobError(t, currentHistoryJob(), "VACUUM failed; see the dashboard log for details")
	})
}

func TestHistoryJobErrorDoesNotCarryTheError(t *testing.T) {
	cleanup := model.HistoryCleanupJob{DeletedRows: 3}
	require.Equal(t, "deleted 3 rows, but VACUUM failed; see the dashboard log for details", historyJobError(cleanup, jobStepVacuum))
	compact := model.HistoryCleanupJob{CompactOnly: true}
	require.Equal(t, "VACUUM failed; see the dashboard log for details", historyJobError(compact, jobStepVacuum))
}
