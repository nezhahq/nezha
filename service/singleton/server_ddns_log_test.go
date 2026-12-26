package singleton

import (
	"bytes"
	"log"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// A DDNS failure while a server is published must name the server by its ID
// and then give the error, not the other way round.
func TestPublishLogsDDNSFailureWithServerIDFirst(t *testing.T) {
	originalConf, originalDDNS := Conf, DDNSShared
	t.Cleanup(func() { Conf, DDNSShared = originalConf, originalDDNS })

	Conf = &ConfigClass{Config: &model.Config{}}
	DDNSShared = &DDNSClass{class: class[uint64, *model.DDNSProfile]{list: map[uint64]*model.DDNSProfile{}}}
	servers := &ServerClass{
		class:    class[uint64, *model.Server]{list: map[uint64]*model.Server{}},
		uuidToID: map[string]uint64{},
	}

	var logged bytes.Buffer
	originalOutput, originalFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(originalOutput)
		log.SetFlags(originalFlags)
	})

	// Profile 7 is not registered, so the update fails before anything is sent.
	servers.Update(&model.Server{
		Common:       model.Common{ID: 42},
		EnableDDNS:   true,
		DDNSProfiles: []uint64{7},
		GeoIP:        &model.GeoIP{IP: model.IP{IPv4Addr: "192.0.2.1"}},
	}, "")

	require.Contains(t, logged.String(),
		"NEZHA>> Failed to update DDNS for server 42: cannot find DDNS profile 7\n")

	logged.Reset()
	require.True(t, servers.ReplaceMetadata(&model.Server{Common: model.Common{ID: 42}, Name: "renamed"}))
	require.Empty(t, logged.String(), "a metadata edit must not trigger a DDNS lookup")
	current, ok := servers.Get(42)
	require.True(t, ok)
	require.True(t, current.EnableDDNS)
	require.Equal(t, []uint64{7}, current.DDNSProfiles)
}
