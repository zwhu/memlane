package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type journalToolGraphTestEngine struct {
	fakeEngine
	handle  func(context.Context, engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error)
	preview func(engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error)
}

func (e *journalToolGraphTestEngine) ToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
	return e.handle(ctx, req)
}

func (e *journalToolGraphTestEngine) PreviewToolGraph(_ context.Context, req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
	return e.preview(req)
}

func TestBatchedToolGraphStopsBeforeReleasingNormalExtraction(t *testing.T) {
	ctx := context.Background()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Memlane", DatasetID: "ds"}))
	prof, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "batch-profile", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-4o",
	})
	must(t, err)
	must(t, store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))
	s.freezeActiveDigest(prof.ProfileID, prof.Revision, "batch-digest")
	review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 2, Pending: 2, Prefix: "reviewed"}
	s.toolGraph.previews = map[string]toolGraphPreviewPlan{"p": {
		ProjectID: "p", DatasetID: "ds", ReviewToken: "preview", SessionIDs: []string{review.SessionID},
		ToolSteps: 2, Scope: []engine.ToolGraphSessionPreview{review}, CreatedAt: time.Now(),
	}}

	running, cleaning, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finishBatch := make(chan struct{})
	var releaseOnce, finishOnce sync.Once
	t.Cleanup(func() {
		finishOnce.Do(func() { close(finishBatch) })
		releaseOnce.Do(func() { close(release) })
	})
	eng.handle = func(runCtx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		res := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: "ds"}
		switch req.Action {
		case "prepare":
			res.Outcome = "prepared"
			res.Batch = &engine.ToolGraphBatch{
				SessionID: "trace", End: 1, Prefix: "first", DocumentID: "pinned-id", ContentSHA256: "sha", ContentMD5: "md5",
			}
		case "run":
			persisted, err := store.GetToolGraphJob(ctx, "control", "op")
			if err != nil || !containsJournalDocument(persisted, req.Batch.DocumentID) {
				t.Errorf("engine was called without a durable intent: %v %s", err, persisted.PayloadJSON)
			}
			close(running)
			<-finishBatch
			if err := runCtx.Err(); err != nil {
				t.Errorf("the current batch was interrupted instead of allowed to settle: %v", err)
			}
			return res, errors.New("simulated unconfirmed running batch")
		case "cleanup":
			close(cleaning)
			<-release
			res.Outcome, res.DocumentID = "deleted", req.Batch.DocumentID
			res.CleanupReceipt = json.RawMessage(`{"status":"success","data_id":"pinned-id","dataset_id":"ds","data_remaining":false}`)
		}
		return res, nil
	}

	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op","review_token":"preview"}`, http.StatusOK)
	waitForToolGraphTestSignal(t, running)
	reply := decodeResponse[toolGraphJobView](t, manage(t, s, http.MethodDelete, "/v1/projects/p/tool-graph/op", "", http.StatusOK))
	if reply.Status != "stopping" {
		t.Fatalf("cancel published %s before engine cleanup", reply.Status)
	}
	finishOnce.Do(func() { close(finishBatch) })
	waitForToolGraphTestSignal(t, cleaning)
	if err := guardToolGraphCleanup(ctx, store, "ds"); !isRetryableEnginePause(err) {
		t.Fatalf("ordinary extraction was not paused: %v", err)
	}
	must(t, guardToolGraphCleanup(ctx, store, "other-dataset"))
	releaseOnce.Do(func() { close(release) })
	final := awaitToolGraphStatus(t, store, "op", "cancelled")
	must(t, guardToolGraphCleanup(ctx, store, "ds"))
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(final.PayloadJSON), &payload))
	if payload.CurrentBatch != nil || len(payload.BatchReceipts) != 1 || payload.BatchReceipts[0].Result.Outcome != "deleted" {
		t.Fatalf("terminal status lost cleanup receipt: %s", final.PayloadJSON)
	}
}

