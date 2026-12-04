package singleton

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/backup"
)

var (
	ErrDatabaseBusy              = errors.New("another database cleanup or maintenance is in progress")
	ErrServiceHistoryUnavailable = errors.New("service history is not stored in the SQLite database")
	ErrInvalidRetentionDays      = errors.New("invalid retention days")
	ErrInvalidVacuumMode         = errors.New("invalid vacuum mode")
	ErrInvalidCompactMode        = errors.New("vacuum mode must be online or restart")
	ErrRestartUnavailable        = errors.New("the dashboard cannot restart itself")
)

const (
	// A delete looks at the rows of this many consecutive ids. It holds
	// SQLite's write lock for some ten milliseconds whatever the table size,
	// short enough for the report writers waiting behind it (busy_timeout
	// is 5 s).
	historyCleanupBatchSize = 5000
	historyEstimateTimeout  = 3 * time.Second
)

// historyCleanupPause is the gap between two delete batches in which other
// writers take the lock. Tests shorten it.
var historyCleanupPause = 50 * time.Millisecond

// diskFreeFunc returns the free space of the file system holding dir. When
// it fails, the space is unknown and callers do not check it; a full disk
// is a measured 0, not an unknown. It shares the implementation of the
// backup size checks; tests replace it.
var diskFreeFunc = backup.DiskFree

// dbMaintenanceMu is held by the operations that rewrite large parts of the
// database: the history cleanup, the SQLite maintenance (PerformMaintenance) and applying a
// restore (backup.Options.DatabaseLock, from the pre-restore backup until the
// restart). It is only taken with TryLock, so a request never waits behind a
// long-running one.
var dbMaintenanceMu sync.Mutex

var (
	historyJobMu sync.Mutex
	historyJob   = model.HistoryCleanupJob{State: model.HistoryCleanupIdle}
)

// historyOlderThan matches rows created before an instant, given as the two
// arguments of historyBound.args.
//
// created_at is text holding the writer's local time and UTC offset, and the
// offset changes with the process time zone (a moved or restored database, a
// changed TZ), so comparing the text does not compare instants. julianday()
// reads the offset and compares instants; the text range in front of it only
// narrows the rows it has to look at through the created_at index: a local
// time is at most 14 hours (the largest UTC offset) ahead of UTC, so no row
// created before the instant sorts after the instant's UTC time plus 14 hours.
// A created_at that julianday() cannot read is never matched.
const historyOlderThan = "created_at < ? AND julianday(created_at) < julianday(?)"

const historyMaxUTCOffset = 14 * time.Hour

type historyBound struct {
	textUpper string // UTC wall time + max offset, for the index range
	instant   string // UTC wall time without offset, which julianday() reads as UTC
}

func newHistoryBound(t time.Time) historyBound {
	u := t.UTC()
	return historyBound{
		textUpper: u.Add(historyMaxUTCOffset + time.Minute).Format("2006-01-02 15:04:05"),
		instant:   u.Format("2006-01-02 15:04:05.000"),
	}
}

func (b historyBound) args() []any { return []any{b.textUpper, b.instant} }

// historyCleanupSteps are the deletes of a cleanup, in order: per-server ping
// rows older than the retention, 15-minute summaries older than
// max(retention, 30 days), and the rows of deleted services.
func historyCleanupSteps(now time.Time, days int) []historyCleanupStep {
	cut := newHistoryBound(now.AddDate(0, 0, -days))
	summaryCut := newHistoryBound(now.AddDate(0, 0, -max(days, model.HistorySummaryMinRetentionDays)))
	return []historyCleanupStep{
		{"server_id != 0 AND " + historyOlderThan, cut.args()},
		{"server_id = 0 AND " + historyOlderThan, summaryCut.args()},
		{"service_id NOT IN (SELECT id FROM services)", nil},
	}
}

type historyCleanupStep struct {
	cond string
	args []any
}

// historyCleanupCondition matches every row the steps delete, for the estimate.
func historyCleanupCondition(steps []historyCleanupStep) (string, []any) {
	var cond string
	var args []any
	for i, step := range steps {
		if i > 0 {
			cond += " OR "
		}
		cond += "(" + step.cond + ")"
		args = append(args, step.args...)
	}
	return cond, args
}

