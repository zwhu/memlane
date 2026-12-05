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
		Projector:       eng,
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

func TestMCPRememberFallbackOnEngineFailureAndResumeWithoutDoubleIngest(t *testing.T) {
	ctx := context.Background()
	var ingestCalls, extractCalls atomic.Int32
	var failExtract atomic.Bool
	failExtract.Store(true)

	eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
	eng.ingestFn = func(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		ingestCalls.Add(1)
		if req.IdempotencyKey == "bad-4xx" {
			return engine.IngestResult{}, engine.ErrInvalidArgument
		}
		if req.IdempotencyKey == "engine-down" {
			return engine.IngestResult{}, engine.ErrUnavailable
		}
		return engine.IngestResult{OK: true, EntryID: "entry-resume-1", DocumentID: "entry-resume-1"}, nil
	}
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		extractCalls.Add(1)
		if failExtract.Load() {
			return engine.ExtractResult{}, &engine.EngineError{Code: "official_extract_failed", StatusCode: 503, Err: engine.ErrUnavailable}
		}
		return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
	}

	srv, store, h, token := setupMCPGateway(t, true, eng)

	// 1. Engine unavailable during Ingest -> queued in inbox.
	queuedRes, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
		"project_id":      "p",
		"content":         "engine down note",
		"idempotency_key": "engine-down",
	})
	if errMsg != "" || queuedRes["status"] != "queued" || queuedRes["saved"] != false {
		t.Fatalf("expected queued on engine unavailable, got %+v (%q)", queuedRes, errMsg)
	}
	// Mark this first item succeeded so ProcessOnce picks up the second item below.
	downTaskID := queuedRes["task_id"].(string)
	_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET status='succeeded' WHERE id=?`, downTaskID)
	must(t, err)

	// 2. 4xx validation rejection -> NOT queued, receipt cleaned up.
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "remember", "arguments": map[string]any{
			"project_id": "p", "content": "bad", "idempotency_key": "bad-4xx",
		}},
	})
	must(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(body)))
	req.Header.Set("X-Api-Key", token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if _, err := store.GetCaptureReceipt(ctx, "bad-4xx"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected 4xx rejected receipt aborted, got %v", err)
	}

	// 3. Ingest succeeds, Extract reports failure -> receipt saved, inbox pending; worker resumes Extract without re-ingesting.
	ingestCalls.Store(0)
	startMCPWorker(t, srv)
	svc := &mcpRememberService{server: srv, fastPathTimeout: 350 * time.Millisecond}
	res, err := svc.Remember(ctx, mcpDocumentRequest(t, store, "resume-extract"))
	must(t, err)
	if res.Status != "queued" || res.Saved || res.EntryID != "entry-resume-1" {
		t.Fatalf("expected queued after extract failure, got %+v", res)
	}
	if ingestCalls.Load() != 1 || extractCalls.Load() != 1 {
		t.Fatalf("expected 1 ingest and 1 failed extract, got %d/%d", ingestCalls.Load(), extractCalls.Load())
	}
	must(t, srv.Inbox().Stop(ctx))
	srv.Inbox().resetExtractBackoff()
	failExtract.Store(false)
	worked, err := srv.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected inbox worker to process queued item")
	}
	if ingestCalls.Load() != 1 || extractCalls.Load() != 2 {
		t.Fatalf("worker should skip duplicate Ingest and resume Extract: ingest=%d extract=%d", ingestCalls.Load(), extractCalls.Load())
	}
	taskID := res.TaskID
	statusRes, errMsg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": taskID})
	if errMsg != "" || statusRes["status"] != "succeeded" || statusRes["saved"] != true || statusRes["entry_id"] != "entry-resume-1" {
		t.Fatalf("expected succeeded after worker resume, got %+v (%q)", statusRes, errMsg)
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

func TestMCPRememberR1Fixes(t *testing.T) {
	ctx := context.Background()

	t.Run("R1-01_finalize_independent_context_after_slow_extract", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		eng.ingestFn = func(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
			return engine.IngestResult{OK: true, EntryID: "doc-slow-1", DocumentID: "doc-slow-1"}, nil
		}
		eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			time.Sleep(70 * time.Millisecond)
			return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
		}
		srv, store, _, _ := setupMCPGateway(t, true, eng)
		startMCPWorker(t, srv)
		svc := &mcpRememberService{server: srv, fastPathTimeout: time.Second, finalizeTimeout: 40 * time.Millisecond}
		proj, err := store.GetProject(ctx, "p")
		must(t, err)
		agent, err := store.GetAgent(ctx, "agent-a")
		must(t, err)
		res, err := svc.Remember(ctx, mcp.RememberRequest{
			Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
			Kind: engine.IngestKindDocument, Content: "slow extract ok", IdempotencyKey: "r1-01-key",
		})
		must(t, err)
		if !res.Saved || res.Status != "saved" {
			t.Fatalf("expected saved despite extract > finalizeTimeout: %+v", res)
		}
		item, err := store.GetInboxItem(ctx, res.TaskID)
		must(t, err)
		if item.Status != "succeeded" {
			t.Fatalf("inbox status = %q, want succeeded", item.Status)
		}
	})

	t.Run("R1-03_legacy_saved_receipt_compat_and_task_backfill", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		_, store, h, token := setupMCPGateway(t, true, eng)
		legacyReq := engine.IngestRequest{
			Scope:          engine.Scope{DatasetID: "ds", UserID: "11111111-1111-4111-8111-111111111111"},
			Kind:           engine.IngestKindDocument,
			IdempotencyKey: "legacy-key-1",
			Content:        "legacy saved body",
			SourceMeta:     engine.SourceMeta{},
		}
		legacyRaw, err := json.Marshal(legacyReq)
		must(t, err)
		_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: "legacy-key-1", UserID: "11111111-1111-4111-8111-111111111111",
			DatasetID: "ds", SessionID: "legacy-key-1", MessageID: "legacy-key-1",
			PayloadSHA256: digest(legacyRaw), EntryType: string(engine.IngestKindDocument),
		})
		must(t, err)
		must(t, store.MarkCaptureReceiptSaved(ctx, "legacy-key-1", "legacy-doc-9"))

		res, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
			"project_id": "p", "content": "legacy saved body", "idempotency_key": "legacy-key-1",
		})
		if errMsg != "" || res["status"] != "saved" || res["saved"] != true || res["deduplicated"] != true || res["entry_id"] != "legacy-doc-9" {
			t.Fatalf("legacy saved replay failed: %+v (%q)", res, errMsg)
		}
		taskID := fmt.Sprint(res["task_id"])
		statusRes, errMsg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": taskID})
		if errMsg != "" || statusRes["status"] != "succeeded" || statusRes["saved"] != true || statusRes["entry_id"] != "legacy-doc-9" {
			t.Fatalf("legacy backfilled task_id not queryable: %+v (%q)", statusRes, errMsg)
		}
	})

	t.Run("R1-05_shared_principal_agent_isolation", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		_, store, h, tokenA := setupMCPGateway(t, false, eng)
		dir := t.TempDir()
		keyC := filepath.Join(dir, "agent-c.key")
		const tokenC = "mcp-agent-c-secret-token"
		must(t, os.WriteFile(keyC, []byte(tokenC+"\n"), 0o600))
		must(t, store.UpsertAgent(ctx, domain.Agent{
			ID: "agent-c", Name: "Agent C", PrincipalID: "11111111-1111-4111-8111-111111111111",
			KeyFile: keyC, DefaultAccess: domain.AccessMaintain,
		}))

		// Agent A enqueues a task with explicit key, then mark it failed.
		resA, errMsg := callMCPTool(t, h, tokenA, "remember", map[string]any{
			"project_id": "p", "content": "shared key note", "idempotency_key": "shared-explicit-key",
		})
		if errMsg != "" {
			t.Fatalf("agent A remember failed: %s", errMsg)
		}
		taskA := fmt.Sprint(resA["task_id"])
		_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET status='failed', last_error='boom' WHERE id=?`, taskA)
		must(t, err)

		// Agent C (same principal_id) with the same explicit key must get conflict and NOT reset Agent A's task.
		if _, msg := callMCPTool(t, h, tokenC, "remember", map[string]any{
			"project_id": "p", "content": "shared key note", "idempotency_key": "shared-explicit-key",
		}); !strings.Contains(msg, "conflicts") {
			t.Fatalf("expected conflict for cross-agent explicit key, got %q", msg)
		}
		itemA, err := store.GetInboxItem(ctx, taskA)
		must(t, err)
		if itemA.Status != "failed" {
			t.Fatalf("agent C mutated agent A's inbox item status to %q", itemA.Status)
		}

		// Without explicit key, auto key includes agent.ID so Agent A and Agent C do not collide.
		autoA, msgA := callMCPTool(t, h, tokenA, "remember", map[string]any{"project_id": "p", "content": "same text auto"})
		autoC, msgC := callMCPTool(t, h, tokenC, "remember", map[string]any{"project_id": "p", "content": "same text auto"})
		if msgA != "" || msgC != "" || autoA["idempotency_key"] == autoC["idempotency_key"] || autoA["task_id"] == autoC["task_id"] {
			t.Fatalf("auto keys should isolate agents sharing principal_id: A=%+v (%q) C=%+v (%q)", autoA, msgA, autoC, msgC)
		}
	})

	t.Run("R1-06_fast_path_timeout_budget_degrades_to_queued", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		var ingestCalls, extractCalls atomic.Int32
		extractEntered := make(chan context.Context, 1)
		releaseExtract := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseExtract) })
		releasedContextErr := make(chan error, 1)
		eng.ingestFn = func(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
			ingestCalls.Add(1)
			return engine.IngestResult{OK: true, EntryID: "entry-timeout-1", DocumentID: "entry-timeout-1"}, nil
		}
		eng.extractFn = func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			extractCalls.Add(1)
			extractEntered <- ctx
			<-releaseExtract
			releasedContextErr <- ctx.Err()
			return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
		}
		srv, store, _, _ := setupMCPGateway(t, true, eng)
		startMCPWorker(t, srv)
		t.Cleanup(release)
		svc := &mcpRememberService{server: srv, fastPathTimeout: 120 * time.Millisecond, finalizeTimeout: time.Second}
		req := mcpDocumentRequest(t, store, "r1-06-key")
		start := time.Now()
		res, err := svc.Remember(ctx, req)
		must(t, err)
		if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
			t.Fatalf("fast path did not respect server timeout budget: took %v", elapsed)
		}
		if res.Status != "queued" || res.Saved || res.TaskID == "" || res.EntryID != "entry-timeout-1" {
			t.Fatalf("expected queued with confirmed entry: %+v", res)
		}
		select {
		case extractCtx := <-extractEntered:
			must(t, extractCtx.Err())
		case <-time.After(3 * time.Second):
			t.Fatal("worker did not start extraction")
		}
		release()
		must(t, <-releasedContextErr)
		waitMCPTask(t, store, res.TaskID, "succeeded")
		status, err := svc.LookupTask(ctx, req.Agent, res.TaskID)
		must(t, err)
		if status.Status != "succeeded" || !status.Saved {
			t.Fatalf("worker did not finish: %+v", status)
		}
		replay, err := svc.Remember(ctx, req)
		must(t, err)
		if replay.Status != "saved" || !replay.Saved || !replay.Deduplicated || replay.TaskID != res.TaskID ||
			ingestCalls.Load() != 1 || extractCalls.Load() != 1 {
			t.Fatalf("replay = %+v, ingest/extract = %d/%d", replay, ingestCalls.Load(), extractCalls.Load())
		}
	})

	t.Run("R1-07_sync_catalog_err_not_exist_requeues_and_P2_qa_doc_id", func(t *testing.T) {
		var extractCalls atomic.Int32
		var failSnapshot atomic.Bool
		failSnapshot.Store(true)
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		eng.ingestFn = func(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
			return engine.IngestResult{OK: true, EntryID: "qa-entry-1"}, nil
		}
		eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			extractCalls.Add(1)
			if req.Mode != engine.ExtractModeSessions || len(req.DocIDs) != 0 || !slices.Equal(req.SessionIDs, []string{"r1-07-key"}) {
				t.Fatalf("capture QA extraction must use the persisted session: %+v", req)
			}
			return engine.ExtractResult{OK: true, TouchedDocIDs: req.SessionIDs, CoveredEntryIDs: req.ExpectedEntryIDs}, nil
		}
		eng.snapshotCatalogFn = func(_ context.Context, _ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			if failSnapshot.Load() {
				return nil, fmt.Errorf("official db missing: %w", os.ErrNotExist)
			}
			return &engine.CatalogSnapshot{}, nil
		}
		srv, store, h, token := setupMCPGateway(t, true, eng)
		startMCPWorker(t, srv)
		res, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
			"project_id": "p", "kind": "capture_qa", "content": `{"question":"q","answer":"a"}`, "idempotency_key": "r1-07-key",
		})
		if errMsg != "" || res["status"] != "queued" || res["saved"] != false || res["entry_id"] != "qa-entry-1" {
			t.Fatalf("SyncCatalog os.ErrNotExist must degrade to queued: %+v (%q)", res, errMsg)
		}
		if docID, _ := res["document_id"].(string); docID != "" {
			t.Fatalf("capture_qa with empty DocumentID must not copy entry_id: %+v", res)
		}
		item, err := store.GetInboxItem(ctx, fmt.Sprint(res["task_id"]))
		must(t, err)
		if item.Status != "succeeded" {
			t.Fatalf("expected inbox succeeded after Extract+SyncCatalog failure (no LLM retry), got %q", item.Status)
		}
		pubSt, err := store.GetCatalogPublishState(ctx, "ds")
		must(t, err)
		if pubSt.Status != "failed" {
			t.Fatalf("expected catalog_publish_state failed after SyncCatalog failure, got %+v", pubSt)
		}
		failSnapshot.Store(false)
		retried, err := srv.Inbox().RetryFailed(ctx, "p")
		must(t, err)
		status, errMsg := callMCPTool(t, h, token, "remember_status", map[string]any{"task_id": item.ID})
		if !slices.Contains(retried, "catalog:ds") || extractCalls.Load() != 1 || errMsg != "" || status["saved"] != true {
			t.Fatalf("catalog retry = %v, extract calls = %d, status = %v (%s)", retried, extractCalls.Load(), status, errMsg)
		}
	})

	t.Run("R2-01_legacy_non_sorted_json_capture_qa_retry_no_conflict", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		_, store, h, token := setupMCPGateway(t, true, eng)
		rawQA := `{"question":"Q","answer":"A"}`
		legacyReq := engine.IngestRequest{
			Scope:          engine.Scope{DatasetID: "ds", UserID: "11111111-1111-4111-8111-111111111111"},
			Kind:           engine.IngestKindCaptureQA,
			IdempotencyKey: "legacy-qa-key",
			Content:        json.RawMessage(rawQA),
			SourceMeta:     engine.SourceMeta{SessionID: "legacy-qa-key"},
		}
		legacyRaw, err := json.Marshal(legacyReq)
		must(t, err)
		_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: "legacy-qa-key", UserID: "11111111-1111-4111-8111-111111111111",
			DatasetID: "ds", SessionID: "legacy-qa-key", MessageID: "legacy-qa-key",
			PayloadSHA256: digest(legacyRaw), EntryType: string(engine.IngestKindCaptureQA),
		})
		must(t, err)
		must(t, store.MarkCaptureReceiptSaved(ctx, "legacy-qa-key", "legacy-qa-entry-1"))

		res, errMsg := callMCPTool(t, h, token, "remember", map[string]any{
			"project_id": "p", "kind": "capture_qa", "content": rawQA, "idempotency_key": "legacy-qa-key",
		})
		if errMsg != "" || res["status"] != "saved" || res["saved"] != true || res["deduplicated"] != true || res["entry_id"] != "legacy-qa-entry-1" {
			t.Fatalf("legacy non-sorted JSON QA retry failed: %+v (%q)", res, errMsg)
		}
	})

	t.Run("R2-02_legacy_saved_receipt_shared_principal_mirrors_without_locking_out", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		_, store, h, tokenA := setupMCPGateway(t, true, eng)
		dir := t.TempDir()
		keyB := filepath.Join(dir, "agent-b2.key")
		const tokenB = "mcp-agent-b2-secret-token"
		must(t, os.WriteFile(keyB, []byte(tokenB+"\n"), 0o600))
		must(t, store.UpsertAgent(ctx, domain.Agent{
			ID: "agent-b2", Name: "Agent B2", PrincipalID: "11111111-1111-4111-8111-111111111111",
			KeyFile: keyB, DefaultAccess: domain.AccessMaintain,
		}))

		legacyReq := engine.IngestRequest{
			Scope:          engine.Scope{DatasetID: "ds", UserID: "11111111-1111-4111-8111-111111111111"},
			Kind:           engine.IngestKindDocument,
			IdempotencyKey: "legacy-shared-key",
			Content:        "legacy shared doc",
		}
		legacyRaw, err := json.Marshal(legacyReq)
		must(t, err)
		_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: "legacy-shared-key", UserID: "11111111-1111-4111-8111-111111111111",
			DatasetID: "ds", SessionID: "legacy-shared-key", MessageID: "legacy-shared-key",
			PayloadSHA256: digest(legacyRaw), EntryType: string(engine.IngestKindDocument),
		})
		must(t, err)
		must(t, store.MarkCaptureReceiptSaved(ctx, "legacy-shared-key", "legacy-shared-doc-1"))

		// B replays first -> gets B's read-only mirror task_id.
		resB, msgB := callMCPTool(t, h, tokenB, "remember", map[string]any{
			"project_id": "p", "content": "legacy shared doc", "idempotency_key": "legacy-shared-key",
		})
		if msgB != "" || resB["status"] != "saved" || resB["saved"] != true {
			t.Fatalf("agent B legacy replay failed: %+v (%q)", resB, msgB)
		}
		// A replays second -> must NOT conflict with B's synthetic mirror; gets A's own task_id.
		resA, msgA := callMCPTool(t, h, tokenA, "remember", map[string]any{
			"project_id": "p", "content": "legacy shared doc", "idempotency_key": "legacy-shared-key",
		})
		if msgA != "" || resA["status"] != "saved" || resA["saved"] != true {
			t.Fatalf("agent A legacy replay locked out by B: %+v (%q)", resA, msgA)
		}
		taskA, taskB := fmt.Sprint(resA["task_id"]), fmt.Sprint(resB["task_id"])
		if taskA == "" || taskB == "" || taskA == taskB {
			t.Fatalf("expected distinct mirror task_ids: A=%q B=%q", taskA, taskB)
		}
		// Each can query its own task_id, neither can query the other's.
		if stA, m := callMCPTool(t, h, tokenA, "remember_status", map[string]any{"task_id": taskA}); m != "" || stA["status"] != "succeeded" {
			t.Fatalf("A status failed: %+v (%q)", stA, m)
		}
		if _, m := callMCPTool(t, h, tokenA, "remember_status", map[string]any{"task_id": taskB}); m != "Access denied" {
			t.Fatalf("A must not query B's task_id: %q", m)
		}
		if _, m := callMCPTool(t, h, tokenB, "remember_status", map[string]any{"task_id": taskA}); m != "Access denied" {
			t.Fatalf("B must not query A's task_id: %q", m)
		}
	})

	t.Run("R1-06_generationMu_held_and_syncCatalog_blocked_degrade_immediately", func(t *testing.T) {
		eng := &mcpFastPathEngine{fakeEngine: &fakeEngine{}}
		eng.ingestFn = func(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
			return engine.IngestResult{OK: true, EntryID: "doc-sync-block", DocumentID: "doc-sync-block"}, nil
		}
		eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
		}
		releaseSync := make(chan struct{})
		eng.snapshotCatalogFn = func(_ context.Context, _ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			// Simulate blocking on p.syncMu.Lock() which ignores ctx until released.
			<-releaseSync
			return &engine.CatalogSnapshot{}, nil
		}

		srv, store, _, _ := setupMCPGateway(t, true, eng)
		startMCPWorker(t, srv)
		t.Cleanup(func() { close(releaseSync) })
		svc := &mcpRememberService{server: srv, fastPathTimeout: 60 * time.Millisecond, finalizeTimeout: time.Second}
		proj, err := store.GetProject(ctx, "p")
		must(t, err)
		agent, err := store.GetAgent(ctx, "agent-a")
		must(t, err)

		// Case A: generationMu held by model handoff -> immediately persists pending and returns queued without blocking.
		srv.generationMu.Lock()
		startA := time.Now()
		resA, err := svc.Remember(ctx, mcp.RememberRequest{
			Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
			Kind: engine.IngestKindDocument, Content: "while handoff holds lock", IdempotencyKey: "r2-genlock-key",
		})
		srv.generationMu.Unlock()
		must(t, err)
		if elapsed := time.Since(startA); elapsed > 200*time.Millisecond {
			t.Fatalf("Remember blocked while generationMu held: %v", elapsed)
		}
		if resA.Status != "queued" || resA.Saved || resA.TaskID == "" {
			t.Fatalf("expected immediate queued while generationMu held: %+v", resA)
		}

		// Case B: SyncCatalog blocks ignoring fastCtx -> returns queued as soon as fastCtx budget expires.
		startB := time.Now()
		resB, err := svc.Remember(ctx, mcp.RememberRequest{
			Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
			Kind: engine.IngestKindDocument, Content: "while sync blocks", IdempotencyKey: "r2-syncblock-key",
		})
		must(t, err)
		if elapsed := time.Since(startB); elapsed > 300*time.Millisecond {
			t.Fatalf("Remember did not respect fastCtx when SyncCatalog blocked: %v", elapsed)
		}
		if resB.Status != "queued" || resB.Saved || resB.EntryID != "doc-sync-block" {
			t.Fatalf("expected queued on SyncCatalog timeout: %+v", resB)
		}
	})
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

