package wire

type ConnectionCapability struct {
	Available bool   `json:"available"`
	Verified  bool   `json:"verified"`
	Condition string `json:"condition"`
}

type AgentHookError struct {
	At          float64  `json:"at"`
	Script      string   `json:"script"`
	ErrorType   string   `json:"error_type"`
	Reason      string   `json:"reason"`
	PayloadKeys []string `json:"payload_keys,omitempty"`
}

type AgentConnection struct {
	NeedsHookRepair            bool                            `json:"needs_hook_repair,omitempty"`
	NeedsHookTrust             bool                            `json:"needs_hook_trust,omitempty"`
	UntrustedHookCount         int                             `json:"untrusted_hook_count,omitempty"`
	ModifiedHookCount          int                             `json:"modified_hook_count,omitempty"`
	DisabledHookCount          int                             `json:"disabled_hook_count,omitempty"`
	UntrustedHookEvents        []string                        `json:"untrusted_hook_events,omitempty"`
	RepairReason               string                          `json:"repair_reason,omitempty"`
	RepairSummary              string                          `json:"repair_summary,omitempty"`
	HostVersion                string                          `json:"host_version,omitempty"`
	Capture                    *AgentCaptureState              `json:"capture,omitempty"`
	LastHookError              *AgentHookError                 `json:"last_hook_error,omitempty"`
	ID                         string                          `json:"instance_id"`
	Kind                       string                          `json:"kind"`
	Status                     string                          `json:"status"`
	Detected                   bool                            `json:"detected"`
	AgentRegistered            bool                            `json:"agent_registered"`
	NewSessions                int                             `json:"new_sessions"`
	ErrorCode                  string                          `json:"error_code"`
	Capabilities               map[string]ConnectionCapability `json:"capabilities"`
	Profile                    string                          `json:"profile"`
	EnvironmentIssue           string                          `json:"environment_issue"`
	Environments               []AgentEnvironment              `json:"environments"`
	ReceiptOverdue             bool                            `json:"receipt_overdue"`
	LastReceiptAt              float64                         `json:"last_receipt_at"`
	PluginVersion              string                          `json:"plugin_version"`
	EnvironmentVerified        bool                            `json:"environment_verified"`
	AwaitingPostUpgradeReceipt bool                            `json:"awaiting_post_upgrade_receipt,omitempty"`
}

type AgentCaptureState struct {
	ProjectID   string  `json:"project_id"`
	State       string  `json:"state"`
	Permission  string  `json:"permission"`
	ReviewSHA   string  `json:"review_sha"`
	Reason      string  `json:"reason"`
	LastSavedAt float64 `json:"last_saved_at"`
	CheckedAt   float64 `json:"checked_at"`
	SavedCount  int     `json:"saved_count,omitempty"`
}

type AgentEnvironment struct {
	Profile      string `json:"profile"`
	Source       string `json:"source"`
	Exists       bool   `json:"exists"`
	Verification bool   `json:"verification"`
}

type ConnectionsDirectory struct {
	Revision    int64             `json:"revision"`
	Connections []AgentConnection `json:"connections"`
}

type MonitoredProcess struct {
	PID          int      `json:"pid"`
	Alive        *bool    `json:"alive"`
	RSSBytes     *int64   `json:"rss_bytes"`
	CPUPercent   *float64 `json:"cpu_percent"`
	ChildCount   int      `json:"child_count,omitempty"`
	SelfRSSBytes *int64   `json:"self_rss_bytes,omitempty"`
}

type DiskMonitorState struct {
	FreeBytes        int64 `json:"free_bytes"`
	MinimumFreeBytes int64 `json:"minimum_free_bytes"`
	StopFreeBytes    int64 `json:"stop_free_bytes"`
	Low              bool  `json:"low"`
}

type MonitorHookError struct {
	InstanceID string  `json:"instance_id"`
	Kind       string  `json:"kind"`
	At         float64 `json:"at"`
	Script     string  `json:"script"`
	ErrorType  string  `json:"error_type"`
	Reason     string  `json:"reason"`
}

type MonitorRecallQueryStats struct {
	StartedAt    string   `json:"started_at,omitempty"`
	TotalQueries int      `json:"total_queries"`
	HitQueries   int      `json:"hit_queries"`
	EmptyQueries int      `json:"empty_queries"`
	TotalHits    int      `json:"total_hits"`
	HitRate      *float64 `json:"hit_rate,omitempty"`
}

type MonitorProjectQueueSummary struct {
	ProjectID      string `json:"project_id"`
	DatasetID      string `json:"dataset_id"`
	Pending        int    `json:"pending"`
	Processing     int    `json:"processing"`
	Failed         int    `json:"failed"`
	PublishPending int    `json:"publish_pending"`
	PublishFailed  int    `json:"publish_failed"`
}

