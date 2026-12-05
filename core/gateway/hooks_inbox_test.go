package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

func agentRequest(t *testing.T, s *Server, path, body string, want int) map[string]any {
	t.Helper()
	return decodeResponse[map[string]any](t, request(t, s, "POST", path, body, map[string]string{"X-Api-Key": testAgent}, want))
}

func TestGatewayAuthentication(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["unregistered"] = "ghost-key"
		cfg.AgentTokens["archived"] = "archived-key"
		cfg.AgentTokens["retired"] = "retired-key"
	})
	ctx := context.Background()
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "archived", Name: "archived", Archived: true}))
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "retired", Name: "retired", RetiredAt: " 2026-01-01 "}))
	for _, path := range []string{"/ingest", "/recall"} {
		for _, tc := range []struct {
			key, code string
			status    int
		}{
			{"", "unauthorized", 401}, {"bad", "agent_not_registered", 403}, {"ghost-key", "agent_not_registered", 403},
			{"archived-key", "agent_retired", 403}, {"retired-key", "agent_retired", 403},
		} {
			requireCode(t, request(t, s, "POST", path, `{}`, map[string]string{"X-Api-Key": tc.key}, tc.status), tc.code)
		}
	}
	requireCode(t, request(t, s, "GET", "/v1/health", "", map[string]string{"Origin": "null", "Authorization": "Bearer " + testManagement}, 403), "browser_origin_rejected")
	requireCode(t, request(t, s, "GET", "/api/health", "", map[string]string{"X-Api-Key": testAgent}, 403), "management_required")
	requireCode(t, request(t, s, "GET", "/api/health", "", map[string]string{"Authorization": "Bearer wrong"}, 401), "unauthorized")
	request(t, s, "GET", "/api/health", "", map[string]string{"X-Memlane-Management": testManagement}, 200)

	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	control := filepath.Join(dir, "control")
	must(t, os.WriteFile(key, []byte("private-agent\n"), 0o600))
	must(t, os.Symlink(key, control))
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "file-agent", Name: "file-agent", KeyFile: control}))
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer private-agent"}, 403), "agent_not_registered")
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "file-agent", Name: "file-agent", ControlTokenFile: key}))
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer private-agent"}, 400), "invalid_recall")
	must(t, os.Chmod(key, 0o644))
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer private-agent"}, 403), "agent_not_registered")
	must(t, os.Chmod(key, 0o600))
	must(t, os.WriteFile(key, []byte("rotated-agent\n"), 0o600))
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer private-agent"}, 403), "agent_not_registered")
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer rotated-agent"}, 400), "invalid_recall")
	manage(t, s, "POST", "/api/agents/file-agent/retire", "", 200)
	requireCode(t, request(t, s, "POST", "/recall", `{}`, map[string]string{"Authorization": "Bearer rotated-agent"}, 403), "agent_retired")
}

func TestCapturePauseAndIdempotency(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":false}`, 200)
	body := `{"project_id":"p","session_id":"session","message_id":"msg","content":{"question":"q","answer":"a"}}`
	paused := agentRequest(t, s, "/ingest", body, 403)
	if paused["error"] != "capture_paused" || paused["capture_scope"] != "project" || paused["project_auto_capture"] != false {
		t.Fatal(paused)
	}
	agentRequest(t, s, "/recall", `{"project_id":"p","query":"q"}`, 200)
	manual := strings.Replace(body, `"project_id"`, `"mode":"manual","project_id"`, 1)
	accepted := agentRequest(t, s, "/ingest", manual, 202)
	if accepted["status"] != "pending" || accepted["deduplicated"] != false {
		t.Fatal(accepted)
	}
	dupe := agentRequest(t, s, "/ingest", manual, 200)
	if dupe["deduplicated"] != true || dupe["inbox_id"] != accepted["inbox_id"] {
		t.Fatal(dupe)
	}
	canonical := strings.Replace(manual, `"question":"q","answer":"a"`, `"answer":"a","question":"q"`, 1)
	agentRequest(t, s, "/ingest", canonical, 200)
	conflict := agentRequest(t, s, "/ingest", strings.Replace(manual, `"answer":"a"`, `"answer":"changed"`, 1), 409)
	if conflict["error"] != "capture_conflict" {
		t.Fatal(conflict)
	}
	request(t, s, "POST", "/ingest", `{"session_id":"session","message_id":"another","content":{"question":"q","answer":"a"}}`,
		map[string]string{"Authorization": "Bearer " + testAgent, "X-Memlane-Capture-Mode": "MANUAL"}, 202)
	if n := countRows(t, store, "capture_messages"); n != 2 {
		t.Fatalf("inbox rows = %d", n)
	}
	manage(t, s, "PUT", "/api/projects/p/acl", `{"agent_id":"agent","access":"read"}`, 200)
	if denied := agentRequest(t, s, "/ingest", manual, 403); denied["error"] != "dataset_write_denied" {
		t.Fatal(denied)
	}
}

func TestIngestRejectsProtectedProjects(t *testing.T) {
	s, store, _ := testServer(t, nil)
	for _, tc := range []struct {
		id   string
		body string
	}{
		{"protected-by-name", `{"id":"protected-by-name","name":"ml-user-profiles","dataset_name":"Profiles","dataset_id":"profiles-1"}`},
		{"protected-by-dataset", `{"id":"protected-by-dataset","name":"Profiles","dataset_name":"ml-user-profiles","dataset_id":"profiles-2"}`},
	} {
		manage(t, s, "POST", "/api/projects", tc.body, 201)
		requireCode(t, manage(t, s, "PUT", "/api/projects/"+tc.id+"/acl/agent",
			`{"access":"maintain","capture":true}`, http.StatusForbidden), "project_protected")
		insertTamperedProtectedProjectACL(t, store, tc.id)
		for _, mode := range []string{"automatic", "manual"} {
			body := fmt.Sprintf(`{"project_id":%q,"mode":%q,"content":"profile"}`, tc.id, mode)
			if got := agentRequest(t, s, "/ingest", body, 403); got["error"] != "project_protected" {
				t.Fatal(got)
			}
		}
		manage(t, s, "DELETE", "/api/projects/"+tc.id, "", 403)
	}
	if countRows(t, store, "capture_messages") != 0 || countRows(t, store, "capture_messages") != 0 {
		t.Fatal("protected ingest persisted capture data")
	}
}

func insertTamperedProtectedProjectACL(t *testing.T, store *domain.Store, projectID string) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `INSERT OR REPLACE INTO registry(record_kind,target_kind,target_id,agent_id,access,capture)
		VALUES('acl','project',?,'agent','maintain',1)`, projectID)
	must(t, err)
	acl, err := store.EvaluateProjectACL(t.Context(), projectID, "agent")
	must(t, err)
	if acl.Access != domain.AccessNone || acl.Capture || acl.AutoProcess || acl.CanCapture || acl.CanAutoProcess ||
		acl.CaptureScope != "default" || acl.Permissions == nil || len(acl.Permissions) != 0 {
		t.Fatalf("tampered protected project ACL = %+v", acl)
	}
}

func TestRecallScopesAndMetrics(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	must(t, store.UpsertProject(ctx, domain.Project{ID: "private", Name: "Private", DatasetID: "private-ds"}))
	fake.hits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "a"}, {DatasetID: "ds", DocumentID: "a"},
		{DatasetID: "common", DocumentID: "c"}, {DatasetID: "private-ds", DocumentID: "leak"}}
	manage(t, s, "PUT", "/v1/projects/p/overrides", `{"agent_id":"agent","access":"read"}`, 200)
	agentRequest(t, s, "/recall", `{"query":"q","dataset_ids":["ds","private-ds"]}`, 403)
	if len(fake.search) != 0 {
		t.Fatal("search reached the engine with a denied scope")
	}
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)
	out := agentRequest(t, s, "/recall", `{"query":"q","project_id":"p","channel":"explicit"}`, 200)
	if out["common_included"] != true || len(out["hits"].([]any)) != 2 || out["event_id"] == "" {
		t.Fatal(out)
	}
	for _, body := range []string{
		`{"query":"q","project_id":"p","kind":"CoDe"}`,
		`{"query":"q","project_id":"p","scope":"code"}`,
		`{"query":"q","project_id":"p","mode":"code"}`,
	} {
		agentRequest(t, s, "/recall", body, 400)
	}
	if fake.remaining < 14*time.Second || fake.remaining > 15*time.Second {
		t.Fatalf("search deadline = %s", fake.remaining)
	}
	count, err := store.GetRecallDocCount(ctx, "ds", "a")
	must(t, err)
	if count.TotalHits != 1 || count.ExplicitHits != 1 {
		t.Fatal(count)
	}
	if countRows(t, store, "recall_events") != 1 || countRows(t, store, "recall_hits") != 2 {
		t.Fatal("recall events and hits diverged")
	}
	stats, err := store.GetRecallQueryStats(ctx)
	must(t, err)
	if len(stats) != 1 || stats[0].TotalHits != 2 {
		t.Fatal(stats)
	}
}

