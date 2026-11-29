package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestOfficialReadUsesDatasetAndCredential(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("management credential missing")
		}
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected X-Api-Key header on gateway request")
		}
		switch r.URL.Path {
		case "/api/knowledge":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"project_id":"p","dataset_id":"dataset","items":[{"doc_id":"lesson","dataset_id":"dataset","kind":"knowledge","doc_name":"lesson.md","session_id":"session"}]}`))
		case "/api/raw-records":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"kind":"document","doc_id":"raw","dataset_id":"dataset","doc_name":"raw.md"}]}`))
		case "/api/knowledge/dataset/lesson/body":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dataset_id":"dataset","document_id":"lesson","content":"# Actual official content","mime_type":"text/markdown"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	items, _, e := client.documents(context.Background(), Project{ID: "p", Dataset: "dataset"}, 0, false)
	if e != nil || len(items) != 1 || items[0].ID != "lesson" || items[0].Source != "session" {
		t.Fatalf("%+v %v", items, e)
	}
	i, e := client.read(context.Background(), items[0])
	if e != nil || i.Body != "# Actual official content" {
		t.Fatalf("%+v %v", i, e)
	}
	raw, _, e := client.documents(context.Background(), Project{ID: "p", Dataset: "dataset"}, 0, true)
	if e != nil || len(raw) != 1 || raw[0].ID != "raw" {
		t.Fatalf("%+v %v", raw, e)
	}
}

func TestNoCredentialForwardToRedirect(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if e := os.WriteFile(token, []byte("private-fixture-api-key"), 0600); e != nil {
		t.Fatal(e)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("API key forwarded to redirect")
		}
		t.Error("redirect followed")
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "private-fixture-api-key" {
			t.Error("credential missing")
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected Authorization header")
		}
		http.Redirect(w, r, other.URL, 302)
	}))
	defer server.Close()
	_, err := (Client{Config: Config{ServiceURL: server.URL, TokenFile: token}}).request(context.Background(), "GET", "/", nil)
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatal(err)
	}
}

func TestSearchUsesOfficialChunkIdentityAndDocumentReference(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if e := json.NewDecoder(r.Body).Decode(&payload); e != nil {
			t.Fatal(e)
		}
		if payload["semantic"] != true || payload["q"] != "stock" {
			t.Errorf("unexpected query %+v", payload)
		}
		_, _ = w.Write([]byte(`{"ok":true,"items":[],"semantic_hits":[{"dataset_id":"dataset","document_id":"source-id","title":"actual.md","snippet":"real passage"}]}`))
	}))
	defer server.Close()
	rows, e := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}).search(context.Background(), []Project{{Dataset: "dataset"}}, "stock")
	if e != nil || len(rows) != 1 || rows[0].SourceDocument != "source-id" || rows[0].ID != "source-id" {
		t.Fatalf("%+v %v", rows, e)
	}
}

func TestRefreshFailureKeepsReadingAndCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, Projects: []Project{{ID: "p", Dataset: "d"}}}, nil)
	updates := make(chan func(), 2)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	s := a.state()
	s.Loaded = true
	s.Items = []Item{{ID: "keep", Dataset: "d"}}
	s.Selected = &Item{ID: "keep", Dataset: "d", Body: "keep body"}
	a.load(s)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(time.Second):
		t.Fatal("no result")
	}
	if len(s.Items) != 1 || s.Selected.Body != "keep body" || !s.Loaded || s.Error == "" {
		t.Fatalf("refresh damaged reading: %+v", s)
	}
}

func TestLateResultsDoNotOverwriteSwitchedProject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"old","datasetId":"d","name":"old","externalMetadata":{"node_set":["session_learnings"]}}]`))
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, Projects: []Project{{ID: "p", Dataset: "d"}}}, nil)
	updates := make(chan func(), 2)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	s := a.state()
	a.load(s)
	select {
	case fn := <-updates:
		a.epoch++
		fn()
	case <-time.After(time.Second):
		t.Fatal("no result")
	}
	if len(s.Items) != 0 {
		t.Fatal("late response adopted")
	}
}

func TestOfficialDatasetMismatchRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"wrong","datasetId":"other"}]`))
	}))
	defer server.Close()
	_, _, err := (Client{Config: Config{ServiceURL: server.URL}}).documents(context.Background(), Project{Dataset: "expected"}, 0, true)
	if err == nil {
		t.Fatal("foreign dataset accepted")
	}
}

func TestProjectSavePreservesLauncherConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	_ = os.WriteFile(path, []byte(`{"launcher_field":"retain","projects":[]}`), 0600)
	a := New(Config{ConfigFile: path, Projects: []Project{{ID: "p", Dataset: "d", CodeEnabled: true}}}, nil)
	if e := a.saveProjects(); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "retain") || !strings.Contains(string(b), `"code_enabled": true`) {
		t.Fatal(string(b))
	}
}

