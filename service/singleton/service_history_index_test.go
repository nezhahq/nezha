package singleton

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

// fourColumnIndexServiceHistory is ServiceHistory as earlier releases
// declared it, with the four-column index.
type fourColumnIndexServiceHistory struct {
	ID        uint64    `gorm:"primaryKey"`
	CreatedAt time.Time `gorm:"index;<-:create;index:idx_server_id_created_at_service_id_avg_delay"`
	UpdatedAt time.Time `gorm:"autoUpdateTime"`
	ServiceID uint64    `gorm:"index:idx_server_id_created_at_service_id_avg_delay"`
	ServerID  uint64    `gorm:"index:idx_server_id_created_at_service_id_avg_delay"`
	AvgDelay  float64   `gorm:"index:idx_server_id_created_at_service_id_avg_delay"`
	Up        uint64
	Down      uint64
	Data      string
}

func (fourColumnIndexServiceHistory) TableName() string { return "service_histories" }

const (
	serviceCreatedAtIndex = "idx_service_histories_service_id_created_at"
	serverCreatedAtIndex  = "idx_service_histories_server_id_created_at"
	createdAtIndex        = "idx_service_histories_created_at"
)

func newServiceHistoryIndexTestDB(t *testing.T) {
	t.Helper()
	originalDB := DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	DB = db
	t.Cleanup(func() {
		_ = sqlDB.Close()
		DB = originalDB
	})
}

func requireServiceHistoryIndexes(t *testing.T, wantLegacy bool) {
	t.Helper()
	m := DB.Migrator()
	for _, name := range []string{serviceCreatedAtIndex, serverCreatedAtIndex, createdAtIndex} {
		require.True(t, m.HasIndex(&model.ServiceHistory{}, name), name)
	}
	require.Equal(t, wantLegacy, m.HasIndex(&model.ServiceHistory{}, model.LegacyServiceHistoryCompositeIndex))
}

func TestMigrateServiceHistoryReplacesFourColumnIndex(t *testing.T) {
	newServiceHistoryIndexTestDB(t)
	require.NoError(t, DB.AutoMigrate(&fourColumnIndexServiceHistory{}))
	require.True(t, DB.Migrator().HasIndex(&model.ServiceHistory{}, model.LegacyServiceHistoryCompositeIndex))
	require.NoError(t, DB.Create(&model.ServiceHistory{ServiceID: 1, ServerID: 2, CreatedAt: time.Now()}).Error)

	for range 2 { // the second run finds nothing to do
		require.NoError(t, migrateServiceHistory())
		requireServiceHistoryIndexes(t, false)
	}
	var n int64
	require.NoError(t, DB.Model(&model.ServiceHistory{}).Where("service_id = 1 AND server_id = 2").Count(&n).Error)
	require.Equal(t, int64(1), n)
}

// blockServiceHistoryIndex makes creating the named index fail: SQLite
// indexes share their namespace with tables.
func blockServiceHistoryIndex(t *testing.T, name string) func() {
	t.Helper()
	require.NoError(t, DB.Exec("CREATE TABLE "+name+" (x INTEGER)").Error)
	return func() { require.NoError(t, DB.Exec("DROP TABLE "+name).Error) }
}

// If building a new index fails, the drop of the old one is rolled back with
// it, so the queries keep an index; the next start finishes the migration.
func TestMigrateServiceHistoryKeepsOldIndexWhenBuildFails(t *testing.T) {
	newServiceHistoryIndexTestDB(t)
	require.NoError(t, DB.AutoMigrate(&fourColumnIndexServiceHistory{}))
	unblock := blockServiceHistoryIndex(t, serverCreatedAtIndex)

	require.Error(t, migrateServiceHistory())
	m := DB.Migrator()
	require.True(t, m.HasIndex(&model.ServiceHistory{}, model.LegacyServiceHistoryCompositeIndex))
	require.False(t, m.HasIndex(&model.ServiceHistory{}, serviceCreatedAtIndex))

	unblock()
	require.NoError(t, migrateServiceHistory())
	requireServiceHistoryIndexes(t, false)
}

func TestMigrateServiceHistoryFreshInstall(t *testing.T) {
	newServiceHistoryIndexTestDB(t)
	require.NoError(t, migrateServiceHistory())
	requireServiceHistoryIndexes(t, false)
}

// A release that predates the migration declares the four-column index, so
// its AutoMigrate builds it again after a rollback; upgrading once more drops
// it. The new indexes it does not know about stay and do no harm.
func TestServiceHistoryRollbackAndUpgradeAgain(t *testing.T) {
	newServiceHistoryIndexTestDB(t)
	require.NoError(t, migrateServiceHistory())

	require.NoError(t, DB.AutoMigrate(&fourColumnIndexServiceHistory{}))
	requireServiceHistoryIndexes(t, true)

	require.NoError(t, migrateServiceHistory())
	requireServiceHistoryIndexes(t, false)
}

// The chart queries search the new indexes and read rows in index order;
// created_at-only ranges keep the single-column index.
func TestServiceHistoryQueriesUseIndexes(t *testing.T) {
	newServiceHistoryIndexTestDB(t)
	require.NoError(t, migrateServiceHistory())
	now := time.Now()
	queries := []struct {
		sql   string
		args  []any
		index string
	}{
		{"SELECT * FROM service_histories WHERE service_id = ? AND server_id != 0 AND created_at >= ? ORDER BY created_at", []any{1, now}, serviceCreatedAtIndex},
		{"SELECT * FROM service_histories WHERE server_id = ? AND created_at >= ? ORDER BY created_at", []any{1, now}, serverCreatedAtIndex},
		{"SELECT * FROM service_histories WHERE created_at > ? AND created_at < ? AND server_id = 0", []any{now, now}, serverCreatedAtIndex},
		{"SELECT * FROM service_histories WHERE created_at >= ? AND server_id = 0", []any{now}, serverCreatedAtIndex},
		{"SELECT id FROM service_histories WHERE created_at >= ? ORDER BY created_at LIMIT 1", []any{now}, createdAtIndex},
	}
	for _, q := range queries {
		rows, err := DB.Raw("EXPLAIN QUERY PLAN "+q.sql, q.args...).Rows()
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Close())
		joined := strings.Join(plan, " | ")
		require.Contains(t, joined, "SEARCH service_histories USING", q.sql)
		require.Contains(t, joined, "INDEX "+q.index+" (", q.sql)
		require.NotContains(t, joined, "TEMP B-TREE", q.sql)
	}
}