// ValidHistoryRetentionDays reports whether days is an accepted retention.
func ValidHistoryRetentionDays(days int) bool {
	return days >= model.HistoryCleanupMinRetentionDays && days <= model.HistoryCleanupMaxRetentionDays
}

// serviceHistoryAvailable reports whether service history is kept in the
// SQLite database. Unlike Migrator().HasTable, a failed lookup (a locked
// database) is an error, not a missing table.
func serviceHistoryAvailable(ctx context.Context) (bool, error) {
	if DB == nil || TSDBEnabled() {
		return false, nil
	}
	var n int64
	err := DB.WithContext(ctx).Raw("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'service_histories'").Row().Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

type dbFileStats struct {
	path      string
	pageSize  int64
	pageCount int64
	freePages int64
	walSize   int64
	// autoVacuum is PRAGMA auto_vacuum: autoVacuumNone, Full or Incremental.
	autoVacuum int64
}

func (s dbFileStats) size() int64     { return s.pageCount*s.pageSize + s.walSize }
func (s dbFileStats) freeSize() int64 { return s.freePages * s.pageSize }
func (s dbFileStats) usedSize() int64 { return (s.pageCount - s.freePages) * s.pageSize }

func readDBFileStats(ctx context.Context) (dbFileStats, error) {
	var s dbFileStats
	db := DB.WithContext(ctx)
	for _, p := range []struct {
		pragma string
		dst    *int64
	}{{"page_size", &s.pageSize}, {"page_count", &s.pageCount}, {"freelist_count", &s.freePages}, {"auto_vacuum", &s.autoVacuum}} {
		if err := db.Raw("PRAGMA " + p.pragma).Row().Scan(p.dst); err != nil {
			return s, err
		}
	}
	rows, err := db.Raw("PRAGMA database_list").Rows()
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return s, err
		}
		if name == "main" {
			s.path = file
		}
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	if s.path != "" {
		if st, err := os.Stat(s.path + "-wal"); err == nil {
			s.walSize = st.Size()
		}
	}
	return s, nil
}

// diskFree returns the free space next to the database and whether it is
// known.
func (s dbFileStats) diskFree() (int64, bool) {
	if s.path == "" {
		return 0, false
	}
	free, err := diskFreeFunc(filepath.Dir(s.path))
	if err != nil {
		return 0, false
	}
	return free, true
}

func formatJobTime(t time.Time) string {
	if Loc != nil {
		t = t.In(Loc)
	}
	return t.Format(time.RFC3339)
}

