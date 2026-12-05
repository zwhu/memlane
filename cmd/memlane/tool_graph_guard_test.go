package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/kit/agents"
)

type toolGraphGuardCompleter struct {
	requests  [][]byte
	fail      bool
	onRequest func(context.Context, []byte) error
}

func (*toolGraphGuardCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c *toolGraphGuardCompleter) Complete(ctx context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	body, err := json.Marshal(req.Messages)
	if err != nil {
		return native.CompletionResponse{}, err
	}
	c.requests = append(c.requests, body)
	if c.onRequest != nil {
		if err := c.onRequest(ctx, body); err != nil {
			return native.CompletionResponse{}, err
		}
	}
	res := native.CompletionResponse{ModelDigest: req.ExpectedModelDigest}
	switch req.SchemaName {
	case "CodingDistillAndGraph":
		if c.fail {
			return res, errors.New("test completion failed")
		}
		indices, err := mockSessionSourceIndices(req)
		if err != nil {
			return res, err
		}
		res.Content = fmt.Sprintf(`{"lessons":[{"title":"Storage","statement":"Use SQLite WAL for durable writes.","why_learned":"Verified in the session","lesson_type":"convention","state_key":"","source_indices":%s,"source_phrases":[]}],"entities":[],"edges":[]}`, indices)
	case "ConflictReview":
		res.Content = `{"reviewed_entity_ids":[],"supersessions":[]}`
	case "GraphExtraction":
		res.Content = `{"entities":[],"edges":[]}`
	default:
		return res, fmt.Errorf("unexpected model schema %q", req.SchemaName)
	}
	return res, nil
}

type toolGraphGuardHarness struct {
	server *gateway.Server
	store  *domain.Store
	engine *native.Engine
	raw    *sql.DB
	model  *toolGraphGuardCompleter
}

func newToolGraphGuardHarness(t *testing.T, configure ...func(*gateway.Config)) toolGraphGuardHarness {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	model := &toolGraphGuardCompleter{}
	eng, err := native.OpenWithHandles(ctx, native.Config{Completer: model}, store.SQLiteHandles())
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })
	raw := store.Reader()
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: toolGraphTestAgent, Name: toolGraphTestAgent, Kind: "pi"}))
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "guard-model", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "guard-test",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	cfg := gateway.Config{
		Store: store, Engine: eng, Models: eng, SessionExtractFallback: time.Hour,
		ManagementToken: nativeTestManagement, AgentTokens: map[string]string{toolGraphTestAgent: toolGraphTestToken},
	}
	for _, option := range configure {
		option(&cfg)
	}
	server, err := gateway.NewServer(cfg)
	require(t, err)
	t.Cleanup(func() { require(t, server.Shutdown(context.Background())) })
	require(t, server.ApplyActiveGeneration(ctx))
	return toolGraphGuardHarness{server: server, store: store, engine: eng, raw: raw, model: model}
}

func (h toolGraphGuardHarness) project(t *testing.T, project string) {
	t.Helper()
	require(t, h.store.UpsertProject(t.Context(), domain.Project{ID: project, Name: project, DatasetID: project, AutoCapture: true}))
	maintain := domain.AccessMaintain
	require(t, h.store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project", TargetID: project, AgentID: toolGraphTestAgent, Access: &maintain,
	}))
}

func (h toolGraphGuardHarness) agentRequest(t *testing.T, path, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+toolGraphTestToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
	}
	var result map[string]any
	require(t, json.Unmarshal(rec.Body.Bytes(), &result))
	return result
}

func (h toolGraphGuardHarness) setting(t *testing.T, project, value string) {
	t.Helper()
	path := "/api/tool-graph/settings"
	if project != "" {
		path = "/api/projects/" + project + "/tool-graph/settings"
	}
	nativeHandlerRequest(t, h.server.Handler(), "PUT", path, `{"enabled":`+value+`}`, 200)
}

func (h toolGraphGuardHarness) capture(t *testing.T, project, session, marker string, trace bool) string {
	t.Helper()
	return h.captureWithMode(t, project, session, marker, trace, "")
}

