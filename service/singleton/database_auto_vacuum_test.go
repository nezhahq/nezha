package singleton

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

func TestPlanSQLiteMaintenance(t *testing.T) {
	const page = 4096
	pages := func(bytes int64) int64 { return bytes / page }
	for _, c := range []struct {
		name       string
		pageCount  int64
		freePages  int64
		autoVacuum int64
		want       sqliteMaintenanceAction
	}{
		{"no free pages", 1000, 0, autoVacuumNone, maintenanceNotNeeded},
		{"below both limits", pages(1 << 30), pages(60 << 20), autoVacuumNone, maintenanceNotNeeded},
		{"below both limits, incremental", pages(1 << 30), pages(60 << 20), autoVacuumIncremental, maintenanceNotNeeded},
		{"ratio reached on a small database", 1000, 100, autoVacuumNone, maintenanceOnlineVacuum},
		{"size reached on a large database", pages(10 << 30), pages(64 << 20), autoVacuumNone, maintenanceVacuumTooLong},
		{"incremental", pages(10 << 30), pages(2 << 30), autoVacuumIncremental, maintenanceIncremental},
		// 3 s at 15 s/GiB is about 205 MiB of data left.
		{"short online VACUUM", pages(400 << 20), pages(200 << 20), autoVacuumNone, maintenanceOnlineVacuum},
		{"long online VACUUM", pages(500 << 20), pages(200 << 20), autoVacuumNone, maintenanceVacuumTooLong},
		{"full mode is compacted like none", pages(500 << 20), pages(200 << 20), autoVacuumFull, maintenanceVacuumTooLong},
	} {
		st := dbFileStats{pageSize: page, pageCount: c.pageCount, freePages: c.freePages, autoVacuum: c.autoVacuum}
		require.Equal(t, c.want, planSQLiteMaintenance(st), c.name)
	}
}

