package controller

import (
	"strconv"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func setupServiceGroupRequests(t *testing.T) func(any, uint64) *gin.Context {
	t.Helper()
	setupCoverPATFixture(t)
	singleton.InvalidateServiceGroups()
	t.Cleanup(singleton.InvalidateServiceGroups)
	db := singleton.DB
	require.NoError(t, db.AutoMigrate(&model.ServerGroup{}, &model.ServerGroupServer{}))
	for _, id := range []uint64{1, 2} {
		require.NoError(t, db.Create(&model.Server{Common: model.Common{ID: id, UserID: 100}, UUID: strconv.FormatUint(id, 10)}).Error)
	}
	viewer := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	return func(body any, id uint64) *gin.Context {
		c := newAlertRuleCtxWithPAT(t, viewer, nil, body)
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(id, 10)}}
		return c
	}
}

func TestServiceGroupsFollowCommittedMembership(t *testing.T) {
	request := setupServiceGroupRequests(t)
	db := singleton.DB
	viewer := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	groupID, err := createServerGroup(request(model.ServerGroupForm{Name: "west", Servers: []uint64{1, 2}}, 0))
	require.NoError(t, err)
	form := model.ServiceForm{Name: "latency", Target: "example.invalid:80", Type: model.TaskTypeTCPPing, Duration: 60, Cover: model.ServiceCoverIgnoreAll, SkipServers: map[uint64]bool{1: true}, ServerGroupIDs: []uint64{groupID, groupID}, DisplayIndex: -2}
	serviceID, err := createService(request(form, 0))
	require.NoError(t, err)
	var stored model.Service
	require.NoError(t, db.First(&stored, serviceID).Error)
	require.Equal(t, []uint64{groupID}, stored.ServerGroupIDs)
	require.Equal(t, map[uint64]bool{1: true}, stored.SkipServers)
	service, ok := singleton.ServiceSentinelShared.Get(serviceID)
	require.True(t, ok)
	require.Equal(t, map[uint64]bool{1: true, 2: true}, singleton.ServiceSelectedServers(service))
	require.Equal(t, -2, singleton.ServiceSentinelShared.CopyStats()[serviceID].DisplayIndex)
	// An older client can change the weight without dropping the groups.
	form.ServerGroupIDs = nil
	form.DisplayIndex = 9
	_, err = updateService(request(form, serviceID))
	require.NoError(t, err)
	service, ok = singleton.ServiceSentinelShared.Get(serviceID)
	require.True(t, ok)
	require.Equal(t, []uint64{groupID}, service.ServerGroupIDs)
	require.Equal(t, 9, singleton.ServiceSentinelShared.CopyStats()[serviceID].DisplayIndex)
	require.True(t, singleton.ServiceCoversServer(service, 2))
	require.False(t, singleton.ServiceCoversServer(service, 3))
	server, _ := singleton.ServerShared.Get(2)
	server.SetUserID(101)
	require.False(t, singleton.ServiceCoversServer(service, 2))
	server.SetUserID(100)
	require.True(t, singleton.ServiceCoversServer(service, 2))
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 50 {
				if !singleton.ServiceSelectedServers(service)[1] || !singleton.ServiceCoversServer(service, 1) {
					t.Error("explicit server disappeared")
				}
			}
		})
	}
	_, err = updateServerGroup(request(model.ServerGroupForm{Name: "west"}, groupID))
	readers.Wait()
	require.NoError(t, err)
	require.False(t, singleton.ServiceCoversServer(service, 2))
	require.Equal(t, map[uint64]bool{1: true}, singleton.ServiceSelectedServers(service))
	_, err = updateServerGroup(request(model.ServerGroupForm{Name: "west", Servers: []uint64{2}}, groupID))
	require.NoError(t, err)
	require.True(t, singleton.ServiceCoversServer(service, 2))
	require.Equal(t, map[uint64]bool{1: true}, service.SkipServers)
	limited := newAlertRuleCtxWithPAT(t, viewer, newLimitedCronPAT(4), nil)
	require.False(t, service.HasPermission(limited))
	clone := *service
	require.Error(t, validateServers(limited, &clone))
	clone.Cover = model.ServiceCoverAll
	require.Error(t, validateServers(request(nil, 0), &clone))
	clone.Cover = model.ServiceCoverIgnoreAll
	clone.UserID = 101
	require.Error(t, validateServers(request(nil, 0), &clone))
	require.False(t, singleton.ServiceCoversServer(&clone, 2))
	_, err = batchDeleteServerGroup(request([]uint64{groupID}, 0))
	require.NoError(t, err)
	require.False(t, singleton.ServiceCoversServer(service, 2))
	require.Error(t, validateServers(request(nil, 0), &stored))
	require.Equal(t, map[uint64]bool{1: true}, singleton.ServiceSelectedServers(service))
	require.Equal(t, []uint64{groupID}, service.ServerGroupIDs, "published snapshots must not be mutated")
	var cleared model.Service
	require.NoError(t, db.First(&cleared, serviceID).Error)
	require.Empty(t, cleared.ServerGroupIDs)
	require.Equal(t, map[uint64]bool{1: true}, cleared.SkipServers)
	current, ok := singleton.ServiceSentinelShared.Get(serviceID)
	require.True(t, ok)
	require.Empty(t, current.ServerGroupIDs)
	require.True(t, singleton.ServiceCoversServer(current, 1))
	require.Equal(t, service.CronJobID, current.CronJobID)
	listed, err := listService(request(nil, 0))
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Empty(t, listed[0].ServerGroupIDs)
	renamed := *listed[0]
	renamed.Name = "west latency"
	_, err = updateService(request(renamed, serviceID))
	require.NoError(t, err)
	var saved model.Service
	require.NoError(t, db.First(&saved, serviceID).Error)
	require.Equal(t, renamed.Name, saved.Name)
	require.Empty(t, saved.ServerGroupIDs)
	require.Equal(t, form.SkipServers, saved.SkipServers)
}

