package model

type DockerCondition struct {
	Kind  string `json:"kind"`
	Name  string `json:"name,omitempty"`
	Image string `json:"image,omitempty"`
	Count int    `json:"count,omitempty"`
}

func (a *AlertRule) HasDocker() bool {
	if a != nil {
		for _, r := range a.Rules {
			if r != nil && (r.Type == "docker" || r.Docker != nil) {
				return true
			}
		}
	}
	return false
}

// A dedicated notification-only rule. Do not opt this type into host metrics.
func (a *AlertRule) ValidDockerRule() bool {
	if a == nil || len(a.Rules) != 1 || a.UserID == 0 || a.NotificationGroupID == 0 || a.TriggerMode != 1 || len(a.FailTriggerTasks)+len(a.RecoverTriggerTasks) != 0 {
		return false
	}
	r := a.Rules[0]
	if r == nil || r.Type != "docker" || r.Docker == nil || r.Duration < 3 || r.Duration > MaxAlertRuleDuration || r.Min != 0 || r.Max != 0 || len(r.CycleAdjustments) != 0 || r.CycleStart != nil || r.CycleUnit != "" || r.CycleInterval != 0 {
		return false
	}
	p := r.Docker
	if len(p.Name) > 255 || len(p.Image) > 512 || p.Name != "" && !dockerName.MatchString(p.Name) || p.Image != "" && !dockerImage.MatchString(p.Image) {
		return false
	}
	if p.Kind != "restart" && p.Count != 0 {
		return false
	}
	switch p.Kind {
	case "engine":
		if p.Name != "" || p.Image != "" {
			return false
		}
	case "restart":
		if p.Count < 1 || p.Count > 16 || r.Duration > 3600 {
			return false
		}
	case "missing", "stopped", "unhealthy":
	default:
		return false
	}
	if r.Cover == RuleCoverIgnoreAll {
		for id, enabled := range r.Ignore {
			if id != 0 && enabled {
				return true
			}
		}
	}
	return r.Cover == RuleCoverAll
}

// Only a previously observed missing-rule target or an open incident survives
// a restart. Live samples, clocks and notification credentials never do.
type DockerAlertState struct {
	RuleID                   uint64 `gorm:"primaryKey;autoIncrement:false"`
	ServerID                 uint64 `gorm:"primaryKey;autoIncrement:false"`
	Name                     string `gorm:"primaryKey"`
	Revision                 int64
	Owner                    uint64
	ContainerID              string
	Active, Partial, Sending bool
	Receipts                 string
}
