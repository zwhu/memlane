package gateway

import (
	"context"
	"encoding/json"
	"errors"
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

func TestToolGraphGuardSkipsHistoricalInboxWhenDisabled(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	const original = `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-graph",
		Kind: "capture_trace", PayloadJSON: original,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 0 || len(fake.extract) != 0 || s.Inbox().inExtractBackoff() {
		t.Fatalf("legacy job was not skipped: worked=%t ingests=%d extracts=%d", worked, len(fake.ingest), len(fake.extract))
	}
	assertRetainedArchiveOnlyTrace(t, s, store, item.ID, original)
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

func TestToolGraphGuardArchivesClaimedFirstToolTrace(t *testing.T) {
	for _, requeue := range []bool{false, true} {
		t.Run(fmt.Sprintf("requeue_and_reenable=%t", requeue), func(t *testing.T) {
			s, store, fake := testServer(t, nil)
			ctx := t.Context()
			manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"first-tool","message_id":"read-1",
			 "kind":"capture_trace","content":{"origin_function":"apply_patch","method_params":{"path":"first.go"}}}`, http.StatusAccepted)
			if out["delivery_purpose"] != "tool_evidence" {
				t.Fatalf("expected first tool evidence before Stop: %v", out)
			}
			item, err := store.ClaimNextInboxItem(ctx)
			must(t, err)
			if item.Status != "processing" {
				t.Fatalf("expected claimed trace: %+v", item)
			}
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
			if requeue {
				must(t, store.RequeueInboxItem(ctx, item.ID))
				manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":true}`, http.StatusOK)
				processExpectedInboxWork(t, s)
			} else {
				worked, err := s.Inbox().finishInboxItem(ctx, item, false)
				must(t, err)
				if !worked {
					t.Fatal("claimed trace did not finish")
				}
			}
			inbox, err := s.Inbox().Summary(ctx, "p")
			must(t, err)
			if inbox.Failed != 0 || len(fake.ingest) != 0 || len(fake.extract) != 0 {
				t.Fatalf("archive-only trace performed engine work: failed=%d ingests=%d extracts=%d", inbox.Failed, len(fake.ingest), len(fake.extract))
			}
			assertRetainedArchiveOnlyTrace(t, s, store, item.ID, item.PayloadJSON)
		})
	}
}

func TestToolGraphGuardHistoricalInboxCanFinishIfDisabledBeforeExtractionClaim(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-graph",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`,
	})
	must(t, err)
	item, err := store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "already-ingested", ""))
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	items, published, err := runImmediateCaptureExtractionWithPublished(ctx, store, s.cfg.Engine,
		[]domain.CaptureInboxItem{item}, engine.ExtractRequest{Mode: engine.ExtractModeToolGraph}, false)
	must(t, err)
	if len(items) != 1 || published || len(fake.extract) != 0 {
		t.Fatalf("archive-only legacy item did not finish cleanly: items=%v published=%t calls=%d", items, published, len(fake.extract))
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

func TestToolGraphGuardDoesNotRestoreRevokedDocumentIntent(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		fake := cfg.Engine.(*fakeEngine)
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: fake}
		cfg.Projector = fake
	})
	ctx := t.Context()
	trace, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-trace",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`,
	})
	must(t, err)
	doc, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-document",
		Kind: "document", PayloadJSON: `{"content":"Legacy document body","extract_mode":"tool_graph"}`,
	})
	must(t, err)
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":true}`, http.StatusOK)
	assertRetainedArchiveOnlyTrace(t, s, store, trace.ID, trace.PayloadJSON)
	var purpose, phase string
	must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase FROM capture_messages WHERE id=?`, doc.ID).Scan(&purpose, &phase))
	queued, err := store.GetInboxItem(ctx, doc.ID)
	must(t, err)
	if queued.Status != "pending" || purpose != "archive_only" || phase != "not_required" {
		t.Fatalf("revoked document lost delivery or retained extraction: status=%s purpose=%s phase=%s", queued.Status, purpose, phase)
	}
	processExpectedInboxWork(t, s)
	saved, err := store.GetInboxItem(ctx, doc.ID)
	must(t, err)
	docID, err := store.CaptureDocumentID(ctx, doc.ID)
	must(t, err)
	var published bool
	must(t, store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_docs WHERE dataset_id='ds' AND doc_id=?)`, docID).Scan(&published))
	if saved.Status != "succeeded" || len(fake.ingest) != 1 || len(fake.documents) != 1 ||
		len(fake.extract) != 0 || !published {
		t.Fatalf("revoked document did not finish delivery: status=%s ingests=%d docs=%d extracts=%d catalog=%t",
			saved.Status, len(fake.ingest), len(fake.documents), len(fake.extract), published)
	}
}

