package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestSearchTypeSwitchKeepsResultsClickableAndOpensReader(t *testing.T) {
	a := projectUIFixture()
	a.OpenSearch()
	a.searchUI.Query = "sandbox"
	a.searchUI.Rows = []Item{{ID: "knowledge-hit", Dataset: "ds", Kind: "知识片段", Title: "Knowledge hit", Body: "A knowledge result", BodyLoaded: true}, {ID: "raw-hit", Dataset: "ds", Kind: "原始材料片段", Title: "Raw hit", Body: "An original record", BodyLoaded: true}}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "搜索内容类型") // middle segment: knowledge
	clickProjectUI(t, tt, "A knowledge result")
	if a.searchUI.Open {
		t.Fatal("switching result type disabled an already returned result")
	}
	if a.page != "知识" || a.project != 0 || a.kind != "知识" || !tt.HasText("项目内容工具栏") || !tt.HasText("A knowledge result") {
		t.Fatal("result did not open the corresponding knowledge reader", a.page, a.kind)
	}
}

func TestSearchPreviewHidesTechnicalEnvelopeWithoutChangingSource(t *testing.T) {
	raw := "Lesson-Type: pitfall\nState-Key: unique-key\n# Session learning (session s)\n\nSandbox listeners require explicit permission."
	i := Item{Title: "检索片段", Kind: "知识片段", Body: raw, Preview: raw}
	title, preview := searchRowText(i)
	if title != "Sandbox listeners require explicit permission." || preview != "" || i.Body != raw {
		t.Fatal("technical envelope leaked or source changed", title, preview)
	}
}

func TestSearchChangedQueryNeverShowsPreviousRows(t *testing.T) {
	a := projectUIFixture()
	a.searchUI.Query = "first"
	a.searchUI.Rows = []Item{{ID: "old", Dataset: "ds", Title: "previous result"}}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()
	if len(a.visibleSearchRows()) != 1 {
		t.Fatal("completed results missing")
	}
	a.searchUI.Query = "second"
	a.cancelChangedSearch()
	if len(a.visibleSearchRows()) != 0 {
		t.Fatal("old rows displayed while debouncing")
	}
	a.searchUI.Loading = true
	a.searchUI.Submitted = a.searchSignature()
	if len(a.visibleSearchRows()) != 0 {
		t.Fatal("old rows displayed under in-flight query")
	}
}

func TestSearchSessionHeaderIsNotTheHitTitle(t *testing.T) {
	i := Item{Title: "Session ID: codex_123", Preview: "Session ID: codex_123\n\nThe actual matching content.", Body: "original bytes"}
	title, preview := searchRowText(i)
	if title != "The actual matching content." || strings.Contains(preview, "Session ID:") || i.Body != "original bytes" {
		t.Fatal(title, preview)
	}
}

func TestSearchRecentDefaultsAndTypeSwitchUseOneCompletedCatalog(t *testing.T) {
	var searches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search" {
			searches.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
			return
		}
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/search/recent":
			if r.URL.Query().Get("limit") != "20" {
				t.Error("recent search must request a bounded list")
			}
			var resp v2SearchRecentResponse
			for n := 7; n >= 5; n-- {
				resp.KnowledgeItems = append(resp.KnowledgeItems, v2KnowledgeItem{DocID: fmt.Sprintf("k%d", n), DatasetID: "ds", Title: fmt.Sprintf("Recent knowledge %d", n)})
				resp.SessionItems = append(resp.SessionItems, v2SearchSessionItem{SessionID: fmt.Sprintf("r%d", n), DatasetID: "ds", Label: fmt.Sprintf("Recent record %d", n)})
			}
			resp.KnowledgeItems = append(resp.KnowledgeItems, v2KnowledgeItem{DocID: "foreign", DatasetID: "unrelated"}, resp.KnowledgeItems[0])
			resp.SessionItems = append(resp.SessionItems, v2SearchSessionItem{SessionID: "foreign", DatasetID: "unrelated"}, resp.SessionItems[0])
			json.NewEncoder(w).Encode(resp)
		case "/v1/search/metadata":
			json.NewEncoder(w).Encode(v2SearchMetadataResponse{})
		case "/v1/projects/p/session-drift", "/v1/knowledge/recalls":
			http.NotFound(w, r)
		default:
			t.Error("unexpected search request", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := projectUIFixture()
	a.Config.ServiceURL = server.URL
	a.Config.ProjectControl = readingControlConfig(t, server.URL)
	a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
	a.Client.Config = a.Config
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 30)
	a.Update = func(fn func()) { updates <- fn }
	a.OpenSearch()
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if searches.Load() != 0 || len(a.searchUI.Rows) != 6 {
		t.Fatal("recent defaults issued search or wrong bound", searches.Load(), len(a.searchUI.Rows))
	}
	if a.searchUI.Rows[0].ID != "k7" || a.searchUI.Rows[3].ID != "r7" {
		t.Fatal("recent category order not chronological", a.searchUI.Rows)
	}
	for _, kind := range []string{"知识", "原始记录", "全部"} {
		a.searchUI.Type = kind
		rows := a.visibleSearchRows()
		want := 3
		if kind == "全部" {
			want = 6
		}
		if len(rows) != want || a.searchUI.Submitted != a.searchSignature() || searches.Load() != 0 {
			t.Fatal("local category changed remote catalog")
		}
	}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, removed := range []string{"搜索范围", "条件已更改", "按 Enter", "↑↓ 选择", "筛选框"} {
		if tt.HasText(removed) {
			t.Fatal("removed instruction/filter remains", removed)
		}
	}
	fixtureImage(t, tt, "search-recent-defaults")
	a.searchUI.Focus = true
	tt.Frame()
	tt.Type("new")
	tt.Advance(time.Second)
	if searches.Load() != 0 || a.searchUI.Loading {
		t.Fatal("typing submitted a search")
	}
	if rows, err := a.Client.manualSearchHistory(); err != nil || len(rows) != 0 {
		t.Fatal("typing recorded an unsubmitted query", rows, err)
	}
	tt.Key(0, ui.KeyEnter)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if searches.Load() != 2 {
		t.Fatal("Enter did not submit both retrieval lanes once")
	}
	if rows, err := a.Client.manualSearchHistory(); err != nil || len(rows) != 1 || rows[0].Query != "new" {
		t.Fatal("Enter did not record the submitted query", rows, err)
	}
}

