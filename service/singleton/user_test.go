package singleton

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	pb "github.com/nezhahq/nezha/proto"
)

func setupOnUserDeleteFixture(t *testing.T) (*ServerTransferClass, func()) {
	t.Helper()
	c, transferCleanup := setupTransferFixture(t)

	originalSecretMap := AgentSecretToUserId
	AgentSecretToUserId = make(map[string]uint64)
	require.NoError(t, DB.AutoMigrate(&model.User{}, &model.Oauth2Bind{}, &model.Cron{}, &model.Transfer{}, &model.ServerGroupServer{}))
	originalCronShared := CronShared
	CronShared = &CronClass{
		class: class[uint64, *model.Cron]{list: map[uint64]*model.Cron{}},
	}

	originalLocalizer := Localizer
	Localizer = i18n.NewLocalizer("zh_CN", domain, "translations", i18n.Translations)

	cleanup := func() {
		AgentSecretToUserId = originalSecretMap
		Localizer = originalLocalizer
		CronShared = originalCronShared
		transferCleanup()
	}
	return c, cleanup
}

func TestOrphanedTransferCannotRestoreDeletedOwner(t *testing.T) {
	c, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()

	const fromUser = uint64(100)
	const toUser = uint64(200)
	const serverID = uint64(1)

	seedServerForTransfer(t, serverID, fromUser)

	require.NoError(t, DB.AutoMigrate(&model.User{}))
	require.NoError(t, DB.Create(&model.User{
		Common:      model.Common{ID: fromUser},
		Username:    "alice",
		AgentSecret: "alice-secret",
	}).Error)
	require.NoError(t, DB.Create(&model.User{
		Common:      model.Common{ID: toUser},
		Username:    "bob",
		AgentSecret: "bob-secret",
	}).Error)
	UserLock.Lock()
	UserInfoMap[fromUser] = model.UserInfo{Role: model.RoleMember, AgentSecret: "alice-secret"}
	UserInfoMap[toUser] = model.UserInfo{Role: model.RoleMember, AgentSecret: "bob-secret"}
	UserLock.Unlock()

	tr := initiateAndRegister(t, c, serverID, fromUser, toUser, fromUser)
	require.True(t, c.HasPending(serverID), "precondition: pending transfer published")

	srv, ok := ServerShared.Get(serverID)
	require.True(t, ok)
	require.Equal(t, toUser, srv.GetUserID(), "precondition: pending transfer flipped owner to ToUserID")

	c.OnUsersDeleted([]uint64{fromUser})

	require.False(t, c.HasPending(serverID))
	assertSettled := func() {
		t.Helper()
		var transfer model.ServerTransfer
		require.NoError(t, DB.First(&transfer, tr.ID).Error)
		require.Equal(t, model.ServerTransferStatusCancelled, transfer.Status)
		require.Equal(t, "user deleted", transfer.LastError)
		var stored model.Server
		require.NoError(t, DB.First(&stored, serverID).Error)
		require.Equal(t, toUser, stored.UserID)
		server, listed := ServerShared.Get(serverID)
		require.True(t, listed)
		require.Equal(t, toUser, server.GetUserID())
	}
	assertSettled()
	cancelled, err := c.Cancel(tr.ID)
	require.NoError(t, err)
	require.Nil(t, cancelled)
	assertSettled()
}

func seedDeletionUsers(t *testing.T, ids ...uint64) {
	t.Helper()
	for _, id := range ids {
		user := model.User{Common: model.Common{ID: id}, Username: fmt.Sprintf("admin-%d", id), AgentSecret: fmt.Sprintf("agent-%d", id)}
		require.NoError(t, DB.Create(&user).Error)
		OnUserUpdate(&user)
	}
}

