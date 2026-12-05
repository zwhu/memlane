package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestIngestPromptPeekAckAndNoFakeInboxID(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxMaxPendingItems = 1
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Fill the single allowed inbox slot.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cap","message_id":"m-1","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)

	// Record a pending prompt via /recall, then send /ingest with empty question while inbox is full (507).
	agentRequest(t, s, "/recall", `{
		"project_id":"p","session_id":"s-peek","turn_id":"turn-peek","query":"remember peek question"
	}`, http.StatusOK)
	fullResp := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-peek","turn_id":"turn-peek","message_id":"m-peek","kind":"capture_qa",
		"content":{"question":"","answer":"answer after capacity error"}
	}`, http.StatusInsufficientStorage)
	if fullResp["error"] != "inbox_capacity_exceeded" {
		t.Fatalf("expected inbox_capacity_exceeded, got %+v", fullResp)
	}
	// Capacity failure must leave zero orphan receipts.
	if n := countRows(t, store, "capture_messages"); n != 1 {
		t.Fatalf("capture_receipts = %d, want 1 (no orphan receipt on 507)", n)
	}

	// Drain the occupying item, then retry the same /ingest: prompt must still be pending and paired!
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected first item to drain")
	}
	retried := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-peek","turn_id":"turn-peek","message_id":"m-peek","kind":"capture_qa",
		"content":{"question":"","answer":"answer after capacity error"}
	}`, http.StatusAccepted)
	if retried["accepted"] != true || retried["status"] != "pending" {
		t.Fatalf("retry after 507 failed: %+v", retried)
	}
	item, err := store.GetInboxItem(ctx, retried["inbox_id"].(string))
	must(t, err)
	if !strings.Contains(item.PayloadJSON, "remember peek question") {
		t.Fatalf("pending prompt was lost on failed ingest retry: %s", item.PayloadJSON)
	}

	// Legacy receipt with no inbox row: duplicate /ingest must NOT fabricate a fake inbox_id.
	var payload inboxPayload
	payload.Content = json.RawMessage(`{"answer":"a","question":"q"}`)
	payload.SourceMeta.SessionID = "s-legacy"
	payload.ExtractMode = captureExtractDefault
	canonical, err := json.Marshal(payload)
	must(t, err)
	payloadHash := digest(canonical)
	captureKey := tupleDigest("agent", "ds", "agent", "s-legacy", "m-legacy", string(engine.IngestKindCaptureQA))
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: captureKey, UserID: "agent", DatasetID: "ds", SessionID: "s-legacy",
		MessageID: "m-legacy", PayloadSHA256: payloadHash, EntryType: string(engine.IngestKindCaptureQA),
	})
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, captureKey, "legacy-entry-1"))

	legacyDup := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-legacy","message_id":"m-legacy","kind":"capture_qa",
		"content":{"question":"q","answer":"a"}
	}`, http.StatusOK)
	if legacyDup["deduplicated"] != true || legacyDup["status"] != "saved" {
		t.Fatalf("legacy duplicate = %+v", legacyDup)
	}
	if _, hasFakeID := legacyDup["inbox_id"]; hasFakeID {
		t.Fatalf("legacy duplicate returned non-existent inbox_id: %+v", legacyDup)
	}
}

func TestInboxRestartRecoveryAndSessionFlushFailureRetry(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPollInterval = 20 * time.Millisecond
		cfg.SessionExtractFallback = time.Hour
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Seed a stale extraction claim for a completed QA and its tool evidence.
	captureAndQueuePairedSession(t, s, "p", "s-flush-rec")
	flushJob, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	beforeRestartIngests := len(fake.ingest)

	// 1. Seed a stale 'processing' inbox item whose receipt is already 'saved' (crash between Ingest and Extract).
	enq := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-recover","message_id":"m-rec","kind":"capture_qa",
		"content":{"question":"recover me","answer":"recovered"}
	}`, http.StatusAccepted)
	inboxID := enq["inbox_id"].(string)
	captureKey := enq["capture_key"].(string)
	_, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, captureKey, "already-ingested-entry"))

	// Keep the separate recovered inbox item on the immediate path.
	s.Inbox().cfg.SessionExtractFallback = 0

	// Start recovers both stale processing rows; s-recover skips duplicate Ingest and runs Extract; s-flush-rec flushes.
	s.Inbox().Start(ctx)
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if len(fake.ingest) != beforeRestartIngests {
		t.Fatalf("recovery replayed saved materials: before=%d after=%d", beforeRestartIngests, len(fake.ingest))
	}
	if len(fake.extract) != 2 {
		t.Fatalf("expected 2 extracts (1 recovered QA + 1 recovered flush), got %d", len(fake.extract))
	}
	gotInbox, err := store.GetInboxItem(ctx, inboxID)
	must(t, err)
	if gotInbox.Status != "succeeded" {
		t.Fatalf("recovered inbox item status = %q", gotInbox.Status)
	}
	gotFlush, err := store.GetSessionFlushJob(ctx, "ds", "s-flush-rec")
	must(t, err)
	if gotFlush.Status != "succeeded" || gotFlush.ID != flushJob.ID {
		t.Fatalf("recovered flush job = %+v", gotFlush)
	}

	s.Inbox().cfg.SessionExtractFallback = time.Hour
	// 3. Session flush failure surfaces in InboxSummary and retries cleanly via POST /api/projects/{id}/retry.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-fail-flush","message_id":"m-ff","kind":"capture_trace",
		"content":{"origin_function":"Bash"}
	}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected trace to process")
	}
	captureCompletedQA(t, s, "p", "s-fail-flush", "failed-flush-final")
	processExpectedInboxWork(t, s)
	endResp := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-fail-flush"}`, http.StatusAccepted)
	if endResp["queued"] != true || endResp["flush_status"] != "queued" {
		t.Fatalf("session-end = %+v", endResp)
	}
	fake.mu.Lock()
	const bridgeID = "0123abcd1234abcd0123abcd1234abcd"
	fake.extractErr = &engine.EngineError{
		StatusCode: http.StatusBadGateway,
		Code:       "codex_event_unrecognized",
		Message:    "bridge_request_id=" + bridgeID,
		Err:        engine.ErrUnavailable,
	}
	fake.mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected flush job to run and fail")
	}

	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Failed != 2 || len(summary.RecentFailures) != 2 ||
		!strings.HasPrefix(summary.RecentFailures[0].ID, "flush:") ||
		summary.RecentFailures[0].ID != summary.RecentFailures[1].ID {
		t.Fatalf("summary did not expose the failed batch for both QA and evidence: %+v", summary)
	}

	failedAttempt := fake.extract[len(fake.extract)-1].AttemptID
	ingestsBeforeRetry := len(fake.ingest)
	for _, item := range summary.RecentFailures {
		if item.ExtractAttemptID != failedAttempt || item.ExtractFailedPhase != "claimed" ||
			item.ErrorCode != "codex_event_unrecognized" || !strings.Contains(item.LastError, bridgeID) ||
			!strings.Contains(item.Summary, "原文已保存在本机") {
			t.Fatalf("failure evidence does not match its attempt and confirmed save: %+v", item)
		}
	}
	fake.mu.Lock()
	fake.extractErr = nil
	fake.mu.Unlock()
	retryResp := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", http.StatusOK))
	if retryResp["retried_count"] != float64(1) {
		t.Fatalf("retryResp = %+v, want retried_count=1", retryResp)
	}
	repeated := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", http.StatusOK))
	if repeated["retried_count"] != float64(0) {
		t.Fatalf("repeated retry enqueued the same attempt: %+v", repeated)
	}
	s.Inbox().Start(ctx)
	must(t, s.Inbox().Stop(stopCtx))
	if len(fake.ingest) != ingestsBeforeRetry || fake.extract[len(fake.extract)-1].AttemptID == failedAttempt {
		t.Fatalf("retry duplicated ingestion or used an old attempt: %+v", fake.calls)
	}
	summaryAfter, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summaryAfter.Failed != 0 || summaryAfter.Pending != 0 {
		t.Fatalf("summary after retry = %+v", summaryAfter)
	}
}

type parallelBarrierEngine struct {
	*fakeEngine
	mu              sync.Mutex
	activeByDataset map[string]int
	overlapSameDS   bool
	dsAStarted      chan struct{}
	dsBStarted      chan struct{}
	releaseAll      chan struct{}
	parallelSeen    atomic.Bool
}

func (e *parallelBarrierEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	e.mu.Lock()
	if e.activeByDataset == nil {
		e.activeByDataset = make(map[string]int)
	}
	e.activeByDataset[req.Scope.DatasetID]++
	if e.activeByDataset[req.Scope.DatasetID] > 1 {
		e.overlapSameDS = true
	}
	if len(e.activeByDataset) >= 2 && e.activeByDataset["ds"] > 0 && e.activeByDataset["ds-b"] > 0 {
		e.parallelSeen.Store(true)
	}
	e.mu.Unlock()

	switch req.Scope.DatasetID {
	case "ds":
		select {
		case <-e.dsAStarted:
		default:
			close(e.dsAStarted)
		}
	case "ds-b":
		select {
		case <-e.dsBStarted:
		default:
			close(e.dsBStarted)
		}
	}

	select {
	case <-e.releaseAll:
	case <-ctx.Done():
	}

	e.mu.Lock()
	e.activeByDataset[req.Scope.DatasetID]--
	e.mu.Unlock()
	return e.fakeEngine.Ingest(ctx, req)
}

func TestInboxCrossProjectParallelSameProjectSerial(t *testing.T) {
	var barrier *parallelBarrierEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 2
		cfg.InboxPollInterval = 15 * time.Millisecond
		barrier = &parallelBarrierEngine{
			fakeEngine: cfg.Engine.(*fakeEngine),
			dsAStarted: make(chan struct{}),
			dsBStarted: make(chan struct{}),
			releaseAll: make(chan struct{}),
		}
		cfg.Engine = barrier
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-b", Name: "Project B", DatasetID: "ds-b", AutoCapture: true}))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/projects/p-b/acl/agent", `{"access":"maintain"}`, 200)

	// Two items in project p (ds) and one item in project p-b (ds-b).
	for _, req := range []string{
		`{"project_id":"p","session_id":"s-a","message_id":"a1","kind":"capture_trace","content":{"origin_function":"apply_patch"}}`,
		`{"project_id":"p","session_id":"s-a","message_id":"a2","kind":"capture_trace","content":{"origin_function":"Edit"}}`,
		`{"project_id":"p-b","session_id":"s-b","message_id":"b1","kind":"capture_trace","content":{"origin_function":"Bash"}}`,
	} {
		agentRequest(t, s, "/ingest", req, http.StatusAccepted)
	}

	s.Inbox().Start(ctx)
	select {
	case <-barrier.dsAStarted:
	case <-time.After(2 * time.Second):
		close(barrier.releaseAll)
		t.Fatal("timed out waiting for ds-a to start")
	}
	select {
	case <-barrier.dsBStarted:
	case <-time.After(2 * time.Second):
		close(barrier.releaseAll)
		t.Fatal("ds-b was blocked by ds-a; expected cross-project parallelism")
	}
	close(barrier.releaseAll)

	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if !barrier.parallelSeen.Load() {
		t.Fatal("did not observe ds and ds-b executing in parallel")
	}
	barrier.mu.Lock()
	overlap := barrier.overlapSameDS
	barrier.mu.Unlock()
	if overlap {
		t.Fatal("observed concurrent execution on the same dataset_id")
	}
	summary, err := s.Inbox().Summary(ctx, "")
	must(t, err)
	if summary.Succeeded != 3 || summary.Pending != 0 || summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}

