package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestArchivedSessionToolPolicyAndFixedHistorySnapshot(t *testing.T) {
	s, store, fake := testServer(t, func(c *Config) {
		c.Engine = &previewCapableFakeEngine{fakeEngine: c.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	const offTrace = `{"project_id":"p","session_id":"archive","message_id":"off","kind":"capture_trace","extract_mode":"tool_graph",
		"content":{"origin_function":"read","method_return_value":"archived while off","time":"2026-11-29T01:00:00Z"}}`
	off := agentRequest(t, s, "/ingest", offTrace, http.StatusAccepted)
	if off["status"] != "archived_only" || off["archived"] != true {
		t.Fatalf("receipt without participation = %+v", off)
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || len(fake.ingest) != 0 {
		t.Fatal("archive-only tools entered the worker")
	}
	const endpoint = "/api/raw-records/session-history?dataset_id=ds&session_id=archive&limit=1"
	first := decodeResponse[archivedHistoryPage](t, manage(t, s, "GET", endpoint, "", 200))
	if first.HistoryCursor == "" || first.ToolCalls != 1 || len(first.Traces) != 1 || first.Traces[0].ID != "off" {
		t.Fatalf("offline history = %+v", first)
	}
	enableToolEvidence(t, store)
	dup := agentRequest(t, s, "/ingest", offTrace, http.StatusOK)
	if dup["status"] != "archived_only" || dup["inbox_id"] != off["inbox_id"] {
		t.Fatalf("frozen decision was lost on re-send: %+v", dup)
	}
	blob := strings.Repeat("k", 3<<20)
	on := agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":"archive","message_id":"on",
		"kind":"capture_trace","extract_mode":"tool_graph","content":{"origin_function":"read",
		"method_return_value":%q,"time":"2026-11-28T01:00:00Z"}}`, blob), http.StatusAccepted)
	if on["delivery_purpose"] != "tool_evidence" {
		t.Fatal(on)
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 1 || len(fake.extract) != 0 {
		t.Fatalf("enabled trace went through graph extraction: ingest=%d extract=%d", len(fake.ingest), len(fake.extract))
	}
	fixed := decodeResponse[archivedHistoryPage](t, manage(t, s, "GET", endpoint+"&history_cursor="+url.QueryEscape(first.HistoryCursor), "", 200))
	if fixed.ToolCalls != 1 || len(fixed.Traces) != 1 || fixed.Traces[0].ID != "off" {
		t.Fatalf("late-arriving event shifted fixed page: %+v", fixed)
	}
	fresh := decodeResponse[archivedHistoryPage](t, manage(t, s, "GET", endpoint, "", 200))
	if fresh.ToolCalls != 2 || len(fresh.Traces) != 1 || fresh.Traces[0].ID != "on" || !fresh.Traces[0].Truncated {
		t.Fatalf("fresh chronological page = %+v", fresh)
	}
	var userID string
	must(t, store.DB().QueryRowContext(ctx, "SELECT user_id FROM capture_messages WHERE capture_key=?", off["capture_key"]).Scan(&userID))
	body := manage(t, s, "GET", "/api/raw-records/session-message?dataset_id=ds&session_id=archive&agent_id=agent&user_id="+
		url.QueryEscape(userID)+"&kind=capture_trace&archive_id="+url.QueryEscape(fresh.Traces[0].ArchiveID), "", 200).Body.String()
	if !strings.Contains(body, blob) {
		t.Fatalf("large body read returned %d bytes", len(body))
	}
}

type archivedHistoryPage struct {
	HistoryCursor string                `json:"history_cursor"`
	ToolCalls     int                   `json:"tool_calls"`
	Traces        []engine.SessionTrace `json:"traces"`
}

func TestArchivedSessionDeletionRetriesAfterLocalCommit(t *testing.T) {
	var cleaner *archiveCleaningEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cleaner = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine), err: engine.ErrUnavailable}
		cfg.Engine = cleaner
	})
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const trace = `{"project_id":"p","session_id":"erase","message_id":"trace","kind":"capture_trace",
		"content":{"origin_function":"read","method_return_value":"secret-to-erase"}}`
	out := agentRequest(t, s, "/ingest", trace, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("tool never reached the cache")
	}
	var userID string
	must(t, store.DB().QueryRowContext(ctx, "SELECT user_id FROM capture_messages WHERE capture_key=?", out["capture_key"]).Scan(&userID))
	deletePath := "/api/projects/p/raw-records/sessions/erase?dataset_id=ds&agent_id=agent&user_id=" + url.QueryEscape(userID)
	request(t, s, "GET", deletePath, "", map[string]string{"X-Api-Key": testAgent}, 403)
	request(t, s, "DELETE", deletePath, "", map[string]string{"X-Api-Key": testAgent}, 403)
	manage(t, s, "GET", deletePath, "", 404)
	manage(t, s, "DELETE", deletePath, "", 202)
	item, err := store.GetInboxItem(ctx, out["inbox_id"].(string))
	must(t, err)
	if item.PayloadJSON != "{}" || cleaner.calls != 0 {
		t.Fatalf("delete did not retain a body-free tombstone: state=%+v, calls=%d", item.Status, cleaner.calls)
	}
	status := decodeResponse[map[string]any](t, manage(t, s, "GET", deletePath, "", 200))
	if status["cache_cleanup"] != "pending" {
		t.Fatalf("cleanup status while the engine is unavailable: %v", status)
	}
	after, err := store.GetInboxItem(ctx, item.ID)
	must(t, err)
	if cleaner.calls != 0 || after.UpdatedAt != item.UpdatedAt {
		t.Fatalf("progress check changed the pending job: calls=%d, updated_at=%s", cleaner.calls, after.UpdatedAt)
	}
	duplicate := agentRequest(t, s, "/ingest", trace, http.StatusOK)
	if duplicate["accepted"] != false || duplicate["status"] != "deleted" {
		t.Fatalf("late replay republished deleted body: %+v", duplicate)
	}
	now := time.Now().Add(2 * time.Minute)
	s.Inbox().now = func() time.Time { return now }
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || cleaner.calls != 1 {
		t.Fatalf("pending cleanup was not attempted: worked=%t calls=%d", worked, cleaner.calls)
	}
	manage(t, s, "DELETE", deletePath, "", 202)
	cleaner.err = nil
	now = now.Add(2 * time.Minute)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || cleaner.calls != 2 {
		t.Fatalf("pending cleanup did not retry: worked=%t calls=%d", worked, cleaner.calls)
	}
	manage(t, s, "DELETE", deletePath, "", 200)
	if cleaner.calls != 2 {
		t.Fatalf("repeat after completion cleared cache again: calls=%d", cleaner.calls)
	}
}

type archiveCleaningEngine struct {
	*fakeEngine
	err    error
	calls  int
	delete func(context.Context, engine.Scope, string) error
}

func (e *archiveCleaningEngine) DeleteSessionCache(ctx context.Context, scope engine.Scope, sessionID string) error {
	e.calls++
	if e.delete != nil {
		return e.delete(ctx, scope, sessionID)
	}
	return e.err
}

func TestArchivedSessionSameHostIDKeepsIndependentEngineOwnership(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["other"] = "another-test-agent-token"
		cfg.SessionExtractFallback = time.Minute
	})
	ctx := t.Context()
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "other", Name: "Other", Kind: "codex"}))
	for _, id := range []string{"agent", "other"} {
		manage(t, s, "PUT", "/api/projects/p/acl/"+id, `{"access":"maintain"}`, 200)
	}
	capture := func(actor, token, id, question string) {
		body := fmt.Sprintf(`{"project_id":"p","session_id":"shared","message_id":%q,"user_id":"claimed-subject",
			"kind":"capture_qa","content":{"question":%q,"answer":"answer"}}`, id, question)
		request(t, s, "POST", "/ingest", body, map[string]string{"X-Api-Key": token}, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatalf("did not handle item from %s", actor)
		}
	}
	capture("agent", testAgent, "one", "first agent")
	capture("other", "another-test-agent-token", "two", "second agent")
	capture("agent", testAgent, "three", "first agent again")
	if len(fake.ingest) != 2 {
		t.Fatalf("engine did not retain original assignment: ingested %d rows", len(fake.ingest))
	}
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"shared"}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 {
		t.Fatalf("conflicting archive blocked the original owner's extraction: worked=%t extracts=%d", worked, len(fake.extract))
	}
	history := manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=shared&user_id=claimed-subject&agent_id=other", "", 200)
	if strings.Contains(history.Body.String(), "first agent") || !strings.Contains(history.Body.String(), "second agent") {
		t.Fatalf("archived session contains the wrong subject: %s", history.Body)
	}
	manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=shared&user_id=claimed-subject", "", 409)
}

func TestArchivedSessionManualQASelectionUsesUniqueRecordIdentity(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.SessionExtractFallback = 24 * time.Hour
		cfg.SessionExtractBatchSize = 150
	})
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":false}`, 200)
	accept := func(key, answer string) string {
		out := agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":"manual","message_id":"shared",
			"capture_key":%q,"kind":"capture_qa","content":{"question":"selected QA","answer":%q}}`, key, answer), 202)
		if out["status"] != "archived_only" {
			t.Fatalf("auto processing is suspended: %+v", out)
		}
		return out["archive_id"].(string)
	}
	first := accept("first", "never sent")
	second := accept("second", "selected answer")
	if first == second {
		t.Fatal("distinct capture keys share an archive identity")
	}
	const full = "/api/raw-records/session-message?dataset_id=ds&session_id=manual&agent_id=agent&user_id=agent&kind=capture_qa&archive_id="
	if result := manage(t, s, "GET", full+second, "", 200).Body.String(); !strings.Contains(result, "selected answer") || strings.Contains(result, "never sent") {
		t.Fatal("whole-message read did not select the specified archive row")
	}
	body := fmt.Sprintf(`{"project_id":"p","session_id":"manual","archive_ids":[%q]}`, second)
	agentRequest(t, s, "/session-end", body, 400)
	adminPath := "/api/projects/p/raw-records/sessions/manual/extract-qa"
	adminBody := fmt.Sprintf(`{"agent_id":"agent","user_id":"agent","archive_id":%q}`, second)
	request(t, s, "POST", adminPath, adminBody, map[string]string{"X-Api-Key": testAgent}, 403)
	queued := decodeResponse[map[string]any](t, manage(t, s, "POST", adminPath, adminBody, 202))
	body = fmt.Sprintf(`{"project_id":"p","session_id":"manual","mode":"manual","archive_ids":[%q]}`, second)
	replay := agentRequest(t, s, "/session-end", body, 202)
	if queued["archive_qa_queued"] != float64(1) || replay["archive_qa_queued"] != float64(0) {
		t.Fatalf("manual selection queued more than once: first=%+v replay=%+v", queued, replay)
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 1 {
		t.Fatalf("manual work yielded %d ingests", len(fake.ingest))
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 1 {
		t.Fatalf("manual selection did not bypass the automatic deadline: %+v", fake.extract)
	}
	var receipts string
	must(t, store.DB().QueryRowContext(ctx, "SELECT receipt_status FROM capture_messages WHERE message_row_id=?", first).Scan(&receipts))
	if receipts == "saved" {
		t.Fatal("another archive row with the same host message ID was sent")
	}
}

func TestArchivedSessionPersistsLocallyWhenAutoProcessingIsRevoked(t *testing.T) {
	s, _, fake := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"revoked","message_id":"one",
		"kind":"capture_qa","content":{"question":"still archived","answer":"local"}}`, 202)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":false}`, 200)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 0 {
		t.Fatalf("revocation did not stop the pending engine write: worked=%t ingests=%d", worked, len(fake.ingest))
	}
	history := manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=revoked", "", 200)
	if !strings.Contains(history.Body.String(), "still archived") {
		t.Fatal("revocation destroyed the local archive")
	}
}

