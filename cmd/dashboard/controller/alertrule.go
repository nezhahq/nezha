package controller

import (
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

// List Alert rules
// @Summary List Alert rules
// @Security BearerAuth
// @Schemes
// @Description List Alert rules
// @Tags auth required
// @Param id query uint false "Resource ID"
// @Produce json
// @Success 200 {object} model.CommonResponse[[]model.AlertRule]
// @Router /alert-rule [get]
func listAlertRule(c *gin.Context) ([]*model.AlertRule, error) {
	c.Header("Cache-Control", "private, no-store")
	showDocker := dockerRuleClient(c) && dockerAlertAdmin(c)
	rows := singleton.CopyAlertRules()
	return slices.DeleteFunc(rows, func(a *model.AlertRule) bool { return a.HasDocker() && !showDocker }), nil
}

// alertRuleWriteMu serializes alert rule writes with server deletion cleanup.
var alertRuleWriteMu sync.Mutex

// Add Alert Rule
// @Summary Add Alert Rule
// @Security BearerAuth
// @Schemes
// @Description Add Alert Rule
// @Tags auth required
// @Accept json
// @param request body model.AlertRuleForm true "AlertRuleForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[uint64]
// @Router /alert-rule [post]
func createAlertRule(c *gin.Context) (uint64, error) {
	alertRuleWriteMu.Lock()
	defer alertRuleWriteMu.Unlock()
	var arf model.AlertRuleForm
	var r model.AlertRule

	if err := c.ShouldBindJSON(&arf); err != nil {
		return 0, err
	}

	uid := getUid(c)

	r.UserID = uid
	r.Name = arf.Name
	r.Rules = arf.Rules
	r.FailTriggerTasks = arf.FailTriggerTasks
	r.RecoverTriggerTasks = arf.RecoverTriggerTasks
	r.NotificationGroupID = arf.NotificationGroupID
	enable := arf.Enable
	r.TriggerMode = arf.TriggerMode
	r.Enable = &enable

	// Before normalization, which drops unknown task IDs and so let them
	// through while another user's were refused.
	if err := checkTriggerTaskReferences(c, nil, r.FailTriggerTasks, r.RecoverTriggerTasks); err != nil {
		return 0, err
	}
	if err := validateRule(c, &r); err != nil {
		return 0, err
	}

	if err := singleton.DB.Create(&r).Error; err != nil {
		return 0, newGormError("%v", err)
	}

	singleton.OnRefreshOrAddAlert(&r)
	return r.ID, nil
}

// Update Alert Rule
// @Summary Update Alert Rule
// @Security BearerAuth
// @Schemes
// @Description Update Alert Rule
// @Tags auth required
// @Accept json
// @param id path uint true "Alert ID"
// @param request body model.AlertRuleForm true "AlertRuleForm"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /alert-rule/{id} [patch]
func updateAlertRule(c *gin.Context) (any, error) {
	alertRuleWriteMu.Lock()
	defer alertRuleWriteMu.Unlock()
	idStr := c.Param("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, err
	}

	arf, rev, err := bindRuleEdit(c)
	if err != nil {
		return 0, err
	}

	var r model.AlertRule
	if err := singleton.DB.First(&r, id).Error; err != nil {
		return nil, missingResourceError(c, singleton.Localizer.ErrorT("alert id %d does not exist", id))
	}

	if !r.HasPermission(c) || r.HasDocker() && !dockerAlertAdmin(c) {
		return nil, singleton.Localizer.ErrorT("permission denied")
	}
	if !compatibleRuleEdit(&r, arf, rev) {
		return nil, errDockerRuleConflict
	}
	// Trigger tasks deleted since they were stored stay accepted.
	storedTriggerTasks := slices.Concat(r.FailTriggerTasks, r.RecoverTriggerTasks)

	r.Name = arf.Name
	r.Rules = arf.Rules
	r.FailTriggerTasks = arf.FailTriggerTasks
	r.RecoverTriggerTasks = arf.RecoverTriggerTasks
	r.NotificationGroupID = arf.NotificationGroupID
	enable := arf.Enable
	r.TriggerMode = arf.TriggerMode
	r.Enable = &enable

	// Before normalization, which drops unknown task IDs and so let them
	// through while another user's were refused.
	if err := checkTriggerTaskReferences(c, storedTriggerTasks, r.FailTriggerTasks, r.RecoverTriggerTasks); err != nil {
		return 0, err
	}
	if err := validateRule(c, &r); err != nil {
		return 0, err
	}

	if err := singleton.DB.Save(&r).Error; err != nil {
		return 0, newGormError("%v", err)
	}

	singleton.OnRefreshOrAddAlert(&r)
	return r.ID, nil
}

// Batch delete Alert rules
// @Summary Batch delete Alert rules
// @Security BearerAuth
// @Schemes
// @Description Batch delete Alert rules
// @Tags auth required
// @Accept json
// @param request body []uint64 true "id list"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /batch-delete/alert-rule [post]
func batchDeleteAlertRule(c *gin.Context) (any, error) {
	alertRuleWriteMu.Lock()
	defer alertRuleWriteMu.Unlock()
	var selection ruleSelection
	if err := selection.bind(c); err != nil {
		return nil, err
	}

	ar := selection.IDs
	var ars []model.AlertRule
	if err := singleton.DB.Where("id in (?)", ar).Find(&ars).Error; err != nil {
		return nil, err
	}

	for _, a := range ars {
		if !a.HasPermission(c) || a.HasDocker() && !dockerAlertAdmin(c) {
			return nil, singleton.Localizer.ErrorT("permission denied")
		}
	}

	if err := selection.validate(ars); err != nil {
		return nil, err
	}
	// Only the caller's rows: see deletableRowIDs.
	var deleted []uint64
	err := singleton.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if deleted, err = deletableRowIDs(tx, c, &model.AlertRule{}, ar); err != nil || len(deleted) == 0 {
			return err
		}
		return tx.Unscoped().Delete(&model.AlertRule{}, "id in (?)", deleted).Error
	})
	if err != nil {
		return nil, batchDeleteError(err)
	}

	singleton.OnDeleteAlert(deleted)
	return nil, nil
}

