package controller

import (
	"errors"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// Get database usage
// @Summary Get database usage
// @Security BearerAuth
// @Schemes
// @Description Size of the SQLite database, service history statistics, automatic retention setting and the state of the maintenance jobs: job is the last cleanup or compaction started from the admin page, auto_job the last daily automatic cleanup, each kept apart from the other. A failed job's error names the failed step; details are in the dashboard log. vacuum_recommended (omitted when false) says the maintenance skips a compaction that would lock the database too long; compacting once while restarting turns the database incremental and clears it. incremental_vacuum (omitted when false) reports that the database is in incremental auto_vacuum mode, where online compaction reclaims pages in short non-blocking batches. history_rows is reused for 30 s (until a cleanup finishes); a count that takes over 3 s is approximated from the row ids and history_rows_approximate is set. With retention_days, also estimates the rows a cleanup would delete and the space it would free.
// @Tags admin required
// @param retention_days query int false "Retention in days to estimate (1-3650)"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.DatabaseUsage]
// @Router /database/usage [get]
func getDatabaseUsage(c *gin.Context) (*model.DatabaseUsage, error) {
	days := 0
	if s := c.Query("retention_days"); s != "" {
		d, err := strconv.Atoi(s)
		if err != nil || !singleton.ValidHistoryRetentionDays(d) {
			return nil, localizeDatabaseError(singleton.ErrInvalidRetentionDays)
		}
		days = d
	}
	u, err := singleton.GetDatabaseUsage(c.Request.Context(), days)
	if err != nil {
		return nil, newGormError("%v", err)
	}
	return u, nil
}

// Clean up service history
// @Summary Clean up service history
// @Security BearerAuth
// @Schemes
// @Description Starts deleting service history older than retention_days in the background (15-minute summaries are kept for at least 30 days), then compacts the database as vacuum_mode says: none, online (incremental_vacuum in short batches when incremental_vacuum is true, otherwise full VACUUM now during which the dashboard does not answer) or restart (the dashboard restarts and compacts before it serves; needs restart_available, and is refused before anything is deleted when the disk is known to lack db_size + size_after of free space for the full VACUUM, whether or not incremental_vacuum is true). Without vacuum_mode, vacuum true means online. Poll GET /database/usage for the job state.
// @Tags admin required
// @Accept json
// @param request body model.HistoryCleanupRequest true "Cleanup request"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.HistoryCleanupJob]
// @Router /database/history-cleanup [post]
func startHistoryCleanup(c *gin.Context) (*model.HistoryCleanupJob, error) {
	var req model.HistoryCleanupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, err
	}
	job, err := singleton.StartHistoryCleanup(req.RetentionDays, req.VacuumModeOrDefault())
	if err != nil {
		return nil, localizeDatabaseError(err)
	}
	return &job, nil
}

// Compact the database
// @Summary Compact the database
// @Security BearerAuth
// @Schemes
// @Description Available when GET /database/usage returns compact_available. Compacts the SQLite database without deleting anything, as vacuum_mode says: online (incremental_vacuum in short batches when incremental_vacuum is true, otherwise full VACUUM now during which the dashboard does not answer) or restart (the dashboard restarts and compacts before it serves; needs restart_available). Full compaction turns the database to incremental auto_vacuum mode, which clears vacuum_recommended. The job has compact_only set; poll GET /database/usage for its state. Only one cleanup, compaction, maintenance or restore runs at a time.
// @Tags admin required
// @Accept json
// @param request body model.DatabaseCompactRequest true "Compaction request"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.HistoryCleanupJob]
// @Router /database/compact [post]
func startDatabaseCompaction(c *gin.Context) (*model.HistoryCleanupJob, error) {
	var req model.DatabaseCompactRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, err
	}
	job, err := singleton.StartDatabaseCompaction(req.VacuumMode)
	if err != nil {
		return nil, localizeDatabaseError(err)
	}
	return &job, nil
}

// Set automatic service history retention
// @Summary Set automatic service history retention
// @Security BearerAuth
// @Schemes
// @Description Sets how many days of SQLite service history are kept by the daily automatic cleanup (0 disables it; 7-3650 enables it). Updating the setting does not start a cleanup immediately; the next scheduled run applies it, and a running automatic cleanup stops after its current batch.
// @Tags admin required
// @Accept json
// @param request body model.HistoryRetentionRequest true "Retention request"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.HistoryRetentionResponse]
// @Router /database/history-retention [put]
func setHistoryRetention(c *gin.Context) (*model.HistoryRetentionResponse, error) {
	var req model.HistoryRetentionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, err
	}
	days, err := singleton.SetAutoHistoryRetentionDays(*req.RetentionDays)
	if err != nil {
		return nil, localizeDatabaseError(err)
	}
	return &model.HistoryRetentionResponse{RetentionDays: days}, nil
}

// databaseUserErrors are the errors of the database maintenance endpoints
// that are answered to the client, localized by localizeDatabaseError.
var databaseUserErrors = []error{
	singleton.ErrInvalidRetentionDays,
	singleton.ErrInvalidAutoRetentionDays,
	singleton.ErrServiceHistoryUnavailable,
	singleton.ErrInvalidVacuumMode,
	singleton.ErrInvalidCompactMode,
	singleton.ErrRestartVacuumInsufficientDisk,
	singleton.ErrRestartUnavailable,
	singleton.ErrDatabaseBusy,
}

// localizeDatabaseError returns the user-facing errors of the database
// maintenance endpoints through the gettext catalogue. Clients decide what to
// do from the response data (history_available, job.state), never from these
// texts. Any other error is an internal failure (config file write, file
// statistics, SQLite) whose text may name host paths; like updateConfig, it
// is logged and answered with the generic database error.
func localizeDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	if !slices.ContainsFunc(databaseUserErrors, func(target error) bool { return errors.Is(err, target) }) {
		return newGormError("%v", err)
	}
	l := singleton.Localizer
	if l == nil {
		return err
	}
	switch {
	case errors.Is(err, singleton.ErrInvalidRetentionDays):
		return l.ErrorT("retention days must be between %d and %d", model.HistoryCleanupMinRetentionDays, model.HistoryCleanupMaxRetentionDays)
	case errors.Is(err, singleton.ErrInvalidAutoRetentionDays):
		return l.ErrorT("auto cleanup retention days must be 0 or between %d and %d", model.AutoHistoryRetentionMinDays, model.HistoryCleanupMaxRetentionDays)
	case errors.Is(err, singleton.ErrServiceHistoryUnavailable):
		return l.ErrorT("service history is not stored in the SQLite database")
	case errors.Is(err, singleton.ErrInvalidVacuumMode):
		return l.ErrorT("vacuum mode must be none, online or restart")
	case errors.Is(err, singleton.ErrInvalidCompactMode):
		return l.ErrorT("vacuum mode must be online or restart")
	case errors.Is(err, singleton.ErrRestartVacuumInsufficientDisk):
		return l.ErrorT("not enough free disk space to compact the database while restarting; nothing was deleted")
	case errors.Is(err, singleton.ErrRestartUnavailable):
		return l.ErrorT("the dashboard cannot restart itself, so it cannot compact the database while restarting")
	case errors.Is(err, singleton.ErrDatabaseBusy):
		return l.ErrorT("another database cleanup or maintenance is in progress")
	}
	return err
}
