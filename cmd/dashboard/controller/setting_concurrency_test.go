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
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// PATCH /setting assigns a batch of settings and then persists them, while
// PUT /database/history-retention and POST /frontend/activate marshal the same
// Config: without a shared write lock the save runs over fields another
// handler is still assigning, which -race reports and which could persist
// half-applied settings. PATCH /setting and POST /frontend/activate also take
// frontendSelectionMu: taken in opposite orders with the write lock, the two
// deadlock and every frontend page then waits on frontendSelectionMu.
func TestSettingRoutesSerializeConfigWrites(t *testing.T) {
	// A file-backed database: every pooled connection to ":memory:" would get
	// its own empty database, so the history table would be missing at random.
	cleanup, uid := setupMCPTestWithDatabase(t, filepath.Join(t.TempDir(), "sqlite.db"))
	defer cleanup()
	cfgPath := installTestConfig(t)
	require.NoError(t, singleton.DB.AutoMigrate(&model.ServiceHistory{}))

	origTemplates := singleton.FrontendTemplates
	singleton.FrontendTemplates = []model.FrontendTemplate{
		{Path: "user-dist", IsAdmin: false},
		{Path: "user-dist-2", IsAdmin: false},
	}
	defer func() { singleton.FrontendTemplates = origTemplates }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		setAuthUser(c, uid, model.RoleAdmin)
		c.Next()
	})
	r.PATCH("/api/v1/setting", commonHandler(updateConfig))
	r.PUT("/api/v1/database/history-retention", commonHandler(setHistoryRetention))
	r.POST("/api/v1/frontend/activate", commonHandler(activateFrontend))
	r.GET("/api/v1/setting", commonHandler(listConfig))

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
	const rounds = 50
	failures := make(chan result, 3*rounds)
	var wg sync.WaitGroup
	for i := range rounds {
		wg.Add(3)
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
		go func() {
			defer wg.Done()
			if ok, msg := send(http.MethodPost, "/api/v1/frontend/activate", map[string]any{
				"path":     "user-dist-2",
				"is_admin": false,
			}); !ok {
				failures <- result{"POST /frontend/activate", msg}
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the settings routes deadlocked")
	}
	close(failures)
	for f := range failures {
		t.Errorf("%s failed: %s", f.what, f.msg)
	}

	// Whatever the interleaving, the settings on disk are complete and the
	// published retention is the one that was written.
	reloaded := &model.Config{}
	require.NoError(t, reloaded.Read(cfgPath, singleton.FrontendTemplates))
	assert.Contains(t, reloaded.SiteName, "site-", "a concurrent save lost site_name")
	user, _ := singleton.Conf.FrontendSelection()
	assert.Contains(t, []string{"user-dist", "user-dist-2"}, reloaded.UserTemplate, "a concurrent save lost user_template")
	assert.Equal(t, user, reloaded.UserTemplate, "the saved user template does not match the published one")
	assert.Equal(t, singleton.Conf.AutoHistoryRetentionDays(), reloaded.AutoHistoryRetentionDays(),
		"the saved retention does not match the published one")

	// The settings, and the frontend pages behind frontendSelectionMu, still answer.
	ok, msg := send(http.MethodGet, "/api/v1/setting", nil)
	assert.True(t, ok, "GET /setting after the concurrent writes: %s", msg)
}

// PATCH /setting saves through the write lock's save, which must refresh the
// ignored IP notification servers as Save does: the IP change notification
// reads that map, not the comma-separated setting.
func TestUpdateConfigRefreshesIgnoredIPNotificationServers(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	defer cleanup()
	installTestConfig(t)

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

	raw, err := json.Marshal(map[string]any{
		"language":                "en_US",
		"user_template":           "user-dist",
		"ignored_ip_notification": "3,5",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/setting", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, map[uint64]bool{3: true, 5: true}, singleton.Conf.IgnoredIPNotificationServerIDs)
}