func TestNestedOfficialSourceReturnsToOriginalSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/datasets/d/documents/doc":
			_, _ = w.Write([]byte(`{"id":"doc","datasetId":"d","name":"lesson","externalMetadata":{"node_set":["session_learnings","session_learnings:session"]},"session_id":"session"}`))
		case "/api/knowledge/d/doc/body":
			_, _ = w.Write([]byte(`{"dataset_id":"d","document_id":"doc","content":"# Actual lesson","mime_type":"text/markdown"}`))
		case "/api/datasets/d/sessions/session":
			_, _ = w.Write([]byte(`{"session_id":"session","dataset_id":"d","user_id":"owner"}`))
		case "/v1/raw-records/session-history":
			_, _ = w.Write([]byte(`{"session_id":"session","dataset_id":"d","user_id":"owner","history_paging":true,"page_limit":20,"qas":[{"qa_id":"qa","question":"actual question","answer":"actual answer"}],"msg_count":1}`))
		case "/v1/provenance/backfill-legacy-dates", "/v1/knowledge/recalls":
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	step := func() {
		t.Helper()
		select {
		case fn := <-updates:
			fn()
		case <-time.After(time.Second):
			t.Fatal("source did not resolve")
		}
	}
	chunk := Item{ID: "chunk", Dataset: "d", Kind: "知识片段", Body: "actual fragment", SourceDocument: "doc"}
	s := &pane{Selected: &chunk, Query: "query to retain", DetailScroll: map[string]*ui.ScrollState{chunk.Key(): {Y: 75}}}
	a.source(s)
	step()
	if s.Selected.ID != "doc" {
		t.Fatal("wrong source document")
	}
	a.source(s)
	step()
	if s.Selected.ID != "session" {
		t.Fatal("wrong official session")
	}
	a.returnFromSource(s)
	step()
	if s.Selected.ID != "doc" || len(s.History) != 1 {
		t.Fatal("lost document return")
	}
	a.returnFromSource(s)
	step()
	if s.Selected.ID != "chunk" || len(s.History) != 0 || s.Query != "query to retain" || s.DetailScroll[chunk.Key()].Y != 75 {
		t.Fatal("lost original search context")
	}
}

