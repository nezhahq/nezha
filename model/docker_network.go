package model

import (
	"encoding/json"
	pb "github.com/nezhahq/nezha/proto"
	"net/netip"
)

// Store only the validated HTTP projection, keeping immutable rows comparable.
type DockerPorts string

func (p DockerPorts) MarshalJSON() ([]byte, error) { return []byte(p), nil }

type dockerBinding struct {
	IP          string `json:",omitempty"`
	PublicPort  uint32 `json:",omitempty"`
	PrivatePort uint32
	Type        string
}

func validatedBindings(b *pb.DockerBindings) DockerPorts {
	if len(b.Ports) > 64 {
		return ""
	}
	if b.Limited {
		return `"limit"`
	}
	ports := make([]dockerBinding, len(b.Ports))
	for i, p := range b.Ports {
		if p.PrivatePort == 0 || p.PrivatePort > 65535 || p.PublicPort > 65535 || (p.Type != "tcp" && p.Type != "udp" && p.Type != "sctp") {
			return ""
		}
		if p.Ip != "" {
			addr, err := netip.ParseAddr(p.Ip)
			if err != nil || addr.Zone() != "" || p.PublicPort == 0 {
				return ""
			}
		}
		ports[i] = dockerBinding{p.Ip, p.PublicPort, p.PrivatePort, p.Type}
	}
	raw, _ := json.Marshal(ports)
	return DockerPorts(raw)
}
