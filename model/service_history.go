package model

import (
	"time"

	"gorm.io/gorm"
)

// LegacyServiceHistoryCompositeIndex is the four-column index of earlier
// releases (columns created_at, service_id, server_id, avg_delay in field
// order). The (service_id, created_at) and (server_id, created_at) indexes
// serve the chart queries it was meant for, so migration drops it.
const LegacyServiceHistoryCompositeIndex = "idx_server_id_created_at_service_id_avg_delay"

type ServiceHistory struct {
	ID        uint64    `gorm:"primaryKey" json:"id,omitempty"`
	CreatedAt time.Time `gorm:"index;<-:create;index:idx_service_histories_service_id_created_at,priority:2;index:idx_service_histories_server_id_created_at,priority:2" json:"created_at,omitempty"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updated_at,omitempty"`
	ServiceID uint64    `gorm:"index:idx_service_histories_service_id_created_at,priority:1" json:"service_id,omitempty"`
	ServerID  uint64    `gorm:"index:idx_service_histories_server_id_created_at,priority:1" json:"server_id,omitempty"`
	AvgDelay  float64   `json:"avg_delay,omitempty"` // 平均延迟，毫秒
	Up        uint64    `json:"up,omitempty"`        // 检查状态良好计数
	Down      uint64    `json:"down,omitempty"`      // 检查状态异常计数
	Data      string    `json:"data,omitempty"`
}

// AfterFind replaces a non-finite delay stored by a release that predates
// FiniteStateValue; one such row fails every JSON response built from it.
func (h *ServiceHistory) AfterFind(tx *gorm.DB) error {
	h.AvgDelay = FiniteStateValue(h.AvgDelay)
	return nil
}
