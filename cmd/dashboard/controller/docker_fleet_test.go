package controller

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
	"github.com/stretchr/testify/require"
)

func TestDockerFleetScopeAndCursor(t *testing.T) {
	old, conf := singleton.ServerShared, singleton.Conf
	t.Cleanup(func() { singleton.ServerShared = old; singleton.Conf = conf })
	singleton.ServerShared = singleton.NewEmptyServerClassForTest()
	singleton.Conf = &singleton.ConfigClass{Config: &model.Config{}}
	for i := 1; i <= 35; i++ {
		s := &model.Server{}
		s.ID = uint64(i)
		s.Name = fmt.Sprint("demo-", i)
		s.SetUserID(7)
		if i == 2 {
			s.SetUserID(8)
		}
		singleton.ServerShared.InsertForTest(s)
	}
	read := func(path string, uid uint64, admin bool) (*fleetPage, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/api/v1/docker/containers"+path, nil)
		c.Request.Header.Set("X-Nezha-Inventory", "2:spoof")
		u := &model.User{Common: model.Common{ID: uid}, Role: model.RoleMember}
		if admin {
			u.Role = model.RoleAdmin
		}
		c.Set(model.CtxKeyAuthorizedUser, u)
		return dockerFleet(c)
	}
	_, err := read("", 0, false)
	require.Error(t, err)
	_, err = read("?after=-1", 7, false)
	require.Error(t, err)
	r, err := read("", 7, false)
	require.NoError(t, err)
	require.False(t, r.Disabled)
	require.Len(t, r.Nodes, 32)
	require.EqualValues(t, 33, r.Next)
	for _, s := range r.Nodes {
		require.NotEqualValues(t, 2, s.ID)
		require.Equal(t, "offline", s.Status)
	}
	r, err = read("?after=33", 7, false)
	require.NoError(t, err)
	require.Len(t, r.Nodes, 2)
	require.Zero(t, r.Next)
	r, err = read("", 8, false)
	require.NoError(t, err)
	require.Len(t, r.Nodes, 1)
	s, _ := singleton.ServerShared.Get(2)
	s.SetUserID(7)
	r, err = read("", 8, false)
	require.NoError(t, err)
	require.Empty(t, r.Nodes)
	r, err = read("", 8, true)
	require.NoError(t, err)
	require.Len(t, r.Nodes, 32)
	require.Nil(t, fleetHints(strings.Repeat("1:bad,", 40)))
	require.Equal(t, "v1", fleetHints("9:v1")[9])
}
