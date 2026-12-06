package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

// newBareGateway mirrors a fresh native single-store install: one project, no
// common binding (runtime.json starts with "common_datasets": []).
func newBareGateway(t *testing.T) (*Server, *domain.Store, *fakeEngine) {
	t.Helper()
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds", AutoCapture: true, Aliases: []string{t.TempDir()}}))
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "agent", Name: "agent", Kind: "codex"}))
	seedDefaultActiveGeneration(t, store)
	fake := newFakeEngine()
	return newTestGateway(t, Config{Store: store, Engine: fake, ManagementToken: testManagement,
		AgentTokens: map[string]string{"agent": testAgent}, InboxPollInterval: 10 * time.Millisecond}), store, fake
}

func TestNativeStartupBindsDefaultCommonDataset(t *testing.T) {
	s, store, _ := newBareGateway(t)
	common, err := store.GetCommonConfig(t.Context())
	must(t, err)
	if common.ID != defaultCommonID || common.DatasetID != defaultCommonDataset || common.Name != defaultCommonName || common.Status != "active" {
		t.Fatalf("default common binding = %+v", common)
	}
	dir := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects", "", http.StatusOK)
	view, _ := dir["common"].(map[string]any)
	if view == nil || view["id"] != defaultCommonID || view["dataset_id"] != defaultCommonDataset {
		t.Fatalf("directory common = %#v", dir["common"])
	}
	// The default common dataset is immediately writable through the 通用记忆 API.
	created := manageJSON[map[string]any](t, s, http.MethodPost, "/api/common", `{"common_category":"preference","title":"缩进","content":"使用 tab 缩进"}`, http.StatusCreated)
	if created["dataset_id"] != defaultCommonDataset || created["document_id"] == "" {
		t.Fatalf("save common = %+v", created)
	}
}

func TestDefaultCommonNeverOverridesExistingBinding(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	must(t, store.UpsertCommonConfig(ctx, domain.CommonConfig{ID: "general", Name: "Common", DatasetID: "custom-common"}))
	s := newTestGateway(t, Config{Store: store, Engine: newFakeEngine(), ManagementToken: testManagement})
	for range 2 {
		got, err := s.ensureDefaultCommon(ctx)
		must(t, err)
		if got.ID != "general" || got.DatasetID != "custom-common" {
			t.Fatalf("ensure replaced the bound common dataset: %+v", got)
		}
	}
	if n := countTestQuery(t, store, `SELECT count(*) FROM projects WHERE kind='common'`); n != 1 {
		t.Fatalf("common rows = %d, want 1", n)
	}
}

func TestEnsureCommonConfigRebindsUnboundDefaultInPlace(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	binding := domain.CommonConfig{ID: defaultCommonID, Name: defaultCommonName, DatasetID: defaultCommonDataset}
	first, created, err := store.EnsureCommonConfig(ctx, binding)
	must(t, err)
	if !created || first.DatasetID != defaultCommonDataset {
		t.Fatalf("first ensure = %+v created=%t", first, created)
	}
	if _, created, err = store.EnsureCommonConfig(ctx, binding); err != nil || created {
		t.Fatalf("second ensure created=%t err=%v, want idempotent", created, err)
	}
	// Binding another dataset unbinds the default row; removing that binding
	// must let the default dataset (and its memories) come back in place.
	must(t, store.UpsertCommonConfig(ctx, domain.CommonConfig{ID: "other", Name: "Other", DatasetID: "other-common"}))
	_, err = store.DB().ExecContext(ctx, `UPDATE projects SET status='unbound' WHERE dataset_id='other-common'`)
	must(t, err)
	again, created, err := store.EnsureCommonConfig(ctx, binding)
	must(t, err)
	if !created || again.DatasetID != defaultCommonDataset || again.Status != "active" {
		t.Fatalf("rebind = %+v created=%t", again, created)
	}
}

func TestPrepareCommonControlActionReturnsDirectory(t *testing.T) {
	s, store, _ := newBareGateway(t)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `UPDATE projects SET status='unbound' WHERE kind='common'`)
	must(t, err)
	if _, err := store.GetCommonConfig(ctx); err == nil {
		t.Fatal("common still bound")
	}
	defaults, err := store.GetRegistryDefaults(ctx)
	must(t, err)
	body := `{"expected_revision":` + itoa(defaults.Revision) + `}`
	for _, path := range []string{"/api/common", "/api/common/reconcile"} {
		dir := manageJSON[map[string]any](t, s, http.MethodPost, path, body, http.StatusOK)
		view, _ := dir["common"].(map[string]any)
		if view == nil || view["dataset_id"] != defaultCommonDataset {
			t.Fatalf("%s directory common = %#v", path, dir["common"])
		}
	}
	manage(t, s, http.MethodPost, "/api/common", `{"expected_revision":`+itoa(defaults.Revision+7)+`}`, http.StatusConflict)
}

