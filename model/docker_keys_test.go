package model

import (
	pb "github.com/nezhahq/nezha/proto"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestNegotiatedDockerRows(t *testing.T) {
	id := strings.Repeat("c", 64)
	full := `{"e":1,"l":1000,"f":[{"o":false,"n":"app","m":"bridge","i":"` + id + `","g":"app:1","s":"running","h":"healthy","c":99,"t":100,"p":[{"a":"::1","u":8080,"d":80,"y":"tcp"}]}]}`
	var snap dockerSnapshot

	send := func(seq uint64, data string) {
		snap.receive(&pb.TaskResult{Successful: true, Data: data, Id: seq}, time.Unix(1000, 0))
	}
	send(1, full)
	require.Equal(t, "ready", snap.Status)
	require.Contains(t, string(snap.Containers[0].Ports), `"u":8080`)
	send(2, `{"j":{"`+id+`":{"n":"app","s":"running","h":"unhealthy"}}}`)
	require.Equal(t, "unhealthy", snap.Containers[0].Health)
	send(4, `{"d":["`+id+`"]}`)
	require.True(t, snap.desynced)
	send(5, full)
	require.False(t, snap.desynced)
	for _, invalid := range []string{`{"full":[]}`, `{"f":[],"full":[]}`, strings.Replace(full, `"n":`, `"name":"x","n":`, 1), strings.Replace(full, `"a":`, `"IP":"x","a":`, 1), full + full} {
		send(6, invalid)
		require.True(t, snap.desynced)
		require.Len(t, snap.Containers, 1)
	}
	send(7, `{"f":[]}`)
	require.Equal(t, "ready", snap.Status)
	require.Empty(t, snap.Containers)
}

func TestDockerEvidenceAndPortBounds(t *testing.T) {
	compose := true
	a := shortDockerRow{Compose: &compose, Crash: true, Restarts: "12 13"}
	rows, ok := expandDockerRows([]shortDockerRow{a, a, {Restarts: strings.Repeat("1", 193)}})
	require.True(t, ok)
	require.True(t, rows[0] == rows[1])
	require.Equal(t, "12 13", rows[0].Restarts)
	require.Empty(t, rows[2].Restarts)
	for _, ports := range []string{"null", "[{}]", `[{"d":88,"a":"private","y":"tcp"}]`, "[" + strings.Repeat("{},", 64) + "{}]"} {
		require.Empty(t, validatedBindings([]byte(ports)))
	}
}