func TestInboxEngineUnavailablePauseBackoffAndUserIDPassthrough(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
	})
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Enqueue an item with explicit EngineUserID (simulating trusted Wave 2B MCP remember fallback).
	encoded, err := json.Marshal(inboxPayload{
		Content:      json.RawMessage(`{"question":"mcp q","answer":"mcp a"}`),
		SourceMeta:   engine.SourceMeta{SessionID: "s-mcp"},
		EngineUserID: "mcp-user-42",
		ExtractMode:  captureExtractDefault,
	})
	must(t, err)
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "mcp-item-1", ProjectID: "p", DatasetID: "ds", AgentID: "agent",
		SessionID: "s-mcp", MessageID: "m-mcp-1", Kind: string(engine.IngestKindCaptureQA),
		PayloadJSON: string(encoded),
	})
	must(t, err)

	// Engine returns 503 generation_not_configured -> must pause and requeue to pending (NOT failed).
	fake.mu.Lock()
	fake.ingestErr = &engine.EngineError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "generation_not_configured",
		Message:    "generation model not configured",
		Err:        engine.ErrUnavailable,
	}
	fake.mu.Unlock()

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected 503 engine pause to return worked=false")
	}
	item, err := store.GetInboxItem(ctx, "mcp-item-1")
	must(t, err)
	if item.Status != "pending" {
		t.Fatalf("503 engine unavailable must keep item pending, got %+v", item)
	}
	if !s.Inbox().inExtractBackoff() {
		t.Fatal("expected backoff to be active after 503")
	}

	// Recover engine and clear backoff -> item succeeds and passes UserID to BOTH Ingest and Extract.
	fake.mu.Lock()
	fake.ingestErr = nil
	fake.mu.Unlock()
	s.Inbox().resetExtractBackoff()

	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected item to process after engine recovery")
	}
	if len(fake.ingest) != 2 || len(fake.extract) != 1 {
		t.Fatalf("expected 2 ingest calls (1 paused 503 + 1 recovered) and 1 extract, got %d / %d", len(fake.ingest), len(fake.extract))
	}
	if fake.ingest[1].Scope.UserID != "mcp-user-42" || fake.extract[0].Scope.UserID != "mcp-user-42" {
		t.Fatalf("UserID not passed through: ingest=%+v extract=%+v", fake.ingest[1].Scope, fake.extract[0].Scope)
	}

	// Prune succeeded payload trims payload_json while keeping record.
	pruned, err := s.Inbox().PruneSucceededPayloads(ctx, 0)
	must(t, err)
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	prunedItem, err := store.GetInboxItem(ctx, "mcp-item-1")
	must(t, err)
	if prunedItem.PayloadJSON != "{}" || prunedItem.Status != "succeeded" {
		t.Fatalf("pruned item = %+v", prunedItem)
	}
	_ = fmt.Sprint(slices.Clone([]string{prunedItem.ID}))
}

func TestV4PayloadCompatAndHookEngineUserIDTamperResistance(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
	})
	ctx := context.Background()
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	agent.PrincipalID = "principal-v4-1"
	must(t, store.UpsertAgent(ctx, agent))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Real v4 payload JSON (contains user_id=principal-v4-1, no engine_user_id).
	v4Canonical := `{"content":{"answer":"a","question":"q"},"source_meta":{"session_id":"s-v4"},"user_id":"principal-v4-1","extract_mode":"default"}`
	v4Hash := digest([]byte(v4Canonical))
	v4Key := tupleDigest("agent", "ds", "principal-v4-1", "s-v4", "m-v4", string(engine.IngestKindCaptureQA))
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: v4Key, UserID: "principal-v4-1", DatasetID: "ds", SessionID: "s-v4",
		MessageID: "m-v4", PayloadSHA256: v4Hash, EntryType: string(engine.IngestKindCaptureQA),
	})
	must(t, err)
	v4ItemID := tupleDigest("agent", "ds", v4Key)
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: v4ItemID, ProjectID: "p", DatasetID: "ds", AgentID: "agent",
		SessionID: "s-v4", MessageID: "m-v4", CaptureKey: v4Key,
		Kind: string(engine.IngestKindCaptureQA), PayloadJSON: v4Canonical,
	})
	must(t, err)

	// Resending the same v4 request must deduplicate cleanly (200, NOT 409 capture_conflict).
	dup := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-v4","message_id":"m-v4","kind":"capture_qa",
		"content":{"question":"q","answer":"a"}
	}`, http.StatusOK)
	if dup["deduplicated"] != true || dup["inbox_id"] != v4ItemID {
		t.Fatalf("v4 resend = %+v, want deduplicated with %s", dup, v4ItemID)
	}
	// Worker processing v4 row must still execute under empty owner scope (UserID == "").
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 1 || fake.ingest[0].Scope.UserID != "" || fake.extract[0].Scope.UserID != "" {
		t.Fatalf("v4 row did not use owner scope: worked=%v ingest=%+v extract=%+v", worked, fake.ingest, fake.extract)
	}

	// 2. Hook /ingest attempting to spoof user_id and engine_user_id must NOT change engine Scope.UserID.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-spoof","message_id":"m-spoof","kind":"capture_qa",
		"user_id":"spoofed-user","engine_user_id":"spoofed-engine-user",
		"content":{"question":"spoof","answer":"blocked"}
	}`, http.StatusAccepted)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 2 || fake.ingest[1].Scope.UserID != "" || fake.extract[1].Scope.UserID != "" {
		t.Fatalf("hook request spoofed engine Scope.UserID: ingest=%+v extract=%+v", fake.ingest[1].Scope, fake.extract[1].Scope)
	}
}

func TestSessionFlushFairnessAndInFlightRerun(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = time.Hour
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Fairness: Session A has a ready session_flush_job while Session B has 5 pending traces in the same project.
	captureAndQueuePairedSession(t, s, "p", "sess-a")
	s.Inbox().claimMu.Lock()
	clear(s.Inbox().preferFlush)
	s.Inbox().claimMu.Unlock()
	for i := range 5 {
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"sess-b","message_id":"mb-%d","kind":"capture_trace",
			"content":{"origin_function":"apply_patch"}
		}`, i), http.StatusAccepted)
	}

	// Within 2 ProcessOnce calls, sess-a flush MUST run without waiting for all 5 sess-b traces to drain.
	for range 2 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected work to be processed")
		}
	}
	jobA, err := store.GetSessionFlushJob(ctx, "ds", "sess-a")
	must(t, err)
	if jobA.Status != "succeeded" {
		t.Fatalf("sess-a flush was starved by sess-b traces: %+v", jobA)
	}
	// Drain remaining sess-b traces cleanly.
	for {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}

	// 2. In-flight flush + new completed turn + second /session-end must trigger an automatic second flush after the first completes.
	firstFlushStarted := make(chan struct{})
	releaseFirstFlush := make(chan struct{})
	var flushCalls atomic.Int32
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		call := flushCalls.Add(1)
		if call == 1 {
			close(firstFlushStarted)
			<-releaseFirstFlush
		}
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	captureCompletedQA(t, s, "p", "sess-b", "first-final")
	processExpectedInboxWork(t, s)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-b"}`, http.StatusAccepted)
	s.Inbox().Start(ctx)
	select {
	case <-firstFlushStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first flush to start")
	}

	// While first flush is processing, finish another turn and send a second /session-end.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-b","message_id":"mb-late","kind":"capture_trace",
		"content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)
	captureCompletedQA(t, s, "p", "sess-b", "second-final")
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-b"}`, http.StatusAccepted)

	close(releaseFirstFlush)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if flushCalls.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if flushCalls.Load() != 2 {
		t.Fatalf("expected 2 flush extracts (initial + rerun), got %d", flushCalls.Load())
	}
	jobB, err := store.GetSessionFlushJob(ctx, "ds", "sess-b")
	must(t, err)
	if jobB.Status != "succeeded" || jobB.RerunRequested {
		t.Fatalf("unexpected final sess-b flush job: %+v", jobB)
	}
	_ = fake
}

func TestInboxAutoPrunePreservesArchivedPayload(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPruneInterval = 1
		cfg.InboxPruneRetention = time.Nanosecond
	})
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	enq := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-prune","message_id":"m-prune","kind":"capture_qa",
		"content":{"question":"prune me","answer":"automatically"}
	}`, http.StatusAccepted)
	id := enq["inbox_id"].(string)

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected item to process")
	}
	// Auto-prune retains archived content at completion.
	item, err := store.GetInboxItem(ctx, id)
	must(t, err)
	if item.Status != "succeeded" || !strings.Contains(item.PayloadJSON, "prune me") {
		t.Fatalf("expected preserved archive on succeeded item, got %+v", item)
	}
	// Resending the same /ingest must still deduplicate cleanly via capture_receipts.
	dup := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-prune","message_id":"m-prune","kind":"capture_qa",
		"content":{"question":"prune me","answer":"automatically"}
	}`, http.StatusOK)
	if dup["deduplicated"] != true || dup["inbox_id"] != id {
		t.Fatalf("duplicate after auto-prune = %+v", dup)
	}
}

