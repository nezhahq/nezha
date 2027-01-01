package controller

import (
	"strconv"
	"testing"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
	"github.com/stretchr/testify/require"
)

func TestDockerUserTab(t *testing.T) {
	cleanup, owner := setupMCPTest(t)
	defer cleanup()
	c := dockerReadContext("7", "/tab?probe=1")
	_, err := getUserContainers(c)
	require.Error(t, err)
	c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: owner}, Role: model.RoleMember})
	c.Request.Header.Set("X-Nezha-User", strconv.FormatUint(owner, 10))

	v, err := getUserContainers(c)
	require.NoError(t, err)
	require.Equal(t, "disabled", v.Status)
	singleton.Conf.DockerVisibility = "authorized"
	v, err = getUserContainers(c)
	require.NoError(t, err)
	require.Equal(t, "offline", v.Status)
	c.Request.Header.Set("X-Nezha-User", "200")
	_, err = getUserContainers(c)
	require.Error(t, err)
	c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: 200}, Role: model.RoleMember})
	_, err = getUserContainers(c)
	require.Error(t, err)
}

func TestDockerTabDuringTransfer(t *testing.T) {
	_, transferID := setupConfigurationLeaseTransfer(t)
	singleton.Conf.DockerVisibility = "authorized"
	read := func(uid uint64) (*model.DockerInventory, error) {
		c := dockerReadContext("1", "/tab?probe=1")
		c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: uid}, Role: model.RoleMember})
		c.Request.Header.Set("X-Nezha-User", strconv.FormatUint(uid, 10))
		return getUserContainers(c)
	}
	for _, uid := range []uint64{100, 300} {
		_, err := read(uid)
		require.Error(t, err)
	}
	v, err := read(200)
	require.NoError(t, err)
	require.Equal(t, &model.DockerInventory{Status: "pending"}, v)
	ok, _, err := singleton.ServerTransferShared.MarkVerified(1, transferID)
	require.NoError(t, err)
	require.True(t, ok)
	v, err = read(200)
	require.NoError(t, err)
	require.Equal(t, "offline", v.Status)
}

func TestDockerUserProjection(t *testing.T) {
	v := model.DockerInventory{Status: "ready", Version: "v1", UpdatedAt: 10, Containers: []model.DockerContainer{{ID: "one", Created: 1, Started: 2, Image: "example", Name: "test"}}}
	probe := userSnapshot(v, true, "")
	require.Nil(t, probe.Containers)
	require.Empty(t, probe.Version)
	require.Zero(t, probe.ServerTime)
	require.Zero(t, publicSnapshot(v, false).ServerTime)
	same := userSnapshot(v, false, "v1")
	require.True(t, same.Unchanged)
	require.Nil(t, same.Containers)
	view := userSnapshot(v, false, "old")
	require.Positive(t, view.ServerTime)
	require.EqualValues(t, 2, view.Containers[0].Started)

	for _, status := range []string{"offline", "stale", "error", "unavailable"} {
		v.Status = status
		require.Nil(t, userSnapshot(v, false, "").Containers)
	}
	v.Status = "error"
	v.UpdatedAt = 0
	require.Equal(t, "unavailable", userSnapshot(v, true, "").Status)
}

func TestDockerPublicAccess(t *testing.T) {
	cleanup, _ := setupMCPTest(t)
	defer cleanup()
	node, _ := singleton.ServerShared.Get(7)
	c := dockerReadContext("7", "/tab?version=spoof")
	c.Request.Header.Set("X-Nezha-User", "0")
	require.Equal(t, "hidden", visibility(model.ConfigDashboard{}))
	singleton.Conf.DockerVisibility = "authorized"
	require.Equal(t, "authorized", visibility(singleton.Conf.ConfigDashboard))
	_, err := getUserContainers(c)
	require.Error(t, err)
	singleton.Conf.DockerVisibility = "public"
	node.HideForGuest = true
	_, err = getUserContainers(c)
	require.Error(t, err)
	node.HideForGuest = false
	singleton.Conf.ForceAuth = true
	_, err = getUserContainers(c)
	require.Error(t, err)
	singleton.Conf.ForceAuth = false
	v, err := getUserContainers(c)
	require.NoError(t, err)
	require.Empty(t, v.Version)
	require.Nil(t, v.Containers)
	singleton.Conf.DockerVisibility = "invalid"
	require.Equal(t, "hidden", visibility(singleton.Conf.ConfigDashboard))
}
