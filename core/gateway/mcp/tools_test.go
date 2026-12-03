package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
)

func configureScopes(t *testing.T, store *domain.Store) {
	t.Helper()
	for _, p := range []domain.Project{
		{ID: "write", Name: "Write", DatasetID: "write-dataset", CodeDatasetID: "write-code", CodeEnabled: true, Aliases: []string{"/tmp/mcp/write"}},
		{ID: "read", Name: "Read", DatasetID: "read-dataset", CodeDatasetID: "disabled-code"},
		{ID: "none", Name: "Denied", DatasetID: "hidden-dataset", CodeDatasetID: "hidden-code", CodeEnabled: true},
		{ID: "protected", Name: "Protected", DatasetID: "private-profiles", DatasetName: "ml-user-profiles"},
	} {
		requireOK(t, store.UpsertProject(t.Context(), p))
	}
	allow(t, store, "project", "write", domain.AccessMaintain)
	allow(t, store, "project", "read", domain.AccessRead)
	// Keep exercising the denial paths with a stale grant on the protected project.
	_, err := store.DB().ExecContext(t.Context(), `INSERT OR REPLACE INTO registry(record_kind,target_kind,target_id,agent_id,access)
		VALUES('acl','project','protected','active','maintain')`)
	requireOK(t, err)
	requireOK(t, store.UpsertCommonConfig(t.Context(), domain.CommonConfig{ID: "common", Name: "Common", DatasetID: "common-dataset"}))
}

type rememberToolStub struct {
	requests []RememberRequest
	err      error
}

func (s *rememberToolStub) Remember(_ context.Context, req RememberRequest) (RememberResult, error) {
	s.requests = append(s.requests, req)
	return RememberResult{OK: true, Status: "queued", TaskID: "task", IdempotencyKey: req.IdempotencyKey}, s.err
}

func (*rememberToolStub) LookupTask(_ context.Context, agent domain.Agent, taskID string) (TaskStatusResult, error) {
	return TaskStatusResult{OK: true, TaskID: taskID, Status: "pending"}, nil
}

