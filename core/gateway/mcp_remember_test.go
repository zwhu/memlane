package gateway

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

type mcpFastPathEngine struct {
	*fakeEngine
	ingestFn  func(context.Context, engine.IngestRequest) (engine.IngestResult, error)
	extractFn func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
	searchFn  func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
}

func (e *mcpFastPathEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	if e.ingestFn != nil {
		return e.ingestFn(ctx, req)
	}
	return e.fakeEngine.Ingest(ctx, req)
}

func (e *mcpFastPathEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	if e.extractFn != nil {
		return e.extractFn(ctx, req)
	}
	return e.fakeEngine.Extract(ctx, req)
}

func (e *mcpFastPathEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	if e.searchFn != nil {
		return e.searchFn(ctx, req)
	}
	return e.fakeEngine.Search(ctx, req)
}

func setupMCPGateway(t *testing.T, activateModel bool, eng *mcpFastPathEngine) (*Server, *domain.Store, http.Handler, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })

	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "p", Name: "Project", DatasetID: "ds", Aliases: []string{dir}, AutoCapture: true,
	}))
	keyFile := filepath.Join(dir, "agent-a.key")
	const agentToken = "mcp-agent-a-secret-token"
	must(t, os.WriteFile(keyFile, []byte(agentToken+"\n"), 0o600))
	must(t, store.UpsertAgent(ctx, domain.Agent{
		ID:            "agent-a",
		Name:          "Agent A",
		PrincipalID:   "11111111-1111-4111-8111-111111111111",
		KeyFile:       keyFile,
		DefaultAccess: domain.AccessNone,
	}))
	maintain := domain.AccessMaintain
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &maintain}))

	bridgeFile := filepath.Join(dir, "bridge.token")
	must(t, os.WriteFile(bridgeFile, []byte("mcp-test-bridge-token-private-0123456789abcdef"), 0o600))
	if activateModel {
		prof, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID: "p1", Mode: "agent_bridge", BridgeKind: "codex", Model: "test-model",
		})
		must(t, err)
		must(t, store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))
	}

	mcpServer, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	must(t, err)
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: "gateway-test-management-token-24+",
		BridgeEndpoint:  "http://127.0.0.1:18888/v1",
		BridgeTokenFile: bridgeFile,
		MCPHandler:      mcpServer.Handler(),
	})
	must(t, err)
	mcpServer.SetRememberService(srv.MCPRememberService())
	return srv, store, srv.Handler(), agentToken
}

func startMCPWorker(t *testing.T, srv *Server) {
	t.Helper()
	srv.Inbox().Start(context.Background())
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		must(t, srv.Shutdown(stop))
	})
}

func mcpDocumentRequest(t *testing.T, store *domain.Store, key string) mcp.RememberRequest {
	t.Helper()
	proj, err := store.GetProject(t.Context(), "p")
	must(t, err)
	agent, err := store.GetAgent(t.Context(), "agent-a")
	must(t, err)
	return mcp.RememberRequest{
		Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
		Kind: engine.IngestKindDocument, Content: "document for " + key, IdempotencyKey: key,
	}
}

func waitMCPTask(t *testing.T, store *domain.Store, taskID, status string) domain.CaptureTaskDetail {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		detail, err := store.GetCaptureTaskDetail(ctx, taskID)
		if err == nil && detail.Item.Status == status {
			return detail
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("task %s = %q (%v), want %q", taskID, detail.Item.Status, err, status)
		}
	}
}

func callMCPTool(t *testing.T, h http.Handler, token, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	must(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(body)))
	req.Header.Set("X-Api-Key", token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
			Content           []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	must(t, json.Unmarshal(rec.Body.Bytes(), &env))
	if env.Error != nil {
		t.Fatalf("RPC error: %+v", env.Error)
	}
	if env.Result.IsError {
		return nil, env.Result.Content[0].Text
	}
	return env.Result.StructuredContent, ""
}

