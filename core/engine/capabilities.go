package engine

import (
	"context"
	"encoding/json"
	"time"
)

type ModelController interface {
	ApplyModel(ctx context.Context, req ApplyModelRequest) (ApplyModelResult, error)
	ModelStatus(ctx context.Context) (ModelStatusResult, error)
	ProbeModel(ctx context.Context, req ProbeRequest) (ProbeResult, error)
}

type ApplyModelRequest struct {
	GenerationConfig map[string]any `json:"generation_config"`
	OutputLanguage   string         `json:"output_language"`
	OperationID      string         `json:"operation_id"`
}

type ApplyModelResult struct {
	OK          bool   `json:"ok"`
	Applied     bool   `json:"applied"`
	ModelDigest string `json:"model_digest"`
	OperationID string `json:"operation_id"`
}

type ModelStatusResult struct {
	OK             bool   `json:"ok"`
	Mode           string `json:"mode"`
	ModelDigest    string `json:"model_digest"`
	OutputLanguage string `json:"output_language"`
	ActiveTasks    int    `json:"active_tasks"`
}

type ProbeRequest struct {
	Model                 string
	AgentModelMode        string
	BridgeProvider        string
	ReasoningEffort       string
	SelectionDigest       string
	GenerationMode        string
	Environment           map[string]string
	Runtime               map[string]any
	MaxConcurrentRequests int
	BackendKind           string
	Timeout               time.Duration
}

type ProbeResult struct {
	Status         string         `json:"status"`
	PlainPassed    bool           `json:"plain_passed"`
	SchemaPassed   bool           `json:"schema_passed"`
	QualityPassed  bool           `json:"quality_passed"`
	StructuredMode string         `json:"structured_mode"`
	ErrorCode      string         `json:"error_code,omitempty"`
	AdapterCalls   int            `json:"adapter_calls,omitempty"`
	Details        map[string]any `json:"-"`
}

type CatalogProjector interface {
	SnapshotCatalog(ctx context.Context, targets []CatalogDatasetTarget, opts CatalogSnapshotOptions) (*CatalogSnapshot, error)
	ReadLocalBody(ctx context.Context, ref LocalBodyRef) (string, error)
}

type CatalogDatasetTarget struct {
	DatasetID string
	Protected bool
}

type CatalogDocKey struct {
	DatasetID string
	DocID     string
}

type CatalogTitleHint struct {
	DocLabel        string
	ContentHash     string
	RawDataLocation string
}

type CatalogSnapshotOptions struct {
	SessionsOnly bool
	TitleHints   map[CatalogDocKey]CatalogTitleHint
}

type CatalogSnapshot struct {
	Datasets []CatalogDatasetSnapshot
}

type CatalogDatasetSnapshot struct {
	DatasetID string
	Exists    bool
	Docs      []CatalogSnapshotDoc
	Sessions  []CatalogSnapshotSession
}

type CatalogSnapshotDoc struct {
	DatasetID           string
	DocID               string
	Kind                string
	IsKnowledge         bool
	CommonCategory      string
	LessonType          string
	StateKey            string
	Category            string
	SessionID           string
	DocName             string
	DocLabel            string
	RawDataLocation     string
	ContentHash         string
	CreatedAtRaw        string
	CreatedAtNS         string
	UpdatedAtNS         string
	EffectiveDate       string
	EffectiveDateSource string
	DayDescKey          int64
	SortTSDescKey       int64
	PipelineStatus      string
	SourceUpdatedAt     string
	Provenance          *CatalogSnapshotProvenance
}

type CatalogSnapshotProvenance struct {
	DatasetID        string
	DocumentID       string
	LessonType       string
	StateKey         string
	FirstSourceDate  string
	SourceDateStatus string
	SourceQAIDs      []string
}

type CatalogSnapshotSession struct {
	DatasetID       string
	UserID          string
	SessionID       string
	AgentID         string
	Status          string
	StartedAt       string
	LastActivityAt  string
	SortTSDescKey   int64
	ParentSessionID string
	RootSessionID   string
	SubagentRole    string
	NestingDepth    int
	IsTopLevel      bool
	ChildCount      int
}

type LocalBodyRef struct {
	DatasetID  string
	DocumentID string
	Location   string
	MimeType   string
	MaxBytes   int
}

type SyncStats struct {
	Datasets             int
	DocsProjected        int
	KnowledgeCount       int
	CommonCount          int
	RawDocCount          int
	PendingRawCount      int
	SessionsProjected    int
	DistinctSessionUsers int
	ProvenanceLocked     int
	Duration             time.Duration
}

func AsModelController(e MemoryEngine) (ModelController, bool) {
	controller, ok := e.(ModelController)
	return controller, ok
}

