package bridge

import (
	"context"
	"errors"
	"testing"
)

func TestNewBridgeErrorClassifiesFaults(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		cause  error
		want   FaultClass
	}{
		{"pi_provider_schema_unsupported", 409, nil, FaultSchemaUnsupported},
		{"antigravity_structured_output_missing", 502, nil, FaultSchemaInvalid},
		{"traex_timeout", 504, nil, FaultTimeout},
		{"codex_cancelled", 499, context.DeadlineExceeded, FaultTimeout},
		{"antigravity_authentication_required", 409, nil, FaultAuthRequired},
		{"codex_quota_exceeded", 429, nil, FaultRateLimited},
		{"codex_context_exceeded", 400, nil, FaultContextExceeded},
		{"pi_process_unavailable", 503, nil, FaultUnavailable},
		{"codex_model_failed", 502, errors.New("private detail"), FaultModelFailed},
	} {
		t.Run(tc.code, func(t *testing.T) {
			got := NewBridgeError(tc.code, tc.status, DispatchPhasePreDispatch, tc.cause)
			terminal := withPhase(got, DispatchPhaseTerminal).(*BridgeError)
			if got.Code != tc.code || got.Class != tc.want || terminal.Class != tc.want || terminal.Phase != DispatchPhaseTerminal ||
				got.Phase != DispatchPhasePreDispatch || terminal.Error() != tc.code {
				t.Fatalf("unexpected fault: %+v, terminal %+v", got, terminal)
			}
		})
	}
}