func TestMCPRememberQueuesOnceAndBecomesRecallable(t *testing.T) {
	for _, activeModel := range []bool{true, false} {
		t.Run(fmt.Sprintf("active_model=%t", activeModel), func(t *testing.T) {
			eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
			srv, store, handler, token := setupMCPGateway(t, activeModel, eng)
			args := map[string]any{"project_id": "p", "content": "remember this decision"}
			remember := func() map[string]any {
				result, message := callMCPTool(t, handler, token, "remember", args)
				if message != "" || result["status"] != "pending" || result["saved"] != false || result["task_id"] == "" {
					t.Fatalf("remember = %+v, %q", result, message)
				}
				return result
			}
			queued := remember()
			task := queued["task_id"].(string)
			pending, err := store.GetInboxItem(t.Context(), task)
			must(t, err)
			var payload inboxPayload
			must(t, json.Unmarshal([]byte(pending.PayloadJSON), &payload))
			const owner = "11111111-1111-4111-8111-111111111111"
			if pending.Status != "pending" || payload.UserID != owner || payload.EngineUserID != owner ||
				payload.IdempotencyKey != queued["idempotency_key"] || string(payload.Content) != `"remember this decision"` ||
				payload.SourceMeta.ExternalMetadata["agent_id"] != "agent-a" || len(eng.ingest) != 0 {
				t.Fatalf("admission did not persist the owner and payload before delivery: item=%+v payload=%+v", pending, payload)
			}
			if replay := remember(); replay["deduplicated"] != true || replay["task_id"] != task {
				t.Fatalf("duplicate re-enqueued work: %+v", replay)
			}
			status, message := callMCPTool(t, handler, token, "remember_status", map[string]any{"task_id": task})
			if message != "" || status["status"] != "pending" || status["saved"] != false {
				t.Fatalf("pending status = %+v, %q", status, message)
			}
			processExpectedInboxWork(t, srv)
			if len(eng.ingest) != 1 || eng.ingest[0].Scope.UserID != owner {
				t.Fatalf("worker did not deliver with the owner scope: %+v", eng.ingest)
			}
			status, message = callMCPTool(t, handler, token, "remember_status", map[string]any{"task_id": task})
			doc, _ := status["document_id"].(string)
			if message != "" || status["status"] != "saved" || status["saved"] != true || doc == "" {
				t.Fatalf("saved status = %+v, %q", status, message)
			}
			if replay := remember(); replay["deduplicated"] != true || replay["task_id"] != task || countRows(t, store, "messages") != 1 {
				t.Fatalf("replay after delivery changed the queue: %+v", replay)
			}
			eng.hits = []engine.SearchHit{{DatasetID: "ds", DocumentID: doc, Snippet: "remember this decision"}}
			recall, message := callMCPTool(t, handler, token, "recall", map[string]any{"project_id": "p", "query": "decision"})
			if hits, _ := recall["hits"].([]any); message != "" || len(hits) != 1 || hits[0].(map[string]any)["document_id"] != doc {
				t.Fatalf("recall = %+v, %q", recall, message)
			}
		})
	}
}

func TestMCPRememberSharesHookInboxCapacity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		activate    bool
		limitBySize bool
	}{
		{name: "inline item limit", activate: true},
		{name: "queued byte limit", limitBySize: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
			srv, store, h, token := setupMCPGateway(t, tc.activate, eng)
			hook := httptest.NewRequest(http.MethodPost, "/ingest", strings.NewReader(`{
				"project_id":"p","session_id":"s-capacity","message_id":"m-capacity",
				"kind":"capture_qa","content":{"question":"q","answer":"a"}
			}`))
			hook.Header.Set("X-Api-Key", token)
			hook.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, hook)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("hook HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var admitted struct {
				InboxID string `json:"inbox_id"`
			}
			must(t, json.Unmarshal(rec.Body.Bytes(), &admitted))
			filler, err := store.GetInboxItem(ctx, admitted.InboxID)
			must(t, err)
			if tc.limitBySize {
				srv.cfg.InboxMaxPendingBytes = int64(len(filler.PayloadJSON))
			} else {
				srv.cfg.InboxMaxPendingItems = 1
			}

			_, msg := callMCPTool(t, h, token, "remember", map[string]any{
				"project_id": "p", "content": "would exceed capacity", "idempotency_key": "mcp-capacity",
			})
			if msg != "Capture inbox capacity limit reached" {
				t.Fatalf("unexpected capacity error: %q", msg)
			}
			if _, err := store.GetCaptureReceipt(ctx, "mcp-capacity"); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("rejected remember left a receipt: %v", err)
			}
			if got := countRows(t, store, "messages"); got != 1 || len(eng.calls) != 0 {
				t.Fatalf("rejected remember changed the inbox or reached Cognee: rows=%d calls=%v", got, eng.calls)
			}
		})
	}
}