func TestBatchDeleteServerGroupsKeepsOtherTargetsAndRollsBackOnFailure(t *testing.T) {
	request := setupServiceGroupRequests(t)
	db := singleton.DB
	createGroup := func(name string, server uint64) uint64 {
		id, err := createServerGroup(request(model.ServerGroupForm{Name: name, Servers: []uint64{server}}, 0))
		require.NoError(t, err)
		return id
	}
	west, east, north := createGroup("west", 1), createGroup("east", 2), createGroup("north", 1)
	createProbe := func(name string, groups ...uint64) uint64 {
		id, err := createService(request(model.ServiceForm{
			Name: name, Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
			Duration: 600, Cover: model.ServiceCoverIgnoreAll, ServerGroupIDs: groups,
		}, 0))
		require.NoError(t, err)
		return id
	}
	mixed := createProbe("all regions", west, east, north)
	removed := createProbe("retired regions", west, north)
	other := createProbe("east only", east)
	before := singleton.ServiceSentinelShared.GetList()
	checkGroups := func(id uint64, groups []uint64) {
		t.Helper()
		var stored model.Service
		require.NoError(t, db.First(&stored, id).Error)
		require.Equal(t, groups, stored.ServerGroupIDs)
		require.EqualValues(t, model.ServiceCoverIgnoreAll, stored.Cover)
		current, ok := singleton.ServiceSentinelShared.Get(id)
		require.True(t, ok)
		require.Equal(t, groups, current.ServerGroupIDs)
		require.Equal(t, before[id].CronJobID, current.CronJobID)
	}
	deleting := []uint64{west, north, west}
	_, err := batchDeleteServerGroup(request(append(deleting, 999), 0))
	require.EqualError(t, err, "permission denied")
	checkGroups(mixed, []uint64{west, east, north})
	checkGroups(removed, []uint64{west, north})
	require.NoError(t, db.Exec(`CREATE TRIGGER reject_group_cleanup BEFORE UPDATE OF server_group_ids ON services
		BEGIN SELECT RAISE(ABORT, 'cannot change service groups'); END`).Error)
	_, err = batchDeleteServerGroup(request(deleting, 0))
	require.ErrorContains(t, err, "cannot change service groups")
	require.NoError(t, db.Exec("DROP TRIGGER reject_group_cleanup").Error)
	checkGroups(mixed, []uint64{west, east, north})
	checkGroups(removed, []uint64{west, north})
	var count int64
	require.NoError(t, db.Model(&model.ServerGroup{}).Count(&count).Error)
	require.EqualValues(t, 3, count)
	require.NoError(t, db.Model(&model.ServerGroupServer{}).Count(&count).Error)
	require.EqualValues(t, 3, count)
	require.True(t, singleton.ServiceCoversServer(before[removed], 1))

	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 100 {
				for _, service := range singleton.ServiceSentinelShared.GetSortedList() {
					if service.ID == mixed && !singleton.ServiceCoversServer(service, 2) {
						t.Error("remaining group lost its target")
					}
				}
			}
		})
	}
	_, err = batchDeleteServerGroup(request(deleting, 0))
	readers.Wait()
	require.NoError(t, err)
	checkGroups(mixed, []uint64{east})
	checkGroups(removed, []uint64{})
	checkGroups(other, []uint64{east})
	after := singleton.ServiceSentinelShared.GetList()
	require.Same(t, before[other], after[other])
	require.Equal(t, []uint64{west, east, north}, before[mixed].ServerGroupIDs)
	require.Equal(t, map[uint64]bool{2: true}, singleton.ServiceSelectedServers(after[mixed]))
	require.Empty(t, singleton.ServiceSelectedServers(after[removed]))
	require.False(t, singleton.ServiceCoversServer(after[removed], 1))
	for _, service := range singleton.ServiceSentinelShared.GetSortedList() {
		require.Same(t, after[service.ID], service)
	}
	// An explicit empty selection clears the last live group for this service only.
	_, err = updateService(request(map[string]any{
		"name": after[mixed].Name, "target": after[mixed].Target, "type": after[mixed].Type,
		"cover": model.ServiceCoverIgnoreAll, "server_group_ids": []uint64{}, "skip_servers": map[uint64]bool{1: true},
	}, mixed))
	require.NoError(t, err)
	var cleared model.Service
	require.NoError(t, db.First(&cleared, mixed).Error)
	require.Empty(t, cleared.ServerGroupIDs)
	require.Equal(t, map[uint64]bool{1: true}, cleared.SkipServers)
	checkGroups(other, []uint64{east})
}

