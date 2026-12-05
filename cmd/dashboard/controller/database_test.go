package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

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

func TestSetHistoryRetentionValidationAndPersistence(t *testing.T) {
	oldLocalizer, oldDB, oldConf, oldTSDB := singleton.Localizer, singleton.DB, singleton.Conf, singleton.TSDBShared
	t.Cleanup(func() {
		singleton.Localizer, singleton.DB, singleton.Conf, singleton.TSDBShared = oldLocalizer, oldDB, oldConf, oldTSDB
	})
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	singleton.TSDBShared = nil

	dir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(dir, "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	// Registered after t.TempDir so it runs first: Windows cannot remove
	// the directory while the database file is open.
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Service{}, &model.ServiceHistory{}))
	singleton.DB = db

	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("jwt_secret_key: test\nagent_secret_key: agent\n"), 0o600))
	cfg := &model.Config{}
	require.NoError(t, cfg.Read(cfgPath, nil))
	singleton.Conf = &singleton.ConfigClass{Config: cfg}

	gin.SetMode(gin.TestMode)
	for _, body := range []string{"", "{", "{}", `{"retention_days":"30"}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("PUT", "/api/v1/database/history-retention", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		_, err := setHistoryRetention(c)
		require.Error(t, err, body)
	}
	for _, body := range []string{`{"retention_days":-1}`, `{"retention_days":1}`, `{"retention_days":6}`, `{"retention_days":3651}`} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("PUT", "/api/v1/database/history-retention", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		_, err := setHistoryRetention(c)
		require.EqualError(t, err, "auto cleanup retention days must be 0 or between 7 and 3650", body)
	}

	// Enable with 30 days.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("PUT", "/api/v1/database/history-retention", strings.NewReader(`{"retention_days":30}`))
	c.Request.Header.Set("Content-Type", "application/json")
	resp, err := setHistoryRetention(c)
	require.NoError(t, err)
	require.Equal(t, 30, resp.RetentionDays)

	// Usage reports auto_retention_days: 30.
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/v1/database/usage", nil)
	usage, err := getDatabaseUsage(c)
	require.NoError(t, err)
	require.Equal(t, 30, usage.AutoRetentionDays)

	// Disable with 0; JSON must explicitly include "auto_retention_days":0.
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("PUT", "/api/v1/database/history-retention", strings.NewReader(`{"retention_days":0}`))
	c.Request.Header.Set("Content-Type", "application/json")
	resp, err = setHistoryRetention(c)
	require.NoError(t, err)
	require.Zero(t, resp.RetentionDays)

	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/v1/database/usage", nil)
	usage, err = getDatabaseUsage(c)
	require.NoError(t, err)
	raw, err := json.Marshal(usage)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"auto_retention_days":0`)

}

