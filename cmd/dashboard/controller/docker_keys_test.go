package controller

import (
	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestDockerKeyProjection(t *testing.T) {
	r := gin.New()
	r.GET("/", commonHandler(func(c *gin.Context) (*model.DockerInventory, error) {
		v := model.DockerInventory{Status: "ready", Version: "v1", Containers: []model.DockerContainer{{Name: "secret", Mode: "custom", Ports: `[{"PublicPort":1234,"PrivatePort":80,"Type":"tcp"}]`}}}
		if c.Query("guest") == "1" {
			return publicSnapshot(v, false), nil
		}
		return &v, nil
	}))
	for _, query := range []string{"", "guest=1"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/?"+query, nil))
		b := w.Body.String()
		require.Contains(t, b, `"success":true`)
		if query == "" {
			require.Contains(t, b, `"PublicPort":1234`)
			require.Contains(t, b, "network_mode")
		} else {
			require.Contains(t, b, `"summary":[1,0,0,0]`)
			require.NotContains(t, b, "secret")
			require.NotContains(t, b, "1234")
		}
	}
}
