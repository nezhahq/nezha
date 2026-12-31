package model

import pb "github.com/nezhahq/nezha/proto"

// Intern both values so immutable snapshots remain comparable.
var dockerOrigins = [2]bool{false, true}

func expandDockerRows(rows []*pb.DockerRow) ([]DockerContainer, bool) {
	if len(rows) > 512 {
		return nil, false
	}
	result := make([]DockerContainer, len(rows))
	for i, r := range rows {
		c := DockerContainer{ID: r.Id, Name: r.Name, Image: r.Image, State: r.State, Health: r.Health, Mode: r.NetworkMode, Created: r.Created, Started: r.Started, Crash: r.Crash, Compose: &dockerOrigins[0]}
		if r.Compose {
			c.Compose = &dockerOrigins[1]
		}
		if len(r.Restarts) <= 192 {
			c.Restarts = r.Restarts
		}
		if r.Bindings != nil {
			c.Ports = validatedBindings(r.Bindings)
			if c.Ports == "" {
				return nil, false
			}
		}
		result[i] = c
	}
	return result, true
}
