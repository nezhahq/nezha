package singleton

import (
	"encoding/json"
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
		if err := m.db.Limit(dockerWatchLimit).Find(&saved).Error; err != nil {
			return err
		}
	}
	watches := make(map[dockerWatchKey]*dockerWatch, len(saved))
	var obsolete []model.DockerAlertState
	for _, row := range saved {
		a := rules[row.RuleID]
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
		if err := DB.Where("server_id = ? AND name IN ?", serverID, names).Delete(&model.DockerAlertState{}).Error; err != nil {
			log.Printf("NEZHA>> Cannot retire Docker alert targets: %v", err)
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

func (m *dockerMonitor) drop(k dockerWatchKey) {
	w := m.watches[k]
	if w.cancel != nil {
		w.cancel()
	}
	if w.stored {
		m.removed = append(m.removed, model.DockerAlertState{RuleID: k.rule, ServerID: k.server, Name: k.name})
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
		row := model.DockerAlertState{RuleID: k.rule, ServerID: k.server, Name: k.name}
		if w.durable() {
			row.Revision = w.rule.UpdatedAt.UnixNano()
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
			for _, r := range m.removed {
				if err := tx.Where("rule_id = ? AND server_id = ? AND name = ?", r.RuleID, r.ServerID, r.Name).Delete(&model.DockerAlertState{}).Error; err != nil {
					return err
				}
			}
			if len(changed) > 0 {
				return tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(changed, 80).Error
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
