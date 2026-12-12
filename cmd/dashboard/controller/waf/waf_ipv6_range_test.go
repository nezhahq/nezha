package waf

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// An attacker rotating through the addresses of a /64 is refused by the WAF
// middleware once the /64 is blocked: the request never reaches the login
// handler, so it cannot record another failure either. That is what keeps
// the number of records of a range bounded.
func TestWafRefusesFreshAddressesOfABlockedSlash64BeforeTheHandler(t *testing.T) {
	originalDB, originalConf := singleton.DB, singleton.Conf
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.WAF{}))
	singleton.DB = db
	conf := &model.Config{}
	conf.WebRealIPHeader = "CF-Connecting-IP"
	singleton.Conf = &singleton.ConfigClass{Config: conf}
	t.Cleanup(func() {
		_ = sqlDB.Close()
		singleton.DB, singleton.Conf = originalDB, originalConf
	})

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RealIp, Waf)
	handled := 0
	router.POST("/api/v1/login", func(c *gin.Context) {
		handled++
		// Every attempt fails, like a wrong password.
		require.NoError(t, model.BlockIP(singleton.DB, c.GetString(model.CtxKeyRealIPStr), model.WAFBlockReasonTypeLoginFail, model.BlockIDUnknownUser))
		c.Status(http.StatusOK)
	})
	login := func(ip string) int {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/login", nil)
		request.Header.Set("CF-Connecting-IP", ip)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response.Code
	}
	records := func() int64 {
		var n int64
		require.NoError(t, db.Model(&model.WAF{}).Count(&n).Error)
		return n
	}

	// The first attempt from a fresh address reaches the handler and blocks the /64.
	require.Equal(t, http.StatusOK, login("2001:db8:1:1::1"))
	require.Equal(t, 1, handled)
	// One failure blocks for only three seconds, which a slow runner can use
	// up before the loop below ends; four more make it 5^4 seconds.
	for range 4 {
		require.NoError(t, model.BlockIP(db, "2001:db8:1:1::1", model.WAFBlockReasonTypeLoginFail, model.BlockIDUnknownUser))
	}

	// Every other address of the /64 is refused while the block lasts.
	for i := range 20 {
		require.Equal(t, http.StatusForbidden, login(fmt.Sprintf("2001:db8:1:1::%x", i+2)))
	}
	require.Equal(t, 1, handled)
	require.Equal(t, int64(1), records())

	// Another /64 is not blocked.
	require.Equal(t, http.StatusOK, login("2001:db8:1:2::1"))
	require.Equal(t, 2, handled)
}
