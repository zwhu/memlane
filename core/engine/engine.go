package engine

import (
	"context"
	"encoding/json"
)

// MemoryEngine is the storage and retrieval contract shared by engine implementations.
type MemoryEngine interface {
	Health(ctx context.Context) (HealthStatus, error)
	Ingest(ctx context.Context, req IngestRequest) (IngestResult, error)
	Extract(ctx context.Context, req ExtractRequest) (ExtractResult, error)
	Search(ctx context.Context, req SearchRequest) (SearchResult, error)
	ListItems(ctx context.Context, req ListRequest) (ListResult, error)
	GetItem(ctx context.Context, scope Scope, itemID string) (Item, error)
	DeleteItem(ctx context.Context, scope Scope, itemID string) error
	Graph(ctx context.Context, req GraphRequest) (GraphPayload, error)
}

type Scope struct {
	DatasetID string `json:"dataset_id"`
	UserID    string `json:"user_id,omitempty"`
}

const (
	HealthModeSetupReady = "setup_ready"
	HealthModeReady      = "ready"
)

type Capabilities struct {
	ToolGraph      bool     `json:"tool_graph"`
	LanguageEgress bool     `json:"language_egress"`
	ModelHandoff   bool     `json:"model_handoff"`
	HybridRecall   bool     `json:"hybrid_recall,omitempty"`
	SessionContext bool     `json:"session_context,omitempty"`
	CodeSearch     bool     `json:"code_search,omitempty"`
	FileSync       bool     `json:"file_sync,omitempty"`
	SearchModes    []string `json:"search_modes,omitempty"`
}

type HealthStatus struct {
	OK           bool         `json:"ok"`
	Engine       string       `json:"engine"`
	Version      string       `json:"version"`
	Mode         string       `json:"mode"`
	ModelDigest  string       `json:"model_digest"`
	StorePath    string       `json:"store_path"`
	VectorMode   string       `json:"vector_mode,omitempty"`
	Capabilities Capabilities `json:"capabilities"`
}

type IngestKind string

const (
	IngestKindCaptureQA    IngestKind = "capture_qa"
	IngestKindCaptureTrace IngestKind = "capture_trace"
	IngestKindDocument     IngestKind = "document"
)

type SourceMeta struct {
	SessionID        string         `json:"session_id,omitempty"`
	ContextDate      string         `json:"context_date,omitempty"`
	ExternalMetadata map[string]any `json:"external_metadata,omitempty"`
	NodeSet          []string       `json:"node_set,omitempty"`
}

type IngestRequest struct {
	Scope          Scope      `json:"scope"`
	Kind           IngestKind `json:"kind"`
	IdempotencyKey string     `json:"idempotency_key"`
	Content        any        `json:"content"`
	SourceMeta     SourceMeta `json:"source_meta,omitempty"`
}

type IngestResult struct {
	OK           bool   `json:"ok"`
	EntryID      string `json:"entry_id"`
	DocumentID   string `json:"document_id"`
	ContentHash  string `json:"content_hash"`
	Deduplicated bool   `json:"deduplicated"`
}

type ExtractMode string

const (
	ExtractModeDocuments      ExtractMode = "documents"
	ExtractModeSessions       ExtractMode = "sessions"
	ExtractModeToolGraph      ExtractMode = "tool_graph"
	ExtractModeConflictReview ExtractMode = "conflict_review"
)

