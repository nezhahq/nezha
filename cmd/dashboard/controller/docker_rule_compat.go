package controller

import (
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nezhahq/nezha/model"
)

// The opt-in selects a representation, never an authorization grant.
// Unknown clients must not feed Docker rules to the host editor.
func dockerRuleClient(c *gin.Context) bool {
	q := c.QueryArray("docker")
	return len(q) == 1 && q[0] == "1"
}

var errDockerRuleConflict = errors.New("incompatible or stale container alert, reload with a compatible dashboard")

// Keep these envelopes incompatible with the legacy PATCH form and []uint64
// delete body. A cached new editor must fail closed on an older server too.
func bindRuleEdit(c *gin.Context) (model.AlertRuleForm, time.Time, error) {
	var form model.AlertRuleForm
	if !dockerRuleClient(c) {
		err := c.ShouldBindJSON(&form)
		return form, time.Time{}, err
	}
	var edit struct {
		Revision time.Time
		Rule     model.AlertRuleForm
	}
	err := c.ShouldBindJSON(&edit)
	if err == nil && edit.Revision.IsZero() {
		err = errDockerRuleConflict
	}
	return edit.Rule, edit.Revision, err
}

func compatibleRuleEdit(stored *model.AlertRule, form model.AlertRuleForm, rev time.Time) bool {
	next := model.AlertRule{Rules: form.Rules}
	if !stored.HasDocker() {
		return rev.IsZero() && !next.HasDocker()
	}
	return next.HasDocker() && !rev.IsZero() && rev.Equal(stored.UpdatedAt)
}

type ruleSelection struct {
	IDs       []uint64
	Revisions map[uint64]time.Time
}

func (s *ruleSelection) bind(c *gin.Context) error {
	if !dockerRuleClient(c) {
		return c.ShouldBindJSON(&s.IDs)
	}
	if err := c.ShouldBindJSON(s); err != nil {
		return err
	}
	if len(s.IDs) == 0 || len(s.Revisions) != len(s.IDs) {
		return errDockerRuleConflict
	}
	return nil
}

// Check the whole selection under alertRuleWriteMu before deleting any row.
func (s ruleSelection) validate(rows []model.AlertRule) error {
	if s.Revisions != nil && len(rows) != len(s.IDs) {
		return errDockerRuleConflict
	}
	for i := range rows {
		a := &rows[i]
		if s.Revisions == nil && !a.HasDocker() {
			continue
		}
		if rev := s.Revisions[a.ID]; rev.IsZero() || !rev.Equal(a.UpdatedAt) {
			return errDockerRuleConflict
		}
	}
	return nil
}