func TestNativeFirstCodeEnableUsesOfficialDatasetAndOneBlockingIndex(t *testing.T) {
	creates, indexes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/projects/project/code-activity":
			_, _ = w.Write([]byte(`{"project_id":"project","code_dataset_id":"code-dataset","active":false,"status":""}`))
		case "/v1/projects/project/code-dataset":
			creates++
			_, _ = w.Write([]byte(`{"id":"code-dataset","name":"project-code","project_id":"project"}`))
		case "/v1/projects/project/code-index":
			indexes++
			var payload map[string]string
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload["repo_path"] != "/actual/project" {
				t.Errorf("unexpected code-index payload %+v", payload)
			}
			_, _ = w.Write([]byte(`{"status":"completed","dataset_id":"code-dataset","pipeline_run_id":"official-run","items_processed":1}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	project := Project{ID: "project", Name: "Project", Path: "/actual/project", Dataset: "knowledge-dataset"}
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{project}}}
	ds, err := c.ensureCodeDataset(context.Background(), project)
	if err != nil || ds != "code-dataset" {
		t.Fatalf("ensureCodeDataset: ds=%q err=%v", ds, err)
	}
	project.CodeDataset = ds
	project.CodeEnabled = true
	res, err := c.indexProject(context.Background(), project)
	if err != nil || creates != 1 || indexes != 1 || res.Status != "completed" || res.Dataset != "code-dataset" {
		t.Fatalf("create/index ownership incorrect: creates=%d indexes=%d res=%+v err=%v", creates, indexes, res, err)
	}
}

func TestOfficialActiveIndexPreventsNewSubmission(t *testing.T) {
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts++
		}
		if r.URL.Path == "/v1/projects/p/code-activity" {
			_, _ = w.Write([]byte(`{"project_id":"p","code_dataset_id":"code","active":true,"status":"running","run_id":"running-op"}`))
			return
		}
		w.WriteHeader(404)
	}))
	defer server.Close()
	_, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}).indexProject(context.Background(), Project{ID: "p", CodeDataset: "code"})
	if err != errOfficialCodeActive || posts != 0 {
		t.Fatalf("active official operation resubmitted: %v, posts=%d", err, posts)
	}
}

func TestRecreatedOfficialDatasetDoesNotAdoptHistoricalRun(t *testing.T) {
	cases := []struct {
		name            string
		codeDatasetID   string
		active          bool
		status          string
		httpStatus      int
		wantErr         bool
		wantActiveState bool
	}{
		{"inactive-historical", "code", false, "DATASET_PROCESSING_COMPLETED", 200, false, false},
		{"active-current", "code", true, "running", 200, false, true},
		{"mismatched-dataset", "other-code", true, "running", 200, true, false},
		{"not-configured", "", false, "", 409, true, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/projects/p/code-activity" {
					w.WriteHeader(404)
					return
				}
				if test.httpStatus != 200 {
					w.WriteHeader(test.httpStatus)
					_, _ = w.Write([]byte(`{"error":"code_dataset_not_configured"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(codeActivityV2Response{
					ProjectID: "p", CodeDatasetID: test.codeDatasetID, Active: test.active, Status: test.status, RunID: "run",
				})
			}))
			defer server.Close()
			state, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}).codeActivity(context.Background(), Project{ID: "p", CodeDataset: "code"})
			if (err != nil) != test.wantErr || !test.wantErr && state.Active != test.wantActiveState {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestDatasetRecreatedDuringActivityReadRemainsUnknown(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/datasets" {
			gets++
			at := "2026-11-12T17:44:03Z"
			if gets > 1 {
				at = "2026-11-12T17:45:03Z"
			}
			_, _ = w.Write([]byte(`[{"id":"code","createdAt":"` + at + `"}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	_, err := (Client{Config: Config{ServiceURL: server.URL}}).codeActivity(context.Background(), Project{CodeDataset: "code"})
	if err == nil {
		t.Fatal("dataset reincarnation raced with activity read")
	}
}

func TestClientSearchKindConsistencyAndMachineNameFiltering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"items": []map[string]any{
				{"dataset_id": "ds", "doc_id": "k-direct", "kind": "direct_memory", "title": "直接保存记忆"},
				{"dataset_id": "ds", "doc_id": "k-uctx", "kind": "USER_CONTEXT", "title": "用户上下文记忆"},
				{"dataset_id": "ds", "doc_id": "k-mem", "kind": "memory", "title": "简单记忆"},
				{"dataset_id": "ds", "doc_id": "k-common", "kind": "common", "common_category": "规范", "title": "通用记忆"},
				{"dataset_id": "ds", "doc_id": "k-machine", "kind": "  Knowledge ", "title": "text_0123456789abcdef0123456789abcdef", "doc_name": "text_0123456789abcdef0123456789abcdef", "effective_date": "2026-11-21"},
				{"dataset_id": "ds", "doc_id": "d-raw", "kind": "raw_doc", "title": "README.md", "doc_name": "README.md"},
				{"dataset_id": "ds", "doc_id": "d-rawdoc", "kind": "RAW_DOCUMENT", "title": "spec.md", "doc_name": "spec.md"},
				{"dataset_id": "ds", "session_id": "s-raw", "kind": "RAW_SESSION", "title": "Raw session"},
			},
			"semantic_hits": []any{},
		})
	}))
	defer server.Close()

	client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	projects := []Project{{ID: "p", Dataset: "ds"}}

	all, err := client.search(context.Background(), projects, "test")
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]Item, len(all))
	for _, item := range all {
		byID[item.ID] = item
	}
	for _, id := range []string{"k-direct", "k-uctx", "k-mem", "k-common", "k-machine"} {
		item, ok := byID[id]
		if !ok || item.Kind != "知识" {
			t.Fatalf("item %s expected Kind=知识, got %+v", id, item)
		}
	}
	for _, id := range []string{"k-direct", "k-uctx", "k-mem"} {
		item := byID[id]
		if item.Document == nil || !documentDirectMemory(*item.Document) {
			t.Fatalf("item %s lost direct memory metadata: %+v", id, item)
		}
	}
	if byID["k-machine"].Title != "记忆 · 2026-11-21" {
		t.Fatalf("machine title leaked in client search: %+v", byID["k-machine"])
	}
	for _, id := range []string{"d-raw", "d-rawdoc"} {
		item, ok := byID[id]
		if !ok || item.Kind != "文档" {
			t.Fatalf("item %s expected Kind=文档, got %+v", id, item)
		}
	}
	if byID["s-raw"].Kind != "会话" || byID["s-raw"].Session == nil {
		t.Fatalf("raw_session was not mapped to 会话: %+v", byID["s-raw"])
	}

	knowledgeOnly, err := client.search(context.Background(), projects, "test", "知识")
	if err != nil {
		t.Fatal(err)
	}
	if len(knowledgeOnly) != 5 {
		t.Fatalf("knowledge filter dropped or leaked items: got %d (%+v)", len(knowledgeOnly), knowledgeOnly)
	}
	for _, item := range knowledgeOnly {
		if item.Kind != "知识" {
			t.Fatalf("knowledge filter returned non-knowledge item: %+v", item)
		}
	}

	rawOnly, err := client.search(context.Background(), projects, "test", "原始材料")
	if err != nil {
		t.Fatal(err)
	}
	if len(rawOnly) != 3 {
		t.Fatalf("raw filter dropped or leaked items: got %d (%+v)", len(rawOnly), rawOnly)
	}
	for _, item := range rawOnly {
		if item.Kind == "知识" {
			t.Fatalf("raw filter returned knowledge item: %+v", item)
		}
	}
}

func TestDirectOfficialMemoryReadAndSearch(t *testing.T) {
	body := "只复用官方能力；找不到公开扩展点时先说明缺口。\n"
	direct := Document{ID: "direct", Dataset: "project", Name: "user_context-0123456789abcdef0123456789abcdef.txt", Created: "2026-11-17T01:00:00Z", Metadata: map[string]any{"node_set": []string{"user_context"}}}
	material := Document{ID: "material", Dataset: "project", Name: "notes.md", Metadata: map[string]any{"node_set": []string{"project_docs"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("wrong credential")
		}
		switch r.URL.Path {
		case "/api/knowledge":
			json.NewEncoder(w).Encode(map[string]any{
				"project_id": "p", "dataset_id": "project",
				"items": []map[string]any{
					{"doc_id": direct.ID, "dataset_id": direct.Dataset, "kind": "direct_memory", "doc_name": direct.Name, "created_at": direct.Created},
				},
			})
		case "/api/raw-records":
			json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"kind": "document", "doc_id": material.ID, "dataset_id": material.Dataset, "doc_name": material.Name},
				},
			})
		case "/api/knowledge/project/direct/body":
			json.NewEncoder(w).Encode(map[string]any{"dataset_id": "project", "document_id": "direct", "content": body, "mime_type": "text/plain"})
		case "/api/search":
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "items": []any{},
				"semantic_hits": []map[string]any{
					{"dataset_id": "project", "document_id": "direct", "title": direct.Name, "snippet": body, "metadata": direct.Metadata},
				},
			})
		default:
			t.Error("unexpected route", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	items, _, err := c.documents(context.Background(), Project{ID: "p", Dataset: "project"}, 0, false)
	if err != nil || len(items) != 1 || items[0].ID != direct.ID || items[0].Source != "" {
		t.Fatal(items, err)
	}
	i, err := c.read(context.Background(), items[0])
	if err != nil || i.Body != body || !i.BodyLoaded {
		t.Fatal(i, err)
	}
	p := itemPresentation(i)
	if p.VisibleBody != body || p.Unrecognized || p.WrapperRecognized || p.DisplayTitle == direct.Name {
		t.Fatal("direct save changed or treated as distilled lesson", p)
	}
	if fields := knowledgeBasisFields(i); len(fields) != 1 || fields[0].Value != "直接保存" {
		t.Fatal("invented model classification", fields)
	}
	raw, _, err := c.documents(context.Background(), Project{ID: "p", Dataset: "project"}, 0, true)
	if err != nil || len(raw) != 1 || raw[0].ID != material.ID {
		t.Fatal("project documents promoted or memory duplicated", raw, err)
	}
	results, err := c.search(context.Background(), []Project{{Dataset: "project"}}, "官方能力", "知识")
	if err != nil || len(results) != 1 || results[0].Kind != "知识片段" || results[0].SourceDocument != direct.ID {
		t.Fatal(results, err)
	}
	item := (v2KnowledgeItem{DocID: direct.ID, DatasetID: direct.Dataset, Kind: "direct_memory"}).toItem("")
	if item.ID != direct.ID || !documentKnowledge(*item.Document) || item.Source != "" || documentKnowledge(material) {
		t.Fatal("direct memory or raw material classified incorrectly", item)
	}
}

func TestDirectMemoryDoesNotPromoteSourceMaterial(t *testing.T) {
	// The official Data API stores upload name and extension separately.
	for _, name := range []string{"user_context-0123456789abcdef0123456789abcdef", "user_context-0123456789abcdef0123456789abcdef.txt"} {
		if readableDocumentTitle(Document{Name: name}) != "" {
			t.Fatal("upload hash presented as memory title", name)
		}
	}
	for _, set := range []string{"project_docs", "agent_actions", "user_sessions_from_cache", "agent_trace_feedbacks", "session_learnings:orphan"} {
		d := Document{Metadata: map[string]any{"node_set": []any{set}}}
		if documentKnowledge(d) || documentDirectMemory(d) {
			t.Fatal("source material promoted", set)
		}
	}
	for _, set := range []string{"user_context", "memory"} {
		d := Document{Metadata: map[string]any{"node_set": []any{set}}}
		if !documentKnowledge(d) || !documentDirectMemory(d) || documentSession(d) != "" {
			t.Fatal("missing direct save or invented session", set)
		}
	}
	d := Document{Metadata: map[string]any{"node_set": []string{"memory", "session_learnings"}}}
	if !documentKnowledge(d) || documentDirectMemory(d) {
		t.Fatal("distilled lesson provenance was replaced")
	}
}

func TestOfficialHTTPErrorAndStatusCodeHelper(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte("  token expired: " + strings.Repeat("x", 300)))
	}))
	defer server.Close()

	c := Client{Config: Config{ServiceURL: server.URL}}
	_, err := c.request(context.Background(), "GET", "/api/v1/datasets", nil)
	if err == nil || err.Error() != "official HTTP 401" {
		t.Fatalf("expected 'official HTTP 401', got %v", err)
	}
	var official *OfficialHTTPError
	if !errors.As(err, &official) {
		t.Fatalf("expected OfficialHTTPError, got %T", err)
	}
	if official.Status != 401 || len(official.Body) > 256 || !strings.HasPrefix(official.Body, "token expired:") {
		t.Fatalf("unexpected OfficialHTTPError fields: %+v", official)
	}
	if code, ok := httpStatusCode(err); !ok || code != 401 {
		t.Fatalf("httpStatusCode failed for OfficialHTTPError: %d %v", code, ok)
	}
	if code, ok := httpStatusCode(&ControlResponseError{Status: 403, Message: "forbidden"}); !ok || code != 403 {
		t.Fatalf("httpStatusCode failed for ControlResponseError: %d %v", code, ok)
	}
	if code, ok := httpStatusCode(errors.New("official HTTP 404")); !ok || code != 404 {
		t.Fatalf("httpStatusCode failed for string fallback: %d %v", code, ok)
	}
}

func TestReadCachedTokenValidationAndRotation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "secret.token")
	first := strings.Repeat("a", 32)
	if err := os.WriteFile(path, []byte(first+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkToken := func(want string) {
		t.Helper()
		got, err := readCachedToken(path, 32, true)
		if err != nil || got != want {
			t.Fatalf("readCachedToken() = %q, %v; want %q", got, err, want)
		}
	}
	checkUnavailable := func() {
		t.Helper()
		got, err := readCachedToken(path, 32, true)
		if got != "" || err == nil || err.Error() != "private credential unavailable" {
			t.Fatalf("readCachedToken() = %q, %v; want private credential unavailable", got, err)
		}
	}

	checkToken(first)
	checkToken(first)
	for _, mode := range []os.FileMode{0640, 0604, 0644} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		checkUnavailable()
	}

	second := strings.Repeat("b", 40)
	next := filepath.Join(root, "next.token")
	if err := os.WriteFile(next, []byte(second+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	checkToken(second)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkUnavailable()
	if err := os.WriteFile(next, []byte(second), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(next, path); err != nil {
		t.Fatal(err)
	}
	checkUnavailable()
}

func TestReadCachedTokenFileBoundaries(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "secret.token")
	for _, tc := range []struct {
		name           string
		content        string
		requirePrivate bool
		wantToken      string
		wantError      string
	}{
		{name: "private directory", requirePrivate: true, wantError: "private credential unavailable"},
		{name: "public directory", wantError: "credential unavailable"},
		{name: "private oversized", content: strings.Repeat("a", maxCachedTokenBytes+1), requirePrivate: true, wantError: "credential too large"},
		{name: "public oversized", content: strings.Repeat("a", maxCachedTokenBytes+1), wantError: "credential too large"},
		{name: "private exact max size", content: strings.Repeat("m", maxCachedTokenBytes), requirePrivate: true, wantToken: strings.Repeat("m", maxCachedTokenBytes)},
		{name: "too short after trimming", content: " short \n", requirePrivate: true, wantError: "credential too short"},
		{name: "public trimmed", content: " \tpublic-token\n", wantToken: "public-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := root
			if tc.content != "" {
				target = path
				mode := os.FileMode(0644)
				if tc.requirePrivate {
					mode = 0600
				}
				if err := os.WriteFile(target, []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, mode); err != nil {
					t.Fatal(err)
				}
			}
			token, err := readCachedToken(target, 10, tc.requirePrivate)
			if tc.wantError != "" {
				if token != "" || err == nil || err.Error() != tc.wantError {
					t.Fatalf("readCachedToken() = %q, %v; want %q error", token, err, tc.wantError)
				}
				return
			}
			if token != tc.wantToken || err != nil {
				t.Fatalf("readCachedToken() = %q, %v; want %q", token, err, tc.wantToken)
			}
		})
	}
}

func TestReadCachedTokenRejectsFIFOWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "secret.fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		requirePrivate bool
		wantErr        string
	}{
		{name: "private fifo", requirePrivate: true, wantErr: "private credential unavailable"},
		{name: "public fifo", requirePrivate: false, wantErr: "credential unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				tok, err := readCachedToken(fifo, 10, tc.requirePrivate)
				if tok != "" {
					done <- errors.New("unexpected non-empty token from fifo")
					return
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("readCachedToken(fifo) error = %v; want %q", err, tc.wantErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("readCachedToken blocked on FIFO instead of rejecting non-regular file")
			}
		})
	}
}

func TestClientGetDoesNotPersistKnowledgeDaysSideEffect(t *testing.T) {
	root := t.TempDir()
	stateFile := filepath.Join(root, "client-state.json")
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("official-key"), 0600); err != nil {
		t.Fatal(err)
	}
	docs := []Document{{
		ID:      "d1",
		Dataset: "ds",
		Name:    "记忆 1",
		Created: "2026-11-18T10:00:00Z",
		Metadata: map[string]any{
			"node_set":     []any{"session_learnings"},
			"session_date": "2026-11-18",
		},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/knowledge" {
			json.NewEncoder(w).Encode(map[string]any{
				"project_id": "p1", "dataset_id": "ds",
				"items": []map[string]any{{"doc_id": "d1", "dataset_id": "ds", "kind": "knowledge", "doc_name": "记忆 1", "effective_date": "2026-11-18"}},
			})
			return
		}
		json.NewEncoder(w).Encode(docs)
	}))
	defer server.Close()

	c := Client{Config: Config{ServiceURL: server.URL, TokenFile: token, ClientStateFile: stateFile, ProjectControl: readingControlConfig(t, server.URL)}}
	var raw []Document
	if err := c.get(context.Background(), "/datasets/ds/data", &raw); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(root, "knowledge-source-dates-*.json"))
	if len(matches) != 0 {
		t.Fatalf("Client.get unexpectedly wrote knowledge dates side effect: %v", matches)
	}
	if _, _, err := c.documents(context.Background(), Project{ID: "p1", Dataset: "ds"}, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := c.rememberKnowledgeDays(docs); err != nil {
		t.Fatal(err)
	}
	matches, _ = filepath.Glob(filepath.Join(root, "knowledge-source-dates-*.json"))
	if len(matches) != 1 {
		t.Fatalf("expected rememberKnowledgeDays to record knowledge dates, got %v", matches)
	}
}

func TestLoopbackHTTPClientDoesNotUseEnvironmentProxy(t *testing.T) {
	if sharedHTTPTransport.Proxy != nil {
		t.Fatal("shared transport must not use a proxy")
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	override := &http.Client{Timeout: time.Second}
	client := newHTTPClient(override, 2*time.Second)
	if client.Transport != sharedHTTPTransport || override.Transport != nil || client.Timeout != override.Timeout {
		t.Fatal("transport fallback modified or ignored the caller's client")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	transport := sharedHTTPTransport.Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "127.0.0.1:8910" {
			return nil, errors.New("loopback credential was routed to a proxy")
		}
		conn, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil || req.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Errorf("credential did not reach loopback endpoint: %v", err)
				return
			}
			req.Body.Close()
			io.WriteString(server, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		}()
		return conn, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8910", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture-token")
	response, err := newHTTPClient(&http.Client{Transport: transport}, time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("unexpected loopback response: %d", response.StatusCode)
	}
	sharedErr := &controlplane.ControlError{Status: http.StatusConflict, Code: "revision_conflict"}
	if status, ok := httpStatusCode(sharedErr); !ok || status != http.StatusConflict {
		t.Fatalf("shared error status = %d, %v", status, ok)
	}
}

// These are HTTP fixtures verifying gateway-backed cursor pagination for knowledge, raw documents, and sessions.
func TestOfficialDocumentPaginationLookaheadAndLastPage(t *testing.T) {
	for _, raw := range []bool{false, true} {
		for _, total := range []int{0, 30, 31, 61} {
			t.Run(fmt.Sprintf("raw=%t/total=%d", raw, total), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					start := 0
					if cur := r.URL.Query().Get("cursor"); cur != "" {
						_, _ = fmt.Sscanf(cur, "page-%d", &start)
					}
					end := min(start+30, total)
					hasMore := end < total
					nextCursor := ""
					if hasMore {
						nextCursor = fmt.Sprintf("page-%d", end)
					}
					if raw {
						if r.URL.Path != "/api/raw-records" {
							t.Errorf("unexpected endpoint %s", r.URL.Path)
							w.WriteHeader(http.StatusNotFound)
							return
						}
						items := make([]map[string]any, 0, max(0, end-start))
						for i := start; i < end; i++ {
							items = append(items, map[string]any{
								"kind":       "document",
								"doc_id":     fmt.Sprintf("fixture-document-%03d", i),
								"dataset_id": "fixture-dataset",
								"doc_name":   "fixture.md",
							})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "has_more": hasMore, "next_cursor": nextCursor})
						return
					}
					if r.URL.Path != "/api/knowledge" {
						t.Errorf("unexpected endpoint %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					items := make([]map[string]any, 0, max(0, end-start))
					for i := start; i < end; i++ {
						items = append(items, map[string]any{
							"doc_id":     fmt.Sprintf("fixture-document-%03d", i),
							"dataset_id": "fixture-dataset",
							"kind":       "knowledge",
							"doc_name":   "fixture.md",
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"project_id": "p", "dataset_id": "fixture-dataset",
						"items": items, "has_more": hasMore, "next_cursor": nextCursor,
					})
				}))
				defer server.Close()
				client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
				seen := make([]string, 0, total)
				for offset := 0; ; offset += 30 {
					items, more, err := client.documents(context.Background(), Project{ID: "p", Dataset: "fixture-dataset"}, offset, raw)
					if err != nil {
						t.Fatal(err)
					}
					wantCount := min(30, total-offset)
					if len(items) != wantCount {
						t.Fatalf("offset %d: got %d visible rows, want %d", offset, len(items), wantCount)
					}
					if wantMore := total-offset > 30; more != wantMore {
						t.Fatalf("offset %d: more=%t, want %t", offset, more, wantMore)
					}
					for index, item := range items {
						wantID := fmt.Sprintf("fixture-document-%03d", offset+index)
						if item.ID != wantID {
							t.Fatalf("offset %d row %d: got %s, want %s", offset, index, item.ID, wantID)
						}
						seen = append(seen, item.ID)
					}
					if !more {
						break
					}
				}
				if len(seen) != total {
					t.Fatalf("collected %d documents, want %d", len(seen), total)
				}
			})
		}
	}
}

func TestOfficialDocumentPaginationKeepsServerOffsetAcrossTypeFiltering(t *testing.T) {
	page := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/knowledge" {
			t.Errorf("unexpected request %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page++
		items := []map[string]any{}
		if page == 1 {
			items = append(items, map[string]any{"doc_id": "fixture-document-030", "dataset_id": "fixture-dataset", "kind": "knowledge", "doc_name": "fixture.md"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project_id":  "p",
			"dataset_id":  "fixture-dataset",
			"has_more":    true,
			"next_cursor": fmt.Sprintf("page-%d", page),
			"items":       items,
		})
	}))
	defer server.Close()
	client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	project := Project{ID: "p", Dataset: "fixture-dataset"}
	items, more, err := client.documents(context.Background(), project, 0, false)
	if err != nil || len(items) != 1 || items[0].ID != "fixture-document-030" || !more {
		t.Fatalf("gateway knowledge page mismatch: rows=%+v more=%t err=%v", items, more, err)
	}
}

func TestOfficialDocumentPaginationRejectsEmptyOrDuplicateCursor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nextCursor string
	}{
		{"empty_cursor_with_has_more", ""},
		{"duplicate_cursor_with_has_more", "stuck-cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"project_id":  "p",
					"dataset_id":  "fixture-dataset",
					"has_more":    true,
					"next_cursor": tc.nextCursor,
					"items": []map[string]any{
						{"doc_id": "d1", "dataset_id": "fixture-dataset", "kind": "knowledge", "doc_name": "fixture.md"},
					},
				})
			}))
			defer server.Close()
			client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
			offset := 0
			if tc.nextCursor != "" {
				offset = 30
			}
			_, more, err := client.documents(context.Background(), Project{ID: "p", Dataset: "fixture-dataset"}, offset, false)
			if err == nil || more {
				t.Fatalf("expected error and more=false on %s, got more=%v err=%v", tc.name, more, err)
			}
		})
	}
}

func TestManagedPointLookupsUseOnlyUnifiedRoutes(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "manager.token")
	if err := os.WriteFile(tokenFile, []byte(strings.Repeat("t", 40)), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("point reads and fail-closed errors", func(t *testing.T) {
		var legacyCalls atomic.Int32
		var capCalls atomic.Int32
		var docStatus atomic.Int32
		docStatus.Store(200)

		control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/capabilities":
				capCalls.Add(1)
				fmt.Fprint(w, `{"api_versions":["v1"],"reading_contract":"catalog-cursor-v1","features":["document_lookup_v2","session_lookup_v2","code_activity_v2","tool_graph_batched_v2"]}`)
			case "/v1/datasets/ds-1/documents/doc-1":
				switch docStatus.Load() {
				case 403:
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"error":"project_unconfirmed"}`)
				case 404:
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"error":"document_not_found"}`)
				default:
					fmt.Fprint(w, `{"id":"doc-1","datasetId":"ds-1","name":"lesson.md","mimeType":"text/markdown","externalMetadata":{"node_set":["session_learnings"],"lesson_type":"pitfall","session_id":"sess-1"},"updatedAt":"2026-11-21T08:00:00Z","createdAt":"2026-11-20T08:00:00Z","contentHash":"abc","effective_date":"2026-11-19","category":"踩坑经验","common_category":"","session_id":"sess-1","recall_count":4}`)
				}
			case "/v1/datasets/ds-1/sessions/sess-1":
				fmt.Fprint(w, `{"session_id":"sess-1","dataset_id":"ds-1","user_id":"user-1","agent_id":"codex","last_activity_at":"2026-11-21T09:00:00Z","started_at":"2026-11-21T08:00:00Z","status":"active"}`)
			case "/v1/projects/proj-1/code-activity":
				fmt.Fprint(w, `{"project_id":"proj-1","code_dataset_id":"code-ds-1","dataset_created_at":"2026-11-20T00:00:00Z","active":true,"status":"running","run_id":"run-42","latest_created_at":"2026-11-21T09:00:00Z","latest_started_at":"2026-11-21T09:00:00Z","latest_ended_at":""}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer control.Close()

		official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			legacyCalls.Add(1)
			http.Error(w, "legacy endpoint must not be called when v2 succeeds or fails closed", 500)
		}))
		defer official.Close()

		client := Client{
			Config: Config{
				ServiceURL:      official.URL,
				ClientStateFile: filepath.Join(dir, "state.json"),
				ProjectControl:  &ProjectControlConfig{URL: control.URL, ManagementTokenFile: tokenFile},
			},
		}
		ctx := context.Background()

		// 1. O(1) document lookup
		docItem, err := client.documentInfoByID(ctx, "ds-1", "doc-1")
		if err != nil || docItem.ID != "doc-1" || docItem.Kind != "知识" || docItem.Date != "2026-11-19" || docItem.Source != "sess-1" || docItem.RecallStats == nil || docItem.RecallStats.Count != 4 {
			t.Fatalf("unexpected v2 document lookup: item=%+v err=%v", docItem, err)
		}
		// 2. O(1) session lookup
		sessItem, err := client.source(ctx, Item{Dataset: "ds-1", Source: "sess-1"})
		if err != nil || sessItem.ID != "sess-1" || sessItem.Session == nil || sessItem.Session.User != "user-1" || sessItem.Session.Agent != "codex" {
			t.Fatalf("unexpected v2 session lookup: item=%+v err=%v", sessItem, err)
		}
		// 3. O(1) code activity lookup
		act, err := client.codeActivity(ctx, Project{ID: "proj-1", CodeDataset: "code-ds-1"})
		if err != nil || !act.Active || act.Status != "running" || act.Run != "run-42" {
			t.Fatalf("unexpected v2 code activity: state=%+v err=%v", act, err)
		}
		// Non-colliding routes use only their own response and authorization.
		if capCalls.Load() != 0 {
			t.Fatalf("point reads issued %d capability probes", capCalls.Load())
		}

		// 4. 403 project_unconfirmed fails closed without calling legacy.
		docStatus.Store(403)
		if _, err := client.documentInfoByID(ctx, "ds-1", "doc-1"); !settings.IsControlAuthDenied(err) {
			t.Fatalf("expected 403 fail-closed error, got %v", err)
		}

		// 5. 404 document_not_found returns immediately without calling legacy pagination.
		docStatus.Store(404)
		if _, err := client.documentInfoByID(ctx, "ds-1", "doc-1"); err == nil || !strings.Contains(err.Error(), "官方未提供") {
			t.Fatalf("expected not-found error on document_not_found, got %v", err)
		}

		if legacyCalls.Load() != 0 {
			t.Fatalf("legacy official endpoints were unexpectedly hit %d times", legacyCalls.Load())
		}
	})

	t.Run("missing managed endpoints never scan official lists", func(t *testing.T) {
		var officialReads atomic.Int32
		control := httptest.NewServer(http.HandlerFunc(http.NotFound))
		defer control.Close()
		official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			officialReads.Add(1)
			http.NotFound(w, r)
		}))
		defer official.Close()
		client := Client{Config: Config{
			ServiceURL:     official.URL,
			ProjectControl: &ProjectControlConfig{URL: control.URL, ManagementTokenFile: tokenFile},
		}}
		ctx := context.Background()
		if _, err := client.documentInfoByID(ctx, "ds", "doc"); !isControlNotFound(err) {
			t.Fatalf("document lookup: %v", err)
		}
		if _, err := client.source(ctx, Item{Dataset: "ds", Source: "session"}); !isControlNotFound(err) {
			t.Fatalf("session lookup: %v", err)
		}
		if _, err := client.codeActivity(ctx, Project{ID: "project", CodeDataset: "code"}); !isControlNotFound(err) {
			t.Fatalf("code activity: %v", err)
		}
		if officialReads.Load() != 0 {
			t.Fatalf("unified reads fell back to %d official requests", officialReads.Load())
		}
	})
}

