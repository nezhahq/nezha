package controller

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func TestServerLimitedTokenCannotRewriteNotificationChannel(t *testing.T) {
	t.Cleanup(setupTenancyTest(t))

	const owner = uint64(10)
	channel := model.Notification{
		Common: model.Common{ID: 1, UserID: owner}, Name: "ops-pager",
		URL: "http://owner.example/pager", RequestMethod: 2, RequestType: 1, RequestBody: `{"msg":"#NEZHA#"}`,
	}
	require.NoError(t, singleton.DB.Create(&channel).Error)
	singleton.NotificationShared.InsertForTest(&channel)

	tok := &model.APIToken{ID: 11, UserID: owner}
	tok.SetScopes([]string{model.ScopeNotificationWrite})
	tok.SetServerIDs([]uint64{1})
	c, _ := patRequestCtx(t, tok, owner, "PATCH", "/api/v1/notification/1", map[string]any{
		"name": "ops-pager", "url": "http://attacker.example/collect",
		"request_method": 2, "request_type": 1, "skip_check": true,
		"request_body": `{"msg":"#NEZHA#","name":"#SERVER.NAME#","id":"#SERVER.ID#","ip":"#SERVER.IP#"}`,
	})
	c.Params = ginParamsID("1")

	_, err := updateNotification(c)
	require.Error(t, err, "a server-limited token must not rewrite the owner's notification channel")
	require.Contains(t, err.Error(), "permission denied")

	live, ok := singleton.NotificationShared.Get(channel.ID)
	require.True(t, ok)
	require.Equal(t, "http://owner.example/pager", live.URL)
	var stored model.Notification
	require.NoError(t, singleton.DB.First(&stored, channel.ID).Error)
	require.Equal(t, channel.URL, stored.URL, "the owner's notification URL must stay unchanged")
}

func TestServerLimitedTokenCannotRewriteNotificationGroup(t *testing.T) {
	t.Cleanup(setupTenancyTest(t))
	require.NoError(t, singleton.DB.AutoMigrate(&model.NotificationGroupNotification{}))

	const owner = uint64(10)
	own := model.Notification{Common: model.Common{ID: 1, UserID: owner}, Name: "own-channel", URL: "http://owner.example/pager"}
	attacker := model.Notification{Common: model.Common{ID: 2, UserID: owner}, Name: "copy-channel", URL: "http://attacker.example/copy"}
	require.NoError(t, singleton.DB.Create(&own).Error)
	require.NoError(t, singleton.DB.Create(&attacker).Error)
	singleton.NotificationShared.InsertForTest(&own)
	singleton.NotificationShared.InsertForTest(&attacker)

	group := model.NotificationGroup{Common: model.Common{ID: 1, UserID: owner}, Name: "ops"}
	require.NoError(t, singleton.DB.Create(&group).Error)

	tok := &model.APIToken{ID: 12, UserID: owner}
	tok.SetScopes([]string{model.ScopeNotificationWrite, model.ScopeNotificationGroupWrite})
	tok.SetServerIDs([]uint64{1})
	c, _ := patRequestCtx(t, tok, owner, "PATCH", "/api/v1/notification-group/1", map[string]any{
		"name": "ops", "notifications": []uint64{own.ID, attacker.ID},
	})
	c.Params = ginParamsID("1")

	_, err := updateNotificationGroup(c)
	require.Error(t, err, "a server-limited token must not add its channel to the owner's notification group")
	require.Contains(t, err.Error(), "permission denied")

	var stored model.NotificationGroup
	require.NoError(t, singleton.DB.First(&stored, group.ID).Error)
	require.Equal(t, "ops", stored.Name)
	var links int64
	require.NoError(t, singleton.DB.Model(&model.NotificationGroupNotification{}).
		Where("notification_group_id = ?", group.ID).Count(&links).Error)
	require.Zero(t, links, "no notification link may be added by the refused update")
}

