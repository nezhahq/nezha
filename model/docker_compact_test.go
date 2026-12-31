package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDockerPatchIsolation(t *testing.T) {
	a := shortDockerRow{ID: strings.Repeat("a", 64), Image: "app:v1", State: "running", Name: "a"}
	b := shortDockerRow{ID: strings.Repeat("c", 64), Name: "b", State: "running", Image: a.Image}
	full := dockerPatch{Full: []shortDockerRow{a, b}}
	rows := full.apply(nil)
	require.Equal(t, a.Image, rows[1].Image)
	e := dockerPatch{Edit: map[string]dockerEdit{a.ID: {Name: "renamed", State: "paused"}}}
	changed := e.apply(rows)
	require.Equal(t, a.Image, changed[1].Image)
	require.Equal(t, "running", rows[0].State)
	stamp := int64(99)
	e.Edit[a.ID] = dockerEdit{Name: a.Name, State: "running", Started: &stamp}
	require.Equal(t, stamp, e.apply(rows)[0].Started)
	require.Zero(t, rows[0].Started)
	changed = e.apply(rows)
	stamp = 0
	require.Zero(t, e.apply(changed)[0].Started)
	require.Equal(t, int64(99), changed[0].Started)
	e.Remove = []string{a.ID}
	require.Nil(t, e.apply(rows))
	e.Remove = nil
	e.Upsert = []shortDockerRow{a}
	require.Nil(t, e.apply(rows))
	b.Image = "^0"
	require.Nil(t, (dockerPatch{Full: []shortDockerRow{a, b}}).apply(nil))
}