func TestMCPRememberTemporaryFailureAfterProjectRemoval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	entered, release := make(chan struct{}), make(chan struct{})
	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	eng.ingestFn = func(ctx context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
		close(entered)
		select {
		case <-release:
			return engine.IngestResult{}, engine.ErrUnavailable
		case <-ctx.Done():
			return engine.IngestResult{}, ctx.Err()
		}
	}
	srv, store, h, token := setupMCPGateway(t, true, eng)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(`{
		"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
			"name":"remember","arguments":{"project_id":"p","content":"note","idempotency_key":"removed-inline"}
		}
	}`))
	req.Header.Set("X-Api-Key", token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		h.ServeHTTP(rec, req)
	}()
	defer func() {
		cancel()
		<-finished
	}()

	select {
	case <-entered:
	case <-finished:
		t.Fatalf("remember did not reach the engine: %s", rec.Body.String())
	}
	taskID := tupleDigest("mcp", "agent-a", "ds", "removed-inline")
	item, err := store.GetInboxItem(ctx, taskID)
	must(t, err)
	if item.Status != "processing" {
		t.Fatalf("inline task before removal: %+v", item)
	}
	request(t, srv, http.MethodDelete, "/api/projects/p", "", map[string]string{
		"Authorization": "Bearer " + srv.cfg.ManagementToken,
	}, http.StatusNoContent)
	close(release)
	<-finished

	response := decodeResponse[struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}](t, rec)
	if rec.Code != http.StatusOK || !response.Result.IsError ||
		len(response.Result.Content) != 1 || response.Result.Content[0].Text != "Access denied" {
		t.Fatalf("remember incorrectly reported work on the removed project: %d %s", rec.Code, rec.Body.String())
	}
	item, err = store.GetInboxItem(ctx, taskID)
	must(t, err)
	if item.Status != "cancelled_project_removed" {
		t.Fatalf("inline task after temporary failure: %+v", item)
	}
}

func TestMCPRememberStatusACLIsolation(t *testing.T) {
	ctx := context.Background()
	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	_, store, h, tokenA := setupMCPGateway(t, false, eng)

	// Register Agent B with maintain access to the same project.
	dir := t.TempDir()
	keyB := filepath.Join(dir, "agent-b.key")
	const tokenB = "mcp-agent-b-secret-token"
	must(t, os.WriteFile(keyB, []byte(tokenB+"\n"), 0o600))
	must(t, store.UpsertAgent(ctx, domain.Agent{
		ID:            "agent-b",
		Name:          "Agent B",
		KeyFile:       keyB,
		DefaultAccess: domain.AccessMaintain,
	}))

	res, errMsg := callMCPTool(t, h, tokenA, "remember", map[string]any{
		"project_id": "p",
		"content":    "private to agent A",
	})
	if errMsg != "" {
		t.Fatalf("agent A remember failed: %s", errMsg)
	}
	taskID := res["task_id"].(string)

	// Agent B cannot query Agent A's task.
	if _, msg := callMCPTool(t, h, tokenB, "remember_status", map[string]any{"task_id": taskID}); msg != "Access denied" {
		t.Fatalf("agent B must be denied reading agent A task, got %q", msg)
	}
	// Agent A with read-only access can still query its own task.
	read := domain.AccessRead
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &read}))
	if statusRes, msg := callMCPTool(t, h, tokenA, "remember_status", map[string]any{"task_id": taskID}); msg != "" || statusRes["task_id"] != taskID {
		t.Fatalf("agent A with read access should succeed: %+v (%q)", statusRes, msg)
	}
	// Agent A with revoked access (none) is denied.
	none := domain.AccessNone
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &none}))
	if _, msg := callMCPTool(t, h, tokenA, "remember_status", map[string]any{"task_id": taskID}); msg != "Access denied" {
		t.Fatalf("agent A with revoked access must be denied, got %q", msg)
	}
}

