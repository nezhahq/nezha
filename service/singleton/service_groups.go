package singleton

import (
	"maps"
	"sync"

	"github.com/nezhahq/nezha/model"
)

// The index is immutable once published. Group writes invalidate it after
// commit. Check live ownership separately, including during server transfers.
type serviceGroup struct {
	owner   uint64
	members map[uint64]model.ServerGroupServer
}

var serviceGroups struct {
	sync.Mutex
	index map[uint64]serviceGroup
}

func InvalidateServiceGroups() {
	serviceGroups.Lock()
	serviceGroups.index = nil
	serviceGroups.Unlock()
}

func serviceGroupIndex() map[uint64]serviceGroup {
	serviceGroups.Lock()
	defer serviceGroups.Unlock()
	if serviceGroups.index != nil || DB == nil {
		return serviceGroups.index
	}
	var groups []model.ServerGroup
	if DB.Select("id", "user_id").Find(&groups).Error != nil {
		return nil
	}
	var rows []model.ServerGroupServer
	if DB.Select("server_group_id", "server_id", "user_id").Find(&rows).Error != nil {
		return nil
	}
	index := make(map[uint64]serviceGroup, len(groups))
	for _, group := range groups {
		index[group.ID] = serviceGroup{owner: group.UserID, members: make(map[uint64]model.ServerGroupServer)}
	}
	for _, row := range rows {
		if group, ok := index[row.ServerGroupId]; ok {
			group.members[row.ServerId] = row
		}
	}
	serviceGroups.index = index
	return index
}

func activeServiceMember(owner uint64, row model.ServerGroupServer) bool {
	if ServerShared == nil {
		return false
	}
	server, _ := ServerShared.Get(row.ServerId)
	return row.InForce(server) && (owner == server.GetUserID() || model.OwnerIsAdminLookup != nil && model.OwnerIsAdminLookup(owner))
}

// ServiceSelectedServers is the union of explicit targets and live groups.
// For a static service the caller can iterate the existing read-only map.
func ServiceSelectedServers(service *model.Service) map[uint64]bool {
	if len(service.ServerGroupIDs) == 0 {
		return service.SkipServers
	}
	selected := make(map[uint64]bool, len(service.SkipServers))
	maps.Copy(selected, service.SkipServers)
	index := serviceGroupIndex()
	for _, id := range service.ServerGroupIDs {
		group := index[id]
		if group.owner != service.UserID {
			continue
		}
		for serverID, row := range group.members {
			if activeServiceMember(service.UserID, row) {
				selected[serverID] = true
			}
		}
	}
	return selected
}

// ServiceCoversServer avoids expanding every group for each individual report.
func ServiceCoversServer(service *model.Service, serverID uint64) bool {
	switch service.Cover {
	case model.ServiceCoverAll:
		return !service.SkipServers[serverID]
	case model.ServiceCoverIgnoreAll:
		if service.SkipServers[serverID] {
			return true
		}
		if len(service.ServerGroupIDs) == 0 {
			return false
		}
		index := serviceGroupIndex()
		for _, id := range service.ServerGroupIDs {
			group := index[id]
			if row, ok := group.members[serverID]; ok && group.owner == service.UserID && activeServiceMember(service.UserID, row) {
				return true
			}
		}
	}
	return false
}
