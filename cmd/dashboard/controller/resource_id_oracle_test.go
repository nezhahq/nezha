package controller

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

const (
	resourceOracleAdmin  = uint64(1)
	resourceOracleMember = uint64(10)
)

// setupResourceOracleFixture stores one resource of every type owned by the
// administrator (ID 1), a server and a trigger task (ID 2) of the member, and
// the singletons the update handlers reach before their ownership check.
func setupResourceOracleFixture(t *testing.T) {
	t.Helper()
	t.Cleanup(setupTenancyTest(t))
	oldConf, oldNAT, oldCron, oldLoc := singleton.Conf, singleton.NATShared, singleton.CronShared, singleton.Loc
	singleton.UserLock.Lock()
	oldUsers := singleton.UserInfoMap
	singleton.UserInfoMap = map[uint64]model.UserInfo{
		resourceOracleAdmin:  {Role: model.RoleAdmin},
		resourceOracleMember: {Role: model.RoleMember},
	}
	singleton.UserLock.Unlock()
	t.Cleanup(func() {
		singleton.Conf, singleton.NATShared, singleton.Loc = oldConf, oldNAT, oldLoc
		if singleton.CronShared != nil {
			singleton.CronShared.Close()
		}
		singleton.CronShared = oldCron
		singleton.UserLock.Lock()
		singleton.UserInfoMap = oldUsers
		singleton.UserLock.Unlock()
	})

	singleton.Loc = time.Local
	singleton.Conf = &singleton.ConfigClass{Config: &model.Config{
		ConfigDashboard:  model.ConfigDashboard{DashboardHost: "panel.example.invalid"},
		NATMemberDomains: []string{"tunnel.example.invalid"},
	}}
	db := singleton.DB
	require.NoError(t, db.AutoMigrate(&model.Server{}, &model.Service{}, &model.ServerGroup{}, &model.ServerGroupServer{},
		&model.NAT{}, &model.NotificationGroupNotification{}))
	admin := model.Common{ID: 1, UserID: resourceOracleAdmin}
	require.NoError(t, db.Create(&model.Cron{Common: admin, Name: "admin task", Command: "echo admin",
		TaskType: model.CronTypeTriggerTask, Cover: model.CronCoverAlertTrigger}).Error)
	require.NoError(t, db.Create(&model.Cron{Common: model.Common{ID: 2, UserID: resourceOracleMember}, Name: "member task",
		Command: "echo member", TaskType: model.CronTypeTriggerTask, Cover: model.CronCoverAlertTrigger}).Error)
	require.NoError(t, db.Create(&model.Service{Common: admin, Name: "admin service", Type: model.TaskTypeHTTPGet, Target: "https://example.com"}).Error)
	require.NoError(t, db.Create(&model.Notification{Common: admin, Name: "admin notification", URL: "https://example.com"}).Error)
	require.NoError(t, db.Create(&model.AlertRule{Common: admin, Name: "admin rule"}).Error)
	require.NoError(t, db.Create(&model.ServerGroup{Common: admin, Name: "admin servers"}).Error)
	require.NoError(t, db.Create(&model.NotificationGroup{Common: admin, Name: "admin notifications"}).Error)
	require.NoError(t, db.Create(&model.DDNSProfile{Common: admin, Name: "admin ddns", Provider: "dummy"}).Error)
	require.NoError(t, db.Create(&model.NAT{Common: admin, Name: "admin nat", ServerID: 1, Host: "203.0.113.1:80", Domain: "admin.example.invalid"}).Error)
	singleton.ServerShared.InsertForTest(&model.Server{Common: model.Common{ID: 2, UserID: resourceOracleMember}, Name: "member server"})
	singleton.CronShared = singleton.NewCronClass()
	singleton.NATShared = singleton.NewNATClass()
}