type ExtractRequest struct {
	SQLiteHandles   SQLiteHandles   `json:"-"`
	OnGroupCommitTx OnGroupCommitTx `json:"-"`
	// PrepareGroupCommit receives the engine's exact group membership before OnGroupCommitTx.
	PrepareGroupCommit   func(groupKey string, entryIDs []string) error `json:"-"`
	OnDocCommitTx        OnDocCommitTx                                  `json:"-"`
	Scope                Scope                                          `json:"scope"`
	DocIDs               []string                                       `json:"doc_ids"`
	SessionIDs           []string                                       `json:"session_ids"`
	ExpectedModelDigest  string                                         `json:"expected_model_digest"`
	OutputLanguage       string                                         `json:"output_language"`
	Mode                 ExtractMode                                    `json:"mode"`
	CaptureAgentID       string                                         `json:"-"`
	CaptureArchiveUserID string                                         `json:"-"`
	ExpectedEntryIDs     []string                                       `json:"expected_entry_ids,omitempty"`
	ToolGraphScope       []ToolGraphSessionPreview                      `json:"tool_graph_scope,omitempty"`
	OnDispatched         func() error                                   `json:"-"`
	AttemptID            string                                         `json:"attempt_id,omitempty"`
	// Session work is identified independently of the transport attempt.
	SessionWorkID            string `json:"session_work_id,omitempty"`
	SessionRetryID           string `json:"session_retry_id,omitempty"`
	PreviousSessionAttemptID string `json:"-"`
	// Work authorization gates new model requests. Result authorization
	// rechecks the lease, source access and actor ACL for issued requests.
	AuthorizeSessionWork    func(context.Context) error               `json:"-"`
	AuthorizeSessionResult  func(context.Context) error               `json:"-"`
	GuardSessionPublication func(context.Context, func() error) error `json:"-"`
	// General extraction authorization and publication guards apply to both
	// ExtractModeSessions and ExtractModeDocuments. When unset, sessions and
	// documents fall back to AuthorizeSessionWork, AuthorizeSessionResult, and
	// GuardSessionPublication for backward compatibility.
	AuthorizeWork    func(context.Context) error               `json:"-"`
	AuthorizeResult  func(context.Context) error               `json:"-"`
	GuardPublication func(context.Context, func() error) error `json:"-"`
	// AutomaticConflictReview enforces the persisted due-time and retry-exhaustion
	// gate under the dataset lock when Mode == ExtractModeConflictReview.
	// Manual conflict review callers leave this false.
	AutomaticConflictReview bool               `json:"automatic_conflict_review,omitempty"`
	OnEnginePhase           func(string) error `json:"-"`
}

// ExtractionDiagnostic contains schema positions and enum values only.
type ExtractionDiagnostic struct {
	Group          int    `json:"group,omitempty"`
	Code           string `json:"code"`
	Field          string `json:"field,omitempty"`
	Role           string `json:"role,omitempty"`
	Reason         string `json:"reason,omitempty"`
	SourcePosition int    `json:"source_position,omitempty"`
	OtherPosition  int    `json:"other_position,omitempty"`
}

type ExtractResult struct {
	OK              bool                   `json:"ok"`
	TouchedDocIDs   []string               `json:"touched_doc_ids"`
	ModelDigest     string                 `json:"model_digest"`
	PipelineRunID   string                 `json:"pipeline_run_id"`
	CoveredEntryIDs []string               `json:"covered_entry_ids,omitempty"`
	ModelCalls      int                    `json:"model_calls,omitempty"`
	ReusedGroups    int                    `json:"reused_groups,omitempty"`
	PendingGroups   int                    `json:"pending_groups,omitempty"`
	Diagnostics     []ExtractionDiagnostic `json:"diagnostics,omitempty"`
	Failure         *ExtractionDiagnostic  `json:"failure,omitempty"`
}

type SearchMode string

const (
	SearchModeChunks SearchMode = "chunks"
	SearchModeHybrid SearchMode = "hybrid"
	SearchModeGraph  SearchMode = "graph"
)

type SearchFilters struct {
	Kind                  string   `json:"kind,omitempty"`
	Limit                 int      `json:"limit,omitempty"`
	NodeSets              []string `json:"node_sets,omitempty"`
	SessionID             string   `json:"session_id,omitempty"`
	IncludeSessionContext bool     `json:"include_session_context,omitempty"`
	// StrictHookRelevance disables noisy CJK single-character fallback and
	// enforces minimum term coverage for ordinary automatic hook recall.
	StrictHookRelevance bool `json:"-"`
	// MultiScope preserves the original scope count when a caller fans out a search.
	MultiScope bool `json:"-"`
}

type SearchRequest struct {
	Scopes  []Scope       `json:"scopes"`
	Query   string        `json:"query"`
	Mode    SearchMode    `json:"mode,omitempty"`
	Filters SearchFilters `json:"filters,omitempty"`
	Limit   int           `json:"limit"`
}

