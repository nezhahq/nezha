package controller

import (
	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func beginServerControl(c *gin.Context, serverID uint64) (func(), error) {
	return serverTaskAdmission(c, serverID)()
}

// Capture request identity before sending: a timed-out Send can outlive Gin's
// request context. Its final admission must not read a recycled *gin.Context.
func serverTaskAdmission(c *gin.Context, serverID uint64) func() (func(), error) {
	return serverTaskAdmissionWithCheck(c, serverID, nil)
}

// A configuration task can wait in the send queue while DDNS is enabled.
func serverConfigAdmission(c *gin.Context, serverID uint64) func() (func(), error) {
	if canWriteServerDDNS(c) {
		return serverTaskAdmission(c, serverID)
	}
	return serverTaskAdmissionWithCheck(c, serverID, func(s *model.Server) bool { return !s.EnableDDNS })
}

func serverTaskAdmissionWithCheck(c *gin.Context, serverID uint64, allowed func(*model.Server) bool) func() (func(), error) {
	user, ok := c.Get(model.CtxKeyAuthorizedUser)
	if !ok || !patAllowsServer(c, serverID) {
		err := singleton.Localizer.ErrorT("permission denied")
		return func() (func(), error) { return nil, err }
	}
	caller := user.(*model.User)
	userID, admin := caller.ID, caller.Role.IsAdmin()
	ctx := c.Request.Context()
	return func() (func(), error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, current, err := singleton.BeginServerControl(serverID, userID, admin)
		if err == nil && allowed != nil && !allowed(current) {
			release()
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
		return release, err
	}
}

// serverRecordWritable gates edits and deletes of the server record itself,
// which dispatch nothing and so take no control lease. Server.HasPermission
// alone admits the destination of a transfer the agent has not confirmed yet.
// Admins stay exempt, as for the control lease.
func serverRecordWritable(c *gin.Context, serverID uint64) bool {
	return callerIsAdmin(c) || singleton.ServerOwnershipSettled(serverID, getUid(c))
}
