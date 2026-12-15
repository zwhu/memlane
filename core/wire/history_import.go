package wire

// HistoryImportScanRequest configures a read-only local agent history scan preview.
type HistoryImportScanRequest struct {
	ProjectID         string   `json:"project_id,omitempty"`
	ProjectIDs        []string `json:"project_ids,omitempty"`
	AgentKinds        []string `json:"agent_kinds,omitempty"`
	IncludeToolTraces bool     `json:"include_tool_traces,omitempty"`
	EnrichReadPaths   bool     `json:"enrich_read_paths,omitempty"`
}

// HistoryImportAgentPreview summarizes incremental scan counts for one agent kind inside a matched project.
type HistoryImportAgentPreview struct {
	AgentKind                        string `json:"agent_kind"`
	FilesScanned                     int    `json:"files_scanned"`
	FilesUnchanged                   int    `json:"files_unchanged"`
	NewSessions                      int    `json:"new_sessions"`
	UpdatedSessions                  int    `json:"updated_sessions"`
	NewQACount                       int    `json:"new_qa_count"`
	NewTraceCount                    int    `json:"new_trace_count,omitempty"`
	DedupSkippedCount                int    `json:"dedup_skipped_count,omitempty"`
	FilteredCount                    int    `json:"filtered_count,omitempty"`
	EnrichableSessions               int    `json:"enrichable_sessions,omitempty"`
	EnrichableTurnCount              int    `json:"enrichable_turn_count,omitempty"`
	LegacyWatermarksWithoutReadPaths int    `json:"legacy_watermarks_without_read_paths,omitempty"`
}

// HistoryImportProjectPreview summarizes incremental scan counts for one active non-protected project.
type HistoryImportProjectPreview struct {
	ProjectID                        string                      `json:"project_id"`
	ProjectName                      string                      `json:"project_name"`
	DatasetID                        string                      `json:"dataset_id"`
	FilesScanned                     int                         `json:"files_scanned"`
	FilesUnchanged                   int                         `json:"files_unchanged"`
	NewSessions                      int                         `json:"new_sessions"`
	UpdatedSessions                  int                         `json:"updated_sessions"`
	NewQACount                       int                         `json:"new_qa_count"`
	NewTraceCount                    int                         `json:"new_trace_count,omitempty"`
	DedupSkippedCount                int                         `json:"dedup_skipped_count,omitempty"`
	FilteredCount                    int                         `json:"filtered_count,omitempty"`
	EnrichableSessions               int                         `json:"enrichable_sessions,omitempty"`
	EnrichableTurnCount              int                         `json:"enrichable_turn_count,omitempty"`
	LegacyWatermarksWithoutReadPaths int                         `json:"legacy_watermarks_without_read_paths,omitempty"`
	Agents                           []HistoryImportAgentPreview `json:"agents,omitempty"`
}

// HistoryUnmatchedWorkspace summarizes local agent sessions belonging to an unlinked workspace directory.
type HistoryUnmatchedWorkspace struct {
	Path         string   `json:"path"`
	Name         string   `json:"name,omitempty"`
	AgentKinds   []string `json:"agent_kinds"`
	SessionCount int      `json:"session_count"`
	ExistsOnDisk bool     `json:"exists_on_disk,omitempty"`
}

// HistoryImportScanResponse reports the read-only preview of local historical conversations.
type HistoryImportScanResponse struct {
	SupportedAgentKinds              []string                      `json:"supported_agent_kinds"`
	ProjectID                        string                        `json:"project_id,omitempty"`
	FilesScanned                     int                           `json:"files_scanned"`
	FilesUnchanged                   int                           `json:"files_unchanged"`
	NewSessions                      int                           `json:"new_sessions"`
	UpdatedSessions                  int                           `json:"updated_sessions"`
	NewQACount                       int                           `json:"new_qa_count"`
	NewTraceCount                    int                           `json:"new_trace_count,omitempty"`
	EnrichableSessions               int                           `json:"enrichable_sessions,omitempty"`
	EnrichableTurnCount              int                           `json:"enrichable_turn_count,omitempty"`
	LegacyWatermarksWithoutReadPaths int                           `json:"legacy_watermarks_without_read_paths,omitempty"`
	MatchedProjects                  []HistoryImportProjectPreview `json:"matched_projects"`
	UnmatchedWorkspaces              []HistoryUnmatchedWorkspace   `json:"unmatched_workspaces"`
}

// HistoryImportRunRequest configures an archive-only historical conversation import run.
type HistoryImportRunRequest struct {
	ProjectID          string   `json:"project_id,omitempty"`
	ProjectIDs         []string `json:"project_ids,omitempty"`
	AgentKinds         []string `json:"agent_kinds,omitempty"`
	IncludeToolTraces  bool     `json:"include_tool_traces,omitempty"`
	EnrichReadPaths    bool     `json:"enrich_read_paths,omitempty"`
	DiscoverWorkspaces bool     `json:"discover_workspaces,omitempty"`
	Async              bool     `json:"async,omitempty"`
	Trigger            string   `json:"trigger,omitempty"`
}