func TestBatchedToolGraphRestartRecoversOutstandingIntent(t *testing.T) {
	ctx := context.Background()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	req := engine.ToolGraphBatchRequest{
		Scope: engine.Scope{DatasetID: "ds"}, OperationID: "old", Token: "token", Action: "run",
		Batch: &engine.ToolGraphBatch{DocumentID: "known"},
	}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "old", DatasetID: "ds", Status: "running"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &req}, false))

	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		if req.Action != "cleanup" || req.Token != "token" || req.Batch.DocumentID != "known" {
			return engine.ToolGraphBatchResult{}, errors.New("recovery did not use exact stored intent")
		}
		return engine.ToolGraphBatchResult{Token: "token", DatasetID: "ds", DocumentID: "known", Outcome: "completed"}, nil
	}
	s.reconcileStaleToolGraphJobs(ctx)
	if err := guardToolGraphCleanup(ctx, store, "ds"); !isRetryableEnginePause(err) {
		t.Fatalf("restart allowed extraction before cleanup: %v", err)
	}
	s.retryToolGraphCleanup(ctx, eng)
	final := awaitToolGraphStatus(t, store, "old", "failed")
	must(t, guardToolGraphCleanup(ctx, store, "ds"))
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(final.PayloadJSON), &payload))
	if len(payload.BatchReceipts) != 1 || payload.BatchReceipts[0].Result.Outcome != "completed" {
		t.Fatalf("recovery lost proof of previously completed document: %s", final.PayloadJSON)
	}
}

func TestToolGraphStopPreservesCompletedBatchAndRetriesCatalogOnly(t *testing.T) {
	ctx := t.Context()
	proj := &wave3aRecordingProjector{err: errors.New("snapshot failed")}
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine, c.Projector = eng, proj })
	review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 2, Pending: 2, Prefix: "review"}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, ProjectID: "p", Scope: []engine.ToolGraphSessionPreview{review}}, false))
	jobCtx, cancel := context.WithCancel(ctx)
	s.toolGraph.cancels = map[string]context.CancelFunc{job.OperationID: cancel}
	var actions []string
	eng.handle = func(batchCtx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		actions = append(actions, req.Action)
		out := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: "ds"}
		if req.Action == "prepare" {
			out.Outcome = "prepared"
			out.Batch = &engine.ToolGraphBatch{SessionID: "trace", End: 1, Prefix: "first", DocumentID: "doc",
				ContentSHA256: "sha", ContentMD5: "md5"}
			return out, nil
		}
		reply := decodeResponse[toolGraphJobView](t, manage(t, s, http.MethodDelete, "/v1/projects/p/tool-graph/op", "", http.StatusOK))
		if reply.Status != "stopping" || batchCtx.Err() != nil {
			t.Fatalf("active batch was not allowed to settle: %+v %v", reply, batchCtx.Err())
		}
		out.Outcome, out.DocumentID, out.WatermarkConfirmed = "completed", "doc", true
		return out, nil
	}
	s.runToolGraphJob(jobCtx, cancel, job, toolGraphPreviewPlan{Scope: []engine.ToolGraphSessionPreview{review}}, "digest", eng)
	final := awaitToolGraphStatus(t, store, "op", "cancelled")
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(final.PayloadJSON), &payload))
	if !slices.Equal(actions, []string{"prepare", "run"}) || len(payload.BatchReceipts) != 1 || payload.CurrentBatch != nil {
		t.Fatalf("stop lost a confirmed batch or made another engine call: %v %s", actions, final.PayloadJSON)
	}
	state, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if state.Status != "pending" || len(proj.calls) != 0 {
		t.Fatalf("catalog work was not saved with terminal graph state: %+v", state)
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	state, err = store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if !worked || state.Status != "failed" {
		t.Fatalf("failed snapshot was not recorded: %+v", state)
	}
	proj.err = nil
	retried, err := s.Inbox().retryKnownFailures(ctx, "p")
	must(t, err)
	state, err = store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if state.Status != "ok" || !slices.Equal(retried, []string{"catalog:ds"}) || len(proj.calls) != 2 || len(actions) != 2 {
		t.Fatalf("retry was not catalog-only: %+v %v %v", state, retried, actions)
	}
}

