package api

import (
	"encoding/json"

	"github.com/zwhu/memlane/core/wire"
)

type (
	AccessLevel         = wire.AccessLevel
	CaptureFilterEvent  = wire.CaptureFilterEvent
	ExtractionReminder  = wire.ExtractionReminder
	InboxWorkCounts     = wire.InboxWorkCounts
	InboxSummary        = wire.InboxSummary
	InboxFailure        = wire.InboxFailure
	ProjectSummary      = wire.ProjectSummary
	ACLOverride         = wire.ACLOverride
	AppliedACL          = wire.AppliedACL
	DayBucket           = wire.DayBucket
	DiscoveredWorkspace = wire.DiscoveredWorkspace
)

const (
	AccessNone     = wire.AccessNone
	AccessRead     = wire.AccessRead
	AccessMaintain = wire.AccessMaintain
)

type EngineCapabilities struct {
	LanguageEgress bool     `json:"language_egress"`
	ModelHandoff   bool     `json:"model_handoff"`
	SessionContext bool     `json:"session_context,omitempty"`
	CodeSearch     bool     `json:"code_search,omitempty"`
	FileSync       bool     `json:"file_sync,omitempty"`
	SearchModes    []string `json:"search_modes,omitempty"`
}

type EngineHealth struct {
	OK           bool               `json:"ok"`
	Engine       string             `json:"engine"`
	Version      string             `json:"version"`
	Mode         string             `json:"mode"`
	ModelDigest  string             `json:"model_digest"`
	StorePath    string             `json:"store_path"`
	VectorMode   string             `json:"vector_mode,omitempty"`
	Capabilities EngineCapabilities `json:"capabilities"`
	Error        string             `json:"error,omitempty"`
}

type HealthResponse struct {
	OK            bool         `json:"ok"`
	Status        string       `json:"status"`
	UptimeSeconds int64        `json:"uptime_seconds"`
	EngineOK      bool         `json:"engine_ok"`
	SetupRequired bool         `json:"setup_required,omitempty"`
	EngineError   string       `json:"engine_error,omitempty"`
	Inbox         InboxSummary `json:"inbox"`
}

type CapabilitiesResponse struct {
	APIVersions     []string           `json:"api_versions"`
	ReadingContract string             `json:"reading_contract"`
	Capabilities    EngineCapabilities `json:"capabilities"`
	Features        map[string]bool    `json:"features"`
}

type RuntimeMonitorResponse struct {
	Daemon map[string]json.RawMessage `json:"daemon"`
	Engine EngineHealth               `json:"engine"`
	Inbox  InboxSummary               `json:"inbox"`

	CheckedAtISO  string `json:"checked_at_iso"`
	LastOKAtISO   string `json:"last_ok_at_iso"`
	LastErrorAt   string `json:"last_error_at"`
	StatusSummary string `json:"status_summary"`
	NextAction    string `json:"next_action"`
	Summary       struct {
		FilteredCount  int                  `json:"filtered_count,omitempty"`
		RecentFiltered []CaptureFilterEvent `json:"recent_filtered,omitempty"`
	} `json:"summary"`
}

type ProjectView struct {
	ProjectSummary
	ID              string                 `json:"id"`
	DatasetName     string                 `json:"dataset_name"`
	CodeDatasetID   string                 `json:"code_dataset_id"`
	CodeEnabled     bool                   `json:"code_enabled"`
	Status          string                 `json:"status"`
	Aliases         []string               `json:"aliases"`
	Overrides       map[string]ACLOverride `json:"overrides"`
	Inbox           InboxSummary           `json:"inbox"`
	DesiredRevision int64                  `json:"desired_revision"`
	Applied         map[string]AppliedACL  `json:"applied"`

	RecentFiltered []CaptureFilterEvent `json:"recent_filtered,omitempty"`
}