// The database maintenance errors are in the catalogue: English is the
// msgid, and the Chinese catalogues translate them. The compact invalid-mode
// message is translated in every catalogue shipped with the dashboard.
func TestDatabaseErrorsAreLocalized(t *testing.T) {
	old := singleton.Localizer
	t.Cleanup(func() { singleton.Localizer = old })

	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	require.Equal(t, "retention days must be between 1 and 3650", localizeDatabaseError(singleton.ErrInvalidRetentionDays).Error())
	require.Equal(t, "auto cleanup retention days must be 0 or between 7 and 3650", localizeDatabaseError(singleton.ErrInvalidAutoRetentionDays).Error())
	require.Equal(t, singleton.ErrServiceHistoryUnavailable.Error(), localizeDatabaseError(singleton.ErrServiceHistoryUnavailable).Error())
	require.Equal(t, singleton.ErrDatabaseBusy.Error(), localizeDatabaseError(singleton.ErrDatabaseBusy).Error())
	require.Equal(t, backup.ErrDatabaseBusy.Error(), localizeBackupError(backup.ErrDatabaseBusy).Error())
	require.Equal(t, "vacuum mode must be none, online or restart", localizeDatabaseError(singleton.ErrInvalidVacuumMode).Error())
	require.Equal(t, "vacuum mode must be online or restart", localizeDatabaseError(singleton.ErrInvalidCompactMode).Error())

	for lang, want := range map[string][]string{
		"zh_CN": {"保留天数必须在 1 到 3650 之间", "自动清理保留天数必须为 0 或在 7 到 3650 之间", "服务监控历史未存储在 SQLite 数据库中", "另一个数据库清理或维护正在进行", "压缩方式必须是 none、online 或 restart", "压缩方式必须是 online 或 restart", "面板无法自动重启，不能使用“重启时压缩”", "磁盘剩余空间不足，无法在重启时压缩数据库；未删除任何数据"},
		"zh_TW": {"保留天數必須介於 1 到 3650 之間", "自動清理保留天數必須為 0 或介於 7 到 3650 之間", "服務監控歷史未儲存在 SQLite 資料庫中", "另一個資料庫清理或維護作業正在進行", "壓縮方式必須是 none、online 或 restart", "壓縮方式必須是 online 或 restart", "面板無法自動重新啟動，不能使用「重新啟動時壓縮」", "磁碟剩餘空間不足，無法在重新啟動時壓縮資料庫；未刪除任何資料"},
	} {
		singleton.Localizer = i18n.NewLocalizer(lang, "nezha", "translations", i18n.Translations)
		require.Equal(t, want[0], localizeDatabaseError(singleton.ErrInvalidRetentionDays).Error(), lang)
		require.Equal(t, want[1], localizeDatabaseError(singleton.ErrInvalidAutoRetentionDays).Error(), lang)
		require.Equal(t, want[2], localizeDatabaseError(singleton.ErrServiceHistoryUnavailable).Error(), lang)
		require.Equal(t, want[3], localizeDatabaseError(singleton.ErrDatabaseBusy).Error(), lang)
		require.Equal(t, want[3], localizeBackupError(backup.ErrDatabaseBusy).Error(), lang)
		require.Equal(t, want[4], localizeDatabaseError(singleton.ErrInvalidVacuumMode).Error(), lang)
		require.Equal(t, want[5], localizeDatabaseError(singleton.ErrInvalidCompactMode).Error(), lang)
		require.Equal(t, want[6], localizeDatabaseError(singleton.ErrRestartUnavailable).Error(), lang)
		require.Equal(t, want[7], localizeDatabaseError(singleton.ErrRestartVacuumInsufficientDisk).Error(), lang)
	}

	entries, err := fs.ReadDir(i18n.Translations, "translations")
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	const enCompactMsg = "vacuum mode must be online or restart"
	const enAutoRetentionMsg = "auto cleanup retention days must be 0 or between 7 and 3650"
	const enRestartDiskMsg = "not enough free disk space to compact the database while restarting; nothing was deleted"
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

		gotAuto := localizeDatabaseError(singleton.ErrInvalidAutoRetentionDays).Error()
		require.Contains(t, gotAuto, "0", lang)
		require.Contains(t, gotAuto, "7", lang)
		require.Contains(t, gotAuto, "3650", lang)
		if lang == "en_US" {
			require.Equal(t, enAutoRetentionMsg, gotAuto, lang)
		} else {
			require.NotEqual(t, enAutoRetentionMsg, gotAuto, "locale %s must translate auto retention invalid days", lang)
		}

		gotDisk := localizeDatabaseError(singleton.ErrRestartVacuumInsufficientDisk).Error()
		if lang == "en_US" {
			require.Equal(t, enRestartDiskMsg, gotDisk, lang)
		} else {
			require.NotEqual(t, enRestartDiskMsg, gotDisk, "locale %s must translate restart compaction disk space", lang)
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

	// Invalid requests reach the handlers past the scope check without
	// starting a job or changing the retention.
	invalid := []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/api/v1/database/history-cleanup", map[string]any{"retention_days": 0}},
		{"POST", "/api/v1/database/compact", map[string]any{"vacuum_mode": "later"}},
		{"PUT", "/api/v1/database/history-retention", map[string]any{"retention_days": -1}},
	}
	for _, pat := range []string{env.pat, adminPAT} {
		rec := env.as(backupCaller{pat: pat}, "GET", "/api/v1/database/usage", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, decodeResponse[any](t, rec).Success, rec.Body.String())
		for _, r := range invalid {
			rec = env.as(backupCaller{pat: pat}, r.method, r.path, r.body)
			require.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", r.method, r.path, rec.Body.String())
			require.False(t, decodeResponse[any](t, rec).Success, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "ApiErrorForbidden", "%s %s", r.method, r.path)
		}
	}
	require.Zero(t, singleton.Conf.AutoHistoryRetentionDays())

	routes := []struct{ method, path string }{
		{"GET", "/api/v1/database/usage"},
		{"POST", "/api/v1/database/history-cleanup"},
		{"POST", "/api/v1/database/compact"},
		{"PUT", "/api/v1/database/history-retention"},
	}
	for _, r := range routes {
		body := map[string]any{"retention_days": 30, "vacuum_mode": "online"}
		rec := env.as(backupCaller{pat: serverPAT}, r.method, r.path, body)
		require.Equal(t, http.StatusForbidden, rec.Code, "PAT without nezha:admin:* %s %s: %s", r.method, r.path, rec.Body.String())
		require.Contains(t, rec.Body.String(), "api token lacks scope nezha:admin:*")

		rec = env.as(backupCaller{cookie: env.member, csrf: env.csrf}, r.method, r.path, body)
		resp := decodeResponse[any](t, rec)
		require.False(t, resp.Success, "member %s %s", r.method, r.path)
		require.Contains(t, resp.Error, "permission denied", "member %s %s", r.method, r.path)

		if r.method != "GET" {
			rec = env.as(backupCaller{cookie: env.admin}, r.method, r.path, body)
			require.Equal(t, http.StatusForbidden, rec.Code, "no CSRF %s %s", r.method, r.path)
			require.Contains(t, rec.Body.String(), "CSRF")
		}
	}

	// The administrator's web session reads the usage.
	rec := env.as(env.adminCaller(), "GET", "/api/v1/database/usage", nil)
	require.True(t, decodeResponse[any](t, rec).Success, rec.Body.String())
}

