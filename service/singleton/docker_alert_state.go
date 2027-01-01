package singleton

import (
	"encoding/json"
	"errors"
	"log"
	"slices"

	"github.com/nezhahq/nezha/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Reload identities and per-channel receipts, never elapsed time. A missing
// target must still be absent for a complete fresh window after startup.
func (m *dockerMonitor) restore(rules map[uint64]*model.AlertRule) error {
	var saved []model.DockerAlertState
	if m.db != nil {
		if len(m.removed) > 0 {
			if err := m.db.Transaction(m.deleteRemoved); err != nil {
				return err
			}
			m.removed = nil
		}
		if err := m.db.Limit(dockerWatchLimit).Find(&saved).Error; err != nil {
			return err
		}
	}
	// The rule snapshot can predate both cleanup and publication of a
	// narrower rule. Never admit or discard rows against that stale snapshot.
	if m == &dockerAlerts {
		AlertsLock.RLock()
		defer AlertsLock.RUnlock()
		n := 0
		for _, a := range Alerts {
			if a != nil && a.Enabled() && a.ValidDockerRule() {
				if rules[a.ID] != a {
					return errors.New("Docker alert rules changed during restore")
				}
				n++
			}
		}
		if n != len(rules) {
			return errors.New("Docker alert rules changed during restore")
		}
	}
	watches := make(map[dockerWatchKey]*dockerWatch, len(saved))
	var obsolete []model.DockerAlertState
	for _, row := range saved {
		a := rules[row.RuleID]
		if a != nil && row.Revision > a.UpdatedAt.UnixNano() {
			return errors.New("Docker alert rule publication pending")
		}
		if a == nil || row.Revision != a.UpdatedAt.UnixNano() {
			obsolete = append(obsolete, row)
			continue
		}
		w := &dockerWatch{
			rule: a, owner: row.Owner, id: row.ContainerID, notifiedID: row.NotifiedID, stored: true,
			active: row.Active, partial: row.Partial, sending: row.Sending,
		}
		if row.Receipts != "" {
			if err := json.Unmarshal([]byte(row.Receipts), &w.receipts); err != nil {
				return err
			}
		}
		watches[dockerWatchKey{row.RuleID, row.ServerID, row.Name}] = w
	}
	m.watches, m.removed = watches, obsolete
	return nil
}

// A confirmed removal can be followed immediately by a dashboard restart,
// even before the first scheduled scan. Do not revive a retired target.
func retireDockerTargets(serverID uint64, names []string) {
	if len(names) == 0 {
		return
	}
	m := &dockerAlerts
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watches == nil && DB != nil {
		for _, name := range names {
			m.removed = append(m.removed, model.DockerAlertState{ServerID: serverID, Name: name})
		}
		if err := DB.Transaction(m.deleteRemoved); err != nil {
			log.Printf("NEZHA>> Cannot retire Docker alert targets: %v", err)
		} else {
			m.removed = nil
		}
		return
	}
	for k := range m.watches {
		if k.server == serverID && slices.Contains(names, k.name) {
			m.drop(k)
		}
	}
	m.flush()
}

func (m *dockerMonitor) deleteRemoved(tx *gorm.DB) error {
	for _, r := range m.removed {
		q := tx.Where("server_id = ? AND name = ?", r.ServerID, r.Name)
		// An explicit retirement before restore applies to all rules. A scan
		// can only remove the precise revision it observed.
		if r.RuleID != 0 {
			q = q.Where("rule_id = ? AND revision = ?", r.RuleID, r.Revision)
		}
		if err := q.Delete(&model.DockerAlertState{}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (m *dockerMonitor) drop(k dockerWatchKey) {
	w := m.watches[k]
	if w.cancel != nil {
		w.cancel()
	}
	if w.stored {
		m.removed = append(m.removed, model.DockerAlertState{RuleID: k.rule, ServerID: k.server, Name: k.name, Revision: w.rule.UpdatedAt.UnixNano()})
	}
	delete(m.watches, k)
}

func (w *dockerWatch) durable() bool {
	return w.active || w.partial || w.rule.Rules[0].Docker.Kind == "missing" && w.id != ""
}

// Called by the monitor and on delivery completion under the same lock.
// No database writes during normal polling unless durable state changes.
func (m *dockerMonitor) flush() {
	if m.db == nil {
		return
	}
	var changed []model.DockerAlertState
	var cleared []*dockerWatch
	for k, w := range m.watches {
		if !w.dirty {
			continue
		}
		row := model.DockerAlertState{RuleID: k.rule, ServerID: k.server, Name: k.name, Revision: w.rule.UpdatedAt.UnixNano()}
		if w.durable() {
			row.Owner = w.owner
			row.ContainerID, row.NotifiedID = w.id, w.notifiedID
			row.Active, row.Partial, row.Sending = w.active, w.partial, w.sending
			if len(w.receipts) > 0 {
				data, err := json.Marshal(w.receipts)
				if err != nil {
					log.Printf("NEZHA>> Docker receipt encoding failed: %v", err)
					return
				}
				row.Receipts = string(data)
			}
			changed = append(changed, row)
		} else if w.stored {
			m.removed = append(m.removed, row)
			w.stored = false
		}
		cleared = append(cleared, w)
	}
	if len(changed)+len(m.removed) > 0 {
		err := m.db.Transaction(func(tx *gorm.DB) error {
			if err := m.deleteRemoved(tx); err != nil {
				return err
			}
			if len(changed) > 0 {
				upsert := clause.OnConflict{UpdateAll: true}
				upsert.Where.Exprs = []clause.Expression{gorm.Expr("revision <= excluded.revision")}
				return tx.Clauses(upsert).CreateInBatches(changed, 80).Error
			}
			return nil
		})
		if err != nil {
			log.Printf("NEZHA>> Cannot save Docker alert state: %v", err)
			return
		}
		m.removed = nil
	}
	for _, w := range cleared {
		w.stored = w.durable()
		w.dirty = false
	}
}