func TestCaptureQAContextDate(t *testing.T) {
	s, _, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	for _, tc := range []struct {
		name, content, sourceDate, want string
	}{
		{"context object", `{"context":{"date":"2026-01-15"},"prompt_time":"2026-03-10T12:00:00Z","time":"2026-04-05T12:00:00Z"}`, "", "2026-01-15"},
		{"encoded context", `{"context":"{\"date\":\"2026-02-20\"}"}`, "", "2026-02-20"},
		{"prompt time", `{"context":{"date":"invalid"},"prompt_time":"2026-03-10T12:00:00Z","time":"2026-04-05T12:00:00Z"}`, " ", domain.LocalCalendarDate("2026-03-10T12:00:00Z", time.Local)},
		{"time", `{"time":"2026-04-05T12:00:00Z"}`, "", domain.LocalCalendarDate("2026-04-05T12:00:00Z", time.Local)},
		{"explicit source date", `{"context":{"date":"2026-01-15"}}`, "2026-05-01", "2026-05-01"},
		{"missing dates", `{"question":"q","answer":"a"}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now().Format(time.DateOnly)
			body := fmt.Sprintf(`{"project_id":"p","content":%s,"source_meta":{"context_date":%q}}`, tc.content, tc.sourceDate)
			agentRequest(t, s, "/ingest", body, http.StatusAccepted)
			after := time.Now().Format(time.DateOnly)
			worked, err := s.Inbox().ProcessOnce(context.Background())
			must(t, err)
			if !worked {
				t.Fatal("no pending capture claimed")
			}
			got := fake.ingest[len(fake.ingest)-1].SourceMeta.ContextDate
			if tc.want == "" {
				if got != before && got != after {
					t.Fatalf("context date = %q, want today's local date (%q or %q)", got, before, after)
				}
			} else if got != tc.want {
				t.Fatalf("context date = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProjectReconciliationChecksLegacyUnknownWithoutReplayingIt(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
		(id,kind,project_id,dataset_id,session_id,message_id,created_at,updated_at,status,archive_state,payload_json,extract_result_unknown,extract_batch_id,
		 extract_attempt_id,extract_attempts,extract_target,extract_work_phase)
		VALUES('legacy','capture_qa','p','ds','s','legacy','2026-11-29','2026-11-29','succeeded','available','{"content":{"question":"q","answer":"a"}}',1,'old-batch','old-attempt',1,'session','engine_started'),
		      ('next','capture_qa','p','ds','s','next','2026-11-30','2026-11-30','succeeded','available','{"content":{"question":"q","answer":"a"}}',0,'new-batch','',0,'session','queued')`)
	must(t, err)
	if _, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unchecked legacy extraction should hold the next batch, got %v", err)
	}
	manage(t, s, http.MethodPost, "/api/projects/p/reconcile-extractions", "", http.StatusOK)
	var checked, attempt string
	var unknown, attempts int
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_checked_at,extract_result_unknown,extract_attempt_id,extract_attempts
		FROM capture_messages WHERE id='legacy'`).Scan(&checked, &unknown, &attempt, &attempts))
	if checked == "" || unknown != 1 || attempt != "old-attempt" || attempts != 1 {
		t.Fatalf("legacy row changed outside check marker: checked=%q unknown=%d attempt=%q attempts=%d", checked, unknown, attempt, attempts)
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.ExtractionUnconfirmed != 1 || summary.ExtractionChecked != 1 || summary.ExtractionCheckedArchived != 1 {
		t.Fatalf("checked unknown was not visible after refresh: %+v", summary)
	}
	job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	if job.ID != "new-batch" {
		t.Fatalf("claimed %q, want the new batch", job.ID)
	}
}

func TestInboxFailureAndRetry(t *testing.T) {
	s, store, fake := testServer(t, func(c *Config) { c.OutputLanguage = "fr" })
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	fake.extractErr = errors.New("extract rejected Authorization: Bearer confidential-secret")
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s","message_id":"m","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	id := out["inbox_id"].(string)
	ctx := context.Background()
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("no pending item claimed")
	}
	failed, err := store.GetInboxItem(ctx, id)
	must(t, err)
	if failed.Status != "failed" || failed.Attempts != 1 || strings.Contains(failed.LastError, "confidential-secret") ||
		!strings.Contains(failed.LastError, "REDACTED") {
		t.Fatal(failed)
	}
	receipt, err := store.GetCaptureReceipt(ctx, out["capture_key"].(string))
	must(t, err)
	if receipt.Status != "saved" || receipt.EntryID == "" {
		t.Fatal(receipt)
	}
	if fmt.Sprint(fake.calls) != "[ingest extract]" {
		t.Fatal(fake.calls)
	}
	wantDigest, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if d := fake.extract[0]; d.OutputLanguage != "fr" || d.ExpectedModelDigest != wantDigest || d.ExpectedModelDigest == "live-digest" || len(d.SessionIDs) != 1 {
		t.Fatal(d)
	}
	fake.extractErr = nil
	if got := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", 200)); got["retried_count"] != float64(1) {
		t.Fatal(got)
	}
	s.Inbox().Start(ctx)
	stop, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stop))
	item, err := store.GetInboxItem(ctx, id)
	must(t, err)
	if item.Status != "succeeded" || item.Attempts != 2 || item.LastError != "" {
		t.Fatal(item)
	}
	after, err := store.GetCaptureReceipt(ctx, receipt.CaptureKey)
	must(t, err)
	if after.EntryID != receipt.EntryID || after.Status != "saved" {
		t.Fatalf("retry changed saved receipt: %+v", after)
	}
}

func TestRetryFailedProjectScope(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	for _, project := range []domain.Project{
		{ID: "p", DatasetID: "ds"}, {ID: "q", Name: "Q", DatasetID: "q"}, {ID: "r", Name: "R", DatasetID: "r"},
	} {
		if project.ID != "p" {
			must(t, store.UpsertProject(ctx, project))
		}
		item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ID: project.ID, ProjectID: project.ID,
			DatasetID: project.DatasetID, AgentID: "agent", SessionID: "s", MessageID: "m", Kind: "document", PayloadJSON: "{}"})
		must(t, err)
		_, err = store.ClaimNextInboxItem(ctx)
		must(t, err)
		must(t, store.MarkInboxFailed(ctx, item.ID, "test failure"))
	}
	for _, tc := range []struct {
		project string
		want    []string
	}{{"p", []string{"p"}}, {"", []string{"q", "r"}}} {
		got, err := s.Inbox().RetryFailed(ctx, tc.project)
		must(t, err)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("RetryFailed(%q) = %v, want %v", tc.project, got, tc.want)
		}
	}
	summary, err := s.Inbox().Summary(ctx, "")
	must(t, err)
	if summary.Pending != 3 || summary.Failed != 0 {
		t.Fatal(summary)
	}
}

func TestInboxBoundedWorkersAndDuplicateRequests(t *testing.T) {
	s, store, _ := testServer(t, func(c *Config) { c.InboxWorkers = 3 })
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	var group sync.WaitGroup
	ctx := context.Background()
	s.Inbox().Start(ctx)
	for range 12 {
		group.Go(func() {
			req := newCaptureTestRequest()
			recorder := httptest.NewRecorder()
			s.Handler().ServeHTTP(recorder, req)
			result := recorder.Code
			if result != 200 && result != 202 {
				t.Errorf("concurrent ingest status = %d", result)
			}
		})
	}
	group.Wait()
	stop, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stop))
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Succeeded != 1 || summary.Pending != 0 || summary.Processing != 0 || summary.Running || countRows(t, store, "messages") != 1 {
		t.Fatal(summary)
	}
}

func newCaptureTestRequest() *http.Request {
	req := httptest.NewRequest("POST", "/ingest", strings.NewReader(`{"project_id":"p","session_id":"s","message_id":"m","content":{"question":"q","answer":"a"}}`))
	req.Header.Set("X-Api-Key", testAgent)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestInboxWorkerUsesOwnerScopeDespiteAgentPrincipalID(t *testing.T) {
	s, store, eng := testServer(t, nil)
	ctx := context.Background()
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	agent.PrincipalID = "11111111-1111-4111-8111-111111111111"
	must(t, store.UpsertAgent(ctx, agent))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, newCaptureTestRequest())
	if recorder.Code != 202 {
		t.Fatalf("ingest status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected inbox worker to process queued item")
	}
	if len(eng.ingest) != 1 || len(eng.extract) != 1 {
		t.Fatalf("expected 1 ingest + 1 extract call, got %d / %d", len(eng.ingest), len(eng.extract))
	}
	if eng.ingest[0].Scope.UserID != "" || eng.extract[0].Scope.UserID != "" {
		t.Fatalf("expected empty owner scope UserID for engine writes, got ingest=%q extract=%q",
			eng.ingest[0].Scope.UserID, eng.extract[0].Scope.UserID)
	}
	if eng.ingest[0].Scope.DatasetID != "ds" || eng.extract[0].Scope.DatasetID != "ds" {
		t.Fatalf("unexpected dataset scope: ingest=%q extract=%q",
			eng.ingest[0].Scope.DatasetID, eng.extract[0].Scope.DatasetID)
	}
}

func TestIngestPersistsSessionRelations(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Top-level parent_session_id and subagent_role.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"child-top","parent_session_id":"parent-1","subagent_role":"research",
		"message_id":"m1","kind":"capture_trace","content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)

	// 2. Subsequent event without subagent_role preserves the stored role.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"child-top","parent_session_id":"parent-1",
		"message_id":"m2","kind":"capture_trace","content":{"origin_function":"Bash","method_params":{"command":"go test"}}
	}`, http.StatusAccepted)

	// 3. Fallback to source_meta.external_metadata.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"child-ext","message_id":"m3","kind":"capture_trace",
		"content":{"origin_function":"Bash"},
		"source_meta":{"external_metadata":{"parent_session_id":"parent-2","subagent_role":"worker"}}
	}`, http.StatusAccepted)

	// 4. Self-parent (even with subagent_role) is ignored cleanly without failing /ingest or leaking role.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"self-loop","parent_session_id":"self-loop","subagent_role":"bogus",
		"message_id":"m4","kind":"capture_trace","content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)

	rels, err := store.ListSessionRelations(ctx, "ds")
	must(t, err)
	if len(rels) != 2 {
		t.Fatalf("session relations = %+v, want 2", rels)
	}
	byID := map[string]domain.SessionRelation{}
	for _, r := range rels {
		byID[r.SessionID] = r
	}
	if r := byID["child-top"]; r.ParentSessionID != "parent-1" || r.SubagentRole != "research" {
		t.Fatalf("child-top relation = %+v", r)
	}
	if r := byID["child-ext"]; r.ParentSessionID != "parent-2" || r.SubagentRole != "worker" {
		t.Fatalf("child-ext relation = %+v", r)
	}
	if _, leaked := byID["self-loop"]; leaked {
		t.Fatalf("self-parent leaked into session_relations: %+v", byID["self-loop"])
	}
}

func TestInboxSkipsDefaultExtractForCaptureTrace(t *testing.T) {
	s, store, fake := testServer(t, func(c *Config) {
		c.Engine = &previewCapableFakeEngine{fakeEngine: c.Engine.(*fakeEngine)}
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. Default capture_trace ingests + marks receipt saved + syncs catalog, WITHOUT calling Extract.
	traceResp := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s1","message_id":"trace-1","kind":"capture_trace",
		"content":{"origin_function":"Bash","method_params":{"command":"go test"}}
	}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected trace item to be processed")
	}
	if fmt.Sprint(fake.calls) != "[ingest sync]" || len(fake.extract) != 0 {
		t.Fatalf("default capture_trace should skip Extract: calls=%v extract=%+v", fake.calls, fake.extract)
	}
	receipt, err := store.GetCaptureReceipt(ctx, traceResp["capture_key"].(string))
	must(t, err)
	if receipt.Status != "saved" || receipt.EntryID == "" {
		t.Fatalf("trace receipt not saved: %+v", receipt)
	}
	item, err := store.GetInboxItem(ctx, traceResp["inbox_id"].(string))
	must(t, err)
	if item.Status != "succeeded" {
		t.Fatalf("trace inbox item = %+v", item)
	}

	// 2. A host request cannot invoke standalone graph persistence.
	fake.calls = nil
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s1","message_id":"trace-tg","kind":"capture_trace",
		"extract_mode":"tool_graph","content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || fmt.Sprint(fake.calls) != "[ingest sync]" || len(fake.extract) != 0 {
		t.Fatalf("host trace escaped typed remember: calls=%v extract=%+v", fake.calls, fake.extract)
	}

	// 3. capture_qa and document still trigger Extract.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"capture_qa", `{"project_id":"p","session_id":"s1","message_id":"qa-1","kind":"capture_qa","content":{"question":"q","answer":"a"}}`},
		{"document", `{"project_id":"p","session_id":"s1","message_id":"doc-1","kind":"document","content":"hello doc"}`},
	} {
		fake.calls = nil
		beforeExtract := len(fake.extract)
		agentRequest(t, s, "/ingest", tc.body, http.StatusAccepted)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked || fmt.Sprint(fake.calls) != "[ingest extract sync]" || len(fake.extract) != beforeExtract+1 {
			t.Fatalf("%s should trigger Extract: calls=%v extracts=%d", tc.name, fake.calls, len(fake.extract)-beforeExtract)
		}
	}
}

type mintingIngestEngine struct {
	*fakeEngine
	mu          sync.Mutex
	ingestCalls int
}

func (m *mintingIngestEngine) Ingest(_ context.Context, in engine.IngestRequest) (engine.IngestResult, error) {
	m.mu.Lock()
	m.ingestCalls++
	seq := m.ingestCalls
	m.mu.Unlock()
	m.fakeEngine.mu.Lock()
	defer m.fakeEngine.mu.Unlock()
	m.fakeEngine.calls = append(m.fakeEngine.calls, "ingest")
	m.fakeEngine.ingest = append(m.fakeEngine.ingest, in)
	if m.fakeEngine.ingestErr != nil {
		return engine.IngestResult{}, m.fakeEngine.ingestErr
	}
	entryID := fmt.Sprintf("minted-entry-%d", seq)
	docID := ""
	if in.Kind == engine.IngestKindDocument {
		docID = entryID
	}
	return engine.IngestResult{OK: true, EntryID: entryID, DocumentID: docID}, nil
}

func TestInboxRetrySavedCaptureTraceSkipsIngestAndExtract(t *testing.T) {
	var eng *mintingIngestEngine
	s, store, fake := testServer(t, func(cfg *Config) {
		eng = &mintingIngestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	out := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-trace","message_id":"m-trace",
		"kind":"capture_trace","content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)
	inboxID := out["inbox_id"].(string)

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || eng.ingestCalls != 1 || len(fake.extract) != 0 {
		t.Fatalf("attempt 1 trace: worked=%v ingest=%d extract=%d", worked, eng.ingestCalls, len(fake.extract))
	}
	item, err := store.GetInboxItem(ctx, inboxID)
	must(t, err)
	if item.Status != "succeeded" {
		t.Fatalf("trace delivery: %+v", item)
	}
	retried, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	if len(retried) != 0 || eng.ingestCalls != 1 || len(fake.extract) != 0 {
		t.Fatalf("saved trace was retried: tasks=%v ingest=%d extract=%d", retried, eng.ingestCalls, len(fake.extract))
	}
}

func TestDescribeInboxFailureExtractTimeout(t *testing.T) {
	for _, raw := range []string{
		"extract inbox: extract_timeout: engine request timed out",
		"extract_timeout: engine request timed out",
		"extract inbox: context deadline exceeded",
	} {
		code, summary, nextAction := describeInboxFailure(raw)
		if code != "extract_timeout" || strings.Contains(summary, "暂时无法连接") ||
			!strings.Contains(summary, "超时") || !strings.Contains(nextAction, "一键重试") {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want extract_timeout", raw, code, summary, nextAction)
		}
	}
	for _, raw := range []string{
		"engine_timeout: engine request timed out",
		"engine request timed out",
		"context deadline exceeded",
	} {
		code, summary, nextAction := describeInboxFailure(raw)
		if code != "engine_timeout" || summary != "提炼服务连接超时" || nextAction == "" {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want engine_timeout", raw, code, summary, nextAction)
		}
	}
	code, summary, _ := describeInboxFailure("dial tcp: connection refused")
	if code != "engine_unavailable" || summary != "提炼服务暂时无法连接" {
		t.Errorf("connection refused = (%q, %q), want engine_unavailable", code, summary)
	}
}

func TestInboxDeliveryTimeoutReportsArchiveEvidence(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	fake.ingestErr = errors.New("engine_timeout: engine request timed out")
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s","message_id":"m","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("no pending capture claimed")
	}

	code, summary, _ := describeInboxFailure("ingest inbox: engine_timeout: engine request timed out")
	if code != "engine_timeout" || summary != "采集投递超时，尚未收到引擎保存回执" {
		t.Fatalf("delivery timeout = (%q, %q)", code, summary)
	}
	stats, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if len(stats.RecentFailures) != 1 {
		t.Fatalf("recent failures = %+v, want one", stats.RecentFailures)
	}
	failure := stats.RecentFailures[0]
	if failure.ID != out["inbox_id"] || failure.ErrorCode != code || failure.Summary != summary+"。原文已保存在本机" ||
		!strings.Contains(failure.LastError, "engine_timeout") {
		t.Fatalf("archived delivery failure = %+v", failure)
	}

	_, err = store.DB().ExecContext(ctx, "UPDATE conversation SET archive_state='legacy_missing' WHERE id=?", failure.ID)
	must(t, err)
	stats, err = s.Inbox().Summary(ctx, "p")
	must(t, err)
	if len(stats.RecentFailures) != 1 || stats.RecentFailures[0].Summary != summary {
		t.Fatalf("delivery failure without archive evidence = %+v", stats.RecentFailures)
	}
}

func TestMissingCodexModelOffersManualChange(t *testing.T) {
	ctx := t.Context()
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	before, err := store.GetGenerationState(ctx)
	must(t, err)
	fake.extractErr = errors.New("codex_model_unavailable")
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s","message_id":"m","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	stats, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	after, err := store.GetGenerationState(ctx)
	must(t, err)
	if stats.Failed != 1 || len(stats.RecentFailures) != 1 || stats.RecentFailures[0].ErrorCode != "codex_model_unavailable" ||
		!strings.Contains(stats.RecentFailures[0].Summary, "原文已保存在本机") ||
		before.ActiveProfileID != after.ActiveProfileID || before.ActiveRevision != after.ActiveRevision {
		t.Fatalf("unexpected failure or active model change: %+v, before=%+v after=%+v", stats.RecentFailures, before, after)
	}

	for _, raw := range []string{
		"codex_model_unavailable",
		"extract inbox: codex_model_unavailable",
		"extract inbox: HTTP 502: codex_model_unavailable: bridge_request_id=0123abcd1234abcd0123abcd1234abcd",
	} {
		code, summary, action := describeInboxFailure(raw)
		if code != "codex_model_unavailable" || !strings.Contains(summary, "找不到") ||
			!strings.Contains(action, "记忆提炼") || !strings.Contains(action, "一键重试") {
			t.Errorf("missing model %q: %q / %q / %q", raw, code, summary, action)
		}
	}
	for _, raw := range []string{"codex_process_unavailable", "dial tcp: connection refused", "codex_model_unavailable_detail"} {
		if code, _, _ := describeInboxFailure(raw); code == "codex_model_unavailable" {
			t.Errorf("unrelated failure %q offered a model change", raw)
		}
	}
}

func TestDescribeInboxFailureEngineInternalError(t *testing.T) {
	cases := []struct {
		raw         string
		wantCode    string
		wantSummary string
	}{
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (fd_limit_exceeded)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（文件句柄不足）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (graph_wal_corrupted)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（图谱存储日志损坏）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (graph_db_size_limit)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（图谱缓存空间达到上限）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (vector_store_error)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（本地存储异常）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (database_locked)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（本地存储被占用）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (disk_full)",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错（磁盘空间不足）",
		},
		{
			raw:         "extract inbox: HTTP 500: engine_internal_error: engine runner internal error",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错",
		},
		{
			// Previously persisted HTTP 500 rows with old "unavailable" code must still avoid misreporting disconnect.
			raw:         "extract inbox: HTTP 500: unavailable: engine runner rejected the request",
			wantCode:    "engine_internal_error",
			wantSummary: "记忆提炼内部出错",
		},
		{
			raw:         "extract inbox: HTTP 503: official_extract_failed: engine runner rejected the request",
			wantCode:    "official_extract_failed",
			wantSummary: "记忆提炼失败，原因未记录",
		},
		{
			raw:         "extract inbox: HTTP 502: unavailable: engine runner rejected the request",
			wantCode:    "engine_unavailable",
			wantSummary: "提炼服务暂时无法连接",
		},
		{
			raw:         "extract inbox: HTTP 503: unavailable: engine runner rejected the request",
			wantCode:    "engine_unavailable",
			wantSummary: "提炼服务暂时无法连接",
		},
	}
	for _, tc := range cases {
		code, summary, nextAction := describeInboxFailure(tc.raw)
		if code != tc.wantCode || summary != tc.wantSummary || nextAction == "" {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want (%q, %q, non-empty)",
				tc.raw, code, summary, nextAction, tc.wantCode, tc.wantSummary)
		}
		if tc.wantCode == "engine_internal_error" && strings.Contains(summary, "暂时无法连接") {
			t.Errorf("engine internal error %q misreported as unavailable: %q", tc.raw, summary)
		}
	}
}

type hybridRecallTestEngine struct {
	*fakeEngine
	mu           sync.Mutex
	graphContext *engine.GraphSearchContext
	history      engine.SessionHistoryResult
	historyErr   error
	extractHook  func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
}

func (h *hybridRecallTestEngine) Search(ctx context.Context, in engine.SearchRequest) (engine.SearchResult, error) {
	res, err := h.fakeEngine.Search(ctx, in)
	if err != nil {
		return res, err
	}
	h.mu.Lock()
	res.GraphContext = h.graphContext
	h.mu.Unlock()
	return res, nil
}

func (h *hybridRecallTestEngine) Extract(ctx context.Context, in engine.ExtractRequest) (engine.ExtractResult, error) {
	h.mu.Lock()
	hook := h.extractHook
	h.mu.Unlock()
	var result engine.ExtractResult
	var err error
	if hook != nil {
		result, err = hook(ctx, in)
	} else {
		result, err = h.fakeEngine.Extract(ctx, in)
	}
	if result.OK && result.CoveredEntryIDs == nil {
		result.CoveredEntryIDs = in.ExpectedEntryIDs
	}
	return result, err
}

func (h *hybridRecallTestEngine) HydrateSessionsFromCache(_ context.Context, _ []engine.SessionRef) (map[engine.SessionRef]engine.SessionCacheInfo, error) {
	return map[engine.SessionRef]engine.SessionCacheInfo{}, nil
}

func (h *hybridRecallTestEngine) ReadSessionHistory(_ context.Context, _ engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.history, h.historyErr
}

func TestRecallHybridFormattingDenoisingAndACL(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, fake := testServer(t, func(cfg *Config) {
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})
	ctx := context.Background()
	must(t, store.UpsertProject(ctx, domain.Project{ID: "secret", Name: "Secret", DatasetID: "secret-ds"}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "sess-1", UserID: "u-1", SortTSDescKey: -10, IsTopLevel: true,
	}))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	// Invalid mode / purpose rejected with 400 before hitting engine.
	requireCode(t, request(t, s, "POST", "/recall", `{"project_id":"p","query":"q","mode":"bogus"}`,
		map[string]string{"X-Api-Key": testAgent}, 400), "invalid_recall")
	requireCode(t, request(t, s, "POST", "/recall", `{"project_id":"p","query":"q","purpose":"unknown"}`,
		map[string]string{"X-Api-Key": testAgent}, 400), "invalid_recall")
	if len(fake.search) != 0 {
		t.Fatalf("invalid recall reached engine: %+v", fake.search)
	}

	fake.hits = []engine.SearchHit{
		{DatasetID: "secret-ds", DocumentID: "leak-doc", Title: "Secret", Snippet: "classified"},
		{DatasetID: "ds", DocumentID: "self-1", Title: "Current transcript", Snippet: "Session ID: sess-1\nUser: current question"},
		{DatasetID: "ds", DocumentID: "self-2", Title: "Current learning", Snippet: "# Session learning 2026-11-26 (session sess-1)\nEchoed learning"},
		{DatasetID: "ds", DocumentID: "prefix-ok", Title: "Other session", Snippet: "Session ID: sess-10\nUser: keep prefix neighbor", Metadata: map[string]any{"kind": "raw_doc"}},
		{DatasetID: "ds", DocumentID: "distilled-1", Title: "WAL rule", Snippet: "Always set PRAGMA journal_size_limit on SQLite WAL.", Metadata: map[string]any{"lesson_type": "convention"}},
		{DatasetID: "common", DocumentID: "common-1", Title: "General Go tip", Snippet: "Prefer concise error messages."},
	}
	eng.graphContext = &engine.GraphSearchContext{
		Entities: []engine.GraphSearchEntity{
			{
				DatasetID: "secret-ds",
				Name:      "SecretEntity",
				Type:      "Service",
				Edges:     []engine.GraphSearchEdge{{Text: "SecretEntity stores private keys."}},
				Conflicts: []string{"Secret conflict must not leak"},
			},
			{
				DatasetID: "ds",
				Name:      "OnlyNoiseEntity",
				Type:      "Concept",
				Edges: []engine.GraphSearchEdge{
					{Text: "OnlyNoiseEntity is a concept."},
					{Text: "OnlyNoiseEntity belongs to set session_learnings."},
				},
			},
			{
				DatasetID: "ds",
				Name:      "Gateway",
				Type:      "Component",
				Edges: []engine.GraphSearchEdge{
					{Text: "Gateway is a web service."},
					{Text: "Gateway belongs to set core"},
					{Text: "Gateway enforces project ACL before search.", Authoritative: true},
					{Text: "Gateway used legacy sync ingest.", Superseded: true},
				},
				Conflicts: []string{"Ingest switched from sync to async inbox."},
			},
		},
		Facts: []engine.GraphSearchFact{
			{DatasetID: "secret-ds", Text: "Secret fact must be dropped."},
			{DatasetID: "ds", Text: "Gateway is an application."},
			{DatasetID: "ds", Text: "Gateway enforces project ACL before search."},
			{DatasetID: "ds", Text: "Daemon holds flock on .service-owner."},
		},
		Conflicts: []engine.GraphSearchConflict{
			{DatasetID: "secret-ds", Text: "Secret conflict must not leak"},
			{DatasetID: "secret-ds", Text: "Chunk secret conflict must not leak"},
			{DatasetID: "", Text: "Unscoped conflict must not leak"},
			{DatasetID: "ds", Text: "Ingest switched from sync to async inbox."},
			{DatasetID: "ds", Text: "Ingest switched from sync to async inbox."},
		},
		SessionGuidance:  "## Active session guidance\nKeep focus on recall ACL filtering.",
		DegradedToChunks: true,
	}

	out := agentRequest(t, s, "/recall", `{
		"project_id":"p","session_id":"sess-1","query":"gateway acl","channel":"explicit",
		"include_session_context":true,"node_sets":["session_learnings","session_learnings","user_context"]
	}`, 200)

	// Verify SearchRequest fields passed to engine (one per authorized scope: project + common).
	if len(fake.search) != 2 {
		t.Fatalf("search count = %d, want 2", len(fake.search))
	}
	var primaryReq engine.SearchRequest
	for _, sr := range fake.search {
		if len(sr.Scopes) == 1 && sr.Scopes[0].DatasetID == "ds" {
			primaryReq = sr
		}
	}
	if primaryReq.Mode != engine.SearchModeHybrid {
		t.Fatalf("default mode = %q, want hybrid", primaryReq.Mode)
	}
	if primaryReq.Filters.IncludeSessionContext ||
		!slices.Equal(primaryReq.Filters.NodeSets, []string{"session_learnings", "user_context"}) {
		t.Fatalf("unexpected search filters: %+v", primaryReq.Filters)
	}

	// Verify response metadata & ACL-filtered hits (current session excluded, prefix neighbor kept, secret excluded).
	if out["mode"] != "hybrid" || out["degraded_to_chunks"] != true {
		t.Fatalf("unexpected mode/degraded fields: %+v", out)
	}
	rawHits := out["hits"].([]any)
	hitIDs := make([]string, 0, len(rawHits))
	for _, item := range rawHits {
		hitIDs = append(hitIDs, item.(map[string]any)["document_id"].(string))
	}
	if !slices.Equal(hitIDs, []string{"prefix-ok", "distilled-1", "common-1"}) {
		t.Fatalf("filtered hit IDs = %v, want [prefix-ok distilled-1 common-1]", hitIDs)
	}

	// Verify graph_context strictly filtered to authorized scopes.
	rawGC, err := json.Marshal(out["graph_context"])
	must(t, err)
	gcJSON := string(rawGC)
	for _, forbidden := range []string{"secret-ds", "SecretEntity", "Secret fact", "Secret conflict", "Chunk secret conflict", "Unscoped conflict", "secretFunc"} {
		if strings.Contains(gcJSON, forbidden) {
			t.Fatalf("graph_context leaked unauthorized %q: %s", forbidden, gcJSON)
		}
	}

	// Verify rendered Markdown context denoising, self-filtering, dedupe, and section ordering.
	contextText := out["context"].(string)
	for _, absent := range []string{
		"SecretEntity", "Secret fact", "Secret conflict", "Chunk secret conflict", "Unscoped conflict", "secretFunc", "classified",
		"OnlyNoiseEntity", "is a web service", "belongs to set core", "Gateway is an application",
		"current question", "Echoed learning",
	} {
		if strings.Contains(contextText, absent) {
			t.Fatalf("context should not contain %q:\n%s", absent, contextText)
		}
	}
	if strings.Count(strings.ToLower(contextText), "## active session guidance") != 1 {
		t.Fatalf("active session guidance heading duplicated:\n%s", contextText)
	}
	if strings.Count(contextText, "Ingest switched from sync to async inbox.") != 1 {
		t.Fatalf("conflict was not deduplicated:\n%s", contextText)
	}
	if strings.Count(contextText, "Gateway enforces project ACL before search.") != 1 {
		t.Fatalf("entity edge duplicated in facts:\n%s", contextText)
	}
	for _, want := range []string{
		"## Conflicts & Updates",
		"## Relevant Entities",
		"- **Gateway** (Component)",
		"[authoritative]",
		"[superseded]",
		"## Related Facts",
		"Daemon holds flock on .service-owner.",
		"## Active Session Guidance",
		"Keep focus on recall ACL filtering.",
		"## Project Memories",
		"WAL rule",
		"## Project Transcripts",
		"keep prefix neighbor",
		"## Common Reference",
		"Project conventions take precedence over common reference.",
		"General Go tip",
	} {
		if !strings.Contains(contextText, want) {
			t.Fatalf("context missing %q:\n%s", want, contextText)
		}
	}
	// Check section ordering: Conflicts -> Entities -> Facts -> Guidance -> Code -> Project Memories -> Transcripts -> Common.
	orderMarkers := []string{
		"## Conflicts & Updates",
		"## Relevant Entities",
		"## Related Facts",
		"## Active Session Guidance",
		"## Project Memories",
		"## Project Transcripts",
		"## Common Reference",
	}
	prevIdx := -1
	for _, marker := range orderMarkers {
		idx := strings.Index(contextText, marker)
		if idx <= prevIdx {
			t.Fatalf("section %q out of priority order (idx=%d prev=%d):\n%s", marker, idx, prevIdx, contextText)
		}
		prevIdx = idx
	}

	// Verify recall metrics only counted authorized returned hits (3, not secret/self).
	if countRows(t, store, "recall_hits") != 3 {
		t.Fatalf("recall_hits = %d, want 3", countRows(t, store, "recall_hits"))
	}

	// When session_id is empty, include_session_context must be false even if requested true.
	beforeEmpty := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","query":"no session","include_session_context":true}`, 200)
	for _, sr := range fake.search[beforeEmpty:] {
		if sr.Filters.IncludeSessionContext {
			t.Fatal("IncludeSessionContext should be false when session_id is empty")
		}
	}
}

