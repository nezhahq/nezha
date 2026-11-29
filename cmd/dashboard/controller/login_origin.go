package controller

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"

	"github.com/nezhahq/nezha/service/singleton"
)

// errLoginOriginMismatch is returned by the authenticator when the browser's
// Origin does not name the Host the dashboard received. That is almost always
// a reverse proxy that rewrites Host (or drops its port), not a wrong
// password, so the login response says so instead of "incorrect password".
var errLoginOriginMismatch = errors.New("login request origin does not match host")

// ctxKeyLoginOriginMismatch marks a login refused by the same-origin check, so
// that unauthorized() can tell it apart from a failed credential check.
const ctxKeyLoginOriginMismatch = "nz-login-origin-mismatch"

const (
	loginOriginLogInterval = time.Minute
	loginOriginLogMaxHost  = 255
)

// lastLoginOriginLog throttles the server log line: the login route is
// reachable without authentication, so every refused request must not write
// one.
var lastLoginOriginLog atomic.Int64

func loginOriginMismatchMessage() string {
	return singleton.Localizer.T("Login was refused because the request Origin does not match the Host received by the dashboard. If you use a reverse proxy, make sure it forwards the original Host header, including the port.")
}

func originHost(r *http.Request) string {
	origin := r.Header["Origin"]
	if len(origin) == 0 {
		return ""
	}
	u, err := url.Parse(origin[0])
	if err != nil {
		return ""
	}
	return u.Host
}

func boundedLogHost(host string) string {
	if len(host) > loginOriginLogMaxHost {
		return host[:loginOriginLogMaxHost] + "..."
	}
	return host
}

// logLoginOriginMismatch writes the host parts of Origin and Host, at most once
// per loginOriginLogInterval. Neither carries credentials.
func logLoginOriginMismatch(r *http.Request) {
	now := time.Now().UnixNano()
	last := lastLoginOriginLog.Load()
	if now-last < int64(loginOriginLogInterval) || !lastLoginOriginLog.CompareAndSwap(last, now) {
		return
	}
	// #nosec G706 -- both values are printed with %q, which escapes CR/LF and
	// other control characters, and are length-bounded by boundedLogHost.
	log.Printf("NEZHA>> login refused: request Origin host %q does not match Host %q; check that the reverse proxy forwards the original Host header, including the port",
		boundedLogHost(originHost(r)), boundedLogHost(r.Host))
}

func refuseLoginOriginMismatch(c *gin.Context) error {
	// An opaque Origin such as "null" (sandboxed frames, some privacy tools)
	// names no host, so it cannot be a proxy rewriting Host; the reverse-proxy
	// hint would mislead, so keep the generic error for it.
	if originHost(c.Request) == "" {
		return jwt.ErrFailedAuthentication
	}
	c.Set(ctxKeyLoginOriginMismatch, true)
	logLoginOriginMismatch(c.Request)
	return errLoginOriginMismatch
}
