package gateway

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestToolEvidenceGuardRejectsDocumentIngestMode(t *testing.T) {
	s, _, fake := testServer(t, nil)
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","extract_mode":"tool_graph","content":{"text":"bypass"}}`, http.StatusBadRequest)
	if out["error"] != "invalid_extract_mode" {
		t.Fatalf("invalid ingest mode response = %v", out)
	}
	inbox, err := s.Inbox().Summary(t.Context(), "p")
	must(t, err)
	if inbox.Pending != 0 || len(fake.ingest) != 0 || len(fake.extract) != 0 {
		t.Fatal("invalid document created engine work")
	}
}

type toolEvidencePhaseEngine struct {
	*fakeEngine
	extractWithPhases func(engine.ExtractRequest) (engine.ExtractResult, error)
	proveCoverage     func(engine.ExtractRequest) []string
}

func (e *toolEvidencePhaseEngine) Extract(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	return e.extractWithPhases(req)
}

func (e *toolEvidencePhaseEngine) ConfirmSessionEntryCoverage(_ context.Context, req engine.ExtractRequest) ([]string, error) {
	return e.proveCoverage(req), nil
}

func TestToolEvidenceGuardRetryReconcilesArchivedSession(t *testing.T) {
	var checked []string
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Engine = &toolEvidencePhaseEngine{
			fakeEngine: cfg.Engine.(*fakeEngine),
			proveCoverage: func(req engine.ExtractRequest) []string {
				if req.Scope.DatasetID != "ds" || !slices.Equal(req.SessionIDs, []string{"session"}) {
					t.Fatalf("incorrect reconciliation scope: %+v", req)
				}
				checked = append(checked, req.ExpectedEntryIDs...)
				return req.ExpectedEntryIDs
			},
			extractWithPhases: func(engine.ExtractRequest) (engine.ExtractResult, error) {
				t.Fatal("reconciliation must not extract again")
				return engine.ExtractResult{}, nil
			},
		}
	})
	ctx := t.Context()
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	qa := enqueueExtractionContractWork(t, store, "agent", "qa", "capture_qa", "", true)
	work, err := store.NextGatewayWork(ctx)
	must(t, err)
	if len(work) != 1 {
		t.Fatalf("expected delivery, got %v", work)
	}
	must(t, store.FinishGatewayDelivery(ctx, work[0], "qa-entry", "", "hash"))
	work, err = store.NextGatewayWork(ctx)
	must(t, err)
	if len(work) != 1 {
		t.Fatalf("expected extraction, got %v", work)
	}
	_, err = store.ClaimGatewayExtraction(ctx, work, "attempt")
	must(t, err)
	must(t, store.AdvanceGatewayExtraction(ctx, "attempt", "dispatched"))
	must(t, store.AdvanceGatewayExtraction(ctx, "attempt", "engine_started"))
	must(t, store.RecoverGatewayWork(ctx))
	manage(t, s, http.MethodPut, "/api/tool-evidence/settings", `{"enabled":false}`, http.StatusOK)
	ids, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	capture, phase, unknown := extractionContractPhase(t, store, qa)
	if !slices.Equal(checked, []string{"qa-entry"}) || !slices.Equal(ids, []string{"attempt"}) || capture != "saved" || phase != "succeeded" || unknown {
		t.Fatalf("retry reconciliation: checked=%v ids=%v capture=%s phase=%s unknown=%t", checked, ids, capture, phase, unknown)
	}
}

func TestToolEvidenceDefaultsEnabledWhenUnset(t *testing.T) {
	s, _, _ := testServer(t, nil)
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	dir := decodeRecMap(t, manage(t, s, http.MethodGet, "/api/projects", "", http.StatusOK))
	te, _ := dir["tool_evidence"].(map[string]any)
	if te["global_enabled"] != true || te["effective"] != true || te["source"] != "global" {
		t.Fatalf("unset global tool_evidence defaults = %#v, want global_enabled=true effective=true", te)
	}
	projects, _ := dir["projects"].([]any)
	if len(projects) != 1 {
		t.Fatalf("projects = %#v", projects)
	}
	pte, _ := projects[0].(map[string]any)["tool_evidence"].(map[string]any)
	if pte["global_enabled"] != true || pte["effective"] != true || pte["override"] != nil || pte["source"] != "global" {
		t.Fatalf("unset project tool_evidence defaults = %#v, want effective=true override=nil", pte)
	}
	// Automatic non-low-signal capture_trace is admitted without explicitly enabling the toggle.
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"default-on","kind":"capture_trace","content":{"origin_function":"Bash","method_params":{"command":"go test ./..."},"status":"success"}}`, http.StatusAccepted)
	if out["accepted"] != true || out["delivery_purpose"] != "tool_evidence" {
		t.Fatalf("default-on trace ingest = %#v", out)
	}
	// Explicit global disable still blocks automatic capture_trace.
	manage(t, s, http.MethodPut, "/api/tool-evidence/settings", `{"enabled":false}`, http.StatusOK)
	out = agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"default-on","kind":"capture_trace","content":{"origin_function":"Bash","method_params":{"command":"go test ./app"},"status":"success"}}`, http.StatusOK)
	if out["accepted"] != false || out["status"] != string(traceSkipPolicy) {
		t.Fatalf("explicitly disabled trace ingest = %#v", out)
	}
	// Project override can re-enable tool evidence while global is disabled.
	manage(t, s, http.MethodPut, "/api/projects/p/tool-evidence/settings", `{"enabled":true}`, http.StatusOK)
	out = agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"override-on","kind":"capture_trace","content":{"origin_function":"Bash","method_params":{"command":"go test ./core"},"status":"success"}}`, http.StatusAccepted)
	if out["accepted"] != true || out["delivery_purpose"] != "tool_evidence" {
		t.Fatalf("project override trace ingest = %#v", out)
	}
}