// Internal failures of the database maintenance endpoints, such as a config
// file that cannot be written, are logged and answered with the generic
// database error; their text, which may name host paths, never reaches the
// client. The defined user errors keep their messages.
func TestDatabaseInternalErrorsAreNotExposed(t *testing.T) {
	oldLocalizer, oldDB, oldConf, oldTSDB := singleton.Localizer, singleton.DB, singleton.Conf, singleton.TSDBShared
	t.Cleanup(func() {
		singleton.Localizer, singleton.DB, singleton.Conf, singleton.TSDBShared = oldLocalizer, oldDB, oldConf, oldTSDB
	})
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	singleton.TSDBShared = nil

	pathErr := &os.PathError{Op: "open", Path: filepath.Join("srv", "secret-dir", "config.yaml"), Err: fs.ErrPermission}
	for _, err := range []error{pathErr, fmt.Errorf("stat database: %w", pathErr), errors.New("the database is not open")} {
		got := localizeDatabaseError(err)
		var ge *gormError
		require.ErrorAs(t, got, &ge, err.Error())
	}
	for _, err := range databaseUserErrors {
		got := localizeDatabaseError(fmt.Errorf("wrapped: %w", err))
		var ge *gormError
		require.False(t, errors.As(got, &ge), err.Error())
	}
	require.NoError(t, localizeDatabaseError(nil))

	dbDir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(dbDir, "sqlite.db")), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Service{}, &model.ServiceHistory{}))
	singleton.DB = db

	// The config file was read, then its directory was replaced by a file:
	// saving fails with an *os.PathError that names the directory.
	cfgDir := filepath.Join(t.TempDir(), "private-config-dir")
	require.NoError(t, os.Mkdir(cfgDir, 0o700))
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("jwt_secret_key: test\nagent_secret_key: agent\n"), 0o600))
	cfg := &model.Config{}
	require.NoError(t, cfg.Read(cfgPath, nil))
	singleton.Conf = &singleton.ConfigClass{Config: cfg}
	require.NoError(t, os.RemoveAll(cfgDir))
	require.NoError(t, os.WriteFile(cfgDir, nil, 0o600))
	_, err = singleton.SetAutoHistoryRetentionDays(30)
	var pe *os.PathError
	require.ErrorAs(t, err, &pe)
	require.Contains(t, err.Error(), "private-config-dir")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/v1/database/history-retention", commonHandler(setHistoryRetention))
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/v1/database/history-retention", strings.NewReader(`{"retention_days":30}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	var resp model.CommonResponse[any]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.False(t, resp.Success)
	require.Equal(t, "database error", resp.Error)
	require.NotContains(t, w.Body.String(), "private-config-dir")
	require.Zero(t, cfg.AutoHistoryRetentionDays())

	// A SQLite failure (here a closed database) is answered the same way.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	r.POST("/api/v1/database/history-cleanup", commonHandler(startHistoryCleanup))
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/database/history-cleanup", strings.NewReader(`{"retention_days":30,"vacuum_mode":"none"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	resp = model.CommonResponse[any]{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.False(t, resp.Success)
	require.Equal(t, "database error", resp.Error, w.Body.String())
}
