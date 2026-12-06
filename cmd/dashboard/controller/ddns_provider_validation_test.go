package controller

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	"github.com/nezhahq/nezha/service/singleton"
)

func ddnsFormWithProvider(provider string) model.DDNSForm {
	return model.DDNSForm{Name: "home", Provider: provider, MaxRetries: 1, Domains: []string{"home.example.com"}}
}

// setupDDNSProviderTest is setupTenancyTest on a single connection: every
// further connection would be another empty :memory: database.
func setupDDNSProviderTest(t *testing.T) {
	t.Helper()
	t.Cleanup(setupTenancyTest(t))
	sqlDB, err := singleton.DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
}

func countDDNSProfiles(t *testing.T) int64 {
	t.Helper()
	var rows int64
	require.NoError(t, singleton.DB.Model(&model.DDNSProfile{}).Count(&rows).Error)
	return rows
}

func TestCreateDDNSRejectsUnsupportedProvider(t *testing.T) {
	setupDDNSProviderTest(t)

	for _, provider := range []string{"", "bogus", "Webhook", " webhook", "cloudflare "} {
		_, err := createDDNS(ctxAsMemberWithBody(10, ddnsFormWithProvider(provider)))
		require.ErrorContains(t, err, "unsupported DDNS provider", "provider %q", provider)
	}
	require.Zero(t, countDDNSProfiles(t), "a rejected profile must not be stored")
	require.Empty(t, singleton.DDNSShared.GetSortedList(), "a rejected profile must not be registered")
}

func TestCreateDDNSAcceptsEverySupportedProvider(t *testing.T) {
	setupDDNSProviderTest(t)

	for _, provider := range model.ProviderList {
		id, err := createDDNS(ctxAsMemberWithBody(10, ddnsFormWithProvider(provider)))
		require.NoError(t, err, "provider %q", provider)
		stored, ok := singleton.DDNSShared.Get(id)
		require.True(t, ok)
		require.Equal(t, provider, stored.Provider)
	}
	require.EqualValues(t, len(model.ProviderList), countDDNSProfiles(t))
}

func TestUpdateDDNSRejectsUnsupportedProvider(t *testing.T) {
	profile := setupDDNSUpdateDeleteTest(t)

	_, err := updateDDNS(updateDDNSContext(profile.ID, ddnsFormWithProvider("bogus")))
	require.ErrorContains(t, err, "unsupported DDNS provider")

	var stored model.DDNSProfile
	require.NoError(t, singleton.DB.First(&stored, profile.ID).Error)
	require.Equal(t, model.ProviderWebHook, stored.Provider, "a rejected update must not be stored")
	registered, ok := singleton.DDNSShared.Get(profile.ID)
	require.True(t, ok)
	require.Equal(t, model.ProviderWebHook, registered.Provider, "a rejected update must not be registered")

	_, err = updateDDNS(updateDDNSContext(profile.ID, ddnsFormWithProvider(model.ProviderCloudflare)))
	require.NoError(t, err)
	require.NoError(t, singleton.DB.First(&stored, profile.ID).Error)
	require.Equal(t, model.ProviderCloudflare, stored.Provider)
}

// A profile stored before the check, with a provider the dashboard does not
// know, is still listed as it is and can be fixed by saving a supported one.
func TestStoredProfileWithUnsupportedProviderStaysUsable(t *testing.T) {
	setupDDNSProviderTest(t)

	legacy := &model.DDNSProfile{Common: model.Common{UserID: 10}, Name: "legacy", Provider: "bogus",
		MaxRetries: 1, Domains: []string{"home.example.com"}}
	require.NoError(t, singleton.DB.Create(legacy).Error)
	singleton.DDNSShared.Update(legacy)

	listed, err := listDDNS(ctxAs(10, model.RoleMember))
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "bogus", listed[0].Provider)

	_, err = updateDDNS(updateDDNSContext(legacy.ID, ddnsFormWithProvider(model.ProviderDummy)))
	require.NoError(t, err)
	var stored model.DDNSProfile
	require.NoError(t, singleton.DB.First(&stored, legacy.ID).Error)
	require.Equal(t, model.ProviderDummy, stored.Provider)
}

func TestUnsupportedDDNSProviderErrorIsTranslated(t *testing.T) {
	old := singleton.Localizer
	t.Cleanup(func() { singleton.Localizer = old })

	for lang, want := range map[string]string{
		"en_US": "unsupported DDNS provider",
		"zh_CN": "不支持的 DDNS 供应商",
		"zh_TW": "不支援的 DDNS 供應商",
	} {
		singleton.Localizer = i18n.NewLocalizer(lang, "nezha", "translations", i18n.Translations)
		require.EqualError(t, validateDDNSProvider("bogus"), want, lang)
	}

	// Every catalogue shipped with the dashboard translates the message.
	entries, err := fs.ReadDir(i18n.Translations, "translations")
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "en_US" {
			continue
		}
		singleton.Localizer = i18n.NewLocalizer(entry.Name(), "nezha", "translations", i18n.Translations)
		require.NotEqual(t, "unsupported DDNS provider", validateDDNSProvider("bogus").Error(), entry.Name())
	}
}