func TestToolGraphRestartSettlesAlreadyCoveredScope(t *testing.T) {
	ctx := t.Context()
	proj := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(c *Config) { c.Projector = proj })
	review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 1, Pending: 1, Prefix: "review"}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{
		Batched: true, Scope: []engine.ToolGraphSessionPreview{review},
		BatchReceipts: []toolGraphBatchReceipt{{
			Intent: engine.ToolGraphBatchRequest{Review: review, Batch: &engine.ToolGraphBatch{DocumentID: "doc", End: 1}},
			Result: engine.ToolGraphBatchResult{DocumentID: "doc", Outcome: "completed", WatermarkConfirmed: true},
		}},
	}, false))
	s.reconcileStaleToolGraphJobs(ctx)
	awaitToolGraphStatus(t, store, "op", "completed")
	state, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if state.Status != "pending" || len(proj.calls) != 0 {
		t.Fatalf("startup lost deferred publication: %+v", state)
	}
}

func TestToolGraphRestartChecksLegacyReceiptDocument(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hasDoc bool
	}{
		{name: "empty graph"},
		{name: "published graph", hasDoc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			projector := &wave3aRecordingProjector{}
			const doc = "legacy-doc"
			eng := &journalToolGraphTestEngine{}
			if tc.hasDoc {
				eng.documents = map[string]engine.Item{doc: {ID: doc, DatasetID: "ds"}}
			}
			s, store, _ := testServer(t, func(c *Config) { c.Engine, c.Projector = eng, projector })
			job := domain.ToolGraphJob{Scope: "control", OperationID: "legacy-op", DatasetID: "ds", Status: "running",
				PayloadJSON: `{"batched":true,"project_id":"p",
					"scope":[{"session_id":"s","total":1,"pending":1,"prefix":"one"}],
					"batch_receipts":[{
						"intent":{"scope":{"dataset_id":"ds"},"review":{"session_id":"s","total":1,"pending":1,"prefix":"one"},"batch":{"end":1}},
						"result":{"document_id":"legacy-doc","outcome":"completed","watermark_confirmed":true}
					}]}`}
			must(t, store.UpsertToolGraphJob(ctx, job))

			s.reconcileStaleToolGraphJobs(ctx)

			awaitToolGraphStatus(t, store, job.OperationID, "completed")
			state, err := store.GetCatalogPublishState(ctx, job.DatasetID)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				t.Fatal(err)
			}
			if (state.Status == "pending") != tc.hasDoc || len(projector.calls) != 0 {
				t.Fatalf("legacy receipt recovery: state=%+v projector calls=%d", state, len(projector.calls))
			}
		})
	}
}

func TestToolGraphSkippedBatchesDoNotScheduleCatalogPublish(t *testing.T) {
	for _, path := range []string{"normal completion", "restart cleanup"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			projector := &wave3aRecordingProjector{}
			review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 1, Pending: 1, Prefix: "review"}
			batch := engine.ToolGraphBatch{SessionID: review.SessionID, End: 1, Prefix: "first", DocumentID: "doc",
				ContentSHA256: "sha", ContentMD5: "md5"}
			var actions []string
			eng := &journalToolGraphTestEngine{handle: func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
				actions = append(actions, req.Action)
				out := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID, DocumentID: batch.DocumentID}
				if req.Action == "prepare" {
					out.Outcome, out.Batch = "prepared", &batch
					return out, nil
				}
				out.Outcome, out.WatermarkConfirmed, out.Skipped = "completed", true, true
				return out, nil
			}}
			s, store, _ := testServer(t, func(c *Config) { c.Engine, c.Projector = eng, projector })
			job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
			payload := toolGraphJobPayload{Batched: true, ProjectID: "p", Scope: []engine.ToolGraphSessionPreview{review}}
			wantActions := []string{"prepare", "run"}
			if path == "restart cleanup" {
				payload.CurrentBatch = &engine.ToolGraphBatchRequest{
					Scope: engine.Scope{DatasetID: job.DatasetID}, OperationID: job.OperationID, Token: "saved-token",
					Action: "run", Review: review, Batch: &batch,
				}
				wantActions = []string{"cleanup"}
			}
			must(t, s.persistToolGraphPayload(ctx, job, payload, false))
			if path == "restart cleanup" {
				s.reconcileStaleToolGraphJobs(ctx)
				awaitToolGraphStatus(t, store, job.OperationID, "stopping")
				s.retryToolGraphCleanup(ctx, eng)
			} else {
				jobCtx, cancel := context.WithCancel(ctx)
				s.runToolGraphJob(jobCtx, cancel, job, toolGraphPreviewPlan{Scope: payload.Scope}, "digest", eng)
			}

			final := awaitToolGraphStatus(t, store, job.OperationID, "completed")
			var settled toolGraphJobPayload
			must(t, json.Unmarshal([]byte(final.PayloadJSON), &settled))
			if !slices.Equal(actions, wantActions) || settled.CurrentBatch != nil || len(settled.BatchReceipts) != 1 ||
				!settled.BatchReceipts[0].SkippedKnown || !settled.BatchReceipts[0].Result.Skipped ||
				hasPublishedToolGraphBatch(settled.BatchReceipts) {
				t.Fatalf("skipped batch actions=%v payload=%s", actions, final.PayloadJSON)
			}
			state, err := store.GetCatalogPublishState(ctx, job.DatasetID)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				t.Fatal(err)
			}
			if state.Status == "pending" || len(projector.calls) != 0 {
				t.Fatalf("skipped batch scheduled publication: state=%+v projector calls=%d", state, len(projector.calls))
			}
		})
	}
}

