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

type CatalogDatasetTarget struct {
	DatasetID string
}

type CatalogSnapshotOptions struct {
	SessionsOnly bool
}

type CatalogSnapshot struct{}

type LocalBodyRef struct {
	DatasetID  string
	DocumentID string
	Location   string
	MimeType   string
	MaxBytes   int
}

func AsModelController(e MemoryEngine) (ModelController, bool) {
	controller, ok := e.(ModelController)
	return controller, ok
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

type SessionCacheCleaner interface {
	DeleteSessionCache(ctx context.Context, scope Scope, sessionID string) error
}