// Populate the same on-disk pages in one transaction. Committing each row
// separately can exhaust the package timeout on Windows before vacuum runs.
func seedVacuumFiller(t *testing.T, rows int, payload string) {
	t.Helper()
	require.NoError(t, DB.Exec("CREATE TABLE filler (id INTEGER PRIMARY KEY, data TEXT)").Error)
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		for i := 0; i < rows; i++ {
			if err := tx.Exec("INSERT INTO filler (data) VALUES (?)", payload).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	var inserted int
	require.NoError(t, DB.Raw("SELECT count(*) FROM filler").Row().Scan(&inserted))
	require.Equal(t, rows, inserted)
}

// newMaintenanceTestDB opens a file database at path in the given
// auto_vacuum mode with a table of rows, then deletes freeRatio of them.
func newMaintenanceTestDB(t *testing.T, incremental bool, rows int, freeRatio float64) string {
	t.Helper()
	newHistoryCleanupTestDB(t)
	path := filepath.Join(t.TempDir(), "maintenance.db")
	openTestDB(t, path)
	if incremental {
		require.NoError(t, vacuumToIncremental(context.Background()))
	}
	seedVacuumFiller(t, rows, strings.Repeat("x", 1000))
	require.NoError(t, DB.Exec("DELETE FROM filler WHERE id <= ?", int(float64(rows)*freeRatio)).Error)
	incrementalVacuumPause = 0
	t.Cleanup(func() { incrementalVacuumPause = 50 * time.Millisecond })
	return path
}

func stats(t *testing.T) dbFileStats {
	t.Helper()
	st, err := readDBFileStats(context.Background())
	require.NoError(t, err)
	return st
}

// autoVacuumOf reads the mode from a new connection, as the next start would.
func autoVacuumOf(t *testing.T, path string) int64 {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	var mode int64
	require.NoError(t, db.Raw("PRAGMA auto_vacuum").Row().Scan(&mode))
	return mode
}

func TestInitDBFromPathEnablesIncrementalVacuumOnNewDatabase(t *testing.T) {
	originalConf, originalDB := Conf, DB
	Conf = &ConfigClass{Config: &model.Config{}}
	t.Cleanup(func() {
		if DB != nil && DB != originalDB {
			if sqlDB, err := DB.DB(); err == nil {
				sqlDB.Close()
			}
		}
		Conf, DB = originalConf, originalDB
	})
	closeDB := func() {
		sqlDB, err := DB.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	}

	fresh := filepath.Join(t.TempDir(), "sqlite.db")
	require.NoError(t, InitDBFromPath(fresh))
	closeDB()
	require.EqualValues(t, autoVacuumIncremental, autoVacuumOf(t, fresh))

	// An existing database keeps its mode until a compaction changes it.
	old := filepath.Join(t.TempDir(), "old.db")
	db, err := gorm.Open(sqlite.Open(old), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE legacy (id INTEGER PRIMARY KEY)").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	require.NoError(t, InitDBFromPath(old))
	closeDB()
	require.EqualValues(t, autoVacuumNone, autoVacuumOf(t, old))
}

// The compactions of the history cleanup (online and while restarting) turn
// the database incremental.
func TestExecVacuumTurnsDatabaseIncremental(t *testing.T) {
	path := newMaintenanceTestDB(t, false, 2000, 0.5)
	require.EqualValues(t, autoVacuumNone, stats(t).autoVacuum)
	require.NoError(t, execVacuum(context.Background()))
	st := stats(t)
	require.EqualValues(t, autoVacuumIncremental, st.autoVacuum)
	require.Zero(t, st.freePages)
	require.EqualValues(t, autoVacuumIncremental, autoVacuumOf(t, path))
}

func TestMaintenanceIncrementalVacuum(t *testing.T) {
	// About 6 MiB of rows, more than one batch of free pages.
	newMaintenanceTestDB(t, true, 6000, 0.8)
	before := stats(t)
	require.Greater(t, before.freePages, int64(incrementalVacuumBatchPages))
	vacuums := countVacuums(t)

	require.NoError(t, PerformMaintenance())
	after := stats(t)
	require.Zero(t, after.freePages)
	require.Less(t, after.pageCount, before.pageCount)
	require.Zero(t, vacuums.Load(), "an incremental database needs no full VACUUM")

	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, u.VacuumRecommended)
}

// Each batch gives back a whole batch of pages, not just the one page a
// single step of the statement frees.
func TestIncrementalVacuumBatches(t *testing.T) {
	newMaintenanceTestDB(t, true, 15000, 0.8)
	free := stats(t).freePages
	require.Greater(t, free, int64(2*incrementalVacuumBatchPages))

	require.NoError(t, incrementalVacuumBatch(context.Background()))
	require.Equal(t, free-incrementalVacuumBatchPages, stats(t).freePages)

	free = stats(t).freePages
	batches, err := runIncrementalVacuum(context.Background())
	require.NoError(t, err)
	want := int((free + incrementalVacuumBatchPages - 1) / incrementalVacuumBatchPages)
	require.Equal(t, want, batches)
	require.Zero(t, stats(t).freePages)
}

func TestMaintenanceSkipsFewFreePages(t *testing.T) {
	newMaintenanceTestDB(t, false, 2000, 0.02)
	before := stats(t)
	require.Positive(t, before.freePages)
	vacuums := countVacuums(t)

	require.NoError(t, PerformMaintenance())
	after := stats(t)
	require.Equal(t, before.freePages, after.freePages)
	require.EqualValues(t, autoVacuumNone, after.autoVacuum)
	require.Zero(t, vacuums.Load())
}

// An old database short to compact is compacted online, which also turns it
// incremental.
func TestMaintenanceCompactsShortOldDatabaseOnline(t *testing.T) {
	newMaintenanceTestDB(t, false, 2000, 0.5)
	require.Positive(t, stats(t).freePages)

	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, u.VacuumRecommended)

	require.NoError(t, PerformMaintenance())
	st := stats(t)
	require.Zero(t, st.freePages)
	require.EqualValues(t, autoVacuumIncremental, st.autoVacuum)
}

// An old database too long to compact online is left alone and reported in
// the usage until a compaction turns it incremental.
func TestMaintenanceSkipsLongVacuumAndRecommendsIt(t *testing.T) {
	newMaintenanceTestDB(t, false, 2000, 0.5)
	original := vacuumSecondsPerGiB
	vacuumSecondsPerGiB = 1e6 // makes these few MiB look like minutes
	t.Cleanup(func() { vacuumSecondsPerGiB = original })
	before := stats(t)
	vacuums := countVacuums(t)

	require.NoError(t, PerformMaintenance())
	after := stats(t)
	require.Zero(t, vacuums.Load())
	require.Equal(t, before.freePages, after.freePages)
	require.EqualValues(t, autoVacuumNone, after.autoVacuum)

	u, err := GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.True(t, u.VacuumRecommended)

	// The compaction while restarting (or online, chosen by the admin) uses
	// execVacuum; afterwards nothing is recommended any more.
	require.NoError(t, vacuumToIncremental(context.Background()))
	u, err = GetDatabaseUsage(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, u.VacuumRecommended)
}

func TestMaintenanceSkipsVacuumWithoutDiskSpace(t *testing.T) {
	newMaintenanceTestDB(t, false, 2000, 0.5)
	diskFreeFunc = func(string) (int64, error) { return 1, nil }
	before := stats(t)
	vacuums := countVacuums(t)

	require.NoError(t, PerformMaintenance())
	require.Zero(t, vacuums.Load())
	require.Equal(t, before.freePages, stats(t).freePages)
}

// countVacuums counts the full VACUUMs run through execVacuum.
func countVacuums(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	original := execVacuum
	execVacuum = func(ctx context.Context) error {
		n.Add(1)
		return original(ctx)
	}
	t.Cleanup(func() { execVacuum = original })
	return &n
}