// GetDatabaseUsage reports the database size and the service history
// cleanup state. With retentionDays > 0 it also estimates what a cleanup with
// that retention would remove.
func GetDatabaseUsage(ctx context.Context, retentionDays int) (*model.DatabaseUsage, error) {
	st, err := readDBFileStats(ctx)
	if err != nil {
		return nil, err
	}
	// Keep whether the free space is known: a full disk is also 0, and the
	// admin page must refuse to compact on it instead of reading it as unknown.
	diskFree, diskFreeKnown := st.diskFree()
	u := &model.DatabaseUsage{
		DBSize:           st.size(),
		FreePagesSize:    st.freeSize(),
		DiskFree:         diskFree,
		DiskFreeKnown:    diskFreeKnown,
		RestartAvailable: restartAvailable(st.path),
		// Computed from the current state, as the maintenance decides, so
		// it clears once a compaction turns the database incremental.
		VacuumRecommended: planSQLiteMaintenance(st) == maintenanceVacuumTooLong,
		CompactAvailable:  true,
		Job:               currentHistoryJob(),
	}
	available, err := serviceHistoryAvailable(ctx)
	if err != nil {
		return nil, err
	}
	if !available {
		return u, nil
	}
	u.HistoryAvailable = true
	db := DB.WithContext(ctx)
	u.HistoryRows, u.HistoryRowsApproximate, err = countHistoryRows(ctx)
	if err != nil {
		return nil, err
	}
	var oldest sql.NullTime
	err = db.Raw("SELECT created_at FROM service_histories ORDER BY created_at LIMIT 1").Row().Scan(&oldest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if oldest.Valid {
		u.HistoryOldestAt = formatJobTime(oldest.Time)
	}
	if retentionDays > 0 {
		e, err := estimateHistoryCleanup(ctx, retentionDays, st, u.HistoryRows)
		if err != nil {
			return nil, err
		}
		recommendVacuum(e, u.RestartAvailable)
		u.Estimate = e
	}
	return u, nil
}

// historyCountTTL is how long a row count is reused. The usage is polled
// while a job runs, and counting a large table on a cold cache takes
// seconds, during which the read holds off the writers.
const historyCountTTL = 30 * time.Second

// historyCountTimeout bounds the exact row count, historySpanTimeout the
// id seeks that approximate it. Tests shorten them.
var (
	historyCountTimeout = historyEstimateTimeout
	historySpanTimeout  = historyEstimateTimeout
)

var (
	historyCountMu sync.Mutex
	historyCount   struct {
		rows        int64
		approximate bool
		at          time.Time
	}
)

// forgetHistoryCount drops the cached row count; a finished job changed it.
func forgetHistoryCount() {
	historyCountMu.Lock()
	historyCount.at = time.Time{}
	historyCountMu.Unlock()
}

// The id bounds are separate scalar subqueries: SQLite answers a lone
// MIN(id) or MAX(id) with one rowid seek, but MIN and MAX in the same SELECT
// (or an expression over them) scan the whole table.
const (
	historyIDSpanQuery   = "SELECT (SELECT MAX(id) FROM service_histories) - (SELECT MIN(id) FROM service_histories) + 1"
	historyIDBoundsQuery = "SELECT (SELECT MIN(id) FROM service_histories), (SELECT MAX(id) FROM service_histories)"
)

// countHistoryRows counts the service history rows within
// historyEstimateTimeout and otherwise approximates the count from the ids
// (exact when no row was deleted in between). The result is reused for
// historyCountTTL.
func countHistoryRows(ctx context.Context) (int64, bool, error) {
	historyCountMu.Lock()
	defer historyCountMu.Unlock()
	if !historyCount.at.IsZero() && time.Since(historyCount.at) < historyCountTTL {
		return historyCount.rows, historyCount.approximate, nil
	}
	var rows int64
	approximate := false
	countCtx, cancel := context.WithTimeout(ctx, historyCountTimeout)
	err := DB.WithContext(countCtx).Model(&model.ServiceHistory{}).Count(&rows).Error
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		log.Printf("NEZHA>> service history usage: exact count failed, approximating: %v", err)
		var span sql.NullInt64
		spanCtx, cancel := context.WithTimeout(ctx, historySpanTimeout)
		err := DB.WithContext(spanCtx).Raw(historyIDSpanQuery).Row().Scan(&span)
		cancel()
		if err != nil {
			return 0, false, err
		}
		rows, approximate = span.Int64, true
	}
	historyCount.rows, historyCount.approximate, historyCount.at = rows, approximate, time.Now()
	return rows, approximate, nil
}

// estimateHistoryCleanup counts the rows a cleanup would delete and scales
// the space they take by their share of the rows; other tables are small next
// to service history. The space is scaled by row count, so the actual result
// may differ.
func estimateHistoryCleanup(ctx context.Context, days int, st dbFileStats, total int64) (*model.HistoryCleanupEstimate, error) {
	e := &model.HistoryCleanupEstimate{RetentionDays: days}
	now := time.Now()
	cond, args := historyCleanupCondition(historyCleanupSteps(now, days))
	countCtx, cancel := context.WithTimeout(ctx, historyEstimateTimeout)
	// The orphan condition makes this one scan of the table; past the
	// timeout the estimate falls back to approximateDeletableRows.
	err := DB.WithContext(countCtx).Model(&model.ServiceHistory{}).
		Where(cond, args...).Count(&e.DeletableRows).Error
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The count scans the deleted rows; on a slow disk fall back to
		// the ids, which grow with created_at, around the cutoff.
		log.Printf("NEZHA>> service history estimate: exact count failed, approximating: %v", err)
		e.DeletableRows, err = approximateDeletableRows(ctx, now.AddDate(0, 0, -days), total)
		if err != nil {
			return nil, err
		}
		e.Approximate = true
	}
	if total > 0 {
		e.EstimatedFreeSize = int64(float64(st.usedSize()) * float64(e.DeletableRows) / float64(total))
	}
	e.EstimatedFreeSize += st.freeSize() + st.walSize
	after := max(st.size()-e.EstimatedFreeSize, 0)
	// VACUUM writes the compacted copy to a temporary file and keeps the
	// overwritten pages in the rollback journal until it commits.
	e.VacuumRequiredSize = st.size() + after
	e.SizeAfter = after
	return e, nil
}

