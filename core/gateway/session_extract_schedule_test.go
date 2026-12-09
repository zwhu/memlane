package gateway

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func queryMessageSchedule(t *testing.T, store *domain.Store, taskID string) (phase, readyAt string) {
	t.Helper()
	err := store.Reader().QueryRowContext(t.Context(),
		`SELECT extract_phase, extract_ready_at FROM messages WHERE task_id=?`, taskID).Scan(&phase, &readyAt)
	must(t, err)
	return phase, readyAt
}

// 1. Idle debounce merges multiple QAs from an ongoing session into a single batch.
func TestSessionExtractIdleDebounceMergesTurns(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 500 * time.Millisecond
		cfg.SessionExtractFallback = 5 * time.Second
		cfg.SessionExtractBatchSize = 8
	})
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-idle","message_id":"m1","kind":"capture_qa",
		"content":{"question":"turn one","answer":"ans one"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)
	_, ready1 := queryMessageSchedule(t, store, qa1)
	if ready1 == "" {
		t.Fatal("QA1 should be deferred by idle debounce")
	}
	origDue, ok := domain.ParseUTCMicro(ready1)
	if !ok {
		t.Fatalf("invalid ready1 timestamp: %q", ready1)
	}

	time.Sleep(250 * time.Millisecond)
	qa2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-idle","message_id":"m2","kind":"capture_qa",
		"content":{"question":"turn two","answer":"ans two"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)

	_, ready1After := queryMessageSchedule(t, store, qa1)
	_, ready2After := queryMessageSchedule(t, store, qa2)
	if ready1After <= ready1 || ready1After != ready2After {
		t.Fatalf("QA2 did not slide QA1 deadline forward: before=%q qa1=%q qa2=%q", ready1, ready1After, ready2After)
	}

	// Wait just past QA1's original deadline (still well inside QA2's slid 500ms window).
	if wait := time.Until(origDue) + 30*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	if work, err := store.NextGatewayWork(t.Context()); err != nil || len(work) != 0 {
		t.Fatalf("session became extractable before slid idle elapsed: work=%+v err=%v", work, err)
	}

	slidDue, ok := domain.ParseUTCMicro(ready2After)
	if !ok {
		t.Fatalf("invalid ready2 timestamp: %q", ready2After)
	}
	if wait := time.Until(slidDue) + 40*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 2 {
		t.Fatalf("expected QA1+QA2 to extract together in one batch, got %+v", fake.extract)
	}
}

// 2. Tool traces act as session keep-alive without counting toward BatchQAs.
func TestSessionExtractTraceKeepAliveDoesNotTriggerQABatch(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 300 * time.Millisecond
		cfg.SessionExtractFallback = 5 * time.Second
		cfg.SessionExtractBatchSize = 4
	})
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-trace","message_id":"qa1","kind":"capture_qa",
		"content":{"question":"run tools","answer":"first turn"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)
	_, readyBefore := queryMessageSchedule(t, store, qa1)
	if readyBefore == "" {
		t.Fatal("QA1 should be deferred")
	}

	time.Sleep(80 * time.Millisecond)
	// Send 6 high-signal traces (> SessionExtractBatchSize=4): must slide deadline, NOT trigger batch release.
	for i := range 6 {
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"s-trace","message_id":"tr-%d","kind":"capture_trace",
			"content":{"origin_function":"edit_file","method_params":{"Path":"f%d.go","Target":"a","Replacement":"b"}}
		}`, i, i), http.StatusAccepted)
		processExpectedInboxWork(t, s)
	}
	_, readyAfterTraces := queryMessageSchedule(t, store, qa1)
	if readyAfterTraces == "" || readyAfterTraces <= readyBefore {
		t.Fatalf("traces must slide QA1 ready_at without releasing batch: before=%q after=%q", readyBefore, readyAfterTraces)
	}
	if len(fake.extract) != 0 {
		t.Fatalf("traces must not trigger QA batch extraction early: %+v", fake.extract)
	}

	qa2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-trace","message_id":"qa2","kind":"capture_qa",
		"content":{"question":"done tools","answer":"second turn"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)

	_, readyFinal := queryMessageSchedule(t, store, qa2)
	if due, ok := domain.ParseUTCMicro(readyFinal); ok {
		if wait := time.Until(due) + 40*time.Millisecond; wait > 0 {
			time.Sleep(wait)
		}
	}
	processExpectedInboxWork(t, s)
	// 2 QAs + 6 supporting capture_trace rows attached up to QA2.event_at.
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 8 {
		t.Fatalf("expected QA1 + 6 traces + QA2 (8 entries) to extract together after idle, got %+v", fake.extract)
	}
}

// 3. Fallback hard cap stops idle sliding from postponing extraction indefinitely.
func TestSessionExtractFallbackCapsSliding(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 400 * time.Millisecond
		cfg.SessionExtractFallback = 600 * time.Millisecond
		cfg.SessionExtractBatchSize = 12
	})
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cap","message_id":"m1","kind":"capture_qa",
		"content":{"question":"q1","answer":"a1"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)

	// Keep sending QAs faster than Idle (every 200ms < 400ms).
	// QA2 at ~200ms -> uncapped idle would be ~600ms; QA3 at ~400ms -> uncapped idle would be ~800ms,
	// which MUST be capped at firstQA + 600ms.
	var lastReady string
	for i := 2; i <= 3; i++ {
		time.Sleep(200 * time.Millisecond)
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"s-cap","message_id":"m%d","kind":"capture_qa",
			"content":{"question":"q%d","answer":"a%d"}
		}`, i, i, i), http.StatusAccepted)
		processExpectedInboxWork(t, s)
		_, lastReady = queryMessageSchedule(t, store, qa1)
	}

	// Verify QA3's deadline was capped well before now+400ms (Idle).
	if lastReady != "" {
		due, ok := domain.ParseUTCMicro(lastReady)
		if !ok {
			t.Fatalf("invalid ready timestamp: %q", lastReady)
		}
		rem := time.Until(due)
		if rem > 300*time.Millisecond {
			t.Fatalf("fallback cap did not stop idle sliding: remaining=%v (idle=400ms)", rem)
		}
		if wait := rem + 40*time.Millisecond; wait > 0 {
			time.Sleep(wait)
		}
	}
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 3 {
		t.Fatalf("expected all 3 QAs extracted once fallback cap elapsed, got %+v", fake.extract)
	}
}