func TestArchivedSessionPendingCleanupRecoversAfterWorkerRestart(t *testing.T) {
	var cleaner *archiveCleaningEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cleaner = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = cleaner
		cfg.InboxWorkers = 3
	})
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"pending","message_id":"tr",
		"kind":"capture_trace","content":{"origin_function":"read"}}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("tool did not reach engine")
	}
	path := "/api/projects/p/raw-records/sessions/pending?dataset_id=ds&agent_id=agent&user_id=agent"
	officialPresent := true
	cleaner.delete = func(_ context.Context, scope engine.Scope, sessionID string) error {
		if scope != (engine.Scope{DatasetID: "ds"}) || sessionID != "pending" {
			t.Fatalf("initial cleanup used %v/%s", scope, sessionID)
		}
		officialPresent = false
		return context.DeadlineExceeded
	}
	manage(t, s, "DELETE", path, "", 202)
	initialAttempt := time.Now().Add(2 * time.Minute)
	s.Inbox().now = func() time.Time { return initialAttempt }
	s.Inbox().markDatasetAllActive("ds")
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || cleaner.calls != 0 || !officialPresent {
		t.Fatal("cleanup ran while the target dataset was active")
	}
	s.Inbox().releaseDatasetAll("ds")
	initialAttempt = initialAttempt.Add(10 * time.Second)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || cleaner.calls != 1 || officialPresent {
		t.Fatal("initial cleanup did not simulate a lost success receipt")
	}
	restarted, err := NewServer(s.cfg)
	must(t, err)
	t.Cleanup(func() { must(t, restarted.Shutdown(context.Background())) })
	cleaner.delete = func(ctx context.Context, scope engine.Scope, sessionID string) error {
		if officialPresent || scope != (engine.Scope{DatasetID: "ds"}) || sessionID != "pending" {
			t.Fatalf("retry used %v/%s, official cache exists: %t", scope, sessionID, officialPresent)
		}
		if deadline, bounded := ctx.Deadline(); bounded {
			t.Errorf("gateway placed an extra deadline on engine maintenance: %v", deadline)
		}
		if !restarted.registryMu.TryLock() {
			t.Fatal("cleanup held the project registry lock during engine I/O")
		}
		restarted.registryMu.Unlock()
		if !restarted.Inbox().claimMu.TryLock() {
			t.Fatal("cleanup held the global claim lock during engine I/O")
		}
		restarted.Inbox().claimMu.Unlock()
		manage(t, restarted, "GET", path, "", 200)
		return nil // The official call completed and reported the session was already absent.
	}
	restarted.Inbox().now = func() time.Time { return initialAttempt.Add(2 * time.Minute) }
	worked, err = restarted.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || cleaner.calls != 2 {
		t.Fatalf("stale cleanup did not recover: worked=%t engine calls=%d", worked, cleaner.calls)
	}
	var cleanup string
	must(t, store.DB().QueryRowContext(ctx, `SELECT archive_cleanup_state FROM capture_messages WHERE session_id='pending'`).Scan(&cleanup))
	if cleanup != "complete" {
		t.Fatalf("cleanup state after the engine confirmed absence = %q", cleanup)
	}
	manage(t, restarted, "DELETE", path, "", 200)
	if cleaner.calls != 2 {
		t.Fatal("completed cleanup was replayed")
	}
}