func TestPerDatasetPreferFlushAndFailedRerunRecovery(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 2
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = time.Hour
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-b", Name: "Project B", DatasetID: "ds-b", AutoCapture: true}))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/projects/p-b/acl/agent", `{"access":"maintain"}`, 200)

	// Seed ready flush in ds (sess-a) AND ready flush in ds-b (sess-b-flush), plus 3 traces in ds (sess-a-other).
	captureAndQueuePairedSession(t, s, "p", "sess-a")
	captureAndQueuePairedSession(t, s, "p-b", "sess-b-flush")
	s.Inbox().claimMu.Lock()
	clear(s.Inbox().preferFlush)
	s.Inbox().claimMu.Unlock()
	for i := range 3 {
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"sess-a-other","message_id":"mo-%d","kind":"capture_trace",
			"content":{"origin_function":"apply_patch"}
		}`, i), http.StatusAccepted)
	}

	// Step 1: claims a trace in ds -> sets preferFlush["ds"] = true.
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected trace in ds")
	}
	// Simulate ds-b clearing its own preference without affecting ds.
	s.Inbox().claimMu.Lock()
	s.Inbox().preferFlush["ds-b"] = true
	s.Inbox().claimMu.Unlock()

	// Next 2 calls: both ds and ds-b flushes MUST run before remaining traces in ds finish.
	for range 2 {
		worked, err = s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected flush to run")
		}
	}
	jobA, err := store.GetSessionFlushJob(ctx, "ds", "sess-a")
	must(t, err)
	jobB, err := store.GetSessionFlushJob(ctx, "ds-b", "sess-b-flush")
	must(t, err)
	if jobA.Status != "succeeded" || jobB.Status != "succeeded" {
		t.Fatalf("per-dataset preferFlush did not run both flushes: jobA=%+v jobB=%+v", jobA, jobB)
	}

	// Drain remaining traces.
	for {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}

	// Failed flush with rerun_requested=1 must automatically re-run and succeed on the second attempt.
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var attempts atomic.Int32
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
		if attempts.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
			return engine.ExtractResult{}, errors.New("transient first flush failure")
		}
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	captureCompletedQA(t, s, "p", "sess-a-other", "first-final")
	processExpectedInboxWork(t, s)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-a-other"}`, http.StatusAccepted)
	s.Inbox().Start(ctx)
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first flush")
	}
	// A later trace belongs to the next batch even when the active flush fails.
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"sess-a-other","message_id":"later-trace","kind":"capture_trace","content":{"origin_function":"apply_patch"}}`, http.StatusAccepted)
	captureCompletedQA(t, s, "p", "sess-a-other", "second-final")
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-a-other"}`, http.StatusAccepted)
	close(releaseFirst)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if attempts.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if attempts.Load() != 2 {
		t.Fatalf("expected second batch to run after the failed first batch, got attempts=%d", attempts.Load())
	}
	finalJob, err := store.GetSessionFlushJob(ctx, "ds", "sess-a-other")
	must(t, err)
	if finalJob.Status != "succeeded" || finalJob.RerunRequested {
		t.Fatalf("unexpected final job after failed-then-rerun: %+v", finalJob)
	}
}

func TestInboxHTTP500AndOfficialExtractFailedMarkFailedInsteadOfInfiniteRetry(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	enqueueQA := func(msgID string) string {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"s-500","message_id":%q,"kind":"capture_qa",
			"content":{"question":"q-%s","answer":"a-%s"}
		}`, msgID, msgID, msgID), http.StatusAccepted)
		return res["inbox_id"].(string)
	}

	// 1. HTTP 500 from engine extract must mark item failed immediately instead of requeuing forever,
	// and classify as engine_internal_error rather than "提炼服务暂时无法连接".
	id500 := enqueueQA("m-500")
	fake.mu.Lock()
	fake.extractErr = &engine.EngineError{
		StatusCode: http.StatusInternalServerError,
		Code:       "engine_internal_error",
		Message:    "engine runner internal error (fd_limit_exceeded)",
		Err:        engine.ErrInternal,
	}
	fake.mu.Unlock()
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected HTTP 500 extract error to finalize attempt (worked=true)")
	}
	item500, err := store.GetInboxItem(ctx, id500)
	must(t, err)
	if item500.Status != "failed" || item500.Attempts != 1 {
		t.Fatalf("HTTP 500 must mark failed on attempt 1, got %+v", item500)
	}
	summary500, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if len(summary500.RecentFailures) != 1 ||
		summary500.RecentFailures[0].ErrorCode != "engine_internal_error" ||
		!strings.Contains(summary500.RecentFailures[0].Summary, "文件句柄不足") ||
		strings.Contains(summary500.RecentFailures[0].Summary, "暂时无法连接") {
		t.Fatalf("HTTP 500 failure summary misclassified: %+v", summary500.RecentFailures)
	}

	// 2. HTTP 503 official_extract_failed must also mark item failed (not pause/requeue forever)
	// and display the reason as unrecorded.
	id503Extract := enqueueQA("m-503-extract")
	fake.mu.Lock()
	fake.extractErr = &engine.EngineError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "official_extract_failed",
		Message:    "engine runner rejected the request",
		Err:        engine.ErrUnavailable,
	}
	fake.mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected 503 official_extract_failed to finalize attempt")
	}
	item503, err := store.GetInboxItem(ctx, id503Extract)
	must(t, err)
	if item503.Status != "failed" || item503.Attempts != 1 {
		t.Fatalf("503 official_extract_failed must mark failed, got %+v", item503)
	}
	summary503, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	found503 := false
	for _, f := range summary503.RecentFailures {
		if f.ID == id503Extract {
			found503 = true
			if f.ErrorCode != "official_extract_failed" || !strings.Contains(f.Summary, "原因未记录") {
				t.Fatalf("503 official_extract_failed misclassified: %+v", f)
			}
		}
	}
	if !found503 {
		t.Fatalf("503 official_extract_failed missing from RecentFailures: %+v", summary503.RecentFailures)
	}

	// 3. Transport-level unavailable (StatusCode 0) must still pause and keep item pending.
	idDown := enqueueQA("m-down")
	fake.mu.Lock()
	fake.extractErr = &engine.EngineError{
		StatusCode: 0,
		Code:       "unavailable",
		Message:    "contact engine runner",
		Err:        engine.ErrUnavailable,
	}
	fake.mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected transport-level unavailable to pause (worked=false)")
	}
	itemDown, err := store.GetInboxItem(ctx, idDown)
	must(t, err)
	if itemDown.Status != "pending" {
		t.Fatalf("transport-level unavailable must keep item pending, got %+v", itemDown)
	}
}

func TestInboxSessionQACoalescingAndDatasetCooldown(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 4
		cfg.DatasetExtractCooldown = 15 * time.Second
	})
	s.Inbox().now = func() time.Time { return now }
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	enqueueQA := func(sess, msg string) {
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":%q,"message_id":%q,"kind":"capture_qa",
			"content":{"question":"q-%s","answer":"a-%s"}
		}`, sess, msg, msg, msg), http.StatusAccepted)
	}

	// 1. Three Q&A turns in one session ingest immediately with ZERO Extract calls (below the threshold and before the deadline).
	for i := 1; i <= 3; i++ {
		enqueueQA("sess-deb", fmt.Sprintf("m%d", i))
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatalf("turn %d did not ingest", i)
		}
	}
	if len(fake.ingest) != 3 || len(fake.extract) != 0 {
		t.Fatalf("after 3 debounced turns: ingests=%d extracts=%d, want 3/0", len(fake.ingest), len(fake.extract))
	}
	// Still inside 60s fallback window at +30s -> ProcessOnce does NOT trigger Extract.
	now = now.Add(30 * time.Second)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked {
		t.Fatalf("ProcessOnce before the fallback deadline = (%v, %v), want (false, nil)", worked, err)
	}

	// 2. 4th Q&A hits BatchSize=4 -> promotes session flush to immediate -> 1 single Extract for all 4 turns!
	enqueueQA("sess-deb", "m4")
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 4 || len(fake.extract) != 0 {
		t.Fatalf("4th turn ingest unexpected: worked=%v ingests=%d extracts=%d", worked, len(fake.ingest), len(fake.extract))
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 || len(fake.extract[0].SessionIDs) != 1 || fake.extract[0].SessionIDs[0] != "sess-deb" {
		t.Fatalf("batch-threshold flush unexpected: worked=%v extracts=%+v", worked, fake.extract)
	}

	// 3. Another session in the SAME dataset arrives inside 15s cooldown with /session-end:
	// fast Ingest must STILL run immediately, while heavy Extract waits until cooldown elapses.
	now = now.Add(5 * time.Second)
	enqueueQA("sess-next", "m1")
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-next"}`, http.StatusAccepted)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 5 || len(fake.extract) != 1 {
		t.Fatalf("fast ingest during dataset cooldown failed: worked=%v ingests=%d extracts=%d", worked, len(fake.ingest), len(fake.extract))
	}
	// Still inside 15s cooldown (+5s of 15s) -> flush must wait.
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || len(fake.extract) != 1 {
		t.Fatalf("flush bypassed dataset cooldown: worked=%v err=%v extracts=%d", worked, err, len(fake.extract))
	}
	// After cooldown elapses (+16s total) -> flush runs cleanly!
	now = now.Add(11 * time.Second)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 2 || fake.extract[1].SessionIDs[0] != "sess-next" {
		t.Fatalf("flush after cooldown unexpected: worked=%v extracts=%+v", worked, fake.extract)
	}
	jobNext, err := store.GetSessionFlushJob(ctx, "ds", "sess-next")
	must(t, err)
	if jobNext.Status != "succeeded" {
		t.Fatalf("sess-next flush status = %+v", jobNext)
	}
}