func TestMCPRememberUncoveredDocumentStaysUnconfirmedAcrossReplay(t *testing.T) {
	ctx := context.Background()
	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	var ingests, extracts atomic.Int32
	eng.ingestFn = func(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
		ingests.Add(1)
		return engine.IngestResult{OK: true, EntryID: "raw-entry", DocumentID: "doc-a"}, nil
	}
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		extracts.Add(1)
		must(t, req.OnDispatched())
		return engine.ExtractResult{OK: true, TouchedDocIDs: []string{"unrelated-doc"}}, nil
	}
	srv, store, h, token := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	args := map[string]any{"project_id": "p", "content": "document", "idempotency_key": "uncovered"}
	result, msg := callMCPTool(t, h, token, "remember", args)
	if msg != "" || result["status"] != "unconfirmed" || result["saved"] != false || result["entry_id"] != "raw-entry" || result["document_id"] != "doc-a" {
		t.Fatalf("remember = %+v, %q", result, msg)
	}
	taskID := result["task_id"].(string)
	must(t, srv.Inbox().Stop(ctx))
	_, _, err := store.RecoverStaleProcessing(ctx)
	must(t, err)
	replay, msg := callMCPTool(t, h, token, "remember", args)
	if msg != "" || replay["status"] != "unconfirmed" || replay["task_id"] != taskID || replay["saved"] != false {
		t.Fatalf("remember replay = %+v, %q", replay, msg)
	}
	status, msg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": taskID})
	if msg != "" || status["status"] != "unconfirmed" || status["saved"] != false || status["entry_id"] != "raw-entry" {
		t.Fatalf("remember_status = %+v, %q", status, msg)
	}
	worked, err := srv.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || extracts.Load() != 1 || ingests.Load() != 1 {
		t.Fatalf("unknown result reran work: worked=%t ingests=%d extracts=%d", worked, ingests.Load(), extracts.Load())
	}
}

func TestMCPUnassociatedWorkspacesReachGatewayDiscovery(t *testing.T) {
	const agentID = "workspace-test-agent"
	const token = "mcp-workspace-test-agent-token"
	var mcpServer *mcp.Server
	srv, store, _ := testServer(t, func(cfg *Config) {
		var err error
		mcpServer, err = mcp.NewServer(mcp.Config{Store: cfg.Store, Engine: cfg.Engine})
		must(t, err)
		cfg.AgentTokens[agentID] = token
		cfg.MCPHandler = mcpServer.Handler()
	})
	mcpServer.SetRememberService(srv.MCPRememberService())
	mcpServer.SetRegistryLocker(srv.RegistryLocker())
	mcpServer.SetUnassociatedWorkspaceObserver(srv.ObserveUnassociatedWorkspace)
	must(t, store.UpsertAgent(t.Context(), domain.Agent{ID: agentID, Name: "Workspace test Codex", Kind: "codex"}))

	root := t.TempDir()
	repo := filepath.Join(root, "recall-repo")
	subdir := filepath.Join(repo, "pkg", "worker")
	rememberPath := filepath.Join(root, "remember-workspace")
	unknownPath := filepath.Join(root, "explicit-project-workspace")
	for _, path := range []string{filepath.Join(repo, ".git"), subdir, rememberPath, unknownPath} {
		must(t, os.MkdirAll(path, 0o700))
	}

	callDenied := func(tool string, args map[string]any) {
		t.Helper()
		if _, msg := callMCPTool(t, srv.Handler(), token, tool, args); msg != "Access denied" {
			t.Fatalf("%s with %v returned %q, want Access denied", tool, args, msg)
		}
	}
	list := func() []discoveredWorkspaceView {
		t.Helper()
		return decodeResponse[[]discoveredWorkspaceView](t, manage(t, srv, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK))
	}
	wantObservation := func(rows []discoveredWorkspaceView, path, source string) {
		t.Helper()
		for _, row := range rows {
			if row.Path == path && row.Name == filepath.Base(path) && row.LastSource == source &&
				row.AgentID == agentID && row.AgentKind == "codex" && row.SeenCount == 1 {
				return
			}
		}
		t.Fatalf("missing %s observation for %q: %+v", source, path, rows)
	}

	callDenied("recall", map[string]any{"project_path": subdir, "query": "architecture"})
	rows := list()
	if len(rows) != 1 {
		t.Fatalf("expected one observation after recall, got %+v", rows)
	}
	wantObservation(rows, repo, "mcp_recall")

	callDenied("remember", map[string]any{"project_path": rememberPath, "content": "workspace note"})
	rows = list()
	if len(rows) != 2 {
		t.Fatalf("expected two observations after remember, got %+v", rows)
	}
	wantObservation(rows, repo, "mcp_recall")
	wantObservation(rows, rememberPath, "mcp_remember")

	for _, tool := range []struct{ name, input string }{{"recall", "query"}, {"remember", "content"}} {
		args := map[string]any{"project_id": "unknown-project", tool.input: "workspace note"}
		callDenied(tool.name, args)
		if got := list(); !slices.Equal(got, rows) {
			t.Fatalf("%s with unknown project ID changed discovered workspaces: %+v", tool.name, got)
		}
		args["project_path"] = unknownPath
		callDenied(tool.name, args)
		if got := list(); !slices.Equal(got, rows) {
			t.Fatalf("%s with unknown project ID and path %q changed discovered workspaces: %+v", tool.name, unknownPath, got)
		}
	}
}

