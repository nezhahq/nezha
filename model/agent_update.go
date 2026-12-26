package model

// AgentUpdateTask is the Task.Data of TaskTypeUpgradeFromDashboard. The agent
// attaches to the IOStream and the two sides exchange, one JSON frame each:
//
//	agent     ─▶ AgentUpdateRequest   what it runs, or why it refuses
//	dashboard ─▶ AgentUpdateManifest  what follows, or why nothing does
//	dashboard ─▶ archive chunks       Size bytes, only if Size is set
//	agent     ─▶ AgentUpdateResult    after the new binary is in place
//
// The agent repository declares the same types; keep them in step.
type AgentUpdateTask struct {
	StreamID string `json:"stream_id"`
}

type AgentUpdateRequest struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	// Source identifies the release host. Older clients omit it for GitHub.
	Source string `json:"source,omitempty"`
	// Repo is an owner/repository pair on that host.
	Repo  string `json:"repo,omitempty"`
	Error string `json:"error,omitempty"`
}

// AgentUpdateManifest without Size and Error means the agent is up to date.
type AgentUpdateManifest struct {
	Version string `json:"version,omitempty"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Error   string `json:"error,omitempty"`
}

type AgentUpdateResult struct {
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	Error     string `json:"error,omitempty"`
}
