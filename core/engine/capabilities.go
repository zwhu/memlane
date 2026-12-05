package engine

import (
	"context"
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

func AsModelController(e MemoryEngine) (ModelController, bool) {
	controller, ok := e.(ModelController)
	return controller, ok
}
