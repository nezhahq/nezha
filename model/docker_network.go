package model

import (
	"encoding/json"
	"net/netip"
)

// Comparable, canonical JSON for immutable snapshots and compact patches.
// Never retain untrusted raw objects, including extra fields in port entries.
type DockerPorts string

func (p DockerPorts) MarshalJSON() ([]byte, error) { return []byte(p), nil }

type dockerBinding struct {
	IP          string `json:"a,omitempty"`
	PublicPort  uint16 `json:"u,omitempty"`
	PrivatePort uint16 `json:"d"`
	Type        string `json:"y"`
}

func validatedBindings(data []byte) DockerPorts {
	if string(data) == `"limit"` {
		return `"limit"`
	}
	var ports []dockerBinding
	if len(data) > 16<<10 || !strictDockerJSON(data, &ports) || ports == nil || len(ports) > 64 {
		return ""
	}
	for _, b := range ports {
		if b.PrivatePort == 0 || (b.Type != "tcp" && b.Type != "udp" && b.Type != "sctp") {
			return ""
		}
		if b.IP != "" {
			addr, err := netip.ParseAddr(b.IP)
			if err != nil || addr.Zone() != "" || b.PublicPort == 0 {
				return ""
			}
		}
	}
	raw, _ := json.Marshal(ports)
	return DockerPorts(raw)
}