// handlerError runs a handler as the caller and returns its error text. A
// panic counts as an answer of its own: it shows the request got past the
// checks under test.
func handlerError(caller uint64, role model.Role, body any, id string, handler func(*gin.Context) error) (answer string) {
	c := ctxAs(caller, role)
	if body != nil {
		c = ctxAsMemberWithBody(caller, body)
		c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: caller}, Role: role})
	}
	if id != "" {
		c.Params = gin.Params{{Key: "id", Value: id}}
	}
	defer func() {
		if r := recover(); r != nil {
			answer = fmt.Sprintf("<panic: %v>", r)
		}
	}()
	if err := handler(c); err != nil {
		return err.Error()
	}
	return "<nil>"
}

func ignoreResult[T any](handler func(*gin.Context) (T, error)) func(*gin.Context) error {
	return func(c *gin.Context) error {
		_, err := handler(c)
		return err
	}
}

var resourceOracleUpdates = map[string]struct {
	body    any
	handler func(*gin.Context) error
}{
	"PATCH /cron/:id": {map[string]any{"name": "p", "task_type": model.CronTypeTriggerTask, "scheduler": "", "command": "echo p",
		"servers": []uint64{}, "cover": model.CronCoverAlertTrigger}, ignoreResult(updateCron)},
	"POST /cron/:id/manual": {nil, ignoreResult(manualTriggerCron)},
	"PATCH /service/:id": {map[string]any{"name": "p", "type": model.TaskTypeHTTPGet, "target": "https://example.com",
		"duration": 60, "cover": model.ServiceCoverAll}, ignoreResult(updateService)},
	"PATCH /notification/:id": {map[string]any{"name": "p", "url": "https://example.com", "request_method": 1,
		"request_type": 1, "skip_check": true}, ignoreResult(updateNotification)},
	"PATCH /alert-rule/:id": {map[string]any{"name": "p", "rules": []map[string]any{{"type": "cpu", "max": 90,
		"duration": 30, "cover": model.RuleCoverAll}}}, ignoreResult(updateAlertRule)},
	"PATCH /server-group/:id":       {map[string]any{"name": "p", "servers": []uint64{}}, ignoreResult(updateServerGroup)},
	"PATCH /notification-group/:id": {map[string]any{"name": "p", "notifications": []uint64{}}, ignoreResult(updateNotificationGroup)},
	"PATCH /ddns/:id": {map[string]any{"name": "p", "provider": "dummy", "domains": []string{"a.example.invalid"},
		"max_retries": 3}, ignoreResult(updateDDNS)},
	"PATCH /nat/:id": {map[string]any{"name": "p", "enabled": true, "server_id": 2, "host": "203.0.113.7:80",
		"domain": "tunnel.example.invalid"}, ignoreResult(updateNAT)},
}

// A member must get one answer for another user's resource and for an ID
// that does not exist. A distinct "does not exist" told members which IDs of
// every resource type exist across tenants (GHSA-xv92-r6x5-v8w5).
func TestResourceIDRoutesDoNotRevealForeignResources(t *testing.T) {
	setupResourceOracleFixture(t)
	for name, route := range resourceOracleUpdates {
		t.Run(name, func(t *testing.T) {
			foreign := handlerError(resourceOracleMember, model.RoleMember, route.body, "1", route.handler)
			unknown := handlerError(resourceOracleMember, model.RoleMember, route.body, "9999", route.handler)
			require.Equal(t, "permission denied", foreign, "the member must not touch another user's resource")
			require.Equal(t, foreign, unknown, "an unknown ID answers differently from another user's resource")
		})
	}
}

