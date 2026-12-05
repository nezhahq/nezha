package model

import "fmt"

// Per-connection capacities of the agent task queues. A whole dispatch wave of
// monitoring probes that cover one agent is queued at once, so the probe queue
// must hold every probe that fires in the same second.
const (
	DefaultAgentProbeQueueCapacity = 256
	MinAgentProbeQueueCapacity     = 16
	MaxAgentProbeQueueCapacity     = 4096

	DefaultAgentCommandQueueCapacity = 32
	MinAgentCommandQueueCapacity     = 4
	MaxAgentCommandQueueCapacity     = 1024
)

const (
	agentProbeQueueCapacityKey   = "agent_task_queue.probe_capacity"
	agentProbeQueueCapacityEnv   = "NZ_AGENTTASKQUEUE_PROBECAPACITY"
	agentCommandQueueCapacityKey = "agent_task_queue.command_capacity"
	agentCommandQueueCapacityEnv = "NZ_AGENTTASKQUEUE_COMMANDCAPACITY"
)

// AgentTaskQueueConf sizes the bounded queues that hold tasks waiting to be
// sent to each connected agent. 0 (or unset) selects the default; any other
// value outside the allowed range makes the dashboard refuse to start.
// Changes take effect after a restart.
type AgentTaskQueueConf struct {
	ProbeCapacity   int `koanf:"probe_capacity" json:"probe_capacity,omitempty"`
	CommandCapacity int `koanf:"command_capacity" json:"command_capacity,omitempty"`
}

// Validate rejects capacities outside their ranges, naming the setting, its
// environment variable and the allowed range.
func (c AgentTaskQueueConf) Validate() error {
	if err := validateAgentTaskQueueCapacity(c.ProbeCapacity, agentProbeQueueCapacityKey, agentProbeQueueCapacityEnv,
		MinAgentProbeQueueCapacity, MaxAgentProbeQueueCapacity, DefaultAgentProbeQueueCapacity); err != nil {
		return err
	}
	return validateAgentTaskQueueCapacity(c.CommandCapacity, agentCommandQueueCapacityKey, agentCommandQueueCapacityEnv,
		MinAgentCommandQueueCapacity, MaxAgentCommandQueueCapacity, DefaultAgentCommandQueueCapacity)
}

// Capacities returns the effective probe and command queue capacities.
func (c AgentTaskQueueConf) Capacities() (probe, command int) {
	probe, command = c.ProbeCapacity, c.CommandCapacity
	if probe == 0 {
		probe = DefaultAgentProbeQueueCapacity
	}
	if command == 0 {
		command = DefaultAgentCommandQueueCapacity
	}
	return probe, command
}

func validateAgentTaskQueueCapacity(value int, key, env string, minValue, maxValue, defaultValue int) error {
	if value == 0 || (value >= minValue && value <= maxValue) {
		return nil
	}
	return fmt.Errorf("invalid %s (env %s): %d is out of range; allowed values are %d-%d, or 0/unset for the default %d",
		key, env, value, minValue, maxValue, defaultValue)
}
