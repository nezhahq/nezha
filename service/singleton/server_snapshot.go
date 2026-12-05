package singleton

import (
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

// ServerSnapshotStateInterval is how often the state of a reporting server is
// persisted at most. Disconnects and graceful shutdowns write it right away;
// this only bounds what an abnormal exit loses.
const ServerSnapshotStateInterval = 5 * time.Minute

// serverSnapshotBatchSize keeps a batched upsert well below SQLite's limit of
// bound parameters.
const serverSnapshotBatchSize = 200

// ServerSnapshotWriter persists server runtime snapshots (model.ServerSnapshot)
// in batches. Report handlers only mark servers dirty; the writes happen on
// Flush, which runs periodically and on graceful shutdown.
type ServerSnapshotWriter struct {
	flushMu sync.Mutex // serializes Flush
	mu      sync.Mutex // guards the maps
	dirty   map[uint64]struct{}
	// lastState is when a state report of the server last marked it dirty.
	lastState map[uint64]time.Time
}

var ServerSnapshotShared = NewServerSnapshotWriter()

// transferBaselineMu serializes everything that reads or persists the transfer
// snapshots (PrevTransferIn/Out) apart from state reports: the hourly traffic
// record, snapshot writes and host reports, whose Agent restart handling
// records traffic and resets them. A snapshot write can therefore neither
// persist snapshots whose traffic is not recorded yet, nor replace newer ones
// with what it read before a record committed.
var transferBaselineMu sync.Mutex

// ApplyHostReport applies a host report of the server, recording the traffic
// of an Agent restart together with its snapshot.
func ApplyHostReport(server *model.Server, host *model.Host) (model.HostReportResult, error) {
	transferBaselineMu.Lock()
	defer transferBaselineMu.Unlock()
	return server.RuntimeHandle().ApplyHostReportWithRuntime(host, time.Now(), PersistHostRestart(server))
}

func NewServerSnapshotWriter() *ServerSnapshotWriter {
	return &ServerSnapshotWriter{dirty: make(map[uint64]struct{}), lastState: make(map[uint64]time.Time)}
}

// MarkDirty schedules the server's snapshot for the next Flush.
func (w *ServerSnapshotWriter) MarkDirty(serverID uint64) {
	w.mu.Lock()
	w.dirty[serverID] = struct{}{}
	w.mu.Unlock()
}

// ObserveState schedules the server's snapshot after a state report, at most
// once per ServerSnapshotStateInterval.
func (w *ServerSnapshotWriter) ObserveState(serverID uint64, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if last, ok := w.lastState[serverID]; ok && at.Sub(last) < ServerSnapshotStateInterval && !at.Before(last) {
		return
	}
	w.lastState[serverID] = at
	w.dirty[serverID] = struct{}{}
}

// Forget drops the bookkeeping of deleted servers.
func (w *ServerSnapshotWriter) Forget(serverIDs []uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range serverIDs {
		delete(w.dirty, id)
		delete(w.lastState, id)
	}
}

// Flush writes the snapshots of the dirty servers, or of all servers if all is
// set (graceful shutdown), in batched transactions. Servers whose write fails
// stay dirty.
func (w *ServerSnapshotWriter) Flush(all bool) {
	if DB == nil || ServerShared == nil {
		return
	}
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	transferBaselineMu.Lock()
	defer transferBaselineMu.Unlock()
	w.mu.Lock()
	dirty := w.dirty
	w.dirty = make(map[uint64]struct{})
	w.mu.Unlock()

	var servers []*model.Server
	if all {
		for _, s := range ServerShared.GetList() {
			servers = append(servers, s)
		}
	} else {
		for id := range dirty {
			if s, ok := ServerShared.Get(id); ok && s != nil {
				servers = append(servers, s)
			}
		}
	}
	rows := make([]model.ServerSnapshot, 0, len(servers))
	for _, s := range servers {
		if row, ok := serverSnapshotRow(s); ok {
			rows = append(rows, row)
		}
	}
	err := DB.Transaction(func(tx *gorm.DB) error { return upsertServerSnapshots(tx, rows) })
	if err == nil {
		return
	}
	log.Printf("NEZHA>> Failed to persist server snapshots in one batch, persisting them per server: %v", err)
	// A server whose snapshot cannot be written must not hold back the others.
	for _, row := range rows {
		if err := upsertServerSnapshots(DB, []model.ServerSnapshot{row}); err != nil {
			log.Printf("NEZHA>> Failed to persist the snapshot of server %d: %v", row.ServerID, err)
			w.MarkDirty(row.ServerID)
		}
	}
}

// FlushServerSnapshots is the periodic flush entry.
func FlushServerSnapshots() {
	ServerSnapshotShared.Flush(false)
}

// serverSnapshotRow captures the server's runtime state. Servers without any
// change since startup (revision zero) have nothing new to persist.
func serverSnapshotRow(s *model.Server) (model.ServerSnapshot, bool) {
	runtime := s.RuntimeSnapshot()
	if runtime.Revision == 0 {
		return model.ServerSnapshot{}, false
	}
	return buildServerSnapshot(s.ID, runtime), true
}

func buildServerSnapshot(serverID uint64, runtime model.RuntimeSnapshot) model.ServerSnapshot {
	row := model.ServerSnapshot{
		ServerID:        serverID,
		CountryCode:     runtime.CountryCode,
		PrevTransferIn:  clampToInt64(runtime.PrevTransferInSnapshot),
		PrevTransferOut: clampToInt64(runtime.PrevTransferOutSnapshot),
		Revision:        runtime.Revision,
		UpdatedAt:       time.Now().UTC(),
	}
	if runtime.Host != nil {
		if b, err := json.Marshal(runtime.Host); err == nil {
			row.Host = string(b)
		}
	}
	if runtime.State != nil {
		// The transfer totals are limited like the snapshots taken from them,
		// so that the traffic between them stays the same or shrinks, never
		// grows, through a restore.
		state := *runtime.State
		state.NetInTransfer = clampToInt64(state.NetInTransfer)
		state.NetOutTransfer = clampToInt64(state.NetOutTransfer)
		if b, err := json.Marshal(&state); err == nil {
			row.State = string(b)
		}
	}
	return row
}

// clampToInt64 keeps a counter within what SQLite stores: database/sql
// refuses uint64 values with the high bit set.
func clampToInt64(v uint64) uint64 {
	return min(v, math.MaxInt64)
}

// upsertServerSnapshots writes rows, replacing only stored rows with a lower
// revision: a snapshot read before a newer one was written is dropped.
func upsertServerSnapshots(tx *gorm.DB, rows []model.ServerSnapshot) error {
	for start := 0; start < len(rows); start += serverSnapshotBatchSize {
		batch := rows[start:min(start+serverSnapshotBatchSize, len(rows))]
		var sql strings.Builder
		sql.WriteString("INSERT INTO server_snapshots (server_id, host, state, country_code, prev_transfer_in, prev_transfer_out, revision, updated_at) VALUES ")
		args := make([]any, 0, len(batch)*8)
		for i, r := range batch {
			if i > 0 {
				sql.WriteString(", ")
			}
			sql.WriteString("(?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args, r.ServerID, r.Host, r.State, r.CountryCode, r.PrevTransferIn, r.PrevTransferOut, r.Revision, r.UpdatedAt)
		}
		sql.WriteString(" ON CONFLICT(server_id) DO UPDATE SET host = excluded.host, state = excluded.state, country_code = excluded.country_code," +
			" prev_transfer_in = excluded.prev_transfer_in, prev_transfer_out = excluded.prev_transfer_out," +
			" revision = excluded.revision, updated_at = excluded.updated_at" +
			" WHERE excluded.revision > server_snapshots.revision")
		if err := tx.Exec(sql.String(), args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// PersistHostRestart records the traffic of an Agent that restarted together
// with the snapshot of its reset runtime state, in one transaction: if only the
// transfer were written, a restart would restore the snapshot from before the
// Agent restarted and record the same traffic again on its next report.
func PersistHostRestart(server *model.Server) func(model.Transfer, model.RuntimeSnapshot) error {
	return func(transfer model.Transfer, reset model.RuntimeSnapshot) error {
		if DB == nil {
			return PersistTransfer(transfer)
		}
		row := buildServerSnapshot(server.ID, reset)
		return DB.Transaction(func(tx *gorm.DB) error {
			if transfer.In != 0 || transfer.Out != 0 {
				if err := tx.Create(&transfer).Error; err != nil {
					return err
				}
			}
			return upsertServerSnapshots(tx, []model.ServerSnapshot{row})
		})
	}
}

// loadServerSnapshots returns the persisted snapshots by server and seeds the
// revision counter above every stored revision.
func loadServerSnapshots() map[uint64]model.ServerSnapshot {
	var rows []model.ServerSnapshot
	if err := DB.Find(&rows).Error; err != nil {
		log.Printf("NEZHA>> Failed to load server snapshots: %v", err)
		return nil
	}
	snapshots := make(map[uint64]model.ServerSnapshot, len(rows))
	for _, r := range rows {
		model.SeedServerSnapshotRevision(r.Revision)
		snapshots[r.ServerID] = r
	}
	return snapshots
}

// restoreServerSnapshot shows the last known data of a server that has not
// reported since the dashboard started. The transfer snapshots come with the
// state they were taken with, so traffic already recorded is not recorded
// again (see TransferDeltaAndAdvance).
func restoreServerSnapshot(s *model.Server, row model.ServerSnapshot) {
	var host model.Host
	var state model.HostState
	if row.Host != "" {
		if err := json.Unmarshal([]byte(row.Host), &host); err != nil {
			log.Printf("NEZHA>> Failed to restore the host of server %d: %v", s.ID, err)
			return
		}
	}
	if row.State != "" {
		if err := json.Unmarshal([]byte(row.State), &state); err != nil {
			log.Printf("NEZHA>> Failed to restore the state of server %d: %v", s.ID, err)
			return
		}
	}
	s.Host = &host
	s.State = &state
	s.GeoIP = &model.GeoIP{CountryCode: row.CountryCode}
	s.PrevTransferInSnapshot = row.PrevTransferIn
	s.PrevTransferOutSnapshot = row.PrevTransferOut
}

// DeleteServerSnapshots removes the snapshots of deleted servers, after the
// servers themselves are gone. A failure only leaves rows that are never
// restored (server IDs are not reused) and that PruneServerSnapshots removes.
func DeleteServerSnapshots(serverIDs []uint64) {
	if DB == nil || len(serverIDs) == 0 {
		return
	}
	if err := DB.Where("server_id IN (?)", serverIDs).Delete(&model.ServerSnapshot{}).Error; err != nil {
		log.Printf("NEZHA>> Failed to delete server snapshots: %v", err)
	}
}

// PruneServerSnapshots removes snapshots left by servers deleted while a write
// for them was in flight.
func PruneServerSnapshots() {
	if DB == nil {
		return
	}
	if err := DB.Where("server_id NOT IN (SELECT `id` FROM servers)").Delete(&model.ServerSnapshot{}).Error; err != nil {
		log.Printf("NEZHA>> Failed to prune server snapshots: %v", err)
	}
}
