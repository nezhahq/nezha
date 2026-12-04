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
// @Description Size of the SQLite database, service history statistics and the state of the history cleanup. vacuum_recommended (omitted when false) says the maintenance skips a compaction that would lock the database too long; compacting once while restarting turns the database incremental and clears it. history_rows is reused for 30 s (until a cleanup finishes); a count that takes over 3 s is approximated from the row ids and history_rows_approximate is set. With retention_days, also estimates the rows a cleanup would delete and the space it would free.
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
// @Description Starts deleting service history older than retention_days in the background (15-minute summaries are kept for at least 30 days), then compacts the database as vacuum_mode says: none, online (VACUUM now; the dashboard does not answer meanwhile) or restart (the dashboard restarts and compacts before it serves; needs restart_available). Without vacuum_mode, vacuum true means online. Poll GET /database/usage for the job state.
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

// databaseUserErrors are the errors of the database maintenance endpoints
// that are answered to the client, localized by localizeDatabaseError.
var databaseUserErrors = []error{
	singleton.ErrInvalidRetentionDays,
	singleton.ErrServiceHistoryUnavailable,
	singleton.ErrInvalidVacuumMode,
	singleton.ErrInvalidCompactMode,
	singleton.ErrRestartUnavailable,
	singleton.ErrDatabaseBusy,
}

// Compact the database
// @Summary Compact the database
// @Security BearerAuth
// @Schemes
// @Description Available when GET /database/usage returns compact_available. Compacts the SQLite database without deleting anything, as vacuum_mode says: online (VACUUM now; the dashboard does not answer meanwhile) or restart (the dashboard restarts and compacts before it serves; needs restart_available). The database is turned to incremental auto_vacuum mode, which clears vacuum_recommended. The job has compact_only set; poll GET /database/usage for its state. Only one cleanup, compaction, maintenance or restore runs at a time.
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

// localizeDatabaseError returns the user-facing errors of the database
// maintenance endpoints through the gettext catalogue. Clients decide what to
// do from the response data (history_available, job.state), never from these
// texts. Any other error is an internal failure (SQLite, file statistics)
// whose text is not meant for clients; like updateConfig, it is logged and
// answered with the generic database error.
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
	case errors.Is(err, singleton.ErrServiceHistoryUnavailable):
		return l.ErrorT("service history is not stored in the SQLite database")
	case errors.Is(err, singleton.ErrInvalidVacuumMode):
		return l.ErrorT("vacuum mode must be none, online or restart")
	case errors.Is(err, singleton.ErrInvalidCompactMode):
		return l.ErrorT("vacuum mode must be online or restart")
	case errors.Is(err, singleton.ErrRestartUnavailable):
		return l.ErrorT("the dashboard cannot restart itself, so it cannot compact the database while restarting")
	case errors.Is(err, singleton.ErrDatabaseBusy):
		return l.ErrorT("another database cleanup or maintenance is in progress")
	}
	return err
}
