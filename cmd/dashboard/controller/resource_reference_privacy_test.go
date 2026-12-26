package controller

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// setupIDOracleFixture adds the foreign-owned rows and in-memory registries
// the batch-delete handlers consult.
func setupIDOracleFixture(t *testing.T) {
	t.Helper()
	setupCoverPATFixture(t)
	require.NoError(t, singleton.DB.AutoMigrate(
		&model.Notification{}, &model.NotificationGroupNotification{}, &model.AlertRule{},
		&model.ServerGroup{}, &model.ServerGroupServer{}, &model.NAT{}, &model.Transfer{},
	))

	originalNAT, originalNotification := singleton.NATShared, singleton.NotificationShared
	singleton.NATShared = singleton.NewNATClass()
	singleton.NotificationShared = singleton.NewNotificationClass()
	t.Cleanup(func() {
		singleton.NATShared, singleton.NotificationShared = originalNAT, originalNotification
	})

	const foreignOwner = uint64(999)
	foreignCron := model.Cron{Common: model.Common{ID: 50, UserID: foreignOwner}, Name: "foreign cron",
		TaskType: model.CronTypeTriggerTask, Cover: model.CronCoverAlertTrigger, Command: "true"}
	require.NoError(t, singleton.DB.Create(&foreignCron).Error)
	singleton.CronShared.Update(&foreignCron)

	foreignService := model.Service{Common: model.Common{ID: 51, UserID: foreignOwner}, Name: "foreign service",
		Type: model.TaskTypeHTTPGet, Target: "https://example.com", Cover: model.ServiceCoverIgnoreAll}
	require.NoError(t, singleton.DB.Create(&foreignService).Error)
	require.NoError(t, singleton.ServiceSentinelShared.Update(&foreignService))

	foreignNotification := model.Notification{Common: model.Common{ID: 52, UserID: foreignOwner},
		Name: "foreign notification", URL: "http://127.0.0.1/"}
	require.NoError(t, singleton.DB.Create(&foreignNotification).Error)
	singleton.NotificationShared.InsertForTest(&foreignNotification)

	require.NoError(t, singleton.DB.Create(&model.NotificationGroup{
		Common: model.Common{ID: 53, UserID: foreignOwner}, Name: "foreign notification group"}).Error)
	require.NoError(t, singleton.DB.Create(&model.AlertRule{
		Common: model.Common{ID: 54, UserID: foreignOwner}, Name: "foreign alert rule"}).Error)
	require.NoError(t, singleton.DB.Create(&model.ServerGroup{
		Common: model.Common{ID: 55, UserID: foreignOwner}, Name: "foreign server group"}).Error)

	foreignNAT := model.NAT{Common: model.Common{ID: 56, UserID: foreignOwner}, Name: "foreign nat",
		ServerID: 1, Host: "127.0.0.1:80", Domain: "foreign-nat.example"}
	require.NoError(t, singleton.DB.Create(&foreignNAT).Error)
	singleton.NATShared.Update(&foreignNAT)

	// A server outside the member's ownership, and a member-owned server the
	// member can legitimately reference.
	foreignServer := &model.Server{Common: model.Common{ID: 3, UserID: foreignOwner}, Name: "foreign server"}
	foreignServer.SetUserID(foreignOwner)
	singleton.ServerShared.InsertForTest(foreignServer)
}

func TestAlertRuleIgnoreDoesNotRevealForeignServerIDs(t *testing.T) {
	setupAlertRuleFanoutFixture(t)
	singleton.ServerShared.InsertForTest(&model.Server{Common: model.Common{ID: 3, UserID: 10}})
	for _, cover := range []uint64{model.RuleCoverAll, model.RuleCoverIgnoreAll} {
		rule := &model.AlertRule{
			Common: model.Common{UserID: 10},
			Name:   "availability",
			Rules: []*model.Rule{{
				Type: "offline", Duration: 60, Cover: cover,
				Ignore: map[uint64]bool{0: true, 1: true, 2: false, 3: true, 9999: true},
			}},
		}
		require.NoError(t, validateRule(ctxAs(10, model.RoleMember), rule))
		require.Equal(t, map[uint64]bool{3: true}, rule.Rules[0].Ignore)
	}
}

func TestServerReferenceCreatePathsDoNotRevealForeignServerIDs(t *testing.T) {
	setupIDOracleFixture(t)

	cronForm := func(serverID uint64) map[string]any {
		return map[string]any{
			"task_type": model.CronTypeCronTask, "name": "probe", "scheduler": "@every 1m",
			"command": "true", "servers": []uint64{serverID}, "cover": model.CronCoverIgnoreAll,
		}
	}
	serviceForm := func(serverID uint64) map[string]any {
		return map[string]any{
			"name": "probe", "type": model.TaskTypeTCPPing, "target": "192.0.2.1:80",
			"duration": 3600, "cover": model.ServiceCoverIgnoreAll,
			"skip_servers": map[string]bool{fmt.Sprint(serverID): true},
		}
	}
	cases := map[string]func(id uint64) error{
		"POST /cron servers": func(id uint64) error {
			_, err := createCron(ctxAsMemberWithBody(100, cronForm(id)))
			return err
		},
		"POST /service skip_servers": func(id uint64) error {
			_, err := createService(ctxAsMemberWithBody(100, serviceForm(id)))
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			for _, id := range []uint64{3, 9999, 0} {
				require.EqualError(t, call(id), "permission denied")
			}
			require.NoError(t, call(1))
		})
	}
}

