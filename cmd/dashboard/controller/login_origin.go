package controller

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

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

// hostWithoutDefaultPort drops the port from host when it is the default port
// of scheme, so "example.com:443" and "example.com" compare equal for https.
// The scheme always comes from the Origin, so this never matches a different
// scheme or a non-default port.
func hostWithoutDefaultPort(scheme, host string) string {
	var defaultPort string
	switch strings.ToLower(scheme) {
	case "https":
		defaultPort = "443"
	case "http":
		defaultPort = "80"
	default:
		return host
	}
	h, port, err := net.SplitHostPort(host)
	if err != nil || port != defaultPort {
		return host
	}
	if strings.Contains(h, ":") {
		return "[" + h + "]"
	}
	return h
}

// loginSameOrigin is checkSameOrigin for the password login only: it also
// treats the default port of the Origin's scheme as absent on both sides, so
// Host "example.com:443" matches Origin "https://example.com". Other callers
// of checkSameOrigin (the debug WebSocket origin check) keep the exact
// comparison.
func loginSameOrigin(r *http.Request) bool {
	origin := r.Header["Origin"]
	if len(origin) == 0 {
		return true
	}
	u, err := url.Parse(origin[0])
	if err != nil {
		return false
	}
	return equalASCIIFold(hostWithoutDefaultPort(u.Scheme, u.Host), hostWithoutDefaultPort(u.Scheme, r.Host))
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
	var originHost string
	if origin := r.Header["Origin"]; len(origin) > 0 {
		if u, err := url.Parse(origin[0]); err == nil {
			originHost = u.Host
		}
	}
	// #nosec G706 -- both values are printed with %q, which escapes CR/LF and
	// other control characters, and are length-bounded by boundedLogHost.
	log.Printf("NEZHA>> login refused: request Origin host %q does not match Host %q; check that the reverse proxy forwards the original Host header, including the port",
		boundedLogHost(originHost), boundedLogHost(r.Host))
}

func refuseLoginOriginMismatch(c *gin.Context) error {
	c.Set(ctxKeyLoginOriginMismatch, true)
	logLoginOriginMismatch(c.Request)
	return errLoginOriginMismatch
}
