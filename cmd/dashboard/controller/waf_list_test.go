package controller

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/utils"
	"github.com/nezhahq/nezha/service/singleton"
)

func setupWAFListTest(t *testing.T) {
	t.Helper()
	originalDB := singleton.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1) // every connection to :memory: is its own database
	require.NoError(t, db.AutoMigrate(&model.WAF{}))
	singleton.DB = db
	t.Cleanup(func() {
		_ = sqlDB.Close()
		singleton.DB = originalDB
	})
}

func insertWAFListRecord(t *testing.T, ip string, ageSeconds, count uint64) {
	t.Helper()
	binary, err := utils.IPStringToBinary(ip)
	require.NoError(t, err)
	require.NoError(t, singleton.DB.Create(&model.WAF{
		IP: binary, BlockIdentifier: model.BlockIDUnknownUser, BlockReason: model.WAFBlockReasonTypeLoginFail,
		BlockTimestamp: uint64(time.Now().Unix()) - ageSeconds, Count: count,
	}).Error)
}

func TestListBlockedAddressShowsIPv6Slash64sAndTheRangeBlockingThem(t *testing.T) {
	setupWAFListTest(t)
	// One failure from each of 12 /64s of a /48: each /64's own block is
	// over, the /48 is blocked.
	for i := range 12 {
		insertWAFListRecord(t, fmt.Sprintf("2001:db8:1:%x::1", i), 100+uint64(i), 1)
	}
	insertWAFListRecord(t, "192.0.2.1", 10, 5) // blocked
	insertWAFListRecord(t, "192.0.2.2", 50, 1) // block over

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/v1/waf?limit=3&offset=0", nil)
	res, err := listBlockedAddress(c)
	require.NoError(t, err)
	require.Equal(t, int64(14), res.Pagination.Total)
	require.Len(t, res.Value, 3)

	now := uint64(time.Now().Unix())
	require.Equal(t, "192.0.2.1", res.Value[0].IP)
	require.Equal(t, "192.0.2.1", res.Value[0].BlockedRange)
	require.Greater(t, res.Value[0].BlockedUntil, now)
	require.Equal(t, "192.0.2.2", res.Value[1].IP)
	require.Empty(t, res.Value[1].BlockedRange)
	require.Zero(t, res.Value[1].BlockedUntil)
	require.Equal(t, "2001:db8:1::/64", res.Value[2].IP)
	require.Equal(t, "2001:db8:1::/48", res.Value[2].BlockedRange)
	require.Greater(t, res.Value[2].BlockedUntil, now)

	// The admin frontend reads these JSON names; they are left out when the
	// entry is not blocked.
	encoded, err := json.Marshal(res.Value)
	require.NoError(t, err)
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &entries))
	require.Equal(t, "2001:db8:1::/64", entries[2]["ip"])
	require.Equal(t, "2001:db8:1::/48", entries[2]["blocked_range"])
	require.EqualValues(t, res.Value[2].BlockedUntil, entries[2]["blocked_until"])
	require.NotContains(t, entries[1], "blocked_range")
	require.NotContains(t, entries[1], "blocked_until")

	// Unblocking the range removes every record in it.
	bindJSON(c, []string{"2001:db8:1::/48"})
	_, err = batchDeleteBlockedAddress(c)
	require.NoError(t, err)
	var left []model.WAF
	require.NoError(t, singleton.DB.Find(&left).Error)
	require.Len(t, left, 2)
	require.NoError(t, model.CheckIP(singleton.DB, "2001:db8:1:ff::1"))
}