func AsCatalogProjector(e MemoryEngine) (CatalogProjector, bool) {
	projector, ok := e.(CatalogProjector)
	return projector, ok
}

type DiscoveredDataset struct {
	ID        string
	Name      string
	Protected bool
}

type DatasetDiscoverer interface {
	DiscoverDatasets(ctx context.Context) ([]DiscoveredDataset, error)
}

func AsDatasetDiscoverer(e MemoryEngine) (DatasetDiscoverer, bool) {
	discoverer, ok := e.(DatasetDiscoverer)
	return discoverer, ok
}

type SessionRef struct {
	DatasetID string
	UserID    string
	SessionID string
}

type SessionCacheInfo struct {
	Label     string
	MsgCount  int
	ToolCalls int
}

type SessionQA struct {
	AuxiliaryKind      string `json:"auxiliary_kind,omitempty"`
	ManualExtractState string `json:"manual_extract_state,omitempty"`
	ArchiveID          string `json:"archive_id,omitempty"`
	ID                 string `json:"qa_id"`
	Question           string `json:"question"`
	Answer             string `json:"answer"`
	QuestionTruncated  bool   `json:"question_truncated"`
	AnswerTruncated    bool   `json:"answer_truncated"`
}

type SessionTrace struct {
	ArchiveID string          `json:"archive_id,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	ID        string          `json:"trace_id"`
	Name      string          `json:"origin_function"`
	Status    string          `json:"status"`
	Params    json.RawMessage `json:"method_params"`
	Result    json.RawMessage `json:"method_return_value"`
	Error     string          `json:"error_message"`
}

type SessionHistoryRequest struct {
	DatasetID   string
	UserID      string
	SessionID   string
	QAOffset    int
	TraceOffset int
	Limit       int
}

type SessionHistoryResult struct {
	Label     string
	MsgCount  int
	ToolCalls int
	QAs       []SessionQA
	Traces    []SessionTrace
}

type SessionHistoryReader interface {
	HydrateSessionsFromCache(ctx context.Context, refs []SessionRef) (map[SessionRef]SessionCacheInfo, error)
	ReadSessionHistory(ctx context.Context, req SessionHistoryRequest) (SessionHistoryResult, error)
}

func AsSessionHistoryReader(e MemoryEngine) (SessionHistoryReader, bool) {
	reader, ok := e.(SessionHistoryReader)
	return reader, ok
}

type DatasetRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at,omitempty"`
}

type CodeIndexRequest struct {
	DatasetID     string                      `json:"dataset_id"`
	RepoPath      string                      `json:"repo_path"`
	ExcludePaths  []string                    `json:"exclude_paths,omitempty"`
	VerifyBinding func(context.Context) error `json:"-"`
}

type CodeIndexResult struct {
	OK             bool   `json:"ok,omitempty"`
	Status         string `json:"status"`
	DatasetID      string `json:"dataset_id"`
	PipelineRunID  string `json:"pipeline_run_id"`
	ItemsProcessed int    `json:"items_processed"`
}

type CodeIndexer interface {
	EnsureDataset(ctx context.Context, name string) (DatasetRecord, error)
	IndexCode(ctx context.Context, req CodeIndexRequest) (CodeIndexResult, error)
}

func AsCodeIndexer(e MemoryEngine) (CodeIndexer, bool) {
	indexer, ok := e.(CodeIndexer)
	return indexer, ok
}

type CodePathRevoker interface {
	RevokeCodePaths(ctx context.Context, datasetID string, excludedPaths []string) error
}

func AsCodePathRevoker(e MemoryEngine) (CodePathRevoker, bool) {
	revoker, ok := e.(CodePathRevoker)
	return revoker, ok
}

type CodeDatasetProvisioner interface {
	EnsureCodeDatasetID(ctx context.Context, id, name string) (DatasetRecord, error)
}

func AsCodeDatasetProvisioner(e MemoryEngine) (CodeDatasetProvisioner, bool) {
	provisioner, ok := e.(CodeDatasetProvisioner)
	return provisioner, ok
}

type CodeActivitySnapshot struct {
	CodeDatasetID    string `json:"code_dataset_id"`
	DatasetCreatedAt string `json:"dataset_created_at"`
	Active           bool   `json:"active"`
	Status           string `json:"status"`
	RunID            string `json:"run_id"`
	LatestCreatedAt  string `json:"latest_created_at"`
	LatestStartedAt  string `json:"latest_started_at"`
	LatestEndedAt    string `json:"latest_ended_at"`
}

type PipelineRunsQuery struct {
	DatasetID         string
	AllowedDatasetIDs []string
	Limit             int
	Offset            int
}