func TestToolACLAndRememberRouting(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	svc := &rememberToolStub{}
	var deleted string
	eng.delete = func(_ context.Context, scope engine.Scope, id string) error {
		if scope != (engine.Scope{DatasetID: "write-dataset", UserID: activePrincipalID}) {
			t.Errorf("delete scope: %+v", scope)
		}
		deleted = id
		return nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng, RememberService: svc})
	for _, project := range []string{"none", "read", "protected"} {
		args := fmt.Sprintf(`{"project_id":%q,"content":"remember it"}`, project)
		if _, msg := callTool(t, h, "remember", args); msg != "Access denied" {
			t.Fatalf("remember %s: %s", project, msg)
		}
	}
	for _, project := range []string{"none", "protected"} {
		if _, msg := callTool(t, h, "recall", fmt.Sprintf(`{"project_id":%q,"query":"q"}`, project)); msg != "Access denied" {
			t.Fatalf("recall %s: %s", project, msg)
		}
	}
	if _, msg := callTool(t, h, "remember", `{"project_id":"write","auto_capture":true,"content":"blocked"}`); msg != "Access denied" || len(svc.requests) != 0 {
		t.Fatalf("auto capture should be denied: %q, %+v", msg, svc.requests)
	}

	const input = `{"project_path":"/tmp/mcp/write/subdir","content":" \nwrite it ","idempotency_key":"save","session_id":"sess","message_id":"msg","context_date":"2026-11-26","metadata":{"origin":"cli"}}`
	data, msg := callTool(t, h, "remember", input)
	if msg != "" || !strings.Contains(string(data), `"task_id":"task"`) || len(svc.requests) != 1 {
		t.Fatalf("remember: %s %q, requests=%+v", data, msg, svc.requests)
	}
	req := svc.requests[0]
	if req.Agent.ID != "active" || req.Project.DatasetID != "write-dataset" || req.UserID != activePrincipalID ||
		req.ReceiptUser != activePrincipalID || req.Kind != engine.IngestKindDocument ||
		req.Content != " \nwrite it " || req.SessionID != "sess" || req.MessageID != "msg" || req.ContextDate != "2026-11-26" ||
		req.Metadata["origin"] != "cli" || req.IdempotencyKey != "save" {
		t.Fatalf("remember request: %+v", req)
	}
	forgetReply := rpc(t, h, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"forget","arguments":{"project_id":"write","item_id":"item"}}}`)
	if forgetReply.Error == nil || forgetReply.Error.Code != -32602 || deleted != "" {
		t.Fatalf("forget should be rejected as unknown tool without invoking delete: reply=%+v deleted=%q", forgetReply, deleted)
	}
}

func TestToolsUseOwnerForInvalidPrincipal(t *testing.T) {
	for _, principal := range []string{"", "not-a-uuid", " " + activePrincipalID + " "} {
		t.Run("principal="+principal, func(t *testing.T) {
			store, eng := fixture(t)
			agent := domain.Agent{ID: "active", Name: "Active", PrincipalID: principal}
			addAgent(t, store, agent, activeToken, 0o600)
			requireOK(t, store.UpsertProject(t.Context(), domain.Project{ID: "write", Name: "Write", DatasetID: "write-dataset"}))
			allow(t, store, "project", "write", domain.AccessMaintain)

			want := engine.Scope{DatasetID: "write-dataset"}
			receiptUser := agent.ID
			if principal == " "+activePrincipalID+" " {
				want.UserID, receiptUser = activePrincipalID, activePrincipalID
			}
			svc := &rememberToolStub{}
			var deleted engine.Scope
			var searched []engine.Scope
			eng.search = func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				searched = req.Scopes
				return engine.SearchResult{OK: true}, nil
			}
			eng.delete = func(_ context.Context, scope engine.Scope, _ string) error {
				deleted = scope
				return nil
			}

			h := newTestServer(t, Config{Store: store, Engine: eng, RememberService: svc})
			if _, msg := callTool(t, h, "remember", `{"project_id":"write","content":"note","session_id":"session","message_id":"message"}`); msg != "" || len(svc.requests) != 1 {
				t.Fatalf("remember: %q, requests=%+v", msg, svc.requests)
			}
			identity, err := json.Marshal([]string{receiptUser, want.DatasetID, "session", "message", string(engine.IngestKindDocument)})
			requireOK(t, err)
			req := svc.requests[0]
			if req.Project.DatasetID != want.DatasetID || req.UserID != want.UserID || req.ReceiptUser != receiptUser ||
				req.IdempotencyKey != "mcp:"+hash(identity) {
				t.Fatalf("remember request = %+v, want scope %+v, user %q and a key scoped to that user", req, want, receiptUser)
			}
			if _, msg := callTool(t, h, "recall", `{"project_id":"write","query":"note"}`); msg != "" || !slices.Equal(searched, []engine.Scope{want}) {
				t.Fatalf("recall: %q, scopes %+v, want %+v", msg, searched, want)
			}
			forgetReply := rpc(t, h, `{"jsonrpc":"2.0","id":98,"method":"tools/call","params":{"name":"forget","arguments":{"project_id":"write","item_id":"entry"}}}`)
			if forgetReply.Error == nil || forgetReply.Error.Code != -32602 || deleted != (engine.Scope{}) {
				t.Fatalf("forget should be rejected as unknown tool: reply=%+v deleted=%+v", forgetReply, deleted)
			}
			data, msg := callTool(t, h, "health", "{}")
			if msg != "" {
				t.Fatal(msg)
			}
			var health struct {
				Scopes []authorizedScope
			}
			requireOK(t, json.Unmarshal(data, &health))
			if len(health.Scopes) != 1 || health.Scopes[0].Scope != want {
				t.Fatalf("health: scopes %+v, want %+v", health.Scopes, want)
			}
		})
	}
}

func TestRecallAuthorizationFilteringAndTelemetry(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	var searchMu sync.Mutex
	var searches []engine.SearchRequest
	var observations []RecallObservation
	eng.search = func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		searchMu.Lock()
		searches = append(searches, req)
		searchMu.Unlock()
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{
			{DatasetID: "hidden-dataset", DocumentID: "hidden"},
			{DatasetID: "private-profiles", DocumentID: "profile"},
			{DatasetID: "read-dataset", DocumentID: "read-doc"},
			{DatasetID: "read-dataset", DocumentID: "read-doc"},
			{DatasetID: "common-dataset", DocumentID: "common-doc"},
			{DatasetID: "write-code", DocumentID: "code-doc"},
			{DatasetID: "write-dataset", DocumentID: "write-doc"},
		}}, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng, OnRecall: func(obs RecallObservation) { observations = append(observations, obs) }})
	check := func(args string, datasets, documents []string, limit int) {
		t.Helper()
		searchMu.Lock()
		before := len(searches)
		searchMu.Unlock()
		data, msg := callTool(t, h, "recall", args)
		if msg != "" {
			t.Fatal(msg)
		}
		var result struct {
			Channel string
			Hits    []engine.SearchHit
		}
		requireOK(t, json.Unmarshal(data, &result))
		searchMu.Lock()
		batch := append([]engine.SearchRequest(nil), searches[before:]...)
		searchMu.Unlock()
		gotScopes := make([]string, 0, len(batch))
		for _, req := range batch {
			if req.Limit != limit {
				t.Fatalf("recall request limit = %d, want %d", req.Limit, limit)
			}
			for _, scope := range req.Scopes {
				gotScopes = append(gotScopes, scope.DatasetID)
				if scope.UserID != activePrincipalID {
					t.Fatalf("wrong scope principal: %+v", scope)
				}
			}
		}
		slices.Sort(gotScopes)
		wantScopes := slices.Clone(datasets)
		slices.Sort(wantScopes)
		ids := make([]string, 0, len(result.Hits))
		for _, hit := range result.Hits {
			ids = append(ids, hit.DocumentID)
		}
		if result.Channel != "mcp" || !slices.Equal(gotScopes, wantScopes) || !slices.Equal(ids, documents) {
			t.Fatalf("recall batch %+v response %s, want datasets %v documents %v limit %d", batch, data, datasets, documents, limit)
		}
	}
	check(`{"query":"text","project_id":"read"}`, []string{"read-dataset"}, []string{"read-doc"}, 10)
	allow(t, store, "common", "common", domain.AccessRead)
	check(`{"query":"text","project_id":"read","limit":100}`, []string{"read-dataset", "common-dataset"}, []string{"read-doc", "common-doc"}, 50)
	check(`{"query":"text","kind":"code"}`, []string{"write-code"}, []string{"code-doc"}, 10)
	check(`{"query":"text"}`, []string{"read-dataset", "write-dataset", "common-dataset"}, []string{"read-doc", "write-doc", "common-doc"}, 10)
	check(`{"query":"text","project_id":"write"}`, []string{"write-dataset", "common-dataset"}, []string{"write-doc", "common-doc"}, 10)
	if len(observations) != 5 || observations[1].Channel != "mcp" || !strings.HasPrefix(observations[1].EventID, "mcp:") ||
		observations[1].AgentID != "active" || len(observations[1].Hits) != 2 {
		t.Fatalf("observations %+v", observations)
	}
	count, err := store.GetRecallDocCount(t.Context(), "read-dataset", "read-doc")
	if err != nil || count.TotalHits != 3 || count.ExplicitHits != 3 || count.AutoHits != 0 {
		t.Fatalf("counts %+v (%v)", count, err)
	}
	stats, err := store.GetRecallQueryStats(t.Context())
	if err != nil || len(stats) != 1 || stats[0].Channel != "explicit" || stats[0].TotalQueries != 5 || stats[0].TotalHits != 9 {
		t.Fatalf("query stats %+v (%v)", stats, err)
	}
	eng.search = func(context.Context, engine.SearchRequest) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{}}, nil
	}
	data, msg := callTool(t, h, "recall", `{"project_id":"read","query":"empty"}`)
	if msg != "" {
		t.Fatal(msg)
	}
	var empty map[string]json.RawMessage
	requireOK(t, json.Unmarshal(data, &empty))
	if _, reported := empty["event_id"]; reported || string(empty["hits"]) != "[]" {
		t.Fatalf("empty MCP recall changed its response: %s", data)
	}
	emptyID := observations[len(observations)-1].EventID
	var storedID string
	requireOK(t, store.DB().QueryRow(`SELECT e.event_id FROM recall_events e WHERE e.agent_id='active' AND e.channel='explicit'
		AND NOT EXISTS (SELECT 1 FROM recall_hits h WHERE h.agent_id=e.agent_id AND h.event_id=e.event_id)`).Scan(&storedID))
	if emptyID == "" || storedID != emptyID {
		t.Fatalf("expected empty MCP query observation %q, stored %q", emptyID, storedID)
	}
	stats, err = store.GetRecallQueryStats(t.Context())
	requireOK(t, err)
	if len(stats) != 1 || stats[0].TotalQueries != 6 || stats[0].HitQueries != 5 || stats[0].EmptyQueries != 1 || stats[0].TotalHits != 9 {
		t.Fatalf("query stats after MCP empty query: %+v", stats)
	}

	_, err = store.DB().Exec(`CREATE TEMP TRIGGER fail_recall_stats BEFORE INSERT ON operations
		WHEN NEW.kind='recall_stats' BEGIN SELECT RAISE(ABORT,'test recall stats failure'); END;`)
	requireOK(t, err)
	eng.search = func(context.Context, engine.SearchRequest) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "read-dataset", DocumentID: "read-doc"}}}, nil
	}
	data, msg = callTool(t, h, "recall", `{"project_id":"read","query":"telemetry failure"}`)
	if msg != "" || !strings.Contains(string(data), "read-doc") {
		t.Fatalf("telemetry failure blocked MCP recall: %s %s", data, msg)
	}
	if len(observations) != 7 {
		t.Fatalf("successful search was not observed: %+v", observations)
	}
	if obs := observations[6]; obs.EventID != "" || len(obs.Hits) != 1 {
		t.Fatalf("callback reported a non-persisted event ID: %+v", obs)
	}

}

func TestRecallTimeoutAndHealthScopePrivacy(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	allow(t, store, "common", "common", domain.AccessRead)
	const timeout = 50 * time.Millisecond
	eng.search = func(ctx context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > timeout {
			t.Errorf("search deadline %v (%t)", deadline, ok)
			return engine.SearchResult{}, errors.New("missing deadline")
		}
		<-ctx.Done()
		return engine.SearchResult{OK: true}, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng, SearchTimeout: timeout})
	if _, msg := callTool(t, h, "recall", `{"query":"slow"}`); msg != "Operation timed out" {
		t.Fatalf("timeout: %q", msg)
	}
	data, msg := callTool(t, h, "health", "{}")
	if msg != "" {
		t.Fatal(msg)
	}
	var health struct {
		Engine engine.HealthStatus
		Scopes []authorizedScope
	}
	requireOK(t, json.Unmarshal(data, &health))
	var ids []string
	for _, scope := range health.Scopes {
		ids = append(ids, scope.DatasetID)
	}
	if !slices.Equal(ids, []string{"read-dataset", "write-dataset", "write-code", "common-dataset"}) ||
		!health.Engine.OK || health.Engine.StorePath != "" {
		t.Fatalf("health data: %s", data)
	}
	discovery := request(h, http.MethodGet, "/mcp", "X-Api-Key", activeToken, "")
	status(t, discovery, 200)
	for _, leak := range []string{"hidden", "private-profiles", "ml-user-profiles", "/private/storage", "write-dataset"} {
		if strings.Contains(discovery.Body.String(), leak) {
			t.Fatalf("discovery leaked %s: %s", leak, discovery.Body)
		}
	}
	allow(t, store, "common", "common", domain.AccessNone)
	data, msg = callTool(t, h, "health", "{}")
	if msg != "" || strings.Contains(string(data), "common-dataset") {
		t.Fatalf("health exposed common without permission: %s %s", data, msg)
	}
}

func TestRememberCaptureKinds(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	_, err := store.SetProjectAutoCapture(t.Context(), "write", true)
	requireOK(t, err)
	svc := &rememberToolStub{}
	h := newTestServer(t, Config{Store: store, Engine: eng, RememberService: svc})
	for _, kind := range []engine.IngestKind{engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace} {
		const payload = `{"text":"record"}`
		args := fmt.Sprintf(`{"project_id":"write","kind":%q,"content":%q,"auto_capture":true,"idempotency_key":%q}`, kind, payload, kind)
		if _, msg := callTool(t, h, "remember", args); msg != "" {
			t.Fatalf("%s capture: %q", kind, msg)
		}
		req := svc.requests[len(svc.requests)-1]
		raw, ok := req.Content.(json.RawMessage)
		if !ok || string(raw) != payload || req.Kind != kind || req.IdempotencyKey != string(kind) {
			t.Fatalf("capture request: %+v", req)
		}
	}
}

func TestRecallModesAndAuthorizedGraphContext(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	allow(t, store, "common", "common", domain.AccessRead)

	var mu sync.Mutex
	var requests []engine.SearchRequest
	var nextGC *engine.GraphSearchContext
	eng.search = func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		mu.Lock()
		requests = append(requests, req)
		gc := nextGC
		mu.Unlock()
		return engine.SearchResult{
			OK: true,
			Hits: []engine.SearchHit{
				{DatasetID: "hidden-dataset", DocumentID: "secret"},
				{DatasetID: "write-dataset", DocumentID: "doc-1", Title: "Note", Snippet: "Body"},
				{DatasetID: "write-code", DocumentID: "code-1", Title: "Code", Snippet: "Func"},
			},
			GraphContext: gc,
		}, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng})

	// 1. Tool schema advertises recall mode enum and default hybrid.
	listReply := rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var list struct{ Tools []toolDefinition }
	requireOK(t, json.Unmarshal(listReply.Result, &list))
	foundModeSchema := false
	for _, tool := range list.Tools {
		if tool.Name != "recall" {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		modeProp, _ := props["mode"].(map[string]any)
		if modeProp["default"] != "hybrid" {
			t.Fatalf("recall mode schema default = %+v, want hybrid", modeProp)
		}
		foundModeSchema = true
	}
	if !foundModeSchema {
		t.Fatal("recall tool schema missing mode property")
	}

	// 2. Default mode is hybrid; kind=code defaults to code; explicit modes pass through.
	for _, tc := range []struct {
		args      string
		wantMode  engine.SearchMode
		wantScope string
	}{
		{`{"project_id":"write","query":"auth"}`, engine.SearchModeHybrid, "write-dataset"},
		{`{"project_id":"write","query":"auth","kind":"code"}`, engine.SearchModeCode, "write-code"},
		{`{"project_id":"write","query":"auth","mode":"graph"}`, engine.SearchModeGraph, "write-dataset"},
		{`{"project_id":"write","query":"auth","mode":"chunks"}`, engine.SearchModeChunks, "write-dataset"},
		{`{"project_id":"write","query":"auth","mode":"code"}`, engine.SearchModeCode, "write-code"},
	} {
		mu.Lock()
		before := len(requests)
		mu.Unlock()
		data, msg := callTool(t, h, "recall", tc.args)
		if msg != "" {
			t.Fatalf("%s failed: %s", tc.args, msg)
		}
		mu.Lock()
		batch := append([]engine.SearchRequest(nil), requests[before:]...)
		mu.Unlock()
		matchedScope := false
		for _, req := range batch {
			if req.Mode != tc.wantMode || len(req.Scopes) == 0 {
				t.Fatalf("%s -> req=%+v, want mode=%q", tc.args, req, tc.wantMode)
			}
			for _, sc := range req.Scopes {
				if sc.DatasetID == tc.wantScope {
					matchedScope = true
				}
			}
		}
		if !matchedScope {
			t.Fatalf("%s -> batch=%+v, want scope=%q", tc.args, batch, tc.wantScope)
		}
		var out map[string]any
		requireOK(t, json.Unmarshal(data, &out))
		if out["mode"] != string(tc.wantMode) || out["degraded_to_chunks"] != false {
			t.Fatalf("%s -> out=%+v", tc.args, out)
		}
		if _, hasGC := out["graph_context"]; hasGC {
			t.Fatalf("%s should omit empty graph_context: %s", tc.args, data)
		}
	}

	// 3. Invalid mode returns JSON-RPC Invalid params (-32602) without invoking engine.
	mu.Lock()
	beforeInvalid := len(requests)
	mu.Unlock()
	badReply := rpc(t, h, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"recall","arguments":{"project_id":"write","query":"auth","mode":"invalid"}}}`)
	if badReply.Error == nil || badReply.Error.Code != -32602 {
		t.Fatalf("invalid mode reply = %+v, want -32602", badReply)
	}
	mu.Lock()
	afterInvalid := len(requests)
	mu.Unlock()
	if afterInvalid != beforeInvalid {
		t.Fatal("invalid mode reached engine")
	}

	// 4. GraphContext strictly filters unauthorized datasets including chunk/graph conflicts.
	mu.Lock()
	nextGC = &engine.GraphSearchContext{
		Entities: []engine.GraphSearchEntity{
			{DatasetID: "hidden-dataset", Name: "HiddenEntity", Conflicts: []string{"hidden-only-conflict"}},
			{DatasetID: "private-profiles", Name: "ProfileEntity"},
			{DatasetID: "write-dataset", Name: "AllowedEntity", Edges: []engine.GraphSearchEdge{{Text: "AllowedEntity handles auth"}}},
		},
		Facts: []engine.GraphSearchFact{
			{DatasetID: "hidden-dataset", Text: "hidden fact"},
			{DatasetID: "write-dataset", Text: "allowed fact"},
		},
		Conflicts: []engine.GraphSearchConflict{
			{DatasetID: "hidden-dataset", Text: "hidden-only-conflict"},
			{DatasetID: "hidden-dataset", Text: "hidden-chunk-conflict"},
			{DatasetID: "", Text: "unscoped-conflict"},
			{DatasetID: "write-dataset", Text: "allowed-conflict"},
			{DatasetID: "write-dataset", Text: "allowed-conflict"},
		},
		CodeFacts: []engine.CodeSearchFact{
			{DatasetID: "hidden-code", Name: "hiddenFn"},
			{DatasetID: "write-dataset", Name: "allowedFn"},
		},
		DegradedToChunks: true,
	}
	mu.Unlock()
	data, msg := callTool(t, h, "recall", `{"project_id":"write","query":"auth","mode":"hybrid"}`)
	if msg != "" {
		t.Fatalf("recall with graph_context failed: %s", msg)
	}
	raw := string(data)
	for _, forbidden := range []string{"hidden-dataset", "HiddenEntity", "private-profiles", "ProfileEntity", "hidden fact", "hidden-only-conflict", "hidden-chunk-conflict", "unscoped-conflict", "hidden-code", "hiddenFn"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("MCP recall leaked unauthorized %q: %s", forbidden, raw)
		}
	}
	var out struct {
		Channel          string                     `json:"channel"`
		Mode             engine.SearchMode          `json:"mode"`
		DegradedToChunks bool                       `json:"degraded_to_chunks"`
		GraphContext     *engine.GraphSearchContext `json:"graph_context"`
	}
	requireOK(t, json.Unmarshal(data, &out))
	if out.Channel != "mcp" || out.Mode != engine.SearchModeHybrid || !out.DegradedToChunks || out.GraphContext == nil {
		t.Fatalf("unexpected MCP recall envelope: %+v", out)
	}
	wantConflicts := []engine.GraphSearchConflict{{DatasetID: "write-dataset", Text: "allowed-conflict"}}
	if len(out.GraphContext.Entities) != 1 || out.GraphContext.Entities[0].Name != "AllowedEntity" ||
		len(out.GraphContext.Facts) != 1 || out.GraphContext.Facts[0].Text != "allowed fact" ||
		!slices.Equal(out.GraphContext.Conflicts, wantConflicts) ||
		len(out.GraphContext.CodeFacts) != 1 || out.GraphContext.CodeFacts[0].Name != "allowedFn" {
		t.Fatalf("unexpected filtered graph_context: %+v", out.GraphContext)
	}

	// 5. When all graph_context entries (including conflicts) are unauthorized, graph_context is omitted while degraded_to_chunks stays true.
	mu.Lock()
	nextGC = &engine.GraphSearchContext{
		Entities:         []engine.GraphSearchEntity{{DatasetID: "hidden-dataset", Name: "OnlyHidden"}},
		Facts:            []engine.GraphSearchFact{{DatasetID: "hidden-dataset", Text: "OnlyHiddenFact"}},
		Conflicts:        []engine.GraphSearchConflict{{DatasetID: "hidden-dataset", Text: "OnlyHiddenConflict"}},
		DegradedToChunks: true,
	}
	mu.Unlock()
	data, msg = callTool(t, h, "recall", `{"project_id":"write","query":"auth"}`)
	if msg != "" {
		t.Fatalf("recall with only unauthorized graph_context failed: %s", msg)
	}
	var degradedOut map[string]any
	requireOK(t, json.Unmarshal(data, &degradedOut))
	if degradedOut["degraded_to_chunks"] != true {
		t.Fatalf("expected degraded_to_chunks=true, got %+v", degradedOut)
	}
	if _, hasGC := degradedOut["graph_context"]; hasGC {
		t.Fatalf("expected empty filtered graph_context to be omitted: %s", data)
	}

	// 6. An authorized-only graph remains visible without reporting degradation.
	allowedFact := engine.GraphSearchFact{DatasetID: "write-dataset", Text: "Current project constraint"}
	mu.Lock()
	nextGC = &engine.GraphSearchContext{Facts: []engine.GraphSearchFact{allowedFact}}
	mu.Unlock()
	data, msg = callTool(t, h, "recall", `{"project_id":"write","query":"project constraint","mode":"graph"}`)
	if msg != "" {
		t.Fatalf("recall of only authorized graph data failed: %s", msg)
	}
	out.GraphContext, out.DegradedToChunks = nil, true
	requireOK(t, json.Unmarshal(data, &out))
	if out.DegradedToChunks || out.GraphContext == nil || !slices.Equal(out.GraphContext.Facts, []engine.GraphSearchFact{allowedFact}) {
		t.Fatalf("authorized graph fact was lost or degraded: %s", data)
	}
}

