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
func (a *AlertRule) DockerTarget() uint64 {
	if a == nil || len(a.Rules) != 1 || a.UserID == 0 || a.NotificationGroupID == 0 || a.TriggerMode != 1 || len(a.FailTriggerTasks)+len(a.RecoverTriggerTasks) != 0 {
		return 0
	}
	r := a.Rules[0]
	if r == nil || r.Type != "docker" || r.Docker == nil || r.Cover != RuleCoverIgnoreAll || len(r.Ignore) != 1 || r.Duration < 3 || r.Duration > MaxAlertRuleDuration || r.Min != 0 || r.Max != 0 || len(r.CycleAdjustments) != 0 || r.CycleStart != nil || r.CycleUnit != "" || r.CycleInterval != 0 {
		return 0
	}
	p := r.Docker
	if len(p.Name) > 255 || len(p.Image) > 512 || p.Name != "" && !dockerName.MatchString(p.Name) || p.Image != "" && !dockerImage.MatchString(p.Image) {
		return 0
	}
	if p.Kind != "restart" && p.Count != 0 {
		return 0
	}
	switch p.Kind {
	case "engine":
		if p.Name != "" || p.Image != "" {
			return 0
		}
	case "restart":
		if p.Count < 1 || p.Count > 16 || r.Duration > 3600 {
			return 0
		}
	case "missing", "stopped", "unhealthy":
	default:
		return 0
	}
	for id, on := range r.Ignore {
		if on {
			return id
		}
	}
	return 0
}