func TestOnUserDeleteProtectsBothEndpointsUntilTransferSettles(t *testing.T) {
	c, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()
	seedDeletionUsers(t, 100, 200, 300)
	seedServerForTransfer(t, 1, 100)
	tr := initiateAndRegister(t, c, 1, 100, 200, 100)
	for _, ids := range [][]uint64{{100}, {200}, {100, 200}, {300, 200}} {
		require.ErrorContains(t, OnUserDelete(ids, fmt.Errorf), "1 项待完成的转移")
		require.True(t, c.HasPending(1))
		var transfer model.ServerTransfer
		require.NoError(t, DB.First(&transfer, tr.ID).Error)
		require.Equal(t, model.ServerTransferStatusPending, transfer.Status)
		server, ok := ServerShared.Get(1)
		require.True(t, ok)
		require.Equal(t, uint64(200), server.GetUserID())
		id, ok := ServerShared.UUIDToID(server.UUID)
		require.True(t, ok)
		require.Equal(t, uint64(1), id)
		var count int64
		require.NoError(t, DB.Model(&model.User{}).Count(&count).Error)
		require.Equal(t, int64(3), count)
		require.Len(t, UserInfoMap, 3)
		require.Len(t, AgentSecretToUserId, 3)
	}
	_, err := c.Cancel(tr.ID)
	require.NoError(t, err)
	require.NoError(t, OnUserDelete([]uint64{200, 300}, fmt.Errorf))
	require.Len(t, UserInfoMap, 1)
	require.Contains(t, UserInfoMap, uint64(100))
	require.Equal(t, map[string]uint64{"agent-100": 100}, AgentSecretToUserId)
	var users []uint64
	require.NoError(t, DB.Model(&model.User{}).Pluck("id", &users).Error)
	require.Equal(t, []uint64{100}, users)
	var server model.Server
	require.NoError(t, DB.First(&server, 1).Error)
	require.Equal(t, uint64(100), server.UserID)
	_, err = c.InitiateExclusive(1, 100, 200, 100)
	require.ErrorContains(t, err, "target user 200 not found")
	require.False(t, c.HasPending(1))
}

func TestOnUserDeleteRejectsEntireBatchAndPreservesHistory(t *testing.T) {
	c, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()
	seedDeletionUsers(t, 100, 200, 300)
	seedServerForTransfer(t, 1, 100)
	seedServerForTransfer(t, 2, 300)
	require.NoError(t, DB.Create(&model.Transfer{ServerID: 1, In: 1234}).Error)
	require.NoError(t, DB.Create(&model.ServerGroupServer{ServerId: 1, ServerGroupId: 4}).Error)
	require.NoError(t, DB.Create(&model.Cron{Common: model.Common{UserID: 100}, Name: "backup"}).Error)
	require.Error(t, OnUserDelete(nil, fmt.Errorf))
	require.Error(t, OnUserDelete([]uint64{200, 0}, fmt.Errorf))
	require.ErrorContains(t, OnUserDelete([]uint64{200, 100, 100}, fmt.Errorf), "1 台服务器、1 个定时任务、0 项待完成的转移")
	var saved model.Transfer
	require.NoError(t, DB.Where("server_id = ?", 1).First(&saved).Error)
	require.Equal(t, uint64(1234), saved.In)
	var group model.ServerGroupServer
	require.NoError(t, DB.Where("server_id = ?", 1).First(&group).Error)
	require.Equal(t, uint64(4), group.ServerGroupId)
	for _, table := range []struct {
		model any
		rows  int64
	}{{&model.Server{}, 2}, {&model.User{}, 3}, {&model.Cron{}, 1}} {
		var count int64
		require.NoError(t, DB.Model(table.model).Count(&count).Error)
		require.Equal(t, table.rows, count)
	}
	require.Len(t, UserInfoMap, 3)
	require.Len(t, AgentSecretToUserId, 3)
	require.NoError(t, DB.Where("user_id = ?", 100).Delete(&model.Cron{}).Error)
	tr := initiateAndRegister(t, c, 1, 100, 300, 100)
	verified, _, err := c.MarkVerified(1, tr.ID)
	require.NoError(t, err)
	require.True(t, verified)
	require.NoError(t, OnUserDelete([]uint64{100}, fmt.Errorf))
	server, ok := ServerShared.Get(1)
	require.True(t, ok)
	require.Equal(t, uint64(300), server.GetUserID())
	require.NotContains(t, UserInfoMap, uint64(100))
	require.NotContains(t, AgentSecretToUserId, "agent-100")
}

func TestOnUserDeleteRollsBackFailedBatch(t *testing.T) {
	_, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()
	seedDeletionUsers(t, 100, 200)
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_user_delete BEFORE DELETE ON users WHEN OLD.id=200 BEGIN SELECT RAISE(ABORT, 'delete rejected'); END").Error)
	require.ErrorContains(t, OnUserDelete([]uint64{100, 200}, fmt.Errorf), "delete rejected")
	var users []uint64
	require.NoError(t, DB.Model(&model.User{}).Order("id").Pluck("id", &users).Error)
	require.Equal(t, []uint64{100, 200}, users)
	require.Len(t, UserInfoMap, 2)
	require.Len(t, AgentSecretToUserId, 2)
}