func TestToolGraphGatewayShutdownStopsDispatchAndLeavesInFlightIntent(t *testing.T) {
	ctx := t.Context()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 2, Pending: 2, Prefix: "review"}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, Scope: []engine.ToolGraphSessionPreview{review}}, false))
	jobCtx, cancel := context.WithCancel(s.toolGraph.dispatchContext())
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var actions []string
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		actions = append(actions, req.Action)
		out := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: "ds"}
		if req.Action == "prepare" {
			out.Outcome = "prepared"
			out.Batch = &engine.ToolGraphBatch{SessionID: "trace", End: 1, Prefix: "first", DocumentID: "doc",
				ContentSHA256: "sha", ContentMD5: "md5"}
			return out, nil
		}
		if req.Action == "run" {
			close(started)
			<-release
		}
		return out, context.DeadlineExceeded
	}
	go func() {
		defer close(done)
		s.runToolGraphJob(jobCtx, cancel, job, toolGraphPreviewPlan{Scope: []engine.ToolGraphSessionPreview{review}}, "digest", eng)
	}()
	waitForToolGraphTestSignal(t, started)
	stopCtx, cancelStop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelStop()
	must(t, s.Shutdown(stopCtx))
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"next","review_token":"preview"}`, http.StatusServiceUnavailable)
	releaseOnce.Do(func() { close(release) })
	waitForToolGraphTestSignal(t, done)
	final := awaitToolGraphStatus(t, store, "op", "stopping")
	if !containsJournalDocument(final, "doc") || !slices.Equal(actions, []string{"prepare", "run", "cleanup"}) {
		t.Fatalf("shutdown lost an unresolved intent or dispatched another batch: %v %s", actions, final.PayloadJSON)
	}
}

func TestToolGraphLateCleanupDoesNotOverwriteTakenOverReceipt(t *testing.T) {
	ctx := t.Context()
	s, store, _ := testServer(t, nil)
	req := engine.ToolGraphBatchRequest{Scope: engine.Scope{DatasetID: "ds"}, OperationID: "op", Token: "old",
		Batch: &engine.ToolGraphBatch{DocumentID: "doc"}}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "stopping"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &req}, false))
	eng := &journalToolGraphTestEngine{handle: func(_ context.Context, request engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		updated := req
		updated.Token = "new"
		must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &updated}, false))
		return engine.ToolGraphBatchResult{Token: request.Token, DatasetID: "ds", DocumentID: "doc", Outcome: "completed"}, nil
	}}
	if err := s.cleanupToolGraphBatch(ctx, "op", eng); err == nil || err.Error() != "tool_graph_batch_intent_changed" {
		t.Fatalf("late cleanup = %v", err)
	}
	final := awaitToolGraphStatus(t, store, "op", "stopping")
	var payload toolGraphJobPayload
	must(t, json.Unmarshal([]byte(final.PayloadJSON), &payload))
	if payload.CurrentBatch == nil || payload.CurrentBatch.Token != "new" || len(payload.BatchReceipts) != 0 {
		t.Fatalf("late cleanup changed the replacement intent: %s", final.PayloadJSON)
	}
}

func TestLegacyToolGraphLateCancellationPreservesConfirmedCompletion(t *testing.T) {
	ctx := t.Context()
	eng := &toolGraphTestEngine{extractDone: make(chan engine.ExtractRequest, 1), extractGate: make(chan struct{})}
	proj := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine, c.Projector = eng, proj })
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
	must(t, store.UpsertToolGraphJob(ctx, job))
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runToolGraphJob(jobCtx, cancel, job, toolGraphPreviewPlan{}, "digest", nil)
	}()
	select {
	case <-eng.extractDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for legacy extraction")
	}
	job.Status, job.EndedAt = "completed", toolGraphNowUTC()
	must(t, store.SaveToolGraphJob(ctx, job, true))
	before, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	cancel()
	waitForToolGraphTestSignal(t, done)
	confirmed := awaitToolGraphStatus(t, store, "op", "completed")
	after, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if confirmed.EndedAt != job.EndedAt || confirmed.ErrorCode != "" || before != after || after.Status != "pending" {
		t.Fatalf("late cancellation changed completion or pending catalog work: %+v %+v", confirmed, after)
	}
}

func containsJournalDocument(job domain.ToolGraphJob, id string) bool {
	var payload toolGraphJobPayload
	return json.Unmarshal([]byte(job.PayloadJSON), &payload) == nil &&
		payload.CurrentBatch != nil && payload.CurrentBatch.Batch.DocumentID == id
}

func waitForToolGraphTestSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool graph phase")
	}
}

func awaitToolGraphStatus(t *testing.T, store *domain.Store, id, status string) domain.ToolGraphJob {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		job, err := store.GetToolGraphJob(context.Background(), "control", id)
		must(t, err)
		if job.Status == status {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("tool graph operation %s did not reach %s", id, status)
	return domain.ToolGraphJob{}
}

func TestBatchedToolGraphBlockedDatasetDoesNotConsumeWorkerOrAttempt(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "other", DatasetID: "other-dataset", Name: "Other"}))
	req := engine.ToolGraphBatchRequest{Scope: engine.Scope{DatasetID: "ds"}, OperationID: "interrupted", Token: "token",
		Action: "run", Batch: &engine.ToolGraphBatch{DocumentID: "staged"}}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "interrupted", DatasetID: "ds", Status: "stopping"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &req}, false))
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation (
		id,kind,project_id,dataset_id,session_id,message_id,created_at,updated_at,status,archive_state,payload_json,
		extract_batch_id,extract_attempts,extract_target,extract_work_phase,entry_id
	) VALUES
		('blocked','capture_qa','p','ds','session-a','blocked','2026-11-29','2026-11-29','succeeded','available','{"content":{"question":"a","answer":"a"}}','blocked-batch',0,'session','queued','entry-a'),
		('independent','capture_qa','other','other-dataset','session-b','independent','2026-11-29','2026-11-29','succeeded','available','{"content":{"question":"b","answer":"b"}}','independent-batch',0,'session','queued','entry-b')`)
	must(t, err)

	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	fast, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", AgentID: "agent", SessionID: "trace-a", MessageID: "fresh-capture",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"source_meta":{"session_id":"trace-a"}}`,
	})
	must(t, err)

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 || fake.extract[0].Scope.DatasetID != "other-dataset" {
		t.Fatalf("blocked dataset prevented independent extraction: worked=%t requests=%+v", worked, fake.extract)
	}
	var attempts int
	var phase string
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_attempts,extract_work_phase FROM capture_messages WHERE id='blocked'`).Scan(&attempts, &phase))
	if attempts != 0 || phase != "queued" || s.Inbox().inExtractBackoff() {
		t.Fatalf("cleanup wait counted as work or global failure: attempts=%d phase=%s", attempts, phase)
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 1 || fake.ingest[0].Scope.DatasetID != "ds" {
		t.Fatalf("cleanup blocked raw capture after independent work: worked=%t captures=%+v item=%s", worked, fake.ingest, fast.ID)
	}

}

func TestBatchedToolGraphHistoricalInboxScopesAndProof(t *testing.T) {
	ctx := context.Background()
	eng := &journalToolGraphTestEngine{}
	s, _, _ := testServer(t, func(c *Config) { c.Engine = eng })
	review := engine.ToolGraphSessionPreview{SessionID: "old-session", Total: 2, Prefix: "old-prefix"}
	old := domain.ToolGraphJob{Scope: "control", OperationID: "unverified", DatasetID: "ds", Status: "result_unknown"}
	must(t, s.persistToolGraphPayload(ctx, old, toolGraphJobPayload{ProjectID: "p", SessionIDs: []string{review.SessionID},
		Scope: []engine.ToolGraphSessionPreview{review}}, false))

	var runCount int
	eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		if req.Scope.UserID != "historical-user" || len(req.ReviewedScope) != 1 || req.ReviewedScope[0] != review {
			t.Fatalf("historical preview lost scope: %+v", req)
		}
		return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{
			{SessionID: req.SessionIDs[0], Total: 1, Pending: 1, Prefix: "one"},
		}}, nil
	}
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		if req.Scope.UserID != "historical-user" {
			t.Fatalf("historical batch changed owner: %+v", req.Scope)
		}
		reply := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID}
		switch req.Action {
		case "prepare":
			reply.Outcome = "prepared"
			reply.Batch = &engine.ToolGraphBatch{SessionID: req.Review.SessionID, End: 1,
				Prefix: req.Review.Prefix, DocumentID: "new-doc", ContentSHA256: "sha", ContentMD5: "md5"}
		case "run":
			runCount++
			reply.Outcome, reply.DocumentID, reply.WatermarkConfirmed = "completed", "new-doc", true
			reply.PipelineRunID = "run"
		}
		return reply, nil
	}
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds", UserID: "historical-user"},
		Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"old-session"}, ExpectedModelDigest: "digest"}
	if result, err := s.runQueuedToolGraph(ctx, "p", req, eng); err == nil || result.OK || runCount != 0 {
		t.Fatalf("unverified historical range could be resubmitted: %+v, err=%v, runCount=%d", result, err, runCount)
	}
	req.SessionIDs = []string{"independent-session"}
	result, err := s.runQueuedToolGraph(ctx, "p", req, eng)
	must(t, err)
	if !result.OK || result.PipelineRunID != "run" || result.ModelDigest != "digest" ||
		len(result.TouchedDocIDs) != 1 || result.TouchedDocIDs[0] != "independent-session" || runCount != 1 {
		t.Fatalf("independent historical session did not complete with exact scope: %+v", result)
	}
}

func TestBatchedToolGraphHistoricalPreviewRequiresEveryRequestedSource(t *testing.T) {
	ctx := context.Background()
	eng := &journalToolGraphTestEngine{}
	s, _, _ := testServer(t, func(c *Config) { c.Engine = eng })
	done := engine.ToolGraphSessionPreview{SessionID: "done", Total: 3, Persisted: 3, Prefix: "completed"}
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"},
		Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"done", "missing"}}
	eng.preview = func(in engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		if !in.RequireSources {
			t.Fatal("historical preview did not request explicit source proof")
		}
		return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{done}}, nil
	}
	result, err := s.runQueuedToolGraph(ctx, "p", req, eng)
	var rejected *engine.EngineError
	if result.OK || !errors.As(err, &rejected) || rejected.Code != "tool_graph_session_scope_unverified" {
		t.Fatalf("partial historical scope reported success: %+v %v", result, err)
	}
	req.SessionIDs = []string{"missing"}
	result, err = s.runQueuedToolGraph(ctx, "p", req, eng)
	if result.OK || !errors.As(err, &rejected) || rejected.Code != "tool_graph_session_scope_unverified" {
		t.Fatalf("different historical source reported success: %+v %v", result, err)
	}
	req.SessionIDs = []string{"done"}
	result, err = s.runQueuedToolGraph(ctx, "p", req, eng)
	must(t, err)
	if !result.OK {
		t.Fatalf("fully proven historical source did not return idempotent success: %+v", result)
	}
}

func TestBatchedToolGraphHistoricalEntryRequiresExactTraceCoverage(t *testing.T) {
	for _, scenario := range []string{"already covered", "missing before run", "replaced during run", "covered by run", "only part present"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			eng := &journalToolGraphTestEngine{}
			s, _, _ := testServer(t, func(c *Config) { c.Engine = eng })
			req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeToolGraph,
				SessionIDs: []string{"s"}, ExpectedEntryIDs: []string{"X"}}
			if scenario == "only part present" {
				req.ExpectedEntryIDs = []string{"X", "Z"}
			}
			pending := engine.ToolGraphSessionPreview{SessionID: "s", Total: 2, Persisted: 1, Pending: 1, Prefix: "YX"}
			var previewCalls, runs int
			eng.preview = func(command engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
				previewCalls++
				if !slices.Equal(command.ExpectedEntryIDs, req.ExpectedEntryIDs) {
					t.Fatalf("historical IDs lost in preview: %+v", command)
				}
				switch scenario {
				case "already covered":
					return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{{SessionID: "s", Total: 2, Persisted: 2, Prefix: "YX"}},
						EntryCoverage: map[string]bool{"X": true}}, nil
				case "missing before run":
					return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{{SessionID: "s", Total: 1, Persisted: 1, Prefix: "Y"}}}, nil
				}
				if previewCalls == 1 {
					return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{pending}, EntryCoverage: map[string]bool{"X": false}}, nil
				}
				if scenario == "replaced during run" {
					return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{{SessionID: "s", Total: 1, Persisted: 1, Prefix: "Y"}}}, nil
				}
				return engine.ToolGraphPreviewResult{OK: true, CoveredReviewed: []engine.ToolGraphSessionPreview{pending}, EntryCoverage: map[string]bool{"X": true}}, nil
			}
			eng.handle = func(_ context.Context, command engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
				result := engine.ToolGraphBatchResult{Token: command.Token, DatasetID: "ds"}
				switch command.Action {
				case "prepare":
					result.Outcome, result.Batch = "prepared", &engine.ToolGraphBatch{SessionID: "s", Start: 1, End: 2, DocumentID: "doc",
						Prefix: "YX", ContentSHA256: "sha", ContentMD5: "md5"}
				case "run":
					runs++
					result.Outcome, result.DocumentID, result.WatermarkConfirmed = "completed", "doc", true
				}
				return result, nil
			}
			result, err := s.runQueuedToolGraph(ctx, "p", req, eng)
			if scenario == "already covered" || scenario == "covered by run" {
				must(t, err)
				if !result.OK || !slices.Equal(result.CoveredEntryIDs, []string{"X"}) {
					t.Fatalf("wrong historical coverage: %+v", result)
				}
			} else {
				var failure *engine.EngineError
				if result.OK || !errors.As(err, &failure) || failure.Code != "tool_graph_trace_coverage_unverified" {
					t.Fatalf("false success or wrong status: %+v %v", result, err)
				}
			}
			if (scenario == "replaced during run" || scenario == "covered by run") != (runs == 1) {
				t.Fatalf("incorrectly staged historical work: %d", runs)
			}
		})
	}
}

func TestBatchedToolGraphHistoricalInboxDoesNotMarkExpiredXSuccessful(t *testing.T) {
	ctx := context.Background()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", SessionID: "s",
		AgentID: "agent", MessageID: "historical-X", Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`})
	must(t, err)
	item, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "X", ""))
	eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		if !slices.Equal(req.ExpectedEntryIDs, []string{"X"}) {
			t.Fatalf("historical saved entry did not reach the engine: %+v", req)
		}
		return engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{
			{SessionID: "s", Total: 1, Persisted: 1, Prefix: "Y"},
		}}, nil
	}
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"s"}}
	confirmed, err := runImmediateCaptureExtraction(ctx, store, eng, []domain.CaptureInboxItem{item}, req, false, s)
	var failure *engine.EngineError
	if len(confirmed) != 0 || !errors.As(err, &failure) || failure.Code != "tool_graph_trace_coverage_unverified" {
		t.Fatalf("expired X was confirmed: %+v %v", confirmed, err)
	}
	phase, err := store.MessageExtractionOutcome(ctx, item)
	must(t, err)
	if phase != "failed" {
		t.Fatalf("expired X was not recorded as a known failure: %s", phase)
	}
}