func TestArchivedSessionSlowCleanupDoesNotOverlapAndStopsWithWorker(t *testing.T) {
	var cleaner *archiveCleaningEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cleaner = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = cleaner
		cfg.InboxWorkers = 3
	})
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"slow","message_id":"tr",
		"kind":"capture_trace","content":{"origin_function":"read"}}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("tool did not reach engine")
	}
	const path = "/api/projects/p/raw-records/sessions/slow?dataset_id=ds&agent_id=agent&user_id=agent"
	manage(t, s, "DELETE", path, "", 202)
	claimTime := time.Now().Add(2 * time.Minute)
	s.Inbox().now = func() time.Time { return claimTime }
	started := make(chan struct{})
	cleaner.delete = func(ctx context.Context, _ engine.Scope, _ string) error {
		if cleaner.calls != 1 {
			return engine.ErrUnavailable
		}
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	s.Inbox().Start(ctx)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("background cleanup was not started")
	}
	worked, err = s.retryDueRawSessionCleanup(ctx, claimTime.Add(2*time.Minute))
	must(t, err)
	if worked {
		t.Error("cleanup became claimable while its earlier request was still in flight")
	}
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Inbox().Stop(stop); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted worker shutdown = %v", err)
	}
	if active := s.Inbox().allActiveDatasetsSnapshot(); len(active) != 0 {
		t.Fatalf("canceled cleanup kept dataset active: %v", active)
	}
	if cleaner.calls != 1 {
		t.Fatalf("unexpected overlapping cleanup: %d calls", cleaner.calls)
	}
	status := decodeResponse[map[string]any](t, manage(t, s, "GET", path, "", 200))
	if status["cache_cleanup"] != "pending" {
		t.Fatalf("canceled cleanup reported terminal state: %v", status)
	}
}

