package native

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

//go:embed schema.sql
var SchemaSQL string

const (
	EngineName               = "native"
	EngineVersion            = "0.1.0"
	NativeDBFilename         = "memory.sqlite3"
	NativeSchemaVersion      = 5
	RawQADocPrefix           = "rawqa:"
	ReservedProfileDatasetID = "ml-user-profiles"
	ReservedCommonDatasetID  = "common"

	DefaultMaxReadConns      = 4
	DefaultModelDrainTimeout = 30 * time.Second
	DefaultFileSyncMaxFiles  = 5000
	DefaultFileSyncMaxFile   = 1 << 20   // 1 MiB
	DefaultFileSyncMaxTotal  = 128 << 20 // 128 MiB
	DefaultFileSyncTimeout   = 30 * time.Second
)

var (
	// ErrEmbedderUnavailable indicates the embedding endpoint is unconfigured,
	// unreachable, or returned a transient 5xx failure, allowing FTS5 fallback.
	// Local SQLite / disk / index corruption errors MUST NEVER be mapped to this error.
	ErrEmbedderUnavailable  = errors.New("native embedder unavailable")
	ErrCompleterUnavailable = errors.New("native completer unavailable")
	ErrEngineClosed         = errors.New("native engine closed")
)

type DatasetKind string

const (
	DatasetKindProject DatasetKind = "project"
	DatasetKindCommon  DatasetKind = "common"
	DatasetKindProfile DatasetKind = "profile"
	DatasetKindCode    DatasetKind = "code"
)

type ContentRootState string

const (
	ContentRootActive   ContentRootState = "active"
	ContentRootDisabled ContentRootState = "disabled"
)

type DocumentKind string

const (
	DocumentKindMemory  DocumentKind = "memory"
	DocumentKindCommon  DocumentKind = "common"
	DocumentKindDirect  DocumentKind = "direct"
	DocumentKindFile    DocumentKind = "file"
	DocumentKindProfile DocumentKind = "profile"
	DocumentKindCode    DocumentKind = "code"
)

type ExtractState string

const (
	ExtractStateNotRequested ExtractState = "not_requested"
	ExtractStateQueued       ExtractState = "queued"
	ExtractStateExtracted    ExtractState = "extracted"
	ExtractStateStale        ExtractState = "stale"
	ExtractStateFailed       ExtractState = "failed"
)

type LifecycleState string

const (
	LifecycleActive     LifecycleState = "active"
	LifecycleSuperseded LifecycleState = "superseded"
	LifecycleDeleted    LifecycleState = "deleted"
)

type RawEntryKind string

const (
	RawEntryKindQA    RawEntryKind = "qa"
	RawEntryKindTrace RawEntryKind = "trace"
)

type DistillState string

const (
	DistillPending          DistillState = "pending"
	DistillAccepted         DistillState = "accepted"
	DistillReviewedEmpty    DistillState = "reviewed_empty"
	DistillDeferredOverflow DistillState = "deferred_overflow"
	DistillModelFailed      DistillState = "model_failed"
)

type ExtractAttemptPhase string

const (
	AttemptPhaseEngineWaiting ExtractAttemptPhase = "engine_waiting"
	AttemptPhaseEngineStarted ExtractAttemptPhase = "engine_started"
	AttemptPhaseCommitted     ExtractAttemptPhase = "committed"
	AttemptPhaseFailed        ExtractAttemptPhase = "failed"
)

type ChunkKind string

const (
	ChunkKindMemory ChunkKind = "memory"
	ChunkKindCommon ChunkKind = "common"
	ChunkKindDirect ChunkKind = "direct"
	ChunkKindFile   ChunkKind = "file"
	ChunkKindQA     ChunkKind = "qa"
	ChunkKindCode   ChunkKind = "code"
)

type VectorState string

