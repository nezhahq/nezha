package model

import "time"

// ServerSnapshot persists the last known runtime data of a server that only
// lives in memory otherwise (Host, State, the country code and the transfer
// snapshots used for traffic accounting), so that it can be shown again after
// the dashboard restarts, before the Agent reports again. IP addresses are not
// persisted.
//
// Revision orders the writes: an update only replaces a row with a lower
// revision, so a snapshot taken earlier can never overwrite a later one.
type ServerSnapshot struct {
	ServerID    uint64 `gorm:"primaryKey;autoIncrement:false"`
	Host        string // JSON of Host
	State       string // JSON of HostState
	CountryCode string
	// The transfer snapshots are unsigned 64-bit counters stored with the
	// same 64 bits as SQLite's signed integers (database/sql refuses uint64
	// values with the high bit set); convert them back with uint64().
	PrevTransferIn  int64
	PrevTransferOut int64
	// LastActive is the time of the last accepted report, restored as the
	// server's last report time; zero if it had not reported.
	LastActive time.Time
	Revision   uint64
	UpdatedAt  time.Time `gorm:"autoUpdateTime:false"`
}