func TestArchivedSessionPendingCleanupRechecksOwnership(t *testing.T) {
	var cleaner *archiveCleaningEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		cleaner = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = cleaner
	})
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"shared","message_id":"tr",
		"kind":"capture_trace","content":{"origin_function":"read"}}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("tool did not reach engine")
	}
	path := "/api/projects/p/raw-records/sessions/shared?dataset_id=ds&agent_id=agent&user_id=agent"
	manage(t, s, "DELETE", path, "", 202)
	// A legacy delivery for another subject started while cleanup was pending.
	_, err = store.DB().ExecContext(ctx, `INSERT INTO conversation
		(id,project_id,dataset_id,agent_id,session_id,message_id,user_id,kind,attempts,created_at,updated_at,archive_state)
		VALUES('other-message','p','ds','other','shared','another','other','capture_qa',1,'','', 'available')`)
	must(t, err)
	s.Inbox().now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	status := decodeResponse[map[string]any](t, manage(t, s, "GET", path, "", 200))
	if !worked || cleaner.calls != 0 || status["cache_cleanup"] != "needs_review" {
		t.Fatalf("ambiguous cleanup attempted engine deletion: worked=%t calls=%d response=%v", worked, cleaner.calls, status)
	}
}

func TestArchivedSessionCleanupRejectsStaleDataset(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.DatasetID = "ds2"
	must(t, store.UpsertProject(ctx, project))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"shared","message_id":"qa",
		"kind":"capture_qa","content":{"question":"Keep the new dataset's copy","answer":"Keep it"}}`, 202)
	const path = "/api/projects/p/raw-records/sessions/shared?agent_id=agent&user_id=agent"
	manage(t, s, "DELETE", path, "", 400)
	manage(t, s, "DELETE", path+"&dataset_id=ds", "", 409)
	manage(t, s, "GET", path+"&dataset_id=ds", "", 409)
	manage(t, s, "GET", path+"&dataset_id=ds2", "", 404)
	var state, payload string
	must(t, store.DB().QueryRowContext(ctx, `SELECT archive_state,payload_json FROM capture_messages WHERE dataset_id='ds2' AND session_id='shared'`).Scan(&state, &payload))
	if state != "available" || !strings.Contains(payload, "Keep the new dataset's copy") {
		t.Fatal("stale cleanup changed the new project's archive")
	}
}

type expiringEvidenceEngine struct {
	*fakeEngine
	expired  string
	omitSeal bool
}

func (e *expiringEvidenceEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	result, err := e.fakeEngine.Extract(ctx, req)
	for _, id := range req.ExpectedEntryIDs {
		if id == e.expired {
			if e.omitSeal {
				result.CoveredEntryIDs = slices.DeleteFunc(slices.Clone(result.CoveredEntryIDs), func(covered string) bool { return covered == id })
				return result, err
			}
			return engine.ExtractResult{}, &engine.EngineError{StatusCode: 409, Code: "session_materials_expired", Err: engine.ErrConflict}
		}
	}
	return result, err
}

func TestArchivedToolEvidenceExpiryBlocksWholeBatch(t *testing.T) {
	exerciseIncompleteToolEvidenceBatch(t, false, "session_materials_expired")
}

func TestArchivedToolEvidenceUnsealedResultBlocksWholeBatch(t *testing.T) {
	exerciseIncompleteToolEvidenceBatch(t, true, "tool evidence coverage unconfirmed")
}

func exerciseIncompleteToolEvidenceBatch(t *testing.T, omitSeal bool, reason string) {
	t.Helper()
	var engineMock *expiringEvidenceEngine
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.SessionExtractFallback = time.Minute
		engineMock = &expiringEvidenceEngine{fakeEngine: cfg.Engine.(*fakeEngine), omitSeal: omitSeal}
		cfg.Engine = engineMock
	})
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	trace := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"expiry","message_id":"trace-day-zero","kind":"capture_trace",
		"content":{"origin_function":"read","time":"2026-11-01T00:00:00Z"}}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("tool was not dispatched")
	}
	receipt, err := store.GetCaptureReceipt(ctx, trace["capture_key"].(string))
	must(t, err)
	engineMock.expired = receipt.EntryID
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"expiry","message_id":"qa-day-six","kind":"capture_qa",
		"content":{"question":"q","answer":"a","time":"2026-11-07T00:00:00Z"}}`, 202)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("QA was not dispatched")
	}
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"expiry"}`, 202)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	job, err := store.GetSessionFlushJob(ctx, "ds", "expiry")
	must(t, err)
	if !worked || job.Status != "unknown" || !strings.Contains(job.LastError, reason) || len(fake.ingest) != 2 {
		t.Fatalf("incomplete evidence was ignored or replayed: job=%+v ingests=%d", job, len(fake.ingest))
	}
	var batchID string
	var unknown bool
	must(t, store.DB().QueryRowContext(ctx, "SELECT extract_batch_id,extract_result_unknown FROM capture_messages WHERE capture_key=?",
		trace["capture_key"]).Scan(&batchID, &unknown))
	if batchID != job.ID || !unknown {
		t.Fatalf("unresolved tool evidence was not persisted on the batch: batch=%q unknown=%t", batchID, unknown)
	}
}

func TestArchivedToolEvidenceCoverageLeavesLaterTraceForNextTurn(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = time.Minute })
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	capture := func(id, kind, content string) string {
		t.Helper()
		body := fmt.Sprintf(`{"project_id":"p","session_id":"evidence","message_id":%q,"kind":%q,"content":%s}`, id, kind, content)
		out := agentRequest(t, s, "/ingest", body, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatalf("capture %s did not dispatch", id)
		}
		r, err := store.GetCaptureReceipt(ctx, out["capture_key"].(string))
		must(t, err)
		return r.EntryID
	}
	early := capture("early", "capture_trace", `{"origin_function":"read","time":"2026-11-01T00:00:00Z"}`)
	late := capture("late", "capture_trace", `{"origin_function":"read","time":"2026-11-08T00:00:00Z"}`)
	firstQA := capture("first", "capture_qa", `{"question":"first","answer":"done","time":"2026-11-07T00:00:00Z"}`)
	flush := func() {
		t.Helper()
		agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"evidence"}`, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("session flush did not run")
		}
	}
	flush()
	if len(fake.extract) != 1 || !slices.Equal(fake.extract[0].ExpectedEntryIDs, []string{early, firstQA}) {
		t.Fatalf("wrong first cutoff: %+v", fake.extract)
	}
	secondQA := capture("second", "capture_qa", `{"question":"second","answer":"done","time":"2026-11-09T00:00:00Z"}`)
	flush()
	if len(fake.extract) != 2 || !slices.Equal(fake.extract[1].ExpectedEntryIDs, []string{late, secondQA}) {
		t.Fatalf("successful evidence was included again or late evidence was dropped: %+v", fake.extract)
	}
}