func TestRememberDeterministicIdempotencyKeyWithoutSessionOrMessage(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	svc := &rememberToolStub{}
	h := newTestServer(t, Config{Store: store, Engine: eng, RememberService: svc})

	first, msg := callTool(t, h, "remember", `{"project_id":"write","content":"retry safe note","context_date":"2026-11-27","metadata":{"b":2,"a":1}}`)
	if msg != "" {
		t.Fatalf("first remember failed: %s", msg)
	}
	second, msg := callTool(t, h, "remember", `{"project_id":"write","content":"retry safe note","context_date":"2026-11-27","metadata":{"a":1,"b":2}}`)
	if msg != "" {
		t.Fatalf("second remember failed: %s", msg)
	}
	var out1, out2 map[string]any
	requireOK(t, json.Unmarshal(first, &out1))
	requireOK(t, json.Unmarshal(second, &out2))
	if out1["idempotency_key"] != out2["idempotency_key"] || !strings.HasPrefix(fmt.Sprint(out1["idempotency_key"]), "mcp:") {
		t.Fatalf("expected identical deterministic mcp key, got %v vs %v", out1["idempotency_key"], out2["idempotency_key"])
	}

	third, msg := callTool(t, h, "remember", `{"project_id":"write","content":"different note","context_date":"2026-11-27","metadata":{"a":1,"b":2}}`)
	if msg != "" {
		t.Fatalf("third remember failed: %s", msg)
	}
	var out3 map[string]any
	requireOK(t, json.Unmarshal(third, &out3))
	if out3["idempotency_key"] == out1["idempotency_key"] {
		t.Fatalf("different content must produce distinct key: %v vs %v", out3["idempotency_key"], out1["idempotency_key"])
	}
}