func TestImmediateExtractionKeepsPartialBatchOutcomesSeparate(t *testing.T) {
	t.Run("complete transport", func(t *testing.T) { testImmediateExtractionBatchCoverage(t, nil, false) })
	t.Run("partial receipt with error", func(t *testing.T) { testImmediateExtractionBatchCoverage(t, context.Canceled, false) })
	t.Run("complete receipt with error", func(t *testing.T) { testImmediateExtractionBatchCoverage(t, context.Canceled, true) })
}

func testImmediateExtractionBatchCoverage(t *testing.T, extractErr error, coverAll bool) {
	ctx := context.Background()
	_, store, _ := testServer(t, nil)
	items := make([]domain.CaptureInboxItem, 0, 2)
	for _, id := range []string{"qa-covered", "qa-uncovered"} {
		_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
			ID: id, ProjectID: "p", DatasetID: "ds", AgentID: "agent", SessionID: "same-session",
			MessageID: id, Kind: "capture_qa", PayloadJSON: `{}`,
		})
		must(t, err)
		item, err := store.ClaimNextInboxItem(ctx)
		must(t, err)
		must(t, store.ConfirmCaptureStored(ctx, item, "entry-"+id, ""))
		items = append(items, item)
	}
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	var extracts int
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		extracts++
		must(t, req.OnDispatched())
		covered := []string{"entry-qa-covered"}
		if coverAll {
			covered = append(covered, "entry-qa-uncovered")
		}
		return engine.ExtractResult{OK: true, CoveredEntryIDs: covered, PipelineRunID: "run-a"}, extractErr
	}
	req := engine.ExtractRequest{Mode: engine.ExtractModeSessions}
	confirmed, err := runImmediateCaptureExtraction(ctx, store, eng, items, req, coverAll)
	if coverAll {
		must(t, err)
		if len(confirmed) != len(items) || extracts != 1 {
			t.Fatalf("full receipt = %+v after %d calls", confirmed, extracts)
		}
		for _, item := range confirmed {
			must(t, store.MarkInboxSucceeded(ctx, item.ID))
		}
		publish, err := store.GetCatalogPublishState(ctx, "ds")
		must(t, err)
		if publish.Status != "pending" {
			t.Fatalf("full receipt lost catalog publication: %+v", publish)
		}
		return
	}
	if extractErr == nil {
		must(t, err)
	} else if !errors.Is(err, errExtractionResultUnconfirmed) || !errors.Is(err, extractErr) {
		t.Fatalf("dispatched cancellation = %v", err)
	}
	if len(confirmed) != 1 || confirmed[0].ID != items[0].ID {
		t.Fatalf("confirmed = %+v", confirmed)
	}
	if extractErr == nil {
		must(t, store.MarkInboxSucceeded(ctx, confirmed[0].ID))
	}
	status, err := store.GetInboxItem(ctx, confirmed[0].ID)
	must(t, err)
	if status.Status != "succeeded" {
		t.Fatalf("covered member = %+v", status)
	}
	status, err = store.GetInboxItem(ctx, items[1].ID)
	must(t, err)
	if status.Status != "unconfirmed" {
		t.Fatalf("uncovered member = %+v", status)
	}
	if _, err := runImmediateCaptureExtraction(ctx, store, eng, items[1:], req, false); !errors.Is(err, errExtractionResultUnconfirmed) {
		t.Fatalf("unknown member replay = %v", err)
	}
	if extracts != 1 {
		t.Fatalf("extract calls = %d, want 1", extracts)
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

func TestRememberArchivePublishTimeoutHoldsBothDatasetSlots(t *testing.T) {
	for _, kind := range []engine.IngestKind{engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
			server, store, _, _ := setupMCPGateway(t, true, fake)
			cleaner := &rememberArchiveCleaner{mcpFastPathEngine: fake}
			server.cfg.Engine = cleaner
			entered := make(chan engine.CatalogSnapshotOptions, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var publishes, ingests atomic.Int32
			fake.snapshotCatalogFn = func(_ context.Context, _ []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
				if publishes.Add(1) == 1 {
					entered <- opts
					<-release
				}
				return nil, engine.ErrUnavailable
			}
			fake.ingestFn = func(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
				id := fmt.Sprintf("entry-%d", ingests.Add(1))
				return engine.IngestResult{OK: true, EntryID: id, DocumentID: id}, nil
			}
			startMCPWorker(t, server)
			t.Cleanup(unblock)
			project, err := store.GetProject(ctx, "p")
			must(t, err)
			agent, err := store.GetAgent(ctx, "agent-a")
			must(t, err)
			svc := &mcpRememberService{server: server, fastPathTimeout: 300 * time.Millisecond, finalizeTimeout: time.Second}
			req := mcp.RememberRequest{
				Agent: agent, Project: project, ReceiptUser: agent.ID, Kind: kind,
				SessionID: "timed-out", IdempotencyKey: "first",
				Content: map[string]any{"question": "a question", "answer": "an answer"},
			}
			if kind == engine.IngestKindCaptureTrace {
				req.Content = map[string]any{"origin_function": "read", "result": "tool output"}
			}
			finished := make(chan error, 1)
			go func() {
				reply, err := svc.Remember(ctx, req)
				if err == nil && (reply.Status != "queued" || reply.EntryID == "" || reply.Saved) {
					err = fmt.Errorf("expected saved entry waiting for publication, got %+v", reply)
				}
				finished <- err
			}()
			select {
			case opts := <-entered:
				if opts.SessionsOnly != (kind == engine.IngestKindCaptureTrace) {
					t.Fatalf("wrong projection for %s: %+v", kind, opts)
				}
			case err := <-finished:
				t.Fatalf("remember returned before the projector entered: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("projector never entered")
			}
			select {
			case err := <-finished:
				must(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("remember waited for the blocked publisher after its deadline")
			}
			if server.inbox.ActiveWorkCount() < 1 || !slices.Contains(server.inbox.allActiveDatasetsSnapshot(), "ds") {
				t.Fatal("RPC return released dataset slots before the publisher exited")
			}
			sibling := req
			sibling.IdempotencyKey, sibling.SessionID = "sibling", "other"
			reply, err := svc.Remember(ctx, sibling)
			must(t, err)
			if reply.Status != "queued" || ingests.Load() != 1 || publishes.Load() != 1 {
				t.Fatalf("concurrent remember entered the occupied dataset: %+v", reply)
			}
			path := "/api/projects/p/raw-records/sessions/timed-out?dataset_id=ds&agent_id=agent-a&user_id=agent-a"
			deleted := decodeResponse[map[string]any](t, request(t, server, "DELETE", path, "", map[string]string{
				"Authorization": "Bearer " + server.cfg.ManagementToken,
			}, 202))
			worked, err := server.retryDueRawSessionCleanup(ctx, time.Now().Add(time.Hour))
			must(t, err)
			if deleted["cache_cleanup"] != "pending" || worked || cleaner.cleanupCalls != 0 {
				t.Fatal("cleanup overlapped a blocked projector")
			}
			// Start draining before releasing the projector so the queued sibling
			// and cleanup cannot be picked up by the background loop.
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			drain := server.inbox.runningDrain()
			stopped := make(chan error, 1)
			go func() { stopped <- server.inbox.Stop(stopCtx) }()
			select {
			case <-drain:
			case <-stopCtx.Done():
				t.Fatal("worker did not begin draining")
			}
			unblock()
			must(t, <-stopped)
			if server.inbox.ActiveWorkCount() != 0 {
				t.Fatal("projector exit leaked dataset slots")
			}
			worked, err = server.retryDueRawSessionCleanup(ctx, time.Now().Add(time.Hour))
			must(t, err)
			if !worked || cleaner.cleanupCalls != 1 {
				t.Fatal("cleanup did not acquire the dataset after the projector exited")
			}
			next := req
			next.SessionID, next.IdempotencyKey = "next", "next"
			reply, err = svc.Remember(ctx, next)
			must(t, err)
			if reply.EntryID == "" || ingests.Load() != 2 || publishes.Load() != 1 {
				t.Fatalf("next inline save could not acquire the released slots: %+v", reply)
			}
		})
	}
}

type mcpRememberOutcome struct {
	reply mcp.RememberResult
	err   error
}

func rememberAsync(t *testing.T, svc *mcpRememberService, req mcp.RememberRequest) <-chan mcpRememberOutcome {
	t.Helper()
	ctx := t.Context()
	done := make(chan mcpRememberOutcome, 1)
	go func() {
		reply, err := svc.Remember(ctx, req)
		done <- mcpRememberOutcome{reply, err}
	}()
	return done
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

func TestMCPRememberDocumentRevokeBeforeDispatchPreventsEgress(t *testing.T) {
	var calls atomic.Int32
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	eng.extractFn = func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
		calls.Add(1)
		return engine.ExtractResult{}, errors.New("unexpected extraction of a revoked document")
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	svc := &mcpRememberService{server: srv}
	req := mcpDocumentRequest(t, store, "revoke-before-dispatch")
	handedOff, err := svc.Remember(t.Context(), req)
	must(t, err)
	if handedOff.Status != "queued" || handedOff.EntryID == "" {
		t.Fatalf("expected confirmed handoff before starting the worker: %+v", handedOff)
	}
	setMCPRememberAccess(t, store, domain.AccessNone)
	startMCPWorker(t, srv)
	detail := waitMCPTask(t, store, handedOff.TaskID, "failed")
	if calls.Load() != 0 || detail.ExtractEngineResultAt != "" || detail.ExtractResultUnknown {
		t.Fatalf("revoked work entered extraction: calls=%d detail=%+v", calls.Load(), detail)
	}
	reply, err := svc.Remember(t.Context(), req)
	requireMCPRememberDenied(t, mcpRememberOutcome{reply, err}, domain.ErrForbidden)
}

func TestMCPRememberDocumentRevokeBeforePublicationPreventsCommitAndIDLeak(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	entered, unblock := make(chan error, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	guardResult := make(chan error, 1)
	var writes atomic.Int32
	eng.extractFn = func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		err := req.OnDispatched()
		entered <- err
		<-unblock
		if err != nil {
			return engine.ExtractResult{}, err
		}
		err = req.GuardPublication(ctx, func() error {
			writes.Add(1)
			return nil
		})
		guardResult <- err
		return engine.ExtractResult{ModelCalls: 1}, err
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	t.Cleanup(release)
	req := mcpDocumentRequest(t, store, "revoke-before-publication")
	svc := &mcpRememberService{server: srv, fastPathTimeout: 2 * time.Second}
	done := rememberAsync(t, svc, req)
	must(t, awaitMCPBarrier(t, entered))
	setMCPRememberAccess(t, store, domain.AccessRead)
	release()
	if err := awaitMCPBarrier(t, guardResult); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("publication authorization = %v", err)
	}
	requireMCPRememberDenied(t, awaitMCPBarrier(t, done), domain.ErrForbidden)
	detail := waitMCPTask(t, store, tupleDigest("mcp", req.Agent.ID, req.Project.DatasetID, req.IdempotencyKey), "failed")
	if writes.Load() != 0 || detail.ExtractEngineResultAt != "" {
		t.Fatalf("publication committed after revocation: writes=%d detail=%+v", writes.Load(), detail)
	}
}

func TestMCPRememberArchiveDeletedWhileObservingReturnsConflict(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	entered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	eng.snapshotCatalogFn = func(context.Context, []engine.CatalogDatasetTarget, engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		close(entered)
		<-unblock
		return &engine.CatalogSnapshot{}, nil
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	t.Cleanup(release)
	req := mcpDocumentRequest(t, store, "deleted-while-observing")
	req.Kind = engine.IngestKindCaptureTrace
	req.SessionID = "observed-session"
	req.UserID, req.ReceiptUser = "", req.Agent.ID
	req.Content = map[string]any{"origin_function": "read", "result": "tool output"}
	svc := &mcpRememberService{server: srv, fastPathTimeout: 2 * time.Second}
	done := rememberAsync(t, svc, req)
	awaitMCPBarrier(t, entered)
	path := "/api/projects/p/raw-records/sessions/observed-session?dataset_id=ds&agent_id=agent-a&user_id=agent-a"
	request(t, srv, "DELETE", path, "", map[string]string{"Authorization": "Bearer " + srv.cfg.ManagementToken}, 202)
	requireMCPRememberDenied(t, awaitMCPBarrier(t, done), domain.ErrConflict)
	release()
}

func TestMCPRememberDuplicateClientsShareTaskWithoutDoubleWork(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	var ingests, extracts atomic.Int32
	ingestEntered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	eng.ingestFn = func(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
		if ingests.Add(1) == 1 {
			close(ingestEntered)
			<-unblock
		}
		return engine.IngestResult{OK: true, EntryID: "shared-entry", DocumentID: "shared-doc"}, nil
	}
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		extracts.Add(1)
		return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	t.Cleanup(release)
	req := mcpDocumentRequest(t, store, "concurrent-duplicate")
	svc := &mcpRememberService{server: srv}
	first := rememberAsync(t, svc, req)
	awaitMCPBarrier(t, ingestEntered)
	duplicate, err := svc.Remember(t.Context(), req)
	must(t, err)
	if duplicate.Status != "queued" || !duplicate.Deduplicated || duplicate.EntryID != "" || duplicate.DocumentID != "" {
		t.Fatalf("duplicate during inline ingest = %+v", duplicate)
	}
	release()
	original := awaitMCPBarrier(t, first)
	must(t, original.err)
	if !original.reply.Saved || original.reply.TaskID != duplicate.TaskID || ingests.Load() != 1 || extracts.Load() != 1 {
		t.Fatalf("original = %+v, duplicate = %+v, ingest/extract = %d/%d", original.reply, duplicate, ingests.Load(), extracts.Load())
	}
}

func TestMCPRememberObserverRejectsUnrelatedDatasetPublishAndRespectsLimit(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	entered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	eng.snapshotCatalogFn = func(_ context.Context, targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		if targets[0].DatasetID == "ds" {
			close(entered)
			<-unblock
		}
		return &engine.CatalogSnapshot{}, nil
	}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	t.Cleanup(release)
	req := mcpDocumentRequest(t, store, "observe-limited")
	svc := &mcpRememberService{server: srv, fastPathTimeout: 2 * time.Second, maxObservers: 1}
	first := rememberAsync(t, svc, req)
	awaitMCPBarrier(t, entered)
	limitCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for svc.activeObservers.Load() != 1 {
		select {
		case <-limitCtx.Done():
			t.Fatal("first request never entered observer")
		case <-time.After(time.Millisecond):
		}
	}

	must(t, store.UpsertProject(t.Context(), domain.Project{ID: "other", Name: "Other", DatasetID: "other-ds"}))
	other := mcpDocumentRequest(t, store, "observer-overflow")
	var err error
	other.Project, err = store.GetProject(t.Context(), "other")
	must(t, err)
	maintain := domain.AccessMaintain
	must(t, store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project", TargetID: "other", AgentID: req.Agent.ID, Access: &maintain,
	}))
	overflow, err := svc.Remember(t.Context(), other)
	must(t, err)
	if overflow.Status != "queued" || overflow.Saved || overflow.EntryID == "" || svc.activeObservers.Load() != 1 {
		t.Fatalf("overflow consumed observer slot: %+v, active=%d", overflow, svc.activeObservers.Load())
	}
	// A real catalog commit on another dataset cannot satisfy the first observer.
	_, err = srv.SyncDatasetCatalog(t.Context(), "other-ds")
	must(t, err)
	srv.Inbox().recordDatasetPublished("other-ds", domain.NowUTCMicro())
	taskID := tupleDigest("mcp", req.Agent.ID, req.Project.DatasetID, req.IdempotencyKey)
	status, err := svc.LookupTask(t.Context(), req.Agent, taskID)
	must(t, err)
	if status.Saved {
		t.Fatalf("unrelated publication completed task: %+v", status)
	}
	select {
	case got := <-first:
		t.Fatalf("unrelated publication returned the first observer: %+v", got)
	default:
	}
	release()
	final := awaitMCPBarrier(t, first)
	must(t, final.err)
	if !final.reply.Saved || svc.activeObservers.Load() != 0 {
		t.Fatalf("first observer did not finish after its own publish: %+v, active=%d", final.reply, svc.activeObservers.Load())
	}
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

func TestMCPRememberWorkerStopDuringModelAndProjectionAndWedgedBarrier(t *testing.T) {
	for _, phase := range []string{"model", "projection", "wedged"} {
		t.Run(phase, func(t *testing.T) {
			eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
			entered := make(chan error, 1)
			unblock := make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			eng.extractFn = func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
				if phase == "model" {
					err := req.OnDispatched()
					entered <- err
					<-ctx.Done()
					return engine.ExtractResult{}, ctx.Err()
				}
				return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
			}
			eng.snapshotCatalogFn = func(ctx context.Context, _ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
				entered <- nil
				if phase == "wedged" {
					<-unblock
				} else {
					<-ctx.Done()
				}
				return nil, ctx.Err()
			}
			srv, store, _, _ := setupMCPGateway(t, true, eng)
			srv.Inbox().stopBarrierTimeout = 50 * time.Millisecond
			startMCPWorker(t, srv)
			t.Cleanup(release)
			req := mcpDocumentRequest(t, store, "stop-"+phase)
			taskID := tupleDigest("mcp", req.Agent.ID, req.Project.DatasetID, req.IdempotencyKey)
			svc := &mcpRememberService{server: srv, fastPathTimeout: 2 * time.Second}
			observing := rememberAsync(t, svc, req)
			must(t, awaitMCPBarrier(t, entered))
			stop, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if phase == "wedged" {
				start := time.Now()
				if err := srv.Inbox().Stop(stop); !errors.Is(err, ErrWorkersStillActive) {
					t.Fatalf("Stop = %v, want live-worker sentinel", err)
				}
				if err := srv.Shutdown(stop); !errors.Is(err, ErrWorkersStillActive) {
					t.Fatalf("Shutdown = %v, want live-worker sentinel", err)
				}
				if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
					t.Fatalf("shutdown barrier took %v", elapsed)
				}
				got := awaitMCPBarrier(t, observing)
				must(t, got.err)
				if got.reply.Status != "queued" || got.reply.EntryID == "" {
					t.Fatalf("observer did not leave on drain: %+v", got.reply)
				}
				release()
				return
			}
			if err := srv.Shutdown(stop); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrWorkersStillActive) {
				t.Fatalf("Shutdown = %v, want cancellation with successful join", err)
			}
			got := awaitMCPBarrier(t, observing)
			must(t, got.err)
			if phase == "model" {
				detail := waitMCPTask(t, store, taskID, "unconfirmed")
				if !detail.ExtractResultUnknown {
					t.Fatalf("cancelled model lost uncertainty: %+v", detail)
				}
				return
			}
			waitMCPTask(t, store, taskID, "succeeded")
			pub, err := store.GetCatalogPublishState(t.Context(), "ds")
			must(t, err)
			if pub.Status != "pending" {
				t.Fatalf("cancelled projection state = %+v", pub)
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
