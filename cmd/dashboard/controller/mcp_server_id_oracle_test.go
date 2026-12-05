package controller

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

// Every MCP tool that takes a server_id resolves it through
// requireServerAccess. A member must get the same error for another user's
// server and for an unknown ID: an unknown ID answered "agent offline",
// which told members which server IDs exist (GHSA-r3hh-m973-rcrj).
func TestRequireServerAccessDoesNotRevealForeignServers(t *testing.T) {
	cleanup, owner := setupMCPTestWithDatabase(t, filepath.Join(t.TempDir(), "sqlite.db"))
	defer cleanup()
	require.Equal(t, uint64(100), owner) // owns server 7

	member := ctxAs(300, model.RoleMember)
	_, foreign := requireServerAccess(member, 7)
	_, unknown := requireServerAccess(member, 9999)
	require.ErrorIs(t, foreign, errMCPPermDenied)
	require.ErrorIs(t, unknown, errMCPPermDenied, "an unknown server answers differently from another user's")

	// Administrators see every server and keep the distinct answer.
	_, adminUnknown := requireServerAccess(ctxAs(1, model.RoleAdmin), 9999)
	require.True(t, errors.Is(adminUnknown, errMCPServerOffline), "got %v", adminUnknown)
}