func TestRecallContextBudgetAndPrecompactKeepsCurrentSession(t *testing.T) {
	longSnippet := strings.Repeat("项目架构规范", 400) // 2400 runes (> 1200 per-passage cap)
	hits := []engine.SearchHit{
		{DatasetID: "ds", DocumentID: "curr", Title: "Current", Snippet: "Session ID: sess-now\nUser: active turn"},
		{DatasetID: "ds", DocumentID: "d1", Title: "Distilled 1", Snippet: longSnippet, Metadata: map[string]any{"lesson_type": "state"}},
		{DatasetID: "ds", DocumentID: "d2", Title: "Distilled 2", Snippet: strings.Repeat("b", 1500), Metadata: map[string]any{"lesson_type": "pitfall"}},
		{DatasetID: "ds", DocumentID: "d3", Title: "Distilled 3", Snippet: strings.Repeat("c", 1500), Metadata: map[string]any{"lesson_type": "convention"}},
		{DatasetID: "ds", DocumentID: "d4", Title: "Distilled 4", Snippet: strings.Repeat("d", 1500), Metadata: map[string]any{"lesson_type": "change"}},
		{DatasetID: "ds", DocumentID: "d5", Title: "Distilled 5", Snippet: strings.Repeat("e", 1500), Metadata: map[string]any{"lesson_type": "constraint"}},
		{DatasetID: "common", DocumentID: "c1", Title: "Common 1", Snippet: strings.Repeat("z", 1500)},
	}
	gc := &engine.GraphSearchContext{
		Conflicts:       []engine.GraphSearchConflict{{DatasetID: "ds", Text: "Critical migration conflict must survive tight budget."}},
		SessionGuidance: "Active guidance priority 3.",
	}

	normal := formatRecallContext(hits, gc, recallFormatOptions{
		CommonDatasetID: "common",
		SessionID:       "sess-now",
		Purpose:         "",
	})
	if utf8.RuneCountInString(normal) > defaultRecallContextMaxChars {
		t.Fatalf("context exceeded budget: %d > %d", utf8.RuneCountInString(normal), defaultRecallContextMaxChars)
	}
	if !utf8.ValidString(normal) {
		t.Fatal("truncated UTF-8 context became invalid")
	}
	if strings.Contains(normal, "active turn") {
		t.Fatalf("normal recall should exclude current-session hit:\n%s", normal)
	}
	if !strings.Contains(normal, "Critical migration conflict") || !strings.Contains(normal, "Active guidance priority 3.") {
		t.Fatalf("high-priority conflict/guidance dropped under budget:\n%s", normal)
	}
	// Each passage must be capped at <= 1200 runes.
	for _, line := range strings.Split(normal, "\n") {
		if strings.HasPrefix(line, "- **Distilled ") && utf8.RuneCountInString(line) > defaultRecallPassageMaxChars {
			t.Fatalf("passage exceeded %d runes: %d", defaultRecallPassageMaxChars, utf8.RuneCountInString(line))
		}
	}

	precompact := formatRecallContext(hits[:2], nil, recallFormatOptions{
		CommonDatasetID: "common",
		SessionID:       "sess-now",
		Purpose:         "precompact",
	})
	if !strings.Contains(precompact, "active turn") {
		t.Fatalf("precompact recall must keep current-session hit:\n%s", precompact)
	}
}

