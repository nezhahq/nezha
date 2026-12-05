package singleton

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/backup"
)

// newHistoryCleanupTestDB points DB at a fresh file database (the size
// statistics need a file) with the service tables.
func newHistoryCleanupTestDB(t *testing.T) {
	t.Helper()
	originalDB, originalTSDB, originalBackup := DB, TSDBShared, BackupShared
	originalPause, originalDiskFree := historyCleanupPause, diskFreeFunc

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Service{}, &model.ServiceHistory{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)

	DB, TSDBShared, BackupShared = db, nil, nil
	historyCleanupPause = 0
	diskFreeFunc = func(string) (int64, error) { return 0, errors.New("unknown") }
	resetHistoryJobs()
	forgetHistoryCount()
	t.Cleanup(func() {
		// A job still running would use the closed database.
		dbMaintenanceMu.Lock()
		dbMaintenanceMu.Unlock()
		_ = sqlDB.Close()
		DB, TSDBShared, BackupShared = originalDB, originalTSDB, originalBackup
		historyCleanupPause, diskFreeFunc = originalPause, originalDiskFree
		resetHistoryJobs()
		forgetHistoryCount()
	})
}

// resetHistoryJobs makes both the manual and the automatic job idle.
func resetHistoryJobs() {
	historyJobMu.Lock()
	historyJob = model.HistoryCleanupJob{State: model.HistoryCleanupIdle}
	autoHistoryJob = model.HistoryCleanupJob{State: model.HistoryCleanupIdle}
	historyJobMu.Unlock()
}

func waitHistoryCleanup(t *testing.T) model.HistoryCleanupJob {
	t.Helper()
	var job model.HistoryCleanupJob
	require.Eventually(t, func() bool {
		job = currentHistoryJob()
		return job.State == model.HistoryCleanupSucceeded || job.State == model.HistoryCleanupFailed
	}, 30*time.Second, 10*time.Millisecond)
	// The worker releases the lock right after publishing the final state.
	dbMaintenanceMu.Lock()
	dbMaintenanceMu.Unlock()
	return job
}

type historyFixture struct {
	kept, deleted int
}

// seedHistory stores rows on both sides of every cleanup rule for a 7-day
// retention. Times are written by GORM the way the service sentinel writes them.
func seedHistory(t *testing.T, now time.Time, oldPingRows int) historyFixture {
	t.Helper()
	service := &model.Service{Name: "kept", Type: model.TaskTypeTCPPing, Target: "192.0.2.1:80"}
	require.NoError(t, DB.Create(service).Error)
	const deletedService = 999
	day := 24 * time.Hour
	rows := []model.ServiceHistory{
		// Per-server ping rows: kept for 7 days.
		{ServiceID: service.ID, ServerID: 1, CreatedAt: now.Add(-7*day + time.Hour)},
		{ServiceID: service.ID, ServerID: 1, CreatedAt: now.Add(-2 * day)},
		{ServiceID: service.ID, ServerID: 1, CreatedAt: now.Add(-7*day - time.Hour)},
		{ServiceID: service.ID, ServerID: 2, CreatedAt: now.Add(-40 * day)},
		// Summaries: kept for 30 days whatever the retention.
		{ServiceID: service.ID, CreatedAt: now.Add(-20 * day)},
		{ServiceID: service.ID, CreatedAt: now.Add(-30*day + time.Hour)},
		{ServiceID: service.ID, CreatedAt: now.Add(-30*day - time.Hour)},
		// History of a deleted service goes whatever its age.
		{ServiceID: deletedService, ServerID: 1, CreatedAt: now.Add(-time.Hour)},
		{ServiceID: deletedService, CreatedAt: now.Add(-time.Hour)},
	}
	f := historyFixture{kept: 4, deleted: 5}
	for i := 0; i < oldPingRows; i++ {
		rows = append(rows, model.ServiceHistory{ServiceID: service.ID, ServerID: 3, CreatedAt: now.Add(-10*day - time.Duration(i)*time.Second)})
	}
	f.deleted += oldPingRows
	require.NoError(t, DB.CreateInBatches(rows, 500).Error)
	return f
}

