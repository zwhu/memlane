package gateway

import (
	"bytes"
	"context"
	"database/sql"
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
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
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
	requireCode(t, request(t, s, "GET", "/api/health", "", map[string]string{"Origin": "null", "Authorization": "Bearer " + testManagement}, 403), "browser_origin_rejected")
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
	grantTestProject(t, s, domain.AccessMaintain)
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
	if n := countRows(t, store, "messages"); n != 2 {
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
	if countRows(t, store, "messages") != 0 {
		t.Fatal("protected ingest persisted capture data")
	}
}

func insertTamperedProtectedProjectACL(t *testing.T, store *domain.Store, projectID string) {
	t.Helper()
	_, err := store.DB().ExecContext(t.Context(), `INSERT OR REPLACE INTO acl_overrides(target_kind,target_id,agent_id,access,capture,created_at,updated_at)
		VALUES('project',?,'agent','maintain',1,'','')`, projectID)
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
	manage(t, s, "PUT", "/api/projects/p/overrides", `{"agent_id":"agent","access":"read"}`, 200)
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
	if countTestOperations(t, store, "recall_event") != 1 || countTestRecallHits(t, store) != 2 {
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
	grantTestProject(t, s, domain.AccessMaintain)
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
			body := fmt.Sprintf(`{"project_id":"p","session_id":%q,"content":%s,"source_meta":{"context_date":%q}}`, tc.name, tc.content, tc.sourceDate)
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

func TestInboxFailureAndRetry(t *testing.T) {
	s, store, fake := testServer(t, func(c *Config) { c.OutputLanguage = "fr" })
	grantTestProject(t, s, domain.AccessMaintain)
	fake.extractErr = errors.New("extract rejected Authorization: Bearer confidential-secret")
	capture := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s","message_id":"m","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	id := capture["inbox_id"].(string)
	processExpectedInboxWork(t, s)

	ctx := t.Context()
	before, err := store.GetCaptureTaskDetail(ctx, id)
	must(t, err)
	if before.ExtractWorkPhase != "failed_permanent" || !before.HasReceipt || before.Receipt.Status != "saved" || before.Receipt.EntryID == "" {
		t.Fatalf("failed extraction lost its saved capture: %+v", before)
	}
	summary := manageJSON[projectView](t, s, "GET", "/api/projects/p", "", http.StatusOK).Inbox
	if len(summary.RecentFailures) != 1 || summary.RecentFailures[0].ID != id ||
		summary.RecentFailures[0].ErrorCode != "processing_failed" || strings.Contains(fmt.Sprint(summary), "confidential-secret") {
		t.Fatalf("failed extraction lacks safe diagnostics: %+v", summary)
	}

	fake.extractErr = nil
	for _, want := range []float64{1, 0} {
		got := manageJSON[map[string]any](t, s, "POST", "/api/projects/p/retry", "", http.StatusOK)
		requireJSONFields(t, got, map[string]any{"retried_count": want})
	}
	processExpectedInboxWork(t, s)
	after, err := store.GetCaptureTaskDetail(ctx, id)
	must(t, err)
	if !after.HasReceipt || after.Receipt.Status != "saved" || after.Receipt.EntryID != before.Receipt.EntryID ||
		after.ExtractWorkPhase != "reviewed_empty" || after.Item.Status != "succeeded" || after.Item.LastError != "" {
		t.Fatalf("retry changed the receipt or failed to settle: before=%+v after=%+v", before, after)
	}
	if !slices.Equal(fake.calls, []string{"ingest", "extract", "extract"}) || len(fake.extract) != 2 {
		t.Fatalf("retry redelivered the capture or skipped extraction: %v", fake.calls)
	}
	for _, req := range fake.extract {
		if req.OutputLanguage != "fr" || !slices.Equal(req.SessionIDs, []string{"s"}) {
			t.Fatalf("wrong retry session or language: %+v", req)
		}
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
		must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE messages SET capture_phase='failed' WHERE task_id=?`, item.ID)
			return err
		}))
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
	grantTestProject(t, s, domain.AccessMaintain)
	var group sync.WaitGroup
	ctx := context.Background()
	s.Inbox().Start(ctx)
	for range 12 {
		group.Go(func() {
			req := newCaptureTestRequest()
			recorder := recordTestRequest(s.Handler(), req)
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
	grantTestProject(t, s, domain.AccessMaintain)

	recorder := recordTestRequest(s.Handler(), newCaptureTestRequest())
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
	enableToolEvidence(t, store)
	ctx := context.Background()
	grantTestProject(t, s, domain.AccessMaintain)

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
		"content":{"origin_function":"Bash","method_params":{"command":"go test"}},
		"source_meta":{"external_metadata":{"parent_session_id":"parent-2","subagent_role":"worker"}}
	}`, http.StatusAccepted)

	// 4. Self-parent (even with subagent_role) is ignored cleanly without failing /ingest or leaking role.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"self-loop","parent_session_id":"self-loop","subagent_role":"bogus",
		"message_id":"m4","kind":"capture_trace","content":{"origin_function":"Edit"}
	}`, http.StatusAccepted)

	sessions, err := store.ListCatalogSessions(ctx, "ds", 20)
	must(t, err)
	byID := map[string]domain.CatalogSession{}
	for _, s := range sessions {
		if s.ParentSessionID != "" {
			byID[s.SessionID] = s
		}
	}
	if len(byID) != 2 {
		t.Fatalf("session relations = %+v, want 2", byID)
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
	grantTestProject(t, s, domain.AccessMaintain)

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

func TestMissingCodexModelOffersManualChange(t *testing.T) {
	ctx := t.Context()
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
	before, err := store.GetGenerationState(ctx)
	must(t, err)
	fake.extractErr = &engine.EngineError{StatusCode: http.StatusBadGateway, Code: "codex_model_unavailable"}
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
	const internal = "extract inbox: HTTP 500: engine_internal_error: engine runner internal error"
	for _, tc := range []struct{ raw, wantCode, wantSummary string }{
		{internal + " (fd_limit_exceeded)", "engine_internal_error", "记忆提炼内部出错（文件句柄不足）"},
		{internal + " (graph_wal_corrupted)", "engine_internal_error", "记忆提炼内部出错（图谱存储日志损坏）"},
		{internal + " (graph_db_size_limit)", "engine_internal_error", "记忆提炼内部出错（图谱缓存空间达到上限）"},
		{internal + " (vector_store_error)", "engine_internal_error", "记忆提炼内部出错（本地存储异常）"},
		{internal + " (database_locked)", "engine_internal_error", "记忆提炼内部出错（本地存储被占用）"},
		{internal + " (disk_full)", "engine_internal_error", "记忆提炼内部出错（磁盘空间不足）"},
		{internal + "", "engine_internal_error", "记忆提炼内部出错"},
		{"extract inbox: HTTP 500: unavailable: engine runner rejected the request", "engine_internal_error", "记忆提炼内部出错"},
		{"extract inbox: HTTP 503: official_extract_failed: engine runner rejected the request", "official_extract_failed", "记忆提炼失败，原因未记录"},
		{"extract inbox: HTTP 502: unavailable: engine runner rejected the request", "engine_unavailable", "提炼服务暂时无法连接"},
		{"extract inbox: HTTP 503: unavailable: engine runner rejected the request", "engine_unavailable", "提炼服务暂时无法连接"},
	} {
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
	mu          sync.Mutex
	extractHook func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
}

func (h *hybridRecallTestEngine) Search(ctx context.Context, in engine.SearchRequest) (engine.SearchResult, error) {
	return h.fakeEngine.Search(ctx, in)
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
	grantTestProject(t, s, domain.AccessRead)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	// Invalid/retired mode or purpose rejected with 400 before hitting engine.
	for _, badMode := range []string{"bogus", "graph", "hybrid"} {
		requireCode(t, request(t, s, "POST", "/recall", fmt.Sprintf(`{"project_id":"p","query":"q","mode":%q}`, badMode),
			map[string]string{"X-Api-Key": testAgent}, 400), "invalid_recall")
	}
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
		{DatasetID: "ds", DocumentID: "distilled-1", SessionID: "sess-9", Title: "WAL rule", Snippet: "Always set PRAGMA journal_size_limit on SQLite WAL.", Metadata: map[string]any{"lesson_type": "convention", "effective_date": "2026-12-01"}},
		{DatasetID: "common", DocumentID: "common-1", Title: "General Go tip", Snippet: "Prefer concise error messages."},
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
	if primaryReq.Mode != engine.SearchModeChunks {
		t.Fatalf("default mode = %q, want chunks", primaryReq.Mode)
	}
	if primaryReq.Filters.IncludeSessionContext ||
		!slices.Equal(primaryReq.Filters.NodeSets, []string{"session_learnings", "user_context"}) {
		t.Fatalf("unexpected search filters: %+v", primaryReq.Filters)
	}

	// Verify response omits retired graph/mode fields and returns ACL-filtered hits.
	for _, retired := range []string{"mode", "degraded_to_chunks", "graph_context"} {
		if _, present := out[retired]; present {
			t.Fatalf("response should omit retired field %q: %+v", retired, out)
		}
	}
	rawHits := out["hits"].([]any)
	hitIDs := make([]string, 0, len(rawHits))
	for _, item := range rawHits {
		hitIDs = append(hitIDs, item.(map[string]any)["document_id"].(string))
	}
	if !slices.Equal(hitIDs, []string{"prefix-ok", "distilled-1", "common-1"}) {
		t.Fatalf("filtered hit IDs = %v, want [prefix-ok distilled-1 common-1]", hitIDs)
	}

	// Verify rendered Markdown context provenance, self-filtering, and section ordering.
	contextText := out["context"].(string)
	for _, absent := range []string{
		"classified", "current question", "Echoed learning",
	} {
		if strings.Contains(contextText, absent) {
			t.Fatalf("context should not contain %q:\n%s", absent, contextText)
		}
	}
	for _, want := range []string{
		"## Project Memories",
		"[mem:distilled-1 | session:sess-9 | date:2026-12-01] **WAL rule**",
		"## Project Transcripts",
		"keep prefix neighbor",
		"## Common Reference",
		"Project conventions take precedence over common reference.",
		"[mem:common-1] **General Go tip**",
	} {
		if !strings.Contains(contextText, want) {
			t.Fatalf("context missing %q:\n%s", want, contextText)
		}
	}
	orderMarkers := []string{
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
	if countTestRecallHits(t, store) != 3 {
		t.Fatalf("recall_hits = %d, want 3", countTestRecallHits(t, store))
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

func TestL1DualGatedZeroHitNavigationHint(t *testing.T) {
	var mu sync.Mutex
	var searchReqs []engine.SearchRequest
	var probeHits []engine.SearchHit
	s, _, _ := testServer(t, func(cfg *Config) {
		base := cfg.Engine.(*fakeEngine)
		cfg.Engine = &l1ProbeTestEngine{
			fakeEngine: base,
			onSearch: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				mu.Lock()
				searchReqs = append(searchReqs, req)
				hits := slices.Clone(probeHits)
				mu.Unlock()
				if req.Filters.StrictHookRelevance {
					return engine.SearchResult{OK: true}, nil
				}
				return engine.SearchResult{OK: true, Hits: hits}, nil
			},
		}
	})
	grantTestProject(t, s, domain.AccessRead)

	// 1. Ordinary coding prompt (no history cue) -> 0 bytes, no Gate 2 probe.
	probeHits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "mem-1", Title: "Candidate", Snippet: "Body"}}
	out := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-coding","query":"refactor http handler timeout","channel":"automatic"}`, 200)
	if out["context"] != "" || len(searchReqs) != 1 {
		t.Fatalf("ordinary coding prompt: context=%q reqs=%d, want empty context and 1 req", out["context"], len(searchReqs))
	}

	// 2. Historical prompt with 0 lexical candidates on Gate 2 -> 0 bytes.
	searchReqs = nil
	probeHits = nil
	out = agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-empty","query":"为什么之前决定放弃 Graph?","channel":"automatic"}`, 200)
	if out["context"] != "" || len(searchReqs) != 2 || searchReqs[1].Filters.StrictHookRelevance || searchReqs[1].Limit < 5 {
		t.Fatalf("empty Gate 2 probe: context=%q reqs=%+v", out["context"], searchReqs)
	}

	// 3. Historical prompt where only current-session native hit exists -> filtered by hit.SessionID -> 0 bytes.
	searchReqs = nil
	probeHits = []engine.SearchHit{{
		DatasetID:  "ds",
		DocumentID: "rawqa:e1",
		SessionID:  "s-self",
		SourceType: engine.SearchSourceRawQA,
		NativeKind: "qa",
		Title:      "Current Q&A",
		Snippet:    "## Question\n\n上次排查的根因是什么?\n\n## Answer\n\n还在排查中",
		Metadata:   map[string]any{"native_kind": "qa"},
	}}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-self","query":"上次排查的根因是什么?","channel":"automatic"}`, 200)
	if out["context"] != "" {
		t.Fatalf("current-session-only native probe should stay silent, got %q", out["context"])
	}

	// 4. Rank-1 current-session native hit + rank-2 prior-session native hit -> rank-2 survives filter and emits hint.
	searchReqs = nil
	probeHits = []engine.SearchHit{
		{
			DatasetID:  "ds",
			DocumentID: "rawqa:e-curr",
			SessionID:  "s-curr",
			SourceType: engine.SearchSourceRawQA,
			NativeKind: "qa",
			Title:      "Current Q&A",
			Snippet:    "## Question\n\n为什么之前决定放弃 Graph?\n\n## Answer\n\n刚问的",
			Metadata:   map[string]any{"native_kind": "qa"},
			Score:      9.5,
		},
		{
			DatasetID:  "ds",
			DocumentID: "rawqa:e-prior",
			SessionID:  "s-prior",
			SourceType: engine.SearchSourceRawQA,
			NativeKind: "qa",
			Title:      "Prior Q&A",
			Snippet:    "## Question\n\n为什么决定放弃 Graph?\n\n## Answer\n\n单二进制纯 FTS5 更稳",
			Metadata:   map[string]any{"native_kind": "qa"},
			Score:      5.0,
		},
	}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-curr","query":"为什么之前决定放弃 Graph?","channel":"automatic"}`, 200)
	if out["context"] != l1ZeroHitRecallHint || len(out["hits"].([]any)) != 0 || out["event_id"] != "" {
		t.Fatalf("rank-2 prior-session probe = %+v, want hint %q", out, l1ZeroHitRecallHint)
	}

	// 5. Historical prompt with >=1 external lexical candidate -> concise 1-line hint.
	searchReqs = nil
	probeHits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "mem-hist", SessionID: "s-old", Title: "Past decision", Snippet: "Chose FTS5"}}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-hit","query":"why did we choose FTS5 in an earlier session?","channel":"automatic"}`, 200)
	if out["context"] != l1ZeroHitRecallHint || len(out["hits"].([]any)) != 0 || out["event_id"] != "" {
		t.Fatalf("dual-gated hint response = %+v, want hint %q", out, l1ZeroHitRecallHint)
	}
}

