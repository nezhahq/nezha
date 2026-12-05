package model

// Retention bounds accepted by the service history cleanup, in days.
const (
	HistoryCleanupMinRetentionDays = 1
	// AutoHistoryRetentionMinDays is the lowest retention accepted when
	// automatic daily cleanup is enabled, so 7-day charts stay complete.
	AutoHistoryRetentionMinDays    = 7
	HistoryCleanupMaxRetentionDays = 3650
	// HistorySummaryMinRetentionDays is how long the 15-minute summaries
	// (server_id = 0) are kept whatever retention is chosen: the 30-day
	// availability bars are rebuilt from them at startup.
	HistorySummaryMinRetentionDays = 30
)

// ValidAutoHistoryRetentionDays reports whether days is accepted for automatic
// daily service history cleanup: 0 disables it; otherwise it must be between
// AutoHistoryRetentionMinDays and HistoryCleanupMaxRetentionDays.
func ValidAutoHistoryRetentionDays(days int) bool {
	return days == 0 || (days >= AutoHistoryRetentionMinDays && days <= HistoryCleanupMaxRetentionDays)
}

// Who started a service history cleanup or compaction job.
const (
	HistoryCleanupTriggerManual = "manual"
	HistoryCleanupTriggerAuto   = "auto"
)

// States of a service history cleanup job.
const (
	HistoryCleanupIdle      = "idle"
	HistoryCleanupDeleting  = "deleting"
	HistoryCleanupVacuuming = "vacuuming"
	// HistoryCleanupRestarting: the rows are deleted and the dashboard is
	// restarting to compact the database before it serves again.
	HistoryCleanupRestarting = "restarting"
	HistoryCleanupSucceeded  = "succeeded"
	HistoryCleanupFailed     = "failed"
)

// How a cleanup compacts the database.
const (
	HistoryVacuumModeNone   = "none"
	HistoryVacuumModeOnline = "online"
	// HistoryVacuumModeRestart compacts while the dashboard restarts, before
	// it opens HTTP and gRPC, so no request meets the locked database.
	HistoryVacuumModeRestart = "restart"
)

// Why a compaction mode is recommended.
const (
	// HistoryVacuumReasonShort: online compaction is expected to be short.
	HistoryVacuumReasonShort = "short"
	// HistoryVacuumReasonLong: online compaction is expected to outlast the
	// threshold, so compacting while restarting is recommended.
	HistoryVacuumReasonLong = "long"
	// HistoryVacuumReasonRestartUnavailable: online compaction is expected to
	// be long, but the dashboard cannot restart itself.
	HistoryVacuumReasonRestartUnavailable = "restart_unavailable"
	// HistoryVacuumReasonIncremental: the database is already in incremental
	// auto_vacuum mode, so online reclamation frees pages in short batches
	// without locking the dashboard or requiring a restart.
	HistoryVacuumReasonIncremental = "incremental"
)

// Reasons for a cleanup job not to compact the database.
const (
	HistoryVacuumNotRequested     = "not_requested"
	HistoryVacuumInsufficientDisk = "insufficient_disk"
)

// DatabaseUsage reports the size of the SQLite database and, for a given
// retention, how much the service history cleanup would remove. Sizes are in
// bytes, times are RFC 3339 strings ("" when unknown).
type DatabaseUsage struct {
	// DBSize is page_count * page_size, plus the -wal file if there is one.
	DBSize int64 `json:"db_size"`
	// FreePagesSize is the space VACUUM can give back right now.
	FreePagesSize int64 `json:"free_pages_size"`
	// DiskFree is the free space of the file system holding the database.
	// It is only meaningful when DiskFreeKnown is true.
	DiskFree int64 `json:"disk_free"`
	// DiskFreeKnown tells a full disk (DiskFree 0, compacting is refused)
	// from a free space the file system does not report (DiskFree 0, not
	// checked). Both used to be a bare 0, so clients could not refuse to
	// compact on a full disk.
	DiskFreeKnown bool `json:"disk_free_known"`
	// HistoryAvailable is false when service history is not kept in SQLite
	// (TSDB enabled); the cleanup is unavailable then.
	HistoryAvailable bool `json:"history_available"`
	// RestartAvailable is true when the dashboard runs under systemd or in a
	// container and can restart itself (the supervisor's restart policy
	// itself cannot be seen); compacting while restarting needs it.
	RestartAvailable bool `json:"restart_available"`
	// VacuumRecommended is true when the database has enough free pages to
	// compact but is not in incremental auto_vacuum mode, and a full VACUUM
	// is expected to lock it too long for the periodic maintenance to run it
	// online. A compaction while restarting (once) fixes both. Omitted when
	// false; computed from the current state on every request.
	VacuumRecommended bool `json:"vacuum_recommended,omitempty"`
	// CompactAvailable is always true: it tells clients that this dashboard
	// has POST /database/compact. Dashboards without it omit the field.
	CompactAvailable bool `json:"compact_available,omitempty"`
	// IncrementalVacuum is true when SQLite auto_vacuum is INCREMENTAL, so
	// online reclamation runs in short non-blocking batches instead of a full
	// VACUUM. Omitted when false.
	IncrementalVacuum bool `json:"incremental_vacuum,omitempty"`
	// AutoRetentionDays is the configured daily automatic service history
	// cleanup retention in days (0 means disabled). Always serialized so
	// clients can distinguish dashboards that support this setting.
	AutoRetentionDays int   `json:"auto_retention_days"`
	HistoryRows       int64 `json:"history_rows"`
	// HistoryRowsApproximate is true when counting the rows timed out and
	// HistoryRows was approximated from the ids.
	HistoryRowsApproximate bool   `json:"history_rows_approximate,omitempty"`
	HistoryOldestAt        string `json:"history_oldest_at"`
	// Estimate is present when retention_days was given and history is available.
	Estimate *HistoryCleanupEstimate `json:"estimate,omitempty"`
	// Job is the last (or running) job started from the admin page: a
	// cleanup or a compaction, including the result of a compaction run
	// while the dashboard restarted.
	Job HistoryCleanupJob `json:"job"`
	// AutoJob is the last (or running) daily automatic cleanup, idle until
	// one ran since the dashboard started. It is kept apart from Job, so
	// neither replaces the result of the other. Always serialized; older
	// dashboards, which report the automatic cleanup in Job, lack it.
	AutoJob HistoryCleanupJob `json:"auto_job"`
}

