package controller

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/service/singleton"
)

// The live-data stream only writes, but it must still read: otherwise the pongs
// of every open page stay in the receive queue until the page is closed.
func TestServerStreamReadsClientFrames(t *testing.T) {
	cleanup := setupJWTSessionTest(t)
	defer cleanup()
	originalServer := singleton.ServerShared
	singleton.ServerShared = singleton.NewEmptyServerClassForTest()
	t.Cleanup(func() { singleton.ServerShared = originalServer })
	InitUpgrader()

	router := gin.New()
	finished := make(chan struct{})
	router.GET("/ws/server", func(c *gin.Context) {
		defer close(finished)
		_, _ = serverStream(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/server", nil)
	require.NoError(t, err)
	defer conn.Close()

	pongs := make(chan string, 1)
	conn.SetPongHandler(func(data string) error {
		pongs <- data
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}()

	// The server can only answer a ping queued behind other frames after reading them.
	deadline := time.Now().Add(5 * time.Second)
	for range 100 {
		require.NoError(t, conn.WriteControl(websocket.PongMessage, nil, deadline))
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("ignored")))
	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("drained"), deadline))
	select {
	case data := <-pongs:
		require.Equal(t, "drained", data)
	case <-time.After(5 * time.Second):
		t.Fatal("the stream does not read frames from the client")
	}

	require.NoError(t, conn.Close())
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not stop after the client disconnected")
	}
}