type MonitorBusinessSummary struct {
	FilteredCount             int                          `json:"filtered_count,omitempty"`
	RecentFiltered            []CaptureFilterEvent         `json:"recent_filtered,omitempty"`
	ProjectsCount             int                          `json:"projects_count"`
	TodayDay                  string                       `json:"today_day,omitempty"`
	TodayKnowledgeCount       *int                         `json:"today_knowledge_count,omitempty"`
	ProjectQueues             []MonitorProjectQueueSummary `json:"project_queues,omitempty"`
	GenerationMode            string                       `json:"generation_mode"`
	GenerationReceiptVerified *bool                        `json:"generation_receipt_verified"`
	RecentProcessingMs        *float64                     `json:"recent_processing_ms"`
	HookErrorsCount           int                          `json:"hook_errors_count"`
	HookErrors                []MonitorHookError           `json:"hook_errors,omitempty"`
	BacklogFilesCount         int                          `json:"backlog_files_count,omitempty"`
	LargestGraphDBBytes       int64                        `json:"largest_graph_db_bytes,omitempty"`
	RecallQueries             *MonitorRecallQueryStats     `json:"recall_queries,omitempty"`
}

type MonitorInboxSummary struct {
	Work             *InboxWorkCounts `json:"work,omitempty"`
	Pending          int              `json:"pending"`
	Processing       int              `json:"processing"`
	Failed           int              `json:"failed"`
	ExtractionPaused bool             `json:"extraction_paused"`
	PauseReason      string           `json:"pause_reason,omitempty"`
}

type ServiceMonitorSnapshot struct {
	GatewayOK           *bool                       `json:"gateway_ok,omitempty"`
	EngineOK            *bool                       `json:"engine_ok,omitempty"`
	EnginePhase         string                      `json:"engine_phase,omitempty"`
	StartupError        string                      `json:"startup_error,omitempty"`
	Inbox               *MonitorInboxSummary        `json:"inbox,omitempty"`
	CheckedAtISO        string                      `json:"checked_at_iso,omitempty"`
	LastOKAtISO         string                      `json:"last_ok_at_iso,omitempty"`
	LastErrorAt         string                      `json:"last_error_at,omitempty"`
	StatusSummary       string                      `json:"status_summary,omitempty"`
	NextAction          string                      `json:"next_action,omitempty"`
	State               string                      `json:"state"`
	CheckedAt           float64                     `json:"checked_at"`
	LastOKAt            float64                     `json:"last_ok_at"`
	LatencyMs           *float64                    `json:"latency_ms"`
	ConsecutiveFailures int                         `json:"consecutive_failures"`
	LastError           string                      `json:"last_error"`
	ServiceURL          string                      `json:"service_url"`
	OwnerPID            int                         `json:"owner_pid"`
	OwnerPhase          string                      `json:"owner_phase,omitempty"`
	Processes           map[string]MonitoredProcess `json:"processes"`
	Disk                *DiskMonitorState           `json:"disk"`
	Summary             *MonitorBusinessSummary     `json:"summary"`
	LogTail             []string                    `json:"log_tail"`
}

func (s *ServiceMonitorSnapshot) GatewayHealthy() bool {
	return s != nil && s.GatewayOK != nil && *s.GatewayOK
}

type ConnectionActionResult struct {
	Revision        int64           `json:"revision"`
	Action          string          `json:"action,omitempty"`
	Applied         bool            `json:"applied,omitempty"`
	Repaired        bool            `json:"repaired,omitempty"`
	NeedsHookRepair bool            `json:"needs_hook_repair,omitempty"`
	BackupPath      string          `json:"backup_path,omitempty"`
	Connection      AgentConnection `json:"connection"`
}

type BlockerDetail struct {
	Code   string `json:"code"`
	Status int    `json:"status,omitempty"`
	Phase  string `json:"phase,omitempty"`
}

type ConnectionPreview struct {
	Revision             int64           `json:"revision"`
	OK                   bool            `json:"ok,omitempty"`
	InstanceID           string          `json:"instance_id,omitempty"`
	Kind                 string          `json:"kind,omitempty"`
	Status               string          `json:"status,omitempty"`
	Target               string          `json:"target,omitempty"`
	Files                []string        `json:"files,omitempty"`
	SkillPath            string          `json:"skill_path,omitempty"`
	DisabledPlugins      []string        `json:"disabled_plugins,omitempty"`
	EnabledPlugin        string          `json:"enabled_plugin,omitempty"`
	Summary              string          `json:"summary,omitempty"`
	DiffSummary          string          `json:"diff_summary,omitempty"`
	Blockers             []string        `json:"blockers,omitempty"`
	BlockerDetails       []BlockerDetail `json:"blocker_details,omitempty"`
	PreserveOtherPlugins *bool           `json:"preserve_other_plugins,omitempty"`
	RequiresReload       *bool           `json:"requires_reload,omitempty"`
	RequiresHostTrust    *bool           `json:"requires_host_trust,omitempty"`
	NeedsHookRepair      bool            `json:"needs_hook_repair,omitempty"`
	RepairReason         string          `json:"repair_reason,omitempty"`
	RepairSummary        string          `json:"repair_summary,omitempty"`
	BackupPlan           string          `json:"backup_plan,omitempty"`
}