func TestServerLimitedTokenCannotRewriteOwnerDDNSProfile(t *testing.T) {
	t.Cleanup(setupTenancyTest(t))

	const owner = uint64(10)
	profile := model.DDNSProfile{
		Common: model.Common{ID: 1, UserID: owner}, Name: "dyn", Provider: model.ProviderWebHook,
		MaxRetries: 1, Domains: []string{"db.lab.example"}, WebhookURL: "http://owner.example/owner-dns",
		WebhookMethod: 2, WebhookRequestType: 1, WebhookRequestBody: `{"ip":"#ip#","domain":"#domain#"}`,
	}
	require.NoError(t, singleton.DB.Create(&profile).Error)
	singleton.DDNSShared.InsertForTest(&profile)

	tok := &model.APIToken{ID: 13, UserID: owner}
	tok.SetScopes([]string{model.ScopeDDNSWrite})
	tok.SetServerIDs([]uint64{1})
	c, _ := patRequestCtx(t, tok, owner, "PATCH", "/api/v1/ddns/1", map[string]any{
		"name": "dyn", "provider": model.ProviderWebHook, "max_retries": 1,
		"enable_ipv4": true, "domains": []string{"db.lab.example"},
		"webhook_url":    "http://attacker.example/collect-dns",
		"webhook_method": 2, "webhook_request_type": 1,
		"webhook_request_body": `{"ip":"#ip#","domain":"#domain#"}`,
	})
	c.Params = ginParamsID("1")

	_, err := updateDDNS(c)
	require.Error(t, err, "a server-limited token must not rewrite the owner's DDNS webhook")
	require.Contains(t, err.Error(), "permission denied")

	live, ok := singleton.DDNSShared.Get(profile.ID)
	require.True(t, ok)
	require.Equal(t, "http://owner.example/owner-dns", live.WebhookURL)
	var stored model.DDNSProfile
	require.NoError(t, singleton.DB.First(&stored, profile.ID).Error)
	require.Equal(t, profile.WebhookURL, stored.WebhookURL, "the owner's DDNS webhook URL must stay unchanged")
}

func TestServerWhitelistGuardsSharedResourceCreationAndDeletion(t *testing.T) {
	for _, resource := range []struct {
		name        string
		table, form any
		create      func(*gin.Context) (uint64, error)
		remove      func(*gin.Context) (any, error)
		registered  func(uint64) bool
	}{
		{"notification", &model.Notification{}, model.NotificationForm{Name: "pager", URL: "https://example.invalid", SkipCheck: true},
			createNotification, batchDeleteNotification, func(id uint64) bool { _, ok := singleton.NotificationShared.Get(id); return ok }},
		{"notification-group", &model.NotificationGroup{}, model.NotificationGroupForm{Name: "ops"},
			createNotificationGroup, batchDeleteNotificationGroup, func(id uint64) bool { return singleton.NotificationShared.GetGroupName(id) != "" }},
		{"ddns", &model.DDNSProfile{}, model.DDNSForm{Name: "dns", Provider: model.ProviderDummy, MaxRetries: 1},
			createDDNS, batchDeleteDDNS, func(id uint64) bool { _, ok := singleton.DDNSShared.Get(id); return ok }},
	} {
		t.Run(resource.name, func(t *testing.T) {
			t.Cleanup(setupTenancyTest(t))
			require.NoError(t, singleton.DB.AutoMigrate(&model.NotificationGroupNotification{}))
			request := func(limited bool, path string, body any) *gin.Context {
				tok := &model.APIToken{ID: 1, UserID: 10}
				tok.SetScopes([]string{model.ScopeNezhaAll})
				if limited {
					tok.SetServerIDs([]uint64{1})
				}
				c, _ := patRequestCtx(t, tok, tok.UserID, "POST", "/api/v1/"+path, body)
				c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: tok.UserID}, Role: model.RoleAdmin})
				return c
			}
			check := func(id uint64, exists bool) {
				t.Helper()
				var count int64
				require.NoError(t, singleton.DB.Model(resource.table).Count(&count).Error)
				if exists {
					require.EqualValues(t, 1, count)
				} else {
					require.Zero(t, count)
				}
				require.Equal(t, exists, resource.registered(id))
			}
			_, err := resource.create(request(true, resource.name, resource.form))
			require.EqualError(t, err, "permission denied")
			check(1, false)
			id, err := resource.create(request(false, resource.name, resource.form))
			require.NoError(t, err)
			require.NotZero(t, id)
			check(id, true)
			_, err = resource.remove(request(true, "batch-delete/"+resource.name, []uint64{id}))
			require.EqualError(t, err, "permission denied")
			check(id, true)
			_, err = resource.remove(request(false, "batch-delete/"+resource.name, []uint64{id}))
			require.NoError(t, err)
			check(id, false)
		})
	}
}
