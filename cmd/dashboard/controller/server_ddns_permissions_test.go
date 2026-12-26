package controller

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func ginParamsID(id string) gin.Params {
	return gin.Params{{Key: "id", Value: id}}
}

func TestServerWriteTokenCannotBindOwnerDDNSProfileOrOverrideDomains(t *testing.T) {
	t.Cleanup(setupTenancyTest(t))
	require.NoError(t, singleton.DB.AutoMigrate(&model.Server{}, &model.APIToken{}))

	const owner = uint64(10)
	profile := model.DDNSProfile{
		Common: model.Common{ID: 2, UserID: owner}, Name: "dns zone", Provider: model.ProviderDummy,
		MaxRetries: 1, Domains: []string{"home.victim.example"},
	}
	require.NoError(t, singleton.DB.Create(&profile).Error)
	singleton.DDNSShared.InsertForTest(&profile)

	server := model.Server{
		Common: model.Common{ID: 1, UserID: owner}, Name: "web-1", UUID: "server-uuid-1",
		DDNSProfilesRaw: "[]", OverrideDDNSDomainsRaw: "{}",
	}
	require.NoError(t, singleton.DB.Create(&server).Error)
	singleton.ServerShared.InsertForTest(&server)

	tok := &model.APIToken{ID: 7, UserID: owner}
	tok.SetScopes([]string{model.ScopeServerWrite})
	tok.SetServerIDs([]uint64{1})

	c, _ := patRequestCtx(t, tok, owner, "PATCH", "/api/v1/server/1", map[string]any{
		"name":          "web-1",
		"enable_ddns":   true,
		"ddns_profiles": []uint64{profile.ID},
		"override_ddns_domains": map[uint64][]string{
			profile.ID: {"www.victim.example", "mail.victim.example"},
		},
	})
	c.Params = ginParamsID("1")

	_, err := updateServer(c)
	require.Error(t, err, "a token without a DDNS scope must not bind the owner's DDNS profile or override its domains")
	require.Contains(t, err.Error(), "permission denied")

	var stored model.Server
	require.NoError(t, singleton.DB.First(&stored, server.ID).Error)
	require.False(t, stored.EnableDDNS)
	require.Empty(t, stored.DDNSProfiles)
	require.Empty(t, stored.OverrideDDNSDomains)
}

func serverDDNSRequest(t *testing.T, scopes []string, form any) *gin.Context {
	t.Helper()
	token := &model.APIToken{ID: 5, UserID: 100}
	token.SetScopes(append([]string{model.ScopeServerWrite}, scopes...))
	token.SetServerIDs([]uint64{1})
	c, _ := patRequestCtx(t, token, token.UserID, "PATCH", "/api/v1/server/1", form)
	c.Params = ginParamsID("1")
	return c
}

func requireServerDDNSState(t *testing.T, want model.ServerForm) {
	t.Helper()
	var stored model.Server
	require.NoError(t, singleton.DB.First(&stored, 1).Error)
	current, ok := singleton.ServerShared.Get(1)
	require.True(t, ok)
	for _, s := range []*model.Server{&stored, current} {
		require.Equal(t, want.Name, s.Name)
		require.Equal(t, want.EnableDDNS, s.EnableDDNS)
		require.Equal(t, want.DDNSProfiles, s.DDNSProfiles)
		require.Equal(t, want.OverrideDDNSDomains, s.OverrideDDNSDomains)
	}
}

func TestServerDDNSScopeAppliesToEachChangeAndAgentConfig(t *testing.T) {
	setupServerDDNSReferenceTest(t)
	binding := model.ServerForm{Name: "dns", EnableDDNS: true, DDNSProfiles: []uint64{7}, OverrideDDNSDomains: map[uint64][]string{7: {"web.example"}}}
	writer := []string{model.ScopeDDNSWrite}
	_, err := updateServer(serverDDNSRequest(t, writer, binding))
	require.NoError(t, err)
	requireServerDDNSState(t, binding)
	for _, scopes := range [][]string{nil, {model.ScopeDDNSRead}} {
		for _, change := range []func(*model.ServerForm){
			func(f *model.ServerForm) { f.EnableDDNS = false },
			func(f *model.ServerForm) { f.DDNSProfiles = []uint64{7, 8} },
			func(f *model.ServerForm) { f.OverrideDDNSDomains = map[uint64][]string{7: {"changed.example"}} },
			func(f *model.ServerForm) { f.OverrideDDNSDomains = nil },
		} {
			form := binding
			form.Name = "refused"
			change(&form)
			_, err := updateServer(serverDDNSRequest(t, scopes, form))
			require.EqualError(t, err, "permission denied")
			requireServerDDNSState(t, binding)
		}
	}

	binding.Name = "renamed"
	form := binding
	form.DDNSProfiles = []uint64{7, 7}
	_, err = updateServer(serverDDNSRequest(t, nil, form))
	require.NoError(t, err)
	requireServerDDNSState(t, binding)

	config := model.ServerConfigForm{Servers: []uint64{1}, Config: "{}"}
	_, err = setServerConfig(serverDDNSRequest(t, nil, config))
	require.EqualError(t, err, "permission denied")
	resp, err := setServerConfig(serverDDNSRequest(t, writer, config))
	require.NoError(t, err)
	require.Equal(t, config.Servers, resp.Offline)
}

func TestServerMetadataEditPreservesConcurrentDDNSChange(t *testing.T) {
	setupServerDDNSReferenceTest(t)
	latest := model.ServerForm{Name: "dns", EnableDDNS: true, DDNSProfiles: []uint64{8}, OverrideDDNSDomains: map[uint64][]string{8: {"changed.example"}}}
	onNextServerSave(t, true, func() {
		require.NoError(t, updateServerAsMember(t, latest))
	})
	_, err := updateServer(serverDDNSRequest(t, nil, model.ServerForm{Name: "renamed"}))
	require.NoError(t, err)
	latest.Name = "renamed"
	requireServerDDNSState(t, latest)
}

func TestServerConfigAdmissionRechecksDDNSBeforeSend(t *testing.T) {
	setupServerDDNSReferenceTest(t)
	c := serverDDNSRequest(t, nil, nil)
	admit := serverConfigAdmission(c, 1)
	release, err := admit()
	require.NoError(t, err)
	release()
	require.NoError(t, updateServerAsMember(t, model.ServerForm{Name: "dns", EnableDDNS: true, DDNSProfiles: []uint64{7}}))
	release, err = admit()
	require.EqualError(t, err, "permission denied")
	require.Nil(t, release)
}