// The notification group named on a new cron or service, and the trigger
// tasks of a new service or alert rule, are IDs of their own: another user's
// and an unknown one must be refused alike. Unknown trigger tasks used to be
// saved while another user's were refused.
func TestCreatePathsDoNotRevealForeignReferences(t *testing.T) {
	setupResourceOracleFixture(t)
	cron := map[string]any{"name": "p", "task_type": model.CronTypeTriggerTask, "scheduler": "", "command": "echo p",
		"servers": []uint64{}, "cover": model.CronCoverAlertTrigger}
	service := map[string]any{"name": "p", "type": model.TaskTypeHTTPGet, "target": "https://example.com",
		"duration": 60, "cover": model.ServiceCoverAll}
	rule := map[string]any{"name": "p", "rules": []map[string]any{{"type": "cpu", "max": 90, "duration": 30,
		"cover": model.RuleCoverAll}}}
	with := func(base map[string]any, key string, value any) map[string]any {
		out := map[string]any{key: value}
		for k, v := range base {
			if k != key {
				out[k] = v
			}
		}
		return out
	}
	cases := map[string]func(id uint64) string{
		"POST /cron notification_group_id": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(cron, "notification_group_id", id), "", ignoreResult(createCron))
		},
		"POST /service notification_group_id": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(service, "notification_group_id", id), "", ignoreResult(createService))
		},
		"POST /service fail_trigger_tasks": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(service, "fail_trigger_tasks", []uint64{id}), "", ignoreResult(createService))
		},
		"POST /service recover_trigger_tasks": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(service, "recover_trigger_tasks", []uint64{id}), "", ignoreResult(createService))
		},
		"POST /alert-rule fail_trigger_tasks": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(rule, "fail_trigger_tasks", []uint64{id}), "", ignoreResult(createAlertRule))
		},
		"POST /alert-rule recover_trigger_tasks": func(id uint64) string {
			return handlerError(resourceOracleMember, model.RoleMember, with(rule, "recover_trigger_tasks", []uint64{id}), "", ignoreResult(createAlertRule))
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			foreign, unknown := call(1), call(9999)
			require.Equal(t, "permission denied", foreign)
			require.Equal(t, foreign, unknown, "an unknown ID answers differently from another user's")
		})
	}
}

// Deleting a cron leaves its ID in the services and alert rules that trigger
// it, and SendTriggerTasks skips it. Such a record must stay editable: only
// IDs the request adds have to exist.
func TestTriggerTaskReferencesKeepStoredIDs(t *testing.T) {
	setupResourceOracleFixture(t)
	member := ctxAs(resourceOracleMember, model.RoleMember)
	require.NoError(t, checkTriggerTaskReferences(member, nil, []uint64{2}, nil), "the member's own task")
	require.NoError(t, checkTriggerTaskReferences(member, []uint64{9999}, []uint64{9999}, nil), "a task deleted after it was stored")
	require.NoError(t, checkTriggerTaskReferences(member, []uint64{9999}, nil, []uint64{9999, 2}), "moved between the lists")
	require.EqualError(t, checkTriggerTaskReferences(member, nil, []uint64{9999}, nil), "permission denied")
	require.EqualError(t, checkTriggerTaskReferences(member, []uint64{9999}, []uint64{9999}, []uint64{8888}), "permission denied")

	// Administrators see every task: they get the precise error.
	admin := ctxAs(resourceOracleAdmin, model.RoleAdmin)
	require.EqualError(t, checkTriggerTaskReferences(admin, nil, nil, []uint64{9999}), "task id 9999 does not exist")
}

// Administrators see every resource, so unknown IDs keep their precise
// errors for them.
func TestResourceIDRoutesKeepPreciseErrorsForAdmins(t *testing.T) {
	setupResourceOracleFixture(t)
	want := map[string]string{
		"PATCH /cron/:id":               "task id 9999 does not exist",
		"POST /cron/:id/manual":         "task id 9999 does not exist",
		"PATCH /service/:id":            "service id 9999 does not exist",
		"PATCH /notification/:id":       "notification id 9999 does not exist",
		"PATCH /alert-rule/:id":         "alert id 9999 does not exist",
		"PATCH /server-group/:id":       "group id 9999 does not exist",
		"PATCH /notification-group/:id": "group id 9999 does not exist",
		"PATCH /ddns/:id":               "profile id 9999 does not exist",
		"PATCH /nat/:id":                "profile id 9999 does not exist",
	}
	got := map[string]string{}
	for name, route := range resourceOracleUpdates {
		got[name] = handlerError(resourceOracleAdmin, model.RoleAdmin, route.body, strconv.Itoa(9999), route.handler)
	}
	require.Equal(t, want, got)
}
