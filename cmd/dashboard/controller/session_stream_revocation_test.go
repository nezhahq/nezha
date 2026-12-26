package controller

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/idcodec"
	"github.com/nezhahq/nezha/service/singleton"
)

func newSessionStreamTestContext(t *testing.T, user *model.User, keyID string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/", nil)
	c.Set(model.CtxKeyAuthorizedUser, user)
	if keyID != "" {
		encodedUID, err := idcodec.Encode(user.ID)
		require.NoError(t, err)
		c.Set("JWT_PAYLOAD", jwt.MapClaims{
			jwtClaimUserID: encodedUID,
			jwtClaimKeyID:  keyID,
		})
	}
	return c
}

func registerStreamTestConnection(t *testing.T, c *gin.Context) *atomic.Bool {
	t.Helper()
	cancelled := new(atomic.Bool)
	t.Cleanup(registerStreamConnection(c, func() { cancelled.Store(true) }))
	return cancelled
}

func setupSessionRevocationFixture(t *testing.T) *model.User {
	t.Helper()
	cleanup := setupJWTSessionTest(t)
	t.Cleanup(cleanup)
	require.NoError(t, singleton.DB.AutoMigrate(
		&model.Oauth2Bind{}, &model.APIToken{}, &model.Server{}, &model.Cron{}, &model.ServerTransfer{},
	))

	ensureLocalizerForStreamTests(t)
	singleton.UserLock.Lock()
	originalUsers, originalSecrets := singleton.UserInfoMap, singleton.AgentSecretToUserId
	singleton.UserInfoMap = map[uint64]model.UserInfo{}
	singleton.AgentSecretToUserId = map[string]uint64{}
	singleton.UserLock.Unlock()
	t.Cleanup(func() {
		singleton.UserLock.Lock()
		defer singleton.UserLock.Unlock()
		singleton.UserInfoMap, singleton.AgentSecretToUserId = originalUsers, originalSecrets
	})

	hash, err := bcrypt.GenerateFromPassword([]byte("old-password"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, singleton.DB.Model(&model.User{}).Where("id = ?", 100).Update("password", string(hash)).Error)
	var user model.User
	require.NoError(t, singleton.DB.First(&user, 100).Error)
	return &user
}

func TestLoginSessionStreamIsClosedOnLogout(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	require.NoError(t, singleton.DB.Create(&model.JWTSession{
		KeyID: "session-logout", UserID: user.ID, TokenVersion: user.TokenVersion,
		ExpiresAt: time.Now().Add(time.Hour), IP: "192.0.2.10",
	}).Error)

	c := newSessionStreamTestContext(t, user, "session-logout")
	cancelled := registerStreamTestConnection(t, c)

	_, err := logout(c)
	require.NoError(t, err)
	require.True(t, cancelled.Load(), "logout must close streams opened with the revoked login session")
}

func TestLoginSessionStreamIsClosedOnPasswordChange(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	require.NoError(t, singleton.DB.Create(&model.JWTSession{
		KeyID: "session-password", UserID: user.ID, TokenVersion: user.TokenVersion,
		ExpiresAt: time.Now().Add(time.Hour), IP: "192.0.2.10",
	}).Error)

	streamCtx := newSessionStreamTestContext(t, user, "session-password")
	cancelled := registerStreamTestConnection(t, streamCtx)

	changeCtx := ctxAsMemberWithBody(user.ID, model.ProfileForm{
		OriginalPassword: "old-password", NewUsername: "victim", NewPassword: "new-password",
	})
	changeCtx.Set(model.CtxKeyAuthorizedUser, user)
	_, err := updateProfile(changeCtx)
	require.NoError(t, err)
	require.True(t, cancelled.Load(), "a password change must close streams opened with the user's login sessions")
}

func TestDeletedAccountStreamsAreClosed(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	require.NoError(t, singleton.DB.Create(&model.JWTSession{
		KeyID: "session-deleted", UserID: user.ID, TokenVersion: user.TokenVersion,
		ExpiresAt: time.Now().Add(time.Hour), IP: "192.0.2.10",
	}).Error)

	apiToken := model.APIToken{UserID: user.ID, Name: "deleted-user-token", TokenHash: model.HashAPIToken("nzp_deleted_user_token")}
	require.NoError(t, singleton.DB.Create(&apiToken).Error)

	sessionCtx := newSessionStreamTestContext(t, user, "session-deleted")
	sessionCancelled := registerStreamTestConnection(t, sessionCtx)

	tokenCtx := newSessionStreamTestContext(t, user, "")
	tokenCtx.Set(model.CtxKeyAPIToken, &apiToken)
	tokenCtx.Set(apiTokenCtxKey, &apiToken)
	tokenCancelled := registerStreamTestConnection(t, tokenCtx)

	admin := &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin}
	deleteCtx := ctxAsMemberWithBody(admin.ID, []uint64{user.ID})
	deleteCtx.Set(model.CtxKeyAuthorizedUser, admin)
	_, err := batchDeleteUser(deleteCtx)
	require.NoError(t, err)

	assert.True(t, sessionCancelled.Load(), "deleting an account must close streams opened with its login sessions")
	assert.True(t, tokenCancelled.Load(), "deleting an account must close streams opened with its API tokens")
}