type CreateProjectRequest struct {
	ID            string                 `json:"id,omitempty"`
	ProjectID     string                 `json:"project_id,omitempty"`
	Name          string                 `json:"name,omitempty"`
	DatasetID     string                 `json:"dataset_id,omitempty"`
	DatasetName   string                 `json:"dataset_name,omitempty"`
	AutoCapture   *bool                  `json:"auto_capture,omitempty"`
	Aliases       []string               `json:"aliases,omitempty"`
	Workspace     string                 `json:"workspace,omitempty"`
	AgentAccess   map[string]AccessLevel `json:"agent_access,omitempty"`
	Status        *string                `json:"status,omitempty"`
	CodeEnabled   *bool                  `json:"code_enabled,omitempty"`
	CodeDatasetID *string                `json:"code_dataset_id,omitempty"`
}

func (r CreateProjectRequest) MarshalJSON() ([]byte, error) {
	type request CreateProjectRequest
	// A pointer preserves an explicit empty map on the wire.
	wire := struct {
		request
		AgentAccess *map[string]AccessLevel `json:"agent_access,omitempty"`
	}{request: request(r)}
	if r.AgentAccess != nil {
		wire.AgentAccess = &r.AgentAccess
	}
	return json.Marshal(wire)
}

type ProjectPolicy struct {
	Access      AccessLevel `json:"access"`
	Capture     bool        `json:"capture"`
	AutoProcess bool        `json:"auto_process"`
}
type ListProjectsResponse struct {
	Projects []ProjectView `json:"projects"`
	Agents   []AgentView   `json:"agents"`
	Common   *ProjectView  `json:"common"`
	Revision int64         `json:"revision"`
	Defaults ProjectPolicy `json:"defaults"`
}

type RetryProjectResponse struct {
	ProjectID    string   `json:"project_id"`
	RetriedCount int      `json:"retried_count"`
	ItemIDs      []string `json:"item_ids"`
	Partial      bool     `json:"partial,omitempty"`
}

type OverviewOptions struct {
	Days, RecentLimit, ActivityLimit, RecallLimit, SearchLimit int
}

type OverviewSnapshot struct {
	Generation       int64                `json:"generation"`
	LocalTZName      string               `json:"local_tz_name"`
	TotalKnowledge   int                  `json:"total_knowledge_count"`
	TotalRaw         int                  `json:"total_raw_count"`
	DayBuckets       []DayBucket          `json:"day_buckets"`
	Projects         []ProjectSummary     `json:"projects"`
	Common           *ProjectSummary      `json:"common"`
	RecentItems      []CatalogItem        `json:"recent_items"`
	PipelineRuns     []ActivityRow        `json:"pipeline_runs"`
	PipelineRunsMore bool                 `json:"pipeline_runs_more"`
	RecallEvents     []OverviewRecall     `json:"recall_events"`
	RecallStats      []OverviewRecallStat `json:"recall_query_stats"`
	RecallEventsMore bool                 `json:"recall_events_more"`
	RecallStartedAt  string               `json:"recall_started_at"`
	Searches         []SearchHistoryEntry    `json:"recent_searches"`
	Inbox            InboxSummary            `json:"inbox"`
	ActiveExtraction *ExtractionSummary      `json:"active_extraction,omitempty"`
}

type ExtractionSummary = wire.ExtractionSummary