func TestHistoryCleanupDeletesByRetentionRules(t *testing.T) {
	newHistoryCleanupTestDB(t)
	// More rows than a batch, so the delete loop runs several times.
	f := seedHistory(t, time.Now(), 2*historyCleanupBatchSize+10)
	total := int64(f.kept + f.deleted)

	usage, err := GetDatabaseUsage(context.Background(), 7)
	require.NoError(t, err)
	require.True(t, usage.HistoryAvailable)
	require.Equal(t, total, usage.HistoryRows)
	require.NotEmpty(t, usage.HistoryOldestAt)
	require.Positive(t, usage.DBSize)
	require.Equal(t, model.HistoryCleanupIdle, usage.Job.State)
	require.NotNil(t, usage.Estimate)
	require.Equal(t, 7, usage.Estimate.RetentionDays)
	require.Equal(t, int64(f.deleted), usage.Estimate.DeletableRows)
	require.False(t, usage.Estimate.Approximate)
	require.Positive(t, usage.Estimate.EstimatedFreeSize)
	require.Less(t, usage.Estimate.EstimatedFreeSize, usage.DBSize)
	require.Equal(t, 2*usage.DBSize-usage.Estimate.EstimatedFreeSize, usage.Estimate.VacuumRequiredSize)

	job, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	require.Equal(t, model.HistoryCleanupDeleting, job.State)
	require.NotEmpty(t, job.StartedAt)

	job = waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(f.deleted), job.DeletedRows)
	require.Empty(t, job.VacuumSkipped)
	require.Positive(t, job.FreedSize)
	require.NotEmpty(t, job.FinishedAt)

	var left []model.ServiceHistory
	require.NoError(t, DB.Order("created_at").Find(&left).Error)
	require.Len(t, left, f.kept)
	now := time.Now()
	for _, row := range left {
		require.NotEqual(t, uint64(999), row.ServiceID)
		if row.ServerID == 0 {
			require.True(t, row.CreatedAt.After(now.AddDate(0, 0, -30)), row.CreatedAt)
		} else {
			require.True(t, row.CreatedAt.After(now.AddDate(0, 0, -7)), row.CreatedAt)
		}
	}

	usage, err = GetDatabaseUsage(context.Background(), 7)
	require.NoError(t, err)
	require.Zero(t, usage.Estimate.DeletableRows)
	require.Equal(t, job, usage.Job)
}

func TestHistoryCleanupLongRetentionKeepsSummariesOfThatAge(t *testing.T) {
	newHistoryCleanupTestDB(t)
	service := &model.Service{Name: "kept", Type: model.TaskTypeTCPPing, Target: "192.0.2.1:80"}
	require.NoError(t, DB.Create(service).Error)
	now := time.Now()
	require.NoError(t, DB.Create(&[]model.ServiceHistory{
		{ServiceID: service.ID, CreatedAt: now.AddDate(0, 0, -60)},
		{ServiceID: service.ID, ServerID: 1, CreatedAt: now.AddDate(0, 0, -60)},
		{ServiceID: service.ID, CreatedAt: now.AddDate(0, 0, -100)},
		{ServiceID: service.ID, ServerID: 1, CreatedAt: now.AddDate(0, 0, -100)},
	}).Error)

	_, err := StartHistoryCleanup(90, model.HistoryVacuumModeNone)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(2), job.DeletedRows)
	require.Equal(t, model.HistoryVacuumNotRequested, job.VacuumSkipped)

	var left int64
	require.NoError(t, DB.Model(&model.ServiceHistory{}).Count(&left).Error)
	require.Equal(t, int64(2), left)
}

func TestHistoryCleanupSkipsVacuumWithoutDiskSpace(t *testing.T) {
	newHistoryCleanupTestDB(t)
	f := seedHistory(t, time.Now(), 0)
	diskFreeFunc = func(string) (int64, error) { return 1, nil }

	_, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(f.deleted), job.DeletedRows)
	require.Equal(t, model.HistoryVacuumInsufficientDisk, job.VacuumSkipped)

	usage, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), usage.DiskFree)
	require.Nil(t, usage.Estimate)
}

func TestHistoryCleanupRejectsConcurrentWork(t *testing.T) {
	newHistoryCleanupTestDB(t)

	dbMaintenanceMu.Lock()
	_, err := StartHistoryCleanup(30, model.HistoryVacuumModeOnline)
	require.ErrorIs(t, err, ErrDatabaseBusy)
	require.ErrorIs(t, PerformMaintenance(), ErrDatabaseBusy)
	dbMaintenanceMu.Unlock()
	require.Equal(t, model.HistoryCleanupIdle, currentHistoryJob().State)

	require.NoError(t, PerformMaintenance())
}