func TestBatchedToolGraphHistoricalInboxSkipsEmptyGraphCatalog(t *testing.T) {
	ctx := t.Context()
	projector := &wave3aRecordingProjector{}
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine, c.Projector = eng, projector })
	access := domain.AccessMaintain
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &access}))
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", SessionID: "s",
		AgentID: "agent", MessageID: "historical-X", Kind: "capture_trace",
		PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`})
	must(t, err)
	review := engine.ToolGraphSessionPreview{SessionID: item.SessionID, Total: 1, Pending: 1, Prefix: "one"}
	covered := false
	eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		if len(eng.ingest) != 1 || !slices.Equal(req.ExpectedEntryIDs, []string{"doc-" + eng.ingest[0].IdempotencyKey}) ||
			!slices.Equal(req.SessionIDs, []string{item.SessionID}) {
			t.Fatalf("lost exact trace scope: %+v", req)
		}
		preview := engine.ToolGraphPreviewResult{OK: true, EntryCoverage: map[string]bool{req.ExpectedEntryIDs[0]: covered}}
		if covered {
			preview.CoveredReviewed = []engine.ToolGraphSessionPreview{review}
		} else {
			preview.Sessions = []engine.ToolGraphSessionPreview{review}
		}
		return preview, nil
	}
	eng.handle = func(_ context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		result := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID, DocumentID: "empty-doc"}
		switch req.Action {
		case "prepare":
			result.Outcome = "prepared"
			result.Batch = &engine.ToolGraphBatch{SessionID: review.SessionID, End: 1, Prefix: review.Prefix,
				DocumentID: result.DocumentID, ContentSHA256: "sha", ContentMD5: "md5"}
		case "run":
			covered = true
			result.Outcome, result.WatermarkConfirmed, result.Skipped = "completed", true, true
		default:
			t.Fatalf("unexpected batch action: %s", req.Action)
		}
		return result, nil
	}

	processExpectedInboxWork(t, s)

	settled, err := store.GetInboxItem(ctx, item.ID)
	must(t, err)
	outcome, err := store.MessageExtractionOutcome(ctx, settled)
	must(t, err)
	if !covered || settled.Status != "succeeded" || outcome != "succeeded" {
		t.Fatalf("trace coverage was not confirmed: watermark=%v inbox=%+v extraction=%s", covered, settled, outcome)
	}
	state, err := store.GetCatalogPublishState(ctx, item.DatasetID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		t.Fatal(err)
	}
	if state.Status == "pending" || len(projector.calls) != 0 {
		t.Fatalf("empty graph triggered catalog publication: state=%+v projector calls=%d", state, len(projector.calls))
	}
}

func TestHistoricalToolGraphRestartReconcilesExactEntryWithoutExtracting(t *testing.T) {
	ctx := t.Context()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", SessionID: "s",
		AgentID: "agent", MessageID: "historical-X", Kind: "capture_trace",
		PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph","engine_user_id":"historical-user"}`})
	must(t, err)
	item, err := store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "X", ""))
	job, err := store.ClaimMessageExtraction(ctx, []domain.CaptureInboxItem{item})
	must(t, err)
	must(t, store.BeginSessionExtractionRequest(ctx, job))
	must(t, store.MarkSessionExtractionDispatched(ctx, job))
	_, _, err = store.RecoverStaleProcessing(ctx)
	must(t, err)
	covered := false
	eng.preview = func(req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
		if req.Scope.UserID != "historical-user" || !req.RequireSources ||
			!slices.Equal(req.SessionIDs, []string{"s"}) || !slices.Equal(req.ExpectedEntryIDs, []string{"X"}) {
			t.Fatalf("lost pinned historical entry or owner: %+v", req)
		}
		return engine.ToolGraphPreviewResult{OK: true, EntryCoverage: map[string]bool{"X": covered, "Y": true}}, nil
	}
	confirmed, err := s.Inbox().reconcileUnknownExtractions(ctx, "p")
	must(t, err)
	outcome, err := store.MessageExtractionOutcome(ctx, item)
	must(t, err)
	if len(confirmed) != 0 || outcome != "unknown" {
		t.Fatalf("other entry incorrectly confirmed the attempt: %v %s", confirmed, outcome)
	}
	covered = true
	confirmed, err = s.Inbox().reconcileUnknownExtractions(ctx, "p")
	must(t, err)
	outcome, err = store.MessageExtractionOutcome(ctx, item)
	must(t, err)
	if !slices.Equal(confirmed, []string{job.ID}) || outcome != "succeeded" || len(eng.extract) != 0 {
		t.Fatalf("exact archived entry proof was not applied without extraction: %v %s", confirmed, outcome)
	}
}