func (h toolGraphGuardHarness) captureWithMode(t *testing.T, project, session, marker string, trace bool, mode string) string {
	t.Helper()
	kind := "capture_qa"
	content := fmt.Sprintf(`{"question":%q,"answer":"Use SQLite WAL for durable writes."}`, marker)
	if trace {
		kind = "capture_trace"
		content = fmt.Sprintf(`{"origin_function":"apply_patch","method_params":{"path":%q}}`, marker+".go")
	}
	out := h.agentRequest(t, "/ingest", fmt.Sprintf(`{"project_id":%q,"session_id":%q,"message_id":%q,"kind":%q,"mode":%q,"content":%s}`, project, session, marker, kind, mode, content))
	key, _ := out["capture_key"].(string)
	if key == "" {
		t.Fatalf("missing capture key: %v", out)
	}
	if out["delivery_purpose"] != "archive_only" {
		h.process(t)
	}
	return key
}

func (h toolGraphGuardHarness) process(t *testing.T) {
	t.Helper()
	worked, err := h.server.Inbox().ProcessOnce(t.Context())
	require(t, err)
	if !worked {
		t.Fatal("expected inbox or extraction work")
	}
}

func (h toolGraphGuardHarness) queue(t *testing.T, project, session string) {
	t.Helper()
	out := h.agentRequest(t, "/session-end", fmt.Sprintf(`{"project_id":%q,"session_id":%q}`, project, session))
	if out["queued"] != true {
		t.Fatalf("expected queued session extraction: %v", out)
	}
}

func (h toolGraphGuardHarness) rawTrace(t *testing.T, key, marker string) string {
	t.Helper()
	receipt, err := h.store.GetCaptureReceipt(t.Context(), key)
	require(t, err)
	var payload string
	require(t, h.raw.QueryRowContext(t.Context(), `SELECT CASE WHEN json_type(payload_json,'$.content')='object' THEN json_extract(payload_json,'$.content') ELSE payload_json END FROM messages WHERE entry_id=? AND kind='capture_trace'`, receipt.EntryID).Scan(&payload))
	if !strings.Contains(payload, marker) {
		t.Fatalf("native raw trace %q missing from %s", marker, payload)
	}
	return receipt.EntryID
}

func (h toolGraphGuardHarness) checkTrace(t *testing.T, key, marker, wantPurpose, wantPhase string) {
	t.Helper()
	var purpose, phase, state, payload, batch, attempt string
	require(t, h.store.DB().QueryRowContext(t.Context(), `SELECT delivery_purpose,extract_work_phase,archive_state,
	 payload_json,extract_batch_id,extract_attempt_id FROM capture_messages WHERE capture_key=?`, key).
		Scan(&purpose, &phase, &state, &payload, &batch, &attempt))
	if purpose != wantPurpose || phase != wantPhase || state != "available" || !strings.Contains(payload, marker) ||
		phase == "not_required" && (batch != "" || attempt != "") {
		t.Errorf("trace %s: purpose=%s phase=%s archive=%s batch=%q attempt=%q payload=%s", marker, purpose, phase, state, batch, attempt, payload)
	}
}

func (h toolGraphGuardHarness) checkDistillation(t *testing.T, project, session, qa string, included, excluded []string) {
	t.Helper()
	var sawQA bool
	for _, req := range h.model.requests {
		if strings.Contains(string(req), qa) {
			sawQA = true
			for _, marker := range included {
				if !strings.Contains(string(req), marker) {
					t.Errorf("Completer request for %s omitted %s", qa, marker)
				}
			}
		}
		for _, marker := range excluded {
			if strings.Contains(string(req), marker) {
				t.Errorf("disabled trace %s leaked into Completer request: %s", marker, req)
			}
		}
	}
	if !sawQA {
		t.Errorf("Completer did not receive %s", qa)
	}
	job, err := h.store.GetSessionFlushJob(t.Context(), project, session)
	require(t, err)
	if job.Status != "succeeded" {
		t.Errorf("batch status = %s, error = %q", job.Status, job.LastError)
	}
	var documents int
	require(t, h.raw.QueryRowContext(t.Context(), "SELECT count(*) FROM memories WHERE dataset_id=? AND kind='memory' AND session_id=?", project, session).Scan(&documents))
	if documents == 0 {
		t.Errorf("distilled knowledge document missing for %s", session)
	}
	h.model.requests = nil
}