func TestSearchSourceDocumentUsesNormalThreePaneReader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc := Document{ID: "document", Dataset: "ds", Name: "Official source.md", Created: "2026-11-12T10:00:00Z"}
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/datasets/ds/documents/document/body":
			body := "Full official document body."
			json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: doc.ID, DatasetID: doc.Dataset, Body: &body})
		case "/v1/datasets/ds/documents/document":
			json.NewEncoder(w).Encode(documentLookupV2Response{Document: doc})
		case "/v1/projects/p/raw-records":
			json.NewEncoder(w).Encode(v2RawRecordsResponse{DatasetID: "ds", CacheReady: true,
				Items: []v2RawRecordItem{{ItemKind: "document", Document: &doc}}})
		case "/v1/search/recent":
			json.NewEncoder(w).Encode(v2SearchRecentResponse{KnowledgeItems: []v2KnowledgeItem{{DocID: "k", DatasetID: "ds", Title: "Readable title"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := projectUIFixture()
	a.Config.ServiceURL = server.URL
	a.Config.ProjectControl = readingControlConfig(t, server.URL)
	a.Client.Config = a.Config
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 30)
	a.Update = func(fn func()) { updates <- fn }
	a.searchUI = unifiedSearchState{Query: "official", Type: "原始记录", Open: true}
	i := Item{ID: "chunk", Dataset: "ds", Kind: "原始材料片段", Title: "Snippet", SourceDocument: "document", Body: "partial", BodyLoaded: true}
	a.openSearchResult(i)
	drainReading(t, updates, func() bool {
		return a.state().Selected != nil && a.state().Selected.ID == "document" && !a.state().Reading
	})
	if a.page != "知识" || a.kind != "原始记录" || a.state().Selected.Body != "Full official document body." || !containsReadingItem(a.state().Items, a.state().Selected.Key()) {
		t.Fatal("source resolution lost real reader or selection")
	}
	a.returnToSearch()
	if !a.searchUI.Open || a.searchUI.Query != "official" || a.searchUI.Type != "原始记录" {
		t.Fatal("return lost search state")
	}
	a.closeUnifiedSearch()
	// Recent catalog is metadata-only when readable titles already exist.
	control, _ := a.accessClient()
	rows, err := searchRecentItemsV2(context.Background(), control, []Project{{ID: "p", Dataset: "ds"}}, "p", "", "")
	if err != nil || len(rows) != 1 || rows[0].Title != "Readable title" || rows[0].BodyLoaded {
		t.Fatal("recent catalog should remain metadata-only", rows, err)
	}
}

func TestSearchRestingRowsHaveNoSelectionAndHoverShowsContent(t *testing.T) {
	a := projectUIFixture()
	a.OpenSearch()
	a.searchUI.Query = ""
	a.searchUI.Rows = []Item{{ID: "recent", Dataset: "ds", Kind: "会话", Title: "Recent conversation", Preview: "The complete conversation preview", BodyLoaded: true}}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()
	tt := ui.NewTester(a.View, 1200, 820)
	if a.searchUI.KeyboardSelection || tt.HasText("The complete conversation preview") {
		t.Fatal("recent content should be compact and unselected at rest")
	}
	r, ok := tt.Find("Recent conversation")
	if !ok {
		t.Fatal("missing result")
	}
	tt.Move(r.X+r.W/2, r.Y+r.H/2)
	tt.Advance(700 * time.Millisecond)
	if !tt.HasText("Recent conversation\n\nThe complete conversation preview") {
		t.Fatal("official hover tooltip did not show the content", tt.Texts())
	}
	fixtureImage(t, tt, "search-hover-preview")
}

func TestSearchPaletteV4ProjectScopeChipAndPersistence(t *testing.T) {
	a := projectUIFixture()
	// Opening from a project page with empty query defaults "仅当前项目" to active.
	a.page = "知识"
	a.project = 0
	a.OpenSearch()
	if a.searchUI.Scope != a.Config.Projects[0].ID {
		t.Fatalf("expected project scope %q when opened from project page, got %q", a.Config.Projects[0].ID, a.searchUI.Scope)
	}
	a.searchUI.Query = "sandbox"
	a.searchUI.Rows = []Item{
		{ID: "k1", Dataset: "ds", Kind: "知识片段", Title: "Sandbox listener rule", Body: "Sandbox listener requires explicit opt-in.", Preview: "Sandbox listener requires explicit opt-in.", BodyLoaded: true, SearchMatch: "关键词匹配", Date: "2026-11-20"},
		{ID: "123e4567-e89b-12d3-a456-426614174000", Dataset: "ds", Kind: "会话", Title: "123e4567-e89b-12d3-a456-426614174000", Session: &Session{ID: "codex_123e4567-e89b-12d3-a456-426614174000", Dataset: "ds"}, Preview: "Sandbox session discussion", BodyLoaded: true, SearchMatch: "语义相关", Date: "2026-11-19"},
	}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()

	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("仅当前项目") || !tt.HasText("共 2 项") {
		t.Fatalf("V4 palette controls missing: %v", tt.Texts())
	}
	if tt.HasText("查看全部结果") || tt.HasText("检索结果页") {
		t.Fatalf("removed search results page controls remain in ⌘K footer: %v", tt.Texts())
	}
	// Verify ~120px top offset regardless of window height.
	if panel, ok := tt.Find("搜索记忆与原始记录弹框"); !ok || panel.Y < 110 || panel.Y > 130 {
		t.Fatalf("expected ⌘K panel positioned ~120px from top, got ok=%v rect=%+v", ok, panel)
	}
	// Raw UUID must not leak as the row title.
	if tt.HasText("123e4567-e89b-12d3-a456-426614174000") {
		t.Fatal("bare UUID leaked in search palette row")
	}

	// Clicking v4Segmented keeps ↑↓ working via overlay shortcuts, and ⌘↵ no longer navigates to 检索结果.
	clickProjectUI(t, tt, "搜索内容类型")
	tt.Key(0, ui.KeyDown)
	if !a.searchUI.KeyboardSelection || a.searchUI.Selection != 0 {
		t.Fatalf("↑↓ keyboard selection broke after clicking segmented filter: kb=%v sel=%d", a.searchUI.KeyboardSelection, a.searchUI.Selection)
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	if a.page == "检索结果" || !a.searchUI.Open {
		t.Fatalf("⌘↵ should not open removed 检索结果 page: page=%q open=%v", a.page, a.searchUI.Open)
	}

	// Closing and reopening ⌘K preserves last non-empty query, scope, type, rows, selection, and scroll.
	a.searchUI.Scroll.Y = 48
	a.closeUnifiedSearch()
	a.navigate("总览", 0)
	a.OpenSearch()
	if !a.searchUI.Open || a.searchUI.Query != "sandbox" || a.searchUI.Scope != a.Config.Projects[0].ID || a.searchUI.Type != "知识" || !a.searchUI.KeyboardSelection || a.searchUI.Selection != 0 || a.searchUI.Scroll.Y != 48 || len(a.searchUI.Rows) != 2 {
		t.Fatalf("reopening ⌘K lost last search context: %+v", a.searchUI)
	}

	// Clearing query resets cached search; subsequent reopen on overview defaults to global scope.
	tt.Frame()
	clickProjectUI(t, tt, "清空关键词")
	if a.searchUI.Query != "" {
		t.Fatalf("clear button did not empty query: %q", a.searchUI.Query)
	}
	a.closeUnifiedSearch()
	a.OpenSearch()
	if a.searchUI.Scope != "" {
		t.Fatalf("expected global scope when reopened with empty query on overview, got %q", a.searchUI.Scope)
	}
}

func TestSearchPaletteFromProjectManageTabAndCommonMemoryJump(t *testing.T) {
	a := projectUIFixture()
	a.Config.Common = []Project{{ID: "common-user", Name: "通用记忆", Dataset: "ds-common"}}
	// Confirm searchCatalog("") includes a.Config.Common alongside projects.
	catalog := a.searchCatalog("")
	hasCommon := false
	for _, p := range catalog {
		if p.Dataset == "ds-common" {
			hasCommon = true
			break
		}
	}
	if !hasCommon {
		t.Fatalf("searchCatalog(\"\") missing common memory dataset: %+v", catalog)
	}

	// Mark first project hidden; second project is visible.
	p0 := a.Config.Projects[0]
	a.projectVisibility = projectVisibilityState{
		loaded: true,
		Hidden: map[string]bool{p0.ID + "/" + p0.Dataset: true},
	}
	a.navigate("总览", 0)
	if proj, ok := a.searchTargetProject(); !ok || proj.ID != a.Config.Projects[1].ID {
		t.Fatalf("expected visible project %q on overview, got ok=%v proj=%+v", a.Config.Projects[1].ID, ok, proj)
	}

	// Open ⌘K from project "管理" tab and jump directly to a common memory hit via Enter.
	a.navigateKind("知识", 1, "管理")
	a.OpenSearch()
	a.searchUI.Scope = ""
	a.searchUI.Query = "sandbox"
	commonHit := Item{ID: "cm-1", Dataset: "ds-common", Kind: "知识片段", Title: "Common sandbox preference", Body: "Always use explicit opt-in.", Preview: "Always use explicit opt-in.", BodyLoaded: true, SearchMatch: "关键词匹配", Date: "2026-11-20"}
	a.searchUI.Rows = []Item{commonHit}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()

	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("清空") {
		t.Fatal("distinct clear text button missing when query is non-empty")
	}
	tt.Key(0, ui.KeyDown)
	a.searchSubmitOrOpen()
	if a.searchUI.Open || a.page != "通用知识" || a.project != 0 || a.state().Selected == nil || a.state().Selected.ID != "cm-1" {
		t.Fatalf("Enter on common memory hit did not open 通用知识 and select item: open=%v page=%q proj=%d sel=%+v", a.searchUI.Open, a.page, a.project, a.state().Selected)
	}
}

func TestSearchPaletteLoadingSkeletonAndReduceMotion(t *testing.T) {
	a := projectUIFixture()
	a.OpenSearch()
	a.searchUI.Loading = true
	a.searchUI.Rows = nil
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("搜索中…") {
		t.Fatal("loading state missing skeleton status")
	}
}

func TestSearchSpaceCollapsedWrapperStrippingAndNoKnowledgeTitleDuplication(t *testing.T) {
	raw := "Lesson-Type: state State-Key: desktop/window Session learning (session codex_s1) Session ID: codex_s1 Window stays 1200x820 by default."
	item := Item{
		ID:          "chunk-collapsed",
		Dataset:     "ds",
		Kind:        "知识片段",
		Title:       "检索片段",
		Body:        raw,
		Preview:     raw,
		SearchMatch: "关键词匹配",
	}
	title, preview := searchRowText(item)
	if title != "Window stays 1200x820 by default." || preview != "" || item.Body != raw {
		t.Fatalf("space-collapsed wrapper leaked or source mutated: title=%q preview=%q body=%q", title, preview, item.Body)
	}

	// Knowledge hit with multi-sentence body and non-empty query must not duplicate "title — preview".
	longBody := "First sentence explains the rule. Second sentence mentions sandbox opt-in details."
	knowledgeHit := Item{
		ID:          "chunk-know",
		Dataset:     "ds",
		Kind:        "知识片段",
		Title:       "First sentence explains the rule.",
		Body:        longBody,
		Preview:     longBody,
		SearchMatch: "关键词匹配",
	}
	primary, secondary := searchItemPrimaryText(knowledgeHit, "sandbox")
	if secondary != "" || !strings.Contains(primary, "sandbox") || strings.Contains(primary, " — ") {
		t.Fatalf("knowledge hit duplicated title and preview: primary=%q secondary=%q", primary, secondary)
	}
}

func TestSearchPageUsesGoGatewayEndpoints(t *testing.T) {
	a := New(Config{ServiceURL: coldStartTestURL, Projects: []Project{{ID: "p", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, coldStartTestURL)}, nil)
	var searchCalls, recentCalls atomic.Int32
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/search/recent":
			fmt.Fprint(w, `{"recent_items":[]}`)
		case "/api/search/recent":
			recentCalls.Add(1)
			fmt.Fprint(w, `{"recent_items":[{"doc_id":"recent","dataset_id":"ds","kind":"knowledge"}]}`)
		case "/v1/capabilities":
			fmt.Fprint(w, `{"api_versions":["v2","v1"],"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/search":
			searchCalls.Add(1)
			var request api.SearchRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ProjectID != "p" || request.Query != "WAL" {
				t.Errorf("unexpected search request: %+v %v", request, err)
			}
			fmt.Fprint(w, `{"ok":true,"items":[{"doc_id":"result","dataset_id":"ds","kind":"knowledge","title":"WAL"}]}`)
		default:
			t.Errorf("unexpected search request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	a.OpenSearch()
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if rows := a.visibleSearchRows(); recentCalls.Load() != 1 || len(rows) != 1 || rows[0].ID != "recent" {
		t.Fatalf("wrong gateway recent items: %+v %q", rows, a.searchUI.Error)
	}
	a.searchUI.Query = "WAL"
	a.searchPage.CancelChanged()
	a.searchPage.SubmitOrOpen()
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if rows := a.visibleSearchRows(); searchCalls.Load() != 1 || len(rows) != 1 || rows[0].ID != "result" {
		t.Fatalf("wrong gateway search results: %+v %q", rows, a.searchUI.Error)
	}
}

func TestDesignV3RetryOnlyFailedLaneIncludingEmptySuccess(t *testing.T) {
	var lexical, semantic atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input map[string]any
		json.NewDecoder(r.Body).Decode(&input)
		hits := []map[string]any{}
		if sem, _ := input["semantic"].(bool); !sem {
			lexical.Add(1)
		} else {
			semantic.Add(1)
			if fail.Load() {
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			}
			hits = append(hits, map[string]any{"dataset_id": "p", "document_id": "recovered", "snippet": "semantic result"})
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": hits})
	}))
	defer server.Close()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	first := c.searchLanes(context.Background(), []Project{{Dataset: "p"}}, "query", searchLaneResult{})
	if !first.KeywordOK || first.SemanticOK || first.message() != "暂时只能按关键词查找" {
		t.Fatal("incorrect partial result", first)
	}
	fail.Store(false)
	second := c.searchLanes(context.Background(), []Project{{Dataset: "p"}}, "query", first)
	if second.err() != nil || len(second.rows("query")) != 1 || lexical.Load() != 1 || semantic.Load() != 2 {
		t.Fatalf("retry repeated the successful empty lane: %+v, calls %d/%d", second, lexical.Load(), semantic.Load())
	}
}

func TestDesignV3SearchRetainsSuccessfulLane(t *testing.T) {
	for _, failed := range []string{"CHUNKS_LEXICAL", "CHUNKS"} {
		t.Run(failed, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input map[string]any
				json.NewDecoder(r.Body).Decode(&input)
				sem, _ := input["semantic"].(bool)
				if (failed == "CHUNKS_LEXICAL" && !sem) || (failed == "CHUNKS" && sem) {
					http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{
					"ok":            true,
					"items":         []any{},
					"semantic_hits": []map[string]any{{"dataset_id": "p", "document_id": "official-doc", "title": "kept", "snippet": "库存扣减使用原子更新"}},
				})
			}))
			defer server.Close()
			rows, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}).searchBoth(context.Background(), []Project{{Dataset: "p"}}, "库存")
			if err == nil || len(rows) != 1 || rows[0].SourceDocument != "official-doc" {
				t.Fatalf("lost successful lane or its official identity: %+v %v", rows, err)
			}
		})
	}
}

func TestDesignV3SearchErrorIsNotEmptyResult(t *testing.T) {
	a := commonUIFixture()
	s := &a.searchUI
	s.Open, s.Loaded = true, false
	s.Query, s.Error = "query", "搜索失败"
	s.Submitted = a.searchSignature()
	tt := ui.NewTester(a.searchDialog, 1200, 820)
	if tt.HasText("没有匹配内容") || tt.HasText("没有找到结果") {
		t.Fatal("search failure rendered as a completed zero result")
	}
}

func TestOverviewSearchHistoryOnlyRecordsEditedDialogInput(t *testing.T) {
	a := overviewFixture(t)
	a.searchUI.Query = "agent search must not appear"
	a.rememberManualSearch()
	rows, err := a.Client.overviewSearchHistory(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("untyped query recorded: %+v %v", rows, err)
	}
	for _, query := range []string{"first search", "second search", "first search"} {
		a.searchUI.Query, a.searchUI.HistoryDirty = query, true
		a.rememberManualSearch()
	}
	reopened := New(a.Config, nil)
	rows, err = reopened.Client.overviewSearchHistory(context.Background())
	if err != nil || len(rows) != 2 || rows[0].Title != "first search" || rows[1].Title != "second search" || rows[0].At.IsZero() {
		t.Fatalf("persisted history incorrect: %+v %v", rows, err)
	}
	reopened.searchUI.Query, reopened.searchUI.HistoryDirty = "  ", true
	reopened.rememberManualSearch()
	rows, err = reopened.Client.overviewSearchHistory(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatal("empty query recorded")
	}
	other := reopened.Client
	other.Config.ServiceURL = "http://another-instance"
	rows, err = other.overviewSearchHistory(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatal("history crossed service identities")
	}
}

func TestOverviewSearchHistoryRenderingAndExpansion(t *testing.T) {
	for _, size := range [][2]int{{1200, 820}, {1440, 900}} {
		a := overviewFixture(t)
		v := &a.overviewState
		v.SearchHistory, v.HistoryLoaded = true, true
		for _, title := range []string{"question one", "question two", "question three", "older fourth question"} {
			v.History = append(v.History, overviewEvent{Key: title, Title: title, Project: "全局", State: "搜索记录", At: time.Date(2026, 1, 2, 3, 4, 0, 0, time.Local)})
		}
		tt := ui.NewTester(a.overviewShell, size[0], size[1])
		v.Scroll.Y = 120
		tt.Frame()
		if !tt.HasText("最近搜索") || !tt.HasText("question one") || !tt.HasText("older fourth question") || !tt.HasText("2026/01/02 03:04") {
			t.Fatal("history type, questions, or historical date missing")
		}
		if tt.HasText("查看搜索历史") {
			t.Fatal("obsolete expansion visible")
		}
		fixtureImage(t, tt, "search-history")
	}
}

func TestOverviewHistoryEmptyStateStaysInsidePanel(t *testing.T) {
	a := overviewFixture(t)
	a.overviewState.SearchHistory = true
	a.overviewState.HistoryLoaded = true
	tt := ui.NewTester(a.overviewShell, 1200, 820)
	tt.Frame()
	panel, ok := tt.Find("近期动态内容")
	if !ok {
		t.Fatal("missing activity panel")
	}
	message, ok := tt.Find("暂无搜索历史")
	if !ok {
		t.Fatal("missing empty state")
	}
	if message.Y < panel.Y || message.Y+message.H > panel.Y+panel.H {
		t.Fatalf("empty message outside panel: message=%+v panel=%+v", message, panel)
	}
	delta := message.Y + message.H/2 - (panel.Y + panel.H/2)
	if delta < -35 || delta > 35 {
		t.Fatalf("empty message not centered in panel: delta=%v", delta)
	}
}

func TestOverviewSearchHistoryDiscardsUnsubmittedTypingOnClose(t *testing.T) {
	a := overviewFixture(t)
	a.searchUI.Open, a.searchUI.Focus, a.searchUI.Loaded = true, true, true
	tt := ui.NewTester(a.searchDialog, 1200, 820)
	tt.Frame()
	tt.Type("manual dialog question")
	if err := tt.Click("关闭搜索"); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Client.overviewSearchHistory(context.Background())
	if err != nil || len(rows) != 0 {
		t.Fatalf("unsubmitted dialog input was persisted: %+v %v", rows, err)
	}
}

func TestScalingP1ThreeLaneProgressiveSearchAndLexicalSoftTimeout(t *testing.T) {
	prevTimeout := lexicalSearchSoftTimeout
	lexicalSearchSoftTimeout = 80 * time.Millisecond
	t.Cleanup(func() { lexicalSearchSoftTimeout = prevTimeout })

	token := p1TestTokenFile(t)
	var recentV2Calls, metaCalls, semanticCalls, lexicalCalls, overviewDocsCalls atomic.Int32
	semanticGate := make(chan struct{})

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureSearch},
			})
		case "/v1/search/recent":
			recentV2Calls.Add(1)
			_ = json.NewEncoder(w).Encode(v2SearchRecentResponse{
				Generation: 1,
				KnowledgeItems: []v2KnowledgeItem{
					{DocID: "rec-k1", DatasetID: "ds-1", ProjectID: "p1", Title: "最近知识", EffectiveDate: "2026-11-21", Kind: "knowledge", PreviewText: "最近知识预览"},
				},
				SessionItems: []v2SearchSessionItem{
					{SessionID: "codex_rec1", DatasetID: "ds-1", ProjectID: "p1", Label: "最近会话主题", MsgCount: 4, ToolCalls: 2, LastActivityAt: "2026-11-21T09:00:00Z"},
				},
			})
		case "/v1/search/metadata":
			metaCalls.Add(1)
			_ = json.NewEncoder(w).Encode(v2SearchMetadataResponse{
				Query:      r.URL.Query().Get("q"),
				Generation: 1,
				Items: []v2KnowledgeItem{
					{DocID: "meta-1", DatasetID: "ds-1", ProjectID: "p1", Title: "WAL 模式配置", EffectiveDate: "2026-11-21", Kind: "knowledge", PreviewText: "SQLite WAL 配置要点", MatchField: "title"},
					{DocID: "meta-raw-1", DatasetID: "ds-1", ProjectID: "p1", Title: "WAL 原始文档", EffectiveDate: "2026-11-21", Kind: "raw_doc", PreviewText: "raw doc preview", MatchField: "doc_name"},
				},
			})
		case "/api/search":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if sem, _ := body["semantic"].(bool); !sem {
				lexicalCalls.Add(1)
				select {
				case <-r.Context().Done():
					return
				case <-time.After(300 * time.Millisecond):
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
				}
				return
			}
			semanticCalls.Add(1)
			<-semanticGate
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    true,
				"items": []any{},
				"semantic_hits": []map[string]any{
					{"dataset_id": "ds-1", "document_id": "doc-sem-1", "title": "WAL 讨论", "snippet": "语义命中 WAL 相关讨论", "metadata": map[string]any{"node_set": []any{"session_learnings"}}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	cognee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/data") {
			overviewDocsCalls.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer cognee.Close()

	a, updates := p1TestApp(t, cognee.URL, control.URL, token)
	// 1. Empty query hits /v1/search/recent (0 full-catalog calls).
	a.openUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if recentV2Calls.Load() != 1 || overviewDocsCalls.Load() != 0 || len(a.visibleSearchRows()) != 2 {
		t.Fatalf("expected /v1/search/recent=1 overview=0 rows=2, got recent=%d overview=%d rows=%d", recentV2Calls.Load(), overviewDocsCalls.Load(), len(a.visibleSearchRows()))
	}

	// 2. Non-empty query renders Lane 1 (metadata) progressively while semantic & lexical are still running!
	a.searchUI.Query = "WAL"
	a.submitUnifiedSearch()
	drainReading(t, updates, func() bool { return len(a.visibleSearchRows()) >= 1 })
	if !a.searchUI.Loading {
		t.Fatalf("expected Loading=true while semantic & lexical lanes are still in flight")
	}
	if a.visibleSearchRows()[0].ID != "meta-1" {
		t.Fatalf("expected progressive Lane 1 metadata hit meta-1 first, got %+v", a.visibleSearchRows())
	}

	// Unblock semantic lane; lexical lane will exceed 80ms soft timeout and yield non-blocking hint.
	close(semanticGate)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if metaCalls.Load() != 1 || semanticCalls.Load() != 1 || lexicalCalls.Load() != 1 {
		t.Fatalf("expected 3 search lanes fired, got meta=%d sem=%d lex=%d", metaCalls.Load(), semanticCalls.Load(), lexicalCalls.Load())
	}
	if len(a.visibleSearchRows()) < 3 {
		t.Fatalf("expected merged metadata (knowledge+raw_doc) + semantic rows >=3, got %d", len(a.visibleSearchRows()))
	}
	foundRawDoc := false
	for _, row := range a.visibleSearchRows() {
		if row.ID == "meta-raw-1" {
			foundRawDoc = true
			if row.Kind != "文档" {
				t.Fatalf("expected raw_doc mapped to Kind=文档, got %q", row.Kind)
			}
		}
	}
	if !foundRawDoc {
		t.Fatalf("missing raw_doc metadata search hit meta-raw-1")
	}
	if !a.searchUI.Lanes.KeywordTimedOut || !strings.Contains(a.searchUI.Error, "词法全文检索超时") {
		t.Fatalf("expected non-blocking lexical soft-timeout hint, got timedOut=%v err=%q", a.searchUI.Lanes.KeywordTimedOut, a.searchUI.Error)
	}
}

// TestReviewFixSearchEmptyScopeIdentityAndMonotonicMerge verifies GO-P1-10.
func TestReviewFixSearchEmptyScopeIdentityAndMonotonicMerge(t *testing.T) {

	var recentIdentity, metaIdentity atomic.Value
	var searchCalls atomic.Int32
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureSearch},
			})
		case "/v1/search/recent":
			searchCalls.Add(1)
			recentIdentity.Store(r.Header.Get(v2HeaderReadingIdentity))
			_ = json.NewEncoder(w).Encode(v2SearchRecentResponse{
				KnowledgeItems: []v2KnowledgeItem{
					{DocID: "r-1", DatasetID: "ds-1", ProjectID: "p1", Title: "最近记忆 1", Kind: "knowledge", PreviewText: "最近摘要", IsUnread: true},
				},
			})
		case "/v1/search/metadata":
			searchCalls.Add(1)
			metaIdentity.Store(r.Header.Get(v2HeaderReadingIdentity))
			_ = json.NewEncoder(w).Encode(v2SearchMetadataResponse{
				Query: r.URL.Query().Get("q"),
				Items: []v2KnowledgeItem{
					{DocID: "m-1", DatasetID: "ds-1", ProjectID: "p1", Title: "命中记忆 1", Kind: "knowledge", PreviewText: "命中内容"},
				},
			})
		case "/api/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)

	// 1. Deleted/invalid scope -> len(projects) == 0 -> returns 0 items with ZERO backend calls!
	a.searchUI.Scope = "deleted-project-id"
	a.searchUI.Query = "anything"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	if len(a.searchUI.Rows) != 0 || searchCalls.Load() != 0 {
		t.Fatalf("invalid project scope must return empty without hitting backend: rows=%d calls=%d", len(a.searchUI.Rows), searchCalls.Load())
	}

	// 2. Valid empty query -> sends X-Memlane-Reading-Identity to /v1/search/recent.
	a.searchUI.Scope = ""
	a.searchUI.Query = ""
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := recentIdentity.Load().(string); got == "" {
		t.Fatalf("expected X-Memlane-Reading-Identity on /v1/search/recent")
	}

	// 3. Valid keyword query -> sends X-Memlane-Reading-Identity to /v1/search/metadata.
	a.searchUI.Query = "命中"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := metaIdentity.Load().(string); got == "" {
		t.Fatalf("expected X-Memlane-Reading-Identity on /v1/search/metadata")
	}
}

func TestSearchBothLabelsActualMatchesAndKeepsOfficialIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		if in["q"] != "库存" {
			t.Error("unexpected request", in)
		}
		if sem, _ := in["semantic"].(bool); !sem {
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"items": []map[string]any{
					{"dataset_id": "p", "doc_id": "doc-literal", "kind": "knowledge", "title": "库存扣减使用原子更新"},
					{"dataset_id": "p", "doc_id": "zero", "kind": "knowledge", "title": "unrelated zero-score top-k candidate"},
				},
				"semantic_hits": []any{},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ok":    true,
			"items": []any{},
			"semantic_hits": []map[string]any{
				{"dataset_id": "p", "document_id": "doc-semantic", "title": "并发", "snippet": "并发更新需要事务保护"},
			},
		})
	}))
	defer server.Close()
	client := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	rows, err := client.searchBoth(context.Background(), []Project{{Dataset: "p"}}, "库存")
	if err != nil || len(rows) != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	if rows[0].SearchMatch != "关键词匹配" || rows[0].ID != "doc-literal" || rows[1].SearchMatch != "语义相关" || rows[1].SourceDocument != "doc-semantic" {
		t.Fatal(rows)
	}
}

func TestSearchHitExcerptIncludesMatchingText(t *testing.T) {
	i := Item{Title: "A document", SearchMatch: "关键词匹配", Preview: strings.Repeat("before ", 100) + "库存扣减" + strings.Repeat(" after", 100)}
	title, excerpt := searchHitText(i, "库存")
	if title != "A document" || !strings.Contains(excerpt, "库存扣减") || len([]rune(excerpt)) > 200 {
		t.Fatal(title, excerpt)
	}
}

func searchSourceFixture() (*App, *pane) {
	a := projectUIFixture()
	a.kind = "知识"
	a.readingIdentity, _ = readingIdentity(a.Client)
	s := a.state()
	knowledge := *s.Selected
	a.searchUI.Query, a.searchUI.Type = "development", "知识"
	a.searchUI.Rows, a.searchUI.Loaded = []Item{knowledge}, true
	a.searchUI.Scroll.Y = 123
	a.searchUI.Submitted = a.searchSignature()
	a.openSearchResult(knowledge)
	origin := a.state()
	session := Session{ID: "s", Dataset: "ds", User: "owner"}
	a.openSourceRecord(origin, knowledge, Item{ID: session.ID, Dataset: session.Dataset, Kind: "会话", Session: &session}, &SessionHistoryPage{})
	return a, origin
}

func TestSourceRecordReturnRestoresSearchControlsAndQuery(t *testing.T) {
	a, origin := searchSourceFixture()
	a.returnFromSource(a.state())
	a.closeKnowledgeDetail(a.state())
	tt := ui.NewTester(func(c *ui.Context) { a.projectHeader(c) }, 1200, 820)
	if a.state() != origin || !tt.HasText("返回搜索") {
		t.Fatal("source return removed the search return control")
	}
	clickProjectUI(t, tt, "返回搜索")
	if !a.searchUI.Open || a.searchUI.Query != "development" || a.searchUI.Type != "知识" || a.searchUI.Scroll.Y != 123 || len(a.searchUI.Rows) != 1 {
		t.Fatal("return lost the same search query, filter, position or results")
	}
}

func TestSourceSearchContextDoesNotSurviveIdentityChangeOrOrdinaryNavigation(t *testing.T) {
	a, _ := searchSourceFixture()
	location := a.state().SourceReturn
	a.Client.Config.ServiceURL = "http://127.0.0.1:1"
	a.restoreReadingLocation(location)
	if a.searchOrigin != nil || a.searchPane != nil || a.searchAnchor != nil {
		t.Fatal("source return restored a search from the previous identity")
	}
	a, _ = searchSourceFixture()
	a.returnFromSource(a.state())
	a.navigate("知识", 1)
	if a.searchOrigin != nil || a.searchPane != nil || a.searchAnchor != nil {
		t.Fatal("ordinary navigation retained the previous search context")
	}
}
