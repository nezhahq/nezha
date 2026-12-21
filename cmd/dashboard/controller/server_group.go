package controller

import (
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// List server group
// @Summary List server group
// @Schemes
// @Description List server group
// @Security BearerAuth
// @Tags common
// @Produce json
// @Success 200 {object} model.CommonResponse[[]model.ServerGroupResponseItem]
// @Router /server-group [get]
func listServerGroup(c *gin.Context) ([]*model.ServerGroupResponseItem, error) {
	var sg []model.ServerGroup
	if err := singleton.DB.Find(&sg).Error; err != nil {
		return nil, err
	}

	_, isMember := c.Get(model.CtxKeyAuthorizedUser)
	isAdmin := isMember && callerIsAdmin(c)
	patLimited := patHasServerWhitelist(c)

	groupServers := make(map[uint64][]uint64, 0)
	var sgs []model.ServerGroupServer
	if err := singleton.DB.Find(&sgs).Error; err != nil {
		return nil, err
	}
	servers := singleton.ServerShared.GetList()
	for _, s := range sgs {
		server := servers[s.ServerId]
		// userCanViewServer applies the PAT whitelist and HideForGuest to
		// guests and to members who do not own the server alike.
		if !userCanViewServer(c, server) || !serverGroupMembershipInForce(&s, server) {
			continue
		}
		if _, ok := groupServers[s.ServerGroupId]; !ok {
			groupServers[s.ServerGroupId] = make([]uint64, 0)
		}
		groupServers[s.ServerGroupId] = append(groupServers[s.ServerGroupId], s.ServerId)
	}

	var sgRes []*model.ServerGroupResponseItem
	for _, s := range sg {
		if isMember && !isAdmin && !s.HasPermission(c) {
			continue
		}
		if !isMember && len(groupServers[s.ID]) == 0 {
			continue
		}
		if patLimited && len(groupServers[s.ID]) == 0 {
			continue
		}
		sgRes = append(sgRes, &model.ServerGroupResponseItem{
			Group:   s,
			Servers: groupServers[s.ID],
		})
	}

	return sgRes, nil
}

// serverGroupMembershipInForce reports whether a stored membership row would
// still pass the write-side CheckPermission for the user who wrote it: that
// user owns the server or is an admin. Server ownership can change after the
// row was written (ServerTransfer rewrites Server.UserID only), and the row
// must not keep the server in its former owner's group. Same rule as
// cronCanSendToServer.
func serverGroupMembershipInForce(row *model.ServerGroupServer, server *model.Server) bool {
	return row.InForce(server)
}

// New server group
// @Summary New server group
// @Schemes
// @Description New server group
// @Security BearerAuth
// @Tags auth required
// @Accept json
// @Param body body model.ServerGroupForm true "ServerGroupForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[uint64]
// @Router /server-group [post]
func createServerGroup(c *gin.Context) (uint64, error) {
	var sgf model.ServerGroupForm
	if err := c.ShouldBindJSON(&sgf); err != nil {
		return 0, err
	}
	sgf.Servers = slices.Compact(sgf.Servers)

	if ok, err := serversUsableByCaller(c, sgf.Servers); err != nil {
		return 0, newGormError("%v", err)
	} else if !ok {
		return 0, unusableServersError(c)
	}
	if !singleton.ServerShared.CheckPermission(c, slices.Values(sgf.Servers)) {
		return 0, singleton.Localizer.ErrorT("permission denied")
	}

	uid := getUid(c)

	var sg model.ServerGroup
	sg.Name = sgf.Name
	sg.UserID = uid

	err := singleton.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&sg).Error; err != nil {
			return err
		}
		for _, s := range sgf.Servers {
			if err := tx.Create(&model.ServerGroupServer{
				Common: model.Common{
					UserID: uid,
				},
				ServerGroupId: sg.ID,
				ServerId:      s,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, newGormError("%v", err)
	}

	singleton.InvalidateServiceGroups()
	return sg.ID, nil
}

// Edit server group
// @Summary Edit server group
// @Schemes
// @Description Edit server group
// @Security BearerAuth
// @Tags auth required
// @Accept json
// @Param id path uint true "ID"
// @Param body body model.ServerGroupForm true "ServerGroupForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /server-group/{id} [patch]
func updateServerGroup(c *gin.Context) (any, error) {
	idStr := c.Param("id")

	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, err
	}

	var sg model.ServerGroupForm
	if err := c.ShouldBindJSON(&sg); err != nil {
		return nil, err
	}
	sg.Servers = slices.Compact(sg.Servers)

	if ok, err := serversUsableByCaller(c, sg.Servers); err != nil {
		return nil, newGormError("%v", err)
	} else if !ok {
		return nil, unusableServersError(c)
	}
	if !singleton.ServerShared.CheckPermission(c, slices.Values(sg.Servers)) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	// Save can recreate a group deleted between First and Save.
	serviceWriteMu.Lock()
	defer serviceWriteMu.Unlock()
	var sgDB model.ServerGroup
	if err := singleton.DB.First(&sgDB, id).Error; err != nil {
		return nil, missingResourceError(c, singleton.Localizer.ErrorT("group id %d does not exist", id))
	}

	if !sgDB.HasPermission(c) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	if !patGroupMembershipAccessAllowed(c, sgDB.ID) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	sgDB.Name = sg.Name

	uid := getUid(c)

	err = singleton.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&sgDB).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Delete(&model.ServerGroupServer{}, "server_group_id = ?", id).Error; err != nil {
			return err
		}

		for _, s := range sg.Servers {
			if err := tx.Create(&model.ServerGroupServer{
				Common: model.Common{
					UserID: uid,
				},
				ServerGroupId: sgDB.ID,
				ServerId:      s,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, newGormError("%v", err)
	}

	singleton.InvalidateServiceGroups()
	return nil, nil
}

// Batch delete server group
// @Summary Batch delete server group
// @Security BearerAuth
// @Schemes
// @Description Batch delete server group
// @Tags auth required
// @Accept json
// @param request body []uint64 true "id list"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /batch-delete/server-group [post]
func batchDeleteServerGroup(c *gin.Context) (any, error) {
	var sgs []uint64
	if err := c.ShouldBindJSON(&sgs); err != nil {
		return nil, err
	}

	serviceWriteMu.Lock()
	defer serviceWriteMu.Unlock()
	var sg []model.ServerGroup
	if err := singleton.DB.Where("id in (?)", sgs).Find(&sg).Error; err != nil {
		return nil, err
	}

	for _, s := range sg {
		if !s.HasPermission(c) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
	}

	if !patGroupMembershipAccessAllowed(c, sgs...) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	// Only the caller's rows: see deletableRowIDs.
	var serviceGroups map[uint64][]uint64
	err := singleton.DB.Transaction(func(tx *gorm.DB) error {
		deleted, err := deletableRowIDs(tx, c, &model.ServerGroup{}, sgs)
		if err != nil || len(deleted) == 0 {
			return err
		}
		if err := tx.Unscoped().Delete(&model.ServerGroup{}, "id in (?)", deleted).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Delete(&model.ServerGroupServer{}, "server_group_id in (?)", deleted).Error; err != nil {
			return err
		}
		serviceGroups, err = removeDeletedServiceGroups(tx, c, deleted)
		return err
	})

	if err != nil {
		return nil, newGormError("%v", err)
	}

	singleton.InvalidateServiceGroups()
	if len(serviceGroups) != 0 {
		singleton.ServiceSentinelShared.UpdateServerGroups(serviceGroups)
	}
	return nil, nil
}

// Only rewrite the group selection. In particular, losing the last group
// must leave a service with no targets unless it has explicit servers.
func removeDeletedServiceGroups(tx *gorm.DB, c *gin.Context, deleted []uint64) (map[uint64][]uint64, error) {
	query := tx.Session(&gorm.Session{SkipHooks: true}).Select("id", "server_group_ids").
		Where("server_group_ids IS NOT NULL AND server_group_ids <> '[]'")
	if !callerIsAdmin(c) {
		query = query.Where("user_id = ?", getUid(c))
	}
	var services []model.Service
	if err := query.Find(&services).Error; err != nil {
		return nil, err
	}
	removed := make(map[uint64]bool, len(deleted))
	for _, id := range deleted {
		removed[id] = true
	}
	changed := make(map[uint64][]uint64)
	for _, service := range services {
		remaining := slices.DeleteFunc(service.ServerGroupIDs, func(id uint64) bool { return removed[id] })
		if len(remaining) == len(service.ServerGroupIDs) {
			continue
		}
		if err := tx.Model(&service).Select("ServerGroupIDs").UpdateColumns(model.Service{ServerGroupIDs: remaining}).Error; err != nil {
			return nil, err
		}
		changed[service.ID] = remaining
	}
	return changed, nil
}

// serversUsableByCaller reports whether every ID in ids is a server the
// caller may put into a group: any existing server for an administrator,
// only their own servers otherwise. Unknown and foreign IDs give the same
// answer; the registry check skips unknown IDs and the old existence count
// ran separately, so the two errors told members which server IDs exist.
func serversUsableByCaller(c *gin.Context, ids []uint64) (bool, error) {
	query := singleton.DB.Model(&model.Server{}).Where("id in (?)", ids)
	if !callerIsAdmin(c) {
		query = query.Where("user_id = ?", getUid(c))
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return false, err
	}
	return count == int64(len(ids)), nil
}

// unusableServersError is the answer when serversUsableByCaller fails:
// administrators see every server, so they get the precise error; members
// get one answer for unknown and foreign IDs.
func unusableServersError(c *gin.Context) error {
	if callerIsAdmin(c) {
		return singleton.Localizer.ErrorT("have invalid server id")
	}
	return singleton.Localizer.ErrorT("permission denied")
}
