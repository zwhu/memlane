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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

type mcpFastPathEngine struct {
	*fakeEngine
	ingestFn          func(context.Context, engine.IngestRequest) (engine.IngestResult, error)
	extractFn         func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
	searchFn          func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
	snapshotCatalogFn func(context.Context, []engine.CatalogDatasetTarget, engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error)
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

func (e *mcpFastPathEngine) SnapshotCatalog(ctx context.Context, targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
	if e.snapshotCatalogFn != nil {
		return e.snapshotCatalogFn(ctx, targets, opts)
	}
	return &engine.CatalogSnapshot{}, nil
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

func TestMCPRememberFastPathSyncAndRecallable(t *testing.T) {
	ctx := context.Background()
	var store *domain.Store
	var mu sync.Mutex
	var ingested []engine.IngestRequest
	var extracted []engine.ExtractRequest
	syncCalls := 0
	readyDocs := map[string]string{}

	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	eng.ingestFn = func(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		mu.Lock()
		defer mu.Unlock()
		ingested = append(ingested, req)
		receipt, err := store.GetCaptureReceipt(ctx, req.IdempotencyKey)
		if err != nil || receipt.Status != "pending" {
			t.Fatalf("engine invoked without a pending receipt: %+v (%v)", receipt, err)
		}
		return engine.IngestResult{OK: true, EntryID: "doc-fast-1", DocumentID: "doc-fast-1"}, nil
	}
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		mu.Lock()
		defer mu.Unlock()
		extracted = append(extracted, req)
		for _, id := range req.DocIDs {
			readyDocs[id] = "fast path memory"
		}
		return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
	}
	eng.searchFn = func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		mu.Lock()
		defer mu.Unlock()
		hits := make([]engine.SearchHit, 0, len(readyDocs))
		for id, text := range readyDocs {
			hits = append(hits, engine.SearchHit{DatasetID: "ds", DocumentID: id, Title: "Memory", Snippet: text})
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}
	eng.snapshotCatalogFn = func(_ context.Context, _ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		syncCalls++
		return &engine.CatalogSnapshot{}, nil
	}

	srv, store, h, token := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	wantDigest, err := srv.expectedActiveModelDigest(ctx)
	must(t, err)

	res, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id": "p",
		"content":    "fast path memory",
	})
	if errMsg != "" {
		t.Fatalf("remember failed: %s", errMsg)
	}
	if res["status"] != "saved" || res["saved"] != true || res["entry_id"] != "doc-fast-1" ||
		res["document_id"] != "doc-fast-1" || res["deduplicated"] != false || res["task_id"] == "" {
		t.Fatalf("unexpected fast path result: %+v", res)
	}
	func() {
		mu.Lock()
		defer mu.Unlock()
		if len(ingested) != 1 || ingested[0].Scope.UserID != "11111111-1111-4111-8111-111111111111" {
			t.Fatalf("ingest did not preserve user_id: %+v", ingested)
		}
		if len(extracted) != 1 || extracted[0].ExpectedModelDigest != wantDigest ||
			extracted[0].Mode != engine.ExtractModeDocuments || !slices.Equal(extracted[0].DocIDs, []string{"doc-fast-1"}) ||
			len(extracted[0].SessionIDs) != 0 || extracted[0].Scope.UserID != "11111111-1111-4111-8111-111111111111" {
			t.Fatalf("extract mismatch: got %+v want digest %q", extracted, wantDigest)
		}
		if syncCalls != 1 {
			t.Fatalf("expected SyncCatalog called once, got %d", syncCalls)
		}

	}()

	// Immediately recallable.
	recallRes, errMsg := callMCPTool(t, h, token, "recall", map[string]any{"project_id": "p", "query": "fast path"})
	if errMsg != "" {
		t.Fatalf("recall failed: %s", errMsg)
	}
	hits, _ := recallRes["hits"].([]any)
	if len(hits) != 1 {
		t.Fatalf("expected 1 recall hit immediately after fast path, got %+v", recallRes)
	}

	// Task status lookup reflects succeeded/saved.
	taskID, _ := res["task_id"].(string)
	statusRes, errMsg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": taskID})
	if errMsg != "" {
		t.Fatalf("remember_status failed: %s", errMsg)
	}
	if statusRes["status"] != "succeeded" || statusRes["saved"] != true || statusRes["document_id"] != "doc-fast-1" {
		t.Fatalf("unexpected remember_status: %+v", statusRes)
	}

	// Deterministic retry without idempotency_key deduplicates without calling engine again.
	replay, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id": "p",
		"content":    "fast path memory",
	})
	if errMsg != "" || replay["deduplicated"] != true || replay["status"] != "saved" || replay["task_id"] != taskID {
		t.Fatalf("unexpected replay result: %+v (%q)", replay, errMsg)
	}
	if _, msg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id": "p", "content": "changed content", "idempotency_key": res["idempotency_key"],
	}); !strings.Contains(msg, "conflicts") {
		t.Fatalf("changed replay should conflict: %q", msg)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ingested) != 1 || len(extracted) != 1 {
		t.Fatalf("replay should not re-invoke engine: ingested=%d extracted=%d", len(ingested), len(extracted))
	}
	inboxItem, err := store.GetInboxItem(ctx, taskID)
	must(t, err)
	if inboxItem.Status != "succeeded" {
		t.Fatalf("inbox item status = %q, want succeeded", inboxItem.Status)
	}
	receipt, err := store.GetCaptureReceipt(ctx, inboxItem.CaptureKey)
	must(t, err)
	if receipt.Status != "saved" || receipt.EntryID != "doc-fast-1" {
		t.Fatalf("final receipt: %+v", receipt)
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
			if got := countRows(t, store, "capture_messages"); got != 1 || len(eng.calls) != 0 {
				t.Fatalf("rejected remember changed the inbox or reached Cognee: rows=%d calls=%v", got, eng.calls)
			}
		})
	}
}