func TestSessionRevocationIsolationAndLateRegistration(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	for _, id := range []string{"phone", "desktop"} {
		require.NoError(t, singleton.DB.Create(&model.JWTSession{
			KeyID: id, UserID: user.ID, TokenVersion: user.TokenVersion, ExpiresAt: time.Now().Add(time.Hour),
		}).Error)
	}
	phone := newSessionStreamTestContext(t, user, "phone")
	desktop := newSessionStreamTestContext(t, user, "desktop")
	api := newSessionStreamTestContext(t, user, "")
	api.Set(apiTokenCtxKey, &model.APIToken{ID: 12, UserID: user.ID, UserVersion: user.TokenVersion})
	otherUser := newSessionStreamTestContext(t, &model.User{Common: model.Common{ID: 101}}, "other-user")
	otherClosed := registerStreamTestConnection(t, otherUser)
	desktopClosed := registerStreamTestConnection(t, desktop)
	apiClosed := registerStreamTestConnection(t, api)
	var closeCount atomic.Int32
	var deregister func()
	deregister = registerStreamConnection(phone, func() {
		closeCount.Add(1)
		deregister()
	})
	t.Cleanup(deregister)
	_, err := logout(phone)
	require.NoError(t, err)
	require.EqualValues(t, 1, closeCount.Load())
	require.True(t, registerStreamTestConnection(t, phone).Load())
	require.False(t, desktopClosed.Load())
	require.False(t, apiClosed.Load())

	transfer := &transferEntry{UserID: user.ID, TokenID: 12, UserVersion: user.TokenVersion}
	inFlight, stop := transferRevokableContext(api, transfer)
	t.Cleanup(stop)
	require.NoError(t, inFlight.Err())
	_, err = updateProfile(profileUpdateContext(t, *user, model.ProfileForm{
		OriginalPassword: "old-password", NewPassword: "new-password",
	}))
	require.NoError(t, err)
	require.ErrorIs(t, inFlight.Err(), context.Canceled)
	late, stopLate := transferRevokableContext(api, transfer)
	t.Cleanup(stopLate)
	require.ErrorIs(t, late.Err(), context.Canceled)
	require.True(t, desktopClosed.Load())
	require.True(t, apiClosed.Load())
	require.True(t, registerStreamTestConnection(t, desktop).Load())
	require.True(t, registerStreamTestConnection(t, api).Load())
	require.False(t, otherClosed.Load())
	require.EqualValues(t, 1, closeCount.Load())

	var current model.User
	require.NoError(t, singleton.DB.First(&current, user.ID).Error)
	require.Equal(t, user.TokenVersion+1, current.TokenVersion)
	fresh := newSessionStreamTestContext(t, &current, "new-login")
	require.False(t, registerStreamTestConnection(t, fresh).Load())
}