func TestPreIngestTraceNativeSkipsNeverWriteRawEntries(t *testing.T) {
	h := newToolGraphGuardHarness(t)
	const project = "trace-admission-native"
	h.project(t, project)
	agent, err := h.store.GetAgent(t.Context(), toolGraphTestAgent)
	require(t, err)
	agent.Kind = agents.HostCodex
	require(t, h.store.UpsertAgent(t.Context(), agent))
	count := func() int {
		t.Helper()
		var rows int
		require(t, h.raw.QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE capture_phase='saved' AND entry_id<>''").Scan(&rows))
		return rows
	}
	for _, tc := range []struct{ setting, tool, status string }{
		{"false", "apply_patch", "skipped_tool_policy"},
		{"true", "view_image", "skipped_low_signal_trace"},
	} {
		h.setting(t, "", tc.setting)
		before := count()
		body := fmt.Sprintf(`{"project_id":%q,"session_id":%q,"kind":"capture_trace",
			"content":{"origin_function":%q,"method_params":{"path":"safe.go"}}}`, project, tc.status, tc.tool)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+toolGraphTestToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.server.Handler().ServeHTTP(rec, req)
		if want := fmt.Sprintf(`{"ok":true,"accepted":false,"status":%q}`, tc.status); rec.Code != 200 || rec.Body.String() != want {
			t.Fatalf("skip = %d %s, want 200 %s", rec.Code, rec.Body, want)
		}
		worked, err := h.server.Inbox().ProcessOnce(t.Context())
		require(t, err)
		if after := count(); worked || after != before {
			t.Fatalf("%s wrote to Native: work=%t, rows %d -> %d", tc.status, worked, before, after)
		}
	}
	before := count()
	h.capture(t, project, "accepted", "PATCH_AFTER_SKIP", true)
	if after := count(); after != before+1 {
		t.Fatalf("accepted trace row count %d -> %d", before, after)
	}
}

func TestToolGraphGuardGlobalDisableAndRetry(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			h := newToolGraphGuardHarness(t)
			const project, session, qa, trace = "global-project", "global-session", "QA_GLOBAL_WAL", "TRACE_GLOBAL_SECRET"
			h.project(t, project)
			key := h.capture(t, project, session, trace, true)
			h.rawTrace(t, key, trace)
			h.checkTrace(t, key, trace, "tool_evidence", "not_required")
			h.capture(t, project, session, qa, false)
			if retry {
				h.queue(t, project, session)
				h.model.fail = true
				h.process(t)
				h.model.fail = false
				job, err := h.store.GetSessionFlushJob(t.Context(), project, session)
				require(t, err)
				if job.Status != "failed" {
					t.Fatalf("retry setup did not fail: %+v", job)
				}
				h.checkTrace(t, key, trace, "tool_evidence", "failed")
				h.model.requests = nil
			}
			h.setting(t, "", "false")
			h.checkTrace(t, key, trace, "archive_only", "not_required")
			if retry {
				ids, err := h.server.Inbox().RetryFailed(t.Context(), project)
				require(t, err)
				if len(ids) != 1 {
					t.Fatalf("expected one retried batch: %v", ids)
				}
			} else {
				h.queue(t, project, session)
			}
			h.process(t)
			h.checkDistillation(t, project, session, qa, nil, []string{trace})
			h.rawTrace(t, key, trace)
			history := nativeHandlerRequest(t, h.server.Handler(), "GET",
				"/api/raw-records/session-history?dataset_id="+project+"&session_id="+session, "", 200)
			archived, err := json.Marshal(history["traces"])
			require(t, err)
			if !strings.Contains(string(archived), trace) {
				t.Fatalf("trace is missing from the original records API: %s", archived)
			}
		})
	}
}