// 4. Reaching SessionExtractBatchSize (QA turns) releases immediately.
func TestSessionExtractBatchQAThresholdReleasesImmediately(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 10 * time.Minute
		cfg.SessionExtractFallback = 2 * time.Hour
		cfg.SessionExtractBatchSize = 3
	})
	grantTestProject(t, s, domain.AccessMaintain)

	for i := 1; i <= 2; i++ {
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{
			"project_id":"p","session_id":"s-batch","message_id":"m%d","kind":"capture_qa",
			"content":{"question":"q%d","answer":"a%d"}
		}`, i, i, i), http.StatusAccepted)
		processExpectedInboxWork(t, s)
	}
	if len(fake.extract) != 0 {
		t.Fatalf("2 QAs should stay deferred below batch=3: %+v", fake.extract)
	}
	if work, err := store.NextGatewayWork(t.Context()); err != nil || len(work) != 0 {
		t.Fatalf("expected no claimable work below batch=3, got work=%+v err=%v", work, err)
	}

	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-batch","message_id":"m3","kind":"capture_qa",
		"content":{"question":"q3","answer":"a3"}
	}`, http.StatusAccepted)
	// First call delivers m3; second call extracts all 3 immediately.
	processExpectedInboxWork(t, s)
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 3 {
		t.Fatalf("expected 3 QAs extracted immediately on reaching batch=3, got %+v", fake.extract)
	}
}

// 5. SessionEnd releases immediately without waiting for Idle.
func TestSessionExtractSessionEndReleasesImmediately(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 30 * time.Minute
		cfg.SessionExtractFallback = 2 * time.Hour
		cfg.SessionExtractBatchSize = 12
	})
	grantTestProject(t, s, domain.AccessMaintain)

	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-end","message_id":"m1","kind":"capture_qa",
		"content":{"question":"end me","answer":"now"}
	}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	if work, err := store.NextGatewayWork(t.Context()); err != nil || len(work) != 0 {
		t.Fatalf("QA should remain deferred before session-end: work=%+v err=%v", work, err)
	}

	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-end"}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 1 {
		t.Fatalf("session-end did not release QA immediately: %+v", fake.extract)
	}
}

