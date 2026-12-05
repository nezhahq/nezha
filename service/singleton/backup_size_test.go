package singleton

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// In WAL mode the committed pages can still be in the -wal file, so the main
// file underestimates a VACUUM INTO snapshot; logicalDatabaseSize does not.
func TestLogicalDatabaseSizeCountsWALPages(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sqlite.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	originalDB := DB
	DB = db
	t.Cleanup(func() {
		DB = originalDB
		_ = sqlDB.Close()
	})

	require.NoError(t, db.Exec("PRAGMA journal_mode=WAL").Error)
	require.NoError(t, db.Exec("PRAGMA wal_autocheckpoint=0").Error)
	require.NoError(t, db.Exec("CREATE TABLE blobs (data TEXT)").Error)
	for range 64 {
		require.NoError(t, db.Exec("INSERT INTO blobs VALUES (?)", strings.Repeat("x", 16<<10)).Error)
	}

	main, err := os.Stat(dbPath)
	require.NoError(t, err)
	size, err := logicalDatabaseSize(context.Background())
	require.NoError(t, err)

	snapshot := filepath.Join(dir, "snapshot.db")
	require.NoError(t, snapshotDatabase(context.Background(), snapshot))
	snap, err := os.Stat(snapshot)
	require.NoError(t, err)

	require.Less(t, main.Size(), snap.Size(), "the rows are still in the WAL")
	require.GreaterOrEqual(t, size, snap.Size())
	require.NotNil(t, backupOptions("config.yaml", dbPath).DatabaseSize)
}