type SearchHit struct {
	DatasetID    string         `json:"dataset_id"`
	DocumentID   string         `json:"document_id"`
	Title        string         `json:"title"`
	Snippet      string         `json:"snippet"`
	Score        float64        `json:"score"`
	ScoreMissing bool           `json:"-"`
	DirectMatch  bool           `json:"-"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

func (h *SearchHit) UnmarshalJSON(data []byte) error {
	type rawSearchHit struct {
		DatasetID  string         `json:"dataset_id"`
		DocumentID string         `json:"document_id"`
		Title      string         `json:"title"`
		Snippet    string         `json:"snippet"`
		Score      *float64       `json:"score"`
		Metadata   map[string]any `json:"metadata,omitempty"`
	}
	var raw rawSearchHit
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	h.DatasetID = raw.DatasetID
	h.DocumentID = raw.DocumentID
	h.Title = raw.Title
	h.Snippet = raw.Snippet
	h.Metadata = raw.Metadata
	h.DirectMatch = false
	if raw.Score == nil {
		h.Score = 0
		h.ScoreMissing = true
	} else {
		h.Score = *raw.Score
		h.ScoreMissing = false
	}
	return nil
}

type GraphSearchEdge struct {
	Text          string `json:"text"`
	Source        string `json:"source,omitempty"`
	Target        string `json:"target,omitempty"`
	Relationship  string `json:"relationship,omitempty"`
	Superseded    bool   `json:"superseded,omitempty"`
	Authoritative bool   `json:"authoritative,omitempty"`
}

type GraphSearchEntity struct {
	DatasetID string            `json:"dataset_id,omitempty"`
	Name      string            `json:"name"`
	Type      string            `json:"type,omitempty"`
	Edges     []GraphSearchEdge `json:"edges,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
}

type GraphSearchFact struct {
	DatasetID string `json:"dataset_id,omitempty"`
	Text      string `json:"text"`
}

type GraphSearchConflict struct {
	DatasetID string `json:"dataset_id"`
	Text      string `json:"text"`
}

type GraphSearchContext struct {
	Entities         []GraphSearchEntity   `json:"entities,omitempty"`
	Facts            []GraphSearchFact     `json:"facts,omitempty"`
	Conflicts        []GraphSearchConflict `json:"conflicts,omitempty"`
	SessionGuidance  string                `json:"session_guidance,omitempty"`
	DegradedToChunks bool                  `json:"degraded_to_chunks,omitempty"`
}

type SearchResult struct {
	OK           bool                `json:"ok"`
	Hits         []SearchHit         `json:"hits"`
	GraphContext *GraphSearchContext `json:"graph_context,omitempty"`
}

type ListRequest struct {
	Scope  Scope
	Limit  int
	Cursor string
}

type Item struct {
	ID              string         `json:"id"`
	DatasetID       string         `json:"dataset_id"`
	Kind            string         `json:"kind,omitempty"`
	Name            string         `json:"name,omitempty"`
	Label           string         `json:"label,omitempty"`
	ContentHash     string         `json:"content_hash,omitempty"`
	CreatedAt       string         `json:"created_at,omitempty"`
	UpdatedAt       string         `json:"updated_at,omitempty"`
	RawDataLocation string         `json:"raw_data_location,omitempty"`
	MimeType        string         `json:"mime_type,omitempty"`
	PipelineStatus  string         `json:"pipeline_status,omitempty"`
	Content         string         `json:"content,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
}

type ListResult struct {
	OK         bool   `json:"ok"`
	Items      []Item `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more,omitempty"`
}

type GraphRequest struct {
	Scope  Scope
	Filter string
}