func TestMCPRememberFallbackQueueWhenModelUnverifiedPreservesUserID(t *testing.T) {
	ctx := context.Background()
	ingestCalls := 0
	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	eng.ingestFn = func(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
		ingestCalls++
		return engine.IngestResult{OK: true, DocumentID: "should-not-run"}, nil
	}

	_, store, h, token := setupMCPGateway(t, false, eng)

	res, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id": "p",
		"content":    "queued when model unverified",
	})
	if errMsg != "" {
		t.Fatalf("remember failed: %s", errMsg)
	}
	if res["status"] != "queued" || res["saved"] != false || res["message"] != mcpQueuedMessage || res["task_id"] == "" {
		t.Fatalf("unexpected queued response: %+v", res)
	}
	if ingestCalls != 0 {
		t.Fatalf("engine ingest should not run when model is unverified, got %d", ingestCalls)
	}

	taskID := res["task_id"].(string)
	item, err := store.GetInboxItem(ctx, taskID)
	must(t, err)
	if item.Status != "pending" {
		t.Fatalf("inbox status = %q, want pending", item.Status)
	}
	var payload map[string]any
	must(t, json.Unmarshal([]byte(item.PayloadJSON), &payload))
	if payload["user_id"] != "11111111-1111-4111-8111-111111111111" ||
		payload["engine_user_id"] != "11111111-1111-4111-8111-111111111111" ||
		payload["extract_mode"] != "default" ||
		payload["idempotency_key"] != res["idempotency_key"] {
		t.Fatalf("payload_json contract mismatch: %+v", payload)
	}
	if _, hasContent := payload["content"]; !hasContent {
		t.Fatalf("payload_json missing content: %+v", payload)
	}
	if _, hasSourceMeta := payload["source_meta"]; !hasSourceMeta {
		t.Fatalf("payload_json missing source_meta: %+v", payload)
	}

	// Duplicate retry while queued returns deduplicated queued result without double enqueue.
	replay, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id": "p",
		"content":    "queued when model unverified",
	})
	if errMsg != "" || replay["status"] != "queued" || replay["deduplicated"] != true || replay["task_id"] != taskID {
		t.Fatalf("unexpected queued replay: %+v (%q)", replay, errMsg)
	}

	statusRes, errMsg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": taskID})
	if errMsg != "" || statusRes["status"] != "pending" || statusRes["saved"] != false {
		t.Fatalf("unexpected queued remember_status: %+v (%q)", statusRes, errMsg)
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

func TestRememberArchiveInlineAndQueuedUseTheSameProjection(t *testing.T) {
	for _, kind := range []engine.IngestKind{engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace} {
		t.Run(string(kind), func(t *testing.T) {
			var inlineProjection string
			for _, inline := range []bool{true, false} {
				t.Run(fmt.Sprint("inline=", inline), func(t *testing.T) {
					var mu sync.Mutex
					var requests []engine.IngestRequest
					fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
					fake.ingestFn = func(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
						mu.Lock()
						requests = append(requests, req)
						mu.Unlock()
						return engine.IngestResult{OK: true, EntryID: "archived-entry", DocumentID: "archived-entry"}, nil
					}
					server, store, h, token := setupMCPGateway(t, true, fake)
					ctx := t.Context()
					if inline {
						startMCPWorker(t, server)
					} else {
						server.generationMu.Lock()
					}
					fields := map[string]any{"question": "  archived question  ", "answer": "answer", "time": "2026-12-01T09:00:00.000123+08:00", "extension": 12}
					if kind == engine.IngestKindCaptureTrace {
						fields["status"] = "unknown"
						fields["origin_function"] = "memlane.read_archive"
						fields["method_params"] = map[string]any{"path": "readme.md"}
						fields["method_return_value"] = strings.Repeat("h", 2500) + "middle-original" + strings.Repeat("t", 2500)
					}
					raw, err := json.Marshal(fields)
					must(t, err)
					args := map[string]any{"project_id": "p", "kind": string(kind), "content": string(raw), "idempotency_key": "key"}
					reply, msg := callMCPTool(t, h, token, "remember", args)
					if !inline {
						server.generationMu.Unlock()
					}
					if msg != "" || reply["task_id"] == nil {
						t.Fatalf("remember: %v / %s", reply, msg)
					}
					taskID := reply["task_id"].(string)
					var archive, origin, title, event, purpose, version, manual, engineUser, session, message string
					must(t, store.DB().QueryRowContext(ctx, `SELECT archive_state,json_extract(payload_json,'$.capture_origin'),
						archive_title,event_at,delivery_purpose,delivery_policy_version,archive_manual_requested_at,
						json_extract(payload_json,'$.engine_user_id'),session_id,message_id FROM capture_messages WHERE id=?`, taskID).
						Scan(&archive, &origin, &title, &event, &purpose, &version, &manual, &engineUser, &session, &message))
					if archive != "available" || origin != "mcp_remember" || event != "2026-12-01T01:00:00.000123+00:00" ||
						purpose != "" || version != "" || manual != "" || engineUser != "11111111-1111-4111-8111-111111111111" ||
						session != "key" || message != "key" || kind == engine.IngestKindCaptureTrace && title != "" ||
						kind == engine.IngestKindCaptureQA && title != "archived question" {
						t.Fatalf("wrong scope or archive policy: %q %q %q %q %q %q %q %q %q %q", archive, origin, title, event, purpose, version, manual, engineUser, session, message)
					}
					if !inline {
						if reply["status"] != "queued" || len(requests) != 0 {
							t.Fatalf("queued path called Engine inline: %v", reply)
						}
						disable := false
						must(t, store.UpdateToolGraphSettings(ctx, "p", &disable, domain.NowUTCMicro()))
						worked, err := server.inbox.ProcessOnce(ctx)
						must(t, err)
						if !worked {
							t.Fatal("explicit save did not reach worker")
						}
					}
					mu.Lock()
					defer mu.Unlock()
					if len(requests) != 1 {
						t.Fatalf("engine calls = %d", len(requests))
					}
					stored, err := json.Marshal(requests[0].Content)
					must(t, err)
					item, err := store.GetInboxItem(ctx, taskID)
					must(t, err)
					var payload inboxPayload
					must(t, json.Unmarshal([]byte(item.PayloadJSON), &payload))
					if string(stored) != string(payload.Content) || strings.Contains(string(stored), "capture_origin") {
						t.Fatal("Native received a different projection from the persisted one")
					}
					if inline {
						inlineProjection = digest(stored)
					} else if digest(stored) != inlineProjection {
						t.Fatal("inline and queued projection hashes differ")
					}
					if kind == engine.IngestKindCaptureTrace {
						if strings.Contains(string(stored), "middle-original") || !strings.Contains(string(stored), "⟦omitted") {
							t.Fatal("explicit Trace projection kept its middle")
						}
						conflict := strings.Replace(string(raw), "middle-original", "middle-changed", 1)
						changed := map[string]any{"project_id": "p", "kind": string(kind), "content": conflict, "idempotency_key": "key"}
						if _, msg := callMCPTool(t, h, token, "remember", changed); msg == "" {
							t.Fatal("changed omitted bytes reused the receipt")
						}
					}
					replay, msg := callMCPTool(t, h, token, "remember", args)
					if msg != "" || replay["task_id"] != taskID || replay["deduplicated"] != true || len(requests) != 1 {
						t.Fatalf("replay did not keep the original task: %v / %s", replay, msg)
					}
					_, err = store.PruneSucceededInboxPayloads(ctx, domain.FormatUTCMicro(time.Now().Add(8*24*time.Hour)))
					must(t, err)
					var rows int
					reads := countRetiredFileReadRows(t, store)
					must(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM capture_messages WHERE id=? AND archive_state='available' AND payload_json<>'{}'`, taskID).Scan(&rows))
					if reads != 0 || rows != 1 {
						t.Fatalf("explicit archive pruned or indexed as a read: archive=%d reads=%d", rows, reads)
					}
				})
			}
		})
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
	if countRows(t, store, "capture_messages") != 0 || len(fake.ingest) != 0 {
		t.Fatal("invalid content reached the archive or engine")
	}
}

type mcpRememberOutcome struct {
	reply mcp.RememberResult
	err   error
}

func awaitMCPBarrier[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting at MCP test barrier")
		var zero T
		return zero
	}
}

func requireMCPRememberDenied(t *testing.T, got mcpRememberOutcome, want error) {
	t.Helper()
	if !errors.Is(got.err, want) || got.reply != (mcp.RememberResult{}) {
		t.Fatalf("remember returned %+v / %v, want empty result and %v", got.reply, got.err, want)
	}
}

func setMCPRememberAccess(t *testing.T, store *domain.Store, access domain.AccessLevel) {
	t.Helper()
	must(t, store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &access,
	}))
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
