package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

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