func TestToolGraphGuardFinalizesRecoveredExtractionReceipt(t *testing.T) {
	for _, kind := range []engine.IngestKind{engine.IngestKindCaptureTrace, engine.IngestKindDocument} {
		t.Run(string(kind), func(t *testing.T) {
			projector := &fakeCatalogProjector{}
			s, store, fake := testServer(t, func(cfg *Config) {
				cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
				cfg.Projector = projector
			})
			ctx := t.Context()
			content := `{"origin_function":"Read"}`
			var docID string
			if kind == engine.IngestKindDocument {
				content, docID = `"Legacy document body"`, "engine-id"
			}
			_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
				CaptureKey: "recover-graph", DatasetID: "ds", UserID: "agent", SessionID: "legacy",
				MessageID: "recover-graph", PayloadSHA256: "digest", EntryType: string(kind),
			})
			must(t, err)
			_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
				ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "recover-graph",
				Kind: string(kind), CaptureKey: "recover-graph", PayloadJSON: `{"content":` + content + `,"extract_mode":"tool_graph"}`,
			})
			must(t, err)
			item, err := store.ClaimNextInboxItem(ctx)
			must(t, err)
			must(t, store.ConfirmCaptureStored(ctx, item, "engine-id", docID))
			job, err := store.ClaimMessageExtraction(ctx, []domain.CaptureInboxItem{item})
			must(t, err)
			must(t, store.BeginSessionExtractionRequest(ctx, job))
			must(t, store.MarkSessionExtractionDispatched(ctx, job))
			ok, err := store.CompleteExtractionWithCatalog(ctx, job, "succeeded", "", "engine-run", []string{"engine-id"}, false)
			must(t, err)
			if !ok {
				t.Fatal("setup did not commit extraction receipt")
			}
			inbox, active, err := store.RecoverStaleProcessing(ctx)
			must(t, err)
			if inbox != 1 || active != 0 {
				t.Fatalf("recovery: inbox=%d active extractions=%d", inbox, active)
			}
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
			processExpectedInboxWork(t, s)
			var status, phase, attempt, runID string
			must(t, store.DB().QueryRowContext(ctx, `SELECT status,extract_work_phase,extract_attempt_id,extract_engine_run_id
			 FROM capture_messages WHERE id=?`, item.ID).Scan(&status, &phase, &attempt, &runID))
			wantSyncs := 0
			if kind == engine.IngestKindDocument {
				wantSyncs = 1
			}
			if status != "succeeded" || phase != "succeeded" || attempt != job.AttemptID || runID != "engine-run" ||
				len(fake.ingest) != 0 || len(fake.extract) != 0 || projector.calls != wantSyncs {
				t.Fatalf("recovered receipt: status=%s phase=%s attempt=%s run=%s ingests=%d extracts=%d catalog=%d",
					status, phase, attempt, runID, len(fake.ingest), len(fake.extract), projector.calls)
			}
		})
	}
}