func TestRecallCompactEmptyQueryResolution(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, _, fake := testServer(t, func(cfg *Config) {
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
	})

	// Unauthorized agent gets 403 and never stores pending/last prompt.
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-unauth","query":"secret prompt"}`, 403)
	if _, ok := s.prompts.last("agent", "s-unauth"); ok {
		t.Fatal("unauthorized recall stored prompt in memory")
	}

	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Empty query with precompact / compact_restore and no prior prompt returns clean 200 without calling engine.
	for _, purpose := range []string{"precompact", "compact_restore"} {
		out := agentRequest(t, s, "/recall", fmt.Sprintf(`{"project_id":"p","session_id":"s-empty","purpose":%q}`, purpose), 200)
		if out["ok"] != true || out["event_id"] != "" || out["context"] != "" || out["mode"] != "hybrid" || len(out["hits"].([]any)) != 0 {
			t.Fatalf("%s empty recall = %+v", purpose, out)
		}
	}
	if len(fake.search) != 0 {
		t.Fatalf("empty compact recall invoked engine: %+v", fake.search)
	}

	// Record prompt via normal /recall, then consume pending via /ingest; lastPrompt must remain for compact hooks.
	fake.hits = []engine.SearchHit{
		{DatasetID: "ds", DocumentID: "curr-doc", Title: "Current", Snippet: "Session ID: s-compact\nUser: keep for precompact"},
	}
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-compact","turn_id":"t1","query":"refactor auth middleware"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-compact","turn_id":"t1","kind":"capture_qa","content":{"question":"","answer":"done"}}`, 202)

	beforeSearches := len(fake.search)
	preOut := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-compact","purpose":"precompact","limit":5}`, 200)
	if len(fake.search) != beforeSearches+1 || fake.search[beforeSearches].Query != "refactor auth middleware" {
		t.Fatalf("precompact did not resolve lastPrompt: %+v", fake.search[beforeSearches:])
	}
	if !strings.Contains(preOut["context"].(string), "keep for precompact") {
		t.Fatalf("precompact did not retain current-session hit: %+v", preOut)
	}

	restoreOut := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-compact","purpose":"compact_restore","limit":8}`, 200)
	if len(fake.search) != beforeSearches+2 || fake.search[beforeSearches+1].Query != "refactor auth middleware" {
		t.Fatalf("compact_restore did not resolve lastPrompt: %+v", fake.search[beforeSearches+1:])
	}
	if !strings.Contains(restoreOut["context"].(string), "keep for precompact") {
		t.Fatalf("compact_restore context missing expected hit: %+v", restoreOut)
	}

	// An archived QA can resolve compact restore before the engine stores the session.
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-hist","message_id":"first","kind":"capture_qa",
		"content":{"question":"older topic","answer":"a1"}}`, 202)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-hist","message_id":"second","kind":"capture_qa",
		"content":{"question":"latest history question","answer":"a2"}}`, 202)
	beforeHist := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-hist","purpose":"compact_restore"}`, 200)
	if len(fake.search) != beforeHist+1 || fake.search[beforeHist].Query != "latest history question" {
		t.Fatalf("session history query resolution failed: %+v", fake.search[beforeHist:])
	}
}

func TestIngestPendingPromptPairingAndCaptureFilter(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// 1. UserPromptSubmit (/recall) -> Stop (/ingest with empty question) pairs prompt & prompt_time.
	const promptTime = "2026-11-20T08:30:00Z"
	agentRequest(t, s, "/recall", fmt.Sprintf(
		`{"project_id":"p","session_id":"s-pair","turn_id":"turn-1","prompt_time":%q,"query":"how do we run check.py"}`, promptTime), 200)

	// Mismatched turn_id must not consume turn-1's pending prompt.
	mismatched := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-pair","turn_id":"turn-other","kind":"capture_qa",
		"content":{"question":"","answer":"wrong turn answer"}
	}`, 200)
	if mismatched["accepted"] != false || mismatched["status"] != "skipped_missing_question" {
		t.Fatalf("mismatched turn_id = %+v", mismatched)
	}

	// Matching turn_id recovers question + prompt_time and enqueues 202.
	paired := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-pair","turn_id":"turn-1","message_id":"turn-1","kind":"capture_qa",
		"content":{"question":"","answer":"run python3 scripts/task.py -- python3 scripts/check.py --staged"}
	}`, 202)
	if paired["accepted"] != true || paired["status"] != "pending" {
		t.Fatalf("paired ingest = %+v", paired)
	}
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 1 {
		t.Fatalf("paired item not processed: worked=%v ingests=%d", worked, len(fake.ingest))
	}
	var ingestedContent map[string]any
	must(t, json.Unmarshal(fake.ingest[0].Content.(json.RawMessage), &ingestedContent))
	if ingestedContent["question"] != "how do we run check.py" || ingestedContent["prompt_time"] != promptTime {
		t.Fatalf("recovered content mismatch: %+v", ingestedContent)
	}
	wantDate := domain.LocalCalendarDate(promptTime, time.Local)
	if fake.ingest[0].SourceMeta.ContextDate != wantDate {
		t.Fatalf("context date = %q, want %q", fake.ingest[0].SourceMeta.ContextDate, wantDate)
	}

	// 2. Subsequent empty-question Stop with no pending prompt returns skipped_missing_question cleanly.
	unpaired := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-pair","kind":"capture_qa",
		"content":{"question":"","answer":"orphan answer"}
	}`, 200)
	if unpaired["ok"] != true || unpaired["accepted"] != false || unpaired["status"] != "skipped_missing_question" {
		t.Fatalf("unpaired ingest = %+v", unpaired)
	}
	if countRows(t, store, "capture_messages") != 1 {
		t.Fatalf("unpaired ingest leaked into capture_inbox: %d", countRows(t, store, "capture_messages"))
	}

	// 3. Sensitive recovered prompt must still be blocked by filterCapture!
	agentRequest(t, s, "/recall", `{
		"project_id":"p","session_id":"s-secret","turn_id":"turn-sec",
		"query":"please rotate sk-abcdefghijklmnopqrstuvwxyz01234 immediately"
	}`, 200)
	filtered := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-secret","turn_id":"turn-sec","kind":"capture_qa",
		"content":{"question":"","answer":"rotated"}
	}`, 200)
	if filtered["accepted"] != false || filtered["filtered"] != true || filtered["filter_rule"] != "api_token" {
		t.Fatalf("recovered secret prompt bypassed capture filter: %+v", filtered)
	}
	if countRows(t, store, "capture_messages") != 1 || countRows(t, store, "capture_messages") != 1 {
		t.Fatal("filtered recovered prompt reached capture_inbox or capture_receipts")
	}

	// 4. Bounded LRU (<= 256) and TTL (<= 2h) on pendingPromptStore.
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	ps := &pendingPromptStore{now: func() time.Time { return now }}
	for i := range 270 {
		ps.record("agent", fmt.Sprintf("sess-%03d", i), pendingPrompt{Prompt: fmt.Sprintf("p-%03d", i), DatasetIDs: []string{"ds"}})
	}
	if len(ps.entries) != maxPendingPromptSessions {
		t.Fatalf("pendingPromptStore size = %d, want %d", len(ps.entries), maxPendingPromptSessions)
	}
	if _, ok := ps.last("agent", "sess-000"); ok {
		t.Fatal("oldest session was not evicted by LRU")
	}
	if got, ok := ps.last("agent", "sess-269"); !ok || got.Prompt != "p-269" {
		t.Fatalf("newest session missing: %+v (%v)", got, ok)
	}
	now = now.Add(pendingPromptTTL + time.Minute)
	if _, ok := ps.last("agent", "sess-269"); ok {
		t.Fatal("expired prompt survived TTL")
	}
}

func TestRecallSessionOwnershipACLAndPromptScopeIsolation(t *testing.T) {
	var eng *hybridRecallTestEngine
	var historyCalls int
	s, store, fake := testServer(t, func(cfg *Config) {
		eng = &hybridRecallTestEngine{
			fakeEngine: cfg.Engine.(*fakeEngine),
			history: engine.SessionHistoryResult{
				Label: "secret history",
				QAs:   []engine.SessionQA{{ID: "q1", Question: "secret project B prompt", Answer: "secret answer"}},
			},
		}
		cfg.Engine = &countingSessionHistoryEngine{
			hybridRecallTestEngine: eng,
			onRead:                 func() { historyCalls++ },
		}
	})
	ctx := context.Background()

	// Give agent a PrincipalID to prove unchecked principalID fallback is removed.
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	agent.PrincipalID = "11111111-1111-4111-8111-111111111111"
	must(t, store.UpsertAgent(ctx, agent))

	// Project B is unauthorized for agent; project C is authorized.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "proj-b", Name: "ProjB", DatasetID: "ds-b"}))
	must(t, store.UpsertProject(ctx, domain.Project{ID: "proj-c", Name: "ProjC", DatasetID: "ds-c", AutoCapture: true}))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/projects/proj-c/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	// Seed catalog_sessions for unauthorized project B and authorized project p.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds-b", SessionID: "sess-b", UserID: "u-owner", SortTSDescKey: -20, IsTopLevel: true,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "sess-p-cat", UserID: "u-owner", AgentID: "agent", SortTSDescKey: -10, IsTopLevel: true,
	}))
	// Seed session_binding for authorized project p (no catalog_sessions row yet).
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "sess-p-bound"), "p", 100))

	// 1. Forged session_id belonging to unauthorized project B must NOT enable IncludeSessionContext, store prompt, or call SessionHistoryReader.
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-b","query":"probe","include_session_context":true}`, 200)
	if len(fake.search) != 2 {
		t.Fatalf("expected 2 per-scope searches (project+common), got %d", len(fake.search))
	}
	for _, sr := range fake.search {
		if sr.Filters.IncludeSessionContext || sr.Filters.SessionID != "" {
			t.Fatalf("forged project-B session leaked into search filters: %+v", sr.Filters)
		}
	}
	afterForged := len(fake.search)
	forgedCompact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-b","purpose":"compact_restore","include_session_context":true}`, 200)
	if len(fake.search) != afterForged || forgedCompact["context"] != "" || len(forgedCompact["hits"].([]any)) != 0 || historyCalls != 0 {
		t.Fatalf("forged project-B compact_restore leaked history or ran search: searches=%d out=%+v historyCalls=%d", len(fake.search), forgedCompact, historyCalls)
	}

	// 2. Unbound/unknown session_id (even with PrincipalID set) must NOT enable IncludeSessionContext or SessionHistoryReader.
	unknownCompact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-unknown","purpose":"precompact","include_session_context":true}`, 200)
	if len(fake.search) != afterForged || unknownCompact["context"] != "" || historyCalls != 0 {
		t.Fatalf("unbound session called SessionHistoryReader or search: searches=%d out=%+v historyCalls=%d", len(fake.search), unknownCompact, historyCalls)
	}
	beforeUnknown := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-unknown","query":"probe","include_session_context":true}`, 200)
	for _, sr := range fake.search[beforeUnknown:] {
		if sr.Filters.IncludeSessionContext || sr.Filters.SessionID != "" {
			t.Fatalf("unbound session enabled session context: %+v", sr.Filters)
		}
	}

	// 3. Authorized session via session_bindings allows IncludeSessionContext=true and passes SessionID on primary scope.
	beforeBound := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-p-bound","query":"probe","purpose":"compact_restore","include_session_context":true}`, 200)
	var sawBoundPrimary bool
	for _, sr := range fake.search[beforeBound:] {
		if len(sr.Scopes) == 1 && sr.Scopes[0].DatasetID == "ds" && sr.Filters.IncludeSessionContext && sr.Filters.SessionID == "sess-p-bound" {
			sawBoundPrimary = true
		}
	}
	if !sawBoundPrimary {
		t.Fatalf("session_bindings authorized session was blocked: %+v", fake.search[beforeBound:])
	}

	// 4. Authorized session via catalog_sessions allows IncludeSessionContext=true AND SessionHistoryReader.
	beforeCat := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-p-cat","purpose":"compact_restore","include_session_context":true}`, 200)
	var sawCatPrimary bool
	for _, sr := range fake.search[beforeCat:] {
		if len(sr.Scopes) == 1 && sr.Scopes[0].DatasetID == "ds" &&
			sr.Filters.IncludeSessionContext && sr.Filters.SessionID == "sess-p-cat" &&
			sr.Query == "secret project B prompt" {
			sawCatPrimary = true
		}
	}
	if historyCalls != 1 || len(fake.search) != beforeCat+2 || !sawCatPrimary {
		t.Fatalf("catalog_sessions authorized compact_restore failed: historyCalls=%d search=%+v", historyCalls, fake.search[beforeCat:])
	}

	// 5. Prompt recorded under project p must NOT leak into compact_restore or /ingest scoped to project proj-c.
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-cross","turn_id":"t-cross","query":"project p only prompt"}`, 200)
	crossCompact := agentRequest(t, s, "/recall", `{"project_id":"proj-c","session_id":"sess-cross","purpose":"compact_restore"}`, 200)
	if crossCompact["context"] != "" || len(crossCompact["hits"].([]any)) != 0 {
		t.Fatalf("project p prompt leaked into proj-c compact_restore: %+v", crossCompact)
	}
	crossIngest := agentRequest(t, s, "/ingest", `{
		"project_id":"proj-c","session_id":"sess-cross","turn_id":"t-cross","kind":"capture_qa",
		"content":{"question":"","answer":"cross project answer"}
	}`, 200)
	if crossIngest["accepted"] != false || crossIngest["status"] != "skipped_missing_question" {
		t.Fatalf("project p prompt leaked into proj-c ingest: %+v", crossIngest)
	}

	// 6. R2-B1 two-step active-session bypass via capture_receipts / capture_inbox (before catalog_sessions exists).
	// Victim has an active session in unauthorized project proj-b (ds-b) recorded in capture_receipts & capture_inbox only.
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "victim-receipt-1", UserID: "victim", DatasetID: "ds-b",
		SessionID: "sess-active-b", MessageID: "vm1", PayloadSHA256: "sha-v1", EntryType: "capture_trace",
	})
	must(t, err)
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "victim-inbox-1", ProjectID: "proj-b", DatasetID: "ds-b", AgentID: "victim-agent",
		SessionID: "sess-active-b", MessageID: "vm1", CaptureKey: "victim-receipt-1",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"}}`,
	})
	must(t, err)
	// Attacker (maintain on p) self-creates session_bindings(["agent", "sess-active-b"] -> p) via /ingest, then calls /recall.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-active-b","message_id":"atk-1","kind":"capture_trace",
		"content":{"origin_function":"Bash"}
	}`, 202)
	beforeAttack := len(fake.search)
	beforeHistory := historyCalls
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-active-b","query":"steal","include_session_context":true}`, 200)
	if len(fake.search) != beforeAttack+2 {
		t.Fatalf("expected 2 per-scope searches, got %d", len(fake.search)-beforeAttack)
	}
	for _, sr := range fake.search[beforeAttack:] {
		if sr.Filters.IncludeSessionContext || sr.Filters.SessionID != "" {
			t.Fatalf("two-step capture_receipts/inbox bypass succeeded: %+v", sr.Filters)
		}
	}
	afterAttack := len(fake.search)
	attackCompact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-active-b","purpose":"compact_restore","include_session_context":true}`, 200)
	if len(fake.search) != afterAttack || attackCompact["context"] != "" || historyCalls != beforeHistory {
		t.Fatalf("two-step compact_restore bypass leaked history/prompt: searches=%d out=%+v history=%d", len(fake.search), attackCompact, historyCalls)
	}

	// 7. Cross-agent session_bindings conflict: victim's binding to unauthorized proj-b blocks attacker even with no receipts/catalog rows.
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("victim-agent", "sess-victim-bound"), "proj-b", 200))
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "sess-victim-bound"), "p", 201))
	beforeCrossBind := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-victim-bound","query":"steal","include_session_context":true}`, 200)
	if len(fake.search) != beforeCrossBind+2 {
		t.Fatalf("expected 2 per-scope searches, got %d", len(fake.search)-beforeCrossBind)
	}
	for _, sr := range fake.search[beforeCrossBind:] {
		if sr.Filters.IncludeSessionContext || sr.Filters.SessionID != "" {
			t.Fatalf("cross-agent session_bindings bypass succeeded: %+v", sr.Filters)
		}
	}

	// 8. Positive ownership via capture_receipts alone (only authorized dataset ds) enables IncludeSessionContext.
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "auth-receipt-only", UserID: "agent", DatasetID: "ds",
		SessionID: "sess-receipt-only", MessageID: "am1", PayloadSHA256: "sha-a1", EntryType: "capture_trace",
	})
	must(t, err)
	beforeReceiptOnly := len(fake.search)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-receipt-only","query":"legit","purpose":"compact_restore","include_session_context":true}`, 200)
	var sawReceiptPrimary bool
	for _, sr := range fake.search[beforeReceiptOnly:] {
		if len(sr.Scopes) == 1 && sr.Scopes[0].DatasetID == "ds" && sr.Filters.IncludeSessionContext && sr.Filters.SessionID == "sess-receipt-only" {
			sawReceiptPrimary = true
		}
	}
	if len(fake.search) != beforeReceiptOnly+2 || !sawReceiptPrimary {
		t.Fatalf("authorized capture_receipts session was blocked: %+v", fake.search[beforeReceiptOnly:])
	}
}

