package controller

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

const fleetBatch = 32

type fleetNode struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
	model.DockerInventory
}

type fleetPage struct {
	Disabled bool        `json:"disabled,omitempty"`
	Nodes    []fleetNode `json:"nodes"`
	Next     uint64      `json:"next,omitempty"`
}

// Version hints are not a selection or an authorization grant.
func fleetHints(raw string) map[uint64]string {
	if len(raw) > 4096 || strings.Count(raw, ",") >= fleetBatch {
		return nil
	}
	hints := make(map[uint64]string)
	for part := range strings.SplitSeq(raw, ",") {
		key, v, ok := strings.Cut(part, ":")
		if !ok || len(v) > 80 {
			continue
		}
		id, err := strconv.ParseUint(key, 10, 64)
		if err == nil && id > 0 {
			hints[id] = v
		}
	}
	return hints
}

// Snapshot projection only. Never call Docker, start a check or return host metadata.
func dockerFleet(c *gin.Context) (*fleetPage, error) {
	c.Header("Cache-Control", "private, no-store")
	uid, valid := dockerIdentity(c)
	if !valid || uid == 0 {
		return nil, errors.New("permission denied")
	}
	result := &fleetPage{Nodes: []fleetNode{}}

	after, err := strconv.ParseUint(c.DefaultQuery("after", "0"), 10, 64)
	if err != nil {
		return nil, errors.New("invalid cursor")
	}
	versions := fleetHints(c.GetHeader("X-Nezha-Inventory"))
	ids := make([]uint64, 0)
	for id, s := range singleton.ServerShared.GetList() {
		if id > after && s != nil && s.HasPermission(c) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	now := time.Now()
	for _, id := range ids {
		release, s := dockerNode(c, uid, id)
		if s == nil {
			continue
		}
		if len(result.Nodes) == fleetBatch {
			release()
			result.Next = result.Nodes[fleetBatch-1].ID
			break
		}
		v := dockerAccess(c, id, s.DockerInventory(now), versions[id], now)
		if v.Status != "ready" {
			v.Polling = false
		}
		result.Nodes = append(result.Nodes, fleetNode{ID: id, Name: s.Name, DockerInventory: v})
		release()
	}
	return result, nil
}