// HistoryImportSourceError summarizes sanitized per-agent source failures in an import run.
type HistoryImportSourceError struct {
	AgentKind string `json:"agent_kind,omitempty"`
	ErrorCode string `json:"error_code"`
	Count     int    `json:"count"`
}

// HistoryImportRunSummary mirrors a persisted or in-flight historical import run receipt.
type HistoryImportRunSummary struct {
	RunID                   string                       `json:"run_id"`
	ScopeID                 string                       `json:"scope_id,omitempty"`
	ProjectID               string                       `json:"project_id,omitempty"`
	Trigger                 string                       `json:"trigger,omitempty"`
	RequestedProjectID      string                       `json:"requested_project_id,omitempty"`
	RequestedProjectIDs     []string                     `json:"requested_project_ids,omitempty"`
	RequestedAgentKinds     []string                     `json:"requested_agent_kinds,omitempty"`
	IncludeToolTraces       bool                         `json:"include_tool_traces,omitempty"`
	EnrichReadPaths         bool                         `json:"enrich_read_paths,omitempty"`
	DiscoverWorkspaces      bool                         `json:"discover_workspaces,omitempty"`
	Status                  string                       `json:"status"`
	Phase                   string                       `json:"phase,omitempty"`
	ErrorCode               string                       `json:"error_code,omitempty"`
	AttemptCount            int                          `json:"attempt_count"`
	StartedAt               string                       `json:"started_at,omitempty"`
	FinishedAt              string                       `json:"finished_at,omitempty"`
	FilesScanned            int                          `json:"files_scanned"`
	FilesUnchanged          int                          `json:"files_unchanged"`
	SessionsTouched         int                          `json:"sessions_touched"`
	ImportedQACount         int                          `json:"imported_qa_count"`
	ImportedTraceCount      int                          `json:"imported_trace_count"`
	EnrichedSessions        int                          `json:"enriched_sessions,omitempty"`
	EnrichedTurnCount       int                          `json:"enriched_turn_count,omitempty"`
	DedupSkippedCount       int                          `json:"dedup_skipped_count"`
	FilteredCount           int                          `json:"filtered_count"`
	MalformedCount          int                          `json:"malformed_count"`
	UnmatchedWorkspaceCount int                          `json:"unmatched_workspace_count"`
	DiscoveredRecordedCount int                          `json:"discovered_recorded_count"`
	FailedSourceCount       int                          `json:"failed_source_count"`
	TouchedProjectIDs       []string                     `json:"touched_project_ids,omitempty"`
	TouchedDatasetIDs       []string                     `json:"touched_dataset_ids,omitempty"`
	Projects                []HistoryImportProjectResult `json:"projects,omitempty"`
	SourceErrors            []HistoryImportSourceError   `json:"source_errors,omitempty"`
	UpdatedAt               string                       `json:"updated_at,omitempty"`
}

// HistoryImportProjectResult summarizes archive-only historical records imported into one project.
type HistoryImportProjectResult struct {
	ProjectID          string `json:"project_id"`
	ProjectName        string `json:"project_name"`
	DatasetID          string `json:"dataset_id"`
	FilesScanned       int    `json:"files_scanned"`
	FilesUnchanged     int    `json:"files_unchanged"`
	SessionsTouched    int    `json:"sessions_touched"`
	ImportedQACount    int    `json:"imported_qa_count"`
	ImportedTraceCount int    `json:"imported_trace_count"`
	EnrichedSessions   int    `json:"enriched_sessions,omitempty"`
	EnrichedTurnCount  int    `json:"enriched_turn_count,omitempty"`
	DedupSkippedCount  int    `json:"dedup_skipped_count"`
	FilteredCount      int    `json:"filtered_count"`
}

// HistoryImportRunResponse returns the accepted or completed batch run receipt and per-project totals.
type HistoryImportRunResponse struct {
	Accepted            bool                         `json:"accepted,omitempty"`
	Run                 HistoryImportRunSummary      `json:"run"`
	Projects            []HistoryImportProjectResult `json:"projects"`
	UnmatchedWorkspaces []HistoryUnmatchedWorkspace  `json:"unmatched_workspaces"`
}

// HistoryImportWatermarkSummary aggregates stored source watermarks per dataset and agent kind.
type HistoryImportWatermarkSummary struct {
	DatasetID          string `json:"dataset_id"`
	ProjectID          string `json:"project_id,omitempty"`
	AgentKind          string `json:"agent_kind"`
	SourceCount        int    `json:"source_count"`
	ImportedQACount    int    `json:"imported_qa_count"`
	ImportedTraceCount int    `json:"imported_trace_count"`
	LastUpdatedAt      string `json:"last_updated_at,omitempty"`
}

// HistoryImportStatusResponse reports in-flight and historical import run status.
type HistoryImportStatusResponse struct {
	Running             bool                            `json:"running"`
	ProjectID           string                          `json:"project_id,omitempty"`
	SupportedAgentKinds []string                        `json:"supported_agent_kinds"`
	ActiveRun           *HistoryImportRunSummary        `json:"active_run,omitempty"`
	LatestRuns          []HistoryImportRunSummary       `json:"latest_runs"`
	WatermarkCount      int                             `json:"watermark_count"`
	Watermarks          []HistoryImportWatermarkSummary `json:"watermarks,omitempty"`
}