type countingSessionHistoryEngine struct {
	*hybridRecallTestEngine
	onRead func()
}

func (c *countingSessionHistoryEngine) ReadSessionHistory(ctx context.Context, req engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	if c.onRead != nil {
		c.onRead()
	}
	return c.hybridRecallTestEngine.ReadSessionHistory(ctx, req)
}

func TestSessionEndUnifiedContract(t *testing.T) {
	s, _, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = time.Hour })
	const endPath = "/session-end"
	const end = `{"project_id":"p","session_id":" s "}`
	denied := agentRequest(t, s, endPath, `{"project_id":"missing","session_id":"s"}`, http.StatusForbidden)
	if denied["error"] != "project_access_denied" {
		t.Fatalf("unmanaged project response = %+v", denied)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, http.StatusOK)
	denied = agentRequest(t, s, endPath, end, http.StatusForbidden)
	if denied["error"] != "dataset_write_denied" {
		t.Fatalf("read-only response = %+v", denied)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	s.prompts.record("agent", "s", pendingPrompt{Prompt: "question"})
	captureCompletedQA(t, s, "p", "s", "message")
	processExpectedInboxWork(t, s)
	for _, want := range []string{"queued", "deduplicated"} {
		got := agentRequest(t, s, endPath, end, http.StatusAccepted)
		if got["queued"] != (want == "queued") || got["flush_status"] != want || got["session_id"] != "s" || got["archive_qa_queued"] != float64(0) {
			t.Fatalf("session end = %+v, want %s", got, want)
		}
	}
	if _, ok := s.prompts.last("agent", "s"); ok {
		t.Fatal("session end did not clear the prompt")
	}
	processExpectedInboxWork(t, s)

	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":false}`, http.StatusOK)
	archived := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"archive","message_id":"qa","kind":"capture_qa","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	id, ok := archived["archive_id"].(string)
	if !ok || id == "" {
		t.Fatalf("archive-only response = %+v", archived)
	}
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":false}`, http.StatusOK)
	paused := agentRequest(t, s, endPath, end, http.StatusForbidden)
	if paused["error"] != "capture_paused" || paused["capture_scope"] != "project" || paused["project_auto_capture"] != false || paused["auto_capture_version"] == nil {
		t.Fatalf("paused response = %+v", paused)
	}
	if got := s.lastHookErrors["agent"].capture; got == nil || got.Script != "session_end" || got.ErrorType != "project_disabled" || got.Reason != "capture_paused" || got.ProjectID != "p" {
		t.Fatalf("paused diagnostic = %+v", got)
	}
	manual := fmt.Sprintf(`{"project_id":"p","session_id":"archive","mode":"manual","archive_ids":[%q,%q]}`, id, " "+id+" ")
	for _, want := range []int{1, 0} {
		got := agentRequest(t, s, endPath, manual, http.StatusAccepted)
		if got["queued"] != (want > 0) || got["archive_qa_queued"] != float64(want) {
			t.Fatalf("manual archive selection = %+v, want %d queued", got, want)
		}
	}
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 2 || !slices.Equal(fake.extract[1].SessionIDs, []string{"archive"}) || len(fake.extract[1].ExpectedEntryIDs) != 1 {
		t.Fatalf("manual archive extraction = %+v", fake.extract)
	}
}

func TestSessionEndACLFlushDeduplicationAndStopSafety(t *testing.T) {
	var eng *hybridRecallTestEngine
	s, store, fake := testServer(t, func(cfg *Config) {
		eng = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
		cfg.SessionExtractFallback = time.Hour
	})
	ctx := context.Background()
	enableToolEvidence(t, store)

	// Auth & validation checks.
	requireCode(t, request(t, s, "POST", "/session-end", `{"project_id":"p","session_id":"s1"}`, nil, 401), "unauthorized")
	requireCode(t, request(t, s, "POST", "/session-end", `{"project_id":"p","session_id":"  "}`,
		map[string]string{"X-Api-Key": testAgent}, 400), "invalid_session_end")

	// Protected project rejected.
	manage(t, s, "POST", "/api/projects", `{"id":"prot","name":"ml-user-profiles","dataset_name":"ml-user-profiles","dataset_id":"prot-ds"}`, 201)
	requireCode(t, manage(t, s, "PUT", "/api/projects/prot/acl/agent",
		`{"access":"maintain","capture":true}`, http.StatusForbidden), "project_protected")
	insertTamperedProtectedProjectACL(t, store, "prot")
	if got := agentRequest(t, s, "/session-end", `{"project_id":"prot","session_id":"s1"}`, 403); got["error"] != "project_protected" {
		t.Fatalf("protected session-end = %+v", got)
	}

	// Read-only ACL rejected.
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	if got := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s1"}`, 403); got["error"] != "dataset_write_denied" {
		t.Fatalf("read-only session-end = %+v", got)
	}

	// Paused auto-capture rejected unless manual.
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":false}`, 200)
	if got := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-empty"}`, 403); got["error"] != "capture_paused" {
		t.Fatalf("paused session-end = %+v", got)
	}
	manualEnd := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-empty","mode":"manual"}`, 202)
	if manualEnd["ok"] != true || manualEnd["queued"] != false || manualEnd["session_id"] != "s-empty" {
		t.Fatalf("empty manual session-end = %+v", manualEnd)
	}
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":true}`, 200)

	// A trace alone does not qualify for extraction, even after /session-end.
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-flush","query":"trace session prompt"}`, 200)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-flush","message_id":"trace-1","kind":"capture_trace",
		"content":{"origin_function":"apply_patch","method_params":{"path":"a.go"}}
	}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 0 {
		t.Fatalf("trace setup failed: worked=%v extracts=%d", worked, len(fake.extract))
	}

	traceOnlyEnd := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-flush"}`, 202)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if traceOnlyEnd["queued"] != false || worked || len(fake.extract) != 0 {
		t.Fatalf("unanswered trace ran extraction: end=%+v worked=%t extracts=%d", traceOnlyEnd, worked, len(fake.extract))
	}
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-flush","query":"completed turn prompt"}`, 200)
	captureCompletedQA(t, s, "p", "s-flush", "qa-final")
	processExpectedInboxWork(t, s)

	firstEnd := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-flush","host":"codex"}`, 202)
	if firstEnd["ok"] != true || firstEnd["queued"] != true || firstEnd["project_id"] != "p" ||
		firstEnd["dataset_id"] != "ds" || firstEnd["session_id"] != "s-flush" {
		t.Fatalf("first session-end = %+v", firstEnd)
	}
	if _, ok := s.prompts.last("agent", "s-flush"); ok {
		t.Fatal("session-end did not clear in-memory prompt state")
	}
	// Duplicate call while flush is queued must deduplicate.
	dupEnd := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-flush","host":"codex"}`, 202)
	if dupEnd["queued"] != false {
		t.Fatalf("duplicate session-end should not enqueue again: %+v", dupEnd)
	}

	// Start InboxWorker and Stop cleanly; queued flush drains and calls Extract strictly once.
	s.Inbox().Start(ctx)
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	must(t, s.Inbox().Stop(stopCtx))
	if len(fake.extract) != 1 || !slices.Equal(fake.extract[0].SessionIDs, []string{"s-flush"}) || fake.extract[0].Scope.DatasetID != "ds" {
		t.Fatalf("session-end extract calls = %+v", fake.extract)
	}

	// Verify Stop cancels an in-flight blocked session-end flush cleanly with zero goroutine leaks.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cancel","message_id":"trace-cancel","kind":"capture_trace",
		"content":{"origin_function":"Bash"}
	}`, 202)
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected trace-cancel to be processed")
	}
	captureCompletedQA(t, s, "p", "s-cancel", "qa-cancel")
	processExpectedInboxWork(t, s)
	extractStarted := make(chan struct{})
	extractCanceled := make(chan struct{})
	eng.mu.Lock()
	eng.extractHook = func(ectx context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
		close(extractStarted)
		<-ectx.Done()
		close(extractCanceled)
		return engine.ExtractResult{}, ectx.Err()
	}
	eng.mu.Unlock()

	s.Inbox().Start(ctx)
	cancelEnd := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-cancel"}`, 202)
	if cancelEnd["queued"] != true {
		t.Fatalf("expected s-cancel queued=true, got %+v", cancelEnd)
	}
	select {
	case <-extractStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session-end flush to start")
	}

	shortStop, shortCancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer shortCancel()
	if err := s.Inbox().Stop(shortStop); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Stop deadline exceeded on blocked extract, got %v", err)
	}
	select {
	case <-extractCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked session-end extract did not honor worker context cancellation")
	}
	// Ensure worker goroutine fully exits after cancellation.
	s.Inbox().mu.Lock()
	doneCh := s.Inbox().run.done
	s.Inbox().mu.Unlock()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("inbox worker did not exit after cancellation")
	}
	_ = store
}