func TestInboxDirectSessionQABatchCoalescing(t *testing.T) {
	// Even with session batching disabled (0), pending capture_qa rows in the same session
	// coalesce into ONE Extract call instead of N separate improve() calls.
	s, store, fake := testServer(t, func(cfg *Config) { cfg.InboxWorkers = 1 })
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	ids := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"sess-coal","message_id":"mc-%d","kind":"capture_qa",
			"content":{"question":"q-%d","answer":"a-%d"}
		}`, i, i, i), http.StatusAccepted)
		ids = append(ids, res["inbox_id"].(string))
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected coalesced batch to process")
	}
	if len(fake.ingest) != 5 || len(fake.extract) != 1 {
		t.Fatalf("coalesced 5 Q&As produced ingests=%d extracts=%d, want 5/1", len(fake.ingest), len(fake.extract))
	}
	for _, id := range ids {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("item %s status = %q, want succeeded", id, it.Status)
		}
	}
}

func TestInboxFastIngestDrainsDuringSlowSessionFlush(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 3
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Seed one saved session receipt + ready session_flush_job on dataset "ds".
	_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-slow", UserID: "agent", DatasetID: "ds", SessionID: "sess-slow",
		MessageID: "m0", PayloadSHA256: "sha0", EntryType: "capture_qa",
	})
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, "ck-slow", "e0"))
	if !s.Inbox().ScheduleSessionFlush("ds", "sess-slow") {
		t.Fatal("failed to schedule sess-slow flush")
	}

	flushStarted := make(chan struct{})
	releaseFlush := make(chan struct{})
	var extractCalls atomic.Int32
	var activeExtracts atomic.Int32
	var extractOverlap atomic.Bool
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		if activeExtracts.Add(1) > 1 {
			extractOverlap.Store(true)
		}
		defer activeExtracts.Add(-1)
		if extractCalls.Add(1) == 1 {
			close(flushStarted)
			<-releaseFlush
		}
		return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
	}
	eng.mu.Unlock()

	s.Inbox().Start(ctx)
	select {
	case <-flushStarted:
	case <-time.After(2 * time.Second):
		close(releaseFlush)
		t.Fatal("timed out waiting for slow session flush to start")
	}

	// While Worker 1 is STILL blocked inside slow Extract("ds"), enqueue fast traces,
	// debounced owner Q&As, and a heavy document on the SAME dataset "ds".
	var fastIDs []string
	for i := range 5 {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"sess-live","message_id":"tr-%d","kind":"capture_trace",
			"content":{"origin_function":"apply_patch"}
		}`, i), http.StatusAccepted)
		fastIDs = append(fastIDs, res["inbox_id"].(string))
	}
	for i := range 2 {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"sess-live","message_id":"qa-%d","kind":"capture_qa",
			"content":{"question":"q-%d","answer":"a-%d"}
		}`, i, i, i), http.StatusAccepted)
		fastIDs = append(fastIDs, res["inbox_id"].(string))
	}
	docRes := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-doc","message_id":"doc-1","kind":"document",
		"content":"heavy manual doc"
	}`, http.StatusAccepted)
	docID := docRes["inbox_id"].(string)

	// All 7 fast items MUST drain completely while sess-slow is still blocked in Extract!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, id := range fastIDs {
			it, getErr := store.GetInboxItem(ctx, id)
			must(t, getErr)
			if it.Status != "succeeded" {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, id := range fastIDs {
		it, getErr := store.GetInboxItem(ctx, id)
		must(t, getErr)
		if it.Status != "succeeded" {
			close(releaseFlush)
			t.Fatalf("fast item %s (%s) starved behind slow session flush: status=%q", id, it.Kind, it.Status)
		}
	}
	// Heavy document must still be pending (serialized with active extract on ds).
	docBefore, err := store.GetInboxItem(ctx, docID)
	must(t, err)
	if docBefore.Status != "pending" {
		close(releaseFlush)
		t.Fatalf("document item did not wait for active extract on ds: status=%q", docBefore.Status)
	}

	// Unblock slow session flush -> document must now finish cleanly with zero extract overlap.
	close(releaseFlush)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		docAfter, getErr := store.GetInboxItem(ctx, docID)
		must(t, getErr)
		if docAfter.Status == "succeeded" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if extractOverlap.Load() {
		t.Fatal("observed overlapping Extract calls on the same dataset")
	}
	docFinal, err := store.GetInboxItem(ctx, docID)
	must(t, err)
	if docFinal.Status != "succeeded" {
		t.Fatalf("document item status after flush release = %q, want succeeded", docFinal.Status)
	}
	jobSlow, err := store.GetSessionFlushJob(ctx, "ds", "sess-slow")
	must(t, err)
	if jobSlow.Status != "succeeded" {
		t.Fatalf("sess-slow flush status = %+v, want succeeded", jobSlow)
	}
}

