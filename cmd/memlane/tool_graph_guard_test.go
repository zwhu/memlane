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
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/kit/agents"
)

type toolGraphGuardCompleter struct {
	requests [][]byte
	fail     bool
}

func (*toolGraphGuardCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c *toolGraphGuardCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	body, err := json.Marshal(req.Messages)
	if err != nil {
		return native.CompletionResponse{}, err
	}
	c.requests = append(c.requests, body)
	res := native.CompletionResponse{ModelDigest: req.ExpectedModelDigest}
	switch req.SchemaName {
	case "CodingDistillAndGraph":
		if c.fail {
			return res, errors.New("test completion failed")
		}
		_, ids, _ := strings.Cut(req.Messages[1].Content, "\nCLAIMED ENTRY IDS\n")
		if !json.Valid([]byte(ids)) {
			return res, errors.New("missing claimed entry IDs")
		}
		res.Content = fmt.Sprintf(`{"lessons":[{"title":"Storage","statement":"Use SQLite WAL for durable writes.","why_learned":"Verified in the session","lesson_type":"convention","state_key":"","source_entry_ids":%s}],"entities":[],"edges":[]}`, ids)
	case "ConflictReview":
		res.Content = `{"reviewed_entity_ids":[],"supersessions":[]}`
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

func newToolGraphGuardHarness(t *testing.T) toolGraphGuardHarness {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	model := &toolGraphGuardCompleter{}
	dbPath := filepath.Join(dir, "memory.sqlite3")
	eng, err := native.Open(ctx, native.Config{DBPath: dbPath, Completer: model})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })
	raw, err := sql.Open("sqlite", dbPath)
	require(t, err)
	t.Cleanup(func() { require(t, raw.Close()) })
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: toolGraphTestAgent, Name: toolGraphTestAgent, Kind: "pi"}))
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "guard-model", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "guard-test",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Models: eng, Projector: eng, SessionExtractFallback: time.Hour,
		ManagementToken: nativeTestManagement, AgentTokens: map[string]string{toolGraphTestAgent: toolGraphTestToken},
	})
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
	kind := "capture_qa"
	content := fmt.Sprintf(`{"question":%q,"answer":"Use SQLite WAL for durable writes."}`, marker)
	if trace {
		kind = "capture_trace"
		content = fmt.Sprintf(`{"origin_function":"Read","method_params":{"path":%q}}`, marker+".go")
	}
	out := h.agentRequest(t, "/ingest", fmt.Sprintf(`{"project_id":%q,"session_id":%q,"message_id":%q,"kind":%q,"content":%s}`, project, session, marker, kind, content))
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
	require(t, h.raw.QueryRowContext(t.Context(), `SELECT payload_json FROM raw_entries WHERE id=? AND kind='trace'`, receipt.EntryID).Scan(&payload))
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
	snapshot, err := h.engine.SnapshotCatalog(t.Context(), []engine.CatalogDatasetTarget{{DatasetID: project}}, engine.CatalogSnapshotOptions{})
	require(t, err)
	if len(snapshot.Datasets) != 1 || !slices.ContainsFunc(snapshot.Datasets[0].Docs, func(doc engine.CatalogSnapshotDoc) bool {
		return doc.Kind == "knowledge" && doc.SessionID == session
	}) {
		t.Errorf("distilled knowledge document missing for %s: %+v", session, snapshot)
	}
	h.model.requests = nil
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
	newA := h.capture(t, a, "sa", "TRACE_A_AFTER", true)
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