// 6. Manual single-QA extraction stays isolated when subsequent auto QAs slide.
func TestSessionExtractManualQAUnchangedBySubsequentAutoSlide(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 10 * time.Minute
		cfg.SessionExtractFallback = 2 * time.Hour
		cfg.SessionExtractBatchSize = 12
	})
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-manual","message_id":"m1","user_id":"u","kind":"capture_qa",
		"content":{"question":"manual target","answer":"a1"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qa2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-manual","message_id":"m2","user_id":"u","kind":"capture_qa",
		"content":{"question":"auto stay","answer":"a2"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	for range 2 {
		processExpectedInboxWork(t, s)
	}

	archiveID, err := store.CaptureArchiveID(t.Context(), qa1, "agent")
	must(t, err)
	body := fmt.Sprintf(`{"agent_id":"agent","user_id":"u","archive_id":%q}`, archiveID)
	got := manageJSON[map[string]any](t, s, "POST", "/api/projects/p/raw-records/sessions/s-manual/extract-qa", body, http.StatusAccepted)
	if got["archive_qa_queued"] != float64(1) {
		t.Fatalf("manual extract response = %+v", got)
	}

	// Another automatic QA arrives before the worker picks up the manual QA.
	qa3 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-manual","message_id":"m3","user_id":"u","kind":"capture_qa",
		"content":{"question":"auto newcomer","answer":"a3"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	// Deliver qa3 (pending delivery takes precedence over saved extraction).
	processExpectedInboxWork(t, s)

	if _, ready1 := queryMessageSchedule(t, store, qa1); ready1 != "" {
		t.Fatalf("subsequent auto QA overwrote manual QA ready_at: %q", ready1)
	}
	for _, id := range []string{qa2, qa3} {
		if _, ready := queryMessageSchedule(t, store, id); ready == "" {
			t.Fatalf("auto QA %s should remain deferred", id)
		}
	}

	work, err := store.NextGatewayWork(t.Context())
	must(t, err)
	if len(work) != 1 || strconv.FormatInt(work[0].RowID, 10) != archiveID || work[0].Automatic {
		t.Fatalf("expected only manual QA claimable, got %+v", work)
	}
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 1 {
		t.Fatalf("expected only manual QA extracted, got %+v", fake.extract)
	}
}

// 7. retry_backoff rows are never touched by new QAs, traces, or batch thresholds.
func TestSessionExtractRetryBackoffUntouchedByNewQAAndTrace(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 10 * time.Minute
		cfg.SessionExtractFallback = 2 * time.Hour
		cfg.SessionExtractBatchSize = 2
	})
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"m1","kind":"capture_qa",
		"content":{"question":"flaky","answer":"a1"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)

	// Force QA1 into retry_backoff via session-end + transient engine error.
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-backoff"}`, http.StatusAccepted)
	fake.extractErr = engine.ErrUnavailable
	processExpectedInboxWork(t, s)
	fake.extractErr = nil

	phaseBefore, readyBefore := queryMessageSchedule(t, store, qa1)
	if phaseBefore != "retry_backoff" || readyBefore == "" {
		t.Fatalf("expected QA1 in retry_backoff with ready_at, got phase=%q ready=%q", phaseBefore, readyBefore)
	}

	// Now send 2 new QAs (hits BatchSize=2) plus a trace in the same session.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"tr1","kind":"capture_trace",
		"content":{"origin_function":"edit_file","method_params":{"Path":"f.go","Target":"a","Replacement":"b"}}
	}`, http.StatusAccepted)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"m2","kind":"capture_qa",
		"content":{"question":"new2","answer":"a2"}
	}`, http.StatusAccepted)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-backoff","message_id":"m3","kind":"capture_qa",
		"content":{"question":"new3","answer":"a3"}
	}`, http.StatusAccepted)

	phaseAfter, readyAfter := queryMessageSchedule(t, store, qa1)
	if phaseAfter != "retry_backoff" || readyAfter != readyBefore {
		t.Fatalf("retry_backoff row was altered by new QA/trace: before=(%q,%q) after=(%q,%q)", phaseBefore, readyBefore, phaseAfter, readyAfter)
	}
}

// 8. InboxWorker startup automatically clamps legacy 24h-deferred QAs and extracts expired ones.
func TestInboxWorkerStartupClampsLegacyDeferredQAs(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPollInterval = 20 * time.Millisecond
		cfg.SessionExtractIdle = 30 * time.Minute
		cfg.SessionExtractFallback = 2 * time.Hour
		cfg.SessionExtractBatchSize = 12
	})
	grantTestProject(t, s, domain.AccessMaintain)

	qaOld := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-legacy-old","message_id":"m-old","kind":"capture_qa",
		"content":{"question":"old idle session","answer":"should extract on startup"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qaRecent := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-legacy-recent","message_id":"m-recent","kind":"capture_qa",
		"content":{"question":"recent session","answer":"should clamp to 30m"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	for range 2 {
		processExpectedInboxWork(t, s)
	}

	// Rewrite both rows to simulate legacy 24h-deferred rows without deferred_since.
	now := time.Now().UTC()
	must(t, store.WriteTx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE messages SET
			event_at=?, extract_ready_at=?, meta_json=json_remove(meta_json,'$.deferred_since')
			WHERE task_id=?`,
			domain.FormatUTCMicro(now.Add(-45*time.Minute)),
			domain.FormatUTCMicro(now.Add(23*time.Hour)), qaOld); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `UPDATE messages SET
			event_at=?, extract_ready_at=?, meta_json=json_remove(meta_json,'$.deferred_since')
			WHERE task_id=?`,
			domain.FormatUTCMicro(now.Add(-5*time.Minute)),
			domain.FormatUTCMicro(now.Add(23*time.Hour+55*time.Minute)), qaRecent)
		return err
	}))

	ctx, cancel := context.WithCancel(t.Context())
	s.Inbox().Start(ctx)
	defer func() {
		cancel()
		_ = s.Inbox().Stop(context.Background())
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.extract)
		fake.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	fake.mu.Lock()
	gotExtract := append([]string(nil), func() []string {
		var sessions []string
		for _, ex := range fake.extract {
			sessions = append(sessions, ex.SessionIDs...)
		}
		return sessions
	}()...)
	fake.mu.Unlock()
	if len(gotExtract) != 1 || gotExtract[0] != "s-legacy-old" {
		t.Fatalf("startup clamp did not extract only idle-expired legacy session: %+v", gotExtract)
	}

	_, readyRecent := queryMessageSchedule(t, store, qaRecent)
	due, ok := domain.ParseUTCMicro(readyRecent)
	if !ok || due.Before(now.Add(20*time.Minute)) || due.After(now.Add(30*time.Minute)) {
		t.Fatalf("recent legacy session was not clamped to ~now+25m: ready=%q", readyRecent)
	}
}