func TestInboxFastIngestNeverStarvesWhenAllExtractSlotsSaturated(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 4
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	projects := []struct{ id, ds string }{
		{"p", "ds"},
		{"p2", "ds-2"},
		{"p3", "ds-3"},
		{"p4", "ds-4"},
	}
	for _, pr := range projects {
		if pr.id != "p" {
			must(t, store.UpsertProject(ctx, domain.Project{ID: pr.id, Name: pr.id, DatasetID: pr.ds, AutoCapture: true}))
		}
		manage(t, s, "PUT", "/api/projects/"+pr.id+"/acl/agent", `{"access":"maintain"}`, 200)
		key := "ck-" + pr.ds
		_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: key, UserID: "agent", DatasetID: pr.ds, SessionID: "slow-" + pr.ds,
			MessageID: "m0", PayloadSHA256: "sha0", EntryType: "capture_qa",
		})
		must(t, err)
		must(t, store.MarkCaptureReceiptSaved(ctx, key, "e0"))
		if !s.Inbox().ScheduleSessionFlush(pr.ds, "slow-"+pr.ds) {
			t.Fatalf("failed to schedule slow flush for %s", pr.ds)
		}
	}

	releaseFlushes := make(chan struct{})
	var activeExtracts atomic.Int32
	var maxExtracts atomic.Int32
	threeActive := make(chan struct{})
	var threeOnce sync.Once
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
		cur := activeExtracts.Add(1)
		for {
			prev := maxExtracts.Load()
			if cur <= prev || maxExtracts.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= 3 {
			threeOnce.Do(func() { close(threeActive) })
		}
		<-releaseFlushes
		activeExtracts.Add(-1)
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	s.Inbox().Start(ctx)
	select {
	case <-threeActive:
	case <-time.After(3 * time.Second):
		close(releaseFlushes)
		t.Fatalf("timed out waiting for 3 concurrent extracts (got max=%d)", maxExtracts.Load())
	}
	// Give workers a brief moment to verify the 4th worker is NEVER stolen by the 4th slow flush.
	time.Sleep(60 * time.Millisecond)
	if got := maxExtracts.Load(); got != 3 {
		close(releaseFlushes)
		t.Fatalf("max concurrent extracts = %d, want 3 (must reserve 1 fast-lane worker)", got)
	}

	// Seed a pending catalog publish on ds-4 AND a poisoned fast-lane row (wrong source_meta
	// type) at the head of ds-4's queue. Neither may starve valid fast items under saturation!
	must(t, store.MarkCatalogPublishFailed(ctx, "ds-4", "p4", "transient"))
	_, err := store.DB().ExecContext(ctx, `UPDATE catalog SET publish_phase='pending' WHERE dataset_id='ds-4'`)
	must(t, err)
	poisonItem, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "poison-fast-head", ProjectID: "p4", DatasetID: "ds-4", AgentID: "agent",
		SessionID: "live-ds-4", MessageID: "poison-1", Kind: "capture_trace",
		PayloadJSON: `{"extract_mode":"default","source_meta":1,"content":{}}`,
	})
	must(t, err)

	// Enqueue fast traces & debounced Q&As across ALL 4 datasets (both active-extract and waiting).
	var fastIDs []string
	for _, pr := range projects {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":%q,"session_id":"live-%s","message_id":"tr-sat","kind":"capture_trace",
			"content":{"origin_function":"apply_patch"}
		}`, pr.id, pr.ds), http.StatusAccepted)
		fastIDs = append(fastIDs, res["inbox_id"].(string))
		resQA := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":%q,"session_id":"live-%s","message_id":"qa-sat","kind":"capture_qa",
			"content":{"question":"q","answer":"a"}
		}`, pr.id, pr.ds), http.StatusAccepted)
		fastIDs = append(fastIDs, resQA["inbox_id"].(string))
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, id := range fastIDs {
			it, err := store.GetInboxItem(ctx, id)
			must(t, err)
			if it.Status != "succeeded" {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, id := range fastIDs {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			close(releaseFlushes)
			t.Fatalf("fast item %s starved under 4-dataset saturation: status=%q", id, it.Status)
		}
	}
	poisonAfter, err := store.GetInboxItem(ctx, poisonItem.ID)
	must(t, err)
	if poisonAfter.Status != "failed" {
		close(releaseFlushes)
		t.Fatalf("poison fast-lane item status = %q, want failed (must not spin-lock fast lane)", poisonAfter.Status)
	}

	close(releaseFlushes)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		done := 0
		for _, pr := range projects {
			j, err := store.GetSessionFlushJob(ctx, pr.ds, "slow-"+pr.ds)
			must(t, err)
			if j.Status == "succeeded" {
				done++
			}
		}
		if done == len(projects) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))
	if maxExtracts.Load() > 3 {
		t.Fatalf("max concurrent extracts exceeded reserved fast-lane cap: %d", maxExtracts.Load())
	}

	// Verify a slow heavy document extract on dataset "ds" ALSO allows same-dataset fast traces.
	docStarted := make(chan struct{})
	releaseDoc := make(chan struct{})
	var docOnce sync.Once
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
		docOnce.Do(func() { close(docStarted) })
		<-releaseDoc
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"doc-sess","message_id":"doc-heavy","kind":"document","content":"heavy doc"
	}`, http.StatusAccepted)
	s.Inbox().Start(ctx)
	select {
	case <-docStarted:
	case <-time.After(2 * time.Second):
		close(releaseDoc)
		t.Fatal("timed out waiting for document extract to start")
	}
	traceRes := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"live-ds","message_id":"tr-during-doc","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)
	traceID := traceRes["inbox_id"].(string)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		it, getErr := store.GetInboxItem(ctx, traceID)
		must(t, getErr)
		if it.Status == "succeeded" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	itDocTrace, err := store.GetInboxItem(ctx, traceID)
	must(t, err)
	close(releaseDoc)
	stopCtx2, cancel2 := context.WithTimeout(ctx, 2*time.Second)
	defer cancel2()
	must(t, s.Inbox().Stop(stopCtx2))
	if itDocTrace.Status != "succeeded" {
		t.Fatalf("same-dataset trace starved behind heavy document extract: status=%q", itDocTrace.Status)
	}
}

func TestInboxFastPathDecoupledFromModelGateAndExtractBackoff(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
	})
	s.Inbox().now = func() time.Time { return now }
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Model unverified gate closed: fast-lane capture_trace and deferred capture_qa MUST still
	// persist to succeeded, while heavy document and session_flush_job stay safely pending.
	s.startupModelMu.Lock()
	s.startupModelErr = "model_unverified_test"
	s.startupModelMu.Unlock()

	docRes := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-gate","message_id":"doc-1","kind":"document","content":"heavy doc"
	}`, http.StatusAccepted)
	docID := docRes["inbox_id"].(string)
	traceRes := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-gate","message_id":"tr-1","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)
	traceID := traceRes["inbox_id"].(string)
	qaRes := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-gate","message_id":"qa-1","kind":"capture_qa",
		"content":{"question":"q-unverified","answer":"a-unverified"}
	}`, http.StatusAccepted)
	qaID := qaRes["inbox_id"].(string)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-gate"}`, http.StatusAccepted)

	for range 2 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected fast-lane item to drain while model unverified")
		}
	}
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked {
		t.Fatalf("heavy items must stay paused while model unverified: worked=%v err=%v", worked, err)
	}
	for _, id := range []string{traceID, qaID} {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("fast item %s (%s) blocked by unverified model: status=%q", id, it.Kind, it.Status)
		}
	}
	docItem, err := store.GetInboxItem(ctx, docID)
	must(t, err)
	if docItem.Status != "pending" {
		t.Fatalf("heavy document must stay pending while model unverified, got %q", docItem.Status)
	}
	if len(fake.extract) != 0 {
		t.Fatalf("expected 0 extracts while model unverified, got %d", len(fake.extract))
	}

	// 2. Restore model gate, activate extractBackoff: fast items STILL drain without clearing extractBackoff.
	s.startupModelMu.Lock()
	s.startupModelErr = ""
	s.startupModelMu.Unlock()
	s.Inbox().advanceExtractBackoff()
	if !s.Inbox().inExtractBackoff() {
		t.Fatal("expected extractBackoff active")
	}

	trace2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"tr-2","kind":"capture_trace",
		"content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qa2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"qa-2","kind":"capture_qa",
		"content":{"question":"q-backoff","answer":"a-backoff"}
	}`, http.StatusAccepted)["inbox_id"].(string)

	for range 2 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected fast-lane item to drain during extractBackoff")
		}
	}
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked {
		t.Fatalf("heavy items must stay paused during extractBackoff: worked=%v err=%v", worked, err)
	}
	for _, id := range []string{trace2, qa2} {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("fast item %s blocked by extractBackoff: status=%q", id, it.Status)
		}
	}
	if !s.Inbox().inExtractBackoff() {
		t.Fatal("fast-lane ingest must not prematurely clear extractBackoff")
	}
	if len(fake.extract) != 0 {
		t.Fatalf("expected 0 extracts during extractBackoff, got %d", len(fake.extract))
	}
}

func TestInboxSmartCooldownSkipsLongExtractsAndAppliesToShortExtracts(t *testing.T) {
	now := time.Date(2026, 11, 28, 11, 0, 0, 0, time.UTC)
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.DatasetExtractCooldown = 15 * time.Second
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	s.Inbox().now = func() time.Time { return now }
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	seedFlush := func(sess string) {
		key := "ck-cool-" + sess
		_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: key, UserID: "agent", DatasetID: "ds", SessionID: sess,
			MessageID: "m1", PayloadSHA256: "sha1", EntryType: "capture_qa",
		})
		must(t, err)
		must(t, store.MarkCaptureReceiptSaved(ctx, key, "e-"+sess))
		if !s.Inbox().ScheduleSessionFlush("ds", sess) {
			t.Fatalf("failed to schedule flush for %s", sess)
		}
	}

	var durations = map[string]time.Duration{
		"sess-long":        35 * time.Second, // >= 30s -> NO cooldown
		"sess-short":       5 * time.Second,  // < 30s  -> 15s cooldown
		"sess-after-short": 2 * time.Second,
	}
	var ran []string
	eng.mu.Lock()
	eng.extractHook = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		sid := req.SessionIDs[0]
		ran = append(ran, sid)
		if d := durations[sid]; d > 0 {
			now = now.Add(d)
		}
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	// 1. Long extract (>=30s) followed immediately by sess-short MUST chain with ZERO cooldown wait!
	seedFlush("sess-long")
	seedFlush("sess-short")
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected sess-long to run")
	}
	// Do NOT advance clock: sess-short must run immediately because sess-long took 35s (>=30s).
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected sess-short to chain immediately after 35s long extract without cooldown")
	}

	// 2. sess-short took 5s (<30s) -> 15s cooldown MUST block sess-after-short until +15s!
	seedFlush("sess-after-short")
	now = now.Add(10 * time.Second)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked {
		t.Fatalf("expected 15s cooldown after 5s short extract, got worked=%v err=%v", worked, err)
	}
	now = now.Add(6 * time.Second)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected sess-after-short to run after 15s cooldown elapsed")
	}
	if !slices.Equal(ran, []string{"sess-long", "sess-short", "sess-after-short"}) {
		t.Fatalf("extract order = %v", ran)
	}
}

func TestGatewayShutdownBarrierRequeuesBeforeStoreClose(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPollInterval = 15 * time.Millisecond
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-stop", UserID: "agent", DatasetID: "ds", SessionID: "sess-stop",
		MessageID: "m1", PayloadSHA256: "sha1", EntryType: "capture_qa",
	})
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, "ck-stop", "e-stop"))
	if !s.Inbox().ScheduleSessionFlush("ds", "sess-stop") {
		t.Fatal("failed to schedule flush")
	}
	beforeJob, err := store.GetSessionFlushJob(ctx, "ds", "sess-stop")
	must(t, err)

	started := make(chan struct{})
	var extractCancelled atomic.Bool
	eng.mu.Lock()
	eng.extractHook = func(extractCtx context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
		close(started)
		<-extractCtx.Done()
		extractCancelled.Store(true)
		return engine.ExtractResult{}, extractCtx.Err()
	}
	eng.mu.Unlock()

	s.Inbox().Start(ctx)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight extract")
	}

	// Even with a short 100ms Shutdown timeout (well below worker's blocked extract), Shutdown MUST
	// cancel the worker and wait for RequeueSessionFlush to finish BEFORE returning so store.Close()
	// never races with SQLite requeue writes.
	stopCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	shutdownErr := s.Shutdown(stopCtx)
	if shutdownErr != nil && !errors.Is(shutdownErr, context.DeadlineExceeded) {
		t.Fatalf("unexpected Shutdown error: %v", shutdownErr)
	}
	if !extractCancelled.Load() {
		t.Fatal("Shutdown did not cancel blocked extract")
	}
	afterJob, err := store.GetSessionFlushJob(ctx, "ds", "sess-stop")
	must(t, err)
	if afterJob.Status != "unknown" || afterJob.FirstQueuedAt != beforeJob.FirstQueuedAt {
		t.Fatalf("shutdown did not preserve the unconfirmed flush with preserved first_queued_at: before=%+v after=%+v", beforeJob, afterJob)
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Running {
		t.Fatal("InboxWorker still marked running after Shutdown returned")
	}
	s.Inbox().mu.Lock()
	activeRun := s.Inbox().run
	s.Inbox().mu.Unlock()
	if activeRun != nil {
		select {
		case <-activeRun.done:
		default:
			t.Fatal("InboxWorker goroutines did not exit before Shutdown returned")
		}
	}
}

func TestInbox409IdempotencyConflictFailsTerminallyWhileHandoff409Requeues(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Permanent 409 idempotency_key_conflict must mark failed immediately (no infinite retry loop).
	permID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-409","message_id":"m-perm","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	fake.mu.Lock()
	fake.ingestErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "idempotency_key_conflict",
		Message:    "engine runner rejected the request",
		Err:        engine.ErrConflict,
	}
	fake.mu.Unlock()
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected permanent 409 idempotency_key_conflict to finalize attempt (worked=true)")
	}
	permItem, err := store.GetInboxItem(ctx, permID)
	must(t, err)
	if permItem.Status != "failed" || permItem.Attempts != 1 {
		t.Fatalf("permanent 409 must transition to terminal failed, got %+v", permItem)
	}
	if s.Inbox().inIngestBackoff() || s.Inbox().inExtractBackoff() {
		t.Fatal("permanent 409 must not trigger ingest/extract backoff")
	}

	// 2. Retryable model handoff 409 (generation_handoff_in_progress) must requeue pending with backoff.
	handoffID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-409-ok","message_id":"m-handoff","kind":"capture_trace",
		"content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	fake.mu.Lock()
	fake.ingestErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "generation_handoff_in_progress",
		Message:    "engine runner rejected the request",
		Err:        engine.ErrConflict,
	}
	fake.mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected retryable handoff 409 to pause (worked=false)")
	}
	handoffItem, err := store.GetInboxItem(ctx, handoffID)
	must(t, err)
	if handoffItem.Status != "pending" {
		t.Fatalf("handoff 409 must keep item pending, got %+v", handoffItem)
	}
	if !s.Inbox().inIngestBackoff() {
		t.Fatal("expected ingestBackoff active after fast-lane handoff 409")
	}
}

func TestInboxFastPathUnblockedDuringModelApplyLockAndNoIngest503Spin(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Hold generationMu (simulating an in-progress model applying handoff) and verify
	// fast-lane capture_trace and deferred capture_qa drain immediately without blocking!
	s.generationMu.Lock()
	traceID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-apply","message_id":"tr-apply","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qaID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-apply","message_id":"qa-apply","kind":"capture_qa",
		"content":{"question":"q-apply","answer":"a-apply"}
	}`, http.StatusAccepted)["inbox_id"].(string)

	for range 2 {
		done := make(chan struct{})
		var worked bool
		var err error
		go func() {
			worked, err = s.Inbox().ProcessOnce(ctx)
			close(done)
		}()
		select {
		case <-done:
			must(t, err)
			if !worked {
				s.generationMu.Unlock()
				t.Fatal("expected fast item to drain while generationMu is locked")
			}
		case <-time.After(1 * time.Second):
			s.generationMu.Unlock()
			t.Fatal("ProcessOnce blocked on generationMu instead of draining fast-lane item")
		}
	}
	// With no more fast items while generationMu is locked, ProcessOnce returns non-blockingly.
	doneEmpty := make(chan struct{})
	go func() {
		_, _ = s.Inbox().ProcessOnce(ctx)
		close(doneEmpty)
	}()
	select {
	case <-doneEmpty:
	case <-time.After(1 * time.Second):
		s.generationMu.Unlock()
		t.Fatal("ProcessOnce blocked on generationMu when idle during model switch")
	}
	s.generationMu.Unlock()
	for _, id := range []string{traceID, qaID} {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("fast item %s did not succeed while generationMu held: %+v", id, it)
		}
	}

	// 2. With model verified (heavyGateOpen=true), fast-lane /ingest returning 503 MUST honor
	// ingestBackoff on subsequent ProcessOnce calls (zero 0ms hot-spin re-claims!).
	spinID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-spin","message_id":"tr-spin","kind":"capture_trace",
		"content":{"origin_function":"Bash"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	fake.mu.Lock()
	fake.ingestErr = &engine.EngineError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "engine_unavailable",
		Message:    "temporarily unavailable",
		Err:        engine.ErrUnavailable,
	}
	beforeCalls := len(fake.ingest)
	fake.mu.Unlock()

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected 503 fast-lane ingest to pause")
	}
	// Immediate second ProcessOnce MUST NOT re-claim spinID while ingestBackoff is active.
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected ingestBackoff to suppress immediate re-claim")
	}
	fake.mu.Lock()
	afterCalls := len(fake.ingest)
	fake.mu.Unlock()
	if afterCalls != beforeCalls+1 {
		t.Fatalf("fast-lane /ingest spun during backoff: calls increased from %d to %d, want +1", beforeCalls, afterCalls)
	}
	spinItem, err := store.GetInboxItem(ctx, spinID)
	must(t, err)
	if spinItem.Status != "pending" || spinItem.Attempts != 1 {
		t.Fatalf("spinItem = %+v, want pending with attempts=1", spinItem)
	}
}

