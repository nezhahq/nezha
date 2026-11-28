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

func TestHostWithoutDefaultPort(t *testing.T) {
	assert.Equal(t, "example.com", hostWithoutDefaultPort("https", "example.com:443"))
	assert.Equal(t, "example.com", hostWithoutDefaultPort("HTTP", "example.com:80"))
	assert.Equal(t, "example.com:80", hostWithoutDefaultPort("https", "example.com:80"))
	assert.Equal(t, "[::1]", hostWithoutDefaultPort("https", "[::1]:443"))
	assert.Equal(t, "example.com:443", hostWithoutDefaultPort("ws", "example.com:443"))
	assert.Equal(t, "example.com", hostWithoutDefaultPort("https", "example.com"))
}

// A correct password is refused when Origin and Host disagree, with a message
// that names the reverse proxy instead of the generic credential error, and
// without counting the request against the WAF.
func TestLoginOriginMismatchResponse(t *testing.T) {
	oldLocalizer := singleton.Localizer
	singleton.Localizer = i18n.NewLocalizer("en_US", "nezha", "translations", i18n.Translations)
	t.Cleanup(func() { singleton.Localizer = oldLocalizer })

	cases := []struct {
		name, host, origin string
		ok, mismatch       bool
	}{
		{"same host", "panel.example.com", "https://panel.example.com", true, false},
		{"no origin", "127.0.0.1:8008", "", true, false},
		{"proxy rewrites Host", "127.0.0.1:8008", "https://panel.example.com", false, true},
		{"proxy drops non-default port", "panel.example.com", "https://panel.example.com:8443", false, true},
		{"Host carries default https port", "panel.example.com:443", "https://panel.example.com", true, false},
		{"Origin carries default https port", "panel.example.com", "https://panel.example.com:443", true, false},
		{"Host carries default http port", "panel.example.com:80", "http://panel.example.com", true, false},
		{"https Origin against port 80", "panel.example.com:80", "https://panel.example.com", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanup := setupJWTSessionTest(t)
			defer cleanup()

			pw, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
			require.NoError(t, err)
			require.NoError(t, singleton.DB.Model(&model.User{}).Where("id = ?", 100).Update("password", string(pw)).Error)

			ctx := newCtxForUser(0, "192.0.2.1", "ua")
			body, _ := json.Marshal(model.LoginRequest{Username: "victim", Password: "correct horse"})
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/login", bytes.NewReader(body))
			ctx.Request.Host = tc.host
			if tc.origin != "" {
				ctx.Request.Header.Set("Origin", tc.origin)
			}
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Request.Header.Set("User-Agent", "ua")
			ctx.Set(model.CtxKeyRealIPStr, "192.0.2.1")

			_, err = authenticator()(ctx)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errLoginOriginMismatch)
			assert.True(t, ctx.GetBool(ctxKeyLoginOriginMismatch))

			var wafRows int64
			require.NoError(t, singleton.DB.Model(&model.WAF{}).Count(&wafRows).Error)
			assert.Zero(t, wafRows, "an origin mismatch is not a failed password and must not feed the WAF")

			w := httptest.NewRecorder()
			resp, _ := gin.CreateTestContext(w)
			resp.Set(ctxKeyLoginOriginMismatch, true)
			unauthorized()(resp, http.StatusUnauthorized, err.Error())
			assert.Equal(t, http.StatusOK, w.Code, "status code is unchanged")
			var got model.CommonResponse[any]
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.False(t, got.Success)
			assert.Equal(t, loginOriginMismatchMessage(), got.Error)
			assert.Contains(t, got.Error, "reverse proxy")
		})
	}
}

// Credential failures and cross-site requests keep the generic error.
func TestLoginOtherFailuresKeepGenericError(t *testing.T) {
	cleanup := setupJWTSessionTest(t)
	defer cleanup()

	pw, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, singleton.DB.Model(&model.User{}).Where("id = ?", 100).Update("password", string(pw)).Error)

	newLogin := func(password string) *gin.Context {
		ctx := newCtxForUser(0, "192.0.2.1", "ua")
		body, _ := json.Marshal(model.LoginRequest{Username: "victim", Password: password})
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/login", bytes.NewReader(body))
		ctx.Request.Host = "panel.example.com"
		ctx.Request.Header.Set("Origin", "https://panel.example.com")
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Set(model.CtxKeyRealIPStr, "192.0.2.1")
		return ctx
	}

	ctx := newLogin("wrong")
	_, err = authenticator()(ctx)
	require.Equal(t, jwt.ErrFailedAuthentication, err)
	assert.False(t, ctx.GetBool(ctxKeyLoginOriginMismatch))

	ctx = newLogin("correct horse")
	ctx.Request.Header.Set("Sec-Fetch-Site", "cross-site")
	ctx.Request.Header.Set("Origin", "https://attacker.example.net")
	_, err = authenticator()(ctx)
	require.Equal(t, jwt.ErrFailedAuthentication, err)
	assert.False(t, ctx.GetBool(ctxKeyLoginOriginMismatch))

	w := httptest.NewRecorder()
	resp, _ := gin.CreateTestContext(w)
	unauthorized()(resp, http.StatusUnauthorized, err.Error())
	var got model.CommonResponse[any]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "ApiErrorUnauthorized", got.Error)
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