func TestSessionRevocationFailureKeepsStreamUntilCommit(t *testing.T) {
	for _, action := range []string{"logout", "profile", "delete"} {
		t.Run(action, func(t *testing.T) {
			user := setupSessionRevocationFixture(t)
			session := model.JWTSession{KeyID: "active", UserID: user.ID, TokenVersion: user.TokenVersion, ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, singleton.DB.Create(&session).Error)
			c := newSessionStreamTestContext(t, user, session.KeyID)
			closed := registerStreamTestConnection(t, c)
			require.False(t, closed.Load())
			event := "UPDATE OF revoked_at ON jwt_sessions"
			if action == "delete" {
				event = "DELETE ON users"
			}
			require.NoError(t, singleton.DB.Exec("CREATE TRIGGER refuse_revocation BEFORE "+event+" BEGIN SELECT RAISE(ABORT, 'revocation failed'); END").Error)
			change := func() error {
				var err error
				switch action {
				case "logout":
					_, err = logout(c)
				case "profile":
					_, err = updateProfile(profileUpdateContext(t, *user, model.ProfileForm{OriginalPassword: "old-password", NewUsername: "updated"}))
				case "delete":
					request := ctxAsMemberWithBody(1, []uint64{user.ID})
					request.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin})
					_, err = batchDeleteUser(request)
				}
				return err
			}
			require.ErrorContains(t, change(), "revocation failed")
			var stored model.User
			require.NoError(t, singleton.DB.First(&stored, user.ID).Error)
			require.Equal(t, user.TokenVersion, stored.TokenVersion)
			require.Equal(t, user.Username, stored.Username)
			require.False(t, closed.Load())
			second := registerStreamTestConnection(t, c)
			require.False(t, second.Load())
			require.NoError(t, singleton.DB.Exec("DROP TRIGGER refuse_revocation").Error)
			require.NoError(t, change())
			require.True(t, closed.Load())
			require.True(t, second.Load())
			require.True(t, registerStreamTestConnection(t, c).Load())
		})
	}
}

func TestOnlineBlockClosesOnlyStreamsInBlockedRange(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	connection := func(ip string) *atomic.Bool {
		c := newSessionStreamTestContext(t, user, "same-login")
		c.Set(model.CtxKeyRealIPStr, ip)
		return registerStreamTestConnection(t, c)
	}
	blocked := connection("2001:db8:1:1::7")
	unaffected := connection("2001:db8:1:2::7")
	_, err := batchBlockOnlineUser(ctxAsMemberWithBody(1, []string{"2001:db8:1:1::4"}))
	require.NoError(t, err)
	require.True(t, blocked.Load())
	require.False(t, unaffected.Load())
}

func TestStaleProfileUpdateCannotInvalidateFreshLoginOrRestoreAccount(t *testing.T) {
	stale := setupSessionRevocationFixture(t)
	change := func(name string) error {
		_, err := updateProfile(profileUpdateContext(t, *stale, model.ProfileForm{OriginalPassword: "old-password", NewUsername: name}))
		return err
	}
	require.NoError(t, change("current"))
	var current model.User
	require.NoError(t, singleton.DB.First(&current, stale.ID).Error)
	session := model.JWTSession{KeyID: "current-login", UserID: current.ID, TokenVersion: current.TokenVersion, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, singleton.DB.Create(&session).Error)
	closed := registerStreamTestConnection(t, newSessionStreamTestContext(t, &current, session.KeyID))
	require.Error(t, change("outdated"))
	require.NoError(t, singleton.DB.First(&current, stale.ID).Error)
	require.Equal(t, "current", current.Username)
	require.Equal(t, stale.TokenVersion+1, current.TokenVersion)
	require.Equal(t, "current", singleton.UserInfoMap[stale.ID].Username)
	require.NoError(t, singleton.DB.First(&session, "key_id = ?", session.KeyID).Error)
	require.Nil(t, session.RevokedAt)
	require.False(t, closed.Load())

	request := ctxAsMemberWithBody(1, []uint64{stale.ID, 101, stale.ID})
	setAuthUser(request, 1, model.RoleAdmin)
	_, err := batchDeleteUser(request)
	require.NoError(t, err)
	require.True(t, closed.Load())
	require.Error(t, change("deleted"))
	var count int64
	require.NoError(t, singleton.DB.Model(&model.User{}).Where("id = ?", stale.ID).Count(&count).Error)
	require.Zero(t, count)
	require.NotContains(t, singleton.UserInfoMap, stale.ID)
	future := newSessionStreamTestContext(t, &model.User{Common: model.Common{ID: 101}}, "future")
	require.False(t, registerStreamTestConnection(t, future).Load())
}
