package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func dockerReadContext(id, suffix string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/v1/server/"+id+"/containers"+suffix, nil)
	c.Params = gin.Params{{Key: "id", Value: id}}
	return c
}

func TestDockerInventoryPermissions(t *testing.T) {
	cleanup, owner := setupMCPTest(t)
	defer cleanup()
	read := func(id string, user *model.User) (*model.DockerInventory, error) {
		c := dockerReadContext(id, "")
		if user != nil {
			c.Set(model.CtxKeyAuthorizedUser, user)
		}
		result, err := getDockerInventory(c)
		require.Equal(t, "private, no-store", c.Writer.Header().Get("Cache-Control"))
		return result, err
	}
	alice := &model.User{Common: model.Common{ID: owner}, Role: model.RoleMember}
	bob := &model.User{Common: model.Common{ID: 200}, Role: model.RoleMember}
	_, err := read("7", nil)
	require.Error(t, err)
	_, foreign := read("7", bob)
	_, unknown := read("9999", bob)
	require.Error(t, foreign)
	require.EqualError(t, unknown, foreign.Error())
	result, err := read("7", alice)
	require.NoError(t, err)
	require.Equal(t, "offline", result.Status)
	bob.Role = model.RoleAdmin
	_, err = read("7", bob)
	require.NoError(t, err)
}

func TestDockerInventoryRejectsPAT(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	defer cleanup()
	_, plain := mkToken(t, uid, []string{model.ScopeServerRead, model.ScopeServerWrite}, []uint64{7})
	r := gin.New()
	r.GET("/api/v1/server/:id/containers", apiTokenAuthMiddleware(), restPATForbiddenMiddleware(), commonHandler(getDockerInventory))
	ts := httptest.NewServer(r)
	defer ts.Close()
	resp := doReq(t, ts, "GET", "/api/v1/server/7/containers", plain)
	defer resp.Body.Close()
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestDockerReadIdentity(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	defer cleanup()
	c := dockerReadContext("7", "/tab?probe=1")
	c.Request.Header.Set("X-Nezha-User", "0")
	for _, invalid := range []any{(*model.User)(nil), &model.User{}, "not-a-user"} {
		c.Set(model.CtxKeyAuthorizedUser, invalid)
		_, err := getUserContainers(c)
		require.Error(t, err)
		_, err = dockerFleet(c)
		require.Error(t, err)
	}
	c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: uid}, Role: model.RoleAdmin})
	c.Set(apiTokenCtxKey, &model.APIToken{})
	require.False(t, dockerAlertAdmin(c))
	_, err := dockerFleet(c)
	require.Error(t, err)
	_, err = getDockerInventory(c)
	require.Error(t, err)
}

func TestComposeTransport(t *testing.T) {
	c := dockerReadContext("7", "")
	r := c.Request
	r.Host, r.RemoteAddr = "127.0.0.1:8008", "127.0.0.1:1009"
	r.Header.Set("X-Nezha-User", "5")
	require.True(t, composeTransport(c, 5))
	require.False(t, composeTransport(c, 6))
	r.Header.Set("X-Forwarded-Proto", "https")
	require.False(t, composeTransport(c, 5))
	require.False(t, protectedDockerTransport(c))
	r.Header.Del("X-Forwarded-Proto")
	r.Host = "example.net"
	require.False(t, composeTransport(c, 5))
	r.Host, r.RemoteAddr = "[::1]", "192.0.2.1:1009"
	require.False(t, composeTransport(c, 5))
	c.Request = httptest.NewRequest("POST", "https://example.net/", nil)
	c.Request.Header.Set("X-Nezha-User", "5")
	require.True(t, composeTransport(c, 5))
}

func TestDockerVersionHints(t *testing.T) {
	now := time.Now()
	v := model.DockerInventory{
		Status: "ready", Version: "new", Manage: true,
		Containers: []model.DockerContainer{{ID: "a", Name: "renamed"}},
	}
	same := adminPage(v, true, "new", now)
	require.True(t, same.Unchanged)
	require.Nil(t, same.Containers)
	for _, hint := range []string{"", "old", "m-new"} {
		page := adminPage(v, true, hint, now)
		require.False(t, page.Unchanged)
		require.Equal(t, v.Containers, page.Containers)
	}
	member := adminPage(v, false, "new", now)
	require.False(t, member.Unchanged)
	require.False(t, member.Manage)
	v.Status = "stale"
	require.Equal(t, model.DockerInventory{Status: "stale"}, adminPage(v, true, "new", now))
}

func TestDockerAuditProjection(t *testing.T) {
	op := singleton.DockerOperation{ID: strings.Repeat("a", 64), Action: "compose", Token: "SENSITIVE", YAML: "SENSITIVE", Confirm: "SENSITIVE", Name: "SENSITIVE"}
	entry := dockerAudit(7, 3, op, &singleton.DockerReply{Code: "uncertain", YAML: "SENSITIVE"})
	require.EqualValues(t, 7, entry.UserID)
	require.EqualValues(t, 3, entry.ServerID)
	require.Equal(t, op.ID, entry.Target)
	require.Equal(t, "docker.compose", entry.Tool)
	require.Equal(t, "uncertain", entry.Outcome)
	b, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NotContains(t, string(b), "SENSITIVE")
}
