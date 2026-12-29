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
	pb "github.com/nezhahq/nezha/proto"
	"github.com/nezhahq/nezha/service/singleton"
)

func setupBatchDeleteCleanupTest(t *testing.T) (configPath string) {
	t.Helper()
	setupCoverPATFixture(t)
	db := singleton.DB
	require.NoError(t, db.AutoMigrate(
		&model.ServerGroup{}, &model.ServerGroupServer{},
		&model.Transfer{}, &model.ServerTransfer{}, &model.AlertRule{}, &model.ServerSnapshot{},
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

// Commands drain in FIFO order. Receiving the marker next rules out an
// unintended dispatch even when the queue worker has not started yet.
func requireNoQueuedCron(t *testing.T, server *model.Server, stream *cronTaskCaptureStream) {
	t.Helper()
	const marker = "command queue drained"
	require.NoError(t, server.QueueTask(&pb.Task{Type: model.TaskTypeCommand, Data: marker}))
	select {
	case task := <-stream.sent:
		require.Equal(t, marker, task.Data, "unexpected scheduled command on server %d", server.ID)
	case <-time.After(time.Second):
		t.Fatal("command queue did not drain")
	}
}

func TestDeletionPublicationOrder(t *testing.T) {
	setupBatchDeleteCleanupTest(t)
	seedCleanupServer(t, 1, 100)
	seedCleanupServer(t, 2, 100)
	retiring, ok := singleton.ServerShared.Get(1)
	require.True(t, ok)
	excluded := attachCaptureStream(t, 1)
	remaining := attachCaptureStream(t, 2)
	id, err := createCron(cleanupReq(t, 100, model.RoleMember, model.CronForm{
		Name: "inventory", TaskType: model.CronTypeCronTask, Scheduler: "@every 24h",
		Command: "echo inventory", Cover: model.CronCoverAll, Servers: []uint64{1},
	}))
	require.NoError(t, err)
	db := singleton.DB
	var observed, stillListed bool
	var createErr error
	// Stop at the first transfer cleanup after publishing the resource lists.
	require.NoError(t, db.Callback().Delete().Before("gorm:begin_transaction").Register("observe_transfer_cleanup", func(tx *gorm.DB) {
		if tx.Statement.Table != "transfers" {
			return
		}
		observed = true
		_, stillListed = singleton.ServerShared.Get(1)
		live, ok := singleton.CronShared.Get(id)
		require.True(t, ok)
		singleton.CronShared.Entry(live.CronJobID).Job.Run()
		_, createErr = createService(cleanupReq(t, 100, model.RoleMember, model.ServiceForm{
			Name: "availability", Target: "example.invalid:80", Type: model.TaskTypeTCPPing,
			Duration: 60, Cover: model.ServiceCoverIgnoreAll, SkipServers: map[uint64]bool{1: true},
		}))
	}))
	_, err = batchDeleteServer(cleanupReq(t, 100, model.RoleMember, []uint64{1}))
	require.NoError(t, err)
	require.True(t, observed)
	select {
	case task := <-remaining.sent:
		require.Equal(t, id, task.Id)
	case <-time.After(time.Second):
		t.Fatal("remaining server did not receive its scheduled task")
	}
	requireNoQueuedCron(t, retiring, excluded)
	require.False(t, stillListed)
	require.Error(t, createErr)
	var count int64
	require.NoError(t, db.Model(&model.Service{}).Count(&count).Error)
	require.Zero(t, count)
	require.Empty(t, singleton.ServiceSentinelShared.GetSortedList())
}

func TestScheduledCronUsesLatestTargetsWithoutRescheduling(t *testing.T) {
	setupBatchDeleteCleanupTest(t)
	seedCleanupServer(t, 1, 100)
	seedCleanupServer(t, 2, 100)
	firstServer, ok := singleton.ServerShared.Get(1)
	require.True(t, ok)
	secondServer, ok := singleton.ServerShared.Get(2)
	require.True(t, ok)
	first := attachCaptureStream(t, 1)
	second := attachCaptureStream(t, 2)
	form := model.CronForm{
		Name: "inventory", TaskType: model.CronTypeCronTask, Scheduler: "@every 1h",
		Command: "echo inventory", Cover: model.CronCoverIgnoreAll, Servers: []uint64{1, 2},
	}
	id, err := createCron(cleanupReq(t, 100, model.RoleMember, form))
	require.NoError(t, err)
	registry := singleton.CronShared
	verifyTargets := func(t *testing.T, registry *singleton.CronClass) {
		t.Helper()
		original, ok := registry.Get(id)
		require.True(t, ok)
		job := registry.Entry(original.CronJobID)
		require.False(t, job.Next.IsZero())
		// Keep both streams observable to catch a closure over stale targets.
		registry.UpdateServers(map[uint64][]uint64{id: {2}}, []uint64{1})
		current, ok := registry.Get(id)
		require.True(t, ok)
		require.Equal(t, []uint64{1, 2}, original.Servers)
		require.Equal(t, []uint64{2}, current.Servers)
		require.Equal(t, job.ID, current.CronJobID)
		require.Equal(t, job.Next, registry.Entry(current.CronJobID).Next)
		job.Job.Run()
		select {
		case task := <-second.sent:
			require.Equal(t, id, task.Id)
			require.Equal(t, form.Command, task.Data)
		case <-time.After(time.Second):
			t.Fatal("scheduled job lost its remaining target")
		}
		registry.UpdateServers(map[uint64][]uint64{id: {}}, []uint64{2})
		job.Job.Run()
		requireNoQueuedCron(t, firstServer, first)
		requireNoQueuedCron(t, secondServer, second)
	}

	t.Run("created", func(t *testing.T) { verifyTargets(t, registry) })
	t.Run("edited", func(t *testing.T) {
		created, ok := registry.Get(id)
		require.True(t, ok)
		oldJob := registry.Entry(created.CronJobID)
		form.Command = "echo refreshed"
		edit := cleanupReq(t, 100, model.RoleMember, form)
		edit.AddParam("id", itoa(id))
		_, err := updateCron(edit)
		require.NoError(t, err)
		oldJob.Job.Run()
		requireNoQueuedCron(t, firstServer, first)
		requireNoQueuedCron(t, secondServer, second)
		verifyTargets(t, registry)
	})
	t.Run("reloaded", func(t *testing.T) {
		loaded := singleton.NewCronClass()
		defer loaded.Close()
		verifyTargets(t, loaded)
	})
}