type OverviewRecallHit struct {
	DatasetID  string `json:"dataset_id"`
	DocumentID string `json:"document_id"`
	Kind       string `json:"kind,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	AgentID    string `json:"agent_id,omitempty"`
	ArchiveID  string `json:"archive_id,omitempty"`
}

func (h OverviewRecallHit) IsQA() bool { return isRawQARecallHit(h.Kind, h.DocumentID) }

type OverviewRecall struct {
	AgentName  string              `json:"agent_name"`
	AgentKind  string              `json:"agent_kind"`
	AgentID    string              `json:"agent_id"`
	EventID    string              `json:"event_id"`
	Channel    string              `json:"channel"`
	ReceivedAt string              `json:"received_at"`
	Hits       []OverviewRecallHit `json:"hits"`
}

type OverviewRecallStat struct {
	Channel      string `json:"channel"`
	TotalQueries int    `json:"total_queries"`
	HitQueries   int    `json:"hit_queries"`
	EmptyQueries int    `json:"empty_queries"`
	TotalHits    int    `json:"total_hits"`
	LastQueryAt  string `json:"last_query_at"`
}

type SearchHistoryEntry struct {
	Query      string `json:"query"`
	Filter     string `json:"filter"`
	ProjectID  string `json:"project_id,omitempty"`
	DatasetID  string `json:"dataset_id,omitempty"`
	HitCount   int    `json:"hit_count"`
	SearchedAt string `json:"searched_at"`
}

type CatalogItem struct {
	ProjectID      string `json:"project_id,omitempty"`
	DatasetID      string `json:"dataset_id"`
	DocID          string `json:"doc_id"`
	DocumentID     string `json:"document_id"`
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	DocName        string `json:"doc_name"`
	DocLabel       string `json:"doc_label"`
	EffectiveDate  string `json:"effective_date"`
	Category       string `json:"category"`
	CommonCategory string `json:"common_category"`
	RecallCount    int    `json:"recall_count"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	LessonType     string `json:"lesson_type"`
	StateKey       string `json:"state_key"`
	SessionID      string `json:"session_id"`
	AgentID        string `json:"agent_id,omitempty"`
	AgentKind      string `json:"agent_kind,omitempty"`
	ContentHash    string `json:"content_hash"`
	PipelineStatus string `json:"pipeline_status"`
	// MemoryKind is memories.kind as the gateway reports it: "memory" (distilled
	// lesson), "direct" (saved via remember) or "common".
	MemoryKind     string   `json:"memory_kind,omitempty"`
	SourceEntryIDs []string `json:"source_entry_ids,omitempty"`
}

type KnowledgePageOptions struct {
	ProjectID, Sort, Category, CommonCategory, RecallAgentID, RecallEventID string
	Cursor, Direction, AnchorDocID                                          string
	Limit                                                                   int
}

type KnowledgeChange struct {
	DocID       string `json:"doc_id"`
	ChangedAt   string `json:"changed_at"`
	ContentHash string `json:"content_hash"`
}

type KnowledgePage struct {
	LatestChange   KnowledgeChange `json:"latest_change"`
	ProjectID      string          `json:"project_id"`
	DatasetID      string          `json:"dataset_id"`
	Sort           string          `json:"sort"`
	Day            string          `json:"day"`
	Items          []CatalogItem   `json:"items"`
	NextCursor     string          `json:"next_cursor"`
	PrevCursor     string          `json:"prev_cursor"`
	HasMore        bool            `json:"has_more"`
	HasPrev        bool            `json:"has_prev"`
	TotalFiltered  int             `json:"total_filtered"`
	TotalCount     int             `json:"total_count"`
	CategoryCounts map[string]int  `json:"category_counts"`
	CatalogVersion string          `json:"catalog_version"`
}

type DocumentDetail struct {
	CatalogItem
	Content  string `json:"content"`
	MimeType string `json:"mime_type"`
}

type DocumentBody struct {
	DatasetID  string `json:"dataset_id"`
	DocumentID string `json:"document_id"`
	Content    string `json:"content"`
	MimeType   string `json:"mime_type"`
}