func TestRememberArchiveRejectsInvalidAndRepairsSummaryOnAbort(t *testing.T) {
	ctx := t.Context()
	calls := 0
	fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	fake.ingestFn = func(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
		calls++
		return engine.IngestResult{}, engine.ErrInvalidArgument
	}
	server, store, _, _ := setupMCPGateway(t, true, fake)
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	agent, err := store.GetAgent(ctx, "agent-a")
	must(t, err)
	for i, content := range []string{`"plain text"`, `[1,2]`, `{"question":3}`, `{"question":"good","answer":"good"}`} {
		_, err := server.MCPRememberService().Remember(ctx, mcp.RememberRequest{
			Agent: agent, Project: project, ReceiptUser: agent.ID, Kind: engine.IngestKindCaptureQA,
			IdempotencyKey: fmt.Sprint(i), Content: json.RawMessage(content),
		})
		expected := domain.ErrInvalidArgument
		if i == 3 {
			expected = engine.ErrInvalidArgument
		}
		if !errors.Is(err, expected) {
			t.Fatalf("remember(%s) error = %v, want %v", content, err, expected)
		}
	}
	var count int
	must(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM conversation WHERE record_kind IN ('message','archive_session')`).Scan(&count))
	if count != 0 || calls != 1 {
		t.Fatalf("abort left %d messages or summaries, ingest called %d times", count, calls)
	}
}

func TestRememberArchiveRejectsOriginalKnownFieldTypesBeforeRetention(t *testing.T) {
	fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	_, store, handler, token := setupMCPGateway(t, true, fake)
	for _, c := range []struct {
		kind    engine.IngestKind
		content string
	}{
		{engine.IngestKindCaptureTrace, `{"status":"error","error_message":7,"result":{"stderr":"failure"}}`},
		{engine.IngestKindCaptureQA, `{"question":null,"answer":null}`},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"remember",
			"arguments":{"project_id":"p","kind":%q,"idempotency_key":%q,"content":%q}}}`, c.kind, c.kind, c.content)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("X-Api-Key", token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		reply := decodeResponse[struct {
			Result json.RawMessage
			Error  struct{ Code int }
		}](t, rec)
		if rec.Code != 200 || reply.Error.Code != -32602 || reply.Result != nil {
			t.Fatalf("%s must return JSON-RPC invalid params, got HTTP %d: %s", c.kind, rec.Code, rec.Body.String())
		}
	}
	if countRows(t, store, "messages") != 0 || len(fake.ingest) != 0 {
		t.Fatal("invalid content reached the archive or engine")
	}
}

