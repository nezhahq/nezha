package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// PATCH /setting assigns a batch of settings and then persists them, while
// PUT /database/history-retention marshals the same Config: without a shared
// write lock the save runs over fields the other handler is still assigning,
// which -race reports and which could persist half-applied settings.
func TestSettingAndRetentionRoutesSerializeConfigWrites(t *testing.T) {
	// A file-backed database: every pooled connection to ":memory:" would get
	// its own empty database, so the history table would be missing at random.
	cleanup, uid := setupMCPTestWithDatabase(t, filepath.Join(t.TempDir(), "sqlite.db"))
	defer cleanup()
	cfgPath := installTestConfig(t)
	require.NoError(t, singleton.DB.AutoMigrate(&model.ServiceHistory{}))

	origTemplates := singleton.FrontendTemplates
	singleton.FrontendTemplates = []model.FrontendTemplate{{Path: "user-dist", IsAdmin: false}}
	defer func() { singleton.FrontendTemplates = origTemplates }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		setAuthUser(c, uid, model.RoleAdmin)
		c.Next()
	})
	r.PATCH("/api/v1/setting", commonHandler(updateConfig))
	r.PUT("/api/v1/database/history-retention", commonHandler(setHistoryRetention))

	send := func(method, path string, body map[string]any) (bool, string) {
		raw, err := json.Marshal(body)
		if err != nil {
			return false, err.Error()
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var resp struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			return false, w.Body.String()
		}
		return resp.Success, resp.Error
	}

	type result struct {
		what string
		msg  string
	}
	failures := make(chan result, 60)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if ok, msg := send(http.MethodPatch, "/api/v1/setting", map[string]any{
				"site_name":     fmt.Sprintf("site-%d", i),
				"language":      "en_US",
				"user_template": "user-dist",
			}); !ok {
				failures <- result{"PATCH /setting", msg}
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if ok, msg := send(http.MethodPut, "/api/v1/database/history-retention", map[string]any{
				"retention_days": 7 + i%10,
			}); !ok {
				failures <- result{"PUT /database/history-retention", msg}
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Errorf("%s failed: %s", f.what, f.msg)
	}

	// Whatever the interleaving, the settings on disk are complete and the
	// published retention is the one that was written.
	reloaded := &model.Config{}
	require.NoError(t, reloaded.Read(cfgPath, nil))
	assert.Contains(t, reloaded.SiteName, "site-", "a concurrent save lost site_name")
	assert.Equal(t, "user-dist", reloaded.UserTemplate, "a concurrent save lost user_template")
	assert.Equal(t, singleton.Conf.AutoHistoryRetentionDays(), reloaded.AutoHistoryRetentionDays(),
		"the saved retention does not match the published one")
}