type fakeStateStream struct {
	pb.NezhaService_ReportSystemStateServer
}

// Deleting the source user of a Pending transfer leaves the server with
// ToUserID without MarkVerified and without a rollback. Everything the source
// side holds as that server's agent must end with it: the open RequestTask /
// ReportSystemState streams, and the credentials of an EARLIER transfer that
// Register keeps alive for the Pending window.
func TestOrphanedTransferEndsSourceSideAgentAccess(t *testing.T) {
	c, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()

	const fromUser = uint64(100)
	const toUser = uint64(200)
	// recoveryServer: the earlier transfer was cancelled and its rollback is
	// still unacknowledged (terminalSecretRecovery). ackedServer: the agent
	// already rotated to the rollback secret (verifiedHandshakes).
	const recoveryServer = uint64(1)
	const ackedServer = uint64(2)

	require.NoError(t, DB.AutoMigrate(&model.User{}))
	require.NoError(t, DB.Create(&model.User{
		Common:      model.Common{ID: fromUser},
		Username:    "alice",
		AgentSecret: "alice-secret",
	}).Error)

	originalHook := ServerTransferStreamRevocationHook
	defer func() { ServerTransferStreamRevocationHook = originalHook }()
	ServerTransferStreamRevocationHook = nil

	cancelled := make(map[uint64]*model.ServerTransfer)
	for _, serverID := range []uint64{recoveryServer, ackedServer} {
		seedServerForTransfer(t, serverID, fromUser)
		tr := initiateAndRegister(t, c, serverID, fromUser, toUser, fromUser)
		_, err := c.Cancel(tr.ID)
		require.NoError(t, err)
		cancelled[serverID] = tr
	}
	require.NoError(t, c.MarkRevertDelivered(ackedServer, cancelled[ackedServer].ID))
	_, _, admitted := c.LookupByTerminalSecretRecovery(cancelled[recoveryServer].RevertHandshakeSecret)
	require.True(t, admitted, "precondition: the cancelled transfer's rollback secret is in its recovery window")
	_, admitted = c.LookupServerByVerifiedHandshakeSecret(cancelled[ackedServer].RevertHandshakeSecret)
	require.True(t, admitted, "precondition: the acknowledged rollback secret is the agent's long-term credential")

	leases := make(map[uint64]model.StateStreamLease)
	for _, serverID := range []uint64{recoveryServer, ackedServer} {
		initiateAndRegister(t, c, serverID, fromUser, toUser, fromUser)
		srv, ok := ServerShared.Get(serverID)
		require.True(t, ok)
		srv.SetTaskStream(newFakeTaskStream())
		leases[serverID] = srv.AttachStateStream(&fakeStateStream{})
		require.True(t, leases[serverID].UpdateState(&model.HostState{}, time.Now()), "precondition: state stream is live")
		require.True(t, ServerControlTransitioning(serverID), "precondition: the destination user is held back while Pending")
	}

	var revoked []uint64
	ServerTransferStreamRevocationHook = func(serverID uint64) { revoked = append(revoked, serverID) }

	c.OnUsersDeleted([]uint64{fromUser})

	for _, serverID := range []uint64{recoveryServer, ackedServer} {
		srv, ok := ServerShared.Get(serverID)
		require.True(t, ok)
		require.Equal(t, toUser, srv.GetUserID(), "server %d stays with the surviving ToUserID", serverID)
		require.Nil(t, srv.GetTaskStream(),
			"server %d: the task stream opened on the deleted user's side must be detached", serverID)
		require.False(t, leases[serverID].UpdateState(&model.HostState{}, time.Now()),
			"server %d: the state stream opened on the deleted user's side must be refused", serverID)
		require.False(t, ServerControlTransitioning(serverID),
			"server %d: the new owner must not stay locked out by a stale credential slot", serverID)
	}
	require.ElementsMatch(t, []uint64{recoveryServer, ackedServer}, revoked,
		"IOStreams of the affected servers must be revoked")

	for _, secret := range []string{cancelled[recoveryServer].HandshakeSecret, cancelled[recoveryServer].RevertHandshakeSecret} {
		_, _, admitted := c.LookupByTerminalSecretRecovery(secret)
		require.False(t, admitted, "a secret of the earlier, cancelled transfer must not authenticate as the new owner's server")
	}
	_, admitted = c.LookupServerByVerifiedHandshakeSecret(cancelled[ackedServer].RevertHandshakeSecret)
	require.False(t, admitted, "the earlier transfer's acknowledged rollback secret must not authenticate as the new owner's server")
}