func TestProjectExtractionReminder(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "other", Name: "Other project", DatasetID: "other-ds"}))
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
		(id,kind,project_id,dataset_id,session_id,message_id,created_at,updated_at,status,archive_state,
		payload_json,extract_result_unknown,extract_batch_id,extract_attempt_id,extract_work_phase,extract_target,
		extract_dispatched_at,extract_error)
		VALUES('old','capture_qa','p','ds','s','old','2026-11-29','2026-11-29','succeeded','available',
		  '{"content":{"question":"q","answer":"a"}}',1,'old-batch','old-attempt','engine_started','session','sent',?),
		('next','capture_qa','p','ds','s','next','2026-11-30','2026-11-30','succeeded','available',
		  '{}',0,'new-batch','','queued','session','',''),
		('other','capture_qa','other','other-ds','s','other','2026-11-30','2026-11-30','succeeded','',
		  '{}',1,'other-batch','other-attempt','engine_started','session','sent','engine coverage unconfirmed')`,
		"extraction result unconfirmed\nunavailable: contact engine runner")
	must(t, err)

	reminder := func(project string) *domain.ExtractionReminder {
		t.Helper()
		view := decodeResponse[projectView](t, manage(t, s, http.MethodGet, "/api/projects/"+project, "", http.StatusOK))
		if view.Inbox.ExtractionReminder == nil {
			t.Fatal("project response lacks reminder support")
		}
		return view.Inbox.ExtractionReminder
	}
	dismiss := func(project string, notice *domain.ExtractionReminder, status int) {
		t.Helper()
		manage(t, s, http.MethodPost, "/api/projects/"+project+"/dismiss-extraction-reminder",
			fmt.Sprintf(`{"fingerprint":%q}`, notice.Fingerprint), status)
	}

	first := reminder("p")
	if first.Count != 1 || first.Interrupted != 1 || first.Archived != 1 {
		t.Fatalf("transport interruption with archived original: %+v", first)
	}
	for _, reason := range []string{
		"",
		"engine coverage unconfirmed",
		"extraction result unconfirmed\nunavailable: engine response exceeds size limit",
		"extraction result unconfirmed\nunavailable: decode engine response",
	} {
		_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET extract_error=? WHERE record_kind='message' AND id='other'`, reason)
		must(t, err)
		other := reminder("other")
		if other.Count != 1 || other.Interrupted != 0 || other.Archived != 0 {
			t.Fatalf("unexpected cause or archive claim for %q: %+v", reason, other)
		}
	}
	other := reminder("other")
	dismiss("other", first, http.StatusConflict)
	if _, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unchecked extraction should hold the next batch, got %v", err)
	}

	// Same number of reminders, different attempt on the same message.
	_, err = store.DB().ExecContext(ctx, `UPDATE conversation SET extract_attempt_id='second-attempt',extract_work_phase_at='2026-11-30' WHERE record_kind='message' AND id='old'`)
	must(t, err)
	dismiss("p", first, http.StatusConflict)
	second := reminder("p")
	if second.Count != 1 || second.Fingerprint == first.Fingerprint {
		t.Fatalf("replacement attempt must receive a new fingerprint: %+v", second)
	}
	// A message becomes unconfirmed just before the user acts on the old view.
	// The timestamps tie, so the row ID supplies the remaining ordering.
	_, err = store.DB().ExecContext(ctx, `INSERT INTO conversation
		(id,kind,project_id,dataset_id,session_id,message_id,created_at,updated_at,status,extract_result_unknown,
		 extract_attempt_id,extract_work_phase,extract_work_phase_at,extract_target)
		VALUES('incoming','capture_qa','p','ds','another-session','incoming','2026-11-30','2026-11-30','succeeded',
		 1,'incoming-attempt','engine_started','2026-11-30','session')`)
	must(t, err)
	if current := reminder("p"); current.Count != 2 {
		t.Fatalf("new reminder should arrive before dismissal: %+v", current)
	}
	request(t, s, http.MethodPost, "/api/projects/p/dismiss-extraction-reminder",
		fmt.Sprintf(`{"fingerprint":%q}`, second.Fingerprint), map[string]string{"X-Api-Key": testAgent}, http.StatusForbidden)
	dismiss("p", second, http.StatusNoContent)
	dismiss("p", second, http.StatusNoContent)
	incoming := reminder("p")
	if incoming.Count != 1 || incoming.Fingerprint == second.Fingerprint || incoming.Archived != 0 {
		t.Fatalf("only the incoming unarchived record should remain after dismissing the displayed one: %+v", incoming)
	}
	dismiss("p", incoming, http.StatusNoContent)
	if refreshed := reminder("p"); refreshed.Count != 0 || refreshed.Fingerprint != "" {
		t.Fatalf("dismissed reminder returned on refresh: %+v", refreshed)
	}
	if current := reminder("other"); *current != *other {
		t.Fatalf("another project changed: %+v", current)
	}
	reopened, err := domain.OpenStore(store.Path())
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	if current, err := reopened.ReadExtractionReminder(ctx, "p"); err != nil || current != nil {
		t.Fatalf("dismissed reminder returned on reopen: %+v, %v", current, err)
	}

	var ignored, checked, attempt, phase, body, archive string
	var unknown int
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_reminder_ignored_at,extract_checked_at,
		extract_attempt_id,extract_work_phase,extract_result_unknown,payload_json,archive_state
		FROM capture_messages WHERE id='old'`).Scan(&ignored, &checked, &attempt, &phase, &unknown, &body, &archive))
	if ignored == "" || checked != "" || attempt != "second-attempt" || phase != "engine_started" ||
		unknown != 1 || archive != "available" || body != `{"content":{"question":"q","answer":"a"}}` {
		t.Fatalf("dismissal changed the extraction outcome or original: ignored=%q checked=%q attempt=%q phase=%q unknown=%d archive=%q body=%q",
			ignored, checked, attempt, phase, unknown, archive, body)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("dismissal called engine operations: %v", fake.calls)
	}
	job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	if job.ID != "new-batch" {
		t.Fatalf("claimed %q, want the new batch", job.ID)
	}
	must(t, store.MarkSessionExtractionDispatched(ctx, job))
	must(t, store.CompleteSessionExtraction(ctx, job, "unknown", "engine timeout", "", nil))
	dismiss("p", second, http.StatusNoContent)
	if current := reminder("p"); current.Count != 1 || current.Fingerprint == second.Fingerprint || current.Interrupted != 0 {
		t.Fatalf("the next interruption must be independently visible: %+v", current)
	}
}

func TestTraceSelfCaptureRequiresAuthorizationAndMakesNoWrites(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	path := "/ingest"
	body := `{"project_id":"p","session_id":"tools","kind":"capture_trace",
		"content":{"tool_name":" MCP__memlane-memory__remember ","status":"success","method_return_value":"self sk-proj-1234567890abcdefghijklmnopqrstuvwxyz"}}`
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	agentRequest(t, s, path, body, 403)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	if supportsToolGraphExtraction(s.cfg.Engine) {
		t.Fatal("expected an engine without tool graph capability")
	}
	automatic := strings.Replace(body, `"project_id"`, `"extract_mode":"tool_graph","project_id"`, 1)
	for _, host := range []string{"pi", "codex"} {
		agent, err := store.GetAgent(ctx, "agent")
		must(t, err)
		agent.Kind = host
		must(t, store.UpsertAgent(ctx, agent))
		for _, name := range []string{"MCP__memlane-memory__remember", "mcp_memlane_query_file_reads", "memlane_query_file_reads"} {
			event := strings.Replace(automatic, "MCP__memlane-memory__remember", name, 1)
			if got := agentRequest(t, s, path, event, 200); got["ok"] != true || got["accepted"] != false || got["status"] != "skipped_self_tool" {
				t.Fatalf("%s on %s: %v", name, host, got)
			}
		}
	}
	if countRows(t, store, "capture_messages") != 0 || len(s.inbox.wake) != 0 {
		t.Fatal("skipped request wrote a message/receipt or woke the worker")
	}
	var reads int
	must(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM conversation WHERE record_kind IN ('file_read','archive_session')`).Scan(&reads))
	if reads != 0 {
		t.Fatal("skipped request wrote side records")
	}
	filtered, err := store.CountCaptureFilterEvents(ctx, "p")
	must(t, err)
	if filtered != 0 {
		t.Fatal("self capture reached the privacy filter")
	}
	manual := strings.Replace(body, " sk-proj-1234567890abcdefghijklmnopqrstuvwxyz", "", 1)
	agentRequest(t, s, path, strings.Replace(manual, `"project_id"`, `"mode":"manual","project_id"`, 1), 202)
}

func TestTraceOutcomeIngestIdentityAndPrivacyBeforeRetention(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	fields := func(mid, stamp string) map[string]any {
		return map[string]any{
			"project_id": "p", "session_id": "s", "message_id": "tool:call", "workspace": project.Aliases[0], "kind": "capture_trace", "mode": "manual",
			"trace_observation": map[string]any{"evidence": "hook_event", "generated_time": true, "call_id": "call", "exit_code": 0},
			"content": map[string]any{"origin_function": "Bash", "time": stamp, "status": "success",
				"method_params":       map[string]any{"command": "cat doc.go", "workdir": project.Aliases[0]},
				"method_return_value": strings.Repeat("a", 2000) + mid + strings.Repeat("z", 2000)},
		}
	}
	send := func(input map[string]any, want int) map[string]any {
		t.Helper()
		body, err := json.Marshal(input)
		must(t, err)
		return agentRequest(t, s, "/ingest", string(body), want)
	}
	first := send(fields("first-middle", "2026-12-01T00:00:00Z"), 202)
	retry := send(fields("first-middle", "2026-12-01T00:00:01Z"), 200)
	if first["inbox_id"] != retry["inbox_id"] || retry["deduplicated"] != true {
		t.Fatalf("generated timestamps changed identity: %v", retry)
	}
	send(fields("other-middle", "2026-12-01T00:00:02Z"), 409)
	var payload, sha string
	must(t, store.DB().QueryRowContext(ctx, `SELECT payload_json,payload_sha256 FROM capture_messages WHERE id=?`, first["inbox_id"]).Scan(&payload, &sha))
	if !strings.Contains(payload, "⟦omitted ") || strings.Contains(payload, "first-middle") || !strings.Contains(payload, "2026-12-01T00:00:00Z") ||
		!strings.Contains(payload, `"call_id":"call"`) || !strings.HasPrefix(sha, "trace-v1:") {
		t.Fatal("stored projection or versioned receipt is wrong")
	}
	if indexed := countRetiredFileReadRows(t, store); indexed != 0 {
		t.Fatalf("trusted successful file read produced %d retired index rows", indexed)
	}
	privacy := fields("\nOPENAI_API_KEY=sk-proj-1234567890abcdefghijklmnopqrstuvwxyz\n", "2026-12-01T00:00:00Z")
	privacy["message_id"] = "privacy"
	if got := send(privacy, 200); got["accepted"] != false {
		t.Fatalf("privacy filtering missed omitted middle: %+v", got)
	}
	if countRows(t, store, "capture_messages") != 1 {
		t.Fatal("conflicting or filtered payload persisted")
	}
}

func TestTraceOutcomeReplaysOnlyProvedLegacyReceipt(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const legacy = `{"project_id":"p","session_id":"legacy-trace","message_id":"tool:one","kind":"capture_trace",
		"content":{"origin_function":"Bash","status":"success","time":"2026-12-01T00:00:00Z",
		"method_params":{"command":"go test"},"method_return_value":"FAIL only as text"}}`
	first := agentRequest(t, s, "/ingest", legacy, 202)
	observed := strings.Replace(legacy, `"content":`, `"trace_observation":{"evidence":"hook_event","call_id":"one","generated_time":true},"content":`, 1)
	observed = strings.ReplaceAll(observed, "2026-12-01T00:00:00Z", "2026-12-01T00:01:00Z")
	observed = strings.ReplaceAll(observed, `"status":"success"`, `"status":"unknown"`)
	replayed := agentRequest(t, s, "/ingest", observed, 200)
	if replayed["deduplicated"] != true || replayed["inbox_id"] != first["inbox_id"] {
		t.Fatal("historical receipt did not replay")
	}
	for _, changed := range []string{
		strings.Replace(observed, "FAIL only", "different text", 1),
		strings.Replace(observed, `"generated_time":true`, `"generated_time":false`, 1),
	} {
		agentRequest(t, s, "/ingest", changed, 409)
	}
	item, err := store.GetInboxItem(t.Context(), first["inbox_id"].(string))
	must(t, err)
	if !strings.Contains(item.PayloadJSON, `"status":"success"`) {
		t.Fatal("replay changed historical content")
	}
	_, err = store.DB().ExecContext(t.Context(), `UPDATE conversation SET archive_state='legacy_missing',payload_json='{}' WHERE id=?`, item.ID)
	must(t, err)
	sameSecond := strings.ReplaceAll(observed, "2026-12-01T00:01:00Z", "2026-12-01T00:00:00Z")
	agentRequest(t, s, "/ingest", sameSecond, 409)
}

func TestTraceRetentionUnkeyedResponsesDoNotMergeAfterCropping(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	send := func(mid string, want int) map[string]any {
		t.Helper()
		output := strings.Repeat("a", 2000) + mid + strings.Repeat("z", 2000)
		return agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","kind":"capture_trace","mode":"manual","content":{
			"origin_function":"read","status":"unknown","result":%q}}`, output), want)
	}
	a, b := send("one", 202), send("two", 202)
	if a["inbox_id"] == b["inbox_id"] || send("one", 200)["inbox_id"] != a["inbox_id"] {
		t.Fatal("fallback ID was derived from cropped response")
	}
	first, err := store.GetInboxItem(t.Context(), a["inbox_id"].(string))
	must(t, err)
	second, err := store.GetInboxItem(t.Context(), b["inbox_id"].(string))
	must(t, err)
	var one, two inboxPayload
	must(t, json.Unmarshal([]byte(first.PayloadJSON), &one))
	must(t, json.Unmarshal([]byte(second.PayloadJSON), &two))
	if string(one.Content) != string(two.Content) {
		t.Fatal("test inputs did not converge to the same projection")
	}
}

func TestTraceRetentionThroughGoHookAndPiIngress(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	server, store, _ := testServer(t, nil)
	ctx := t.Context()
	manage(t, server, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	workspace := project.Aliases[0]
	out := strings.Repeat("a", 2500) + "to omit" + strings.Repeat("z", 2500)
	cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{
		Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			req.Header.Set("X-Memlane-Capture-Mode", "manual")
			server.Handler().ServeHTTP(rec, req)
			return rec.Result(), nil
		}),
	}}
	hook := map[string]any{"cwd": workspace, "session_id": "codex", "tool_name": "Bash", "tool_use_id": "1",
		"tool_input": map[string]any{"command": "cat pending.go", "workdir": workspace}, "tool_response": out}
	wire, err := json.Marshal(hook)
	must(t, err)
	_, err = hooks.Handle(ctx, hooks.HostCodex, hooks.PostToolUse, wire, cfg)
	must(t, err)
	agent.Kind = hooks.HostPi
	must(t, store.UpsertAgent(ctx, agent))
	body, err := json.Marshal(map[string]any{"kind": "capture_trace", "workspace": workspace, "session_id": "pi", "message_id": "tool:2", "mode": "manual",
		"content": map[string]any{"origin_function": "read", "method_params": map[string]any{"path": "pending.go"},
			"method_return_value": out, "status": "success", "time": "2026-12-01T00:00:00Z"}})
	must(t, err)
	agentRequest(t, server, "/ingest", string(body), 202)
	for session, want := range map[string]string{"codex": "unknown", "pi": "success"} {
		var payload string
		must(t, store.DB().QueryRowContext(ctx, `SELECT payload_json FROM capture_messages WHERE session_id=?`, session).Scan(&payload))
		var wrapper struct {
			Content map[string]any `json:"content"`
		}
		must(t, json.Unmarshal([]byte(payload), &wrapper))
		result := wrapper.Content["method_return_value"].(string)
		if wrapper.Content["status"] != want || strings.Contains(result, "to omit") || !strings.Contains(result, "⟦omitted") ||
			traceJSONSize(map[string]any{"method_return_value": result}) > 1024 {
			t.Fatalf("%s lost status or retention", session)
		}
	}
	if reads := countRetiredFileReadRows(t, store); reads != 0 {
		t.Fatalf("Pi explicit success yielded %d retired index rows", reads)
	}
}

func TestTraceOutcomePrivacyIncludesNormalizedAndDecodedText(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	const sensitive = "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz"
	promoted, err := json.Marshal(map[string]any{"stderr": `{"message":"\u0073k-proj-1234567890abcdefghijklmnopqrstuvwxyz","attachment":"data:;base64,AAAA"}`})
	must(t, err)
	for _, c := range []struct {
		name, addition string
	}{
		{"observation", fmt.Sprintf(`"trace_observation":{"evidence":"hook_event","error_message":%q},"content":{"origin_function":"Bash","status":"success","method_params":{"command":"cat example.go"}}`, sensitive)},
		{"decoded stderr", fmt.Sprintf(`"content":{"origin_function":"Bash","status":"error","result":%q}`, `{"stderr":"\u0073k-proj-1234567890abcdefghijklmnopqrstuvwxyz"}`)},
		{"decoded promoted diagnostic", fmt.Sprintf(`"content":{"origin_function":"Bash","status":"error","result":%q}`, string(promoted))},
		{"decoded nested error", fmt.Sprintf(`"content":{"origin_function":"Bash","status":"error","result":%q}`, `{"error":{"message":"\u0073k-proj-1234567890abcdefghijklmnopqrstuvwxyz"}}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"project_id":"p","workspace":%q,"session_id":%q,"kind":"capture_trace",%s}`, project.Aliases[0], c.name, c.addition)
			if c.name == "decoded promoted diagnostic" {
				var original struct{ Content map[string]any }
				must(t, json.Unmarshal([]byte(body), &original))
				if hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Kind: "capture_trace", Content: original.Content}).Blocked {
					t.Fatal("original content already matches the privacy filter")
				}
			}
			got := agentRequest(t, s, "/ingest", body, 200)
			if got["status"] != "filtered" || got["accepted"] != false || got["filter_rule"] != "api_token" {
				t.Fatalf("sensitive trace was accepted: %v", got)
			}
		})
	}
	cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{
		Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if got := decodeResponse[map[string]any](t, rec); rec.Code != 200 || got["status"] != "filtered" || got["accepted"] != false {
				t.Fatalf("sensitive call ID was accepted: %d %v", rec.Code, got)
			}
			return rec.Result(), nil
		}),
	}}
	wire := fmt.Sprintf(`{"cwd":%q,"session_id":"hook","tool_name":"Bash","tool_use_id":%q,"tool_input":{"command":"go test"},"tool_response":"safe","exit_code":0}`, project.Aliases[0], sensitive)
	_, err = hooks.Handle(ctx, hooks.HostCodex, hooks.PostToolUse, []byte(wire), cfg)
	must(t, err)
	filters, err := store.CountCaptureFilterEvents(ctx, "p")
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if filters != 5 || countRows(t, store, "capture_messages") != 0 || countRetiredFileReadRows(t, store) != 0 || worked || len(fake.ingest) != 0 {
		t.Fatalf("filter count=%d, worker ran=%t, deliveries=%d", filters, worked, len(fake.ingest))
	}
}

func TestTraceOutcomeDecodedPatchCannotBypassSensitiveReadPath(t *testing.T) {
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	patch, err := json.Marshal(map[string]string{"text": "*** Begin Patch\n*** Update File: safe.go\n@@\n-old\n+new\n*** End Patch"})
	must(t, err)
	for _, fields := range []string{
		`"file_path":".env"`, `"file_path":"secrets/server.key"`,
		`"input":{"file_path":".env"}`, `"input":{"filePath":".env"}`, `"input":{"File_Path":".env"}`,
		`"method_params":{"path":"README.md"},"input":{"file_path":".env"}`,
		`"method_params":{"path":"README.md"},"arguments":{"target":"~/.ssh/id_rsa"}`,
	} {
		output := string(patch)
		if strings.Contains(fields, `"input"`) {
			output = "first line\nsecond line"
		}
		body := fmt.Sprintf(`{"project_id":"p","session_id":"sensitive-read","kind":"capture_trace","mode":"manual","content":{"origin_function":"Read",%s,"status":"success","result":%q}}`, fields, output)
		got := agentRequest(t, s, "/ingest", body, 200)
		if got["accepted"] != false || got["filter_category"] != "sensitive_path" || got["filter_source"] != "tool_path" {
			t.Fatalf("expected sensitive Read path %q to be blocked: %v", fields, got)
		}
	}
	patchBody := `{"project_id":"p","session_id":"sensitive-patch","kind":"capture_trace","mode":"manual","content":{"origin_function":"apply_patch","command":"*** Begin Patch\n*** Update File: .env\n@@\n-old\n+new\n*** End Patch"}}`
	got := agentRequest(t, s, "/ingest", patchBody, 200)
	if got["accepted"] != false || got["filter_category"] != "sensitive_path" || got["filter_source"] != "tool_path" {
		t.Fatalf("top-level patch target was not blocked: %v", got)
	}
	const benign = "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: safe.go\n@@\n+++ b/private.key\n*** End Patch\nEOF"
	for _, command := range []string{benign + " && cat .env", benign + "\ncat .env", "cat .env; " + benign} {
		for _, fields := range []string{fmt.Sprintf(`"command":%q`, command), fmt.Sprintf(`"method_params":{"command":%q}`, command)} {
			body := fmt.Sprintf(`{"project_id":"p","session_id":"mixed-shell","kind":"capture_trace","mode":"manual","content":{"origin_function":"Bash",%s}}`, fields)
			got := agentRequest(t, s, "/ingest", body, 200)
			if got["accepted"] != false || got["filter_category"] != "sensitive_path" {
				t.Fatalf("mixed shell command was not blocked: %v", got)
			}
		}
	}

	worked, err := s.Inbox().ProcessOnce(t.Context())
	must(t, err)
	var archives int
	must(t, store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM conversation WHERE record_kind='archive_session'`).Scan(&archives))
	if countRows(t, store, "capture_messages") != 0 || archives != 0 || worked || len(fake.ingest) != 0 {
		t.Fatalf("filtered trace reached storage or delivery: worked=%t deliveries=%d", worked, len(fake.ingest))
	}
	body := fmt.Sprintf(`{"project_id":"p","session_id":"pure-patch","kind":"capture_trace","mode":"manual","content":{"origin_function":"Bash","command":%q}}`, benign)
	if got := agentRequest(t, s, "/ingest", body, 202); got["accepted"] != true {
		t.Fatalf("pure benign patch was filtered: %v", got)
	}
}

