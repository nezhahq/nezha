package singleton

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"math"
	"time"
)

// Values of PRAGMA auto_vacuum.
const (
	autoVacuumNone        = 0
	autoVacuumFull        = 1
	autoVacuumIncremental = 2
)

// The periodic maintenance (weekly and POST /maintenance) gives free pages
// back to the file system without locking the database for long:
//
//   - with few free pages it does nothing: new rows reuse them;
//   - a database in incremental auto_vacuum mode gives them back in short
//     batches (PRAGMA incremental_vacuum), between which other requests run;
//   - another database needs a full VACUUM, which locks it for its whole
//     run. It is done online only when it is expected to be short, and also
//     turns the database to incremental mode; a longer one is left to a
//     compaction while restarting, which GET /database/usage recommends.
const (
	// A database whose free pages are below both limits is not compacted.
	maintenanceMinFreeRatio = 0.10
	maintenanceMinFreeSize  = 64 << 20
	// incrementalVacuumBatchPages pages are given back per batch: some
	// tens of milliseconds of write lock on a cold cache.
	incrementalVacuumBatchPages = 1000
)

// incrementalVacuumPause is the gap between two batches in which other
// writers take the lock. Tests shorten it.
var incrementalVacuumPause = 50 * time.Millisecond

type sqliteMaintenanceAction int

const (
	// maintenanceNotNeeded: too few free pages to be worth giving back.
	maintenanceNotNeeded sqliteMaintenanceAction = iota
	// maintenanceIncremental: give the free pages back in batches.
	maintenanceIncremental
	// maintenanceOnlineVacuum: a full VACUUM, expected to be short.
	maintenanceOnlineVacuum
	// maintenanceVacuumTooLong: a full VACUUM would lock the database for
	// too long; compacting while restarting is recommended instead.
	maintenanceVacuumTooLong
)

func (a sqliteMaintenanceAction) String() string {
	switch a {
	case maintenanceNotNeeded:
		return "not needed"
	case maintenanceIncremental:
		return "incremental vacuum"
	case maintenanceOnlineVacuum:
		return "online VACUUM"
	case maintenanceVacuumTooLong:
		return "VACUUM too long to run online"
	}
	return "unknown"
}

// onlineVacuumSeconds is the expected duration of a VACUUM that leaves
// remaining bytes in the database (at least 1).
func onlineVacuumSeconds(remaining int64) int {
	return max(int(math.Ceil(float64(remaining)/(1<<30)*vacuumSecondsPerGiB)), 1)
}

// planSQLiteMaintenance decides what the periodic maintenance does with the
// database described by st.
func planSQLiteMaintenance(st dbFileStats) sqliteMaintenanceAction {
	if st.freePages <= 0 ||
		(float64(st.freePages) < maintenanceMinFreeRatio*float64(st.pageCount) && st.freeSize() < maintenanceMinFreeSize) {
		return maintenanceNotNeeded
	}
	if st.autoVacuum == autoVacuumIncremental {
		return maintenanceIncremental
	}
	if onlineVacuumSeconds(st.usedSize()) <= vacuumRestartThresholdSeconds {
		return maintenanceOnlineVacuum
	}
	return maintenanceVacuumTooLong
}

// withSQLiteConn runs f on one connection of the pool: auto_vacuum set
// through one connection is not seen by the next VACUUM on another.
func withSQLiteConn(ctx context.Context, f func(*sql.Conn) error) error {
	sqlDB, err := DB.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return f(conn)
}

// vacuumToIncremental runs VACUUM in incremental auto_vacuum mode, so that
// later maintenance can give free pages back without another VACUUM.
// Changing the mode of an existing database only takes effect through a
// VACUUM, which therefore has to run on the same connection.
func vacuumToIncremental(ctx context.Context) error {
	return withSQLiteConn(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "VACUUM")
		return err
	})
}