type HistoryCleanupEstimate struct {
	RetentionDays int   `json:"retention_days"`
	DeletableRows int64 `json:"deletable_rows"`
	// EstimatedFreeSize is the expected shrink of the file after cleanup and compaction.
	EstimatedFreeSize int64 `json:"estimated_free_size"`
	// VacuumRequiredSize is the free disk space an online VACUUM needs after
	// the cleanup, or 0 when the database is already in incremental mode and
	// online reclamation works in place. A compaction while restarting is
	// always a full VACUUM and needs db_size + size_after whatever the mode.
	VacuumRequiredSize int64 `json:"vacuum_required_size"`
	// Approximate is true when the row count timed out and was approximated.
	Approximate bool `json:"approximate"`
	// SizeAfter is the expected database size after cleanup and compaction.
	SizeAfter int64 `json:"size_after"`
	// OnlineVacuumSeconds is the expected duration of an online VACUUM, in
	// which the dashboard does not answer (at least 1 for a full VACUUM; 0 for
	// an incremental database, which reclaims pages in short batches without
	// stalling requests).
	OnlineVacuumSeconds int `json:"online_vacuum_seconds"`
	// RestartDowntimeSeconds is the expected time the dashboard is down when
	// compacting while restarting.
	RestartDowntimeSeconds int    `json:"restart_downtime_seconds"`
	RecommendedVacuumMode  string `json:"recommended_vacuum_mode"`
	RecommendationReason   string `json:"recommendation_reason"`
}

// HistoryCleanupJob is the state of the last (or running) cleanup or
// compaction since the dashboard started.
type HistoryCleanupJob struct {
	State string `json:"state"`
	// Trigger tells whether the job was started manually ("manual") or by the
	// daily automatic cleanup ("auto"). Empty on idle jobs or older dashboards.
	Trigger string `json:"trigger,omitempty"`
	// CompactOnly marks a compaction started by POST /database/compact,
	// which deletes nothing. Omitted for a history cleanup.
	CompactOnly   bool `json:"compact_only,omitempty"`
	RetentionDays int  `json:"retention_days"`
	// Vacuum is VacuumMode != "none", kept for older clients.
	Vacuum        bool   `json:"vacuum"`
	VacuumMode    string `json:"vacuum_mode"`
	DeletedRows   int64  `json:"deleted_rows"`
	FreedSize     int64  `json:"freed_size"`
	VacuumSkipped string `json:"vacuum_skipped"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at"`
	// Error names the failed step of a failed job (and the rows a cleanup
	// had already deleted); the error itself is only in the dashboard log.
	Error string `json:"error"`
}

type HistoryCleanupRequest struct {
	RetentionDays int `json:"retention_days"`
	// VacuumMode is none, online or restart. Without it, Vacuum chooses
	// online (true) or none (false), as older clients send.
	VacuumMode string `json:"vacuum_mode,omitempty"`
	Vacuum     bool   `json:"vacuum,omitempty"`
}

// DatabaseCompactRequest starts a compaction alone. VacuumMode is online or
// restart; nothing is deleted.
type DatabaseCompactRequest struct {
	VacuumMode string `json:"vacuum_mode"`
}

// HistoryRetentionRequest configures automatic daily service history cleanup.
// RetentionDays is 0 to disable, or between 7 and 3650 to enable.
type HistoryRetentionRequest struct {
	RetentionDays *int `json:"retention_days" binding:"required"`
}

// HistoryRetentionResponse returns the persisted automatic cleanup retention.
type HistoryRetentionResponse struct {
	RetentionDays int `json:"retention_days"`
}

// VacuumModeOrDefault returns the requested mode, or the one the older
// vacuum flag stands for.
func (r HistoryCleanupRequest) VacuumModeOrDefault() string {
	if r.VacuumMode != "" {
		return r.VacuumMode
	}
	if r.Vacuum {
		return HistoryVacuumModeOnline
	}
	return HistoryVacuumModeNone
}