func TestTraceOutcomeExplicitTopLevelCommandWinsOverStringInput(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	body := fmt.Sprintf(`{"project_id":"p","workspace":%q,"session_id":"cat-error","kind":"capture_trace","trace_observation":{"evidence":"hook_event","exit_code":1},"content":{"origin_function":"Bash","status":"success","command":"cat README.md","input":"rg foo README.md","result":%q}}`, project.Aliases[0], strings.Repeat("x", 10000))
	reply := agentRequest(t, s, "/ingest", body, 202)
	item, err := store.GetInboxItem(t.Context(), reply["inbox_id"].(string))
	must(t, err)
	var wrapper inboxPayload
	must(t, json.Unmarshal([]byte(item.PayloadJSON), &wrapper))
	content := decodeTraceContainer(string(wrapper.Content)).(map[string]any)
	size := traceJSONSize(map[string]any{"result": content["result"]})
	reads := countRetiredFileReadRows(t, store)
	if content["status"] != "error" || content["exit_code"] != json.Number("1") || size <= 2048 || size > 8192 || reads != 0 {
		t.Fatalf("cat exit 1 yielded status=%v exit=%v retained=%d file reads=%d", content["status"], content["exit_code"], size, reads)
	}
}

func TestTraceOutcomeUnkeyedGoHookUsesExitEvidence(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	ids := make([]string, 0, 2)
	cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{
		Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			got := decodeResponse[map[string]any](t, rec)
			if rec.Code != 202 || got["accepted"] != true {
				t.Fatalf("independent event failed: %d %v", rec.Code, got)
			}
			ids = append(ids, got["inbox_id"].(string))
			return rec.Result(), nil
		}),
	}}
	for _, code := range []int{2, 3} {
		wire := fmt.Sprintf(`{"cwd":%q,"time":"2026-12-01T00:00:00Z","session_id":"same","tool_name":"Bash","tool_input":{"command":"rg xyz README.md"},"tool_response":"same stdout","exit_code":%d}`, project.Aliases[0], code)
		_, err := hooks.Handle(ctx, hooks.HostCodex, hooks.PostToolUse, []byte(wire), cfg)
		must(t, err)
	}
	if len(ids) != 2 || ids[0] == ids[1] || countRows(t, store, "capture_messages") != 2 {
		t.Fatalf("independent events yielded %v", ids)
	}
	for i, id := range ids {
		var code int
		must(t, store.DB().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.content.exit_code') FROM capture_messages WHERE id=?`, id).Scan(&code))
		if code != i+2 {
			t.Fatalf("row %s has exit %d", id, code)
		}
	}
}

func TestTraceOutcomeUnkeyedLegacyFallbackRequiresRecomputedDigest(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const legacy = `{"project_id":"p","session_id":"legacy-unkeyed","kind":"capture_trace","content":{"origin_function":"Bash","status":"success","time":"2026-12-01T00:00:00Z","method_params":{"command":"go test"},"method_return_value":"same stdout"}}`
	first := agentRequest(t, s, "/ingest", legacy, 202)
	observed := strings.Replace(legacy, `"content":`, `"trace_observation":{"evidence":"hook_event","exit_code":0},"content":`, 1)
	replayed := agentRequest(t, s, "/ingest", observed, 200)
	if replayed["deduplicated"] != true || replayed["capture_key"] != first["capture_key"] || replayed["inbox_id"] != first["inbox_id"] {
		t.Fatalf("proved old receipt did not replay: %v", replayed)
	}
	_, err := store.DB().ExecContext(t.Context(), `UPDATE conversation SET payload_sha256='mismatched' WHERE id=?`, first["inbox_id"])
	must(t, err)
	independent := agentRequest(t, s, "/ingest", observed, 202)
	if independent["inbox_id"] == first["inbox_id"] {
		t.Fatal("unproved old receipt was reused")
	}
}

func TestTraceOutcomeUnkeyedLegacyReceiptBindsOneVersionedDigest(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const legacy = `{"project_id":"p","session_id":"legacy-one-match","kind":"capture_trace","content":{"origin_function":"Bash","status":"error","time":"2026-12-01T00:00:00Z","method_params":{"command":"go test"},"method_return_value":"same stdout"}}`
	first := agentRequest(t, s, "/ingest", legacy, 202)
	digestForOldRow := func() string {
		t.Helper()
		var hash string
		must(t, store.DB().QueryRowContext(t.Context(), `SELECT payload_sha256 FROM capture_messages WHERE id=?`, first["inbox_id"]).Scan(&hash))
		return hash
	}
	originalDigest := digestForOldRow()
	observe := func(code int, wantStatus int) map[string]any {
		t.Helper()
		return agentRequest(t, s, "/ingest", strings.Replace(legacy, `"content":`,
			fmt.Sprintf(`"trace_observation":{"evidence":"hook_event","exit_code":%d,"legacy_failed":true},"content":`, code), 1), wantStatus)
	}
	bound, independent, replay := observe(2, 200), observe(3, 202), observe(2, 200)
	oldReplay := agentRequest(t, s, "/ingest", legacy, 200)
	for _, got := range []map[string]any{bound, replay, oldReplay} {
		if got["deduplicated"] != true || got["inbox_id"] != first["inbox_id"] || got["capture_key"] != first["capture_key"] {
			t.Fatalf("replay lost the original receipt: %v", got)
		}
	}
	var exit int
	must(t, store.DB().QueryRowContext(t.Context(), `SELECT json_extract(payload_json,'$.content.exit_code') FROM capture_messages WHERE id=?`, independent["inbox_id"]).Scan(&exit))
	if independent["inbox_id"] == first["inbox_id"] || exit != 3 || countRows(t, store, "capture_messages") != 2 || originalDigest != digestForOldRow() {
		t.Fatalf("expected two independent events and an intact legacy digest: %v", independent)
	}
}

func TestTraceOutcomeAmbiguousCommandsPreserveConservativeBudget(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	for _, tc := range []struct {
		name     string
		commands []string
		repeats  int
	}{
		{"cross-container", []string{`"method_params":"rg foo README.md","command":"cat README.md","input":{"command":"rg foo README.md"}`}, 1},
		{"case-variants", []string{`"Command":"rg foo README.md","command":"cat README.md"`, `"command":"cat README.md","Command":"rg foo README.md"`}, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Also send a successful execution to exercise the non-direct budget.
			for _, exit := range []int{1, 0} {
				for i := range tc.repeats {
					message := fmt.Sprintf("%s-%d-%d", tc.name, exit, i)
					body := fmt.Sprintf(`{"project_id":"p","workspace":%q,"session_id":"ambiguous","message_id":%q,"kind":"capture_trace","trace_observation":{"evidence":"hook_event","exit_code":%d},"content":{"origin_function":"Bash","status":"success",%s,"result":%q}}`,
						project.Aliases[0], message, exit, tc.commands[i%len(tc.commands)], strings.Repeat("x", 10000))
					reply := agentRequest(t, s, "/ingest", body, 202)
					item, err := store.GetInboxItem(t.Context(), reply["inbox_id"].(string))
					must(t, err)
					var payload inboxPayload
					must(t, json.Unmarshal([]byte(item.PayloadJSON), &payload))
					fields := decodeTraceContainer(string(payload.Content)).(map[string]any)
					if command := resolveTraceCommand(fields); !command.Ambiguous || command.Text != "" {
						t.Fatalf("%s: conflicting commands resolved to %+v", message, command)
					}
					size := traceJSONSize(map[string]any{"result": fields["result"]})
					want, limit := "success", 2048
					if exit == 1 {
						want, limit = "error", 8192
					}
					reads := countRetiredFileReadRows(t, store)
					if fields["status"] != want || size <= 1024 || size > limit || reads != 0 {
						t.Fatalf("%s: status=%v, retained=%d, file reads=%d; want %s, 1025–%d bytes and zero reads",
							message, fields["status"], size, reads, want, limit)
					}
				}
			}
		})
	}
}

func TestTraceLegacyDigestRejectsLossyNumbersHTTP(t *testing.T) {
	for _, field := range []string{"content", "external_metadata"} {
		for _, keyed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/keyed=%t", field, keyed), func(t *testing.T) {
				s, store, _ := testServer(t, nil)
				manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
				body := `{"project_id":"p","session_id":"big-int","kind":"capture_trace",
				"content":{"origin_function":"Bash","status":"success","time":"2026-12-01T00:00:00Z",
				"method_params":{"command":"go test"},"result":{"values":[9007199254740992]}}}`
				if field == "external_metadata" {
					body = strings.Replace(body, `"content":`, `"source_meta":{"external_metadata":{"sequence":9007199254740992}},"content":`, 1)
					body = strings.Replace(body, `"values":[9007199254740992]`, `"values":[0]`, 1)
				}
				if keyed {
					body = strings.Replace(body, `"kind":`, `"message_id":"fixed","kind":`, 1)
				}
				first := agentRequest(t, s, "/ingest", body, 202)
				observed := strings.Replace(body, `"content":`, `"trace_observation":{"evidence":"hook_event"},"content":`, 1)
				observed = strings.ReplaceAll(observed, "9007199254740992", "9007199254740993")
				if keyed {
					agentRequest(t, s, "/ingest", observed, 409)
				} else {
					second := agentRequest(t, s, "/ingest", observed, 202)
					if first["inbox_id"] == second["inbox_id"] || first["capture_key"] == second["capture_key"] {
						t.Fatal("distinct numbers shared a receipt")
					}
				}
				var aliases string
				must(t, store.DB().QueryRowContext(t.Context(), `SELECT legacy_task_aliases FROM capture_messages WHERE id=?`, first["inbox_id"]).Scan(&aliases))
				if strings.Contains(aliases, "trace_digest") {
					t.Fatalf("lossy digest was bound: %s", aliases)
				}
			})
		}
	}
}

func TestTraceGoHookAmbiguitySurvivesProjection(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	for _, tc := range []struct {
		name, tool, command, extra, exit, status string
		accept                                   bool
	}{
		{"command", "exec_command", "cat a", `,"method_params":{"command":"go test"}`, "0", "success", true},
		{"grep-conflict", "exec_command", "grep foo a", `,"method_params":{"command":"go test"}`, "1", "error", true},
		{"tool", "exec_command", "grep foo a", `,"origin_function":"Read"`, "1", "error", true},
		{"read-tool", "Read", "", `,"tool":"Edit","toolCall":{"name":"Edit"}`, "null", "success", true},
		{"normal-grep", "exec_command", "grep foo a", "", "1", "", false},
		{"normal-kept", "exec_command", "go test", "", "1", "error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var id string
			wantHTTP := 200
			if tc.accept {
				wantHTTP = 202
			}
			cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{
				Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					s.Handler().ServeHTTP(rec, req)
					got := decodeResponse[map[string]any](t, rec)
					if rec.Code != wantHTTP || got["accepted"] != tc.accept {
						t.Fatalf("HTTP %d: %v", rec.Code, got)
					}
					if tc.accept {
						actual := got["inbox_id"].(string)
						if id != "" && actual != id {
							t.Fatalf("normal payload changed receipt: %s -> %s", id, actual)
						}
						id = actual
					}
					return rec.Result(), nil
				}),
			}}
			wire := fmt.Sprintf(`{"cwd":%q,"session_id":%q,"tool_name":%q,"tool_use_id":"one","time":"2026-12-01T00:00:00Z",
				"tool_input":{"cmd":%q},"tool_response":%q,"exit_code":%s%s}`, project.Aliases[0], tc.name, tc.tool, tc.command, strings.Repeat("z", 4000), tc.exit, tc.extra)
			_, err := hooks.Handle(t.Context(), hooks.HostCodex, hooks.PostToolUse, []byte(wire), cfg)
			must(t, err)
			if tc.name == "normal-kept" {
				wantHTTP = 200
				_, err = hooks.Handle(t.Context(), hooks.HostCodex, hooks.PostToolUse, []byte(wire), cfg)
				must(t, err)
			}
			if tc.accept {
				var status string
				var size int
				must(t, store.DB().QueryRowContext(t.Context(), `SELECT json_extract(payload_json,'$.content.status'),
					length(json_extract(payload_json,'$.content.method_return_value')) FROM capture_messages WHERE id=?`, id).Scan(&status, &size))
				if status != tc.status || size <= 1024 {
					t.Fatalf("status=%q retained=%d", status, size)
				}
			}
		})
	}
}