func TestHistoryCleanupValidatesRequest(t *testing.T) {
	newHistoryCleanupTestDB(t)
	for _, days := range []int{-1, 0, model.HistoryCleanupMaxRetentionDays + 1} {
		_, err := StartHistoryCleanup(days, model.HistoryVacuumModeOnline)
		require.ErrorIs(t, err, ErrInvalidRetentionDays, days)
	}
	require.True(t, ValidHistoryRetentionDays(model.HistoryCleanupMinRetentionDays))
	require.True(t, ValidHistoryRetentionDays(model.HistoryCleanupMaxRetentionDays))
}

func TestHistoryCleanupUnavailableWithoutHistoryTable(t *testing.T) {
	newHistoryCleanupTestDB(t)
	// TSDB mode drops the table.
	require.NoError(t, DB.Migrator().DropTable(&model.ServiceHistory{}))

	usage, err := GetDatabaseUsage(context.Background(), 30)
	require.NoError(t, err)
	require.False(t, usage.HistoryAvailable)
	require.Positive(t, usage.DBSize)
	require.Nil(t, usage.Estimate)

	_, err = StartHistoryCleanup(30, model.HistoryVacuumModeOnline)
	require.ErrorIs(t, err, ErrServiceHistoryUnavailable)
}

func TestApproximateDeletableRows(t *testing.T) {
	newHistoryCleanupTestDB(t)
	now := time.Now()
	var rows []model.ServiceHistory
	for i := 10; i > 0; i-- {
		rows = append(rows, model.ServiceHistory{ServiceID: 1, ServerID: 1, CreatedAt: now.AddDate(0, 0, -i)})
	}
	require.NoError(t, DB.Create(&rows).Error)

	n, err := approximateDeletableRows(context.Background(), now.AddDate(0, 0, -3).Add(-time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, int64(7), n)

	n, err = approximateDeletableRows(context.Background(), now.Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, int64(10), n)
}

// created_at keeps the writer's UTC offset, which changes with the process
// time zone. Rows on both sides of each cutoff, written with offsets whose
// text sorts the other way, must be judged by the instant.
func TestHistoryCleanupComparesInstantsAcrossUTCOffsets(t *testing.T) {
	newHistoryCleanupTestDB(t)
	service := &model.Service{Name: "kept", Type: model.TaskTypeTCPPing, Target: "192.0.2.1:80"}
	require.NoError(t, DB.Create(service).Error)
	east := time.FixedZone("UTC+14", 14*3600)
	west := time.FixedZone("UTC-12", -12*3600)
	now := time.Now()
	pingCut := now.AddDate(0, 0, -7)
	summaryCut := now.AddDate(0, 0, -30)
	type row struct {
		serverID uint64
		at       time.Time
		kept     bool
	}
	rows := []row{
		// The text of these sorts before the cutoff, yet they are newer.
		{1, pingCut.Add(30 * time.Minute).In(west), true},
		{0, summaryCut.Add(30 * time.Minute).In(west), true},
		// The text of these sorts after the cutoff, yet they are older.
		{1, pingCut.Add(-30 * time.Minute).In(east), false},
		{0, summaryCut.Add(-30 * time.Minute).In(east), false},
		// Same offset on both sides.
		{1, pingCut.Add(30 * time.Minute).In(east), true},
		{1, pingCut.Add(-30 * time.Minute).In(west), false},
		{0, summaryCut.Add(30 * time.Minute).In(east), true},
		{0, summaryCut.Add(-30 * time.Minute).In(west), false},
	}
	for _, r := range rows {
		require.NoError(t, DB.Create(&model.ServiceHistory{ServiceID: service.ID, ServerID: r.serverID, CreatedAt: r.at}).Error)
	}
	var stored []string
	require.NoError(t, DB.Raw("SELECT created_at FROM service_histories WHERE id IN (1, 3)").Scan(&stored).Error)
	require.Len(t, stored, 2)
	require.Contains(t, stored[0], "-12:00", "the fixture must store the writer's offset")
	require.Contains(t, stored[1], "+14:00", "the fixture must store the writer's offset")

	usage, err := GetDatabaseUsage(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, int64(4), usage.Estimate.DeletableRows)

	_, err = StartHistoryCleanup(7, model.HistoryVacuumModeNone)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(4), job.DeletedRows)

	var left []model.ServiceHistory
	require.NoError(t, DB.Order("id").Find(&left).Error)
	var keptIDs []uint64
	for _, r := range left {
		keptIDs = append(keptIDs, r.ID)
	}
	var want []uint64
	for i, r := range rows {
		if r.kept {
			want = append(want, uint64(i+1))
		}
	}
	require.Equal(t, want, keptIDs)
}

