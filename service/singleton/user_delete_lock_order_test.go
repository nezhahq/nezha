package singleton

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// The alert check holds the alerts lock and then reads the user table for every
// server; handling a monitor result takes the server list lock first. Deleting
// a user took those locks while it still held the user lock, so the two sides
// waited for each other forever and every Agent login hung with them.
func TestOnUserDeleteRejectsWithoutWaitingForAlerts(t *testing.T) {
	_, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()
	const user = uint64(100)
	const serverID = uint64(1)
	seedServerForTransfer(t, serverID, user)
	require.NoError(t, DB.AutoMigrate(&model.User{}))
	require.NoError(t, DB.Create(&model.User{Common: model.Common{ID: user}, Username: "alice", AgentSecret: "alice-secret"}).Error)
	UserLock.Lock()
	UserInfoMap[user] = model.UserInfo{Role: model.RoleMember, Username: "alice", AgentSecret: "alice-secret"}
	UserLock.Unlock()

	AlertsLock.RLock()
	defer AlertsLock.RUnlock()
	done := make(chan error, 1)
	go func() { done <- OnUserDelete([]uint64{user}, fmt.Errorf) }()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "1 台服务器")
	case <-time.After(5 * time.Second):
		t.Fatal("ownership check waited on the alert lock")
	}
	_, known := lookupServerOwner(user)
	require.True(t, known)
	server, listed := ServerShared.Get(serverID)
	require.True(t, listed)
	require.Equal(t, user, server.GetUserID())
}

func TestUserDeletionSerializesWithNewResources(t *testing.T) {
	_, cleanup := setupOnUserDeleteFixture(t)
	defer cleanup()
	seedDeletionUsers(t, 100, 200)
	writing, release := make(chan struct{}), make(chan struct{})
	created, deleted := make(chan error, 1), make(chan error, 1)
	go func() {
		created <- WithResourceOwner(100, func() error {
			close(writing)
			<-release
			return DB.Create(&model.Cron{Common: model.Common{UserID: 100}, Name: "scheduled"}).Error
		})
	}()
	<-writing
	go func() { deleted <- OnUserDelete([]uint64{100}, fmt.Errorf) }()
	close(release)
	require.NoError(t, <-created)
	require.ErrorContains(t, <-deleted, "1 个定时任务")
	require.NoError(t, OnUserDelete([]uint64{200}, fmt.Errorf))
	called := false
	require.ErrorContains(t, WithResourceOwner(200, func() error { called = true; return nil }), "not found")
	require.False(t, called)
}