type PipelineRun struct {
	ID                string `json:"id"`
	PipelineRunID     string `json:"pipeline_run_id"`
	ParentOperationID string `json:"parent_operation_id"`
	DatasetID         string `json:"dataset_id"`
	Kind              string `json:"kind"`
	PipelineName      string `json:"pipeline_name"`
	OperationName     string `json:"operation_name"`
	Status            string `json:"status"`
	Outcome           string `json:"outcome"`
	Background        bool   `json:"background"`
	ErrorClass        string `json:"error_class"`
	Origin            string `json:"origin"`
	CreatedAt         string `json:"created_at"`
	StartedAt         string `json:"started_at"`
	EndedAt           string `json:"ended_at"`
}

type ActivityReader interface {
	ProjectCodeActivity(ctx context.Context, datasetID string) (CodeActivitySnapshot, error)
	ListPipelineRuns(ctx context.Context, query PipelineRunsQuery) ([]PipelineRun, error)
}

func AsActivityReader(e MemoryEngine) (ActivityReader, bool) {
	reader, ok := e.(ActivityReader)
	return reader, ok
}

type SessionCacheCleaner interface {
	DeleteSessionCache(ctx context.Context, scope Scope, sessionID string) error
}

type FileSyncRequest struct {
	ExcludedPaths  []string                    `json:"excluded_paths,omitempty"`
	Scope          Scope                       `json:"scope"`
	RootID         string                      `json:"root_id"`
	CanonicalPath  string                      `json:"canonical_path"`
	BindingVersion int64                       `json:"binding_version"`
	MaxFiles       int                         `json:"max_files,omitempty"`
	MaxFileBytes   int64                       `json:"max_file_bytes,omitempty"`
	MaxTotalBytes  int64                       `json:"max_total_bytes,omitempty"`
	Timeout        time.Duration               `json:"-"`
	VerifyBinding  func(context.Context) error `json:"-"`
}

type FileSyncResult struct {
	OK              bool     `json:"ok"`
	ScanID          string   `json:"scan_id"`
	DatasetID       string   `json:"dataset_id"`
	RootID          string   `json:"root_id"`
	Generation      int64    `json:"generation"`
	Phase           string   `json:"phase"`
	ScannedCount    int      `json:"scanned_count"`
	AddedCount      int      `json:"added_count"`
	UpdatedCount    int      `json:"updated_count"`
	DeletedCount    int      `json:"deleted_count"`
	SkippedCount    int      `json:"skipped_count"`
	ErrorDirs       []string `json:"error_dirs,omitempty"`
	EmbeddingEgress string   `json:"embedding_egress"`
	StartedAt       string   `json:"started_at"`
	FinishedAt      string   `json:"finished_at,omitempty"`
}

type FileListRequest struct {
	Scope  Scope  `json:"scope"`
	RootID string `json:"root_id,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type FileEntry struct {
	DocumentID    string `json:"document_id"`
	DatasetID     string `json:"dataset_id"`
	RootID        string `json:"root_id"`
	SourcePath    string `json:"source_path"`
	Title         string `json:"title"`
	ContentHash   string `json:"content_hash"`
	SourceMtimeNS int64  `json:"source_mtime_ns"`
	LastSeenGen   int64  `json:"last_seen_gen"`
	VectorState   string `json:"vector_state"`
	ExtractState  string `json:"extract_state"`
	EffectiveDate string `json:"effective_date,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

type FileScanRunSummary struct {
	ScanID       string   `json:"scan_id"`
	RootID       string   `json:"root_id"`
	Generation   int64    `json:"generation"`
	Phase        string   `json:"phase"`
	ScannedCount int      `json:"scanned_count"`
	AddedCount   int      `json:"added_count"`
	UpdatedCount int      `json:"updated_count"`
	DeletedCount int      `json:"deleted_count"`
	SkippedCount int      `json:"skipped_count"`
	ErrorDirs    []string `json:"error_dirs,omitempty"`
	StartedAt    string   `json:"started_at"`
	FinishedAt   string   `json:"finished_at,omitempty"`
}

type FileListResult struct {
	OK         bool                `json:"ok"`
	Items      []FileEntry         `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
	HasMore    bool                `json:"has_more,omitempty"`
	LatestScan *FileScanRunSummary `json:"latest_scan,omitempty"`
}

// FileSyncer is an optional MemoryEngine capability for authorized incremental
// text-file synchronization within registered project content roots.
type FileSyncer interface {
	SyncFiles(ctx context.Context, req FileSyncRequest) (FileSyncResult, error)
	ListFiles(ctx context.Context, req FileListRequest) (FileListResult, error)
}

func AsFileSyncer(e MemoryEngine) (FileSyncer, bool) {
	syncer, ok := e.(FileSyncer)
	return syncer, ok
}
