package wire

type AccessLevel string

const (
	AccessNone     AccessLevel = "none"
	AccessRead     AccessLevel = "read"
	AccessMaintain AccessLevel = "maintain"
)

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

type ExtractionReminder struct {
	Fingerprint string `json:"fingerprint"`
	Count       int    `json:"count"`
	Interrupted int    `json:"interrupted"`
	Archived    int    `json:"archived"`
}

type InboxWorkCounts struct {
	CapturePending      int `json:"capture_pending"`
	CaptureProcessing   int `json:"capture_processing"`
	ExtractionPending   int `json:"extraction_pending"`
	ExtractionBatches   int `json:"extraction_batches"`
	ExtractionRecords   int `json:"extraction_records"`
	ExtractionUnbatched int `json:"extraction_unbatched"`
	ExtractionUnknown   int `json:"extraction_unknown"`
}

type ExtractionSummary struct {
	BridgeKind string `json:"bridge_kind,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
}

type InboxFailure struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	LastError string `json:"last_error"`
	Attempts  int    `json:"attempts"`
	UpdatedAt string `json:"updated_at"`

	ExtractAttemptID   string `json:"extract_attempt_id,omitempty"`
	ExtractFailedPhase string `json:"extract_failed_phase,omitempty"`
	ExtractBridgeKind  string `json:"extract_bridge_kind,omitempty"`
	ExtractProvider    string `json:"extract_provider,omitempty"`
	ExtractModel       string `json:"extract_model,omitempty"`
	LastErrorAt        string `json:"last_error_at,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	Summary            string `json:"summary,omitempty"`
	NextAction         string `json:"next_action,omitempty"`
}

type InboxSummary struct {
	Work                      *InboxWorkCounts    `json:"work,omitempty"`
	Running                   bool                `json:"running"`
	Pending                   int                 `json:"pending"`
	Processing                int                 `json:"processing"`
	Succeeded                 int                 `json:"succeeded"`
	Failed                    int                 `json:"failed"`
	RecentFailures            []InboxFailure      `json:"recent_failures"`
	ExtractionUnconfirmed     int                 `json:"extraction_unconfirmed,omitempty"`
	ExtractionChecked         int                 `json:"extraction_checked,omitempty"`
	ExtractionCheckedArchived int                 `json:"extraction_checked_archived,omitempty"`
	ExtractionReminder        *ExtractionReminder `json:"extraction_reminder,omitempty"`

	FilteredCount  int                  `json:"filtered_count,omitempty"`
	RecentFiltered []CaptureFilterEvent `json:"recent_filtered,omitempty"`

	CatalogPublishPending int    `json:"catalog_publish_pending,omitempty"`
	CatalogPublishFailed  int    `json:"catalog_publish_failed,omitempty"`
	CatalogPublishError   string `json:"catalog_publish_error,omitempty"`
	CatalogPublishErrorAt string `json:"catalog_publish_error_at,omitempty"`
}

type ACLOverride struct {
	AgentID     string       `json:"agent_id"`
	Access      *AccessLevel `json:"access,omitempty"`
	Capture     *bool        `json:"capture,omitempty"`
	AutoProcess *bool        `json:"auto_process,omitempty"`
}

type AppliedACL struct {
	Status   string `json:"status"`
	Revision int64  `json:"revision"`
}

type ProjectSummary struct {
	ProjectID          string `json:"project_id"`
	Name               string `json:"name"`
	DatasetID          string `json:"dataset_id"`
	Protected          bool   `json:"protected,omitempty"`
	AutoCapture        bool   `json:"auto_capture"`
	AutoCaptureVersion int    `json:"auto_capture_version"`
	KnowledgeCount     int    `json:"knowledge_count"`
	RawDocCount        int    `json:"raw_doc_count"`
	SessionCount       int    `json:"session_count"`
	CatalogVersion     string `json:"catalog_version"`
	InboxPending       int    `json:"inbox_pending"`
	InboxProcessing    int    `json:"inbox_processing"`
	InboxFailed        int    `json:"inbox_failed"`
	LastError          string `json:"last_error"`

	AutoCaptureUpdatedAt string `json:"auto_capture_updated_at"`
	AutoCaptureReason    string `json:"auto_capture_reason"`
	AutoCaptureActor     string `json:"auto_capture_actor"`
	LastErrorAt          string `json:"last_error_at"`
	FilteredCount        int    `json:"filtered_count"`
}

type DayBucket struct {
	Day   string `json:"day"`
	Count int    `json:"count"`
}

type DiscoveredWorkspace struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	AgentID    string `json:"agent_id,omitempty"`
	AgentKind  string `json:"agent_kind,omitempty"`
	LastSource string `json:"last_source,omitempty"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
	SeenCount  int    `json:"seen_count"`
}