const (
	VectorStatePending          VectorState = "pending"
	VectorStateIndexed          VectorState = "indexed"
	VectorStateEmbedUnavailable VectorState = "embed_unavailable"
	VectorStateEmbedFailed      VectorState = "embed_failed"
	VectorStateStale            VectorState = "stale"
)

type BackfillState string

const (
	BackfillIdle        BackfillState = "idle"
	BackfillBuilding    BackfillState = "building"
	BackfillReady       BackfillState = "ready"
	BackfillDegradedFTS BackfillState = "degraded_fts"
	BackfillFailed      BackfillState = "failed"
)

type ModelHandoffStatus string

const (
	HandoffApplying         ModelHandoffStatus = "applying"
	HandoffApplied          ModelHandoffStatus = "applied"
	HandoffRejectedConflict ModelHandoffStatus = "rejected_conflict"
	HandoffFailed           ModelHandoffStatus = "failed"
)

type FileScanPhase string

const (
	FileScanRunning       FileScanPhase = "running"
	FileScanCompleted     FileScanPhase = "completed"
	FileScanPartialError  FileScanPhase = "partial_error"
	FileScanCancelled     FileScanPhase = "cancelled"
	FileScanAbortedUnbind FileScanPhase = "aborted_unbind"
)

type EmbeddingEgress string

const (
	EmbeddingEgressLocal    EmbeddingEgress = "local"
	EmbeddingEgressRemote   EmbeddingEgress = "remote"
	EmbeddingEgressDisabled EmbeddingEgress = "disabled"
)

type VectorMode string

const (
	VectorModeHybrid      VectorMode = "vec_hybrid"
	VectorModeFTSFallback VectorMode = "fts_fallback"
)

// EmbeddingConfig configures the pure-Go HTTP embeddings endpoint (OpenAI-compatible
// /v1/embeddings or local Ollama). When BaseURL and Model are unset and no custom
// Embedder is injected, the engine runs cleanly in FTS5 + 1-hop graph fallback mode.
type EmbeddingConfig struct {
	Provider     string        `json:"provider,omitempty"`
	BaseURL      string        `json:"base_url,omitempty"`
	Model        string        `json:"model,omitempty"`
	APIKey       string        `json:"-"`
	APIKeyFile   string        `json:"api_key_file,omitempty"`
	Dims         int           `json:"dims,omitempty"`
	MRLSupported bool          `json:"mrl_supported,omitempty"`
	Timeout      time.Duration `json:"-"`
}

// Config configures a native engine instance bound to an isolated store root.
// Construction and io.Closer lifecycle ownership belong to cmd/memlane.
type Config struct {
	StorePath         string
	DBPath            string
	Location          *time.Location
	Embedding         EmbeddingConfig
	Embedder          Embedder
	Completer         Completer
	OutputLanguage    string
	ModelDrainTimeout time.Duration
	MaxReadConns      int
}

type EmbeddingSpaceInfo struct {
	ID           string
	Provider     string
	Model        string
	Dims         int
	MRLSupported bool
	Egress       EmbeddingEgress
}