func TestToolGraphGuardProjectOverrides(t *testing.T) {
	h := newToolGraphGuardHarness(t)
	const a, b, c = "project-a", "project-b", "project-c"
	for _, project := range []string{a, b, c} {
		h.project(t, project)
	}
	oldA := h.capture(t, a, "sa", "TRACE_A_BEFORE", true)
	h.setting(t, a, "false")
	newA := h.captureWithMode(t, a, "sa", "TRACE_A_AFTER", true, "manual")
	h.capture(t, a, "sa", "QA_A_WAL", false)
	h.queue(t, a, "sa")
	h.process(t)
	h.checkDistillation(t, a, "sa", "QA_A_WAL", nil, []string{"TRACE_A_BEFORE", "TRACE_A_AFTER"})
	h.checkTrace(t, oldA, "TRACE_A_BEFORE", "archive_only", "not_required")
	h.checkTrace(t, newA, "TRACE_A_AFTER", "archive_only", "not_required")

	h.capture(t, b, "sb", "TRACE_B_ALLOWED", true)
	h.capture(t, b, "sb", "QA_B_WAL", false)
	h.queue(t, b, "sb")
	h.process(t)
	h.checkDistillation(t, b, "sb", "QA_B_WAL", []string{"TRACE_B_ALLOWED"}, nil)

	h.setting(t, c, "true")
	h.setting(t, "", "false")
	key := h.capture(t, c, "sc", "TRACE_C_OVERRIDE", true)
	h.rawTrace(t, key, "TRACE_C_OVERRIDE")
	h.checkTrace(t, key, "TRACE_C_OVERRIDE", "tool_evidence", "not_required")
	h.capture(t, c, "sc", "QA_C_WAL", false)
	h.setting(t, c, "null")
	h.checkTrace(t, key, "TRACE_C_OVERRIDE", "archive_only", "not_required")
	h.queue(t, c, "sc")
	h.process(t)
	h.checkDistillation(t, c, "sc", "QA_C_WAL", nil, []string{"TRACE_C_OVERRIDE"})
}

func TestToolGraphGuardReenableOnlyUsesNewTrace(t *testing.T) {
	h := newToolGraphGuardHarness(t)
	const project, session = "reenable-project", "reenable-session"
	h.project(t, project)
	old := h.capture(t, project, session, "OLD_TRACE", true)
	h.capture(t, project, session, "QA1_WAL", false)
	h.setting(t, "", "false")
	h.setting(t, "", "true")
	h.capture(t, project, session, "NEW_TRACE", true)
	h.capture(t, project, session, "QA2_WAL", false)
	h.queue(t, project, session)
	h.process(t)
	h.checkDistillation(t, project, session, "QA2_WAL", []string{"NEW_TRACE", "QA1_WAL"}, []string{"OLD_TRACE"})
	h.checkTrace(t, old, "OLD_TRACE", "archive_only", "not_required")
}

func TestToolGraphGuardDisableBetweenClaimAndDispatch(t *testing.T) {
	h := newToolGraphGuardHarness(t)
	const project, session, trace = "race-project", "race-session", "RACE_TRACE"
	h.project(t, project)
	key := h.capture(t, project, session, trace, true)
	entryID := h.rawTrace(t, key, trace)
	h.capture(t, project, session, "QA_RACE_WAL", false)
	h.queue(t, project, session)
	job, err := h.store.ClaimNextSessionFlushExcludingDatasetsAt(t.Context(), nil, time.Now())
	require(t, err)
	if !slices.Contains(job.EntryIDs, entryID) || !slices.Contains(job.ToolEvidenceIDs, entryID) {
		t.Fatalf("trace missing from claimed batch: %+v", job)
	}
	h.setting(t, "", "false")
	h.checkTrace(t, key, trace, "archive_only", "claimed")
	worked, err := h.server.Inbox().FinishSessionFlushJob(t.Context(), job)
	require(t, err)
	if !worked {
		t.Fatal("claimed QA did not finish")
	}
	h.checkDistillation(t, project, session, "QA_RACE_WAL", nil, []string{trace})
	h.checkTrace(t, key, trace, "archive_only", "not_required")
}