func TestToolGraphGuardQueuedMCPTraceGetsSavedReceipt(t *testing.T) {
	const original = `{"method_params":{"path":"queued-remember.go"},"origin_function":"Read"}`
	copies := map[string]string{}
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	eng.ingestFn = func(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		if req.Kind != engine.IngestKindCaptureTrace {
			return engine.IngestResult{}, fmt.Errorf("unexpected ingest kind %q", req.Kind)
		}
		raw, err := json.Marshal(req.Content)
		if err != nil {
			return engine.IngestResult{}, err
		}
		copies["raw-engine-entry"] = string(raw)
		return engine.IngestResult{OK: true, EntryID: "raw-engine-entry"}, nil
	}
	s, store, handler, token := setupMCPGateway(t, true, eng)
	ctx := t.Context()
	agent := domain.Agent{ID: "agent-a"}
	s.generationMu.Lock()
	reply, toolErr := func() (map[string]any, string) {
		defer s.generationMu.Unlock()
		return callMCPTool(t, handler, token, "remember", map[string]any{
			"project_id": "p", "kind": "capture_trace", "idempotency_key": "remember-trace", "content": original,
		})
	}()
	taskID, _ := reply["task_id"].(string)
	if toolErr != "" || reply["status"] != "queued" || reply["saved"] != false || taskID == "" || len(copies) != 0 {
		t.Fatalf("remember did not queue during switch: %+v (%s)", reply, toolErr)
	}
	off := false
	must(t, store.UpdateToolGraphSettings(ctx, "", &off, "off"))
	before, err := s.MCPRememberService().LookupTask(ctx, agent, taskID)
	must(t, err)
	if before.Saved || before.Status != "pending" || before.EntryID != "" {
		t.Fatalf("undelivered task reported success: %+v", before)
	}
	// A legacy success status paired with a pending receipt must report saved=false.
	_, err = store.DB().ExecContext(ctx, `UPDATE conversation SET status='succeeded' WHERE id=?`, taskID)
	must(t, err)
	legacy, err := s.MCPRememberService().LookupTask(ctx, agent, taskID)
	must(t, err)
	if legacy.Status != "succeeded" || legacy.Saved {
		t.Fatalf("receiptless success reported saved: %+v", legacy)
	}
	_, err = store.DB().ExecContext(ctx, `UPDATE conversation SET status='pending' WHERE id=?`, taskID)
	must(t, err)
	processExpectedInboxWork(t, s)
	after, err := s.MCPRememberService().LookupTask(ctx, agent, taskID)
	must(t, err)
	receipt, err := store.GetCaptureReceipt(ctx, "remember-trace")
	must(t, err)
	pruned, err := s.Inbox().PruneSucceededPayloads(ctx, 0)
	must(t, err)
	if after.Status != "succeeded" || !after.Saved || after.EntryID != "raw-engine-entry" ||
		receipt.Status != "saved" || receipt.EntryID != after.EntryID || pruned != 0 ||
		len(copies) != 1 || copies[after.EntryID] != original || len(eng.extract) != 0 {
		t.Fatalf("remember delivery: status=%+v receipt=%+v pruned=%d copies=%v extracts=%d",
			after, receipt, pruned, copies, len(eng.extract))
	}
	var archiveState, payloadJSON string
	must(t, store.DB().QueryRowContext(ctx, `SELECT archive_state,payload_json FROM capture_messages WHERE id=?`, taskID).
		Scan(&archiveState, &payloadJSON))
	var payload mcpInboxPayload
	must(t, json.Unmarshal([]byte(payloadJSON), &payload))
	if archiveState != "available" || string(payload.Content) != original {
		t.Fatalf("remember archive after pruning: state=%q content=%s, want state=available content=%s",
			archiveState, payload.Content, original)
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

func seedToolGraphGuardQA(t *testing.T, s *Server, store *domain.Store) (traceEntry string, qa domain.CaptureInboxItem) {
	t.Helper()
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	trace := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"mixed","message_id":"trace",
	 "kind":"capture_trace","content":{"origin_function":"apply_patch","method_params":{"path":"tool.go"}}}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	receipt, err := store.GetCaptureReceipt(ctx, trace["capture_key"].(string))
	must(t, err)
	captureCompletedQA(t, s, "p", "mixed", "qa")
	qa, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	var payload inboxPayload
	must(t, json.Unmarshal([]byte(qa.PayloadJSON), &payload))
	_, err = s.Inbox().ingestInboxItem(ctx, qa, payload, false)
	must(t, err)
	return receipt.EntryID, qa
}

func TestToolGraphGuardImmediateQAReclaimsAfterScopeRevocation(t *testing.T) {
	var eng *toolGraphPhaseEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &toolGraphPhaseEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := t.Context()
	trace, qa := seedToolGraphGuardQA(t, s, store)
	receipt, err := store.GetCaptureReceipt(ctx, qa.CaptureKey)
	must(t, err)
	var attempts, calls int
	var revokedAttempt string
	eng.extractWithPhases = func(req engine.ExtractRequest) (engine.ExtractResult, error) {
		attempts++
		must(t, req.OnDispatched())
		must(t, req.OnEnginePhase("engine_waiting"))
		if attempts == 1 {
			revokedAttempt = req.AttemptID
			if !slices.Contains(req.ExpectedEntryIDs, trace) || !slices.Contains(req.ExpectedEntryIDs, receipt.EntryID) {
				t.Fatalf("expected mixed first attempt: %+v", req.ExpectedEntryIDs)
			}
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":true}`, http.StatusOK)
			err := req.OnEnginePhase("engine_started")
			if !errors.Is(err, domain.ErrToolGraphScopeRevoked) {
				t.Fatalf("re-enabled settings restored a revoked pinned trace: %v", err)
			}
			return engine.ExtractResult{}, fmt.Errorf("native phase callback: %w", err)
		}
		if !slices.Equal(req.ExpectedEntryIDs, []string{receipt.EntryID}) || req.AttemptID == revokedAttempt {
			t.Fatalf("retry did not claim a new QA-only attempt: %+v", req)
		}
		must(t, req.OnEnginePhase("engine_started"))
		calls++
		return engine.ExtractResult{OK: true, PipelineRunID: "qa-only", CoveredEntryIDs: req.ExpectedEntryIDs}, nil
	}
	worked, err := s.Inbox().finishInboxItem(ctx, qa, false)
	must(t, err)
	saved, err := store.GetInboxItem(ctx, qa.ID)
	must(t, err)
	phase, err := store.MessageExtractionOutcome(ctx, qa)
	must(t, err)
	if !worked || saved.Status != "succeeded" || phase != "succeeded" || attempts != 2 || calls != 1 || s.Inbox().inExtractBackoff() {
		t.Fatalf("immediate QA: worked=%t status=%s phase=%s attempts=%d completer calls=%d", worked, saved.Status, phase, attempts, calls)
	}
	var purpose, tracePhase, batch, attempt string
	must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase,extract_batch_id,extract_attempt_id
	 FROM capture_messages WHERE entry_id=?`, trace).Scan(&purpose, &tracePhase, &batch, &attempt))
	if purpose != "archive_only" || tracePhase != "not_required" || batch != "" || attempt != "" {
		t.Fatalf("trace still attached: %s %s %q %q", purpose, tracePhase, batch, attempt)
	}
}

func TestToolGraphGuardSessionFlushRequeuesRevokedScopeWithoutBackoff(t *testing.T) {
	var eng *toolGraphPhaseEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &toolGraphPhaseEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := t.Context()
	trace, qa := seedToolGraphGuardQA(t, s, store)
	must(t, store.MarkInboxSucceeded(ctx, qa.ID))
	_, queued, err := store.EnqueueSessionFlushJob(ctx, "p", "ds", "mixed")
	must(t, err)
	if !queued {
		t.Fatal("QA session was not queued")
	}
	job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	var calls int
	eng.extractWithPhases = func(req engine.ExtractRequest) (engine.ExtractResult, error) {
		must(t, req.OnDispatched())
		must(t, req.OnEnginePhase("engine_waiting"))
		if req.AttemptID == job.AttemptID {
			if !slices.Contains(req.ExpectedEntryIDs, trace) {
				t.Fatal("trace was omitted before the policy changed")
			}
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
			err := req.OnEnginePhase("engine_started")
			if !errors.Is(err, domain.ErrToolGraphScopeRevoked) {
				t.Fatalf("expected revocation: %v", err)
			}
			return engine.ExtractResult{}, err
		}
		must(t, req.OnEnginePhase("engine_started"))
		calls++
		receipt, err := store.GetCaptureReceipt(ctx, qa.CaptureKey)
		must(t, err)
		if !slices.Equal(req.ExpectedEntryIDs, []string{receipt.EntryID}) {
			t.Fatalf("requeued attempt scope: %v", req.ExpectedEntryIDs)
		}
		return engine.ExtractResult{OK: true, CoveredEntryIDs: req.ExpectedEntryIDs}, nil
	}
	worked, err := s.Inbox().FinishSessionFlushJob(ctx, job)
	must(t, err)
	var phase, attempt string
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_attempt_id FROM capture_messages WHERE id=?`, qa.ID).Scan(&phase, &attempt))
	if !worked || s.Inbox().inExtractBackoff() || phase != "queued" || attempt != "" || calls != 0 {
		t.Fatalf("revoked flush: worked=%t phase=%s attempt=%q completer calls=%d", worked, phase, attempt, calls)
	}
	processExpectedInboxWork(t, s)
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_work_phase FROM capture_messages WHERE id=?`, qa.ID).Scan(&phase))
	if phase != "succeeded" || calls != 1 {
		t.Fatalf("requeued flush: phase=%s completer calls=%d", phase, calls)
	}
}

func TestToolGraphGuardRetryReconcilesArchivedImmediateTrace(t *testing.T) {
	var eng *toolGraphPhaseEngine
	var extracts int
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &toolGraphPhaseEngine{fakeEngine: cfg.Engine.(*fakeEngine),
			extractWithPhases: func(engine.ExtractRequest) (engine.ExtractResult, error) {
				extracts++
				return engine.ExtractResult{}, errors.New("reconciliation must not extract again")
			},
		}
		cfg.Engine = eng
	})
	ctx := t.Context()
	trace, qa := seedToolGraphGuardQA(t, s, store)
	job, err := store.ClaimMessageExtraction(ctx, []domain.CaptureInboxItem{qa})
	must(t, err)
	if !slices.Equal(job.ToolEvidenceIDs, []string{trace}) {
		t.Fatalf("immediate extraction did not pin evidence: %+v", job)
	}
	hasWork, err := store.BeginSessionExtractionAttempt(ctx, &job)
	must(t, err)
	if !hasWork {
		t.Fatal("attempt did not start")
	}
	must(t, store.MarkSessionExtractionDispatched(ctx, job))
	must(t, store.MarkSessionExtractionEnginePhase(ctx, job, "engine_started"))
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	_, recovered, err := store.RecoverStaleProcessing(ctx)
	must(t, err)
	if recovered != 2 {
		t.Fatalf("recovered %d extraction members", recovered)
	}
	var proved []string
	eng.proveCoverage = func(req engine.ExtractRequest) []string {
		if req.Mode != engine.ExtractModeSessions || req.Scope.DatasetID != "ds" || !slices.Equal(req.SessionIDs, []string{"mixed"}) {
			t.Fatalf("incorrect reconciliation scope: %+v", req)
		}
		proved = append(proved, req.ExpectedEntryIDs...)
		return req.ExpectedEntryIDs
	}
	retried, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	var purpose, phase, status string
	var unknown bool
	must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase,status,extract_result_unknown
	 FROM capture_messages WHERE entry_id=?`, trace).Scan(&purpose, &phase, &status, &unknown))
	if len(proved) != 2 || !slices.Contains(proved, trace) || !slices.Equal(retried, []string{job.ID, job.ID, "catalog:ds"}) ||
		purpose != "archive_only" || phase != "succeeded" || status != "succeeded" || unknown || extracts != 0 {
		t.Fatalf("trace reconciliation: checked=%v results=%v purpose=%s phase=%s status=%s unknown=%t", proved, retried, purpose, phase, status, unknown)
	}
}