type GraphNode struct {
	ID         string         `json:"id"`
	Label      string         `json:"label,omitempty"`
	Type       string         `json:"type,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

type GraphEdge struct {
	ID           string         `json:"id,omitempty"`
	Source       string         `json:"source"`
	Target       string         `json:"target"`
	Label        string         `json:"label,omitempty"`
	Relationship string         `json:"relationship,omitempty"`
	Properties   map[string]any `json:"properties,omitempty"`
}

type GraphPayload struct {
	OK        bool                         `json:"ok"`
	Nodes     []GraphNode                  `json:"nodes"`
	Edges     []GraphEdge                  `json:"edges"`
	ColorMaps map[string]map[string]string `json:"color_maps,omitempty"`
}

type ToolGraphPreviewRequest struct {
	Scope            Scope                     `json:"scope"`
	SessionIDs       []string                  `json:"session_ids"`
	ReviewedScope    []ToolGraphSessionPreview `json:"reviewed_scope,omitempty"`
	RequireSources   bool                      `json:"require_sources,omitempty"`
	ExpectedEntryIDs []string                  `json:"expected_entry_ids,omitempty"`
	ExcludedEntryIDs []string                  `json:"excluded_entry_ids,omitempty"`
}

type ToolGraphSessionPreview struct {
	SessionID string `json:"session_id"`
	Total     int    `json:"total"`
	Persisted int    `json:"persisted"`
	Pending   int    `json:"pending"`
	Prefix    string `json:"prefix,omitempty"`
}

type ToolGraphPreviewResult struct {
	OK              bool                      `json:"ok"`
	SessionCount    int                       `json:"session_count"`
	ToolSteps       int                       `json:"tool_steps"`
	Sessions        []ToolGraphSessionPreview `json:"sessions"`
	CoveredReviewed []ToolGraphSessionPreview `json:"covered_reviewed,omitempty"`
	EntryCoverage   map[string]bool           `json:"entry_coverage,omitempty"`
}

// ToolGraphPreviewer is an optional MemoryEngine capability for reading pending
// tool-trace watermarks before submitting a tool_graph extraction job.
type ToolGraphPreviewer interface {
	PreviewToolGraph(ctx context.Context, req ToolGraphPreviewRequest) (ToolGraphPreviewResult, error)
}

func AsToolGraphPreviewer(e MemoryEngine) (ToolGraphPreviewer, bool) {
	p, ok := e.(ToolGraphPreviewer)
	return p, ok
}

// ToolGraphBatch is the durable intent for one bounded section of a reviewed trace.
// A document ID is explicitly pinned by the engine before staging.
type ToolGraphBatch struct {
	SessionID     string `json:"session_id"`
	Start         int    `json:"start"`
	Offset        int    `json:"offset"`
	End           int    `json:"end"`
	NextOffset    int    `json:"next_offset"`
	Prefix        string `json:"prefix"`
	DocumentID    string `json:"document_id"`
	ContentSHA256 string `json:"content_sha256"`
	ContentMD5    string `json:"content_md5"`
}

type ToolGraphBatchRequest struct {
	Scope               Scope                   `json:"scope"`
	Action              string                  `json:"action"`
	OperationID         string                  `json:"operation_id"`
	Token               string                  `json:"token"`
	Review              ToolGraphSessionPreview `json:"review"`
	Offset              int                     `json:"offset"`
	Start               int                     `json:"start"`
	Batch               *ToolGraphBatch         `json:"batch,omitempty"`
	ExpectedModelDigest string                  `json:"expected_model_digest,omitempty"`
	ExcludedEntryIDs    []string                `json:"excluded_entry_ids,omitempty"`
	OutputLanguage      string                  `json:"output_language,omitempty"`
	Text                string                  `json:"-"`
	NodeSet             []string                `json:"-"`

	// BeforeStart runs under the dataset lock before a batch stages any work.
	BeforeStart func(context.Context) error `json:"-"`
}

type ToolGraphBatchResult struct {
	Token              string          `json:"token"`
	DatasetID          string          `json:"dataset_id"`
	Batch              *ToolGraphBatch `json:"batch"`
	Outcome            string          `json:"outcome"`
	DocumentID         string          `json:"document_id"`
	WatermarkConfirmed bool            `json:"watermark_confirmed"`
	Skipped            bool            `json:"skipped,omitempty"`
	PipelineRunID      string          `json:"pipeline_run_id"`
	CleanupReceipt     json.RawMessage `json:"cleanup_receipt"`
	Text               string          `json:"-"`
	NodeSet            []string        `json:"-"`
}

type ToolGraphBatchEngine interface {
	ToolGraphBatch(context.Context, ToolGraphBatchRequest) (ToolGraphBatchResult, error)
}
