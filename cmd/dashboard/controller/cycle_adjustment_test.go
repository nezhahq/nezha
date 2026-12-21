package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

func TestCycleAdjustmentValidationAndPersistence(t *testing.T) {
	setupAlertRuleFanoutFixture(t)
	viewer := &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin}
	c := newAlertRuleCtxWithPAT(t, viewer, nil, nil)
	start := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	rule := &model.Rule{Type: "transfer_all_cycle", CycleStart: &start, CycleUnit: "day", CycleInterval: 1, Max: 900, CycleAdjustments: map[uint64]model.CycleAdjustment{1: {Bytes: -200}, 2: {Bytes: 0}}}
	alert := &model.AlertRule{Common: model.Common{UserID: 1}, Name: "billing", Rules: []*model.Rule{rule}}
	require.NoError(t, validateRule(c, alert))
	require.Len(t, rule.CycleAdjustments, 1)
	require.True(t, rule.CycleAdjustments[1].PeriodStart.Equal(start))
	require.NoError(t, singleton.DB.Create(alert).Error)
	var stored model.AlertRule
	require.NoError(t, singleton.DB.First(&stored, alert.ID).Error)
	require.Equal(t, int64(-200), stored.Rules[0].CycleAdjustments[1].Bytes)
	require.True(t, stored.Rules[0].CycleAdjustments[1].PeriodStart.Equal(start))
	for _, invalid := range []model.CycleAdjustment{{Bytes: model.MaxCycleAdjustmentBytes + 1}, {Bytes: -model.MaxCycleAdjustmentBytes - 1}, {Bytes: 1, PeriodStart: start.Add(time.Hour)}} {
		rule.CycleAdjustments[1] = invalid
		require.Error(t, validateRule(c, alert))
	}
	rule.CycleAdjustments[1] = model.CycleAdjustment{Bytes: 1, PeriodStart: start.Add(-time.Hour)}
	previous := singleton.Alerts
	t.Cleanup(func() { singleton.Alerts = previous })
	singleton.Alerts = []*model.AlertRule{nil, alert, &stored}
	rule.NextTransferAt = map[uint64]time.Time{1: start.Add(time.Hour)}
	rule.LastCycleStatus = map[uint64]bool{1: true}
	listed, err := listAlertRule(c)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.Nil(t, listed[0].Rules[0].NextTransferAt)
	require.Nil(t, listed[0].Rules[0].LastCycleStatus)
	require.True(t, rule.LastCycleStatus[1])
	require.Equal(t, int64(-200), listed[1].Rules[0].CycleAdjustments[1].Bytes)
	delete(listed[1].Rules[0].CycleAdjustments, 1)
	require.Len(t, stored.Rules[0].CycleAdjustments, 1)
	require.Empty(t, listed[0].Rules[0].CycleAdjustments)
	require.Len(t, rule.CycleAdjustments, 1)
	require.NoError(t, validateRule(c, alert))
	require.Empty(t, rule.CycleAdjustments)
	rule.CycleAdjustments[1] = model.CycleAdjustment{Bytes: 5}
	rule.Ignore = map[uint64]bool{1: true}
	require.NoError(t, validateRule(c, alert))
	require.Empty(t, rule.CycleAdjustments)
	rule.Ignore = nil
	rule.CycleAdjustments[99] = model.CycleAdjustment{Bytes: 5}
	require.Error(t, validateRule(c, alert))
	delete(rule.CycleAdjustments, 99)
	rule.CycleAdjustments[1] = model.CycleAdjustment{Bytes: 5}
	rule.Type = "cpu"
	rule.Duration = 6
	require.Error(t, validateRule(c, alert))
}

func TestCycleAdjustmentScopeChangesPersistOnlyCoveredServers(t *testing.T) {
	setupAlertRuleFanoutFixture(t)
	viewer := &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin}
	c := newAlertRuleCtxWithPAT(t, viewer, nil, nil)
	start := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	for _, tc := range []struct {
		name   string
		cover  uint64
		ignore map[uint64]bool
	}{
		{"exclude server", model.RuleCoverAll, map[uint64]bool{1: true, 2: false}},
		{"select only server", model.RuleCoverIgnoreAll, map[uint64]bool{1: false, 2: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := &model.Rule{
				Type: "transfer_all_cycle", CycleStart: &start, CycleUnit: "day", CycleInterval: 1, Max: 900,
				CycleAdjustments: map[uint64]model.CycleAdjustment{
					1: {Bytes: model.MaxCycleAdjustmentBytes}, 2: {Bytes: -model.MaxCycleAdjustmentBytes},
				},
			}
			alert := &model.AlertRule{Common: model.Common{UserID: 1}, Name: "billing", Rules: []*model.Rule{rule}}
			require.NoError(t, validateRule(c, alert))
			require.NoError(t, singleton.DB.Create(alert).Error)
			rule.Cover, rule.Ignore = tc.cover, tc.ignore
			require.NoError(t, validateRule(c, alert))
			require.NoError(t, singleton.DB.Save(alert).Error)
			var stored model.AlertRule
			require.NoError(t, singleton.DB.First(&stored, alert.ID).Error)
			require.Equal(t, map[uint64]model.CycleAdjustment{
				2: {Bytes: -model.MaxCycleAdjustmentBytes, PeriodStart: start},
			}, stored.Rules[0].CycleAdjustments)
			stored.Rules[0].Cover = model.RuleCoverIgnoreAll
			stored.Rules[0].Ignore = nil
			require.NoError(t, validateRule(c, &stored))
			require.Empty(t, stored.Rules[0].CycleAdjustments)
			stored.Rules[0].Cover = model.RuleCoverAll
			require.NoError(t, validateRule(c, &stored))
			require.Empty(t, stored.Rules[0].CycleAdjustments, "reselecting a server must not restore its old adjustment")
		})
	}
}

func TestExcludedCycleAdjustmentsStillRequirePermissionAndValidValues(t *testing.T) {
	setupAlertRuleFanoutFixture(t)
	viewer := &model.User{Common: model.Common{ID: 1}, Role: model.RoleAdmin}
	token := &model.APIToken{ID: 10, UserID: 1}
	token.SetServerIDs([]uint64{1})
	start := time.Now().UTC().Add(-time.Minute)
	rule := &model.Rule{
		Type: "transfer_all_cycle", CycleStart: &start, CycleUnit: "day", CycleInterval: 1,
		Cover: model.RuleCoverIgnoreAll, Ignore: map[uint64]bool{1: true},
		CycleAdjustments: map[uint64]model.CycleAdjustment{2: {Bytes: 5}},
	}
	alert := &model.AlertRule{Common: model.Common{UserID: 1}, Name: "billing", Rules: []*model.Rule{rule}}
	limited := newAlertRuleCtxWithPAT(t, viewer, token, nil)
	require.EqualError(t, validateRule(limited, alert), "permission denied")
	unlimited := newAlertRuleCtxWithPAT(t, viewer, nil, nil)
	rule.CycleAdjustments[2] = model.CycleAdjustment{Bytes: model.MaxCycleAdjustmentBytes + 1}
	require.Error(t, validateRule(unlimited, alert))
	rule.CycleAdjustments = map[uint64]model.CycleAdjustment{99: {Bytes: 5}}
	require.EqualError(t, validateRule(unlimited, alert), "permission denied")
}