func TestServiceRenameConcurrentWithGroupDeletion(t *testing.T) {
	request := setupServiceGroupRequests(t)
	group, err := createServerGroup(request(model.ServerGroupForm{Name: "west", Servers: []uint64{1}}, 0))
	require.NoError(t, err)
	form := model.ServiceForm{
		Name: "latency", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Cover: model.ServiceCoverIgnoreAll, ServerGroupIDs: []uint64{group}, Duration: 600,
	}
	id, err := createService(request(form, 0))
	require.NoError(t, err)
	form.Name = "renamed latency"
	form.ServerGroupIDs = nil
	rename, remove := request(form, id), request([]uint64{group}, 0)
	start := make(chan struct{})
	var renameErr, removeErr error
	var writes sync.WaitGroup
	writes.Go(func() {
		<-start
		_, renameErr = updateService(rename)
	})
	writes.Go(func() {
		<-start
		_, removeErr = batchDeleteServerGroup(remove)
	})
	close(start)
	writes.Wait()
	require.NoError(t, renameErr)
	require.NoError(t, removeErr)
	var stored model.Service
	require.NoError(t, singleton.DB.First(&stored, id).Error)
	require.Equal(t, form.Name, stored.Name)
	require.Empty(t, stored.ServerGroupIDs)
	current, ok := singleton.ServiceSentinelShared.Get(id)
	require.True(t, ok)
	require.Equal(t, stored.Name, current.Name)
	require.Empty(t, current.ServerGroupIDs)
	require.Empty(t, singleton.ServiceSelectedServers(current))
}

