package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type previewCapableFakeEngine struct {
	*fakeEngine
}

func (*previewCapableFakeEngine) PreviewToolGraph(context.Context, engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
	return engine.ToolGraphPreviewResult{OK: true}, nil
}

type unsupportedToolGraphWorkerStub struct {
	engine.MemoryEngine
	extractCalls int
}

func (e *unsupportedToolGraphWorkerStub) Extract(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
	e.extractCalls++
	return engine.ExtractResult{}, errors.New("unexpected extraction")
}

func TestNativeCapabilityReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, mode, status, healthError, monitorError, pause string
		ok, handoff, startupFailure                          bool
	}{
		{name: "setup", mode: engine.HealthModeSetupReady, status: "ready", ok: true, pause: "no_active_profile"},
		{name: "active", mode: engine.HealthModeReady, status: "ready", ok: true},
		{name: "storage", status: "degraded", healthError: "storage failed", monitorError: "storage failed"},
		{name: "handoff", mode: engine.HealthModeSetupReady, status: "degraded", ok: true, handoff: true, startupFailure: true,
			healthError: "model_handoff_unknown", monitorError: "model_handoff_unknown", pause: "handoff_unconfirmed"},
		{name: "startup preparation", mode: engine.HealthModeSetupReady, status: "degraded", ok: true, startupFailure: true,
			healthError: "catalog_publish_failed", monitorError: "startup catalog failed", pause: "startup catalog failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &controllableHealthEngine{status: engine.HealthStatus{
				OK: tc.ok, Mode: tc.mode, VectorMode: "fts_fallback",
			}}
			if !tc.ok {
				eng.err = errors.New(tc.healthError)
			}
			s, store, _ := testServer(t, func(c *Config) {
				c.Engine = eng
			})
			ctx := t.Context()
			if tc.handoff {
				must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{OperationID: "pending", Status: "result_unknown"}))
			}
			if tc.startupFailure {
				s.RecordStartupPrepareFailure(ctx, errors.New("startup catalog failed"))
			}
			health := decodeRecMap(t, manage(t, s, "GET", "/api/health", "", http.StatusOK))
			healthError, _ := health["engine_error"].(string)
			wantSetup := tc.status == "ready" && tc.mode == engine.HealthModeSetupReady
			setup, hasSetup := health["setup_required"]
			if health["status"] != tc.status || health["engine_ok"] != tc.ok || healthError != tc.healthError ||
				hasSetup != wantSetup || wantSetup && setup != true {
				t.Fatalf("/api health = %v", health)
			}
			rec := manage(t, s, "GET", "/api/capabilities", "", http.StatusOK)
			if tc.ok && !bytes.Contains(rec.Body.Bytes(), []byte(`"code_search":false`)) {
				t.Fatalf("/api capabilities omitted explicit false: %s", rec.Body)
			}
			capabilities := decodeRecMap(t, rec)
			if capabilities["features"].(map[string]any)["file_sync"] != false {
				t.Fatalf("/api capabilities = %v", capabilities)
			}
			mon := decodeRecMap(t, manage(t, s, "GET", "/api/runtime/monitor", "", http.StatusOK))
			inbox := mon["inbox"].(map[string]any)
			pause, _ := inbox["pause_reason"].(string)
			engineState := mon["engine"].(map[string]any)
			if mon["state"] != tc.status || mon["engine_ok"] != tc.ok || mon["last_error"] != tc.monitorError ||
				pause != tc.pause || inbox["extraction_paused"] != (tc.pause != "") ||
				mon["vector_mode"] != "fts_fallback" || engineState["vector_mode"] != "fts_fallback" ||
				!tc.ok && mon["engine_phase"] != "degraded" {
				t.Fatalf("monitor = %v", mon)
			}
		})
	}
}
