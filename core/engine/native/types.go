package native

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const (
	EngineName               = "native"
	EngineVersion            = "30"
	RawQADocPrefix           = "rawqa:"
	ReservedProfileDatasetID = "ml-user-profiles"
	ReservedCommonDatasetID  = "common"

	DefaultModelDrainTimeout = 30 * time.Second
)

var (
	ErrCompleterUnavailable = errors.New("native completer unavailable")
	ErrEngineClosed         = errors.New("native engine closed")
)

type DocumentKind string

const (
	DocumentKindMemory  DocumentKind = "memory"
	DocumentKindCommon  DocumentKind = "common"
	DocumentKindDirect  DocumentKind = "direct"
	DocumentKindFile    DocumentKind = "file"
	DocumentKindProfile DocumentKind = "profile"
)

type RawEntryKind string

const (
	RawEntryKindQA    RawEntryKind = "qa"
	RawEntryKindTrace RawEntryKind = "trace"
)

type ChunkKind string

type ModelHandoffStatus string

const (
	HandoffApplying         ModelHandoffStatus = "applying"
	HandoffApplied          ModelHandoffStatus = "applied"
	HandoffRejectedConflict ModelHandoffStatus = "rejected_conflict"
)

// Config configures a native engine instance bound to an isolated store root.
// Construction and io.Closer lifecycle ownership belong to cmd/memlane.
type Config struct {
	StorePath                   string
	Location                    *time.Location
	Completer                   Completer
	OutputLanguage              string
	ModelDrainTimeout           time.Duration
	BridgeResponseHeaderTimeout time.Duration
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

type ChunkRecord struct {
	ID         int64
	DatasetID  string
	DocumentID string

	Kind              ChunkKind
	ChunkIndex        int
	Title             string
	HeadingPath       string
	Text              string
	ExactTokens       string
	FTSTokens         string
	SourcePhrases     []string
	SearchTerms       []string
	PhraseExactTokens string
	PhraseFTSTokens   string
	ContentHash       string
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