func validateRule(c *gin.Context, r *model.AlertRule) error {
	docker := r.HasDocker()
	if !r.HasPermission(c) || docker && (!dockerAlertAdmin(c) || r.DockerTarget() == 0) {
		return singleton.Localizer.ErrorT("permission denied")
	}
	// 规范化必须先于 trigger task 权限校验（GHSA-8fgr-wx8p-v6q7）。
	if err := normalizeAlertRuleReferences(c, r); err != nil {
		return err
	}
	if docker {
		if r.DockerTarget() == 0 {
			return singleton.Localizer.ErrorT("permission denied")
		}
		return assertOwnsNotificationGroup(c, r.NotificationGroupID)
	}
	if len(r.Rules) > 0 {
		for _, rule := range r.Rules {
			if rule == nil {
				return singleton.Localizer.ErrorT("rule is not set")
			}
			if !rule.IsSupportedType() {
				return singleton.Localizer.ErrorT("unsupported rule type")
			}
			if !rule.HasSafeThresholds() {
				return singleton.Localizer.ErrorT("invalid rule thresholds")
			}
			switch rule.Cover {
			case model.RuleCoverAll, model.RuleCoverIgnoreAll:
			default:
				return singleton.Localizer.ErrorT("permission denied")
			}

			if !rule.IsTransferDurationRule() {
				if len(rule.CycleAdjustments) > 0 {
					return singleton.Localizer.ErrorT("unsupported rule type")
				}
				if rule.Duration < 3 {
					return singleton.Localizer.ErrorT("duration need to be at least 3")
				}
				if rule.Duration > model.MaxAlertRuleDuration {
					return singleton.Localizer.ErrorT("duration is too large")
				}
			} else {
				if rule.CycleStart != nil && rule.CycleStart.Year() < 2000 {
					return singleton.Localizer.ErrorT("cycle_start must be in year 2000 or later")
				}
				if !rule.HasSafeCycleUnit() {
					return singleton.Localizer.ErrorT("invalid cycle unit")
				}
				if rule.CycleInterval < 1 {
					return singleton.Localizer.ErrorT("cycle_interval need to be at least 1")
				}
				if rule.CycleInterval > model.MaxAlertRuleCycleInterval {
					return singleton.Localizer.ErrorT("cycle_interval is too large")
				}
				if rule.CycleStart == nil {
					return singleton.Localizer.ErrorT("cycle_start is not set")
				}
				if rule.CycleStart.After(time.Now()) {
					return singleton.Localizer.ErrorT("cycle_start is a future value")
				}
				if err := validateCycleAdjustments(c, r.GetUserID(), rule); err != nil {
					return err
				}
			}
		}
	} else {
		return singleton.Localizer.ErrorT("need to configure at least a single rule")
	}
	// 受限 PAT 的 CoverAll 必须固化为写入时可达的服务器（GHSA-53gj-x4j5-53vc）。
	pinAlertRuleCoverAllForLimitedPAT(c, r)

	if !singleton.CronShared.CheckPermission(c, slices.Values(r.FailTriggerTasks)) {
		return singleton.Localizer.ErrorT("permission denied")
	}
	if !singleton.CronShared.CheckPermission(c, slices.Values(r.RecoverTriggerTasks)) {
		return singleton.Localizer.ErrorT("permission denied")
	}
	if err := enforcePATTriggerTaskScope(c, r.FailTriggerTasks, r.RecoverTriggerTasks); err != nil {
		return err
	}

	if err := assertOwnsNotificationGroup(c, r.NotificationGroupID); err != nil {
		return err
	}

	return nil
}

func validateCycleAdjustments(c *gin.Context, owner uint64, rule *model.Rule) error {
	if len(rule.CycleAdjustments) == 0 {
		return nil
	}
	start := rule.GetTransferDurationStart()
	for id, adjustment := range rule.CycleAdjustments {
		if adjustment.Bytes == 0 || (!adjustment.PeriodStart.IsZero() && adjustment.PeriodStart.Before(start)) {
			delete(rule.CycleAdjustments, id)
			continue
		}
		if adjustment.Bytes < -model.MaxCycleAdjustmentBytes || adjustment.Bytes > model.MaxCycleAdjustmentBytes || adjustment.PeriodStart.After(start) {
			return singleton.Localizer.ErrorT("invalid rule thresholds")
		}
		server, ok := singleton.ServerShared.Get(id)
		if !ok || server == nil || !server.HasPermission(c) ||
			(server.GetUserID() != owner && (model.OwnerIsAdminLookup == nil || !model.OwnerIsAdminLookup(owner))) {
			return singleton.Localizer.ErrorT("permission denied")
		}
		if rule.Ignore[id] != (rule.Cover == model.RuleCoverIgnoreAll) {
			delete(rule.CycleAdjustments, id)
			continue
		}
		adjustment.PeriodStart = start
		rule.CycleAdjustments[id] = adjustment
	}
	return nil
}
