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
