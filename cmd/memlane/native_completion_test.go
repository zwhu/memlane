package main

import (
	"context"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestProbeStageFailurePreservesBridgeErrorDiagnostics(t *testing.T) {
	in := engine.ProbeResult{
		Status:    "failed",
		ErrorCode: "probe_plain_failed",
		Details:   map[string]any{"failed_phase": "plain"},
	}
	be := bridge.NewBridgeError("traex_tools_not_isolated", 409, bridge.DispatchPhasePreDispatch, nil)
	out, err := probeStageFailure(context.Background(), in, be)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.ErrorCode != "traex_tools_not_isolated" {
		t.Fatalf("ErrorCode = %q, want traex_tools_not_isolated", out.ErrorCode)
	}
	if out.Details["failed_phase"] != "plain" || out.Details["bridge_error_code"] != "traex_tools_not_isolated" || out.Details["http_status"] != 409 {
		t.Fatalf("Details = %#v", out.Details)
	}
}