func TestArchivedRawRecordsChildPreviewsMatchParentIdentity(t *testing.T) {
	const otherToken = "another-test-agent-token"
	s, store, _ := testServer(t, func(cfg *Config) { cfg.AgentTokens["other"] = otherToken })
	must(t, store.ConnectAgent(t.Context(), domain.Agent{ID: "other", Name: "Other", Kind: "codex"}))
	for _, id := range []string{"agent", "other"} {
		manage(t, s, "PUT", "/api/projects/p/acl/"+id, `{"access":"maintain"}`, 200)
	}
	identities := []struct{ agent, user, token, title string }{
		{"agent", "one", testAgent, "First child"},
		{"agent", "two", testAgent, "Second child"},
		{"other", "one", otherToken, "Third child"},
	}
	for _, identity := range identities {
		for _, session := range []struct{ id, parent, question string }{
			{"parent", "", "Parent question"},
			{"child", "parent", identity.title},
		} {
			body := fmt.Sprintf(`{"project_id":"p","session_id":%q,"parent_session_id":%q,"user_id":%q,"message_id":%q,
				"kind":"capture_qa","content":{"question":%q,"answer":"Answer"}}`,
				session.id, session.parent, identity.user, identity.title+"-"+session.id, session.question)
			request(t, s, "POST", "/ingest", body, map[string]string{"X-Api-Key": identity.token}, http.StatusAccepted)
		}
	}
	checkChild := func(t *testing.T, list []rawItem, agent, user, title string) {
		t.Helper()
		if len(list) != 1 || !list[0].Archived || list[0].SessionID != "child" ||
			list[0].ParentSessionID != "parent" || list[0].AgentID != agent ||
			list[0].UserID != user || list[0].Title != title {
			t.Fatalf("child for %s/%s = %+v", agent, user, list)
		}
	}
	for _, kind := range []string{"all", "session"} {
		t.Run(kind, func(t *testing.T) {
			result := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/raw-records?project_id=p&kind="+kind, "", http.StatusOK))
			if len(result.Items) != len(identities) {
				t.Fatalf("parents = %+v", result.Items)
			}
			for _, identity := range identities {
				index := slices.IndexFunc(result.Items, func(item rawItem) bool {
					return item.SessionID == "parent" && item.AgentID == identity.agent && item.UserID == identity.user
				})
				if index < 0 || result.Items[index].ChildCount != 1 || result.Items[index].ChildrenHasMore {
					t.Fatalf("unexpected parent for %s/%s: %+v", identity.agent, identity.user, result.Items)
				}
				checkChild(t, result.Items[index].ChildrenPreview, identity.agent, identity.user, identity.title)
			}
		})
	}
	t.Run("children", func(t *testing.T) {
		for _, identity := range identities {
			path := "/v1/projects/p/raw-records/sessions/parent/children?agent_id=" + identity.agent + "&user_id=" + identity.user
			result := decodeResponse[struct {
				pageResult[rawItem]
				Total int `json:"total_count"`
			}](t, manage(t, s, "GET", path, "", http.StatusOK))
			if result.Total != 1 {
				t.Fatalf("total for %s/%s = %d", identity.agent, identity.user, result.Total)
			}
			checkChild(t, result.Items, identity.agent, identity.user, identity.title)
		}
		path := "/v1/projects/p/raw-records/sessions/parent/children?user_id=two"
		result := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path, "", http.StatusOK))
		checkChild(t, result.Items, "agent", "two", "Second child")
	})
}
