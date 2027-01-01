package controller

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
	"github.com/stretchr/testify/require"
)

func TestDockerRuleCompatibility(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)
	host := model.AlertRule{Common: model.Common{ID: 1, UpdatedAt: at}, Rules: []*model.Rule{{Type: "cpu"}}}
	docker := model.AlertRule{Common: model.Common{ID: 2, UpdatedAt: at}, Rules: []*model.Rule{{Type: "docker", Docker: &model.DockerCondition{Kind: "missing"}}}}
	native := model.AlertRuleForm{Rules: host.Rules}
	container := model.AlertRuleForm{Rules: docker.Rules}
	require.True(t, compatibleRuleEdit(&host, native, time.Time{}))
	require.False(t, compatibleRuleEdit(&docker, native, time.Time{}))
	require.False(t, compatibleRuleEdit(&host, container, at))
	require.False(t, compatibleRuleEdit(&docker, container, time.Time{}))
	require.False(t, compatibleRuleEdit(&docker, container, at.Add(-time.Nanosecond)))
	require.True(t, compatibleRuleEdit(&docker, container, at))
	rows := []model.AlertRule{host, docker}
	old := ruleSelection{IDs: []uint64{1, 2}}
	require.Error(t, old.validate(rows))
	require.NoError(t, old.validate(rows[:1]))
	old.Revisions = map[uint64]time.Time{1: at, 2: at}
	require.NoError(t, old.validate(rows))
	require.Error(t, old.validate(rows[:1]))
	old.Revisions[2] = at.Add(time.Second)
	require.Error(t, old.validate(rows))
	for _, q := range []string{"", "?docker=0", "?docker=1&docker=1", "?docker=1"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/"+q, strings.NewReader("[1,2]"))
		require.Equal(t, q == "?docker=1", dockerRuleClient(c))
		var s ruleSelection
		require.Equal(t, q == "?docker=1", s.bind(c) != nil)
	}
}

func TestDockerDeleteNodeInvalidatesSelection(t *testing.T) {
	cleanup, uid := setupMCPTest(t)
	defer cleanup()
	db := singleton.DB
	require.NoError(t, db.AutoMigrate(&model.AlertRule{}, &model.DockerAlertState{}))
	host := &model.AlertRule{Common: model.Common{UserID: uid}, Rules: []*model.Rule{{Type: "cpu"}}}
	docker := &model.AlertRule{Common: model.Common{UserID: uid}, Rules: []*model.Rule{{Type: "docker", Docker: &model.DockerCondition{Kind: "missing"}, Ignore: map[uint64]bool{7: true}}}}
	require.NoError(t, db.Create(host).Error)
	require.NoError(t, db.Create(docker).Error)
	saved := model.DockerAlertState{RuleID: docker.ID, ServerID: 8, Name: "web", Revision: docker.UpdatedAt.UnixNano(), Active: true}
	require.NoError(t, db.Create(&saved).Error)
	original := singleton.Alerts
	defer func() { singleton.Alerts = original }()
	singleton.Alerts = []*model.AlertRule{host, docker}
	old := ruleSelection{IDs: []uint64{host.ID, docker.ID}, Revisions: map[uint64]time.Time{host.ID: host.UpdatedAt, docker.ID: docker.UpdatedAt}}
	changed, err := removeDeletedAlertRuleServers(db, []uint64{7})
	require.NoError(t, err)
	singleton.OnServersDeleted(changed, []uint64{7})
	var rows []model.AlertRule
	require.NoError(t, db.Order("id").Find(&rows).Error)
	require.ErrorIs(t, old.validate(rows), errDockerRuleConflict)
	remove := func(selection ruleSelection) error {
		body, err := json.Marshal(selection)
		require.NoError(t, err)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/batch-delete/alert-rule?docker=1", bytes.NewReader(body))
		c.Set(model.CtxKeyAuthorizedUser, &model.User{Common: model.Common{ID: uid}, Role: model.RoleAdmin})
		_, err = batchDeleteAlertRule(c)
		return err
	}
	require.ErrorIs(t, remove(old), errDockerRuleConflict)
	var count int64
	require.NoError(t, db.Model(&model.AlertRule{}).Count(&count).Error)
	require.EqualValues(t, 2, count)
	latest := singleton.CopyAlertRules()
	require.Equal(t, host.UpdatedAt.UnixNano(), latest[0].UpdatedAt.UnixNano())
	require.Empty(t, latest[1].Rules[0].Ignore)
	require.NoError(t, db.First(&saved).Error)
	require.Equal(t, latest[1].UpdatedAt.UnixNano(), saved.Revision)
	require.True(t, saved.Active)
	old.Revisions[docker.ID] = latest[1].UpdatedAt
	require.NoError(t, old.validate(rows))
	require.NoError(t, remove(ruleSelection{IDs: []uint64{docker.ID}, Revisions: map[uint64]time.Time{docker.ID: latest[1].UpdatedAt}}))
	require.NoError(t, db.Model(&model.AlertRule{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