// enableIncrementalVacuumOnNewDB turns a database without any page yet (a
// new install) to incremental auto_vacuum mode before its tables are
// created, when this costs nothing. Existing databases are left alone: they
// change mode at their next compaction (vacuumToIncremental).
func enableIncrementalVacuumOnNewDB(ctx context.Context) error {
	return withSQLiteConn(ctx, func(conn *sql.Conn) error {
		var pages int64
		if err := conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
			return err
		}
		if pages > 0 {
			return nil
		}
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return err
		}
		// VACUUM writes the database header, which keeps the mode for the
		// other connections of the pool.
		_, err := conn.ExecContext(ctx, "VACUUM")
		return err
	})
}

// runIncrementalVacuum gives the free pages back in batches until none is
// left, or a batch frees nothing (another writer keeps reusing them).
func runIncrementalVacuum(ctx context.Context) (batches int, err error) {
	db := DB.WithContext(ctx)
	var free int64
	if err := db.Raw("PRAGMA freelist_count").Row().Scan(&free); err != nil {
		return 0, err
	}
	for free > 0 {
		if err := incrementalVacuumBatch(ctx); err != nil {
			return batches, err
		}
		batches++
		var left int64
		if err := db.Raw("PRAGMA freelist_count").Row().Scan(&left); err != nil {
			return batches, err
		}
		if left >= free {
			break
		}
		free = left
		if free > 0 {
			select {
			case <-ctx.Done():
				return batches, ctx.Err()
			case <-time.After(incrementalVacuumPause):
			}
		}
	}
	return batches, nil
}

// incrementalVacuumBatch gives back up to incrementalVacuumBatchPages free
// pages. SQLite frees one page per step of the statement, and Exec in
// go-sqlite3 steps it only once, so the result rows are read to the end.
func incrementalVacuumBatch(ctx context.Context) error {
	rows, err := DB.WithContext(ctx).Raw(fmt.Sprintf("PRAGMA incremental_vacuum(%d)", incrementalVacuumBatchPages)).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// maintainSQLite runs the periodic SQLite maintenance. The caller holds
// dbMaintenanceMu. Failures and skips are logged; the next run starts over.
func maintainSQLite(ctx context.Context) {
	st, err := readDBFileStats(ctx)
	if err != nil {
		log.Printf("NEZHA>> SQLite: maintenance failed: %v", err)
		return
	}
	action := planSQLiteMaintenance(st)
	switch action {
	case maintenanceNotNeeded:
		log.Printf("NEZHA>> SQLite: compaction not needed (%d of %d pages free)", st.freePages, st.pageCount)
	case maintenanceIncremental:
		started := time.Now()
		batches, err := runIncrementalVacuum(ctx)
		if err != nil {
			log.Printf("NEZHA>> SQLite: incremental vacuum failed after %d batches: %v", batches, err)
			return
		}
		log.Printf("NEZHA>> SQLite: incremental vacuum gave back %d free pages in %d batches (%s)", st.freePages, batches, time.Since(started).Round(time.Millisecond))
	case maintenanceOnlineVacuum:
		if !vacuumHasSpace(st) {
			log.Println("NEZHA>> SQLite: VACUUM skipped: not enough free disk space")
			return
		}
		log.Println("NEZHA>> SQLite: Starting VACUUM...")
		started := time.Now()
		if err := execVacuum(ctx); err != nil {
			log.Printf("NEZHA>> SQLite: VACUUM failed: %v", err)
			return
		}
		log.Printf("NEZHA>> SQLite: VACUUM completed in %s", time.Since(started).Round(time.Millisecond))
	case maintenanceVacuumTooLong:
		log.Printf("NEZHA>> SQLite: VACUUM skipped: it would lock the database for about %d s. "+
			"Compact the database while restarting from the database page of the admin panel; "+
			"later maintenance then gives free pages back without locking it", onlineVacuumSeconds(st.usedSize()))
	}
}
