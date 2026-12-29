package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
)

func startOAuthBindFlow(t *testing.T, session *mcpOAuthTestSession) (string, *http.Cookie) {
	t.Helper()
	start := session.request(t, http.MethodGet, "/api/v1/oauth2/github?type=2", nil, true)
	var body struct {
		Success bool                      `json:"success"`
		Data    model.Oauth2LoginResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(start.Body.Bytes(), &body), start.Body.String())
	require.True(t, body.Success, start.Body.String())
	redirect, err := url.Parse(body.Data.Redirect)
	require.NoError(t, err)
	var stateCookie *http.Cookie
	for _, cookie := range start.Result().Cookies() {
		if cookie.Name == "nz-o2s" {
			stateCookie = cookie
		}
	}
	require.NotNil(t, stateCookie)
	return redirect.Query().Get("state"), stateCookie
}

func TestOAuth2BindCallbackIdentityOwnership(t *testing.T) {
	for _, tc := range []struct {
		name          string
		existingOwner string
		openID        string
		wantStatus    int
		wantError     string
		wantOwner     string
		wantBinds     int64
	}{
		{name: "new identity creates binding", openID: "new-open-id", wantStatus: http.StatusFound, wantOwner: "self", wantBinds: 1},
		{name: "deleted user releases identity", existingOwner: "deleted", openID: "released-open-id", wantStatus: http.StatusFound, wantOwner: "self", wantBinds: 1},
		{name: "historical orphan is reclaimed", existingOwner: "orphan", openID: "orphan-open-id", wantStatus: http.StatusFound, wantOwner: "self", wantBinds: 1},
		{name: "same user re-binds own identity", existingOwner: "self", openID: "own-open-id", wantStatus: http.StatusFound, wantOwner: "self", wantBinds: 1},
		{name: "identity owned by another user is rejected", existingOwner: "other", openID: "taken-open-id", wantStatus: http.StatusOK, wantError: `"error":"this account is already bound to another user"`, wantOwner: "other", wantBinds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := setupMCPOAuthSession(t)
			previousCache := singleton.Cache
			singleton.Cache = cache.New(time.Minute, time.Minute)
			t.Cleanup(func() { singleton.Cache = previousCache })
			previousUsers, previousSecrets := singleton.UserInfoMap, singleton.AgentSecretToUserId
			singleton.UserInfoMap, singleton.AgentSecretToUserId = map[uint64]model.UserInfo{}, map[string]uint64{}
			t.Cleanup(func() { singleton.UserInfoMap, singleton.AgentSecretToUserId = previousUsers, previousSecrets })
			require.NoError(t, singleton.DB.AutoMigrate(&model.Oauth2Bind{}))

			other := model.User{Username: "other-oauth-owner", Role: model.RoleMember}
			require.NoError(t, singleton.DB.Create(&other).Error)
			require.NotEqual(t, session.userID, other.ID)

			ownerID := session.userID
			if tc.existingOwner != "" {
				if tc.existingOwner != "self" {
					ownerID = other.ID
				}
				require.NoError(t, singleton.DB.Create(&model.Oauth2Bind{
					UserID: ownerID, Provider: "github", OpenID: tc.openID,
				}).Error)
			}

			switch tc.existingOwner {
			case "deleted":
				require.NoError(t, singleton.DB.AutoMigrate(&model.Server{}, &model.Cron{}, &model.ServerTransfer{}))
				deleted, err := singleton.DeleteUsers([]uint64{other.ID}, newGormError)
				require.NoError(t, err)
				require.Equal(t, []uint64{other.ID}, deleted)
				var count int64
				require.NoError(t, singleton.DB.Model(&model.Oauth2Bind{}).Where("user_id = ?", other.ID).Count(&count).Error)
				require.Zero(t, count)
			case "orphan":
				// Simulate a database created before user deletion removed bindings.
				require.NoError(t, singleton.DB.Delete(&other).Error)
			}

			singleton.Conf.Oauth2 = map[string]*model.Oauth2Config{"github": {
				ClientID: "dashboard", ClientSecret: "secret",
				Endpoint:    model.Oauth2Endpoint{AuthURL: "https://provider.example.invalid/authorize", TokenURL: "https://provider.example.invalid/token"},
				UserInfoURL: "https://provider.example.invalid/userinfo", UserIDPath: "id",
			}}

			state, stateCookie := startOAuthBindFlow(t, session)

			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			http.DefaultTransport = oauthUserInfoTransport(func(request *http.Request) (*http.Response, error) {
				body := `{"access_token":"synthetic-provider-token","token_type":"Bearer"}`
				if request.URL.Path == "/userinfo" {
					body = `{"id":"` + tc.openID + `"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})

			callback := httptest.NewRequest(http.MethodGet, "https://example.com/api/v1/oauth2/callback?code=synthetic-code&state="+url.QueryEscape(state), nil)
			callback.AddCookie(session.cookie)
			callback.AddCookie(stateCookie)
			response := httptest.NewRecorder()
			session.router.ServeHTTP(response, callback)

			var issued *http.Cookie
			for _, cookie := range response.Result().Cookies() {
				if cookie.Name == "nz-jwt" {
					issued = cookie
				}
			}
			if tc.wantError != "" {
				require.Equal(t, tc.wantStatus, response.Code, response.Body.String())
				require.Contains(t, response.Body.String(), tc.wantError)
				require.Nil(t, issued, "a rejected bind must not issue a session cookie")
			} else {
				require.Equal(t, tc.wantStatus, response.Code, response.Body.String())
				require.NotNil(t, issued)
			}

			var bind model.Oauth2Bind
			require.NoError(t, singleton.DB.Where("provider = ? AND open_id = ?", "github", tc.openID).First(&bind).Error)
			wantOwnerID := session.userID
			if tc.wantOwner == "other" {
				wantOwnerID = other.ID
			}
			require.Equal(t, wantOwnerID, bind.UserID)

			var binds int64
			require.NoError(t, singleton.DB.Model(&model.Oauth2Bind{}).Where("provider = ? AND open_id = ?", "github", tc.openID).Count(&binds).Error)
			require.Equal(t, tc.wantBinds, binds)
		})
	}
}

func TestDeleteUsersRollsBackOAuthBindings(t *testing.T) {
	user := setupSessionRevocationFixture(t)
	db := singleton.DB
	other := model.User{Username: "remaining-account", Role: model.RoleMember}
	require.NoError(t, db.Create(&other).Error)
	require.NoError(t, db.Create(&[]model.Oauth2Bind{
		{UserID: user.ID, Provider: "github", OpenID: "removed"},
		{UserID: user.ID, Provider: "gitlab", OpenID: "removed"},
		{UserID: other.ID, Provider: "github", OpenID: "remaining"},
	}).Error)
	require.NoError(t, db.Exec("CREATE TRIGGER abort_user_delete BEFORE DELETE ON users BEGIN SELECT RAISE(ABORT, 'user deletion interrupted'); END").Error)
	ids := []uint64{user.ID}
	deleted, err := singleton.DeleteUsers(ids, newGormError)
	require.ErrorContains(t, err, "user deletion interrupted")
	require.Empty(t, deleted)
	var count int64
	require.NoError(t, db.Model(&model.Oauth2Bind{}).Count(&count).Error)
	require.Equal(t, int64(3), count)
	require.NoError(t, db.Exec("DROP TRIGGER abort_user_delete").Error)
	deleted, err = singleton.DeleteUsers(ids, newGormError)
	require.NoError(t, err)
	require.Equal(t, ids, deleted)
	var bindings []model.Oauth2Bind
	require.NoError(t, db.Find(&bindings).Error)
	require.Len(t, bindings, 1)
	require.Equal(t, other.ID, bindings[0].UserID)
}
