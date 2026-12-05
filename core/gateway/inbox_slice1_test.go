package gateway

import (
	"context"

	"testing"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestSessionTransientProviderClassification(t *testing.T) {
	for _, err := range []error{
		&engine.EngineError{StatusCode: 502}, &engine.EngineError{StatusCode: 503},
		&engine.EngineError{Code: "rate_limit"},
		bridge.NewBridgeError("deadline_exceeded", 504, bridge.DispatchPhasePreDispatch, context.DeadlineExceeded),
		bridge.NewBridgeError("temporary_disconnect", 502, bridge.DispatchPhaseTerminal, bridge.ErrRemoteInterrupted),
	} {
		if code, transient := sessionExtractionRetryClass(err); code == "" || !transient {
			t.Fatalf("%v was classified as (%q, %t)", err, code, transient)
		}
	}
}

func TestUnifiedExtractionOutcome(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		want, code string
	}{
		{"rate limit", &engine.EngineError{StatusCode: 429}, "retry_backoff", "429"},
		{"invalid configuration", &engine.EngineError{StatusCode: 503, Code: "generation_not_configured"}, "failed_permanent", "generation_not_configured"},
		{"authentication", &engine.EngineError{StatusCode: 401, Code: "auth_failed"}, "failed_permanent", "auth_failed"},
		{"evidence rejected", &engine.EngineError{Code: "evidence_rejected"}, "failed_permanent", "evidence_rejected"},
		{"cancelled", context.Canceled, "unknown", "result_unconfirmed"},
		{"deadline", context.DeadlineExceeded, "unknown", "result_unconfirmed"},
		{"provider timeout", &engine.EngineError{Code: "provider_timeout"}, "unknown", "result_unconfirmed"},
		{"cleanup unknown", bridge.ErrCleanupUnknown, "unknown", "result_unconfirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			phase, code := unifiedExtractionOutcome(t.Context(), engine.ExtractResult{}, test.err)
			if phase != test.want || code != test.code {
				t.Fatalf("outcome = %s, %s", phase, code)
			}
		})
	}
}
