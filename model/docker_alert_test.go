package model

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestDockerAlertBoundaries(t *testing.T) {
	r := &Rule{Type: "docker", Cover: 1, Duration: 60, Ignore: map[uint64]bool{1: true}, Docker: &DockerCondition{Kind: "stopped"}}
	a := AlertRule{Rules: []*Rule{r}, NotificationGroupID: 1, TriggerMode: 1}
	a.UserID = 1
	require.EqualValues(t, 1, a.DockerTarget())
	require.False(t, a.IsSafeToEvaluate())
	a.FailTriggerTasks = []uint64{3}
	require.Zero(t, a.DockerTarget())
	a.FailTriggerTasks = nil
	r.Docker.Kind = "invalid"
	require.Zero(t, a.DockerTarget())
	c := DockerContainer{Crash: true, Restarts: "1 2", Name: "web"}
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "crash")
	require.NotContains(t, string(raw), "restarts")
}