// The backup manager shares the cleanup's lock, so that a restore and a
// cleanup exclude each other (the order of starting is tested in pkg/backup).
func TestBackupOptionsShareDatabaseLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sqlite.db")
	opts := backupOptions("config.yaml", dbPath)
	require.Same(t, &dbMaintenanceMu, opts.DatabaseLock)
	// The settings the backup manager had before the lock was added are kept.
	require.Equal(t, dbPath, opts.DatabasePath)
	require.Equal(t, filepath.Dir(dbPath), opts.DataDir)
	require.Equal(t, backup.MaxBytesFromEnv(), opts.MaxBackupBytes)
	require.NotNil(t, opts.Restart)

	newHistoryCleanupTestDB(t)
	require.True(t, opts.DatabaseLock.TryLock()) // as Apply does
	_, err := StartHistoryCleanup(30, model.HistoryVacuumModeOnline)
	require.ErrorIs(t, err, ErrDatabaseBusy)
	require.ErrorIs(t, PerformMaintenance(), ErrDatabaseBusy)
	opts.DatabaseLock.Unlock()
}

// A full disk is a measured 0 and refuses VACUUM; only a free space that
// cannot be read is left unchecked.
func TestVacuumHasSpaceTellsFullFromUnknown(t *testing.T) {
	newHistoryCleanupTestDB(t)
	st, err := readDBFileStats(context.Background())
	require.NoError(t, err)

	diskFreeFunc = func(string) (int64, error) { return 0, nil }
	require.False(t, vacuumHasSpace(st), "full data and temporary file systems")

	tempDir := os.TempDir()
	diskFreeFunc = func(dir string) (int64, error) {
		if dir == tempDir {
			return 0, nil
		}
		return 1 << 40, nil
	}
	require.False(t, vacuumHasSpace(st), "full temporary file system")

	diskFreeFunc = func(string) (int64, error) { return 0, errors.New("unknown") }
	require.True(t, vacuumHasSpace(st), "unknown free space is not checked")

	diskFreeFunc = func(string) (int64, error) { return 1 << 40, nil }
	require.True(t, vacuumHasSpace(st))
}

// A cleanup asked to compact on a full disk deletes the rows but skips the
// VACUUM instead of filling the disk.
func TestHistoryCleanupSkipsVacuumOnFullDisk(t *testing.T) {
	newHistoryCleanupTestDB(t)
	f := seedHistory(t, time.Now(), 0)
	diskFreeFunc = func(string) (int64, error) { return 0, nil }

	_, err := StartHistoryCleanup(7, model.HistoryVacuumModeOnline)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(f.deleted), job.DeletedRows)
	require.Equal(t, model.HistoryVacuumInsufficientDisk, job.VacuumSkipped)
}

// A cleanup requested while VACUUM holds the database reports it busy right
// away, before reading anything; while the database is locked, the usage
// fails instead of claiming there is no history table.
func TestHistoryCleanupBusyBeforeReadingTheDatabase(t *testing.T) {
	newHistoryCleanupTestDB(t)
	seedHistory(t, time.Now(), 0)
	sqlDB, err := DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, DB.Exec("PRAGMA busy_timeout = 100").Error)

	// Another connection holds SQLite's exclusive lock, as VACUUM does.
	st, err := readDBFileStats(context.Background())
	require.NoError(t, err)
	other, err := gorm.Open(sqlite.Open(st.path), &gorm.Config{})
	require.NoError(t, err)
	otherDB, err := other.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = otherDB.Close() })
	conn, err := otherDB.Conn(context.Background())
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "BEGIN EXCLUSIVE")
	require.NoError(t, err)

	dbMaintenanceMu.Lock()
	started := time.Now()
	_, err = StartHistoryCleanup(30, model.HistoryVacuumModeOnline)
	require.ErrorIs(t, err, ErrDatabaseBusy)
	require.Less(t, time.Since(started), 50*time.Millisecond, "refused without waiting for the database")
	dbMaintenanceMu.Unlock()

	_, err = GetDatabaseUsage(context.Background(), 0)
	require.Error(t, err, "a locked database is not a missing history table")
	_, err = StartHistoryCleanup(30, model.HistoryVacuumModeOnline)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrServiceHistoryUnavailable)
	require.True(t, dbMaintenanceMu.TryLock(), "a failed start releases the lock")
	dbMaintenanceMu.Unlock()

	_, err = conn.ExecContext(context.Background(), "ROLLBACK")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	usage, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.True(t, usage.HistoryAvailable)
}