// approximateDeletableRows counts the ids before the first row kept by
// created_at order. It ignores the summaries' longer retention and compares
// created_at as text, so it is only a fallback for the estimate.
func approximateDeletableRows(ctx context.Context, cut time.Time, total int64) (int64, error) {
	db := DB.WithContext(ctx)
	var minID, firstKept sql.NullInt64
	if err := db.Raw("SELECT MIN(id) FROM service_histories").Row().Scan(&minID); err != nil {
		return 0, err
	}
	err := db.Raw("SELECT id FROM service_histories WHERE created_at >= ? ORDER BY created_at LIMIT 1", cut).Row().Scan(&firstKept)
	if errors.Is(err, sql.ErrNoRows) {
		return total, nil
	}
	if err != nil {
		return 0, err
	}
	if !minID.Valid || !firstKept.Valid {
		return 0, nil
	}
	return min(max(firstKept.Int64-minID.Int64, 0), total), nil
}

func currentHistoryJob() model.HistoryCleanupJob {
	historyJobMu.Lock()
	defer historyJobMu.Unlock()
	return historyJob
}

func setHistoryJob(job model.HistoryCleanupJob) {
	historyJobMu.Lock()
	historyJob = job
	historyJobMu.Unlock()
	if job.State == model.HistoryCleanupSucceeded || job.State == model.HistoryCleanupFailed {
		forgetHistoryCount()
	}
}

// StartHistoryCleanup starts deleting service history older than
// retentionDays in the background, then compacts the database as vacuumMode
// says: not at all, online, or while the dashboard restarts. Only one cleanup
// or maintenance runs at a time.
func StartHistoryCleanup(retentionDays int, vacuumMode string) (model.HistoryCleanupJob, error) {
	if !ValidHistoryRetentionDays(retentionDays) {
		return model.HistoryCleanupJob{}, ErrInvalidRetentionDays
	}
	switch vacuumMode {
	case model.HistoryVacuumModeNone, model.HistoryVacuumModeOnline, model.HistoryVacuumModeRestart:
	default:
		return model.HistoryCleanupJob{}, ErrInvalidVacuumMode
	}
	// Take the lock before reading the database: during a VACUUM the reads
	// below would wait for SQLite's busy timeout and then fail, and the
	// caller must learn that the database is busy instead.
	if !dbMaintenanceMu.TryLock() {
		return model.HistoryCleanupJob{}, ErrDatabaseBusy
	}
	locked := true
	defer func() {
		if locked {
			dbMaintenanceMu.Unlock()
		}
	}()
	available, err := serviceHistoryAvailable(context.Background())
	if err != nil {
		return model.HistoryCleanupJob{}, err
	}
	if !available {
		return model.HistoryCleanupJob{}, ErrServiceHistoryUnavailable
	}
	st, err := readDBFileStats(context.Background())
	if err != nil {
		return model.HistoryCleanupJob{}, err
	}
	dbPath := st.path
	if vacuumMode == model.HistoryVacuumModeRestart && !restartAvailable(dbPath) {
		return model.HistoryCleanupJob{}, ErrRestartUnavailable
	}
	job := model.HistoryCleanupJob{
		State:         model.HistoryCleanupDeleting,
		RetentionDays: retentionDays,
		Vacuum:        vacuumMode != model.HistoryVacuumModeNone,
		VacuumMode:    vacuumMode,
		StartedAt:     formatJobTime(time.Now()),
	}
	if !job.Vacuum {
		job.VacuumSkipped = model.HistoryVacuumNotRequested
	}
	if dbPath != "" {
		// The result of an earlier compaction while restarting is replaced,
		// or the next start would report it again.
		_ = os.Remove(vacuumMarkerPath(dbPath, vacuumResultFile))
	}
	setHistoryJob(job)
	locked = false // the worker owns the lock now
	go func() {
		if !runHistoryCleanup(job, dbPath) {
			dbMaintenanceMu.Unlock()
		}
	}()
	return job, nil
}

