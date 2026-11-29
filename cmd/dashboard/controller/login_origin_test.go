package controller

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/i18n"
	"github.com/nezhahq/nezha/service/singleton"
)

func TestCheckSameOriginDefaultPorts(t *testing.T) {
	cases := []struct {
		host, origin string
		want         bool
	}{
		{"panel.example.com", "", true},
		{"panel.example.com", "https://panel.example.com", true},
		{"PANEL.example.com", "https://panel.EXAMPLE.com", true},
		{"panel.example.com:443", "https://panel.example.com", true},
		{"panel.example.com", "https://panel.example.com:443", true},
		{"panel.example.com:80", "http://panel.example.com", true},
		{"panel.example.com", "http://panel.example.com:80", true},
		{"[2001:db8::1]:443", "https://[2001:db8::1]", true},
		{"panel.example.com:8443", "https://panel.example.com:8443", true},
		// The default port belongs to the Origin's scheme only.
		{"panel.example.com:80", "https://panel.example.com", false},
		{"panel.example.com:443", "http://panel.example.com", false},
		{"panel.example.com", "https://panel.example.com:8443", false},
		{"127.0.0.1:8008", "https://panel.example.com", false},
		{"panel.example.com", "https://other.example.com", false},
		{"panel.example.com", "null", false},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		assert.Equal(t, tc.want, checkSameOrigin(r), "Host %q, Origin %q", tc.host, tc.origin)
	}
}

// The WebSocket upgrade must accept exactly the origins the password login
// accepts; otherwise a Host with the default port logs in but every live-data,
// terminal and file-manager connection is refused with 403.
func TestWebSocketOriginMatchesLogin(t *testing.T) {
	cleanup := setupJWTSessionTest(t)
	defer cleanup()
	oldDebug := singleton.Conf.Debug
	// Restore before cleanup() resets singleton.Conf (defers run in reverse).
	defer func() { singleton.Conf.Debug = oldDebug; InitUpgrader() }()

	cases := []struct {
		host, origin string
		want         bool
	}{
		{"panel.example.com", "https://panel.example.com", true},
		{"panel.example.com:443", "https://panel.example.com", true},
		{"panel.example.com", "https://panel.example.com:443", true},
		{"panel.example.com:80", "https://panel.example.com", false},
		{"panel.example.com", "https://other.example.com", false},
		{"panel.example.com", "null", false},
	}
	for _, debug := range []bool{false, true} {
		singleton.Conf.Debug = debug
		InitUpgrader()
		for _, tc := range cases {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/ws/server", nil)
			r.Host = tc.host
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Version", "13")
			r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			w := httptest.NewRecorder()
			_, err := upgrader.Upgrade(w, r, nil)
			require.Error(t, err, "the recorder cannot be hijacked")
			originAllowed := w.Code != http.StatusForbidden
			assert.Equal(t, tc.want, originAllowed, "debug %v, Host %q, Origin %q", debug, tc.host, tc.origin)
			assert.Equal(t, tc.want, checkSameOrigin(r), "the password login applies the same rule")
		}
	}
}

func TestHostWithoutDefaultPort(t *testing.T) {
	assert.Equal(t, "example.com", hostWithoutDefaultPort("https", "example.com:443"))
	assert.Equal(t, "example.com", hostWithoutDefaultPort("HTTP", "example.com:80"))
	assert.Equal(t, "example.com:80", hostWithoutDefaultPort("https", "example.com:80"))
	assert.Equal(t, "[::1]", hostWithoutDefaultPort("https", "[::1]:443"))
	assert.Equal(t, "example.com:443", hostWithoutDefaultPort("ws", "example.com:443"))
	assert.Equal(t, "example.com", hostWithoutDefaultPort("https", "example.com"))
}

type loginAttempt struct {
	host, origin, secFetchSite, password string
}

// newLoginRouter registers the login route the way routers() does: the
// LoginHandler of the JWT middleware built from initParams(), behind the
// /api/v1 body limit. The real-IP middleware is replaced by a fixed address.
func newLoginRouter(t *testing.T) *gin.Engine {
	t.Helper()
	singleton.Conf.JWTSecretKey = jwtSessionTestMasterKey
	pw, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, singleton.DB.Model(&model.User{}).Where("id = ?", 100).Update("password", string(pw)).Error)

	mw, err := jwt.New(initParams())
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("api/v1", func(c *gin.Context) {
		c.Set(model.CtxKeyRealIPStr, "192.0.2.1")
	}, restRequestBodyLimitMiddleware(restAPIRequestMaxBodyBytes))
	api.POST("/login", mw.LoginHandler)
	return r
}

func doLogin(t *testing.T, r *gin.Engine, a loginAttempt) (int, model.CommonResponse[model.LoginResponse]) {
	t.Helper()
	body, err := json.Marshal(model.LoginRequest{Username: "victim", Password: a.password})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login", bytes.NewReader(body))
	req.Host = a.host
	if a.origin != "" {
		req.Header.Set("Origin", a.origin)
	}
	if a.secFetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", a.secFetchSite)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ua")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var resp model.CommonResponse[model.LoginResponse]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return w.Code, resp
}

func wafRowCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	require.NoError(t, singleton.DB.Model(&model.WAF{}).Count(&n).Error)
	return n
}

