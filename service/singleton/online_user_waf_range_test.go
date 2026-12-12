package singleton

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
)

// openOnlineUserConn returns the dashboard side of a live websocket
// connection, as stored in OnlineUser.Conn, and the client side of it.
func openOnlineUserConn(t *testing.T) (server, client *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(httpServer.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server = <-accepted
	t.Cleanup(func() { _ = server.Close() })
	return server, client
}

// clientConnClosed reports whether the dashboard closed the connection.
func clientConnClosed(t *testing.T, client *websocket.Conn) bool {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, _, err := client.ReadMessage()
	require.Error(t, err)
	var netErr net.Error
	return !(errors.As(err, &netErr) && netErr.Timeout())
}

// A manual block of an IPv6 address blocks its whole /64, so it must also
// close the other connections of that /64, and only those.
func TestBlockByIPsClosesTheConnectionsOfTheBlockedSlash64(t *testing.T) {
	originalDB := DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.WAF{}))
	DB = db
	OnlineUserMapLock.Lock()
	originalUsers := OnlineUserMap
	OnlineUserMap = make(map[string]*model.OnlineUser)
	OnlineUserMapLock.Unlock()
	t.Cleanup(func() {
		OnlineUserMapLock.Lock()
		OnlineUserMap = originalUsers
		OnlineUserMapLock.Unlock()
		DB = originalDB
		_ = sqlDB.Close()
	})

	clients := map[string]*websocket.Conn{}
	for _, ip := range []string{"2001:db8:1:1::5", "2001:db8:1:1::6", "2001:db8:1:2::1", "192.0.2.1"} {
		server, client := openOnlineUserConn(t)
		AddOnlineUser(ip, &model.OnlineUser{IP: ip, Conn: server})
		clients[ip] = client
	}

	require.NoError(t, BlockByIPs([]string{"2001:db8:1:1::5"}))

	require.True(t, clientConnClosed(t, clients["2001:db8:1:1::5"]), "the blocked address")
	require.True(t, clientConnClosed(t, clients["2001:db8:1:1::6"]), "another address of the blocked /64")
	require.False(t, clientConnClosed(t, clients["2001:db8:1:2::1"]), "another /64")
	require.False(t, clientConnClosed(t, clients["192.0.2.1"]), "an IPv4 address")
	require.Error(t, model.CheckIP(db, "2001:db8:1:1::ffff"), "a fresh address of the blocked /64")
}