// historyWindowDelete deletes the rows of an id window that match the
// cleanup condition. The id range is a seek on the rowid, so the delete reads
// at most historyCleanupBatchSize rows however many rows the condition skips
// (the summaries kept longer, every row in the search for orphans) and
// however the indexes look.
const historyWindowDelete = "DELETE FROM service_histories WHERE id >= ? AND id < ? AND (%s)"

// deleteHistoryWindows runs the steps in one pass over the ids, from the
// lowest to the highest id at the start (later rows are newer than any
// cutoff), one short write transaction per window, with a pause in between
// for the other writers. progress receives the rows each window deleted.
func deleteHistoryWindows(ctx context.Context, steps []historyCleanupStep, progress func(int64)) error {
	cond, condArgs := historyCleanupCondition(steps)
	query := fmt.Sprintf(historyWindowDelete, cond)
	db := DB.WithContext(ctx)
	var lo, last sql.NullInt64
	if err := db.Raw(historyIDBoundsQuery).Row().Scan(&lo, &last); err != nil {
		return err
	}
	for lo.Valid && lo.Int64 <= last.Int64 {
		hi := lo.Int64 + historyCleanupBatchSize
		res := db.Exec(query, append([]any{lo.Int64, hi}, condArgs...)...)
		if res.Error != nil {
			return res.Error
		}
		pause := historyCleanupPause
		if res.RowsAffected > 0 {
			progress(res.RowsAffected)
		} else {
			// Nothing was written; let the writers in, but do not
			// wait as long.
			pause /= 10
		}
		// Skip the ids no row has (deleted earlier, or a jump in the
		// sequence) without stepping through them.
		if err := db.Raw("SELECT MIN(id) FROM service_histories WHERE id >= ?", hi).Row().Scan(&lo); err != nil {
			return err
		}
		time.Sleep(pause)
	}
	return nil
}

// failMaintenanceJob publishes job as failed with err.
func failMaintenanceJob(job model.HistoryCleanupJob, step string, err error) {
	if job.CompactOnly {
		log.Printf("NEZHA>> database compaction failed: %v", err)
	} else {
		log.Printf("NEZHA>> service history cleanup failed after deleting %d rows: %v", job.DeletedRows, err)
	}
	// The job, error included, is answered to the admin page: the SQLite
	// error text (paths, statements) only goes to the log, and the job names
	// the failed step, like the generic "database error" of the endpoints.
	job.State = model.HistoryCleanupFailed
	job.Error = historyJobError(job.DeletedRows, step)
	job.FinishedAt = formatJobTime(time.Now())
	setHistoryJob(job)
}

// runHistoryCleanup runs the job and reports whether it keeps
// dbMaintenanceMu: a job that restarts the dashboard holds it until exit.
func runHistoryCleanup(job model.HistoryCleanupJob, dbPath string) bool {
	ctx := context.Background()
	fail := func(step string, err error) { failMaintenanceJob(job, step, err) }
	before, err := readDBFileStats(ctx)
	if err != nil {
		fail("reading the database statistics failed", err)
		return false
	}
	if err := deleteHistoryWindows(ctx, historyCleanupSteps(time.Now(), job.RetentionDays), func(n int64) {
		job.DeletedRows += n
		setHistoryJob(job)
	}); err != nil {
		fail("deleting the rows failed", err)
		return false
	}
	return compactAfterJob(ctx, job, dbPath, before)
}