func TestDocumentIngestDoesNotForgeSessionAndDefaultsDate(t *testing.T) {
	s, _, fake := newBareGateway(t)
	grantTestProject(t, s, domain.AccessMaintain)
	today := time.Now().Format(time.DateOnly)
	agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","mode":"manual","content":"# 决策\n使用 SQLite"}`, http.StatusAccepted)
	agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","mode":"manual","session_id":"real-session","content":"带会话的文档"}`, http.StatusAccepted)
	agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","mode":"manual","content":"有日期","source_meta":{"context_date":"2026-01-02"}}`, http.StatusAccepted)
	for range 3 {
		processExpectedInboxWork(t, s)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	got := map[string]engine.SourceMeta{}
	for _, in := range fake.ingest {
		if in.Kind == engine.IngestKindDocument {
			var body string
			switch v := in.Content.(type) {
			case string:
				body = v
			case json.RawMessage:
				must(t, json.Unmarshal(v, &body))
			}
			got[body] = in.SourceMeta
		}
	}
	if meta := got["# 决策\n使用 SQLite"]; meta.SessionID != "" || meta.ContextDate != today {
		t.Fatalf("sessionless document meta = %+v, want empty session and %s", meta, today)
	}
	if meta := got["带会话的文档"]; meta.SessionID != "real-session" || meta.ContextDate != today {
		t.Fatalf("explicit session document meta = %+v (all %+v)", meta, got)
	}
	if meta := got["有日期"]; meta.ContextDate != "2026-01-02" {
		t.Fatalf("explicit context date overwritten: %+v", meta)
	}
}

func TestCatalogExposesMemoryKindAndSourceEntryIDs(t *testing.T) {
	s, store, fake := testServer(t, nil)
	now := time.Now()
	seedDoc(t, store, "ds", "distilled", "knowledge", "decision", now, 2)
	seedDoc(t, store, "ds", "plain", "knowledge", "decision", now, 1)
	_, err := store.DB().ExecContext(t.Context(), `UPDATE memories SET kind='memory',session_id='sess-1',
		source_message_ids_json='["entry-a","entry-b"]' WHERE id='distilled'`)
	must(t, err)
	_, err = store.DB().ExecContext(t.Context(), `UPDATE memories SET kind='direct' WHERE id='plain'`)
	must(t, err)
	fake.documents["distilled"] = engine.Item{ID: "distilled", DatasetID: "ds", Content: "body"}
	fake.documents["plain"] = engine.Item{ID: "plain", DatasetID: "ds", Content: "body"}
	detail := manageJSON[map[string]any](t, s, http.MethodGet, "/api/datasets/ds/documents/distilled", "", http.StatusOK)
	if detail["memory_kind"] != "memory" || detail["session_id"] != "sess-1" {
		t.Fatalf("distilled detail = %+v", detail)
	}
	if ids, _ := detail["source_entry_ids"].([]any); len(ids) != 2 || ids[0] != "entry-a" || ids[1] != "entry-b" {
		t.Fatalf("source_entry_ids = %#v", detail["source_entry_ids"])
	}
	plain := manageJSON[map[string]any](t, s, http.MethodGet, "/api/datasets/ds/documents/plain", "", http.StatusOK)
	if _, present := plain["source_entry_ids"]; present || plain["memory_kind"] != "direct" || plain["session_id"] != "" {
		t.Fatalf("direct detail = %+v", plain)
	}
	page := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p/knowledge", "", http.StatusOK)
	kinds := map[string]any{}
	for _, raw := range page["items"].([]any) {
		item := raw.(map[string]any)
		kinds[item["doc_id"].(string)] = item["memory_kind"]
	}
	if kinds["distilled"] != "memory" || kinds["plain"] != "direct" {
		t.Fatalf("knowledge page memory_kind = %+v", kinds)
	}
}

func TestMCPRememberDocumentNoForgedSessionAndDefaultDate(t *testing.T) {
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	srv, _, handler, token := setupMCPGateway(t, false, eng)
	today := time.Now().Format(time.DateOnly)

	res, msg := callMCPTool(t, handler, token, "remember", map[string]any{
		"project_id":      "p",
		"content":         "# 独立文档\n未传 session_id 与 context_date",
		"idempotency_key": "idem-doc-no-session",
	})
	if msg != "" || res["task_id"] == "" {
		t.Fatalf("remember(no session) = %+v msg=%q", res, msg)
	}
	res2, msg2 := callMCPTool(t, handler, token, "remember", map[string]any{
		"project_id":      "p",
		"content":         "显式会话文档",
		"session_id":      "explicit-mcp-session",
		"context_date":    "2026-03-04",
		"idempotency_key": "idem-doc-with-session",
	})
	if msg2 != "" || res2["task_id"] == "" {
		t.Fatalf("remember(with session) = %+v msg=%q", res2, msg2)
	}
	for range 2 {
		processExpectedInboxWork(t, srv)
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()
	metas := map[string]engine.SourceMeta{}
	for _, in := range eng.ingest {
		if in.Kind != engine.IngestKindDocument {
			continue
		}
		var body string
		switch v := in.Content.(type) {
		case string:
			body = v
		case json.RawMessage:
			must(t, json.Unmarshal(v, &body))
		}
		metas[body] = in.SourceMeta
	}
	if m := metas["# 独立文档\n未传 session_id 与 context_date"]; m.SessionID != "" || m.ContextDate != today {
		t.Fatalf("MCP sessionless doc source_meta = %+v, want empty session and %s", m, today)
	}
	if m := metas["显式会话文档"]; m.SessionID != "explicit-mcp-session" || m.ContextDate != "2026-03-04" {
		t.Fatalf("MCP explicit session doc source_meta = %+v", m)
	}
}

func TestDeleteKnowledgeDocumentEndpoint(t *testing.T) {
	s, store, fake := newBareGateway(t)
	ctx := t.Context()
	now := time.Now()
	seedDoc(t, store, "ds", "mem-del-1", "knowledge", "decision", now, 0)
	// Seed a protected project and a common memory to confirm DELETE /api/knowledge rejects them.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "ml-user-profiles", Name: "Profiles", DatasetID: "prof-ds", Status: "active"}))
	_, err := store.DB().ExecContext(ctx, `UPDATE projects SET is_protected=1 WHERE id='ml-user-profiles'`)
	must(t, err)
	seedDoc(t, store, "prof-ds", "prof-1", "knowledge", "profile", now, 0)
	seedDoc(t, store, defaultCommonDataset, "common-1", "common", "preference", now, 0)

	// Unmanaged, common, and protected datasets must be rejected with 403 Forbidden.
	manage(t, s, http.MethodDelete, "/api/knowledge/unknown-ds/mem-del-1", "", http.StatusForbidden)
	manage(t, s, http.MethodDelete, "/api/knowledge/"+defaultCommonDataset+"/common-1", "", http.StatusForbidden)
	manage(t, s, http.MethodDelete, "/api/knowledge/prof-ds/prof-1", "", http.StatusForbidden)
	// Non-existent / rawqa archive ID must return 404 without invoking Engine.DeleteItem.
	manage(t, s, http.MethodDelete, "/api/knowledge/ds/rawqa:entry-1", "", http.StatusNotFound)
	fake.mu.Lock()
	if len(fake.deleted) != 0 {
		t.Fatalf("rejected deletes invoked Engine.DeleteItem: %+v", fake.deleted)
	}
	fake.mu.Unlock()

	sub, _, _, _, _, closed := s.events.Subscribe("")
	if closed {
		t.Fatal("event bus closed")
	}
	defer s.events.Unsubscribe(sub)

	manage(t, s, http.MethodDelete, "/api/knowledge/ds/mem-del-1", "", http.StatusNoContent)
	// Second delete returns 404 once retired.
	manage(t, s, http.MethodDelete, "/api/knowledge/ds/mem-del-1", "", http.StatusNotFound)

	fake.mu.Lock()
	deletedDataset := fake.deleted["mem-del-1"]
	fake.mu.Unlock()
	if deletedDataset != "ds" {
		t.Fatalf("Engine.DeleteItem dataset for mem-del-1 = %q, want ds", deletedDataset)
	}
	page := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p/knowledge", "", http.StatusOK)
	if items, _ := page["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted memory still listed: %+v", items)
	}
	if got := drainGatewayEvents(sub); got["memory_updated"] != 1 {
		t.Fatalf("expected 1 memory_updated SSE event after DELETE /api/knowledge, got %v", got)
	}
}
