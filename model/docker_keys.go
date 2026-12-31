package model

import (
	"bytes"
	"encoding/json"
	"io"
)

// Only the compact Agent wire format is admitted. Page rows are a separate projection.
type shortDockerRow struct {
	Compose  *bool           `json:"o"`
	Crash    bool            `json:"x"`
	Restarts string          `json:"r"`
	Mode     string          `json:"m"`
	Ports    json.RawMessage `json:"p,omitempty"`
	Created  int64           `json:"c"`
	Started  int64           `json:"t"`
	ID       string          `json:"i"`
	Name     string          `json:"n"`
	Image    string          `json:"g"`
	State    string          `json:"s"`
	Health   string          `json:"h"`
}

func strictDockerJSON(data []byte, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

// Intern the two values so immutable page rows remain comparable.
var dockerOrigins = [2]bool{false, true}

func expandDockerRows(rows []shortDockerRow) ([]DockerContainer, bool) {
	if rows == nil {
		return nil, true
	}
	if len(rows) > 512 {
		return nil, false
	}
	result := make([]DockerContainer, len(rows))
	for i, r := range rows {
		c := DockerContainer{ID: r.ID, Name: r.Name, Image: r.Image, State: r.State, Health: r.Health, Mode: r.Mode, Created: r.Created, Started: r.Started}
		c.Crash = r.Crash
		if len(r.Restarts) <= 192 {
			c.Restarts = r.Restarts
		}
		if r.Compose != nil {
			c.Compose = &dockerOrigins[0]
			if *r.Compose {
				c.Compose = &dockerOrigins[1]
			}
		}
		if len(r.Ports) > 0 {
			c.Ports = validatedBindings(r.Ports)
			if c.Ports == "" {
				return nil, false
			}
		}
		result[i] = c
	}
	return result, true
}