func TestNativeToolGraphGuardRevokesWaitingBatchAndPreservesIssuedReceipt(t *testing.T) {
	for _, alreadyStarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_started=%t", alreadyStarted), func(t *testing.T) {
			h := newToolGraphGuardHarness(t)
			const project, session, qa, trace = "lock-project", "lock-session", "QA_LOCK_WAL", "TRACE_LOCK_POLICY"
			h.project(t, project)
			key := h.capture(t, project, session, trace, true)
			traceID := h.rawTrace(t, key, trace)
			h.capture(t, project, session, qa, false)
			h.queue(t, project, session)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			job, err := h.store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
			require(t, err)
			if !slices.Contains(job.ToolEvidenceIDs, traceID) {
				t.Fatalf("batch did not pin the trace: %+v", job)
			}

			held, release := make(chan struct{}), make(chan struct{})
			var once, signalHeld sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			waitForRelease := func(ctx context.Context) error {
				signalHeld.Do(func() { close(held) })
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			awaitHeld := func() {
				select {
				case <-held:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			holder := make(chan error, 1)
			if alreadyStarted {
				h.model.onRequest = func(ctx context.Context, body []byte) error {
					if strings.Contains(string(body), qa) {
						return waitForRelease(ctx)
					}
					return nil
				}
			} else {
				model, err := h.engine.ModelStatus(ctx)
				require(t, err)
				go func() {
					_, err := h.engine.Extract(ctx, engine.ExtractRequest{
						Mode: engine.ExtractModeConflictReview, Scope: engine.Scope{DatasetID: project},
						AttemptID: "test-lock-holder", ExpectedModelDigest: model.ModelDigest,
						OnEnginePhase: func(phase string) error {
							if phase == "engine_started" {
								return waitForRelease(ctx)
							}
							return nil
						},
					})
					holder <- err
				}()
				awaitHeld()
			}
			result := make(chan error, 1)
			go func() {
				worked, err := h.server.Inbox().FinishSessionFlushJob(ctx, job)
				if !worked {
					err = errors.Join(err, errors.New("worker did not settle the attempt"))
				}
				result <- err
			}()
			wantPhase := "engine_waiting"
			if alreadyStarted {
				wantPhase = "engine_started"
				awaitHeld()
			}
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				var phase string
				require(t, h.store.DB().QueryRowContext(ctx, `SELECT extract_work_phase FROM capture_messages WHERE entry_id=?`, traceID).Scan(&phase))
				if phase == wantPhase {
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("trace was %s while waiting for %s: %v", phase, wantPhase, ctx.Err())
				}
			}
			h.setting(t, "", "false")
			unblock()
			await := func(done <-chan error) {
				select {
				case err := <-done:
					require(t, err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			await(result)
			if alreadyStarted {
				h.checkDistillation(t, project, session, qa, []string{trace}, nil)
				h.checkTrace(t, key, trace, "archive_only", "succeeded")
				var attempt, runID string
				require(t, h.store.DB().QueryRowContext(ctx, `SELECT extract_attempt_id,extract_engine_run_id FROM capture_messages WHERE entry_id=?`, traceID).Scan(&attempt, &runID))
				if attempt != job.AttemptID || runID == "" {
					t.Fatalf("issued attempt lost its receipt: attempt=%s run=%q", attempt, runID)
				}
			} else {
				await(holder)
				h.checkTrace(t, key, trace, "archive_only", "not_required")
				var phase string
				var calls int
				require(t, h.raw.QueryRowContext(ctx, `SELECT status,json_extract(payload_json,'$.model_calls') FROM ops_records WHERE kind='tool_graph_job' AND id=?`, job.AttemptID).Scan(&phase, &calls))
				if phase != "failed" || calls != 0 {
					t.Fatalf("revoked native attempt: phase=%s calls=%d", phase, calls)
				}
				h.process(t)
				h.checkDistillation(t, project, session, qa, nil, []string{trace})
			}
		})
	}
}

func TestNativeToolGraphGuardAutomaticBatchExcludesPreviouslyArchivedTrace(t *testing.T) {
	h := newToolGraphGuardHarness(t)
	const project, session = "automatic-graph-project", "automatic-graph-session"
	const archived, allowed = "ARCHIVED_BEFORE_REENABLE", "AUTHORIZED_AFTER_REENABLE"
	h.project(t, project)
	key := h.capture(t, project, session, archived, true)
	archivedID := h.rawTrace(t, key, archived)
	h.setting(t, "", "false")
	h.setting(t, "", "true")
	h.checkTrace(t, key, archived, "archive_only", "not_required")

	item, err := h.store.EnqueueInboxItem(t.Context(), domain.CaptureInboxItem{
		ProjectID: project, DatasetID: project, SessionID: session, AgentID: toolGraphTestAgent,
		MessageID: "legacy-graph-intent", Kind: "capture_trace",
		PayloadJSON: fmt.Sprintf(`{"content":{"origin_function":"Read","method_params":{"path":%q}},
		 "source_meta":{"session_id":%q},"extract_mode":"tool_graph"}`, allowed+".go", session),
	})
	require(t, err)
	h.process(t)
	var status, phase string
	require(t, h.store.DB().QueryRowContext(t.Context(), `SELECT status,extract_work_phase FROM capture_messages WHERE id=?`, item.ID).Scan(&status, &phase))
	if status != "succeeded" || phase != "succeeded" || len(h.model.requests) != 1 ||
		!strings.Contains(string(h.model.requests[0]), allowed) || strings.Contains(string(h.model.requests[0]), archived) {
		t.Fatalf("automatic tool graph: status=%s phase=%s model requests=%q", status, phase, h.model.requests)
	}
	var state string
	require(t, h.raw.QueryRowContext(t.Context(), `SELECT coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') FROM messages WHERE entry_id=?`, archivedID).Scan(&state))
	if state != native.ToolGraphStatePending {
		t.Fatalf("archived trace unexpectedly received a graph watermark: %s", state)
	}
}

func TestNativeToolGraphGuardAllowsReviewedManualGraphWhileDisabled(t *testing.T) {
	server, store, _ := newNativeToolGraphServer(t, nativeToolGraphCompleter{})
	handler := server.Handler()
	postNativeToolGraphTrace(t, handler, "manual-graph", "cached-trace", "")
	worked, err := server.Inbox().ProcessOnce(t.Context())
	require(t, err)
	if !worked {
		t.Fatal("trace was not cached before disabling tool extraction")
	}
	// A stale or absent session projection must not hide cached traces from
	// the explicit manual preview.
	_, err = store.DB().ExecContext(t.Context(), `DELETE FROM conversation WHERE record_kind='session' AND dataset_id=?`, toolGraphTestDataset)
	require(t, err)
	nativeHandlerRequest(t, handler, "PUT", "/api/tool-graph/settings", `{"enabled":false}`, 200)
	runNativeReviewedToolGraphJob(t, handler, "reviewed-while-disabled", 1)
}

type toolGraphBatchObserver struct {
	*native.Engine
	running chan<- engine.ToolGraphBatchRequest
}

func (e *toolGraphBatchObserver) ToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
	if req.Action == "run" {
		e.running <- req
	}
	return e.Engine.ToolGraphBatch(ctx, req)
}

func TestNativeToolGraphGuardRevokesLegacyDocumentWhileWaitingForDatasetLock(t *testing.T) {
	batchStarted := make(chan engine.ToolGraphBatchRequest, 1)
	h := newToolGraphGuardHarness(t, func(cfg *gateway.Config) {
		cfg.Engine = &toolGraphBatchObserver{Engine: cfg.Engine.(*native.Engine), running: batchStarted}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const project, session, trace, body = "automatic-lock", "session", "TRACE_WAITING_GRAPH", "Legacy document body"
	h.project(t, project)
	traceKey := h.capture(t, project, session, trace, true)
	traceID := h.rawTrace(t, traceKey, trace)
	item, err := h.store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: project, DatasetID: project, SessionID: session, AgentID: toolGraphTestAgent,
		MessageID: "legacy-document", Kind: "document", PayloadJSON: `{"content":"Legacy document body","extract_mode":"tool_graph"}`,
	})
	require(t, err)
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	holderDone := make(chan error, 1)
	holderStopped := errors.New("test lock holder released")
	go func() {
		_, err := h.engine.Extract(ctx, engine.ExtractRequest{
			Scope: engine.Scope{DatasetID: project}, Mode: engine.ExtractModeConflictReview, AttemptID: "lock-holder",
			OnEnginePhase: func(phase string) error {
				if phase == "engine_started" {
					close(held)
					<-release
					return holderStopped
				}
				return nil
			},
		})
		holderDone <- err
	}()
	select {
	case <-held:
	case err := <-holderDone:
		t.Fatalf("cannot hold native dataset lock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	inboxDone := make(chan error, 1)
	go func() {
		worked, err := h.server.Inbox().ProcessOnce(ctx)
		if !worked {
			err = errors.Join(err, errors.New("worker did not settle the legacy document"))
		}
		inboxDone <- err
	}()
	var dispatched engine.ToolGraphBatchRequest
	select {
	case dispatched = <-batchStarted:
	case err := <-inboxDone:
		t.Fatalf("inbox completed before dispatching a batch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	job, err := h.store.GetToolGraphJob(ctx, "control", dispatched.OperationID)
	require(t, err)
	if job.Status != "running" || !strings.Contains(job.PayloadJSON, dispatched.Batch.DocumentID) {
		t.Fatalf("batch intent was not persisted: %+v", job)
	}
	h.setting(t, "", "false")
	unblock()
	await := func(done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	if err := await(holderDone); !errors.Is(err, holderStopped) {
		t.Fatalf("lock holder finished with %v", err)
	}
	require(t, await(inboxDone))
	job, err = h.store.GetToolGraphJob(ctx, "control", dispatched.OperationID)
	require(t, err)
	var journal struct {
		CurrentBatch  *engine.ToolGraphBatchRequest `json:"current_batch"`
		BatchReceipts []struct {
			Result engine.ToolGraphBatchResult `json:"result"`
		} `json:"batch_receipts"`
	}
	require(t, json.Unmarshal([]byte(job.PayloadJSON), &journal))
	if job.Status != "cancelled" || job.ErrorCode != "" || journal.CurrentBatch != nil ||
		len(journal.BatchReceipts) != 1 || journal.BatchReceipts[0].Result.Outcome != "absent" {
		t.Fatalf("revoked batch did not settle: %+v", job)
	}
	var state string
	var attempts int
	require(t, h.raw.QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') FROM messages WHERE entry_id=?`, traceID).Scan(&state))
	require(t, h.raw.QueryRowContext(ctx, `SELECT count(*) FROM ops_records WHERE kind='tool_graph_job'`).Scan(&attempts))
	if state != native.ToolGraphStatePending || attempts != 0 || len(h.model.requests) != 0 {
		t.Fatalf("unissued batch touched native state: trace=%s attempts=%d model requests=%d", state, attempts, len(h.model.requests))
	}
	saved, err := h.store.GetInboxItem(ctx, item.ID)
	require(t, err)
	docID, err := h.store.CaptureDocumentID(ctx, item.ID)
	require(t, err)
	doc, err := h.engine.GetItem(ctx, engine.Scope{DatasetID: project}, docID)
	require(t, err)
	catalog, err := h.store.ListCatalogDocs(ctx, project, "knowledge", 10)
	require(t, err)
	if saved.Status != "succeeded" || doc.Content != body || !slices.ContainsFunc(catalog, func(doc domain.CatalogDoc) bool {
		return doc.DocID == docID
	}) {
		t.Fatalf("legacy document delivery: status=%s content=%q catalog=%+v", saved.Status, doc.Content, catalog)
	}
	cleanup, err := h.store.ToolGraphCleanupPending(ctx, project)
	require(t, err)
	if cleanup {
		t.Fatal("cancelled batch still blocks ordinary extraction")
	}
}