// compactAfterJob compacts the database as job.VacuumMode says, after the
// deletes of a cleanup or for a compaction alone, and reports whether the
// job keeps dbMaintenanceMu (a compaction while restarting).
func compactAfterJob(ctx context.Context, job model.HistoryCleanupJob, dbPath string, before dbFileStats) bool {
	fail := func(step string, err error) { failMaintenanceJob(job, step, err) }
	if job.VacuumMode == model.HistoryVacuumModeRestart {
		if err := requestVacuumOnRestart(job, dbPath, before.size()); err != nil {
			fail("the compaction could not be scheduled", err)
			return false
		}
		return true
	}

	if job.VacuumMode == model.HistoryVacuumModeOnline {
		st, err := readDBFileStats(ctx)
		if err != nil {
			fail("reading the database statistics failed", err)
			return false
		}
		if !vacuumHasSpace(st) {
			job.VacuumSkipped = model.HistoryVacuumInsufficientDisk
		} else {
			job.State = model.HistoryCleanupVacuuming
			setHistoryJob(job)
			if err := execVacuum(ctx); err != nil {
				fail("VACUUM failed", err)
				return false
			}
		}
	}

	if after, err := readDBFileStats(ctx); err == nil {
		job.FreedSize = max(before.size()-after.size(), 0)
	}
	job.State = model.HistoryCleanupSucceeded
	job.FinishedAt = formatJobTime(time.Now())
	setHistoryJob(job)
	if job.CompactOnly {
		log.Printf("NEZHA>> database compaction: freed %d bytes", job.FreedSize)
	} else {
		log.Printf("NEZHA>> service history cleanup: deleted %d rows older than %d days, freed %d bytes", job.DeletedRows, job.RetentionDays, job.FreedSize)
	}
	return false
}

// historyJobError is the error a failed job reports to the admin page: the
// rows already deleted and the failed step, the details are in the log.
func historyJobError(deletedRows int64, step string) string {
	return fmt.Sprintf("deleted %d rows, but %s; see the dashboard log for details", deletedRows, step)
}

// StartDatabaseCompaction compacts the database online or while the
// dashboard restarts, without deleting anything: it never runs the deletes
// of the history cleanup. It shares the job state and dbMaintenanceMu with
// the cleanup, and works whether or not service history is kept in SQLite.
func StartDatabaseCompaction(vacuumMode string) (model.HistoryCleanupJob, error) {
	if vacuumMode != model.HistoryVacuumModeOnline && vacuumMode != model.HistoryVacuumModeRestart {
		return model.HistoryCleanupJob{}, ErrInvalidCompactMode
	}
	if DB == nil {
		return model.HistoryCleanupJob{}, errors.New("the database is not open")
	}
	// As in StartHistoryCleanup, take the lock before reading the
	// database, so a request during a VACUUM learns that it is busy.
	if !dbMaintenanceMu.TryLock() {
		return model.HistoryCleanupJob{}, ErrDatabaseBusy
	}
	st, err := readDBFileStats(context.Background())
	if err != nil {
		dbMaintenanceMu.Unlock()
		return model.HistoryCleanupJob{}, err
	}
	dbPath := st.path
	if vacuumMode == model.HistoryVacuumModeRestart && !restartAvailable(dbPath) {
		dbMaintenanceMu.Unlock()
		return model.HistoryCleanupJob{}, ErrRestartUnavailable
	}
	state := model.HistoryCleanupVacuuming
	if vacuumMode == model.HistoryVacuumModeRestart {
		state = model.HistoryCleanupRestarting
	}
	job := model.HistoryCleanupJob{
		State:       state,
		CompactOnly: true,
		Vacuum:      true,
		VacuumMode:  vacuumMode,
		StartedAt:   formatJobTime(time.Now()),
	}
	if dbPath != "" {
		_ = os.Remove(vacuumMarkerPath(dbPath, vacuumResultFile))
	}
	setHistoryJob(job)
	go func() {
		if !compactAfterJob(context.Background(), job, dbPath, st) {
			dbMaintenanceMu.Unlock()
		}
	}()
	return job, nil
}

// vacuumHasSpace reports whether VACUUM can run: it writes the compacted copy
// (the used pages) to SQLite's temporary directory, and the rollback journal
// next to the database can grow to the size of the database. A free space
// that cannot be determined is not checked; a full disk (0 free) fails.
func vacuumHasSpace(st dbFileStats) bool {
	if free, ok := st.diskFree(); ok && free < st.size()+st.usedSize() {
		return false
	}
	if free, err := diskFreeFunc(os.TempDir()); err == nil && free < st.usedSize() {
		return false
	}
	return true
}
