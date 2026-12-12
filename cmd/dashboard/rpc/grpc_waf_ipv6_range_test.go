package rpc

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// Agents reach the dashboard over gRPC, which checks the WAF itself. An
// address the agent never used before must be refused when its /64 is
// blocked, and an address of another /64 must still reach the auth check.
func TestUnaryCallFromAFreshAddressOfABlockedSlash64IsRefused(t *testing.T) {
	withRealIPHeader(t, "X-Real-IP")
	originalDB := singleton.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(model.WAF{}))
	singleton.DB = db
	t.Cleanup(func() {
		singleton.DB = originalDB
		_ = sqlDB.Close()
	})
	for i := range 5 {
		require.NoError(t, model.BlockIP(db, fmt.Sprintf("2001:db8:1:1::%x", i+1), model.WAFBlockReasonTypeAgentAuthFail, model.BlockIDgRPC))
	}

	var authChecks atomic.Int32
	authenticated := func(context.Context) (uint64, error) {
		authChecks.Add(1)
		return 0, errors.New("auth check reached")
	}
	server := serveH2C(t, admitUnaryAtHeaders(grpc.NewServer(), authenticated, time.Minute))

	if got := callWithheldMessage(t, server, "ReportSystemInfo2", "X-Real-IP", "2001:db8:1:1::ff"); got != "2" {
		t.Fatalf("grpc-status = %q, want 2 (Unknown)", got)
	}
	require.Zero(t, authChecks.Load(), "the WAF must refuse the call before the auth check")

	callWithheldMessage(t, server, "ReportSystemInfo2", "X-Real-IP", "2001:db8:1:2::1")
	require.Equal(t, int32(1), authChecks.Load(), "another /64 is not blocked")
}
