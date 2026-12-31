package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDockerAlertBoundaries(t *testing.T) {
	r := &Rule{Type: "docker", Cover: 1, Duration: 60, Ignore: map[uint64]bool{1: true}, Docker: &DockerCondition{Kind: "stopped"}}
	a := AlertRule{Rules: []*Rule{r}, NotificationGroupID: 1, TriggerMode: 1}
	a.UserID = 1
	require.True(t, a.ValidDockerRule())
	r.Ignore[2] = true
	require.True(t, a.ValidDockerRule())
	r.Ignore = nil
	require.False(t, a.ValidDockerRule())
	r.Cover = RuleCoverAll
	require.True(t, a.ValidDockerRule())
	require.False(t, a.IsSafeToEvaluate())
	a.FailTriggerTasks = []uint64{3}
	require.False(t, a.ValidDockerRule())
	a.FailTriggerTasks = nil
	r.Docker.Kind = "invalid"
	require.False(t, a.ValidDockerRule())
	c := DockerContainer{Crash: true, Restarts: "1 2", Name: "web"}
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "crash")
	require.NotContains(t, string(raw), "restarts")
}
