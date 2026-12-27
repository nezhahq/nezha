package controller

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func setupBatchDeleteCleanupTest(t *testing.T) (configPath string) {
	t.Helper()
	setupCoverPATFixture(t)
	db := singleton.DB
	require.NoError(t, db.AutoMigrate(
		&model.ServerGroup{}, &model.ServerGroupServer{},
		&model.Transfer{}, &model.ServerTransfer{}, &model.AlertRule{},
	))

	originalTransfer := singleton.ServerTransferShared
	originalConf := singleton.Conf
	originalTemplates := singleton.FrontendTemplates
	originalAlerts := singleton.Alerts
	originalCycleStats := singleton.AlertsCycleTransferStatsStore
	singleton.ServerTransferShared = singleton.NewServerTransferClass()
	singleton.FrontendTemplates = nil

	file, err := os.CreateTemp(t.TempDir(), "nezha-config-*.yaml")
	require.NoError(t, err)
	_, err = file.WriteString("ignored_ip_notification: \"1, 2\"\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, singleton.InitConfigFromPath(file.Name()))

	singleton.UserLock.Lock()
	singleton.UserInfoMap[1] = model.UserInfo{Role: model.RoleAdmin}
	singleton.UserInfoMap[100] = model.UserInfo{Role: model.RoleMember}
	singleton.UserLock.Unlock()

	t.Cleanup(func() {
		singleton.ServerTransferShared.Stop()
		singleton.ServerTransferShared = originalTransfer
		singleton.Conf = originalConf
		singleton.FrontendTemplates = originalTemplates
		singleton.AlertsLock.Lock()
		singleton.Alerts = originalAlerts
		singleton.AlertsCycleTransferStatsStore = originalCycleStats
		singleton.AlertsLock.Unlock()
	})
	return file.Name()
}

func seedCleanupServer(t *testing.T, id, owner uint64) {
	t.Helper()
	srv := &model.Server{Common: model.Common{ID: id, UserID: owner}, UUID: "srv-" + strconv.FormatUint(id, 10)}
	require.NoError(t, singleton.DB.Create(srv).Error)
	singleton.ServerShared.InsertForTest(srv)
}

func cleanupReq(t *testing.T, uid uint64, role model.Role, body any) *gin.Context {
	t.Helper()
	return newAlertRuleCtxWithPAT(t, &model.User{Common: model.Common{ID: uid}, Role: role}, nil, body)
}

func TestBatchDeleteServerCleansUpReferences(t *testing.T) {
	configPath := setupBatchDeleteCleanupTest(t)
	db := singleton.DB

	// Server 1 belongs to member 100, server 2 belongs to admin 1.
	// Admin resources reference BOTH server 1 and server 2 so we verify
	// cross-tenant cleanup when member 100 deletes server 1.
	seedCleanupServer(t, 1, 100)
	seedCleanupServer(t, 2, 1)

	svcMixedID, err := createService(cleanupReq(t, 1, model.RoleAdmin, model.ServiceForm{
		Name: "mixed", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		SkipServers: map[uint64]bool{1: true, 2: true},
	}))
	require.NoError(t, err)

	svcOnlyOneID, err := createService(cleanupReq(t, 1, model.RoleAdmin, model.ServiceForm{
		Name: "only-one", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		SkipServers: map[uint64]bool{1: true},
	}))
	require.NoError(t, err)

	svcDenyID, err := createService(cleanupReq(t, 1, model.RoleAdmin, model.ServiceForm{
		Name: "deny", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
		Duration: 60, Cover: model.ServiceCoverAll,
		SkipServers: map[uint64]bool{1: true, 2: true},
	}))
	require.NoError(t, err)

	cronMixedID, err := createCron(cleanupReq(t, 1, model.RoleAdmin, model.CronForm{
		Name: "cron-mixed", TaskType: model.CronTypeCronTask, Scheduler: "0 0 * * * *",
		Command: "echo hi", Cover: model.CronCoverIgnoreAll, Servers: []uint64{1, 2},
	}))
	require.NoError(t, err)

	cronOnlyOneID, err := createCron(cleanupReq(t, 1, model.RoleAdmin, model.CronForm{
		Name: "cron-only-one", TaskType: model.CronTypeCronTask, Scheduler: "0 0 * * * *",
		Command: "echo hi", Cover: model.CronCoverAll, Servers: []uint64{1},
	}))
	require.NoError(t, err)

	now := time.Now().UTC()
	cycleStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	enable := true
	alertID, err := createAlertRule(cleanupReq(t, 1, model.RoleAdmin, model.AlertRuleForm{
		Name:   "transfer-alert",
		Enable: enable,
		Rules: []*model.Rule{{
			Type: "transfer_out_cycle", Max: 1024,
			CycleStart: &cycleStart, CycleInterval: 1, CycleUnit: "month",
			Cover:  model.RuleCoverIgnoreAll,
			Ignore: map[uint64]bool{1: true, 2: true},
			CycleAdjustments: map[uint64]model.CycleAdjustment{
				1: {Bytes: 100, PeriodStart: cycleStart},
				2: {Bytes: 200, PeriodStart: cycleStart},
			},
		}},
	}))
	require.NoError(t, err)

	// Capture published service snapshots before deletion to verify immutability.
	beforeMixed, ok := singleton.ServiceSentinelShared.Get(svcMixedID)
	require.True(t, ok)
	beforeOnlyOne, ok := singleton.ServiceSentinelShared.Get(svcOnlyOneID)
	require.True(t, ok)

	// Member 100 deletes their own server 1.
	_, err = batchDeleteServer(cleanupReq(t, 100, model.RoleMember, []uint64{1}))
	require.NoError(t, err)

	// Published pointers captured earlier must not have been mutated in place.
	require.Equal(t, map[uint64]bool{1: true, 2: true}, beforeMixed.SkipServers)

	// Verify services in DB and live sentinel.
	var storedMixed, storedOnlyOne, storedDeny model.Service
	require.NoError(t, db.First(&storedMixed, svcMixedID).Error)
	require.NoError(t, db.First(&storedOnlyOne, svcOnlyOneID).Error)
	require.NoError(t, db.First(&storedDeny, svcDenyID).Error)
	require.Equal(t, map[uint64]bool{2: true}, storedMixed.SkipServers)
	require.Equal(t, `{"2":true}`, storedMixed.SkipServersRaw)
	require.Empty(t, storedOnlyOne.SkipServers)
	require.Equal(t, uint8(model.ServiceCoverIgnoreAll), storedOnlyOne.Cover)
	require.Equal(t, `{}`, storedOnlyOne.SkipServersRaw)
	require.Equal(t, map[uint64]bool{2: true}, storedDeny.SkipServers)

	liveMixed, ok := singleton.ServiceSentinelShared.Get(svcMixedID)
	require.True(t, ok)
	require.Equal(t, map[uint64]bool{2: true}, liveMixed.SkipServers)
	require.Equal(t, beforeMixed.CronJobID, liveMixed.CronJobID)
	liveOnlyOne, ok := singleton.ServiceSentinelShared.Get(svcOnlyOneID)
	require.True(t, ok)
	require.Empty(t, liveOnlyOne.SkipServers)
	require.Equal(t, beforeOnlyOne.CronJobID, liveOnlyOne.CronJobID)

	// Verify crons in DB, CronShared, and listCron.
	var storedCronMixed, storedCronOnlyOne model.Cron
	require.NoError(t, db.First(&storedCronMixed, cronMixedID).Error)
	require.NoError(t, db.First(&storedCronOnlyOne, cronOnlyOneID).Error)
	require.Equal(t, []uint64{2}, storedCronMixed.Servers)
	require.Empty(t, storedCronOnlyOne.Servers)
	require.Equal(t, `[]`, storedCronOnlyOne.ServersRaw)

	liveCronMixed, ok := singleton.CronShared.Get(cronMixedID)
	require.True(t, ok)
	require.Equal(t, []uint64{2}, liveCronMixed.Servers)
	liveCronOnlyOne, ok := singleton.CronShared.Get(cronOnlyOneID)
	require.True(t, ok)
	require.Empty(t, liveCronOnlyOne.Servers)

	listedCrons, err := listCron(cleanupReq(t, 1, model.RoleAdmin, nil))
	require.NoError(t, err)
	require.Len(t, listedCrons, 2)

	// Verify alert rule in DB and CopyAlertRules().
	var storedAlert model.AlertRule
	require.NoError(t, db.First(&storedAlert, alertID).Error)
	require.Equal(t, map[uint64]bool{2: true}, storedAlert.Rules[0].Ignore)
	require.Contains(t, storedAlert.Rules[0].CycleAdjustments, uint64(2))
	require.NotContains(t, storedAlert.Rules[0].CycleAdjustments, uint64(1))

	copiedAlerts := singleton.CopyAlertRules()
	require.Len(t, copiedAlerts, 1)
	require.Equal(t, map[uint64]bool{2: true}, copiedAlerts[0].Rules[0].Ignore)
	require.NotContains(t, copiedAlerts[0].Rules[0].CycleAdjustments, uint64(1))

	// Verify IP change notification config (memory + persisted file).
	require.Equal(t, "2", singleton.Conf.IgnoredIPNotification)
	require.Equal(t, map[uint64]bool{2: true}, singleton.Conf.IgnoredIPNotificationServerIDs)

	// Delete last remaining server 2 and confirm empty config clears lookup map too.
	_, err = batchDeleteServer(cleanupReq(t, 1, model.RoleAdmin, []uint64{2}))
	require.NoError(t, err)
	require.Equal(t, "", singleton.Conf.IgnoredIPNotification)
	require.Empty(t, singleton.Conf.IgnoredIPNotificationServerIDs)

	savedConfig, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.False(t, strings.Contains(string(savedConfig), "ignored_ip_notification: \"1"))
	require.False(t, strings.Contains(string(savedConfig), "ignored_ip_notification: \"2"))
}

func TestBatchDeleteServerRollbackKeepsInMemoryReferences(t *testing.T) {
	setupBatchDeleteCleanupTest(t)
	db := singleton.DB
	seedCleanupServer(t, 1, 100)

	svcID, err := createService(cleanupReq(t, 100, model.RoleMember, model.ServiceForm{
		Name: "svc", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
		Duration: 60, Cover: model.ServiceCoverIgnoreAll,
		SkipServers: map[uint64]bool{1: true},
	}))
	require.NoError(t, err)

	cronID, err := createCron(cleanupReq(t, 100, model.RoleMember, model.CronForm{
		Name: "cron", TaskType: model.CronTypeCronTask, Scheduler: "0 0 * * * *",
		Command: "echo hi", Cover: model.CronCoverIgnoreAll, Servers: []uint64{1},
	}))
	require.NoError(t, err)

	const cbName = "fail_cleanup_service_update"
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "services" {
			_ = tx.AddError(errors.New("injected failure"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	_, err = batchDeleteServer(cleanupReq(t, 100, model.RoleMember, []uint64{1}))
	require.Error(t, err)

	svc, ok := singleton.ServiceSentinelShared.Get(svcID)
	require.True(t, ok)
	require.Equal(t, map[uint64]bool{1: true}, svc.SkipServers)

	cr, ok := singleton.CronShared.Get(cronID)
	require.True(t, ok)
	require.Equal(t, []uint64{1}, cr.Servers)

	require.True(t, singleton.Conf.IgnoredIPNotificationServerIDs[1])
}