func TestToolGraphGuardQueuedBatchPassesArchiveExclusions(t *testing.T) {
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,kind,delivery_purpose,entry_id,status)
	 VALUES ('old','p','ds','s','capture_trace','tool_evidence','archived-entry','succeeded'),
	        ('fresh','p','ds','s','capture_trace','','authorized-entry','succeeded'),
	        ('other','p','ds','other','capture_trace','archive_only','other-entry','succeeded')`)
	must(t, err)
	req := engine.ExtractRequest{Mode: engine.ExtractModeToolGraph, Scope: engine.Scope{DatasetID: "ds"},
		SessionIDs: []string{"s"}, ExpectedEntryIDs: []string{"authorized-entry"}}
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	if _, err := s.runQueuedToolGraph(ctx, "p", req, eng); !errors.Is(err, errExtractionSkippedNoEntries) {
		t.Fatalf("disabled setting returned %v", err)
	}
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":true}`, http.StatusOK)
	var actions []string
	covered := false
	review := engine.ToolGraphSessionPreview{SessionID: "s", Total: 1, Pending: 1, Prefix: "authorized-prefix"}
	wantExclusions := []string{"archived-entry"}
	eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		actions = append(actions, "preview")
		if !slices.Equal(req.ExcludedEntryIDs, wantExclusions) || !slices.Equal(req.ExpectedEntryIDs, []string{"authorized-entry"}) {
			t.Fatalf("preview received wrong archive or entry scope: %+v", req)
		}
		result := engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{review},
			EntryCoverage: map[string]bool{"authorized-entry": covered}}
		if covered {
			result.CoveredReviewed = []engine.ToolGraphSessionPreview{{SessionID: "s", Total: 1, Persisted: 1, Prefix: review.Prefix}}
		}
		return result, nil
	}
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		actions = append(actions, req.Action)
		if !slices.Equal(req.ExcludedEntryIDs, wantExclusions) || req.Review != review {
			t.Fatalf("batch received different scope: %+v", req)
		}
		result := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID, DocumentID: "graph-doc"}
		switch req.Action {
		case "prepare":
			result.Outcome = "prepared"
			result.Batch = &engine.ToolGraphBatch{SessionID: "s", End: 1, Prefix: review.Prefix,
				DocumentID: result.DocumentID, ContentSHA256: "sha", ContentMD5: "md5"}
		case "run":
			covered = true
			result.Outcome, result.WatermarkConfirmed, result.Skipped = "completed", true, true
		default:
			t.Fatalf("unexpected graph batch action %s", req.Action)
		}
		return result, nil
	}
	result, err := s.runQueuedToolGraph(ctx, "p", req, eng)
	must(t, err)
	if !result.OK || !slices.Equal(result.CoveredEntryIDs, req.ExpectedEntryIDs) ||
		!slices.Equal(actions, []string{"preview", "prepare", "run", "preview"}) {
		t.Fatalf("queued graph: result=%+v actions=%v", result, actions)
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

func TestToolGraphGuardEmptySessionDoesNotDispatchOrBackOff(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,kind,status,extract_batch_id,extract_work_phase,extract_target)
	 VALUES('anchor','p','ds','empty','capture_qa','succeeded','flush:empty','queued','session_end')`)
	must(t, err)
	job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	worked, err := s.Inbox().FinishSessionFlushJob(ctx, job)
	must(t, err)
	if !worked || len(fake.extract) != 0 || s.Inbox().inExtractBackoff() {
		t.Fatalf("empty session left active or extracted: worked=%t calls=%d", worked, len(fake.extract))
	}
}

func TestToolGraphGuardArchivesFirstTraceRevokedBeforeOwnerSelection(t *testing.T) {
	for _, mode := range []captureExtractMode{captureExtractDefault, captureExtractToolGraph} {
		t.Run(string(mode), func(t *testing.T) {
			s, store, fake := testServer(t, func(cfg *Config) {
				cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
			})
			ctx := t.Context()
			manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"first-tool","message_id":"read",
			 "kind":"capture_trace","content":{"origin_function":"apply_patch","method_params":{"path":"first.go"}}}`, http.StatusAccepted)
			if out["delivery_purpose"] != "tool_evidence" {
				t.Fatalf("expected first tool evidence: %v", out)
			}
			_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET payload_json=json_set(payload_json,'$.extract_mode',?) WHERE capture_key=?`,
				mode, out["capture_key"])
			must(t, err)
			item, err := store.ClaimNextInboxItem(ctx)
			must(t, err)
			var payload inboxPayload
			must(t, json.Unmarshal([]byte(item.PayloadJSON), &payload))
			allowed, err := store.InboxToolGraphExtractionAllowed(ctx, item)
			must(t, err)
			if !allowed {
				t.Fatal("first trace did not pass the initial settings check")
			}
			// Split at the delivery boundary to make this interleaving deterministic.
			manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
			docID, err := s.Inbox().ingestInboxItem(ctx, item, payload, false)
			if err != nil || docID != "" {
				t.Fatalf("revoked first trace returned document=%q error=%v", docID, err)
			}
			if len(fake.ingest) != 0 || len(fake.extract) != 0 {
				t.Fatalf("revoked trace did engine work: ingest=%d extract=%d", len(fake.ingest), len(fake.extract))
			}
			assertRetainedArchiveOnlyTrace(t, s, store, item.ID, item.PayloadJSON)
			var lastError string
			must(t, store.DB().QueryRowContext(ctx, `SELECT last_error FROM capture_messages WHERE id=?`, item.ID).Scan(&lastError))
			if lastError != "" {
				t.Fatalf("archived trace recorded an error: %s", lastError)
			}
		})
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

func TestToolGraphGuardSessionEndDetachesLegacySavedTrace(t *testing.T) {
	for _, withQA := range []bool{false, true} {
		t.Run(fmt.Sprintf("with_qa=%t", withQA), func(t *testing.T) {
			var eng *toolGraphPhaseEngine
			s, store, _ := testServer(t, func(cfg *Config) {
				eng = &toolGraphPhaseEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
				cfg.Engine = eng
			})
			ctx := t.Context()
			_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,agent_id,kind,entry_id,status,capture_phase,receipt_status,extract_work_phase,payload_json)
	 VALUES ('legacy','p','ds','s','agent','capture_trace','legacy-entry','succeeded','saved','saved','not_required','{"extract_mode":"default"}')`)
			must(t, err)
			flush, queued, err := store.EnqueueSessionFlushJob(ctx, "p", "ds", "s")
			must(t, err)
			if !queued {
				t.Fatal("legacy trace was not queued at session end")
			}
			wantEntries := []string{"legacy-entry"}
			if withQA {
				// Session end adds a single row. Seed a sibling already queued in
				// that batch to exercise mixed persisted membership.
				_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
		 (id,project_id,dataset_id,session_id,agent_id,kind,entry_id,status,capture_phase,receipt_status,
		  extract_work_phase,extract_batch_id,extract_target)
		 VALUES ('qa','p','ds','s','agent','capture_qa','qa-entry','succeeded','saved','saved','queued',?,'session_end')`, flush.ID)
				must(t, err)
				wantEntries = append(wantEntries, "qa-entry")
			}
			job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
			must(t, err)
			if len(job.ToolEvidenceIDs) != 0 {
				t.Fatalf("legacy trace appeared in ToolEvidenceIDs: %v", job.ToolEvidenceIDs)
			}
			var calls int
			var startErr error
			eng.extractWithPhases = func(req engine.ExtractRequest) (engine.ExtractResult, error) {
				if !slices.Equal(req.ExpectedEntryIDs, wantEntries) {
					t.Fatalf("unexpected initial scope: %v", req.ExpectedEntryIDs)
				}
				must(t, req.OnDispatched())
				must(t, req.OnEnginePhase("engine_waiting"))
				manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
				startErr = req.OnEnginePhase("engine_started")
				if startErr != nil {
					return engine.ExtractResult{}, startErr
				}
				calls++
				return engine.ExtractResult{OK: true, CoveredEntryIDs: req.ExpectedEntryIDs}, nil
			}
			worked, err := s.Inbox().FinishSessionFlushJob(ctx, job)
			must(t, err)
			var purpose, phase, batch, attempt, receipt string
			must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase,extract_batch_id,extract_attempt_id,receipt_status
	 FROM capture_messages WHERE id='legacy'`).Scan(&purpose, &phase, &batch, &attempt, &receipt))
			if !worked || !errors.Is(startErr, domain.ErrToolGraphScopeRevoked) || calls != 0 || purpose != "archive_only" ||
				phase != "not_required" || batch != "" || attempt != "" || receipt != "saved" {
				t.Fatalf("revoked session end: worked=%t start=%v calls=%d purpose=%s phase=%s batch=%q attempt=%q receipt=%s",
					worked, startErr, calls, purpose, phase, batch, attempt, receipt)
			}
			if withQA {
				must(t, store.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_attempt_id FROM capture_messages WHERE id='qa'`).Scan(&phase, &attempt))
				if phase != "queued" || attempt != "" {
					t.Fatalf("sibling QA did not requeue: phase=%s attempt=%q", phase, attempt)
				}
			}
		})
	}
}

func TestToolGraphGuardRevokesLegacyDocumentAfterPreview(t *testing.T) {
	eng := &journalToolGraphTestEngine{}
	projector := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine, cfg.Projector = eng, projector })
	ctx := t.Context()
	const body = "Legacy document body"
	eng.documents = make(map[string]engine.Item)
	eng.common = make(map[string]domain.CatalogDoc)
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", SessionID: "s",
		AgentID: "agent", MessageID: "legacy-doc", Kind: "document",
		PayloadJSON: `{"content":"Legacy document body","extract_mode":"tool_graph"}`})
	must(t, err)
	review := engine.ToolGraphSessionPreview{SessionID: "s", Total: 1, Pending: 1, Prefix: "one"}
	eng.preview = func(engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
		return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{review}}, nil
	}
	var actions []string
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		actions = append(actions, req.Action)
		return graphGuardTestBatch(req, 1), nil
	}
	processExpectedInboxWork(t, s)
	job, payload := readGraphGuardTestJob(t, store)
	saved, err := store.GetInboxItem(ctx, item.ID)
	must(t, err)
	docID, err := store.CaptureDocumentID(ctx, item.ID)
	must(t, err)
	if saved.Status != "succeeded" || eng.documents[docID].Content != body || len(projector.calls) == 0 ||
		job.Status != "cancelled" || job.ErrorCode != "" || payload.CurrentBatch != nil ||
		len(payload.BatchReceipts) != 0 || len(actions) != 0 || len(eng.extract) != 0 {
		t.Fatalf("revoked document: inbox=%s document=%q catalog snapshots=%d job=%+v actions=%v",
			saved.Status, eng.documents[docID].Content, len(projector.calls), job, actions)
	}
}

func TestToolGraphGuardPreservesCompletedBatchWhenNextBatchIsRevoked(t *testing.T) {
	for _, disable := range []string{"tool_graph_off", "attempt_archived", "exclusions_changed", "expected_entry_covered"} {
		t.Run(disable, func(t *testing.T) {
			eng := &journalToolGraphTestEngine{}
			var projectorsCalled int
			projector := &wave3aRecordingProjector{onCall: func(_ []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
				if !opts.SessionsOnly {
					projectorsCalled++
				}
				return &engine.CatalogSnapshot{}, nil
			}}
			s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine, cfg.Projector = eng, projector })
			ctx := t.Context()
			kind, content := "capture_trace", `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
			if disable == "attempt_archived" {
				kind, content = "document", `{"content":"Legacy document","extract_mode":"tool_graph"}`
				eng.documents = make(map[string]engine.Item)
				eng.common = make(map[string]domain.CatalogDoc)
			}
			item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", SessionID: "s",
				AgentID: "agent", MessageID: "legacy", Kind: kind, PayloadJSON: content})
			must(t, err)
			review := engine.ToolGraphSessionPreview{SessionID: "s", Total: 2, Pending: 2, Prefix: "both"}
			var covered bool
			eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
				res := engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{review}}
				if len(req.ExpectedEntryIDs) > 0 {
					res.EntryCoverage = map[string]bool{req.ExpectedEntryIDs[0]: covered}
				}
				return res, nil
			}
			var actions []string
			eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
				actions = append(actions, req.Action)
				res := graphGuardTestBatch(req, req.Start+1)
				if req.Action == "run" && req.Start == 0 {
					switch disable {
					case "tool_graph_off", "expected_entry_covered":
						covered = disable == "expected_entry_covered"
						manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
					case "attempt_archived":
						// Re-enabling does not restore the revoked document attempt.
						manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
						manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":true}`, http.StatusOK)
					case "exclusions_changed":
						_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
						 (id,project_id,dataset_id,session_id,kind,delivery_purpose,entry_id,status)
						 VALUES ('old','p','ds','s','capture_trace','archive_only','other-entry','succeeded')`)
						must(t, err)
					}
				}
				return res, nil
			}
			manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			processExpectedInboxWork(t, s)
			job, payload := readGraphGuardTestJob(t, store)
			saved, err := store.GetInboxItem(ctx, item.ID)
			must(t, err)
			phase, err := store.MessageExtractionOutcome(ctx, saved)
			must(t, err)
			wantPhase := "not_required"
			if covered {
				wantPhase = "succeeded"
			}
			if job.Status != "cancelled" || job.ErrorCode != "" || payload.CurrentBatch != nil ||
				len(payload.BatchReceipts) != 1 || payload.BatchReceipts[0].Result.Outcome != "completed" ||
				!slices.Equal(actions, []string{"prepare", "run"}) || saved.Status != "succeeded" ||
				phase != wantPhase || projectorsCalled != 1 {
				t.Fatalf("partial graph: job=%+v inbox=%s phase=%s snapshots=%d actions=%v",
					job, saved.Status, phase, projectorsCalled, actions)
			}
			must(t, guardToolGraphCleanup(ctx, store, item.DatasetID))
		})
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

func TestToolGraphGuardSkipsSavedLegacyTraceWithoutModelOrCapability(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"legacy","message_id":"saved-tool",
	 "kind":"capture_trace","content":{"origin_function":"apply_patch","method_params":{"path":"first.go"}}}`, http.StatusAccepted)
	key, _ := out["capture_key"].(string)
	_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET payload_json=json_set(payload_json,'$.extract_mode','tool_graph')
	 WHERE capture_key=?`, key)
	must(t, err)
	item, err := store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "existing-entry", "existing-document"))
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	must(t, store.SetGenerationStartupError(ctx, "model_unavailable"))
	if _, err := s.Inbox().expectedDigest(ctx); err == nil || supportsToolGraphExtraction(s.cfg.Engine) {
		t.Fatal("test requires unavailable model digest and tool graph capability")
	}

	worked, err := s.Inbox().finishInboxItem(ctx, item, false)
	must(t, err)
	var status, phase, purpose, lastError string
	must(t, store.DB().QueryRowContext(ctx, `SELECT status,extract_work_phase,delivery_purpose,last_error
	 FROM capture_messages WHERE id=?`, item.ID).Scan(&status, &phase, &purpose, &lastError))
	receipt, err := store.GetCaptureReceipt(ctx, key)
	must(t, err)
	if !worked || status != "succeeded" || phase != "not_required" || purpose != "archive_only" || lastError != "" ||
		len(fake.ingest) != 0 || len(fake.extract) != 0 || receipt.Status != "saved" || receipt.EntryID != "existing-entry" {
		t.Fatalf("legacy trace: worked=%t status=%s phase=%s purpose=%s lastError=%q ingests=%d extracts=%d receipt=%+v",
			worked, status, phase, purpose, lastError, len(fake.ingest), len(fake.extract), receipt)
	}
}

func TestToolGraphRevokedClaimDispatchEvidenceControlsPeerCleanup(t *testing.T) {
	for _, mode := range []string{"first-claim", "legacy-first-claim", "crash-after-revoke", "old-processing-revoke", "retry", "prior-failure"} {
		t.Run(mode, func(t *testing.T) {
			var cleaner *archiveCleaningEngine
			s, store, _ := testServer(t, func(cfg *Config) {
				cleaner = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine), delete: func(context.Context, engine.Scope, string) error { return nil }}
				cfg.Engine = cleaner
			})
			ctx := t.Context()
			enableToolEvidence(t, store)
			manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
			out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"shared","message_id":"revoked",
				"kind":"capture_trace","content":{"origin_function":"apply_patch"}}`, 202)
			if mode == "legacy-first-claim" {
				_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET delivery_purpose='',payload_json=json_set(payload_json,'$.extract_mode','tool_graph') WHERE id=?`, out["inbox_id"])
				must(t, err)
			}
			if mode == "prior-failure" {
				_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET capture_phase='failed' WHERE id=?`, out["inbox_id"])
				must(t, err)
			}
			claim, err := store.ClaimNextInboxItem(ctx)
			must(t, err)
			if mode == "retry" {
				must(t, store.RequeueInboxItem(ctx, claim.ID))
				claim, err = store.ClaimNextInboxItem(ctx)
				must(t, err)
			}
			manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":false}`, 200)
			var worked bool
			if mode == "crash-after-revoke" || mode == "old-processing-revoke" {
				worked, err = store.AuthorizeOrArchiveClaimedCapture(ctx, claim)
				must(t, err)
				finalized, err := store.GetInboxItem(ctx, claim.ID)
				must(t, err)
				if finalized.Status != "succeeded" {
					t.Fatalf("revoke did not finalize the claim before recovery: %s", finalized.Status)
				}
				if mode == "old-processing-revoke" {
					_, err = store.DB().ExecContext(ctx, `UPDATE conversation SET status='processing' WHERE id=?`, claim.ID)
					must(t, err)
				}
				_, _, err = store.RecoverStaleProcessing(ctx)
				must(t, err)
			} else {
				worked, err = s.Inbox().finishInboxItem(ctx, claim, false)
				must(t, err)
			}
			var status, phase, purpose string
			must(t, store.DB().QueryRowContext(ctx, `SELECT status,capture_phase,delivery_purpose FROM capture_messages WHERE id=?`, claim.ID).Scan(&status, &phase, &purpose))
			wantPhase := "pending"
			if mode == "retry" || mode == "prior-failure" {
				wantPhase = "historical_unknown"
			}
			if status != "succeeded" || phase != wantPhase || purpose != "archive_only" {
				t.Fatalf("revoked claim status=%s phase=%s purpose=%s", status, phase, purpose)
			}
			if !worked || len(cleaner.ingest) != 0 {
				t.Fatal("revoked trace reached Native")
			}
			peer := domain.CaptureArchiveScope{DatasetID: "ds", SessionID: "shared", AgentID: "peer-agent", UserID: "peer-user"}
			_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
				Receipt: domain.CaptureReceipt{CaptureKey: "peer-key", UserID: peer.UserID, DatasetID: "ds", SessionID: "shared",
					MessageID: "peer", PayloadSHA256: "digest", EntryType: "capture_qa"},
				Inbox: domain.CaptureInboxItem{ID: "peer", ProjectID: "p", DatasetID: "ds", SessionID: "shared", AgentID: peer.AgentID,
					MessageID: "peer", CaptureKey: "peer-key", Kind: "capture_qa", PayloadJSON: `{"content":{"question":"q","answer":"a"}}`},
				Archive: &domain.CaptureArchiveInput{DeliveryPurpose: "qa"},
			})
			must(t, err)
			must(t, store.MarkCaptureReceiptSaved(ctx, "peer-key", "native-peer-entry"))
			state, err := store.EraseCaptureArchive(ctx, peer)
			must(t, err)
			worked, err = s.retryDueRawSessionCleanup(ctx, time.Now().Add(time.Hour))
			must(t, err)
			want, calls := "pending", 1
			if mode == "retry" || mode == "prior-failure" {
				want, calls = "needs_review", 0
			}
			if state != want || cleaner.calls != calls || worked != (calls != 0) {
				t.Fatalf("cleanup = %q worked=%t Native deletes=%d", state, worked, cleaner.calls)
			}
		})
	}
}
