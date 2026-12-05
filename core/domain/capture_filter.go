package domain

const captureFilterRetention = 200

type CaptureFilterEvent struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	AgentID    string `json:"agent_id"`
	HostKind   string `json:"host_kind"`
	SessionID  string `json:"session_id"`
	ToolName   string `json:"tool_name"`
	Rule       string `json:"rule"`
	Category   string `json:"category"`
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	NextAction string `json:"next_action"`
	OccurredAt string `json:"occurred_at"`
}