type blockingStatusModels struct {
	*fakeEngine
	calls   atomic.Int32
	entered chan struct{}
	once    sync.Once
	release <-chan struct{}
}

func (b *blockingStatusModels) ModelStatus(ctx context.Context) (engine.ModelStatusResult, error) {
	b.calls.Add(1)
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return engine.ModelStatusResult{}, ctx.Err()
	}
	return b.fakeEngine.ModelStatus(ctx)
}

func TestInboxReservedFastWorkerNeverStallsInExpectedDigestDuringModelApply(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var bm *blockingStatusModels
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 2
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
		cfg.InboxPollInterval = 10 * time.Millisecond
	})
	bm = &blockingStatusModels{fakeEngine: fake, entered: entered, release: release}
	s.cfg.Models = bm

	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Fast queue starts EMPTY; seed a pending handoff so heavy worker falls into expectedDigest
	// and blocks inside reconcileHandoffsLocked -> ModelStatus while holding generationMu.
	must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
		OperationID: "op-fast-reserve", ProfileID: "default", ProfileRevision: 1,
		Digest: "pending-digest", PreviousProfileID: "default", PreviousRevision: 1,
		Status: "result_unknown", Reason: "model_apply_unconfirmed",
	}))

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	s.Inbox().Start(runCtx)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Inbox().Stop(stopCtx)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for heavy worker to enter expectedDigest/ModelStatus")
	}

	// Verify heavy slot is accounted in activeModelProbes (1 == InboxWorkers-1) and the reserved
	// fast worker never fell into expectedDigest.
	s.Inbox().claimMu.Lock()
	probes := s.Inbox().activeModelProbes
	s.Inbox().claimMu.Unlock()
	if probes != 1 {
		t.Fatalf("activeModelProbes = %d, want 1", probes)
	}
	if got := bm.calls.Load(); got != 1 {
		t.Fatalf("ModelStatus calls = %d, want 1 (reserved fast worker must not enter expectedDigest)", got)
	}

	// Enqueue a brand-new capture_trace AFTER fast queue was empty and heavy worker stalled;
	// reserved fast worker MUST ingest it immediately without waiting for release!
	traceID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-reserve","message_id":"tr-reserve","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)

	deadline := time.Now().Add(2 * time.Second)
	for {
		it, err := store.GetInboxItem(ctx, traceID)
		must(t, err)
		if it.Status == "succeeded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("newly arrived capture_trace did not drain via reserved fast worker while heavy worker stalled: %+v", it)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Even with generationMu unlocked, if activeModelProbes already saturates InboxWorkers-1
	// (the exact TOCTOU window before heavy worker acquires generationMu), an extra ProcessOnce
	// on empty fast queue must return non-blockingly and NEVER enter expectedDigest!
	close(release)
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))
	s.Inbox().claimMu.Lock()
	if s.Inbox().activeModelProbes != 0 {
		s.Inbox().claimMu.Unlock()
		t.Fatalf("activeModelProbes after stop = %d, want 0", s.Inbox().activeModelProbes)
	}
	s.Inbox().activeModelProbes = 1
	s.Inbox().claimMu.Unlock()
	defer func() {
		s.Inbox().claimMu.Lock()
		s.Inbox().activeModelProbes = 0
		s.Inbox().claimMu.Unlock()
	}()

	beforeCalls := bm.calls.Load()
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected idle ProcessOnce with saturated model-probe slots to return worked=false")
	}
	if after := bm.calls.Load(); after != beforeCalls {
		t.Fatalf("reserved fast worker fell into expectedDigest while activeModelProbes==InboxWorkers-1: calls %d -> %d", beforeCalls, after)
	}
}