// 9. Backward compatibility: Fallback-only config (Idle=0, BatchSize=0) preserves legacy deferral.
func TestSessionExtractLegacyFallbackOnlyBackwardCompat(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 0
		cfg.SessionExtractFallback = time.Hour
		cfg.SessionExtractBatchSize = 0
	})
	grantTestProject(t, s, domain.AccessMaintain)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-legacy","message_id":"m1","kind":"capture_qa",
		"content":{"question":"q1","answer":"a1"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qa2 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-legacy","message_id":"m2","kind":"capture_qa",
		"content":{"question":"q2","answer":"a2"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	for range 2 {
		processExpectedInboxWork(t, s)
	}
	if len(fake.extract) != 0 {
		t.Fatalf("fallback-only QAs should stay deferred: %+v", fake.extract)
	}
	for _, id := range []string{qa1, qa2} {
		_, ready := queryMessageSchedule(t, store, id)
		due, ok := domain.ParseUTCMicro(ready)
		if !ok || due.Before(time.Now().UTC().Add(50*time.Minute)) {
			t.Fatalf("fallback-only QA %s ready=%q should remain ~1h in the future", id, ready)
		}
	}
}

// 10. Low-signal automatic traces skipped at L2 do not persist a row yet still slide deferred QA idle deadline.
func TestSessionExtractSkippedLowSignalTraceStillSlidesIdle(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractIdle = 220 * time.Millisecond
		cfg.SessionExtractFallback = 2 * time.Second
		cfg.SessionExtractBatchSize = 12
	})
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)

	qa1 := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-skip-keepalive","message_id":"qa1","kind":"capture_qa",
		"content":{"question":"inspect files","answer":"reading"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	processExpectedInboxWork(t, s)
	_, readyBefore := queryMessageSchedule(t, store, qa1)
	if readyBefore == "" {
		t.Fatal("QA1 should be deferred")
	}

	time.Sleep(80 * time.Millisecond)
	checkTraceSkip(t, s, `{
		"project_id":"p","session_id":"s-skip-keepalive","message_id":"tr-read","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"Path":"README.md"}}
	}`, traceSkipLowSignal)

	_, readyAfter := queryMessageSchedule(t, store, qa1)
	if readyAfter == "" || readyAfter <= readyBefore {
		t.Fatalf("skipped low-signal trace should still slide QA1 ready_at: before=%q after=%q", readyBefore, readyAfter)
	}
	if got := countRows(t, store, "messages"); got != 1 {
		t.Fatalf("skipped low-signal trace must not persist a message row, got %d rows", got)
	}
}