func TestServiceGroupsAdminAndLegacyOwnerCompatibility(t *testing.T) {
	memberReq := setupServiceGroupRequests(t)
	db := singleton.DB

	admin := &model.User{Common: model.Common{ID: 2}, Role: model.RoleAdmin}
	member := &model.User{Common: model.Common{ID: 100}, Role: model.RoleMember}
	singleton.UserLock.Lock()
	singleton.UserInfoMap[2] = model.UserInfo{Role: model.RoleAdmin}
	singleton.UserInfoMap[100] = model.UserInfo{Role: model.RoleMember}
	singleton.UserLock.Unlock()

	adminReq := func(body any, id uint64) *gin.Context {
		c := newAlertRuleCtxWithPAT(t, admin, nil, body)
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(id, 10)}}
		return c
	}

	adminSrv := &model.Server{Common: model.Common{ID: 3, UserID: 2}, UUID: "3"}
	legacySrv := &model.Server{Common: model.Common{ID: 4, UserID: 0}, UUID: "4"}
	require.NoError(t, db.Create(adminSrv).Error)
	require.NoError(t, db.Create(legacySrv).Error)
	singleton.ServerShared.InsertForTest(adminSrv)
	singleton.ServerShared.InsertForTest(legacySrv)

	legacyGroup := model.ServerGroup{Common: model.Common{UserID: 0}, Name: "legacy"}
	require.NoError(t, db.Create(&legacyGroup).Error)
	require.NoError(t, db.Create(&model.ServerGroupServer{Common: model.Common{UserID: 0}, ServerGroupId: legacyGroup.ID, ServerId: legacySrv.ID}).Error)

	adminGroupID, err := createServerGroup(adminReq(model.ServerGroupForm{Name: "admin", Servers: []uint64{adminSrv.ID}}, 0))
	require.NoError(t, err)

	memberGroupID, err := createServerGroup(memberReq(model.ServerGroupForm{Name: "member", Servers: []uint64{1}}, 0))
	require.NoError(t, err)
	singleton.InvalidateServiceGroups()

	legacySvc := model.Service{
		Common: model.Common{UserID: 0}, Name: "legacy-probe",
		Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
	}
	require.NoError(t, db.Create(&legacySvc).Error)
	require.NoError(t, singleton.ServiceSentinelShared.Update(&legacySvc))

	adminSvcID, err := createService(adminReq(model.ServiceForm{
		Name: "admin-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
	}, 0))
	require.NoError(t, err)

	// Admin editing a legacy (user_id=0) service may bind both legacy and admin groups.
	_, err = updateService(adminReq(model.ServiceForm{
		Name: "legacy-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		ServerGroupIDs: []uint64{legacyGroup.ID, adminGroupID},
	}, legacySvc.ID))
	require.NoError(t, err)
	liveLegacy, ok := singleton.ServiceSentinelShared.Get(legacySvc.ID)
	require.True(t, ok)
	require.Equal(t, map[uint64]bool{legacySrv.ID: true, adminSrv.ID: true}, singleton.ServiceSelectedServers(liveLegacy))
	require.True(t, singleton.ServiceCoversServer(liveLegacy, legacySrv.ID))
	require.True(t, singleton.ServiceCoversServer(liveLegacy, adminSrv.ID))

	// Admin editing an admin-owned service may bind a legacy (user_id=0) group.
	_, err = updateService(adminReq(model.ServiceForm{
		Name: "admin-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		ServerGroupIDs: []uint64{legacyGroup.ID},
	}, adminSvcID))
	require.NoError(t, err)
	liveAdmin, ok := singleton.ServiceSentinelShared.Get(adminSvcID)
	require.True(t, ok)
	require.True(t, singleton.ServiceCoversServer(liveAdmin, legacySrv.ID))

	// Neither legacy nor admin services may bind a member-owned group.
	_, err = updateService(adminReq(model.ServiceForm{
		Name: "legacy-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		ServerGroupIDs: []uint64{memberGroupID},
	}, legacySvc.ID))
	require.EqualError(t, err, "permission denied")
	_, err = updateService(adminReq(model.ServiceForm{
		Name: "admin-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		ServerGroupIDs: []uint64{memberGroupID},
	}, adminSvcID))
	require.EqualError(t, err, "permission denied")

	// Runtime helpers also ignore member groups if forced onto an admin/legacy service.
	forced := *liveAdmin
	forced.ServerGroupIDs = []uint64{memberGroupID}
	require.False(t, singleton.ServiceCoversServer(&forced, 1))
	require.Empty(t, singleton.ServiceSelectedServers(&forced))

	// Members still cannot bind legacy or admin groups, only their own.
	memberSvcReq := func(groupIDs []uint64) *gin.Context {
		return newAlertRuleCtxWithPAT(t, member, nil, model.ServiceForm{
			Name: "member-probe", Type: model.TaskTypeTCPPing, Target: "example.invalid:80",
			Duration: 60, Cover: model.ServiceCoverIgnoreAll,
			ServerGroupIDs: groupIDs,
		})
	}
	_, err = createService(memberSvcReq([]uint64{legacyGroup.ID}))
	require.EqualError(t, err, "permission denied")
	_, err = createService(memberSvcReq([]uint64{adminGroupID}))
	require.EqualError(t, err, "permission denied")
	memberSvcID, err := createService(memberSvcReq([]uint64{memberGroupID}))
	require.NoError(t, err)
	liveMember, ok := singleton.ServiceSentinelShared.Get(memberSvcID)
	require.True(t, ok)
	require.True(t, singleton.ServiceCoversServer(liveMember, 1))
}