func TestInboxIdleConflictReviewLowPriorityAndIsolation(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 2
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
		cfg.ConflictReviewInterval = time.Hour
		cfg.ConflictReviewIdleDelay = 2 * time.Minute
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	s.Inbox().now = getNow
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	var mu sync.Mutex
	var calls []engine.ExtractRequest
	var nextConflictErr error
	var conflictGate chan struct{}
	var conflictStarted chan struct{}
	eng.mu.Lock()
	eng.extractHook = func(ectx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		mu.Lock()
		calls = append(calls, req)
		gate := conflictGate
		started := conflictStarted
		errToReturn := nextConflictErr
		if req.Mode == engine.ExtractModeConflictReview {
			nextConflictErr = nil
			conflictGate = nil
			conflictStarted = nil
		}
		mu.Unlock()
		if req.Mode == engine.ExtractModeConflictReview {
			if started != nil {
				close(started)
			}
			if gate != nil {
				select {
				case <-gate:
				case <-ectx.Done():
					return engine.ExtractResult{}, ectx.Err()
				}
			}
			if errToReturn != nil {
				return engine.ExtractResult{}, errToReturn
			}
		}
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	conflictCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range calls {
			if c.Mode == engine.ExtractModeConflictReview {
				n++
			}
		}
		return n
	}

	// 1. Hot-path session flush marks ds dirty; before 2m idle delay, conflict_review MUST NOT run.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cr-1","message_id":"m1","kind":"capture_qa",
		"content":{"question":"q1","answer":"a1"}
	}`, http.StatusAccepted)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-cr-1"}`, http.StatusAccepted)
	for range 2 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected initial QA ingest and session flush to run")
		}
	}
	advance(1 * time.Minute)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 0 {
		t.Fatalf("conflict_review fired before idle delay: worked=%v err=%v count=%d", worked, err, conflictCount())
	}

	// 2. Past 2m idle delay, but a regular trace is pending -> regular task MUST run before conflict_review!
	advance(2 * time.Minute)
	traceDuringIdle := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cr-2","message_id":"tr-pri","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 0 {
		t.Fatalf("conflict_review preempted pending regular trace: worked=%v conflictCount=%d", worked, conflictCount())
	}
	trItem, err := store.GetInboxItem(ctx, traceDuringIdle)
	must(t, err)
	if trItem.Status != "succeeded" {
		t.Fatalf("regular trace status = %q, want succeeded", trItem.Status)
	}

	// 3. Queue now fully idle -> conflict_review starts; while it runs, fast trace + deferred QA on the
	//    SAME dataset MUST drain immediately (activeIngestDatasets is NOT occupied!).
	startedCh := make(chan struct{})
	gateCh := make(chan struct{})
	mu.Lock()
	conflictStarted = startedCh
	conflictGate = gateCh
	mu.Unlock()

	s.Inbox().Start(ctx)
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		close(gateCh)
		t.Fatal("timed out waiting for idle conflict_review to start")
	}

	fastTraceID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-live","message_id":"tr-live","kind":"capture_trace",
		"content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	fastQAID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-live","message_id":"qa-live","kind":"capture_qa",
		"content":{"question":"live q","answer":"live a"}
	}`, http.StatusAccepted)["inbox_id"].(string)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		it1, e1 := store.GetInboxItem(ctx, fastTraceID)
		it2, e2 := store.GetInboxItem(ctx, fastQAID)
		must(t, e1)
		must(t, e2)
		if it1.Status == "succeeded" && it2.Status == "succeeded" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, id := range []string{fastTraceID, fastQAID} {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			close(gateCh)
			t.Fatalf("fast item %s blocked during conflict_review: status=%q", id, it.Status)
		}
	}
	close(gateCh)
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if conflictCount() != 1 {
		t.Fatalf("conflict_review count = %d, want 1", conflictCount())
	}
	mu.Lock()
	var lastCR engine.ExtractRequest
	for _, c := range calls {
		if c.Mode == engine.ExtractModeConflictReview {
			lastCR = c
		}
	}
	mu.Unlock()
	if lastCR.Scope.DatasetID != "ds" || len(lastCR.DocIDs) != 0 || len(lastCR.SessionIDs) != 0 {
		t.Fatalf("unexpected conflict_review request: %+v", lastCR)
	}

	// 4. Flush s-live -> ds dirty again, but inside 1h ConflictReviewInterval it MUST wait;
	//    on 503 pause it uses per-dataset local backoff (NEVER touches global extractBackoff!);
	//    on 500 failure it defers by 1h without blocking regular captures or polluting InboxSummary!
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-live"}`, http.StatusAccepted)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected s-live session flush to run")
	}
	advance(30 * time.Minute)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 1 {
		t.Fatalf("conflict_review violated 1h interval: worked=%v err=%v count=%d", worked, err, conflictCount())
	}

	// Advance past 1h interval, inject 503 pause -> per-dataset local backoff ONLY (global extractBackoff stays clear!).
	advance(31 * time.Minute)
	mu.Lock()
	nextConflictErr = &engine.EngineError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "generation_not_configured",
		Err:        engine.ErrUnavailable,
	}
	mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || conflictCount() != 2 {
		t.Fatalf("paused conflict_review unexpected: worked=%v count=%d", worked, conflictCount())
	}
	if s.Inbox().inExtractBackoff() {
		t.Fatal("conflict_review 503 pause must NOT advance global extractBackoff")
	}
	// Immediate next tick respects 1s per-dataset local backoff (no hot spin); advancing 2s retries immediately!
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 2 {
		t.Fatalf("conflict_review bypassed local backoff: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(2 * time.Second)

	// Next idle retries (pause did NOT defer by 1h); inject HTTP 500 -> defers by 1h!
	mu.Lock()
	nextConflictErr = &engine.EngineError{
		StatusCode: http.StatusInternalServerError,
		Code:       "engine_internal_error",
		Err:        engine.ErrInternal,
	}
	mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 3 {
		t.Fatalf("500 conflict_review attempt unexpected: worked=%v count=%d", worked, conflictCount())
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Failed != 0 || summary.Pending != 0 || summary.Processing != 0 || len(summary.RecentFailures) != 0 {
		t.Fatalf("conflict_review failure polluted InboxSummary: %+v", summary)
	}
	// Regular capture still processes immediately right after conflict_review 500.
	afterErrTrace := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-after-500","message_id":"tr-ok","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("regular trace blocked after conflict_review 500")
	}
	itAfter, err := store.GetInboxItem(ctx, afterErrTrace)
	must(t, err)
	if itAfter.Status != "succeeded" {
		t.Fatalf("trace after conflict_review 500 status = %q", itAfter.Status)
	}
	// Inside 1h error backoff (+30m) conflict_review stays quiet; at +1h it retries and succeeds!
	advance(30 * time.Minute)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 3 {
		t.Fatalf("conflict_review retried inside 1h error backoff: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(31 * time.Minute)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 4 {
		t.Fatalf("conflict_review did not recover after 1h backoff: worked=%v count=%d", worked, conflictCount())
	}
	// Now clean -> advancing 2h without new extracts triggers ZERO extra reviews.
	advance(2 * time.Hour)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 4 {
		t.Fatalf("clean dataset unexpectedly re-ran conflict_review: worked=%v err=%v count=%d", worked, err, conflictCount())
	}

	// 5. S2-F2: Subsequent round (>1h after last review) MUST STILL wait full 2m idleDelay after lastDirtyAt,
	//    respect datasetExtractCooldown (15s), and skip datasets with activeIngestDatasets!
	s.inbox.cfg.DatasetExtractCooldown = 15 * time.Second
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-round2","message_id":"qa-r2","kind":"capture_qa",
		"content":{"question":"q-r2","answer":"a-r2"}
	}`, http.StatusAccepted)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-round2"}`, http.StatusAccepted)
	for range 2 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("expected round2 QA + flush to run")
		}
	}
	// 0ms after round2 flush (>1h since last review!): MUST NOT run immediately!
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 4 {
		t.Fatalf("round2 conflict_review bypassed 2m idleDelay/15s cooldown: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(1 * time.Minute)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 4 {
		t.Fatalf("round2 conflict_review fired at +1m (<2m idleDelay): worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(2 * time.Minute)
	// Simulate active fast ingest on ds -> conflict_review MUST skip ds while activeIngestDatasets[ds] is true!
	s.Inbox().markIngestActive("ds")
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 4 {
		s.Inbox().releaseIngest("ds")
		t.Fatalf("conflict_review ran while activeIngestDatasets[ds] was active: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	s.Inbox().releaseIngest("ds")
	// Simulate datasetExtractCooldown on ds -> conflict_review MUST wait until cooldown elapses!
	s.Inbox().recordDatasetExtract("ds", 5*time.Second)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 4 {
		t.Fatalf("conflict_review bypassed active datasetExtractCooldown: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(16 * time.Second)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 5 {
		t.Fatalf("round2 conflict_review did not run after idleDelay+cooldown: worked=%v count=%d", worked, conflictCount())
	}

	// 6. S2-F1: Deleted project's dataset MUST be dropped from conflictReviews (zero Extract calls)
	//    while another active project's dirty dataset is still reviewed cleanly!
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-del", Name: "Deleted", DatasetID: "ds-del", AutoCapture: true}))
	s.Inbox().markConflictReviewDirty("ds-del")
	advance(time.Second)
	s.Inbox().markConflictReviewDirty("ds")
	advance(2 * time.Hour)
	must(t, store.DeleteProject(ctx, "p-del"))
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 6 {
		t.Fatalf("expected active ds to be reviewed after dropping deleted ds-del: worked=%v count=%d", worked, conflictCount())
	}
	mu.Lock()
	for _, c := range calls {
		if c.Mode == engine.ExtractModeConflictReview && c.Scope.DatasetID == "ds-del" {
			mu.Unlock()
			t.Fatalf("conflict_review ran on deleted project dataset ds-del: %+v", c)
		}
	}
	mu.Unlock()
	s.Inbox().mu.Lock()
	_, delStillPresent := s.Inbox().conflictReviews["ds-del"]
	s.Inbox().mu.Unlock()
	if delStillPresent {
		t.Fatal("deleted dataset ds-del was not pruned from conflictReviews")
	}

	// 7. S2-F2 (R3 contract): 503 official_extract_failed (e.g. Stage 8 partial entity failure)
	//    defers by ConflictReviewInterval (1h), keeps dirty=true for retry_entity_ids, and never touches global extractBackoff.
	s.Inbox().markConflictReviewDirty("ds")
	advance(2 * time.Hour)
	mu.Lock()
	nextConflictErr = &engine.EngineError{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "official_extract_failed",
		Err:        engine.ErrUnavailable,
	}
	mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 7 {
		t.Fatalf("503 official_extract_failed attempt unexpected: worked=%v count=%d", worked, conflictCount())
	}
	if s.Inbox().inExtractBackoff() {
		t.Fatal("503 official_extract_failed on conflict_review must NOT touch global extractBackoff")
	}
	advance(30 * time.Minute)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 7 {
		t.Fatalf("official_extract_failed retried inside 1h ConflictReviewInterval: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	advance(31 * time.Minute)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || conflictCount() != 8 {
		t.Fatalf("official_extract_failed did not retry after 1h ConflictReviewInterval: worked=%v count=%d", worked, conflictCount())
	}

	// 8. S2-F1: Engine 404 ErrDatasetNotProvisioned handling:
	//    (a) If project is still managed -> clears dirty so it never spins hourly 404s;
	//    (b) If project was concurrently deleted before engine returned 404 -> drops conflictReviews entry.
	s.Inbox().markConflictReviewDirty("ds")
	advance(2 * time.Hour)
	mu.Lock()
	nextConflictErr = &engine.EngineError{
		StatusCode: http.StatusNotFound,
		Code:       "dataset_not_provisioned",
		Err:        engine.ErrDatasetNotProvisioned,
	}
	mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || conflictCount() != 9 {
		t.Fatalf("managed 404 conflict_review unexpected: worked=%v count=%d", worked, conflictCount())
	}
	advance(3 * time.Hour)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || conflictCount() != 9 {
		t.Fatalf("managed 404 spun hourly retries instead of clearing dirty: worked=%v err=%v count=%d", worked, err, conflictCount())
	}
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-race-del", Name: "RaceDel", DatasetID: "ds-race-del", AutoCapture: true}))
	s.Inbox().markConflictReviewDirty("ds-race-del")
	advance(2 * time.Hour)
	origHook := eng.extractHook
	eng.mu.Lock()
	eng.extractHook = func(ectx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		if req.Mode == engine.ExtractModeConflictReview && req.Scope.DatasetID == "ds-race-del" {
			_ = store.DeleteProject(context.Background(), "p-race-del")
			return engine.ExtractResult{}, &engine.EngineError{
				StatusCode: http.StatusNotFound,
				Code:       "dataset_not_provisioned",
				Err:        engine.ErrDatasetNotProvisioned,
			}
		}
		return origHook(ectx, req)
	}
	eng.mu.Unlock()
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected concurrently deleted 404 conflict_review to return worked=false")
	}
	s.Inbox().mu.Lock()
	_, raceDelStillPresent := s.Inbox().conflictReviews["ds-race-del"]
	s.Inbox().mu.Unlock()
	if raceDelStillPresent {
		t.Fatal("concurrently deleted ds-race-del was not pruned after engine 404")
	}

	// 9. S2-F2: NewServer rejects negative ConflictReviewInterval.
	if _, err := NewServer(Config{
		Store: store, Engine: eng, ManagementToken: "0123456789abcdef0123456789abcdef",
		ConflictReviewInterval: -time.Second,
	}); err == nil {
		t.Fatal("expected NewServer to reject negative ConflictReviewInterval")
	}
}

type gateBurstEngine struct {
	*hybridRecallTestEngine
	onIngest func(engine.IngestRequest)
}

func (g *gateBurstEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	if g.onIngest != nil {
		g.onIngest(req)
	}
	return g.hybridRecallTestEngine.Ingest(ctx, req)
}

func TestInboxGate1And2MultiSessionBurstAndRestartConvergence(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 4
		cfg.InboxPollInterval = 15 * time.Millisecond
		cfg.SessionExtractFallback = 40 * time.Millisecond
		cfg.SessionExtractBatchSize = 8
		cfg.DatasetExtractCooldown = 25 * time.Millisecond
		cfg.ConflictReviewInterval = 500 * time.Millisecond
		cfg.ConflictReviewIdleDelay = 50 * time.Millisecond
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	var activeExtracts atomic.Int32
	var fastIngestDuringExtract atomic.Bool
	var conflictReviewCount atomic.Int32
	var conflictReviewPremature atomic.Bool
	var extractOrderMu sync.Mutex
	completedSessions := make(map[string]bool)
	var firstCompletedOrder []string
	var inFlightSignalMu sync.Mutex
	var inFlightWaiter chan struct{}
	var blockForCancel atomic.Bool
	var cancelledSID atomic.Value
	cancelProbeEntered := make(chan struct{})
	cancelHitCh := make(chan struct{})
	var cancelHitOnce sync.Once
	notifyInFlight := func() {
		inFlightSignalMu.Lock()
		if inFlightWaiter != nil {
			close(inFlightWaiter)
			inFlightWaiter = nil
		}
		inFlightSignalMu.Unlock()
	}
	waitInFlightExtract := func(timeout time.Duration) {
		if activeExtracts.Load() > 0 {
			return
		}
		ch := make(chan struct{})
		inFlightSignalMu.Lock()
		if activeExtracts.Load() > 0 {
			inFlightSignalMu.Unlock()
			return
		}
		inFlightWaiter = ch
		inFlightSignalMu.Unlock()
		select {
		case <-ch:
		case <-time.After(timeout):
			t.Fatal("timed out waiting for an in-flight session flush before Stop")
		}
	}

	ge := &gateBurstEngine{
		hybridRecallTestEngine: eng,
		onIngest: func(req engine.IngestRequest) {
			if req.Kind == engine.IngestKindCaptureTrace && activeExtracts.Load() > 0 {
				fastIngestDuringExtract.Store(true)
			}
		},
	}
	s.cfg.Engine = ge
	s.inbox.cfg.Engine = ge

	eng.mu.Lock()
	eng.extractHook = func(ectx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		if req.Mode == engine.ExtractModeConflictReview {
			extractOrderMu.Lock()
			doneCount := len(completedSessions)
			extractOrderMu.Unlock()
			if doneCount < 11 {
				conflictReviewPremature.Store(true)
			}
			conflictReviewCount.Add(1)
			return engine.ExtractResult{OK: true}, nil
		}
		activeExtracts.Add(1)
		defer activeExtracts.Add(-1)
		sid := ""
		if len(req.SessionIDs) > 0 {
			sid = req.SessionIDs[0]
		}
		shouldBlockCancel := blockForCancel.CompareAndSwap(true, false)
		notifyInFlight()
		if shouldBlockCancel {
			close(cancelProbeEntered)
			<-ectx.Done()
			cancelledSID.Store(sid)
			cancelHitOnce.Do(func() { close(cancelHitCh) })
			return engine.ExtractResult{}, ectx.Err()
		}
		delay := 55 * time.Millisecond
		if sid == "gate-sess-01" {
			delay = 90 * time.Millisecond
		}
		select {
		case <-time.After(delay):
		case <-ectx.Done():
			return engine.ExtractResult{}, ectx.Err()
		}
		extractOrderMu.Lock()
		if !completedSessions[sid] {
			completedSessions[sid] = true
			firstCompletedOrder = append(firstCompletedOrder, sid)
		}
		extractOrderMu.Unlock()
		return engine.ExtractResult{OK: true}, nil
	}
	eng.mu.Unlock()

	// Burst-enqueue 12 independent sessions: gate-sess-01 is an aged heavy multi-QA session (6 Q&As + trace);
	// gate-sess-02..12 each have Q&As + traces + /session-end.
	const totalSessions = 12
	var allInboxIDs []string
	for i := 1; i <= totalSessions; i++ {
		sid := fmt.Sprintf("gate-sess-%02d", i)
		qaTurns := 1
		if i == 1 {
			qaTurns = 6
		}
		for q := 1; q <= qaTurns; q++ {
			res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
				"project_id":"p","session_id":%q,"message_id":"qa-%02d-%d","kind":"capture_qa",
				"content":{"question":"q-%02d-%d","answer":"a-%02d-%d"}
			}`, sid, i, q, i, q, i, q), http.StatusAccepted)
			allInboxIDs = append(allInboxIDs, res["inbox_id"].(string))
		}
		trRes := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":%q,"message_id":"tr-%02d","kind":"capture_trace",
			"content":{"origin_function":"apply_patch"}
		}`, sid, i), http.StatusAccepted)
		allInboxIDs = append(allInboxIDs, trRes["inbox_id"].(string))
		agentRequest(t, s, "/session-end", fmt.Sprintf(`{"project_id":"p","session_id":%q}`, sid), http.StatusAccepted)
	}
	// Age gate-sess-01 beyond SessionFlushAgingThreshold so anti-starvation promotes it ahead of younger sessions.
	agedAt := domain.FormatUTCMicro(time.Now().UTC().Add(-20 * time.Minute))
	_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET extract_first_queued_at=?, extract_queued_at=? WHERE session_id='gate-sess-01'`, agedAt, agedAt)
	must(t, err)

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	s.Inbox().Start(runCtx)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Inbox().Stop(stopCtx)
	}()

	waitInFlightExtract(3 * time.Second)

	// While extracts are active, stream live capture_traces and verify fast path drains concurrently!
	var liveTraceIDs []string
	for i := range 6 {
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"gate-live","message_id":"live-%d","kind":"capture_trace",
			"content":{"origin_function":"Edit"}
		}`, i), http.StatusAccepted)
		liveTraceIDs = append(liveTraceIDs, res["inbox_id"].(string))
		allInboxIDs = append(allInboxIDs, res["inbox_id"].(string))
		time.Sleep(10 * time.Millisecond)
	}
	// Verify all live traces drained rapidly (without waiting for all 12 sessions to finish).
	liveDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(liveDeadline) {
		allLiveDone := true
		for _, id := range liveTraceIDs {
			it, err := store.GetInboxItem(ctx, id)
			must(t, err)
			if it.Status != "succeeded" {
				allLiveDone = false
				break
			}
		}
		if allLiveDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, id := range liveTraceIDs {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("live trace %s stalled during multi-session burst: status=%q", id, it.Status)
		}
	}

	// Simulate 2 mid-flight worker restarts (Stop + Start), deterministically confirming:
	// restart 1 blocks an in-flight Extract on <-ectx.Done(), force-cancels via Stop, and requeues back to pending;
	// restart 2 hits an active in-flight Extract and drains cleanly.
	for restart := 1; restart <= 2; restart++ {
		if restart == 1 {
			blockForCancel.Store(true)
			select {
			case <-cancelProbeEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for cancel-probe session flush to enter")
			}
		} else {
			waitInFlightExtract(3 * time.Second)
		}
		stopTimeout := 2 * time.Second
		if restart == 1 {
			stopTimeout = 15 * time.Millisecond
		}
		stopCtx, cancel := context.WithTimeout(ctx, stopTimeout)
		if err := s.Inbox().Stop(stopCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			cancel()
			t.Fatalf("restart %d stop error: %v", restart, err)
		}
		cancel()
		if restart == 1 {
			select {
			case <-cancelHitCh:
			default:
				t.Fatal("restart 1 Stop did not force-cancel the blocked in-flight Extract")
			}
			sid, _ := cancelledSID.Load().(string)
			if sid == "" {
				t.Fatal("expected cancelled session ID to be recorded")
			}
			requeuedJob, err := store.GetSessionFlushJob(ctx, "ds", sid)
			must(t, err)
			if requeuedJob.Status != "unknown" {
				t.Fatalf("cancelled session %s flush status = %q, want unknown before restart", sid, requeuedJob.Status)
			}
		}
		// Inject one more live trace between restarts to confirm zero loss across restarts.
		res := agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"gate-live","message_id":"between-restart-%d","kind":"capture_trace",
			"content":{"origin_function":"Bash"}
		}`, restart), http.StatusAccepted)
		allInboxIDs = append(allInboxIDs, res["inbox_id"].(string))
		s.Inbox().Start(runCtx)
	}

	// Wait for 100% convergence of all 12 sessions AND 1 idle conflict_review after queue drains!
	convDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(convDeadline) {
		doneJobs := 0
		for i := 1; i <= totalSessions; i++ {
			j, err := store.GetSessionFlushJob(ctx, "ds", fmt.Sprintf("gate-sess-%02d", i))
			if err == nil && (j.Status == "succeeded" || j.Status == "unknown") {
				doneJobs++
			}
		}
		if doneJobs == totalSessions && conflictReviewCount.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Give one extra poll tick to confirm conflict_review stays at 1 (dirty cleared, no spam).
	time.Sleep(80 * time.Millisecond)
	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))

	if !fastIngestDuringExtract.Load() {
		t.Fatal("expected live capture_trace Engine.Ingest to execute concurrently while extracts were active")
	}
	extractOrderMu.Lock()
	sess01Idx := slices.Index(firstCompletedOrder, "gate-sess-01")
	extractOrderMu.Unlock()
	if sess01Idx < 0 || sess01Idx > 5 {
		t.Fatalf("aged heavy session gate-sess-01 starved (completed at index %d of %d: %v)", sess01Idx, len(firstCompletedOrder), firstCompletedOrder)
	}
	for i := 1; i <= totalSessions; i++ {
		sid := fmt.Sprintf("gate-sess-%02d", i)
		j, err := store.GetSessionFlushJob(ctx, "ds", sid)
		must(t, err)
		cancelled, _ := cancelledSID.Load().(string)
		want := "succeeded"
		if cancelled == sid {
			want = "unknown"
		}
		if j.Status != want {
			t.Fatalf("session %s did not converge to %s: %+v", sid, want, j)
		}
	}
	for _, id := range allInboxIDs {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("inbox item %s did not converge to succeeded: %+v", id, it)
		}
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 0 || summary.Processing != 0 || summary.Failed != 0 {
		t.Fatalf("post-convergence summary not clean: %+v", summary)
	}
	if conflictReviewPremature.Load() {
		t.Fatal("conflict_review ran prematurely while some of the 12 sessions were still pending")
	}
	if got := conflictReviewCount.Load(); got != 1 {
		t.Fatalf("post-idle conflict_review count = %d, want 1", got)
	}
}

func TestSessionImproveThresholdCountsSavedToolsAndAnswers(t *testing.T) {
	ctx := t.Context()
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.SessionExtractBatchSize = 150
		cfg.SessionExtractFallback = 24 * time.Hour
	})
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	now := time.Now().UTC()
	s.Inbox().now = func() time.Time { return now }
	trace := func(id int, tool string) string {
		return fmt.Sprintf(`{"project_id":"p","session_id":"threshold","message_id":"tool-%d","kind":"capture_trace",
			"content":{"origin_function":%q,"time":"2026-01-01T10:00:00Z"}}`, id, tool)
	}
	process := func() {
		t.Helper()
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("worker found no work")
		}
	}
	manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":false}`, 200)
	checkTraceSkip(t, s, trace(0, "apply_patch"), traceSkipPolicy)
	manual := strings.Replace(trace(0, "Read"), `"kind":`, `"mode":"manual","kind":`, 1)
	archived := agentRequest(t, s, "/ingest", manual, 202)
	if archived["status"] != "archived_only" {
		t.Fatal(archived)
	}
	enableToolEvidence(t, store)
	for i := 1; i <= 148; i++ {
		agentRequest(t, s, "/ingest", trace(i, "apply_patch"), 202)
		process()
	}
	_, err := store.GetSessionFlushJob(ctx, "ds", "threshold")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("tools with no completed turn created a batch: %v", err)
	}
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"threshold","message_id":"qa","kind":"capture_qa",
		"content":{"question":"why","answer":"because","prompt_time":"2026-01-01T09:59:00Z","time":"2026-01-01T10:01:00Z"}}`, 202)
	process()
	now = now.Add(5 * time.Minute)
	checkTraceSkip(t, s, trace(149, "Read"), traceSkipLowSignal)
	var eligible int
	must(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM capture_messages WHERE session_id='threshold'
		AND delivery_purpose IN ('tool_evidence','qa')`).Scan(&eligible))
	if eligible != 149 {
		t.Fatalf("eligible records after skipped read = %d, want 149", eligible)
	}
	agentRequest(t, s, "/ingest", trace(1, "apply_patch"), 200)
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || len(fake.extract) != 0 {
		t.Fatalf("149 entries, a duplicate and an archived-only tool: worked=%t err=%v extracts=%d", worked, err, len(fake.extract))
	}
	// The final tool arrived after the answer, but belongs to that completed turn.
	agentRequest(t, s, "/ingest", trace(149, "apply_patch"), 202)
	process()
	// A restart before dispatch must preserve the automatic deadline for all
	// members. Otherwise recovery silently turns the batch into a manual flush.
	claimed, err := store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
	must(t, err)
	_, recovered, err := store.RecoverStaleProcessing(ctx)
	must(t, err)
	var earliest, latest string
	must(t, store.DB().QueryRowContext(ctx, `SELECT MIN(extract_ready_at),MAX(extract_ready_at)
		FROM capture_messages WHERE extract_batch_id=? AND extract_work_phase='queued'`, claimed.ID).Scan(&earliest, &latest))
	if recovered != 150 || earliest != domain.FormatUTCMicro(now) || latest != earliest {
		t.Fatalf("recovered %d entries with deadlines %q to %q", recovered, earliest, latest)
	}
	process()
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 150 {
		t.Fatalf("expected one 150-entry improve, got %+v", fake.extract)
	}
	end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"threshold"}`, 202)
	if end["queued"] != false {
		t.Fatalf("SessionEnd repeated a completed batch: %+v", end)
	}
}