// Requests go through the registered login handler. A correct password is
// refused when Origin and Host disagree, with a message that names the reverse
// proxy; a wrong password and a cross-site request keep the generic error.
// All of them answer 200 with success=false, as before.
func TestLoginHandlerResponses(t *testing.T) {
	oldLocalizer := singleton.Localizer
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	t.Cleanup(func() { singleton.Localizer = oldLocalizer })

	const (
		allowed  = "allowed"
		mismatch = "mismatch"
		generic  = "generic"
	)
	cases := []struct {
		name    string
		attempt loginAttempt
		want    string
		wafRows int64
	}{
		{"same host", loginAttempt{"panel.example.com", "https://panel.example.com", "same-origin", "correct horse"}, allowed, 0},
		{"no origin", loginAttempt{"127.0.0.1:8008", "", "", "correct horse"}, allowed, 0},
		{"proxy rewrites Host", loginAttempt{"127.0.0.1:8008", "https://panel.example.com", "same-origin", "correct horse"}, mismatch, 0},
		{"proxy drops non-default port", loginAttempt{"panel.example.com", "https://panel.example.com:8443", "same-origin", "correct horse"}, mismatch, 0},
		{"Host carries default https port", loginAttempt{"panel.example.com:443", "https://panel.example.com", "same-origin", "correct horse"}, allowed, 0},
		{"Origin carries default https port", loginAttempt{"panel.example.com", "https://panel.example.com:443", "same-origin", "correct horse"}, allowed, 0},
		{"Host carries default http port", loginAttempt{"panel.example.com:80", "http://panel.example.com", "same-origin", "correct horse"}, allowed, 0},
		{"https Origin against port 80", loginAttempt{"panel.example.com:80", "https://panel.example.com", "same-origin", "correct horse"}, mismatch, 0},
		{"wrong password", loginAttempt{"panel.example.com", "https://panel.example.com", "same-origin", "wrong"}, generic, 1},
		{"cross-site request", loginAttempt{"panel.example.com", "https://attacker.example.net", "cross-site", "correct horse"}, generic, 0},
		{"cross-site request with matching Origin", loginAttempt{"panel.example.com", "https://panel.example.com", "cross-site", "correct horse"}, generic, 0},
		// "Origin: null" (sandboxed frames, some privacy tools) names no host,
		// so the reverse-proxy hint would mislead.
		{"opaque null Origin", loginAttempt{"panel.example.com", "null", "same-origin", "correct horse"}, generic, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanup := setupJWTSessionTest(t)
			defer cleanup()
			r := newLoginRouter(t)

			code, resp := doLogin(t, r, tc.attempt)
			assert.Equal(t, http.StatusOK, code, "status code is unchanged")
			switch tc.want {
			case allowed:
				assert.True(t, resp.Success, resp.Error)
				assert.NotEmpty(t, resp.Data.Token)
			case mismatch:
				assert.False(t, resp.Success)
				assert.Equal(t, loginOriginMismatchMessage(), resp.Error)
				assert.Contains(t, resp.Error, "reverse proxy")
			case generic:
				assert.False(t, resp.Success)
				assert.Equal(t, "ApiErrorUnauthorized", resp.Error)
			}
			assert.Equal(t, tc.wafRows, wafRowCount(t), "an origin mismatch must not feed the WAF; a wrong password still does")
		})
	}
}

// The new message follows the dashboard language.
func TestLoginHandlerMismatchMessageIsLocalized(t *testing.T) {
	cleanup := setupJWTSessionTest(t)
	defer cleanup()
	oldLocalizer := singleton.Localizer
	singleton.Localizer = i18n.NewLocalizer("zh_CN", "nezha", "translations", i18n.Translations)
	t.Cleanup(func() { singleton.Localizer = oldLocalizer })

	r := newLoginRouter(t)
	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	lastLoginOriginLog.Store(0)
	t.Cleanup(func() { lastLoginOriginLog.Store(0) })

	_, resp := doLogin(t, r, loginAttempt{"127.0.0.1:8008", "https://panel.example.com", "same-origin", "correct horse"})
	assert.False(t, resp.Success)
	assert.Contains(t, resp.Error, "反向代理")
	assert.Contains(t, logBuf.String(), `login refused: request Origin host "panel.example.com" does not match Host "127.0.0.1:8008"`)
}

func TestLoginOriginMismatchLogIsThrottled(t *testing.T) {
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })
	lastLoginOriginLog.Store(0)
	t.Cleanup(func() { lastLoginOriginLog.Store(0) })

	r := httptest.NewRequest(http.MethodPost, "/api/v1/login", nil)
	r.Host = "127.0.0.1:8008"
	r.Header.Set("Origin", "https://panel.example.com/ignored-path")
	logLoginOriginMismatch(r)
	logLoginOriginMismatch(r)

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "login refused"), "one line per interval")
	assert.Contains(t, out, `"panel.example.com"`)
	assert.Contains(t, out, `"127.0.0.1:8008"`)
	assert.NotContains(t, out, "ignored-path", "only the host part of Origin is logged")
}

func TestLoginOriginMismatchMessageIsTranslated(t *testing.T) {
	oldLocalizer := singleton.Localizer
	t.Cleanup(func() { singleton.Localizer = oldLocalizer })

	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	english := loginOriginMismatchMessage()
	assert.Contains(t, english, "reverse proxy")

	singleton.Localizer = i18n.NewLocalizer("zh_CN", "nezha", "translations", i18n.Translations)
	assert.Contains(t, loginOriginMismatchMessage(), "反向代理")

	singleton.Localizer = i18n.NewLocalizer("zh_TW", "nezha", "translations", i18n.Translations)
	assert.Contains(t, loginOriginMismatchMessage(), "反向代理")

	// Languages without a translation fall back to the English msgid.
	singleton.Localizer = i18n.NewLocalizer("de_DE", "nezha", "translations", i18n.Translations)
	assert.Equal(t, english, loginOriginMismatchMessage())
}
