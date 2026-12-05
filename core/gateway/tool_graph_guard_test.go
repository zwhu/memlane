package gateway

import (
	"context"
	"encoding/json"

	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestToolGraphGuardRejectsDocumentIngestMode(t *testing.T) {
	s, _, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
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

func assertRetainedArchiveOnlyTrace(t *testing.T, s *Server, store *domain.Store, id, original string) {
	t.Helper()
	_, err := s.Inbox().PruneSucceededPayloads(t.Context(), 0)
	must(t, err)
	var status, workPhase, purpose, archive, phase, phaseAt, archivedAt, eventAt, payload string
	must(t, store.DB().QueryRowContext(t.Context(), `SELECT status,extract_work_phase,delivery_purpose,archive_state,
	 capture_phase,capture_phase_at,archived_at,event_at,payload_json FROM capture_messages WHERE id=?`, id).
		Scan(&status, &workPhase, &purpose, &archive, &phase, &phaseAt, &archivedAt, &eventAt, &payload))
	if status != "succeeded" || workPhase != "not_required" || purpose != "archive_only" || archive != "available" ||
		(phase != "historical_unknown" && phase != "pending") || phaseAt == "" || archivedAt == "" || eventAt == "" || payload != original {
		t.Fatalf("trace archive after pruning: status=%s extraction=%s purpose=%s archive=%s capture=%s times=%q/%q/%q payload=%s",
			status, workPhase, purpose, archive, phase, phaseAt, archivedAt, eventAt, payload)
	}
}

func TestToolGraphGuardDeliversHistoricalDocumentWithoutExtraction(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-document",
		Kind: "document", PayloadJSON: `{"content":"Legacy document body","extract_mode":"tool_graph"}`,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	saved, err := store.GetInboxItem(ctx, item.ID)
	must(t, err)
	if !worked || saved.Status != "succeeded" || len(fake.ingest) != 1 || len(fake.extract) != 0 || len(fake.documents) != 1 {
		t.Fatalf("legacy document delivery: status=%s ingests=%d extracts=%d documents=%d", saved.Status, len(fake.ingest), len(fake.extract), len(fake.documents))
	}
}

type toolGraphPhaseEngine struct {
	*fakeEngine
	extractWithPhases func(engine.ExtractRequest) (engine.ExtractResult, error)
	proveCoverage     func(engine.ExtractRequest) []string
}

func (e *toolGraphPhaseEngine) Extract(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	return e.extractWithPhases(req)
}

func (e *toolGraphPhaseEngine) ConfirmSessionEntryCoverage(_ context.Context, req engine.ExtractRequest) ([]string, error) {
	return e.proveCoverage(req), nil
}

func TestToolGraphGuardRetryReconcilesArchivedImmediateTrace(t *testing.T) {
	var checked []string
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Engine = &toolGraphPhaseEngine{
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
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	ids, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	capture, phase, unknown := extractionContractPhase(t, store, qa)
	if !slices.Equal(checked, []string{"qa-entry"}) || !slices.Equal(ids, []string{"attempt"}) || capture != "saved" || phase != "succeeded" || unknown {
		t.Fatalf("retry reconciliation: checked=%v ids=%v capture=%s phase=%s unknown=%t", checked, ids, capture, phase, unknown)
	}
}

func TestToolGraphGuardKeepsManualPreviewAndStartWhenDisabled(t *testing.T) {
	eng := &toolGraphTestEngine{
		previewRes: engine.ToolGraphPreviewResult{OK: true, SessionCount: 1, ToolSteps: 1,
			Sessions: []engine.ToolGraphSessionPreview{{SessionID: "cached", Pending: 1, Total: 1}}},
		extractDone: make(chan engine.ExtractRequest, 1),
	}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(record_kind,dataset_id,session_id,status)
	 VALUES('session','ds','cached','active')`)
	must(t, err)
	const path = "/v1/projects/p/tool-graph"
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	preview := decodeRecMap(t, manage(t, s, http.MethodGet, path+"/preview", "", http.StatusOK))
	token, _ := preview["review_token"].(string)
	if token == "" || preview["tool_steps"] != float64(1) {
		t.Fatalf("manual tool graph preview unavailable: %v", preview)
	}
	manage(t, s, http.MethodPost, path, `{"operation_id":"manual","review_token":"`+token+`"}`, http.StatusOK)
	select {
	case req := <-eng.extractDone:
		if req.Mode != engine.ExtractModeToolGraph || len(req.SessionIDs) != 1 || req.SessionIDs[0] != "cached" {
			t.Fatalf("manual tool graph extract: %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manual request never dispatched")
	}
}

func TestToolGraphGuardPreservesEnabledCrossHostOwnerConflict(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
	 (id,dataset_id,project_id,session_id,kind,agent_id,user_id,status,capture_phase,receipt_status,entry_id)
	 VALUES ('owner','ds','p','shared','capture_trace','other-host','other-user','succeeded','saved','saved','owner-entry')`)
	must(t, err)
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"shared","message_id":"read",
	 "kind":"capture_trace","content":{"origin_function":"apply_patch","method_params":{"path":"first.go"}}}`, http.StatusAccepted)
	_, err = store.DB().ExecContext(ctx, `UPDATE conversation SET payload_json=json_set(payload_json,'$.extract_mode','tool_graph') WHERE capture_key=?`, out["capture_key"])
	must(t, err)
	processExpectedInboxWork(t, s)
	var status, lastError string
	must(t, store.DB().QueryRowContext(ctx, `SELECT status,last_error FROM capture_messages WHERE capture_key=?`, out["capture_key"]).Scan(&status, &lastError))
	if status != "failed" || lastError != "engine_session_scope_requires_review" || len(fake.ingest) != 0 || len(fake.extract) != 0 {
		t.Fatalf("cross-host trace: status=%s error=%q ingest=%d extract=%d", status, lastError, len(fake.ingest), len(fake.extract))
	}
}

func TestToolGraphGuardManualBatchesStillRunWhileDisabled(t *testing.T) {
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	review := engine.ToolGraphSessionPreview{SessionID: "cached", Total: 1, Pending: 1, Prefix: "one"}
	eng.preview = func(engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		return engine.ToolGraphPreviewResult{OK: true, SessionCount: 1, ToolSteps: 1,
			Sessions: []engine.ToolGraphSessionPreview{review}}, nil
	}
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		if req.BeforeStart != nil {
			t.Error("manual batch received the automatic policy guard")
		}
		return graphGuardTestBatch(req, 1), nil
	}
	_, err := store.DB().ExecContext(t.Context(), `INSERT INTO conversation(record_kind,dataset_id,session_id,status)
	 VALUES('session','ds','cached','active')`)
	must(t, err)
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	const path = "/v1/projects/p/tool-graph"
	preview := decodeRecMap(t, manage(t, s, http.MethodGet, path+"/preview", "", http.StatusOK))
	token, _ := preview["review_token"].(string)
	if token == "" {
		t.Fatalf("manual review unavailable: %v", preview)
	}
	manage(t, s, http.MethodPost, path, `{"operation_id":"manual-batch","review_token":"`+token+`"}`, http.StatusOK)
	job := awaitToolGraphStatus(t, store, "manual-batch", "completed")
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(job.PayloadJSON), &payload))
	if len(payload.BatchReceipts) != 1 || payload.BatchReceipts[0].Result.Outcome != "completed" {
		t.Fatalf("manual batch receipt: %s", job.PayloadJSON)
	}
}

func graphGuardTestBatch(req engine.ToolGraphBatchRequest, end int) engine.ToolGraphBatchResult {
	res := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID}
	if req.Action == "prepare" {
		res.Outcome = "prepared"
		res.DocumentID = fmt.Sprintf("graph-%d", end)
		res.Batch = &engine.ToolGraphBatch{SessionID: req.Review.SessionID, Start: req.Start, End: end,
			DocumentID: res.DocumentID, ContentSHA256: "sha", ContentMD5: "md5"}
	} else {
		res.Outcome, res.DocumentID, res.WatermarkConfirmed = "completed", req.Batch.DocumentID, true
	}
	return res
}

func readGraphGuardTestJob(t *testing.T, store *domain.Store) (domain.ToolGraphJob, toolGraphJobPayload) {
	t.Helper()
	jobs, err := store.ListToolGraphJobs(t.Context(), toolGraphJobScopeControl)
	must(t, err)
	if len(jobs) != 1 {
		t.Fatalf("want one tool graph job: %+v", jobs)
	}
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(jobs[0].PayloadJSON), &payload))
	return jobs[0], payload
}
