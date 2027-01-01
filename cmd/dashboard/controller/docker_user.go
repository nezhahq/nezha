package controller

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
)

func getUserContainers(c *gin.Context) (*model.DockerInventory, error) {
	return readDockerInventory(c, true)
}

// Require a previously successful sample, including a genuine empty list.
// On failure never expose the previous rows, change history, or unrelated metadata.
func userSnapshot(v model.DockerInventory, probe bool, version string) *model.DockerInventory {
	out := &model.DockerInventory{Status: v.Status}
	if v.UpdatedAt == 0 && v.Status != "ready" && v.Status != "offline" {
		out.Status = "unavailable"
	}
	if probe || out.Status != "ready" {
		return out
	}
	out.ServerTime = time.Now().Unix()
	out.UpdatedAt = v.UpdatedAt
	out.Version = v.Version
	if version != "" && version == v.Version {
		out.Unchanged = true
		return out
	}
	out.Containers = make([]model.DockerContainer, len(v.Containers))
	for i, r := range v.Containers {
		out.Containers[i] = model.DockerContainer{Mode: r.Mode, Ports: r.Ports, ID: r.ID, Name: r.Name, Image: r.Image, State: r.State, Health: r.Health, Created: r.Created, Started: r.Started}
	}
	return out
}

// Public views never expose identifiers, versions or history.
func publicSnapshot(v model.DockerInventory, probe bool) *model.DockerInventory {
	out := userSnapshot(v, true, "")
	if !probe && out.Status == "ready" {
		var counts [4]int
		for _, r := range v.Containers {
			counts[0]++
			switch r.State {
			case "running":
				counts[1]++
				if r.Health == "unhealthy" {
					counts[3]++
				}
			case "exited":
				counts[2]++
			case "dead", "restarting":
				counts[3]++
			}
		}
		out.Summary = &counts
	}
	return out
}