func TestAntigravityGoHookPreservesPreProjectionEvidence(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	agent, err := store.GetAgent(t.Context(), "agent")
	must(t, err)
	agent.Kind = hooks.HostAntigravity
	must(t, store.UpsertAgent(t.Context(), agent))
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	for _, tc := range []struct {
		name, command, extra, status string
		code, http                   int
		ambiguous                    bool
	}{
		{"secondary-failure", "cat missing", `,"method_return_value":{},"result":{"exitCode":2}`, "error", 2, 202, false},
		{"secondary-grep", "grep foo a.go", `,"method_return_value":{},"result":{"exitCode":1}`, "", 1, 200, false},
		{"native-command-conflict", "cat a", fmt.Sprintf(`,"toolCall":{"args":{"CommandLine":"go test"}},"method_return_value":%q,"result":{"exitCode":0}`, strings.Repeat("x", 4000)), "success", 0, 202, true},
		{"native-command-input-conflict", "cat a", fmt.Sprintf(`,"toolCall":{"args":{"CommandLine":"go test"}},"method_return_value":%q,"result":{"exitCode":0}`, strings.Repeat("x", 4000)), "success", 0, 202, true},
		{"native-command-read", "", `,"toolCall":{"args":{"CommandLine":"cat a"}},"result":{"exitCode":0}`, "", 0, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
				var wire captureRequest
				body, err := io.ReadAll(req.Body)
				must(t, err)
				must(t, json.Unmarshal(body, &wire))
				req.Body = io.NopCloser(bytes.NewReader(body))
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				got := decodeResponse[map[string]any](t, rec)
				if rec.Code != tc.http || got["accepted"] != (tc.http == 202) {
					t.Fatalf("HTTP %d: %v", rec.Code, got)
				}
				o := wire.TraceObservation
				if tc.name == "secondary-grep" && decodeTraceContainer(string(wire.Content)).(map[string]any)["status"] != "success" {
					t.Fatal("hook did not apply the unambiguous grep exit-1 exception")
				}
				if o == nil || o.Ambiguous != tc.ambiguous || o.ExitCode == nil || int(*o.ExitCode) != tc.code {
					t.Fatalf("observation: %+v", o)
				}
				if tc.http == 200 {
					if got["status"] != string(traceSkipLowSignal) {
						t.Fatalf("skip: %v", got)
					}
				} else {
					var status string
					var exit, retained int
					must(t, store.DB().QueryRowContext(t.Context(), `SELECT json_extract(payload_json,'$.content.status'),
						json_extract(payload_json,'$.content.exit_code'),length(json_extract(payload_json,'$.content.method_return_value'))
						FROM capture_messages WHERE id=?`, got["inbox_id"]).Scan(&status, &exit, &retained))
					if status != tc.status || exit != tc.code || tc.ambiguous && retained <= 1024 {
						t.Fatalf("status=%s exit=%d retained=%d", status, exit, retained)
					}
				}
				return rec.Result(), nil
			})}}
			wire := fmt.Sprintf(`{"cwd":%q,"session_id":%q,"tool_name":"run_command","tool_input":{"cmd":%q}%s}`, project.Aliases[0], tc.name, tc.command, tc.extra)
			if tc.name == "native-command-input-conflict" {
				wire = strings.Replace(wire, `"cmd":`, `"input":`, 1)
			}
			if tc.name == "native-command-read" {
				wire = strings.Replace(wire, `,"tool_input":{"cmd":""}`, "", 1)
			}
			_, err := hooks.Handle(t.Context(), hooks.HostAntigravity, hooks.PostToolUse, []byte(wire), cfg)
			must(t, err)
		})
	}
}

func TestTraceV1ReplayMatchesPreB02ExitProjectionHTTP(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	const previous = `{"project_id":"p","session_id":"pre-b02","message_id":"tool:fixed","kind":"capture_trace","trace_observation":{"evidence":"hook_event","call_id":"fixed"},"content":{"origin_function":"exec_command","method_params":{"command":"go test"},"method_return_value":{"exit_code":2.0,"stdout":"ok"},"status":"unknown","time":"2026-12-01T00:00:00Z"}}`
	first := agentRequest(t, s, "/ingest", previous, 202)
	id := first["inbox_id"].(string)
	// The current gateway adds normalized exit fields when seeding the old wire
	// projection. Restore the body the pre-B-02 gateway would have persisted.
	_, err = store.DB().ExecContext(t.Context(), `UPDATE conversation SET payload_json=
		json_remove(json_set(payload_json,'$.content.status','unknown'),'$.content.exit_code') WHERE id=?`, id)
	must(t, err)
	read := func() (string, string) {
		t.Helper()
		var hash, body string
		must(t, store.DB().QueryRowContext(t.Context(), `SELECT payload_sha256,payload_json FROM capture_messages WHERE id=?`, id).Scan(&hash, &body))
		return hash, body
	}
	oldHash, oldBody := read()
	const frozenDigest = "trace-v1:91ded226609640c42dbe6b6bf79de11c764a02e080c819a87f686c4267981e7c"
	if oldHash != frozenDigest {
		t.Fatalf("pre-B-02 digest changed: %s", oldHash)
	}
	wire := fmt.Sprintf(`{"cwd":%q,"session_id":"pre-b02","tool_name":"exec_command","tool_use_id":"fixed","time":"2026-12-01T00:00:00Z","tool_input":{"command":"go test"},"tool_response":{"exit_code":2.0,"stdout":"ok"}}`, project.Aliases[0])
	for _, tc := range []struct {
		name, old, new string
		code           int
	}{
		{"exact", "", "", 200}, {"command", "go test", "go vet", 409}, {"stdout", `"ok"`, `"changed"`, 409},
		{"exit", "2.0", "3.0", 409}, {"exit-spelling", "2.0", "2e0", 409}, {"timestamp", "00:00:00Z", "00:00:01Z", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				got := decodeResponse[map[string]any](t, rec)
				if rec.Code != tc.code || (tc.code == 200 && (got["deduplicated"] != true || got["inbox_id"] != id || got["capture_key"] != first["capture_key"])) {
					t.Fatalf("HTTP %d: %v", rec.Code, got)
				}
				return rec.Result(), nil
			})}}
			_, err := hooks.Handle(t.Context(), hooks.HostCodex, hooks.PostToolUse, []byte(strings.Replace(wire, tc.old, tc.new, 1)), cfg)
			if tc.code == 200 {
				must(t, err)
			} else if err == nil {
				t.Fatal("hook accepted changed event")
			}
		})
	}
	if hash, body := read(); hash != oldHash || body != oldBody || countRows(t, store, "capture_messages") != 1 {
		t.Fatal("replay changed stored receipt or body")
	}
}

func TestTraceLosslessExternalMetadataLegacyReplayHTTP(t *testing.T) {
	s, _, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const old = `{"project_id":"p","session_id":"legacy-number","message_id":"fixed","kind":"capture_trace","source_meta":{"external_metadata":{"ver":1}},"content":{"origin_function":"Bash","status":"success","method_params":{"command":"go test"},"result":"ok"}}`
	first := agentRequest(t, s, "/ingest", old, 202)
	replay := agentRequest(t, s, "/ingest", strings.Replace(old, `"ver":1`, `"ver":1.0`, 1), 200)
	if replay["inbox_id"] != first["inbox_id"] || replay["deduplicated"] != true {
		t.Fatalf("lost pre-upgrade receipt: %v", replay)
	}
}

func TestTraceExternalMetadataOverflowReachesEngine(t *testing.T) {
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	first := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"overflow","kind":"capture_trace","source_meta":{"external_metadata":{"huge":1e309}},"content":{"origin_function":"Bash","status":"success","method_params":{"command":"go test"},"result":"ok"}}`, 202)
	worked, err := s.Inbox().ProcessOnce(t.Context())
	must(t, err)
	item, err := store.GetInboxItem(t.Context(), first["inbox_id"].(string))
	must(t, err)
	if !worked || item.Status != "succeeded" || len(fake.ingest) != 1 || fake.ingest[0].SourceMeta.ExternalMetadata["huge"] != json.Number("1e309") {
		t.Fatalf("worked=%t state=%s deliveries=%v", worked, item.Status, fake.ingest)
	}
}

func TestTraceV1ReplayMatchesAdditionalHistoricalProjectionsHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, host, tool, identity, observation, result, status, event, change, digest string
		unkeyed                                                                        bool
	}{
		{"top-level-integer", hooks.HostCodex, "exec_command", `,"message_id":"tool:fixed"`,
			`,"call_id":"fixed","exit_code":2,"exit_evidence":{"event.exit_code":2}`, `{"exit_code":2.0,"stdout":"ok"}`, "error",
			`,"tool_use_id":"fixed","exit_code":2,"tool_response":{"exit_code":2.0,"stdout":"ok"}`, `"exit_code":3,"tool_response"`, "trace-v1:4fb9af435d89c0a38d3954825068136b4e6b81bf7b1b62ccf60a883087aa55fa", false},
		{"unkeyed", hooks.HostCodex, "exec_command", "", "", `{"exit_code":2.0,"stdout":"ok"}`, "unknown",
			`,"tool_response":{"exit_code":2.0,"stdout":"ok"}`, `"exit_code":3.0,"stdout"`, "trace-v1:24df3a02193c7c9c616fa0235139b8c34e872083406297b9892e58fd30f0f921", true},
		{"secondary-result", hooks.HostAntigravity, "run_command", `,"message_id":"tool:fixed"`,
			`,"call_id":"fixed"`, `{}`, "success", `,"tool_use_id":"fixed","method_return_value":{},"result":{"exitCode":2}`, `"exitCode":3`, "trace-v1:d2b9d9cdfc2e756ebd210a0f0caef5628c9530c48a99a71cd3789a37d129959a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, _ := testServer(t, nil)
			manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
			enableToolEvidence(t, store)
			agent, err := store.GetAgent(t.Context(), "agent")
			must(t, err)
			agent.Kind = tc.host
			must(t, store.UpsertAgent(t.Context(), agent))
			project, err := store.GetProject(t.Context(), "p")
			must(t, err)
			const ts = "2026-12-01T00:00:00Z"
			session := "historical"
			if tc.host == hooks.HostAntigravity {
				session = "antigravity-" + session
			}
			old := fmt.Sprintf(`{"project_id":"p","session_id":%q%s,"kind":"capture_trace","trace_observation":{"evidence":"hook_event"%s},"content":{"origin_function":%q,"method_params":{"command":"go test"},"method_return_value":%s,"status":%q,"time":%q}}`,
				session, tc.identity, tc.observation, tc.tool, tc.result, tc.status, ts)
			first := agentRequest(t, s, "/ingest", old, 202)
			id := first["inbox_id"].(string)
			if tc.unkeyed {
				_, err := store.DB().ExecContext(t.Context(), `UPDATE conversation SET payload_json=
					json_remove(json_set(payload_json,'$.content.status','unknown'),'$.content.exit_code') WHERE id=?`, id)
				must(t, err)
			}
			read := func() (string, string) {
				t.Helper()
				var hash, payload string
				must(t, store.DB().QueryRowContext(t.Context(), `SELECT payload_sha256,payload_json FROM capture_messages WHERE id=?`, id).Scan(&hash, &payload))
				return hash, payload
			}
			oldHash, oldBody := read()
			if oldHash != tc.digest {
				t.Fatalf("historical projection digest = %s, want %s", oldHash, tc.digest)
			}
			wire := fmt.Sprintf(`{"cwd":%q,"session_id":"historical","tool_name":%q,"time":%q,"tool_input":{"command":"go test"}%s}`, project.Aliases[0], tc.tool, ts, tc.event)
			replay := func(wire string, want int) {
				t.Helper()
				cfg := hooks.Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: testAgent, HTTPClient: &http.Client{Transport: connectionTestTransport(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(wire, `"tool_use_id":"changed-id"`) {
						// Hold the receipt key fixed while changing the call ID.
						raw, err := io.ReadAll(req.Body)
						must(t, err)
						body := bytes.Replace(raw, []byte(`"message_id":"tool:changed-id"`), []byte(`"message_id":"tool:fixed"`), 1)
						if bytes.Equal(raw, body) {
							t.Fatal("hook did not forward the changed call ID")
						}
						req.Body = io.NopCloser(bytes.NewReader(body))
					}
					rec := httptest.NewRecorder()
					s.Handler().ServeHTTP(rec, req)
					got := decodeResponse[map[string]any](t, rec)
					if rec.Code != want || want == 200 && (got["deduplicated"] != true || got["inbox_id"] != id || got["capture_key"] != first["capture_key"]) ||
						want == 202 && got["inbox_id"] == id {
						t.Errorf("HTTP %d: %v, want %d", rec.Code, got, want)
					}
					return rec.Result(), nil
				})}}
				_, err := hooks.Handle(t.Context(), tc.host, hooks.PostToolUse, []byte(wire), cfg)
				if want == 409 {
					if err == nil {
						t.Error("hook accepted conflicting replay")
					}
				} else {
					must(t, err)
				}
			}
			replay(wire, 200)
			if countRows(t, store, "capture_messages") != 1 {
				t.Error("exact replay inserted a duplicate")
			}
			want := 409
			if tc.unkeyed {
				want = 202
			}
			n := strings.Index(tc.change, ":")
			suffix := tc.change[n+1:]
			original := tc.change[:n+1] + "2" + suffix[1:]
			replay(strings.Replace(wire, original, tc.change, 1), want)
			if !tc.unkeyed {
				replay(strings.Replace(wire, "go test", "go vet", 1), 409)
				replay(strings.Replace(wire, tc.result, `{"stdout":"changed"}`, 1), 409)
				replay(strings.Replace(wire, ts, "2026-12-01T00:00:01Z", 1), 409)
				replay(strings.Replace(wire, `"tool_use_id":"fixed"`, `"tool_use_id":"changed-id"`, 1), 409)
			}
			wantRows := 1
			if tc.unkeyed {
				wantRows = 2
			}
			if got := countRows(t, store, "capture_messages"); got != wantRows {
				t.Errorf("capture rows = %d, want %d", got, wantRows)
			}
			if hash, body := read(); hash != oldHash || body != oldBody {
				t.Fatal("replay changed original receipt digest or body")
			}
		})
	}
}
