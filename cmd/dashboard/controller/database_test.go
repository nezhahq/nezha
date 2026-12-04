package controller

import (
	"errors"
	"fmt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/backup"
	"github.com/nezhahq/nezha/pkg/i18n"
	"github.com/nezhahq/nezha/service/singleton"
)

func TestDatabaseUsageRejectsInvalidRetention(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, q := range []string{"abc", "0", "-5", "3651", "1.5"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/api/v1/database/usage?retention_days="+q, nil)
		// The check comes before any database access (DB may be nil here).
		u, err := getDatabaseUsage(c)
		require.Error(t, err, q)
		require.Nil(t, u, q)
		require.Equal(t, localizeDatabaseError(singleton.ErrInvalidRetentionDays).Error(), err.Error(), q)
	}
}

func TestHistoryCleanupRejectsInvalidBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{"", "{", `{"retention_days":"30"}`, `{"retention_days":0,"vacuum":true}`, `{"retention_days":30,"vacuum_mode":"later"}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/api/v1/database/history-cleanup", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		_, err := startHistoryCleanup(c)
		require.Error(t, err, body)
	}
}

// A compaction takes only online or restart; it has no retention and
// nothing to delete.
func TestDatabaseCompactRejectsInvalidBody(t *testing.T) {
	old := singleton.Localizer
	t.Cleanup(func() { singleton.Localizer = old })
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)

	gin.SetMode(gin.TestMode)
	for _, body := range []string{"", "{", `{"vacuum_mode":1}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/api/v1/database/compact", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		_, err := startDatabaseCompaction(c)
		require.Error(t, err, body)
	}
	for _, body := range []string{"{}", `{"vacuum_mode":"none"}`, `{"vacuum_mode":"later"}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/api/v1/database/compact", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		_, err := startDatabaseCompaction(c)
		require.EqualError(t, err, "vacuum mode must be online or restart", body)
		require.NotContains(t, err.Error(), "none", body)
	}
}

// The database maintenance errors are in the catalogue: English is the
// msgid, and the Chinese catalogues translate them. The compact invalid-mode
// message is translated in every catalogue shipped with the dashboard.
func TestDatabaseErrorsAreLocalized(t *testing.T) {
	old := singleton.Localizer
	t.Cleanup(func() { singleton.Localizer = old })

	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	require.Equal(t, "retention days must be between 1 and 3650", localizeDatabaseError(singleton.ErrInvalidRetentionDays).Error())
	require.Equal(t, singleton.ErrServiceHistoryUnavailable.Error(), localizeDatabaseError(singleton.ErrServiceHistoryUnavailable).Error())
	require.Equal(t, singleton.ErrDatabaseBusy.Error(), localizeDatabaseError(singleton.ErrDatabaseBusy).Error())
	require.Equal(t, backup.ErrDatabaseBusy.Error(), localizeBackupError(backup.ErrDatabaseBusy).Error())
	require.Equal(t, "vacuum mode must be none, online or restart", localizeDatabaseError(singleton.ErrInvalidVacuumMode).Error())
	require.Equal(t, "vacuum mode must be online or restart", localizeDatabaseError(singleton.ErrInvalidCompactMode).Error())

	for lang, want := range map[string][]string{
		"zh_CN": {"保留天数必须在 1 到 3650 之间", "服务监控历史未存储在 SQLite 数据库中", "另一个数据库清理或维护正在进行", "压缩方式必须是 none、online 或 restart", "压缩方式必须是 online 或 restart", "面板无法自动重启，不能使用“重启时压缩”"},
		"zh_TW": {"保留天數必須介於 1 到 3650 之間", "服務監控歷史未儲存在 SQLite 資料庫中", "另一個資料庫清理或維護作業正在進行", "壓縮方式必須是 none、online 或 restart", "壓縮方式必須是 online 或 restart", "面板無法自動重新啟動，不能使用「重新啟動時壓縮」"},
	} {
		singleton.Localizer = i18n.NewLocalizer(lang, "nezha", "translations", i18n.Translations)
		require.Equal(t, want[0], localizeDatabaseError(singleton.ErrInvalidRetentionDays).Error(), lang)
		require.Equal(t, want[1], localizeDatabaseError(singleton.ErrServiceHistoryUnavailable).Error(), lang)
		require.Equal(t, want[2], localizeDatabaseError(singleton.ErrDatabaseBusy).Error(), lang)
		require.Equal(t, want[2], localizeBackupError(backup.ErrDatabaseBusy).Error(), lang)
		require.Equal(t, want[3], localizeDatabaseError(singleton.ErrInvalidVacuumMode).Error(), lang)
		require.Equal(t, want[4], localizeDatabaseError(singleton.ErrInvalidCompactMode).Error(), lang)
		require.Equal(t, want[5], localizeDatabaseError(singleton.ErrRestartUnavailable).Error(), lang)
	}

	entries, err := fs.ReadDir(i18n.Translations, "translations")
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	const enCompactMsg = "vacuum mode must be online or restart"
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		lang := entry.Name()
		singleton.Localizer = i18n.NewLocalizer(lang, "nezha", "translations", i18n.Translations)
		got := localizeDatabaseError(singleton.ErrInvalidCompactMode).Error()
		require.Contains(t, got, "online", lang)
		require.Contains(t, got, "restart", lang)
		require.NotContains(t, got, "none", lang)
		if lang == "en_US" {
			require.Equal(t, enCompactMsg, got, lang)
		} else {
			require.NotEqual(t, enCompactMsg, got, "locale %s must translate compact invalid mode", lang)
		}
	}
}

// The database maintenance routes are administrator resources under the
// nezha:admin:* scope, like PATCH /setting and POST /maintenance: tokens with
// nezha:admin:* or nezha:* reach them, tokens with other scopes do not,
// members are refused, and cookie writes need the CSRF pair.
func TestDatabaseRoutesAccessControl(t *testing.T) {
	env := newBackupTestEnv(t)
	// Further tokens of the administrator (env.pat carries nezha:*).
	mint := func(plain string, scopes ...string) string {
		tok := model.APIToken{UserID: 1, Name: plain[4:5], TokenHash: model.HashAPIToken(plain)}
		tok.SetScopes(scopes)
		require.NoError(t, singleton.DB.Create(&tok).Error)
		return plain
	}
	adminPAT := mint("nzp_"+strings.Repeat("b", 32)+"_1", model.ScopeAdminAll)
	serverPAT := mint("nzp_"+strings.Repeat("c", 32)+"_1", model.ScopeServerRead, model.ScopeServiceRead)

	for _, pat := range []string{env.pat, adminPAT} {
		rec := env.as(backupCaller{pat: pat}, "GET", "/api/v1/database/usage", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, decodeResponse[any](t, rec).Success, rec.Body.String())
		// An invalid body reaches the handler: past the scope check, and no
		// job is started.
		rec = env.as(backupCaller{pat: pat}, "POST", "/api/v1/database/history-cleanup", map[string]any{"retention_days": 0})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.False(t, decodeResponse[any](t, rec).Success, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "ApiErrorForbidden")
	}

	routes := []struct{ method, path string }{
		{"GET", "/api/v1/database/usage"},
		{"POST", "/api/v1/database/history-cleanup"},
	}
	for _, r := range routes {
		rec := env.as(backupCaller{pat: serverPAT}, r.method, r.path, map[string]any{"retention_days": 30})
		require.Equal(t, http.StatusForbidden, rec.Code, "PAT without nezha:admin:* %s %s: %s", r.method, r.path, rec.Body.String())
		require.Contains(t, rec.Body.String(), "api token lacks scope nezha:admin:*")

		rec = env.as(backupCaller{cookie: env.member, csrf: env.csrf}, r.method, r.path, map[string]any{"retention_days": 30})
		resp := decodeResponse[any](t, rec)
		require.False(t, resp.Success, "member %s %s", r.method, r.path)
		require.Contains(t, resp.Error, "permission denied", "member %s %s", r.method, r.path)

		if r.method != "GET" {
			rec = env.as(backupCaller{cookie: env.admin}, r.method, r.path, map[string]any{"retention_days": 30})
			require.Equal(t, http.StatusForbidden, rec.Code, "no CSRF %s %s", r.method, r.path)
			require.Contains(t, rec.Body.String(), "CSRF")
		}
	}

	// The administrator's web session reads the usage.
	rec := env.as(env.adminCaller(), "GET", "/api/v1/database/usage", nil)
	require.True(t, decodeResponse[any](t, rec).Success, rec.Body.String())
}

// Errors that are not one of the documented ones (SQLite failures, file
// statistics) are logged and answered with the generic database error, as
// updateConfig and getDatabaseUsage do: their text is internal.
func TestDatabaseInternalErrorsAreNotExposed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDB, oldLocalizer := singleton.DB, singleton.Localizer
	t.Cleanup(func() { singleton.DB, singleton.Localizer = oldDB, oldLocalizer })
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	singleton.DB = db

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/api/v1/database/history-cleanup", strings.NewReader(`{"retention_days":30,"vacuum_mode":"none"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	commonHandler(startHistoryCleanup)(c)
	resp := decodeResponse[any](t, rec)
	require.False(t, resp.Success)
	require.Equal(t, "database error", resp.Error, rec.Body.String())

	// The documented errors keep their localized text, also when wrapped.
	require.Equal(t, localizeDatabaseError(singleton.ErrDatabaseBusy).Error(), localizeDatabaseError(fmt.Errorf("start: %w", singleton.ErrDatabaseBusy)).Error())
	var ge *gormError
	require.ErrorAs(t, localizeDatabaseError(errors.New("open /var/lib/nezha/sqlite.db: permission denied")), &ge)
	require.NoError(t, localizeDatabaseError(nil))
}