type mcpRememberOutcome struct {
	reply mcp.RememberResult
	err   error
}

func TestMCPRememberRestartBeforeAndAfterAtomicHandoff(t *testing.T) {
	for _, handedOff := range []bool{false, true} {
		t.Run(fmt.Sprintf("handed_off=%t", handedOff), func(t *testing.T) {
			var ingests, extracts atomic.Int32
			eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
			eng.ingestFn = func(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
				ingests.Add(1)
				return engine.IngestResult{OK: true, EntryID: "restart-entry", DocumentID: "restart-doc"}, nil
			}
			eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
				extracts.Add(1)
				return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
			}
			srv, store, _, _ := setupMCPGateway(t, true, eng)
			ctx := t.Context()
			req := mcpDocumentRequest(t, store, "restart-atomic-handoff")
			taskID := tupleDigest("mcp", req.Agent.ID, req.Project.DatasetID, req.IdempotencyKey)
			if handedOff {
				reply, err := srv.MCPRememberService().Remember(ctx, req)
				must(t, err)
				if reply.TaskID != taskID || reply.Status != "queued" || reply.EntryID != "restart-entry" {
					t.Fatalf("expected confirmed handoff before shutdown: %+v", reply)
				}
			} else {
				claimed, err := store.SubmitRememberCapture(ctx, domain.EnqueueCaptureInput{
					Receipt: domain.CaptureReceipt{CaptureKey: req.IdempotencyKey, UserID: req.ReceiptUser,
						DatasetID: req.Project.DatasetID, MessageID: req.IdempotencyKey, PayloadSHA256: "before-confirm", EntryType: string(req.Kind)},
					Inbox: domain.CaptureInboxItem{ID: taskID, ProjectID: req.Project.ID, DatasetID: req.Project.DatasetID,
						AgentID: req.Agent.ID, CaptureKey: req.IdempotencyKey, Kind: string(req.Kind), PayloadJSON: `{"content":"crash recovery document"}`},
				}, nil, true)
				must(t, err)
				if !claimed.ClaimedInline || claimed.InboxItem.Status != "processing" {
					t.Fatalf("expected interrupted inline claim, got %+v", claimed)
				}
			}
			must(t, srv.Shutdown(ctx))
			path := store.Path()
			must(t, store.Close())
			reopened, err := domain.OpenStore(path)
			must(t, err)
			t.Cleanup(func() { must(t, reopened.Close()) })
			cfg := srv.cfg
			cfg.Store = reopened
			restarted, err := NewServer(cfg)
			must(t, err)
			startMCPWorker(t, restarted)
			waitMCPTask(t, reopened, taskID, "succeeded")
			got, err := restarted.MCPRememberService().LookupTask(ctx, req.Agent, taskID)
			must(t, err)
			if !got.Saved || got.EntryID != "restart-entry" || ingests.Load() != 1 || extracts.Load() != 1 {
				t.Fatalf("recovered task = %+v, ingest/extract = %d/%d", got, ingests.Load(), extracts.Load())
			}
		})
	}
}

func TestMCPRememberTerminalExtractionFailureReturnsSafeResultWithTaskID(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	eng.extractFn = func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
		return engine.ExtractResult{}, fmt.Errorf("terminal extraction validation: %s: %w", extractionTestSecret, engine.ErrInvalidArgument)
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	reply, err := srv.MCPRememberService().Remember(t.Context(), mcpDocumentRequest(t, store, "terminal-extraction"))
	must(t, err)
	if reply.OK || reply.Status != "failed" || reply.Saved || reply.TaskID == "" || reply.Message == "" {
		t.Fatalf("terminal remember result = %+v", reply)
	}
	requireSecretFree(t, reply.Message)
	detail := waitMCPTask(t, store, reply.TaskID, "failed")
	requireSecretFree(t, detail.Item.LastError)
}
