package controller

import (
	"context"
	"encoding/hex"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// @Summary Read the current session's Docker inventory (JWT only)
// @Security BearerAuth
// @Tags server
// @Produce json
// @Param id path uint true "Server ID"
// @Param version query string false "Last inventory version"
// @Success 200 {object} model.CommonResponse[model.DockerInventory]
// @Router /server/{id}/containers [get]
func getDockerInventory(c *gin.Context) (*model.DockerInventory, error) {
	return readDockerInventory(c, false)
}

// Guests may request only the public tab. An invalid session or PAT must
// never fall through to the guest projection.
func dockerIdentity(c *gin.Context) (uint64, bool) {
	if APITokenFromContext(c) != nil {
		return 0, false
	}
	v, present := c.Get(model.CtxKeyAuthorizedUser)
	if !present {
		return 0, true
	}
	u, _ := v.(*model.User)
	if u == nil || u.ID == 0 {
		return 0, false
	}
	return u.ID, true
}

func dockerNode(c *gin.Context, uid, id uint64) (func(), *model.Server) {
	release, s, err := singleton.BeginServerControl(id, uid, callerIsAdmin(c))
	if err != nil {
		return nil, nil
	}
	if !s.HasPermission(c) || !patAllowsServer(c, id) {
		release()
		return nil, nil
	}
	return release, s
}

func readDockerInventory(c *gin.Context, tab bool) (*model.DockerInventory, error) {
	c.Header("Cache-Control", "private, no-store")
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	uid, valid := dockerIdentity(c)
	if err != nil || id == 0 || !valid {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}

	if tab {
		if c.GetHeader("X-Nezha-User") != strconv.FormatUint(uid, 10) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
		var mode string
		singleton.Conf.WithReadLock(func() { mode = visibility(singleton.Conf.ConfigDashboard) })
		if mode == "hidden" {
			return &model.DockerInventory{Status: "disabled"}, nil
		}
		node, ok := singleton.ServerShared.Get(id)
		if !ok || node == nil || !userCanViewServer(c, node) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
		if uid == 0 || !node.HasPermission(c) {
			if mode != "public" || uid == 0 && singleton.Conf.ForceAuth {
				return nil, singleton.Localizer.ErrorT("permission denied")
			}
			return publicSnapshot(node.DockerInventory(time.Now()), c.Query("probe") == "1"), nil
		}
		// Registration publishes the recipient before the Agent rotates credentials.
		if transfers := singleton.ServerTransferShared; transfers != nil {
			owner, pending := transfers.LookupOwnerAndPending(node)
			if pending != nil && owner == uid && pending.ToUserID == uid {
				return &model.DockerInventory{Status: "pending"}, nil
			}
		}
	}
	if uid == 0 {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	release, s := dockerNode(c, uid, id)
	if s == nil {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	defer release()
	now := time.Now()
	view := s.DockerInventory(now)
	version := c.Query("version")
	if tab {
		return userSnapshot(view, c.Query("probe") == "1", version), nil
	}
	view = dockerAccess(c, id, view, version, now)
	return &view, nil
}

func dockerAccess(c *gin.Context, id uint64, view model.DockerInventory, version string, now time.Time) model.DockerInventory {
	admin := callerIsAdmin(c)
	v := adminPage(view, admin, version, now)
	if admin {
		v.MonitoringSkipped = singleton.DockerAlertSkipped(id)
	}
	if v.Status != "ready" {
		return v
	}
	switch {
	case !admin:
		v.DisabledReason = "not_admin"
	case !v.Manage:
		if v.DisabledReason == "" {
			v.DisabledReason = "read_only"
		}
	case !protectedDockerTransport(c):
		v.DisabledReason = "transport"
	default:
		v.CanEdit = true
	}
	return v
}

// Both inventory endpoints reauthorize each read. Only a matching version
// of the same projection permits the client to keep its existing rows.
func adminPage(v model.DockerInventory, admin bool, version string, now time.Time) model.DockerInventory {
	if v.Status != "ready" || v.Version == "" {
		return model.DockerInventory{Status: v.Status, UpdatedAt: v.UpdatedAt, Polling: v.Polling}
	}
	if !admin {
		v.Manage = false
		v.Version = "m-" + v.Version
	}
	v.ServerTime = now.Unix()
	if version == v.Version {
		v.Containers, v.Unchanged = nil, true
	}
	return v
}

func registerDocker(auth, optionalAuth *gin.RouterGroup, patForbidden gin.HandlerFunc) {
	auth.POST("/server/:id/containers/control", patForbidden, commonHandler(controlDocker))
	auth.PATCH("/docker/visibility", patForbidden, commonHandler(setDockerVisibility))
	optionalAuth.GET("/server/:id/containers/tab", patForbidden, commonHandler(getUserContainers))
	auth.GET("/docker/containers", patForbidden, commonHandler(dockerFleet))
	auth.GET("/server/:id/containers", patForbidden, commonHandler(getDockerInventory))
}

func dockerAlertAdmin(c *gin.Context) bool {
	uid, ok := dockerIdentity(c)
	return ok && uid != 0 && callerIsAdmin(c) && singleton.Conf != nil
}

func visibility(cfg model.ConfigDashboard) string {
	switch cfg.DockerVisibility {
	case "authorized", "public":
		return cfg.DockerVisibility
	}
	return "hidden"
}
func setDockerVisibility(c *gin.Context) (any, error) {
	var form struct{ Mode string }
	if !dockerAlertAdmin(c) || c.ShouldBindJSON(&form) != nil || form.Mode != "hidden" && form.Mode != "authorized" && form.Mode != "public" {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	cfg := singleton.Conf
	return nil, cfg.WithWriteLock(func(save func() error) error {
		before := cfg.DockerVisibility
		cfg.DockerVisibility = form.Mode
		if err := save(); err != nil {
			cfg.DockerVisibility = before
			return err
		}
		return nil
	})
}

// Forwarded headers alone cannot attest a protected browser connection.
func composeTransport(c *gin.Context, uid uint64) bool {
	if ids := c.Request.Header.Values("X-Nezha-User"); len(ids) != 1 || ids[0] != strconv.FormatUint(uid, 10) {
		return false
	}
	return protectedDockerTransport(c)
}

func protectedDockerTransport(c *gin.Context) bool {
	r := c.Request
	if r.TLS != nil {
		return true
	}
	for name := range r.Header {
		if name == "Forwarded" || name == "X-Real-Ip" || strings.HasPrefix(name, "X-Forwarded-") {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = strings.Trim(r.Host, "[]")
	}
	return net.ParseIP(host).IsLoopback() && net.ParseIP(c.RemoteIP()).IsLoopback()
}

func controlDocker(c *gin.Context) (result *singleton.DockerReply, err error) {
	c.Header("Cache-Control", "private, no-store")
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	var op singleton.DockerOperation
	if err != nil || id == 0 || !dockerAlertAdmin(c) || c.Request.ContentLength < 0 || c.Request.ContentLength > singleton.DockerControlLimit || c.ShouldBindJSON(&op) != nil {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	uid := getUid(c)
	start := time.Now()
	defer func() {
		entry := dockerAudit(uid, id, op, result)
		entry.DurationMs = time.Since(start).Milliseconds()
		if singleton.DB != nil {
			if e := singleton.DB.Create(&entry).Error; e != nil {
				log.Printf("NEZHA>> docker audit write failed: %v", e)
			}
		}
	}()
	exp, ok := jwt.ExtractClaims(c)["exp"].(float64)
	if !ok || (op.Action == "compose" || op.Action == "run") && !composeTransport(c, uid) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	ctx, cancel := context.WithDeadline(c.Request.Context(), time.Unix(int64(exp), 0))
	defer cancel()
	defer registerStreamConnection(c, cancel)()
	return singleton.ControlDocker(ctx, id, uid, c.GetString(jwtClaimKeyID), op)
}

// Use the existing audit table and retention policy. Never persist request bodies,
// arbitrary action strings, raw Agent errors or confirmation credentials.
func dockerAudit(uid, id uint64, op singleton.DockerOperation, reply *singleton.DockerReply) model.MCPAuditLog {
	entry := model.MCPAuditLog{UserID: uid, ServerID: id, Tool: "docker.invalid", Outcome: "denied"}
	switch op.Action {
	case "start", "stop", "restart", "delete", "compose", "run":
		entry.Tool = "docker." + op.Action
	}
	if len(op.ID) == 64 {
		if _, err := hex.DecodeString(op.ID); err == nil {
			entry.Target = op.ID
		}
	}
	if reply != nil {
		entry.Outcome = reply.Code
	}
	return entry
}