type l1ProbeTestEngine struct {
	*fakeEngine
	onSearch func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
}

func (e *l1ProbeTestEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	return e.onSearch(ctx, req)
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

	normal := recall.FormatContext(hits, recall.FormatOptions{
		CommonDatasetID: "common",
		SessionID:       "sess-now",
		Purpose:         "",
	})
	if utf8.RuneCountInString(normal) > recall.DefaultContextMaxChars {
		t.Fatalf("context exceeded budget: %d > %d", utf8.RuneCountInString(normal), recall.DefaultContextMaxChars)
	}
	if !utf8.ValidString(normal) {
		t.Fatal("truncated UTF-8 context became invalid")
	}
	if strings.Contains(normal, "active turn") {
		t.Fatalf("normal recall should exclude current-session hit:\n%s", normal)
	}
	// Each passage must be capped at <= 1200 runes.
	for _, line := range strings.Split(normal, "\n") {
		if strings.Contains(line, "**Distilled ") && utf8.RuneCountInString(line) > recall.DefaultPassageMaxChars {
			t.Fatalf("passage exceeded %d runes: %d", recall.DefaultPassageMaxChars, utf8.RuneCountInString(line))
		}
	}

	precompact := recall.FormatContext(hits[:2], recall.FormatOptions{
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

	grantTestProject(t, s, domain.AccessMaintain)

	// Empty query with precompact / compact_restore and no prior prompt returns clean 200 without calling engine.
	for _, purpose := range []string{"precompact", "compact_restore"} {
		out := agentRequest(t, s, "/recall", fmt.Sprintf(`{"project_id":"p","session_id":"s-empty","purpose":%q}`, purpose), 200)
		if out["ok"] != true || out["event_id"] != "" || out["context"] != "" || len(out["hits"].([]any)) != 0 {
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

func TestRecallSessionOwnershipACLAndPromptScopeIsolation(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &hybridRecallTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	enableToolEvidence(t, store)
	ctx := context.Background()

	// Give agent a PrincipalID to prove unchecked principalID fallback is removed.
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	agent.PrincipalID = "11111111-1111-4111-8111-111111111111"
	must(t, store.UpsertAgent(ctx, agent))

	// Project B is unauthorized for agent; project C is authorized.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "proj-b", Name: "ProjB", DatasetID: "ds-b"}))
	must(t, store.UpsertProject(ctx, domain.Project{ID: "proj-c", Name: "ProjC", DatasetID: "ds-c", AutoCapture: true}))
	grantTestProject(t, s, domain.AccessMaintain)
	manage(t, s, "PUT", "/api/projects/proj-c/acl/agent", `{"access":"maintain"}`, 200)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	// Seed catalog_sessions for unauthorized project B and archived session for authorized project p.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds-b", SessionID: "sess-b", UserID: "u-owner", SortTSDescKey: -20, IsTopLevel: true,
	}))
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "k-sess-p-cat", UserID: agent.PrincipalID, DatasetID: "ds",
			SessionID: "sess-p-cat", MessageID: "m-p-cat", PayloadSHA256: "h-p-cat",
			EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "ib-p-cat", ProjectID: "p", DatasetID: "ds", AgentID: "agent",
			SessionID: "sess-p-cat", MessageID: "m-p-cat", CaptureKey: "k-sess-p-cat",
			Kind: "capture_qa", PayloadJSON: `{"question":"archived project p prompt","answer":"archived answer"}`,
		},
		Archive: &domain.CaptureArchiveInput{EventAt: domain.NowUTCMicro(), DeliveryPurpose: "qa"},
	})
	must(t, err)
	// Seed session_binding for authorized project p (no catalog_sessions row yet).
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "sess-p-bound"), "p", 100))

	// 1. Forged session_id belonging to unauthorized project B must NOT enable IncludeSessionContext or store prompt.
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
	if len(fake.search) != afterForged || forgedCompact["context"] != "" || len(forgedCompact["hits"].([]any)) != 0 {
		t.Fatalf("forged project-B compact_restore leaked history or ran search: searches=%d out=%+v", len(fake.search), forgedCompact)
	}

	// 2. Unbound/unknown session_id (even with PrincipalID set) must NOT enable IncludeSessionContext.
	unknownCompact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-unknown","purpose":"precompact","include_session_context":true}`, 200)
	if len(fake.search) != afterForged || unknownCompact["context"] != "" {
		t.Fatalf("unbound session ran compact search: searches=%d out=%+v", len(fake.search), unknownCompact)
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

	// 4. Authorized archived session resolves query and recent context from archived messages without double-injecting engine session context.
	beforeCat := len(fake.search)
	catCompact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-p-cat","purpose":"compact_restore","include_session_context":true}`, 200)
	var sawCatPrimary bool
	for _, sr := range fake.search[beforeCat:] {
		if len(sr.Scopes) == 1 && sr.Scopes[0].DatasetID == "ds" &&
			!sr.Filters.IncludeSessionContext && sr.Query == "archived project p prompt" {
			sawCatPrimary = true
		}
	}
	if len(fake.search) != beforeCat+2 || !sawCatPrimary || !strings.Contains(catCompact["context"].(string), "archived project p prompt") {
		t.Fatalf("archived authorized compact_restore failed: search=%+v compact=%+v", fake.search[beforeCat:], catCompact)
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
		"content":{"origin_function":"Bash","method_params":{"command":"go test"}}
	}`, 202)
	beforeAttack := len(fake.search)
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
	if len(fake.search) != afterAttack || attackCompact["context"] != "" {
		t.Fatalf("two-step compact_restore bypass leaked history/prompt: searches=%d out=%+v", len(fake.search), attackCompact)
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

func TestSessionEndUnifiedContract(t *testing.T) {
	s, _, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = time.Hour })
	const endPath = "/session-end"
	const end = `{"project_id":"p","session_id":" s "}`
	denied := agentRequest(t, s, endPath, `{"project_id":"missing","session_id":"s"}`, http.StatusForbidden)
	if denied["error"] != "project_access_denied" {
		t.Fatalf("unmanaged project response = %+v", denied)
	}
	grantTestProject(t, s, domain.AccessRead)
	denied = agentRequest(t, s, endPath, end, http.StatusForbidden)
	if denied["error"] != "dataset_write_denied" {
		t.Fatalf("read-only response = %+v", denied)
	}
	grantTestProject(t, s, domain.AccessMaintain)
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
	ctx := t.Context()
	enableToolEvidence(t, store)
	for _, tc := range []struct {
		body, code string
		headers    map[string]string
		status     int
	}{
		{`{"project_id":"p","session_id":"s1"}`, "unauthorized", nil, 401},
		{`{"project_id":"p","session_id":"  "}`, "invalid_session_end", map[string]string{"X-Api-Key": testAgent}, 400},
	} {
		requireCode(t, request(t, s, http.MethodPost, "/session-end", tc.body, tc.headers, tc.status), tc.code)
	}

	manage(t, s, "POST", "/api/projects", `{"id":"prot","name":"ml-user-profiles","dataset_name":"ml-user-profiles","dataset_id":"prot-ds"}`, 201)
	requireCode(t, manage(t, s, "PUT", "/api/projects/prot/acl/agent",
		`{"access":"maintain","capture":true}`, http.StatusForbidden), "project_protected")
	insertTamperedProtectedProjectACL(t, store, "prot")
	requireJSONFields(t, agentRequest(t, s, "/session-end", `{"project_id":"prot","session_id":"s1"}`, 403),
		map[string]any{"error": "project_protected"})

	grantTestProject(t, s, domain.AccessMaintain)
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":false}`, 200)
	requireJSONFields(t, agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-empty","mode":"manual"}`, 202),
		map[string]any{"ok": true, "queued": false, "session_id": "s-empty"})
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":true}`, 200)

	const end = `{"project_id":"p","session_id":"s-flush","host":"codex"}`
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-flush","query":"trace session prompt"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-flush","message_id":"trace-1","kind":"capture_trace",
    "content":{"origin_function":"apply_patch","method_params":{"path":"a.go"}}}`, 202)
	processExpectedInboxWork(t, s)
	requireJSONFields(t, agentRequest(t, s, "/session-end", end, 202), map[string]any{"queued": false})
	if worked, err := s.Inbox().ProcessOnce(ctx); err != nil || worked || len(fake.extract) != 0 {
		t.Fatalf("trace without a completed turn triggered extraction: worked=%v err=%v calls=%v", worked, err, fake.extract)
	}

	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"s-flush","query":"completed turn prompt"}`, 200)
	captureCompletedQA(t, s, "p", "s-flush", "qa-final")
	processExpectedInboxWork(t, s)
	requireJSONFields(t, agentRequest(t, s, "/session-end", end, 202),
		map[string]any{"ok": true, "queued": true, "project_id": "p", "dataset_id": "ds", "session_id": "s-flush"})
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || !slices.Equal(fake.extract[0].SessionIDs, []string{"s-flush"}) || fake.extract[0].Scope.DatasetID != "ds" {
		t.Fatalf("session-end extract calls = %+v", fake.extract)
	}

	// Verify Stop cancels an in-flight blocked session-end flush cleanly with zero goroutine leaks.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-cancel","message_id":"trace-cancel","kind":"capture_trace",
		"content":{"origin_function":"Bash","method_params":{"command":"go test"}}
	}`, 202)
	processExpectedInboxWork(t, s)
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
}

func TestTraceRetentionUnkeyedResponsesDoNotMergeAfterCropping(t *testing.T) {
	s, store, _ := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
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
	grantTestProject(t, server, domain.AccessMaintain)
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
		must(t, store.DB().QueryRowContext(ctx, `SELECT payload_json FROM messages WHERE kind='capture_trace' AND session_id=?`, session).Scan(&payload))
		var wrapper struct {
			Content map[string]any `json:"content"`
		}
		must(t, json.Unmarshal([]byte(payload), &wrapper))
		result := wrapper.Content["method_return_value"].(string)
		if wrapper.Content["status"] != want || strings.Contains(result, "to omit") || !strings.Contains(result, "⟦omitted") ||
			tracepolicy.JSONSize(map[string]any{"method_return_value": result}) > 1024 {
			t.Fatalf("%s lost status or retention", session)
		}
	}
	if reads := countTestQuery(t, store, "SELECT COUNT(*) FROM memories WHERE kind='file'"); reads != 0 {
		t.Fatalf("Pi explicit success materialized %d file rows", reads)
	}
}

func TestTraceOutcomePrivacyIncludesNormalizedAndDecodedText(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	grantTestProject(t, s, domain.AccessMaintain)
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
				original := decodeTestJSON[struct{ Content map[string]any }](t, []byte(body))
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
			rec := recordTestRequest(s.Handler(), req)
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
	if filters != 5 || countRows(t, store, "messages") != 0 || countTestQuery(t, store, "SELECT COUNT(*) FROM memories WHERE kind='file'") != 0 || worked || len(fake.ingest) != 0 {
		t.Fatalf("filter count=%d, worker ran=%t, deliveries=%d", filters, worked, len(fake.ingest))
	}
}

func TestTraceOutcomeDecodedPatchCannotBypassSensitiveReadPath(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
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
	must(t, store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&archives))
	if countRows(t, store, "messages") != 0 || archives != 0 || worked || len(fake.ingest) != 0 {
		t.Fatalf("filtered trace reached storage or delivery: worked=%t deliveries=%d", worked, len(fake.ingest))
	}
	body := fmt.Sprintf(`{"project_id":"p","session_id":"pure-patch","kind":"capture_trace","mode":"manual","content":{"origin_function":"Bash","command":%q}}`, benign)
	if got := agentRequest(t, s, "/ingest", body, 202); got["accepted"] != true {
		t.Fatalf("pure benign patch was filtered: %v", got)
	}
}

func TestTraceOutcomeExplicitTopLevelCommandWinsOverStringInput(t *testing.T) {
	s, store, _ := testServer(t, nil)
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	body := fmt.Sprintf(`{"project_id":"p","workspace":%q,"session_id":"cat-error","kind":"capture_trace","trace_observation":{"evidence":"hook_event","exit_code":1},"content":{"origin_function":"Bash","status":"success","command":"cat README.md","input":"rg foo README.md","result":%q}}`, project.Aliases[0], strings.Repeat("x", 10000))
	reply := agentRequest(t, s, "/ingest", body, 202)
	item, err := store.GetInboxItem(t.Context(), reply["inbox_id"].(string))
	must(t, err)
	wrapper := decodeTestJSON[inboxPayload](t, []byte(item.PayloadJSON))
	content := tracepolicy.DecodeContainer(string(wrapper.Content)).(map[string]any)
	size := tracepolicy.JSONSize(map[string]any{"result": content["result"]})
	reads := countTestQuery(t, store, "SELECT COUNT(*) FROM memories WHERE kind='file'")
	if content["status"] != "error" || content["exit_code"] != json.Number("1") || size <= 2048 || size > 8192 || reads != 0 {
		t.Fatalf("cat exit 1 yielded status=%v exit=%v retained=%d file reads=%d", content["status"], content["exit_code"], size, reads)
	}
}

func TestTraceGoHookAmbiguitySurvivesProjection(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	s, store, _ := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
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
					rec := recordTestRequest(s.Handler(), req)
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
					length(json_extract(payload_json,'$.content.method_return_value')) FROM messages WHERE task_id=?`, id).Scan(&status, &size))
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
	grantTestProject(t, s, domain.AccessMaintain)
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
				rec := recordTestRequest(s.Handler(), req)
				got := decodeResponse[map[string]any](t, rec)
				if rec.Code != tc.http || got["accepted"] != (tc.http == 202) {
					t.Fatalf("HTTP %d: %v", rec.Code, got)
				}
				o := wire.TraceObservation
				if tc.name == "secondary-grep" && tracepolicy.DecodeContainer(string(wire.Content)).(map[string]any)["status"] != "success" {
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
						FROM messages WHERE task_id=?`, got["inbox_id"]).Scan(&status, &exit, &retained))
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

func TestTraceExternalMetadataOverflowReachesEngine(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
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

func TestUnassociatedWorkspaceDoesNotFallBackToSessionBinding(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	grantTestProject(t, s, domain.AccessMaintain)

	project, err := store.GetProject(ctx, "p")
	must(t, err)
	managedDir := project.Aliases[0]
	symManaged := filepath.Join(t.TempDir(), "managed-link")
	must(t, os.Symlink(managedDir, symManaged))
	unmanagedDir := t.TempDir()

	// Bind session "sess-switch" to project "p" via a legitimate ingest through the symlinked workspace.
	agentRequest(t, s, "/ingest", fmt.Sprintf(
		`{"workspace":%q,"session_id":"sess-switch","message_id":"m1","content":{"question":"q1","answer":"a1"}}`,
		symManaged), http.StatusAccepted)
	if n := countRows(t, store, "messages"); n != 1 {
		t.Fatalf("expected 1 message after symlinked ingest, got %d", n)
	}

	// Switching the same session into an unmanaged workspace MUST NOT fall back to project "p".
	agentRequest(t, s, "/ingest", fmt.Sprintf(
		`{"workspace":%q,"session_id":"sess-switch","message_id":"m2","content":{"question":"q2","answer":"a2"}}`,
		unmanagedDir), http.StatusForbidden)
	agentRequest(t, s, "/recall", fmt.Sprintf(
		`{"workspace":%q,"session_id":"sess-switch","query":"q1"}`,
		unmanagedDir), http.StatusForbidden)
	agentRequest(t, s, "/session-end", fmt.Sprintf(
		`{"workspace":%q,"session_id":"sess-switch"}`,
		unmanagedDir), http.StatusForbidden)
	if n := countRows(t, store, "messages"); n != 1 {
		t.Fatalf("unmanaged workspace leaked message into bound project: rows=%d", n)
	}

	// Omitting workspace completely still falls back to the active session_binding.
	agentRequest(t, s, "/ingest",
		`{"session_id":"sess-switch","message_id":"m3","content":{"question":"q3","answer":"a3"}}`,
		http.StatusAccepted)
	if n := countRows(t, store, "messages"); n != 2 {
		t.Fatalf("empty workspace session_binding fallback failed: rows=%d", n)
	}
}

func TestSubagentNonBTWArchiveOnlyEndToEnd(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.SessionExtractIdle = 30 * time.Minute
	})
	ctx := t.Context()
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)

	// 1. Parent session QA stays normal deferred qa.
	parentResp := agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"parent-1","message_id":"p-m1","content":{"question":"Parent question","answer":"Parent answer"}}`,
		http.StatusAccepted)
	if parentResp["delivery_purpose"] != "qa" || parentResp["status"] != "pending" {
		t.Fatalf("parent QA = %v", parentResp)
	}

	assertArchiveOnlyRow := func(t *testing.T, resp map[string]any) string {
		t.Helper()
		archiveID, _ := resp["archive_id"].(string)
		taskID, _ := resp["task_id"].(string)
		if resp["delivery_purpose"] != "archive_only" || resp["status"] != "archived_only" || archiveID == "" || taskID == "" {
			t.Fatalf("expected archive_only response, got %v", resp)
		}
		var purpose, capturePhase, extractPhase, readyAt, deferredSince string
		must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose, capture_phase, extract_phase, extract_ready_at,
			coalesce(json_extract(meta_json,'$.deferred_since'),'') FROM messages WHERE task_id=?`, taskID).
			Scan(&purpose, &capturePhase, &extractPhase, &readyAt, &deferredSince))
		if purpose != "archive_only" || capturePhase != "saved" || extractPhase != "not_required" || readyAt != "" || deferredSince != "" {
			t.Fatalf("archive_only DB row = purpose=%q capture=%q extract=%q ready=%q deferred_since=%q",
				purpose, capturePhase, extractPhase, readyAt, deferredSince)
		}
		return archiveID
	}

	// 2. Non-btw child sessions (wt-author QA+trace, aux_implement QA, parent-only QA).
	childWTQA1 := assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-wt","parent_session_id":"parent-1","subagent_role":"wt-author","message_id":"c-m1","content":{"question":"Implement gateway rule","answer":"Implemented archive_only"}}`,
		http.StatusAccepted))
	assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-wt","parent_session_id":"parent-1","subagent_role":"wt-author","kind":"capture_trace","message_id":"c-t1","content":{"origin_function":"Bash","status":"success","method_params":{"command":"go test ./core/..."},"result":"ok"}}`,
		http.StatusAccepted))
	assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-aux","parent_session_id":"parent-1","subagent_role":"aux_implement","message_id":"a-m1","content":{"question":"Aux task","answer":"Aux done"}}`,
		http.StatusAccepted))
	assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-parent-only","parent_session_id":"parent-1","message_id":"po-m1","content":{"question":"Parent-only task","answer":"Parent-only done"}}`,
		http.StatusAccepted))

	// 3. Subsequent automatic QA and trace on child-wt omitting parent_session_id and subagent_role inherit stored relation.
	assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-wt","message_id":"c-m2","content":{"question":"Follow-up check","answer":"All green"}}`,
		http.StatusAccepted))
	assertArchiveOnlyRow(t, agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"child-wt","kind":"capture_trace","message_id":"c-t2","content":{"origin_function":"edit_file","status":"success","method_params":{"Path":"hooks.go"},"result":"edited"}}`,
		http.StatusAccepted))

	// 4. Verify sessions summary & parent-child UI APIs (/api/raw-records & /api/raw-records/session-history).
	var parentID, role string
	var isTopLevel, qaCount, traceCount, parentChildCount int
	must(t, store.DB().QueryRowContext(ctx,
		`SELECT parent_session_id, subagent_role, is_top_level, qa_count, trace_count FROM sessions
		 WHERE dataset_id='ds' AND session_id='child-wt' AND agent_id='agent' AND user_id='agent'`).
		Scan(&parentID, &role, &isTopLevel, &qaCount, &traceCount))
	if parentID != "parent-1" || role != "wt-author" || isTopLevel != 0 || qaCount != 2 || traceCount != 2 {
		t.Fatalf("child-wt sessions row = parent=%q role=%q top=%d qa=%d trace=%d", parentID, role, isTopLevel, qaCount, traceCount)
	}
	must(t, store.DB().QueryRowContext(ctx,
		`SELECT child_count FROM sessions WHERE dataset_id='ds' AND session_id='parent-1' AND agent_id='agent' AND user_id='agent'`).
		Scan(&parentChildCount))
	if parentChildCount != 3 {
		t.Fatalf("parent-1 child_count = %d, want 3", parentChildCount)
	}

	rawResp := manageJSON[map[string]any](t, s, "GET", "/api/raw-records?project_id=p", "", http.StatusOK)
	rawItems, _ := rawResp["items"].([]any)
	var parentItem map[string]any
	for _, it := range rawItems {
		m, _ := it.(map[string]any)
		if m["session_id"] == "parent-1" {
			parentItem = m
			break
		}
	}
	if parentItem == nil {
		t.Fatalf("parent-1 missing from /api/raw-records: %v", rawItems)
	}
	preview, _ := parentItem["children_preview"].([]any)
	if len(preview) != 3 {
		t.Fatalf("parent-1 children_preview len = %d, want 3: %v", len(preview), preview)
	}

	parentHist := manageJSON[map[string]any](t, s, "GET",
		"/api/raw-records/session-history?dataset_id=ds&session_id=parent-1&agent_id=agent&user_id=agent", "", http.StatusOK)
	subagents, _ := parentHist["subagents"].([]any)
	if len(subagents) != 3 {
		t.Fatalf("parent-1 session-history subagents len = %d, want 3: %v", len(subagents), subagents)
	}
	childHist := manageJSON[map[string]any](t, s, "GET",
		"/api/raw-records/session-history?dataset_id=ds&session_id=child-wt&agent_id=agent&user_id=agent", "", http.StatusOK)
	childQAs, _ := childHist["qas"].([]any)
	childTraces, _ := childHist["traces"].([]any)
	if len(childQAs) != 2 || len(childTraces) != 2 {
		t.Fatalf("child-wt session-history qas=%d traces=%d, want 2 and 2", len(childQAs), len(childTraces))
	}

	agentObj, err := store.GetAgent(ctx, "agent")
	must(t, err)
	readback, err := s.ReadArchive(ctx, agentObj, mcp.ReadArchiveRequest{ProjectID: "p", SessionID: "child-wt", IncludeTraces: "full"})
	must(t, err)
	if len(readback.Messages) != 4 {
		t.Fatalf("ReadArchive child-wt = %d messages, want 4: %+v", len(readback.Messages), readback.Messages)
	}

	// 6. POST /session-end on non-btw child sessions triggers ZERO background extraction calls.
	for _, sid := range []string{"child-wt", "child-aux", "child-parent-only"} {
		agentRequest(t, s, "/session-end", fmt.Sprintf(`{"project_id":"p","session_id":%q}`, sid), http.StatusAccepted)
	}
	for range 10 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}
	if len(fake.extract) != 0 {
		t.Fatalf("non-btw child sessions triggered unexpected extraction: %+v", fake.extract)
	}

	// 7. /btw child session (including 2nd turn omitting subagent_role) stays qa/tool_evidence and extracts automatically.
	btwQA1 := agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"btw-1","parent_session_id":"parent-1","subagent_role":"btw","message_id":"b-m1","content":{"question":"Quick human side question","answer":"Side answer"}}`,
		http.StatusAccepted)
	if btwQA1["delivery_purpose"] != "qa" || btwQA1["status"] != "pending" {
		t.Fatalf("btw QA1 = %v", btwQA1)
	}
	btwTrace := agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"btw-1","parent_session_id":"parent-1","subagent_role":"btw","kind":"capture_trace","message_id":"b-t1","content":{"origin_function":"Bash","status":"success","method_params":{"command":"go test"},"result":"ok"}}`,
		http.StatusAccepted)
	if btwTrace["delivery_purpose"] != "tool_evidence" || btwTrace["status"] != "pending" {
		t.Fatalf("btw trace = %v", btwTrace)
	}
	btwQA2 := agentRequest(t, s, "/ingest",
		`{"project_id":"p","session_id":"btw-1","parent_session_id":"parent-1","message_id":"b-m2","content":{"question":"Second btw turn omitting role","answer":"Second side answer"}}`,
		http.StatusAccepted)
	if btwQA2["delivery_purpose"] != "qa" || btwQA2["status"] != "pending" {
		t.Fatalf("btw QA2 (omitting role) = %v", btwQA2)
	}
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"btw-1"}`, http.StatusAccepted)
	for range 10 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}
	if len(fake.extract) != 1 || !slices.Equal(fake.extract[0].SessionIDs, []string{"btw-1"}) {
		t.Fatalf("btw-1 automatic extraction = %+v, want 1 extract for btw-1", fake.extract)
	}

	// 8. Explicit MCP remember inside child-wt is NOT downgraded and saves/extracts normally.
	projectObj, err := store.GetProject(ctx, "p")
	must(t, err)
	beforeMCPExtracts := len(fake.extract)
	rememberRes, err := s.MCPRememberService().Remember(ctx, mcp.RememberRequest{
		Agent:          agentObj,
		Project:        projectObj,
		ReceiptUser:    agentObj.ID,
		SessionID:      "child-wt",
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "explicit-child-remember",
		Content:        json.RawMessage(`{"question":"Remember this explicit decision","answer":"Keep archive_only for subagents"}`),
	})
	must(t, err)
	if !rememberRes.Saved || rememberRes.TaskID == "" {
		t.Fatalf("explicit MCP remember inside child-wt = %+v", rememberRes)
	}
	var explicitPurpose string
	must(t, store.DB().QueryRowContext(ctx, `SELECT delivery_purpose FROM messages WHERE task_id=?`, rememberRes.TaskID).Scan(&explicitPurpose))
	if explicitPurpose != "qa" {
		t.Fatalf("explicit MCP remember delivery_purpose = %q, want qa", explicitPurpose)
	}
	for range 10 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}
	if len(fake.extract) != beforeMCPExtracts+1 || !slices.Equal(fake.extract[len(fake.extract)-1].SessionIDs, []string{"child-wt"}) {
		t.Fatalf("explicit MCP remember inside child-wt did not extract: %+v", fake.extract[beforeMCPExtracts:])
	}

	// 9. Manual UI single-QA extraction on an archive_only child QA extracts normally.
	beforeExtracts := len(fake.extract)
	manualResp := agentRequest(t, s, "/session-end",
		fmt.Sprintf(`{"project_id":"p","session_id":"child-wt","mode":"manual","archive_ids":[%q]}`, childWTQA1),
		http.StatusAccepted)
	if manualResp["archive_qa_queued"] != float64(1) {
		t.Fatalf("manual archive extraction response = %v", manualResp)
	}
	for range 10 {
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			break
		}
	}
	if len(fake.extract) != beforeExtracts+1 || !slices.Equal(fake.extract[len(fake.extract)-1].SessionIDs, []string{"child-wt"}) {
		t.Fatalf("manual child-wt archive QA extraction = %+v", fake.extract[beforeExtracts:])
	}
}