type RawItem struct {
	HostNamed       bool      `json:"host_named,omitempty"`
	AuxiliaryKind   string    `json:"auxiliary_kind,omitempty"`
	ArchiveBacked   bool      `json:"archive_backed,omitempty"`
	DatasetID       string    `json:"dataset_id"`
	ProjectID       string    `json:"project_id,omitempty"`
	Kind            string    `json:"kind"`
	DocID           string    `json:"doc_id,omitempty"`
	DocumentID      string    `json:"document_id,omitempty"`
	SessionID       string    `json:"session_id,omitempty"`
	UserID          string    `json:"user_id,omitempty"`
	AgentID         string    `json:"agent_id,omitempty"`
	AgentKind       string    `json:"agent_kind,omitempty"`
	Title           string    `json:"title"`
	Label           string    `json:"label,omitempty"`
	MsgCount        int       `json:"msg_count"`
	ToolCalls       int       `json:"tool_calls"`
	IsSubagent      bool      `json:"is_subagent,omitempty"`
	DocName         string    `json:"doc_name,omitempty"`
	DocLabel        string    `json:"doc_label,omitempty"`
	Status          string    `json:"status,omitempty"`
	StartedAt       string    `json:"started_at,omitempty"`
	LastActivityAt  string    `json:"last_activity_at,omitempty"`
	ParentSessionID string    `json:"parent_session_id,omitempty"`
	RootSessionID   string    `json:"root_session_id,omitempty"`
	SubagentRole    string    `json:"subagent_role,omitempty"`
	NestingDepth    int       `json:"nesting_depth,omitempty"`
	IsTopLevel      bool      `json:"is_top_level"`
	ChildCount      int       `json:"child_count"`
	ChildrenPreview []RawItem `json:"children_preview,omitempty"`
	ChildrenHasMore bool      `json:"children_has_more"`
	EffectiveDate   string    `json:"effective_date,omitempty"`
	CreatedAt       string    `json:"created_at,omitempty"`
	UpdatedAt       string    `json:"updated_at,omitempty"`
}

type RawRecordsOptions struct {
	ProjectID, Kind, UserID, AgentID, Cursor, Direction, AnchorDocID string
	Limit                                                            int
}

type ProjectDocReadItem struct {
	Path             string `json:"path"`
	ExistsOnDisk     bool   `json:"exists_on_disk"`
	RootSessionCount int    `json:"root_session_count,omitempty"`
	DailySessions    []int  `json:"daily_sessions"`
	Sessions30d      int    `json:"sessions_30d"`
	Sessions90d      int    `json:"sessions_90d"`
	LastReadAt30d    string `json:"last_read_at_30d,omitempty"`
	LastReadAt90d    string `json:"last_read_at_90d,omitempty"`
	GitIgnored       bool   `json:"git_ignored,omitempty"`
}

type ProjectDocReadDir struct {
	Path             string `json:"path"`
	DailySessions    []int  `json:"daily_sessions"`
	Sessions30d      int    `json:"sessions_30d"`
	Sessions90d      int    `json:"sessions_90d"`
	RootSessionCount int    `json:"root_session_count"`
	GitIgnored       bool   `json:"git_ignored,omitempty"`
}

type ProjectDocReadsResponse struct {
	ProjectID                        string               `json:"project_id"`
	DatasetID                        string               `json:"dataset_id"`
	TodayDate                        string               `json:"today_date"`
	ActiveSessions30d                int                  `json:"active_sessions_30d"`
	ActiveSessions90d                int                  `json:"active_sessions_90d"`
	DiskTruncated                    bool                 `json:"disk_truncated"`
	LegacyWatermarksWithoutReadPaths int                  `json:"legacy_watermarks_without_read_paths,omitempty"`
	IgnoredRoots                     []string             `json:"ignored_roots,omitempty"`
	Dirs                             []ProjectDocReadDir  `json:"dirs,omitempty"`
	Items                            []ProjectDocReadItem `json:"items"`
}

type ProjectDocReadSessionsOptions struct {
	Path        string
	From        string
	To          string
	TZOffsetMin int
	Limit       int
	Cursor      string
}