func TestRememberToolsRequireService(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	eng.ingest = func(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		t.Errorf("unconfigured remember reached engine: %+v", req)
		return engine.IngestResult{OK: true, DocumentID: "entry"}, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng})
	const unavailable = "Remember service unavailable"
	if _, msg := callTool(t, h, "remember", `{"project_id":"write","content":"note","idempotency_key":"unconfigured"}`); msg != unavailable {
		t.Fatalf("remember without service: %q", msg)
	}
	if _, err := store.GetCaptureReceipt(t.Context(), "unconfigured"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("remember without service created receipt: %v", err)
	}
	if _, msg := callTool(t, h, "remember_status", `{"task_id":"task"}`); msg != unavailable {
		t.Fatalf("remember_status without service: %q", msg)
	}
	bad := rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"remember_status","arguments":{"task_id":"  "}}}`)
	if bad.Error == nil || bad.Error.Code != -32602 {
		t.Fatalf("expected -32602 for blank task_id, got %+v", bad)
	}
}

func TestRememberR1SingleSidedSessionAndCanonicalJSON(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	svc := &rememberToolStub{}
	h := newTestServer(t, Config{Store: store, Engine: eng, RememberService: svc})

	// 1. Single-sided session_id (no message_id) produces distinct keys across different sessions.
	d1, msg1 := callTool(t, h, "remember", `{"project_id":"write","content":"same body","session_id":"sess-A"}`)
	d2, msg2 := callTool(t, h, "remember", `{"project_id":"write","content":"same body","session_id":"sess-B"}`)
	if msg1 != "" || msg2 != "" || len(svc.requests) != 2 {
		t.Fatalf("single-sided session_id should not collide: %q / %q / len=%d", msg1, msg2, len(svc.requests))
	}
	var out1, out2 map[string]any
	requireOK(t, json.Unmarshal(d1, &out1))
	requireOK(t, json.Unmarshal(d2, &out2))
	if out1["idempotency_key"] == out2["idempotency_key"] {
		t.Fatalf("distinct session_ids produced identical key: %v", out1["idempotency_key"])
	}

	// 2. JSON object content with different key orders produces the same key and canonical payload.
	beforeJSON := len(svc.requests)
	qa1, m1 := callTool(t, h, "remember", `{"project_id":"write","kind":"capture_qa","content":"{\"b\":2,\"a\":1}"}`)
	qa2, m2 := callTool(t, h, "remember", `{"project_id":"write","kind":"capture_qa","content":"{\"a\":1,\"b\":2}"}`)
	if m1 != "" || m2 != "" || len(svc.requests) != beforeJSON+2 {
		t.Fatalf("reordered JSON content should reach the service: m1=%q m2=%q calls=%d", m1, m2, len(svc.requests)-beforeJSON)
	}
	var qOut1, qOut2 map[string]any
	requireOK(t, json.Unmarshal(qa1, &qOut1))
	requireOK(t, json.Unmarshal(qa2, &qOut2))
	if qOut1["idempotency_key"] != qOut2["idempotency_key"] || string(svc.requests[beforeJSON].Content.(json.RawMessage)) != string(svc.requests[beforeJSON+1].Content.(json.RawMessage)) ||
		string(svc.requests[beforeJSON].RawContent.(json.RawMessage)) == string(svc.requests[beforeJSON+1].RawContent.(json.RawMessage)) {
		t.Fatalf("expected identical canonical JSON and distinct raw legacy content: %+v vs %+v", qOut1, qOut2)
	}

	// 3. Engine invalid argument maps to JSON-RPC -32602 (Invalid params), not -32603.
	svc.err = engine.ErrInvalidArgument
	bad := rpc(t, h, `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"name":"remember","arguments":{"project_id":"write","content":"bad","idempotency_key":"engine-invalid"}}}`)
	if bad.Error == nil || bad.Error.Code != -32602 {
		t.Fatalf("engine.ErrInvalidArgument should map to -32602, got %+v", bad)
	}
}

type trackingLocker struct {
	mu     sync.Mutex
	held   atomic.Bool
	locks  atomic.Int32
	unlock atomic.Int32
}

func (l *trackingLocker) Lock() {
	l.mu.Lock()
	l.held.Store(true)
	l.locks.Add(1)
}

func (l *trackingLocker) Unlock() {
	l.held.Store(false)
	l.unlock.Add(1)
	l.mu.Unlock()
}

type lockCheckRememberService struct {
	locker *trackingLocker
	t      *testing.T
}

func (s *lockCheckRememberService) Remember(_ context.Context, req RememberRequest) (RememberResult, error) {
	if s.locker.held.Load() {
		s.t.Error("RegistryLocker must be released before calling RememberService.Remember")
	}
	return RememberResult{OK: true, Status: "saved", Saved: true, IdempotencyKey: req.IdempotencyKey, DatasetID: req.Project.DatasetID}, nil
}

func (s *lockCheckRememberService) LookupTask(_ context.Context, _ domain.Agent, taskID string) (TaskStatusResult, error) {
	return TaskStatusResult{OK: true, TaskID: taskID, Status: "succeeded", Saved: true}, nil
}

func TestMCPServerRegistryLockerUsedWithoutDeadlock(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	locker := &trackingLocker{}
	eng.search = func(_ context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
		if locker.held.Load() {
			t.Error("RegistryLocker must be released before Engine.Search")
		}
		return engine.SearchResult{OK: true}, nil
	}
	srv, err := NewServer(Config{Store: store, Engine: eng, RegistryLocker: locker})
	requireOK(t, err)
	srv.SetRememberService(&lockCheckRememberService{locker: locker, t: t})
	h := srv.Handler()

	if _, msg := callTool(t, h, "remember", `{"project_id":"write","content":"locked check"}`); msg != "" {
		t.Fatalf("remember failed: %s", msg)
	}
	if _, msg := callTool(t, h, "recall", `{"project_id":"write","query":"locked"}`); msg != "" {
		t.Fatalf("recall failed: %s", msg)
	}
	if locker.locks.Load() < 2 || locker.locks.Load() != locker.unlock.Load() || locker.held.Load() {
		t.Fatalf("unbalanced registry lock usage: locks=%d unlocks=%d held=%v", locker.locks.Load(), locker.unlock.Load(), locker.held.Load())
	}
}

func TestMCPUnassociatedWorkspaceObservation(t *testing.T) {
	store, eng := fixture(t)
	const workspacePath = "/tmp/mcp/unassociated"
	for _, project := range []domain.Project{
		{ID: "read", Name: "Read", DatasetID: "read-dataset", Aliases: []string{"/tmp/mcp/read"}},
		{ID: "denied", Name: "Denied", DatasetID: "denied-dataset", Aliases: []string{"/tmp/mcp/denied"}},
	} {
		requireOK(t, store.UpsertProject(t.Context(), project))
	}
	allow(t, store, "project", "read", domain.AccessRead)
	allow(t, store, "project", "denied", domain.AccessNone)
	agent, err := store.GetAgent(t.Context(), "active")
	requireOK(t, err)
	locker := &trackingLocker{}
	var sources []string
	srv, err := NewServer(Config{
		Store: store, Engine: eng, RegistryLocker: locker,
		OnUnassociatedWorkspace: func(_ context.Context, gotAgent domain.Agent, gotPath, source string) {
			if gotAgent != agent || gotPath != workspacePath {
				t.Errorf("%s observer received agent %q and path %q, want agent %q and path %q", source, gotAgent.ID, gotPath, agent.ID, workspacePath)
			}
			if locks, unlocks := locker.locks.Load(), locker.unlock.Load(); locks == 0 || unlocks != locks || locker.held.Load() {
				t.Errorf("%s observer ran before RegistryLocker was released (locks=%d, unlocks=%d)", source, locks, unlocks)
			}
			sources = append(sources, source)
		},
	})
	requireOK(t, err)
	h := srv.Handler()
	for _, tool := range []struct {
		name, field, source, forbiddenPath string
		call                               func(context.Context, domain.Agent, json.RawMessage) (any, error)
	}{
		{"remember", "content", "mcp_remember", "/tmp/mcp/read", srv.remember},
		{"recall", "query", "mcp_recall", "/tmp/mcp/denied", srv.recall},
	} {
		for _, tc := range []struct {
			name, selector string
			wantErr        error
			observe        bool
		}{
			{"unassociated path", fmt.Sprintf(`"project_id":"","project_path":%q`, workspacePath+" \t\n"), domain.ErrNotFound, true},
			{"unknown ID", `"project_id":"missing"`, domain.ErrNotFound, false},
			{"unknown ID with path", fmt.Sprintf(`"project_id":"missing","project_path":%q`, workspacePath), domain.ErrNotFound, false},
			{"blank path", `"project_path":" \t\n "`, domain.ErrNotFound, false},
			{"forbidden path", fmt.Sprintf(`"project_path":%q`, tool.forbiddenPath), domain.ErrForbidden, false},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				sources = nil
				args := fmt.Sprintf(`{%s,%q:"note"}`, tc.selector, tool.field)
				if result, err := tool.call(t.Context(), agent, json.RawMessage(args)); result != nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("tool returned (%v, %v), want (nil, %v)", result, err, tc.wantErr)
				}
				if _, msg := callTool(t, h, tool.name, args); msg != "Access denied" {
					t.Fatalf("MCP tool error = %q, want Access denied", msg)
				}
				var wantSources []string
				if tc.observe {
					wantSources = []string{tool.source, tool.source}
				}
				if !slices.Equal(sources, wantSources) {
					t.Fatalf("observer sources = %q, want %q", sources, wantSources)
				}
			})
		}
	}
}

func TestSetUnassociatedWorkspaceObserver(t *testing.T) {
	store, eng := fixture(t)
	var initialCalls, replacementCalls atomic.Int32
	initial := func(context.Context, domain.Agent, string, string) { initialCalls.Add(1) }
	replacement := func(context.Context, domain.Agent, string, string) { replacementCalls.Add(1) }
	srv, err := NewServer(Config{Store: store, Engine: eng, OnUnassociatedWorkspace: initial})
	requireOK(t, err)
	ctx := t.Context()
	agent := domain.Agent{ID: "active"}
	selector := projectSelector{ProjectPath: "/tmp/mcp/unassociated"}
	lookupErr := fmt.Errorf("project lookup: %w", domain.ErrNotFound)
	observe := func() { srv.observeUnassociatedWorkspace(ctx, agent, selector, lookupErr, "mcp_remember") }

	observe()
	if initialCalls.Load() != 1 {
		t.Fatalf("configured observer calls = %d, want 1", initialCalls.Load())
	}
	srv.SetUnassociatedWorkspaceObserver(replacement)
	observe()
	if initialCalls.Load() != 1 || replacementCalls.Load() != 1 {
		t.Fatalf("after replacing observer, calls = %d initial, %d replacement, want 1 each", initialCalls.Load(), replacementCalls.Load())
	}
	srv.SetUnassociatedWorkspaceObserver(nil)
	observe()
	if initialCalls.Load() != 1 || replacementCalls.Load() != 1 {
		t.Fatalf("after clearing observer, calls = %d initial, %d replacement, want 1 each", initialCalls.Load(), replacementCalls.Load())
	}

	srv.SetUnassociatedWorkspaceObserver(initial)
	const iterations = 100
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range []func(context.Context, domain.Agent, string, string){initial, replacement} {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				srv.SetUnassociatedWorkspaceObserver(fn)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				observe()
			}
		}()
	}
	close(start)
	wg.Wait()
	if got, want := initialCalls.Load()+replacementCalls.Load(), int32(2+2*iterations); got != want {
		t.Fatalf("observer calls after concurrent replacements = %d, want %d", got, want)
	}
}

type testEngine struct {
	engine.MemoryEngine
	ingest func(context.Context, engine.IngestRequest) (engine.IngestResult, error)
	search func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
	delete func(context.Context, engine.Scope, string) error
}

func (e *testEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{OK: true, Engine: "test-engine", Mode: "ready", StorePath: "/private/storage"}, nil
}

func (e *testEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	return e.ingest(ctx, req)
}

func (e *testEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	return e.search(ctx, req)
}

func (e *testEngine) DeleteItem(ctx context.Context, scope engine.Scope, id string) error {
	return e.delete(ctx, scope, id)
}

const activeToken = "agent-secret"

const activePrincipalID = "11111111-1111-4111-8111-111111111111"

func fixture(t *testing.T) (*domain.Store, *testEngine) {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "mcp.sqlite"))
	requireOK(t, err)
	t.Cleanup(func() { store.Close() })
	addAgent(t, store, domain.Agent{ID: "active", Name: "Active", PrincipalID: activePrincipalID, DefaultAccess: domain.AccessNone}, activeToken, 0o600)
	return store, &testEngine{}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func addAgent(t *testing.T, store *domain.Store, agent domain.Agent, token string, mode os.FileMode) {
	t.Helper()
	agent.KeyFile = filepath.Join(t.TempDir(), "key")
	requireOK(t, os.WriteFile(agent.KeyFile, []byte(token+"\n"), mode))
	requireOK(t, store.UpsertAgent(t.Context(), agent))
}

func newTestServer(t *testing.T, cfg Config) http.Handler {
	t.Helper()
	server, err := NewServer(cfg)
	requireOK(t, err)
	return server.Handler()
}

func request(h http.Handler, method, path, header, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if header != "" {
		r.Header.Set(header, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func status(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", rec.Code, want, rec.Body)
	}
}

func TestAuthenticatedDiscoveryFailClosed(t *testing.T) {
	store, eng := fixture(t)
	addAgent(t, store, domain.Agent{ID: "archived", Name: "Archived", Archived: true}, "archived-secret", 0o600)
	addAgent(t, store, domain.Agent{ID: "retired", Name: "Retired", RetiredAt: " 2026-11-26 "}, "retired-secret", 0o600)
	addAgent(t, store, domain.Agent{ID: "insecure", Name: "Insecure"}, "insecure-secret", 0o644)
	path := filepath.Join(t.TempDir(), "symlink")
	agent, err := store.GetAgent(t.Context(), "archived")
	requireOK(t, err)
	requireOK(t, os.Symlink(agent.KeyFile, path))
	requireOK(t, store.UpsertAgent(t.Context(), domain.Agent{ID: "link", Name: "Link", KeyFile: path}))
	if _, err := readSecret(path); err == nil {
		t.Fatal("followed a key symlink")
	}
	h := newTestServer(t, Config{Store: store, Engine: eng})
	for _, tc := range []struct {
		api, token string
		want       int
	}{
		{"", "", 401}, {"X-Api-Key", "unknown", 401}, {"Authorization", "Basic " + activeToken, 401},
		{"Authorization", "Bearer " + activeToken, 200}, {"X-Api-Key", activeToken, 200},
		{"X-Api-Key", "archived-secret", 403}, {"X-Api-Key", "retired-secret", 403}, {"X-Api-Key", "insecure-secret", 401},
	} {
		t.Run(tc.token, func(t *testing.T) {
			rec := request(h, http.MethodGet, "/mcp", tc.api, tc.token, "")
			status(t, rec, tc.want)
			if tc.want == 200 {
				raw := rec.Body.String()
				for _, key := range []string{`"agent_id":"active"`, `"engine":"test-engine"`, `"protocolVersion"`, `"capabilities"`, `"serverInfo"`} {
					if !strings.Contains(raw, key) {
						t.Fatalf("discovery missing %s: %s", key, raw)
					}
				}
			}
		})
	}
	status(t, request(h, http.MethodPost, "/mcp", "", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`), 401)
	requireOK(t, store.Close())
	status(t, request(h, http.MethodGet, "/mcp", "X-Api-Key", activeToken, ""), 503)
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func rpc(t *testing.T, h http.Handler, body string) rpcReply {
	t.Helper()
	rec := request(h, http.MethodPost, "/", "X-Api-Key", activeToken, body)
	status(t, rec, 200)
	var reply rpcReply
	requireOK(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	if reply.JSONRPC != "2.0" || len(reply.ID) == 0 {
		t.Fatalf("invalid envelope: %s", rec.Body)
	}
	return reply
}

func TestJSONRPCProtocol(t *testing.T) {
	store, eng := fixture(t)
	h := newTestServer(t, Config{Store: store, Engine: eng})
	for _, tc := range []struct {
		input  string
		result string
		code   int
	}{
		{`{"jsonrpc":"2.0","id":"one","method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, ProtocolVersion, 0},
		{`{"jsonrpc":"2.0","id":2,"method":"notifications/initialized"}`, `{}`, 0},
		{`{"jsonrpc":"2.0","id":3,"method":"ping"}`, `{}`, 0},
		{`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, `"inputSchema"`, 0},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"health","arguments":{}}}`, `"test-engine"`, 0},
		{`{"jsonrpc":"2.0",`, "", -32700},
		{`{"jsonrpc":"1.0","id":5,"method":"ping"}`, "", -32600},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, "", -32600},
		{`{"jsonrpc":"2.0","id":6,"method":"unknown"}`, "", -32601},
		{`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"forget","arguments":{"item_id":0}}}`, "", -32602},
		{`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"missing"}}`, "", -32602},
	} {
		reply := rpc(t, h, tc.input)
		if tc.code != 0 {
			if reply.Error == nil || reply.Error.Code != tc.code {
				t.Fatalf("%s returned %+v, want %d", tc.input, reply, tc.code)
			}
			continue
		}
		if reply.Error != nil || !strings.Contains(string(reply.Result), tc.result) {
			t.Fatalf("%s got %+v", tc.input, reply)
		}
	}
	notice := request(h, http.MethodPost, "/mcp", "Authorization", "Bearer "+activeToken, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	status(t, notice, 202)
	if notice.Body.Len() != 0 {
		t.Fatal("notification had a response body")
	}
	status(t, request(h, http.MethodPost, "/mcp", "X-Api-Key", activeToken, strings.Repeat(" ", requestLimit+1)), 413)
	reply := rpc(t, h, `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`)
	if string(reply.ID) != "9007199254740993" {
		t.Fatalf("lost request ID precision: %s", reply.ID)
	}
	reply = rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var list struct{ Tools []toolDefinition }
	requireOK(t, json.Unmarshal(reply.Result, &list))
	if len(list.Tools) != 4 {
		t.Fatalf("wrong tool list (expected 4 without forget): %+v", list)
	}
	names := make(map[string]bool, len(list.Tools))
	for _, tool := range list.Tools {
		if tool.Name == "forget" {
			t.Fatalf("forget tool must not be exposed via MCP: %+v", list.Tools)
		}
		names[tool.Name] = true
	}
	for _, want := range []string{"remember", "recall", "health", "remember_status"} {
		if !names[want] {
			t.Fatalf("missing expected MCP tool %q: %+v", want, list.Tools)
		}
	}
}

func callTool(t *testing.T, h http.Handler, name, args string) (json.RawMessage, string) {
	t.Helper()
	reply := rpc(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
	if reply.Error != nil {
		t.Fatalf("tools/call %s %s: %+v", name, args, reply.Error)
	}
	var result struct {
		IsError           bool
		StructuredContent json.RawMessage
		Content           []struct{ Type, Text string }
	}
	requireOK(t, json.Unmarshal(reply.Result, &result))
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("invalid MCP tool result: %s", reply.Result)
	}
	if result.IsError {
		return nil, result.Content[0].Text
	}
	if result.StructuredContent == nil {
		t.Fatalf("no structured output: %s", reply.Result)
	}
	return result.StructuredContent, ""
}

func allow(t *testing.T, store *domain.Store, kind, id string, access domain.AccessLevel) {
	t.Helper()
	requireOK(t, store.SetACLOverride(t.Context(), domain.ACLOverride{TargetKind: kind, TargetID: id, AgentID: "active", Access: &access}))
}

func TestRecallExpandedQueriesSchema(t *testing.T) {
	store, eng := fixture(t)
	h := newTestServer(t, Config{Store: store, Engine: eng})
	reply := rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var list struct {
		Tools []struct {
			Name, Description string
			InputSchema       struct {
				Required   []string
				Properties map[string]struct {
					Type, Description string
					MaxItems          int
					Items             struct {
						Type      string
						MaxLength int
					}
				}
			}
		}
	}
	requireOK(t, json.Unmarshal(reply.Result, &list))
	for _, tool := range list.Tools {
		if tool.Name != "recall" {
			continue
		}
		prop := tool.InputSchema.Properties["queries"]
		if prop.Type != "array" || prop.Items.Type != "string" || prop.MaxItems != 4 ||
			prop.Items.MaxLength != recall.MaxExpandedQueryRunes ||
			!strings.Contains(prop.Description, `query="包管理器", queries=["pnpm"`) ||
			!strings.Contains(tool.Description, "queries") || !slices.Equal(tool.InputSchema.Required, []string{"query"}) {
			t.Fatalf("unexpected recall schema: %+v", tool)
		}
		return
	}
	t.Fatal("recall tool missing")
}

func TestRecallExpandedQueriesFuseAndAuditOnce(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	const ds = "write-dataset"
	locker := &trackingLocker{}
	var requestsMu sync.Mutex
	var queries []string
	var observations []RecallObservation
	eng.search = func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		if locker.held.Load() || !slices.Equal(req.Scopes, []engine.Scope{{DatasetID: ds, UserID: activePrincipalID}}) {
			t.Errorf("search scope or registry lock: %+v", req)
		}
		requestsMu.Lock()
		queries = append(queries, req.Query)
		requestsMu.Unlock()
		gc := &engine.GraphSearchContext{Entities: []engine.GraphSearchEntity{
			{DatasetID: ds, Name: "Packages", Edges: []engine.GraphSearchEdge{{Text: "primary edge"}}},
		}}
		out := engine.SearchResult{OK: true, GraphContext: gc}
		switch strings.ToLower(strings.TrimSpace(req.Query)) {
		case "manager", "tools":
			out.Hits = []engine.SearchHit{
				{DatasetID: ds, DocumentID: "both", Score: .17},
				{DatasetID: ds, DocumentID: "main", Score: .23},
			}
		case "pnpm", "yarn":
			out.Hits = []engine.SearchHit{
				{DatasetID: ds, DocumentID: "extra", Score: .01},
				{DatasetID: ds, DocumentID: "both", Score: .02},
				{DatasetID: "hidden-dataset", DocumentID: "hidden-doc"},
			}
			gc.Entities = []engine.GraphSearchEntity{
				{DatasetID: ds, Name: " Packages ", Edges: []engine.GraphSearchEdge{{Text: "expansion edge"}}},
				{DatasetID: "hidden-dataset", Name: "hidden entity"},
			}
			gc.Facts = []engine.GraphSearchFact{{DatasetID: ds, Text: "expansion fact"}, {DatasetID: "hidden-dataset", Text: "hidden fact"}}
		}
		return out, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng, RegistryLocker: locker,
		OnRecall: func(obs RecallObservation) { observations = append(observations, obs) },
	})
	docTotals := map[string]int{}
	var hashes []string
	var totalHits int
	for i, tc := range []struct {
		args          string
		queries, hits []string
	}{
		{`"query":" manager "`, []string{" manager "}, []string{"both", "main"}},
		{`"query":" Manager ","queries":[" manager ", "", " pnpm ", "PNPM"]`, []string{"Manager", "pnpm"}, []string{"both", "main", "extra"}},
		{`"query":"manager","queries":[" PNPM "]`, []string{"manager", "PNPM"}, []string{"both", "main", "extra"}},
		{`"query":"manager","queries":["yarn"]`, []string{"manager", "yarn"}, []string{"both", "main", "extra"}},
		{`"query":"tools","queries":["pnpm"]`, []string{"tools", "pnpm"}, []string{"both", "main", "extra"}},
		{`"query":"包管理器","queries":["pnpm"]`, []string{"包管理器", "pnpm"}, []string{"extra", "both"}},
	} {
		before := len(queries)
		data, msg := callTool(t, h, "recall", `{"project_id":"write",`+tc.args+`}`)
		if msg != "" {
			t.Fatal(msg)
		}
		var result struct {
			Hits         []engine.SearchHit
			GraphContext *engine.GraphSearchContext `json:"graph_context"`
		}
		requireOK(t, json.Unmarshal(data, &result))
		gotQueries := slices.Clone(queries[before:])
		slices.Sort(gotQueries)
		slices.Sort(tc.queries)
		if !slices.Equal(gotQueries, tc.queries) || int(locker.locks.Load()) != i+1 || locker.unlock.Load() != locker.locks.Load() {
			t.Fatalf("%s: engine queries=%v, registry locks=%d", tc.args, gotQueries, locker.locks.Load())
		}
		var ids []string
		for _, hit := range result.Hits {
			ids = append(ids, hit.DocumentID)
		}
		if !slices.Equal(ids, tc.hits) || strings.Contains(string(data), "hidden") {
			t.Fatalf("%s: unexpected response %s", tc.args, data)
		}
		switch i {
		case 0:
			if result.Hits[0].Score != .17 || result.Hits[1].Score != .23 || strings.Contains(string(data), `"event_id"`) {
				t.Fatalf("legacy MCP response = %s", data)
			}
		case 1, 2, 3, 4:
			gc := result.GraphContext
			if result.Hits[0].Score >= result.Hits[1].Score || result.Hits[1].Score >= result.Hits[2].Score ||
				gc == nil || len(gc.Entities) != 1 || len(gc.Entities[0].Edges) != 2 ||
				len(gc.Facts) != 1 || gc.Facts[0].Text != "expansion fact" {
				t.Fatalf("expected fused scores and graph: %s", data)
			}
		}
		if len(observations) != i+1 || observations[i].EventID == "" || len(observations[i].Hits) != len(tc.hits) {
			t.Fatalf("recall observations = %+v", observations)
		}
		var count int
		requireOK(t, store.DB().QueryRow("SELECT COUNT(*) FROM recall_events").Scan(&count))
		if count != i+1 {
			t.Fatalf("after %s, got %d events, want %d", tc.args, count, i+1)
		}
		for _, doc := range tc.hits {
			docTotals[doc]++
			count, err := store.GetRecallDocCount(t.Context(), ds, doc)
			requireOK(t, err)
			if count.TotalHits != docTotals[doc] || count.ExplicitHits != docTotals[doc] {
				t.Fatalf("after %s, recall count for %s = %+v", tc.args, doc, count)
			}
		}
		totalHits += len(tc.hits)
		stats, err := store.GetRecallQueryStats(t.Context())
		requireOK(t, err)
		if len(stats) != 1 || stats[0].TotalQueries != i+1 || stats[0].TotalHits != totalHits {
			t.Fatalf("after %s, stats = %+v", tc.args, stats)
		}
		var payloadHash string
		requireOK(t, store.DB().QueryRow("SELECT payload_hash FROM recall_events WHERE event_id=?", observations[i].EventID).Scan(&payloadHash))
		hashes = append(hashes, payloadHash)
	}
	legacy := hash([]byte(`["explicit", [["write-dataset", "both"], ["write-dataset", "main"]]]`))
	if hashes[0] != legacy || hashes[1] != hashes[2] || hashes[1] == hashes[3] || hashes[1] == hashes[4] {
		t.Fatalf("legacy or normalized query fingerprints = %v", hashes)
	}
}

func TestRecallRejectsInvalidExpandedQueriesBeforeACL(t *testing.T) {
	store, eng := fixture(t)
	configureScopes(t, store)
	locker := &trackingLocker{}
	var searches atomic.Int32
	eng.search = func(_ context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
		searches.Add(1)
		return engine.SearchResult{OK: true}, nil
	}
	h := newTestServer(t, Config{Store: store, Engine: eng, RegistryLocker: locker})
	invalid := []string{
		`"pnpm"`, `1`, `null`, `{}`, `true`, `[1]`, `[null]`, `[{}]`, `[[]]`, `[false]`, `["","","","",""]`,
		fmt.Sprintf(`[%q]`, strings.Repeat("包", recall.MaxExpandedQueryRunes+1)),
		fmt.Sprintf(`[%q]`, strings.Repeat("a", 512<<10)),
		fmt.Sprintf(`[%q]`, strings.Repeat(" ", 512<<10)),
	}
	for i, raw := range invalid {
		reply := rpc(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall","arguments":{"project_id":"write","query":"manager","queries":%s}}}`, raw))
		if reply.Error == nil || reply.Error.Code != -32602 {
			t.Fatalf("invalid queries case %d (%d JSON bytes): error = %+v", i, len(raw), reply.Error)
		}
	}
	var events int
	requireOK(t, store.DB().QueryRow("SELECT COUNT(*) FROM recall_events").Scan(&events))
	if searches.Load() != 0 || locker.locks.Load() != 0 || events != 0 {
		t.Fatalf("invalid queries reached ACL, engine, or audit: locks=%d, searches=%d, events=%d", locker.locks.Load(), searches.Load(), events)
	}
}