// Embedder produces dense vector embeddings outside SQLite write transactions.
type Embedder interface {
	Info() EmbeddingSpaceInfo
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

type CompletionMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// CompletionRequest describes a single in-process LLM call.
// Optional numeric tuning fields use pointers so explicit 0 values are never
// confused with omitted configuration (ML002/ML003).
type CompletionRequest struct {
	Messages            []CompletionMessage `json:"messages"`
	JSONSchema          json.RawMessage     `json:"json_schema,omitempty"`
	SchemaName          string              `json:"schema_name,omitempty"`
	ExpectedModelDigest string              `json:"expected_model_digest,omitempty"`
	OutputLanguage      string              `json:"output_language,omitempty"`
	MaxTokens           *int                `json:"max_tokens,omitempty"`
	Temperature         *float64            `json:"temperature,omitempty"`
	GenerationConfig    map[string]any      `json:"-"`
}

type CompletionResponse struct {
	Content     string `json:"content"`
	Model       string `json:"model,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	ModelDigest string `json:"model_digest,omitempty"`
	LatencyMS   int64  `json:"latency_ms,omitempty"`
}

// Completer decouples core/engine/native from core/gateway/completion and kit/agents/bridge.
// cmd/memlane injects an implementation backed by the shared in-process completion.Executor
// (for agent_bridge) and/or direct HTTP provider calls (for openai_compatible/ollama).
type Completer interface {
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
	Probe(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error)
}

// Store owns the dual-pool SQLite connection lifecycle (1 writer + bounded WAL readers)
// for memory.sqlite3. Callers MUST NOT run network or CLI I/O inside write transactions.
type Store interface {
	Writer() *sql.DB
	Reader() *sql.DB
	WithWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error
	WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error
	VerifyExtensions(ctx context.Context) error
	CheckpointPassive(ctx context.Context) error
	Close() error
}

type ChunkRecord struct {
	ID                int64
	DatasetID         string
	DocumentID        string
	RawEntryID        string
	Kind              ChunkKind
	ChunkIndex        int
	Title             string
	HeadingPath       string
	Text              string
	ExactTokens       string
	FTSTokens         string
	SourcePhrases     []string
	PhraseExactTokens string
	PhraseFTSTokens   string
	ContentHash       string
	VectorState       VectorState
	VectorError       string
	CreatedAt         string
}

// ChunkRepo is the single transactional mutation gateway for chunks and their
// chunks_fts and chunks_vec_<dims> indexes.
type ChunkRepo interface {
	InsertTx(ctx context.Context, tx *sql.Tx, chunk ChunkRecord) (int64, error)
	UpdateTx(ctx context.Context, tx *sql.Tx, chunk ChunkRecord) error
	DeleteByIDsTx(ctx context.Context, tx *sql.Tx, datasetID string, chunkIDs []int64) error
	DeleteByDocumentTx(ctx context.Context, tx *sql.Tx, datasetID, documentID string) ([]int64, error)
	DeleteByRawEntriesTx(ctx context.Context, tx *sql.Tx, datasetID string, rawEntryIDs []string) ([]int64, error)
	DeleteByDatasetTx(ctx context.Context, tx *sql.Tx, datasetID string) ([]int64, error)
}

// SessionEntryCoverageReader matches the gateway reconciliation contract in
// core/gateway/inbox_worker.go for crash recovery Timeline #1.
type SessionEntryCoverageReader interface {
	ConfirmSessionEntryCoverage(ctx context.Context, req engine.ExtractRequest) ([]string, error)
}

// Extractor coordinates windowed session/document distillation and attempt receipts.
type Extractor interface {
	Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error)
	SessionEntryCoverageReader
}

// ConflictReviewer scans unreviewed edges anchored at review_start_seq and marks
// superseded edges within the same dataset without modifying non-state documents.
type ConflictReviewer interface {
	ReviewDatasetConflicts(ctx context.Context, datasetID string) error
}

type ModelRuntimeSnapshot struct {
	Mode           string
	ModelDigest    string
	ConfigDigest   string
	OutputLanguage string
	LastOpID       string
	UpdatedAt      string
}

type ModelHandoffRecord struct {
	OperationID    string
	ConfigDigest   string
	ModelDigest    string
	OutputLanguage string
	Status         ModelHandoffStatus
	ErrorMessage   string
	StartedAt      string
	FinishedAt     string
}

// ModelStateStore persists model handoffs and the current model for crash recovery
// Timeline #2 and idempotent ApplyModel replay.
type ModelStateStore interface {
	LoadRuntimeState(ctx context.Context) (ModelRuntimeSnapshot, error)
	GetHandoff(ctx context.Context, operationID string) (ModelHandoffRecord, bool, error)
	BeginHandoff(ctx context.Context, rec ModelHandoffRecord) error
	FinishHandoffAndApply(ctx context.Context, rec ModelHandoffRecord, state ModelRuntimeSnapshot) error
}
