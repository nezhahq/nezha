package model

import (
	pb "github.com/nezhahq/nezha/proto"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDockerPatchIsolation(t *testing.T) {
	a := &pb.DockerRow{Id: strings.Repeat("a", 64), Image: "app:v1", State: "running", Name: "a"}
	b := &pb.DockerRow{Id: strings.Repeat("c", 64), Name: "b", State: "running", Image: a.Image}
	full := &pb.DockerReport{Full: true, Rows: []*pb.DockerRow{a, b}}
	rows := applyDocker(full, nil)
	require.Equal(t, a.Image, rows[1].Image)
	e := &pb.DockerReport{Edits: []*pb.DockerEdit{{Id: a.Id, Name: "renamed", State: "paused"}}}
	changed := applyDocker(e, rows)
	require.Equal(t, a.Image, changed[1].Image)
	require.Equal(t, "running", rows[0].State)
	stamp := int64(99)
	e.Edits[0] = &pb.DockerEdit{Id: a.Id, Name: a.Name, State: "running", Started: &stamp}
	require.Equal(t, stamp, applyDocker(e, rows)[0].Started)
	require.Zero(t, rows[0].Started)
	changed = applyDocker(e, rows)
	stamp = 0
	require.Zero(t, applyDocker(e, changed)[0].Started)
	require.Equal(t, int64(99), changed[0].Started)
	e.Removed = []string{a.Id}
	require.Nil(t, applyDocker(e, rows))
	e.Removed = nil
	e.Rows = []*pb.DockerRow{a}
	require.Nil(t, applyDocker(e, rows))
	b.Image = "^0"
	require.Nil(t, applyDocker(full, nil))
}