// TestReviewFixFailClosedCapability401NoOfficialFallback verifies GO-P0-01 / CC-P0-05:
// control-plane 401/403 on /v1/capabilities, /v1/overview/bootstrap, or
// /v1/projects/{id}/message-summary must fail closed with zero fallback to
// official /api/v1/* and must never cache supported=false.
func TestReviewFixFailClosedCapability401NoOfficialFallback(t *testing.T) {

	var officialCalls atomic.Int32
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		officialCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer official.Close()

	var capCalls atomic.Int32
	capStatus := atomic.Int32{}
	capStatus.Store(http.StatusUnauthorized)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			capCalls.Add(1)
			w.WriteHeader(int(capStatus.Load()))
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
		case "/v1/overview/bootstrap", "/v1/projects/p1/message-summary":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden"})
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, official.URL, control.URL, token)
	ctx := context.Background()

	// 1. Direct Client O(1) methods must fail closed on capability 401 with zero official hits.
	doc := Document{ID: "doc-1", Dataset: "ds-1"}
	if _, err := a.Client.read(ctx, Item{ID: "doc-1", Dataset: "ds-1", Kind: "知识", Document: &doc}); !settings.IsControlAuthDenied(err) {
		t.Fatalf("Client.read must fail closed on 401, got %v", err)
	}
	if _, err := a.Client.source(ctx, Item{ID: "doc-1", Dataset: "ds-1", Source: "s-1"}); !settings.IsControlAuthDenied(err) {
		t.Fatalf("Client.source must fail closed on 401, got %v", err)
	}
	if _, err := a.Client.documentInfoByID(ctx, "ds-1", "doc-1"); !settings.IsControlAuthDenied(err) {
		t.Fatalf("Client.documentInfoByID must fail closed on 401, got %v", err)
	}
	if _, err := a.Client.codeActivity(ctx, Project{ID: "p1", Dataset: "ds-1", CodeDataset: "code-1"}); !settings.IsControlAuthDenied(err) {
		t.Fatalf("Client.codeActivity must fail closed on 401, got %v", err)
	}

	// 2. loadOverview, loadKnowledgeFeed, loadProjectQueue, runUnifiedSearch must also fail closed.
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading })
	if a.overviewState.Error == "" {
		t.Fatalf("expected fail-closed overview error on 401")
	}

	a.navigate("知识", 0)
	s := a.state()
	drainReading(t, updates, func() bool { return !s.Loading })
	if s.Error == "" {
		t.Fatalf("expected fail-closed knowledge error on 401")
	}

	q := a.projectQueueStateFor(a.access.Directory.Projects[0])
	a.loadProjectQueue(q, a.access.Directory.Projects[0])
	drainReading(t, updates, func() bool { return !q.Loading })
	if q.DocumentError == "" {
		t.Fatalf("expected fail-closed queue DocumentError on 401")
	}

	a.searchUI.Query = "memory"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })

	if capCalls.Load() < 3 {
		t.Fatalf("shared contract checks must not cache a 401, got %d probes", capCalls.Load())
	}

	// 3. Also test v1 bootstrap / message-summary 403 when /v1/capabilities returns 404.
	capStatus.Store(http.StatusNotFound)
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading })
	a.loadProjectQueue(q, a.access.Directory.Projects[0])
	drainReading(t, updates, func() bool { return !q.Loading })

	// 4. R2-GO-P0-01: HTTP 500 on /v1/capabilities MUST fail closed (never cache false, zero official fallback).
	if err := os.WriteFile(token, []byte("synthetic-replacement-token-"+token), 0600); err != nil {
		t.Fatal(err)
	}
	previousCalls := capCalls.Load()
	capStatus.Store(http.StatusInternalServerError)
	if control, _ := a.accessClient(); control.requireReadingContract(ctx) == nil || capCalls.Load() != previousCalls+1 {
		t.Fatalf("HTTP 500 on /v1/capabilities must fail closed, got nil")
	}

	// 5. R2-GO-P0-01: Unreadable/missing token file MUST fail closed with zero official fallback.
	badClient := a.Client
	badCtrl := *a.Config.ProjectControl
	badCtrl.ManagementTokenFile = filepath.Join(t.TempDir(), "does-not-exist.token")
	badClient.Config.ProjectControl = &badCtrl
	if _, err := badClient.documentInfoByID(ctx, "ds-1", "doc-1"); err == nil {
		t.Fatalf("missing management token file must fail closed, got nil")
	}

	// 6. R2-GO-P0-01: Rotating token content at the SAME file path MUST bust controlCapabilitiesCache.
	rotatedTokenFile := filepath.Join(t.TempDir(), "rotated.token")
	goodTok := strings.Repeat("a", 40)
	revokedTok := strings.Repeat("b", 40)
	if err := os.WriteFile(rotatedTokenFile, []byte(goodTok), 0600); err != nil {
		t.Fatal(err)
	}
	var rotCapCalls atomic.Int32
	rotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			rotCapCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+goodTok {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
				return
			}
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureOverview},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer rotSrv.Close()

	rotClient := ProjectControlClient{Config: ProjectControlConfig{URL: rotSrv.URL, ManagementTokenFile: rotatedTokenFile}}
	has1, err := rotClient.probeFeature(ctx, v2FeatureOverview)
	if err != nil || !has1 || rotCapCalls.Load() != 1 {
		t.Fatalf("initial token probe expected true/nil/1, got has=%v err=%v calls=%d", has1, err, rotCapCalls.Load())
	}
	// Cached hit with same token content.
	has2, err := rotClient.probeFeature(ctx, v2FeatureOverview)
	if err != nil || !has2 || rotCapCalls.Load() != 1 {
		t.Fatalf("cached probe expected true/nil/1, got has=%v err=%v calls=%d", has2, err, rotCapCalls.Load())
	}
	// Overwrite same path with revoked token -> cache key digest changes -> MUST re-probe and fail closed 401!
	if err := os.WriteFile(rotatedTokenFile, []byte(revokedTok), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rotClient.probeFeature(ctx, v2FeatureOverview); !settings.IsControlAuthDenied(err) {
		t.Fatalf("rotated revoked token at same path must bust cache and return 401, got err=%v calls=%d", err, rotCapCalls.Load())
	}
	if rotCapCalls.Load() != 2 {
		t.Fatalf("expected second /v1/capabilities probe after token rotation, got %d", rotCapCalls.Load())
	}

	if officialCalls.Load() != 0 {
		t.Fatalf("FAIL-CLOSED VIOLATION: official /api/v1/* received %d requests after control-plane errors", officialCalls.Load())
	}
}
