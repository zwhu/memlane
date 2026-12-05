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

	manage(t, s, http.MethodPost, "/api/projects/p/tool-graph", `{"operation_id":"op","review_token":"preview"}`, http.StatusOK)
	waitForToolGraphTestSignal(t, running)
	reply := decodeResponse[toolGraphJobView](t, manage(t, s, http.MethodDelete, "/api/projects/p/tool-graph/op", "", http.StatusOK))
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
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &req}))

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

func TestToolGraphGatewayShutdownStopsDispatchAndLeavesInFlightIntent(t *testing.T) {
	ctx := t.Context()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	review := engine.ToolGraphSessionPreview{SessionID: "trace", Total: 2, Pending: 2, Prefix: "review"}
	job := domain.ToolGraphJob{Scope: "control", OperationID: "op", DatasetID: "ds", Status: "running"}
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, Scope: []engine.ToolGraphSessionPreview{review}}))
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
	manage(t, s, http.MethodPost, "/api/projects/p/tool-graph", `{"operation_id":"next","review_token":"preview"}`, http.StatusServiceUnavailable)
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
	must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &req}))
	eng := &journalToolGraphTestEngine{handle: func(_ context.Context, request engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
		updated := req
		updated.Token = "new"
		must(t, s.persistToolGraphPayload(ctx, job, toolGraphJobPayload{Batched: true, CurrentBatch: &updated}))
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

func TestHistoricalToolGraphRestartReconcilesExactEntryWithoutExtracting(t *testing.T) {
	ctx := t.Context()
	eng := &journalToolGraphTestEngine{}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)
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
	must(t, store.UpdateToolGraphSettings(ctx, "", new(false), domain.NowUTCMicro()))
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