type ProjectDocReadSessionItem struct {
	ID              string `json:"id"`
	DatasetID       string `json:"dataset_id"`
	SessionID       string `json:"session_id"`
	AgentID         string `json:"agent_id"`
	UserID          string `json:"user_id"`
	Agent           string `json:"agent"`
	Title           string `json:"title"`
	IsSubagent      bool   `json:"is_subagent,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	ReadTurns       []int  `json:"read_turns,omitempty"`
	ViaSubagent     bool   `json:"via_subagent,omitempty"`
	LastReadAt      string `json:"last_read_at,omitempty"`
}

type ProjectDocReadSessionsResponse struct {
	Path       string                      `json:"path"`
	Total      int                         `json:"total"`
	NextCursor string                      `json:"next_cursor,omitempty"`
	Items      []ProjectDocReadSessionItem `json:"items"`
}

type RawRecordsPage struct {
	Items      []RawItem `json:"items"`
	NextCursor string    `json:"next_cursor"`
	PrevCursor string    `json:"prev_cursor"`
	HasMore    bool      `json:"has_more"`
	HasPrev    bool      `json:"has_prev"`
}

type SessionHistoryOptions struct {
	DatasetID     string
	SessionID     string
	UserID        string
	AgentID       string
	HistoryCursor string
	QAOffset      int
	TraceOffset   int
	Limit         int
}

type SessionHistoryResponse struct {
	ParentHostNamed bool   `json:"parent_host_named,omitempty"`
	HistoryCursor   string `json:"history_cursor,omitempty"`
	SessionDetail
	Paging      bool      `json:"history_paging"`
	QAOffset    int       `json:"qa_offset"`
	TraceOffset int       `json:"trace_offset"`
	Limit       int       `json:"page_limit"`
	QAMore      bool      `json:"qa_more"`
	TraceMore   bool      `json:"trace_more"`
	ParentLabel string    `json:"parent_label,omitempty"`
	Subagents   []RawItem `json:"subagents,omitempty"`
}

type SaveCommonMemoryRequest struct {
	Category *string `json:"common_category,omitempty"`
	Title    *string `json:"title,omitempty"`
	Label    *string `json:"label,omitempty"`
	Content  *string `json:"content,omitempty"`
}

type SaveCommonMemoryResponse struct {
	OK         bool   `json:"ok"`
	DatasetID  string `json:"dataset_id"`
	DocumentID string `json:"document_id"`
	DocID      string `json:"doc_id"`
	Category   string `json:"common_category"`
	Title      string `json:"title"`
	Content    string `json:"content"`
}

type SearchRequest struct {
	Query     string `json:"q"`
	Filter    string `json:"filter"`
	ProjectID string `json:"project_id"`
	DatasetID string `json:"dataset_id"`
	Limit     int    `json:"limit"`
	Semantic  bool   `json:"semantic"`
}

type SearchHit struct {
	DatasetID      string         `json:"dataset_id"`
	DocumentID     string         `json:"document_id"`
	SessionID      string         `json:"session_id,omitempty"`
	AgentID        string         `json:"agent_id,omitempty"`
	UserID         string         `json:"user_id,omitempty"`
	SourceEntryIDs []string       `json:"source_entry_ids,omitempty"`
	NativeKind     string         `json:"native_kind,omitempty"`
	SourceType     string         `json:"source_type,omitempty"`
	Title          string         `json:"title"`
	Snippet        string         `json:"snippet"`
	Score          float64        `json:"score"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// SearchItem includes the fields returned for catalog items and sessions.
type SearchItem struct {
	CatalogItem
	UserID          string `json:"user_id,omitempty"`
	Status          string `json:"status,omitempty"`
	StartedAt       string `json:"started_at,omitempty"`
	LastActivityAt  string `json:"last_activity_at,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	RootSessionID   string `json:"root_session_id,omitempty"`
	SubagentRole    string `json:"subagent_role,omitempty"`
	NestingDepth    int    `json:"nesting_depth,omitempty"`
	IsTopLevel      bool   `json:"is_top_level"`
	ChildCount      int    `json:"child_count"`
}

type SearchResponse struct {
	OK           bool         `json:"ok"`
	Query        string       `json:"query"`
	Filter       string       `json:"filter"`
	Items        []SearchItem `json:"items"`
	SemanticHits []SearchHit  `json:"semantic_hits"`
}

type RecentSearchResponse struct {
	RecentSearches []SearchHistoryEntry `json:"recent_searches"`
	RecentItems    []CatalogItem        `json:"recent_items"`
	SessionItems   []SearchItem         `json:"session_items,omitempty"`
}