// Validation failures after the lock is taken release it.
func TestHistoryCleanupReleasesTheLockOnRefusal(t *testing.T) {
	newHistoryCleanupTestDB(t)
	require.NoError(t, DB.Migrator().DropTable(&model.ServiceHistory{}))
	_, err := StartHistoryCleanup(30, model.HistoryVacuumModeNone)
	require.ErrorIs(t, err, ErrServiceHistoryUnavailable)
	require.True(t, dbMaintenanceMu.TryLock())
	dbMaintenanceMu.Unlock()
}

// The usage counts the rows once per historyCountTTL, approximates them from
// the ids when the count times out, and counts again after a job finished.
func TestDatabaseUsageBoundsAndCachesTheRowCount(t *testing.T) {
	newHistoryCleanupTestDB(t)
	f := seedHistory(t, time.Now(), 3)
	total := int64(f.kept + f.deleted)

	usage, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, total, usage.HistoryRows)
	require.False(t, usage.HistoryRowsApproximate)

	// Within the TTL the cached count is returned.
	require.NoError(t, DB.Exec("DELETE FROM service_histories WHERE id = (SELECT MAX(id) FROM service_histories)").Error)
	usage, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, total, usage.HistoryRows)

	// A finished job drops the cache; a count that times out is
	// approximated from the ids and marked.
	original := historyCountTimeout
	// A deadline already in the past: context.WithTimeout cancels at once
	// on every platform. A tiny positive one (1ns) can still be in the
	// future on a coarse clock (Windows), and the count then wins the race.
	historyCountTimeout = -time.Second
	t.Cleanup(func() { historyCountTimeout = original })
	setHistoryJob(model.HistoryCleanupJob{State: model.HistoryCleanupSucceeded})
	var span int64
	require.NoError(t, DB.Raw(historyIDSpanQuery).Row().Scan(&span))
	usage, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, span, usage.HistoryRows)
	require.True(t, usage.HistoryRowsApproximate)

	historyCountTimeout = original
	forgetHistoryCount()
	usage, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, total-1, usage.HistoryRows)
	require.False(t, usage.HistoryRowsApproximate)
}

// queryPlan returns the EXPLAIN QUERY PLAN details of query.
func queryPlan(t *testing.T, query string, args ...any) string {
	t.Helper()
	rows, err := DB.Raw("EXPLAIN QUERY PLAN "+query, args...).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(plan, "\n")
}

// Each delete reads one id window through the rowid, not the rows the
// condition skips: the plan is a rowid range search with every index layout.
// The id bounds of the walk and of the approximate count are rowid seeks
// too; none of these queries scans the table.
func TestHistoryQueriesSeekTheRowid(t *testing.T) {
	newHistoryCleanupTestDB(t)
	cond, args := historyCleanupCondition(historyCleanupSteps(time.Now(), 7))
	plan := queryPlan(t, fmt.Sprintf(historyWindowDelete, cond), append([]any{1, 1 + historyCleanupBatchSize}, args...)...)
	require.Contains(t, plan, "SEARCH service_histories USING INTEGER PRIMARY KEY (rowid>")
	for _, q := range []string{historyIDSpanQuery, historyIDBoundsQuery} {
		plan := queryPlan(t, q)
		require.Contains(t, plan, "SEARCH service_histories", q)
		require.NotContains(t, plan, "SCAN service_histories", q)
	}
	// The combined form scans: the queries must stay split.
	require.Contains(t, queryPlan(t, "SELECT MIN(id), MAX(id) FROM service_histories"), "SCAN service_histories")
}

// The windows jump over ids no row has and still reach every row.
func TestHistoryCleanupSkipsIDGaps(t *testing.T) {
	newHistoryCleanupTestDB(t)
	f := seedHistory(t, time.Now(), 10)
	old := model.ServiceHistory{ID: 1 << 40, ServiceID: 999, ServerID: 1, CreatedAt: time.Now()}
	require.NoError(t, DB.Create(&old).Error)

	_, err := StartHistoryCleanup(7, model.HistoryVacuumModeNone)
	require.NoError(t, err)
	job := waitHistoryCleanup(t)
	require.Equal(t, model.HistoryCleanupSucceeded, job.State, job.Error)
	require.Equal(t, int64(f.deleted+1), job.DeletedRows)
	var left int64
	require.NoError(t, DB.Model(&model.ServiceHistory{}).Count(&left).Error)
	require.Equal(t, int64(f.kept), left)
}
