package controller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nezhahq/nezha/model"
	"github.com/stretchr/testify/require"
)

func TestDockerNetworkProjection(t *testing.T) {
	row := model.DockerContainer{ID: "a", Name: "app", Mode: "container:secret", Ports: `[{"IP":"192.0.2.3","PublicPort":18080,"PrivatePort":80,"Type":"tcp"}]`}
	raw := model.DockerInventory{Status: "ready", Version: "v1", Session: "s", Containers: []model.DockerContainer{row}}
	now := time.Now()
	read := func(admin bool, base string) model.DockerInventory {
		return adminPage(raw, admin, base, now)
	}
	check := func(v model.DockerInventory) {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		for _, secret := range []string{"192.0.2.", "2001:", "18080", "secret", "private", "network_mode", "ports", "Type"} {
			require.NotContains(t, string(data), secret)
		}
	}
	admin := read(true, "")
	require.Contains(t, string(admin.Containers[0].Ports), "18080")
	require.NotContains(t, string(admin.Containers[0].Ports), "private")
	member := read(false, admin.Version)
	require.Equal(t, row.Ports, member.Containers[0].Ports)
	require.False(t, member.Unchanged)
	require.Equal(t, row.Mode, member.Containers[0].Mode)
	require.True(t, read(false, member.Version).Unchanged)
	user := userSnapshot(raw, false, "")
	check(*publicSnapshot(raw, false))
	require.Equal(t, row.Ports, user.Containers[0].Ports)
	raw.Version = "v2"
	raw.Containers = []model.DockerContainer{{ID: "a", Name: "app", Mode: "secret-net", Ports: "[]"}}
	updated := userSnapshot(raw, false, user.Version)
	require.Equal(t, "secret-net", updated.Containers[0].Mode)
	require.False(t, updated.Unchanged)
	require.Equal(t, model.DockerPorts("[]"), updated.Containers[0].Ports)
	check(*publicSnapshot(raw, false))
	require.Equal(t, "secret-net", read(true, member.Version).Containers[0].Mode)
}