// An unrelated validation error must not reveal which references reached
// the service-group check. Unavailable servers all fail at the same stage.
func TestUnavailableServerResponsePrecedesGroupValidation(t *testing.T) {
	setupIDOracleFixture(t)
	form := model.ServiceForm{Name: "probe", Type: model.TaskTypeTCPPing, Target: "192.0.2.1:80", Duration: 3600,
		Cover: model.ServiceCoverIgnoreAll, ServerGroupIDs: []uint64{0}}
	for _, id := range []uint64{3, 9999} {
		form.SkipServers = map[uint64]bool{id: true}
		_, err := createService(ctxAsMemberWithBody(100, form))
		require.EqualError(t, err, "permission denied")
	}
}

func TestMemberEditsRejectUnavailableServersAndPruneDeletedReferences(t *testing.T) {
	setupIDOracleFixture(t)
	cron := model.CronForm{Name: "scheduled", TaskType: model.CronTypeCronTask, Scheduler: "@every 1h", Command: "true", Cover: model.CronCoverIgnoreAll, Servers: []uint64{1, 2}}
	service := model.ServiceForm{Name: "probe", Type: model.TaskTypeTCPPing, Target: "192.0.2.1:80", Duration: 3600, Cover: model.ServiceCoverIgnoreAll, SkipServers: map[uint64]bool{1: true, 2: true}}
	cronID, err := createCron(ctxAsMemberWithBody(100, cron))
	require.NoError(t, err)
	serviceID, err := createService(ctxAsMemberWithBody(100, service))
	require.NoError(t, err)
	edit := func(id uint64, body any) *gin.Context {
		c := ctxAsMemberWithBody(100, body)
		c.Params = ginParamsID(fmt.Sprint(id))
		return c
	}
	before, ok := singleton.ServerShared.Get(2)
	require.True(t, ok)
	before.SetUserID(999)
	// Retain the stored ID through the refused attempts. Both deleted and
	// transferred references can then be removed on a successful edit.
	for _, denied := range []uint64{0, 3, 9999} {
		cron.Servers = []uint64{1, 2, denied}
		_, err = updateCron(edit(cronID, cron))
		require.EqualError(t, err, "permission denied")
		service.SkipServers = map[uint64]bool{1: true, 2: true, denied: true}
		_, err = updateService(edit(serviceID, service))
		require.EqualError(t, err, "permission denied")
	}
	cron.Servers = []uint64{1, 2, 1}
	_, err = updateCron(edit(cronID, cron))
	require.NoError(t, err)
	singleton.ServerShared.Delete([]uint64{2})
	service.SkipServers = map[uint64]bool{1: true, 2: true, 3: false, 9999: false}
	_, err = updateService(edit(serviceID, service))
	require.NoError(t, err)
	var task model.Cron
	var monitor model.Service
	require.NoError(t, singleton.DB.First(&task, cronID).Error)
	require.NoError(t, singleton.DB.First(&monitor, serviceID).Error)
	require.Equal(t, []uint64{1}, task.Servers)
	require.Equal(t, map[uint64]bool{1: true}, monitor.SkipServers)
	liveTask, ok := singleton.CronShared.Get(cronID)
	require.True(t, ok)
	liveMonitor, ok := singleton.ServiceSentinelShared.Get(serviceID)
	require.True(t, ok)
	require.Equal(t, task.Servers, liveTask.Servers)
	require.Equal(t, monitor.SkipServers, liveMonitor.SkipServers)
}

func TestBatchDeleteDoesNotRevealForeignResourceIDs(t *testing.T) {
	setupIDOracleFixture(t)

	cases := map[string]struct {
		foreignID uint64
		handler   func(*gin.Context) (any, error)
	}{
		"cron":               {50, batchDeleteCron},
		"service":            {51, batchDeleteService},
		"notification":       {52, batchDeleteNotification},
		"notification-group": {53, batchDeleteNotificationGroup},
		"alert-rule":         {54, batchDeleteAlertRule},
		"server-group":       {55, batchDeleteServerGroup},
		"nat":                {56, batchDeleteNAT},
	}
	const unknownID = uint64(999999)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, id := range []uint64{tc.foreignID, unknownID, 0} {
				c := ctxAsMemberWithBody(100, []uint64{id})
				recorder := httptest.NewRecorder()
				httpCtx, _ := gin.CreateTestContext(recorder)
				httpCtx.Request = c.Request
				setAuthUser(httpCtx, 100, model.RoleMember)
				commonHandler(tc.handler)(httpCtx)
				success, message := decodeCommonResponseError(t, recorder.Body.Bytes())
				require.False(t, success)
				require.Equal(t, "permission denied", message)
			}
		})
	}
}
