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
	appsearch "github.com/zwhu/memlane/app/search"
	"github.com/zwhu/memlane/app/shell"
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
	require(t, !(a.searchUI.Open), "switching result type disabled an already returned result")
	require(t, !(a.page != "知识" || a.project != 0 || a.kind != "知识" || !tt.HasText("项目内容工具栏") || !tt.HasText("A knowledge result")), "result did not open the corresponding knowledge reader", a.page, a.kind)
}

func TestSearchSessionHeaderIsNotTheHitTitle(t *testing.T) {
	i := Item{Title: "Session ID: codex_123", Preview: "Session ID: codex_123\n\nThe actual matching content.", Body: "original bytes"}
	title, preview := searchRowText(i)
	require(t, !(title != "The actual matching content." || strings.Contains(preview, "Session ID:") || i.Body != "original bytes"), title, preview)
}

func TestSearchRecentDefaultsAndTypeSwitchUseOneCompletedCatalog(t *testing.T) {
	var searches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search" {
			if r.Method == http.MethodGet {
				writeJSON(w, api.SearchResponse{})
				return
			}
			searches.Add(1)
			writeJSON(w, map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
			return
		}
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/knowledge":
			writeJSON(w, api.KnowledgePage{})
		case "/api/search/recent":
			check(t, r.URL.Query().Get("limit") == "20", "recent search must request a bounded list")
			var resp api.RecentSearchResponse
			for n := 7; n >= 5; n-- {
				resp.RecentItems = append(resp.RecentItems, api.CatalogItem{DocID: fmt.Sprintf("k%d", n), DatasetID: "ds", Kind: "knowledge", Title: fmt.Sprintf("Recent knowledge %d", n)})
			}
			for n := 7; n >= 5; n-- {
				resp.RecentItems = append(resp.RecentItems, api.CatalogItem{SessionID: fmt.Sprintf("r%d", n), DatasetID: "ds", Kind: "session", Title: fmt.Sprintf("Recent record %d", n)})
			}
			resp.RecentItems = append(resp.RecentItems, api.CatalogItem{DocID: "foreign", DatasetID: "unrelated", Kind: "knowledge"})
			writeJSON(w, resp)
		case "/api/projects/p/session-drift", "/api/knowledge/recalls":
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
	require(t, !(searches.Load() != 0 || len(a.searchUI.Rows) != 6), "recent defaults issued search or wrong bound", searches.Load(), len(a.searchUI.Rows))
	require(t, !(a.searchUI.Rows[0].ID != "k7" || a.searchUI.Rows[3].ID != "r7"), "recent category order not chronological", a.searchUI.Rows)
	for _, kind := range []string{"知识", "原始记录", "全部"} {
		a.searchUI.Type = kind
		rows := a.visibleSearchRows()
		want := 3
		if kind == "全部" {
			want = 6
		}
		require(t, !(len(rows) != want || a.searchUI.Submitted != a.searchSignature() || searches.Load() != 0), "local category changed remote catalog")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	fixtureImage(t, tt, "search-recent-defaults")
	a.searchUI.Focus = true
	tt.Frame()
	tt.Type("new")
	tt.Advance(time.Second)
	require(t, !(searches.Load() != 0 || a.searchUI.Loading), "typing submitted a search")
	if rows, err := a.Client.manualSearchHistory(); err != nil || len(rows) != 0 {
		t.Fatal("typing recorded an unsubmitted query", rows, err)
	}
	tt.Key(0, ui.KeyEnter)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	require(t, searches.Load() == 1, "Enter did not submit search once")
	if rows, err := a.Client.manualSearchHistory(); err != nil || len(rows) != 1 || rows[0].Query != "new" {
		t.Fatal("Enter did not record the submitted query", rows, err)
	}
}

func TestFirstMemoryOpensDocumentAndArchivedSourceAndReturnsToOverview(t *testing.T) {
	const ds = "59a8ff7c-a253-4db5-8c6d-c3580af83592"
	const catalog = "urn:uuid:" + ds
	doc := Document{ID: "lesson", Dataset: catalog, Name: "项目约定", Created: "2026-12-01T00:00:00Z"}
	body := "项目统一使用带锁安装。"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/knowledge":
			writeJSON(w, api.KnowledgePage{ProjectID: "p", DatasetID: catalog, CatalogVersion: "v1", TotalFiltered: 1, Items: []api.CatalogItem{{DocID: doc.ID, DatasetID: catalog, Title: doc.Name}}})
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/knowledge/" + catalog + "/lesson":
			writeJSON(w, api.DocumentDetail{CatalogItem: api.CatalogItem{DocID: doc.ID, DocumentID: doc.ID, DatasetID: catalog, Kind: "knowledge", Title: doc.Name}, Content: body})
		case "/api/knowledge/" + catalog + "/lesson/body":
			writeJSON(w, api.DocumentBody{DocumentID: doc.ID, DatasetID: catalog, Content: body})
		case "/api/raw-records":
			writeJSON(w, api.RawRecordsPage{Items: []api.RawItem{{ProjectID: "p", DatasetID: catalog, Kind: "session", SessionID: "session", UserID: "owner", AgentID: "pi", ArchiveBacked: true}}})
		case "/api/raw-records/session-history":
			q := r.URL.Query()
			checkf(t, !(q.Get("session_id") != "session" || q.Get("user_id") != "owner" || q.Get("agent_id") != "pi" || !api.SameDataset(q.Get("dataset_id"), catalog)), "source identity %v", q)
			writeJSON(w, SessionHistoryPage{Paging: true, Limit: 20, SessionDetail: SessionDetail{Session: Session{ID: "session", Dataset: ds, User: "owner", Agent: "pi", ArchiveBacked: true}, Count: 1, QAs: []QA{{Question: "项目怎么安装依赖？", Answer: body}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := projectUIFixture()
	a.Config.ServiceURL = server.URL
	a.Config.ProjectControl = readingControlConfig(t, server.URL)
	a.Config.Projects[0].Dataset = "{" + strings.ToUpper(ds) + "}"
	a.Client.Config = a.Config
	a.readingIdentity, _ = readingIdentity(a.Client)
	a.page = "总览"
	updates := make(chan func(), 128)
	a.Update = func(fn func()) { updates <- fn }
	for _, source := range []bool{false, true} {
		target := shell.ItemTarget{ProjectID: a.Config.Projects[0].ID, DatasetID: catalog, ItemID: "lesson", Kind: "知识", SourceDocument: "lesson", FromOverview: true}
		if source {
			target.ItemID, target.Kind, target.SourceDocument = "session", "会话", ""
			target.ArchiveSession, target.AgentID, target.UserID = true, "pi", "owner"
		}
		requireNoErr(t, (appShellAdapter{a}).OpenItem(target))
		s := a.state()
		drainReading(t, updates, func() bool {
			if source {
				return s.SourcePage != nil && len(s.SourcePage.QAs) == 1 && s.SourcePage.QAs[0].Answer == body
			}
			return s.Selected != nil && s.Selected.Document != nil && s.Selected.Body == body
		})
		tt := ui.NewTester(a.projectHeader, 1200, 820)
		clickProjectUI(t, tt, "返回总览")
		require(t, !(a.searchUI.Open || a.page != "总览"), "guide return opened wrong page", a.page)
	}
}

func TestSearchSourceDocumentUsesNormalThreePaneReader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc := Document{ID: "document", Dataset: "ds", Name: "Official source.md", Created: "2026-11-12T10:00:00Z"}
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/knowledge/ds/document/body":
			writeJSON(w, api.DocumentBody{DocumentID: doc.ID, DatasetID: doc.Dataset, Content: "Full official document body."})
		case "/api/knowledge/ds/document":
			writeJSON(w, api.DocumentDetail{CatalogItem: api.CatalogItem{DocID: doc.ID, DocumentID: doc.ID, DatasetID: doc.Dataset, Kind: "document", DocName: doc.Name, CreatedAt: doc.Created}})
		case "/api/raw-records":
			json.NewEncoder(w).Encode(api.RawRecordsPage{
				Items: []api.RawItem{{Kind: "document", DocID: doc.ID, DatasetID: doc.Dataset, DocName: doc.Name, CreatedAt: doc.Created}},
			})
		case "/api/knowledge":
			writeJSON(w, api.KnowledgePage{})
		case "/api/search/recent":
			writeJSON(w, api.RecentSearchResponse{RecentItems: []api.CatalogItem{{DocID: "k", DatasetID: "ds", Kind: "knowledge", Title: "Readable title"}}})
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
	require(t, !(a.page != "知识" || a.kind != "原始记录" || a.state().Selected.Body != "Full official document body." || !containsReadingItem(a.state().Items, a.state().Selected.Key())), "source resolution lost real reader or selection")
	a.returnToSearch()
	require(t, !(!a.searchUI.Open || a.searchUI.Query != "official" || a.searchUI.Type != "原始记录"), "return lost search state")
	a.closeUnifiedSearch()
	a.searchUI.Query = ""
	// Recent catalog is metadata-only when readable titles already exist.
	a.OpenSearch()
	drainReading(t, updates, func() bool { return !a.searchUI.Loading })
	rows := a.searchUI.Rows
	requiref(t, !(len(rows) != 1 || rows[0].Title != "Readable title" || rows[0].BodyLoaded), "recent catalog should remain metadata-only: rows=%+v err=%q loaded=%v open=%v scope=%q submitted=%q", rows, a.searchUI.Error, a.searchUI.Loaded, a.searchUI.Open, a.searchUI.Scope, a.searchUI.Submitted)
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
	require(t, !(a.searchUI.KeyboardSelection || tt.HasText("The complete conversation preview")), "recent content should be compact and unselected at rest")
	r, ok := tt.Find("Recent conversation")
	require(t, ok, "missing result")
	tt.Move(r.X+r.W/2, r.Y+r.H/2)
	tt.Advance(700 * time.Millisecond)
	require(t, tt.HasText("Recent conversation\n\nThe complete conversation preview"), "official hover tooltip did not show the content", tt.Texts())
	fixtureImage(t, tt, "search-hover-preview")
}

func TestSearchPaletteV4ProjectScopeChipAndPersistence(t *testing.T) {
	a := projectUIFixture()
	// Opening from a project page with empty query defaults "仅当前项目" to active.
	a.page = "知识"
	a.project = 0
	a.OpenSearch()
	requiref(t, a.searchUI.Scope == a.Config.Projects[0].ID, "expected project scope %q when opened from project page, got %q", a.Config.Projects[0].ID, a.searchUI.Scope)
	a.searchUI.Query = "sandbox"
	a.searchUI.Rows = []Item{
		{ID: "k1", Dataset: "ds", Kind: "知识片段", Title: "Sandbox listener rule", Body: "Sandbox listener requires explicit opt-in.", Preview: "Sandbox listener requires explicit opt-in.", BodyLoaded: true, SearchMatch: "关键词匹配", Date: "2026-11-20"},
		{ID: "123e4567-e89b-12d3-a456-426614174000", Dataset: "ds", Kind: "会话", Title: "123e4567-e89b-12d3-a456-426614174000", Session: &Session{ID: "codex_123e4567-e89b-12d3-a456-426614174000", Dataset: "ds"}, Preview: "Sandbox session discussion", BodyLoaded: true, SearchMatch: "语义相关", Date: "2026-11-19"},
	}
	a.searchUI.Loaded = true
	a.searchUI.Loading = false
	a.searchUI.Submitted = a.searchSignature()

	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(!tt.HasText("仅当前项目") || !tt.HasText("共 2 项")), "V4 palette controls missing: %v", tt.Texts())
	// Verify ~120px top offset regardless of window height.
	if panel, ok := tt.Find("搜索记忆与原始记录弹框"); !ok || panel.Y < 110 || panel.Y > 130 {
		t.Fatalf("expected ⌘K panel positioned ~120px from top, got ok=%v rect=%+v", ok, panel)
	}
	// Raw UUID must not leak as the row title.
	require(t, !(tt.HasText("123e4567-e89b-12d3-a456-426614174000")), "bare UUID leaked in search palette row")

	// Clicking v4Segmented keeps ↑↓ working via overlay shortcuts, and ⌘↵ no longer navigates to 检索结果.
	clickProjectUI(t, tt, "搜索内容类型")
	tt.Key(0, ui.KeyDown)
	requiref(t, !(!a.searchUI.KeyboardSelection || a.searchUI.Selection != 0), "↑↓ keyboard selection broke after clicking segmented filter: kb=%v sel=%d", a.searchUI.KeyboardSelection, a.searchUI.Selection)
	tt.Key(ui.Cmd, ui.KeyEnter)
	requiref(t, !(a.page == "检索结果" || !a.searchUI.Open), "⌘↵ should not open removed 检索结果 page: page=%q open=%v", a.page, a.searchUI.Open)

	// Closing and reopening ⌘K preserves last non-empty query, scope, type, rows, selection, and scroll.
	a.searchUI.Scroll.Y = 48
	a.closeUnifiedSearch()
	a.navigate("总览", 0)
	a.OpenSearch()
	requiref(t, !(!a.searchUI.Open || a.searchUI.Query != "sandbox" || a.searchUI.Scope != a.Config.Projects[0].ID || a.searchUI.Type != "知识" || !a.searchUI.KeyboardSelection || a.searchUI.Selection != 0 || a.searchUI.Scroll.Y != 48 || len(a.searchUI.Rows) != 2), "reopening ⌘K lost last search context: %+v", a.searchUI)

	// Clearing query resets cached search; subsequent reopen on overview defaults to global scope.
	tt.Frame()
	clickProjectUI(t, tt, "清空关键词")
	requiref(t, a.searchUI.Query == "", "clear button did not empty query: %q", a.searchUI.Query)
	a.closeUnifiedSearch()
	a.OpenSearch()
	requiref(t, a.searchUI.Scope == "", "expected global scope when reopened with empty query on overview, got %q", a.searchUI.Scope)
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
	requiref(t, hasCommon, "searchCatalog(\"\") missing common memory dataset: %+v", catalog)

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
	require(t, tt.HasText("清空"), "distinct clear text button missing when query is non-empty")
	tt.Key(0, ui.KeyDown)
	a.searchSubmitOrOpen()
	requiref(t, !(a.searchUI.Open || a.page != "通用知识" || a.project != 0 || a.state().Selected == nil || a.state().Selected.ID != "cm-1"), "Enter on common memory hit did not open 通用知识 and select item: open=%v page=%q proj=%d sel=%+v", a.searchUI.Open, a.page, a.project, a.state().Selected)
}

func TestSearchPaletteLoadingSkeletonAndReduceMotion(t *testing.T) {
	a := projectUIFixture()
	a.OpenSearch()
	a.searchUI.Loading = true
	a.searchUI.Rows = nil
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, tt.HasText("搜索中…"), "loading state missing skeleton status")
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
	requiref(t, !(title != "Window stays 1200x820 by default." || preview != "" || item.Body != raw), "space-collapsed wrapper leaked or source mutated: title=%q preview=%q body=%q", title, preview, item.Body)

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
	requiref(t, !(secondary != "" || !strings.Contains(primary, "sandbox") || strings.Contains(primary, " — ")), "knowledge hit duplicated title and preview: primary=%q secondary=%q", primary, secondary)
}

func TestSearchPageUsesGoGatewayEndpoints(t *testing.T) {
	a := New(Config{ServiceURL: coldStartTestURL, Projects: []Project{{ID: "p", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, coldStartTestURL)}, nil)
	var searchCalls, recentCalls atomic.Int32
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/knowledge":
			writeJSON(w, api.KnowledgePage{})
		case "/api/search/recent":
			recentCalls.Add(1)
			fmt.Fprint(w, `{"recent_items":[{"doc_id":"recent","dataset_id":"ds","kind":"knowledge"}]}`)
		case "/api/capabilities":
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

func TestDesignV3SearchErrorIsNotEmptyResult(t *testing.T) {
	a := commonUIFixture()
	s := &a.searchUI
	s.Open, s.Loaded = true, false
	s.Query, s.Error = "query", "搜索失败"
	s.Submitted = a.searchSignature()
	tt := ui.NewTester(a.searchDialog, 1200, 820)
	require(t, !(tt.HasText("没有匹配内容") || tt.HasText("没有找到结果")), "search failure rendered as a completed zero result")
}

func TestOverviewSearchHistoryOnlyRecordsEditedDialogInput(t *testing.T) {
	a := overviewFixture(t)
	a.searchUI.Query = "agent search must not appear"
	a.rememberManualSearch()
	rows, err := a.Client.overviewSearchHistory(context.Background())
	requiref(t, !(err != nil || len(rows) != 0), "untyped query recorded: %+v %v", rows, err)
	for _, query := range []string{"first search", "second search", "first search"} {
		a.searchUI.Query, a.searchUI.HistoryDirty = query, true
		a.rememberManualSearch()
	}
	reopened := New(a.Config, nil)
	rows, err = reopened.Client.overviewSearchHistory(context.Background())
	requiref(t, !(err != nil || len(rows) != 2 || rows[0].Title != "first search" || rows[1].Title != "second search" || rows[0].At.IsZero()), "persisted history incorrect: %+v %v", rows, err)
	reopened.searchUI.Query, reopened.searchUI.HistoryDirty = "  ", true
	reopened.rememberManualSearch()
	rows, err = reopened.Client.overviewSearchHistory(context.Background())
	require(t, !(err != nil || len(rows) != 2), "empty query recorded")
	other := reopened.Client
	other.Config.ServiceURL = "http://another-instance"
	rows, err = other.overviewSearchHistory(context.Background())
	require(t, !(err != nil || len(rows) != 0), "history crossed service identities")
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
		require(t, !(!tt.HasText("最近搜索") || !tt.HasText("question one") || !tt.HasText("older fourth question") || !tt.HasText("2026/01/02 03:04")), "history type, questions, or historical date missing")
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
	require(t, ok, "missing activity panel")
	message, ok := tt.Find("暂无搜索历史")
	require(t, ok, "missing empty state")
	requiref(t, !(message.Y < panel.Y || message.Y+message.H > panel.Y+panel.H), "empty message outside panel: message=%+v panel=%+v", message, panel)
	delta := message.Y + message.H/2 - (panel.Y + panel.H/2)
	requiref(t, !(delta < -35 || delta > 35), "empty message not centered in panel: delta=%v", delta)
}

func TestOverviewSearchHistoryDiscardsUnsubmittedTypingOnClose(t *testing.T) {
	a := overviewFixture(t)
	a.searchUI.Open, a.searchUI.Focus, a.searchUI.Loaded = true, true, true
	tt := ui.NewTester(a.searchDialog, 1200, 820)
	tt.Frame()
	tt.Type("manual dialog question")
	requireNoErr(t, tt.Click("关闭搜索"))
	rows, err := a.Client.overviewSearchHistory(context.Background())
	requiref(t, !(err != nil || len(rows) != 0), "unsubmitted dialog input was persisted: %+v %v", rows, err)
}

// TestSearchEmptyScopeStaysLocal verifies GO-P1-10.
func TestSearchEmptyScopeStaysLocal(t *testing.T) {

	var searchCalls atomic.Int32
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{"search_v2"},
			})
		case "/api/knowledge":
			writeJSON(w, api.KnowledgePage{})
		case "/api/search/recent":
			searchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(api.RecentSearchResponse{
				RecentItems: []api.CatalogItem{
					{DocID: "r-1", DatasetID: "ds-1", ProjectID: "p1", Title: "最近记忆 1", Kind: "knowledge"},
				},
			})
		case "/api/search":
			searchCalls.Add(1)
			var req api.SearchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(api.SearchResponse{
				OK:    true,
				Query: req.Query,
				Items: []api.SearchItem{
					{CatalogItem: api.CatalogItem{DocID: "m-1", DatasetID: "ds-1", ProjectID: "p1", Title: "命中记忆 1", Kind: "knowledge"}},
				},
			})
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
	requiref(t, !(len(a.searchUI.Rows) != 0 || searchCalls.Load() != 0), "invalid project scope must return empty without hitting backend: rows=%d calls=%d", len(a.searchUI.Rows), searchCalls.Load())

	// A valid empty query reaches the recent search endpoint.
	a.searchUI.Scope = ""
	a.searchUI.Query = ""
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })

	// A valid keyword query reaches the metadata endpoint.
	a.searchUI.Query = "命中"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	requiref(t, !(len(a.searchUI.Rows) == 0 || searchCalls.Load() != 2), "valid scope did not load search results: rows=%d calls=%d", len(a.searchUI.Rows), searchCalls.Load())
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
	require(t, !(a.state() != origin || !tt.HasText("返回搜索")), "source return removed the search return control")
	clickProjectUI(t, tt, "返回搜索")
	require(t, !(!a.searchUI.Open || a.searchUI.Query != "development" || a.searchUI.Type != "知识" || a.searchUI.Scroll.Y != 123 || len(a.searchUI.Rows) != 1), "return lost the same search query, filter, position or results")
}

func TestSourceSearchContextDoesNotSurviveIdentityChangeOrOrdinaryNavigation(t *testing.T) {
	a, _ := searchSourceFixture()
	location := a.state().SourceReturn
	a.Client.Config.ServiceURL = "http://127.0.0.1:1"
	a.restoreReadingLocation(location)
	require(t, !(a.searchOrigin != nil || a.searchPane != nil || a.searchAnchor != nil), "source return restored a search from the previous identity")
	a, _ = searchSourceFixture()
	a.returnFromSource(a.state())
	a.navigate("知识", 1)
	require(t, !(a.searchOrigin != nil || a.searchPane != nil || a.searchAnchor != nil), "ordinary navigation retained the previous search context")
}

func TestSearchRawQAResultJumpsToRawRecordsSession(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	origin := a.readingLocation()
	i := Item{ID: "rawqa:entry-uuid-1", Dataset: "ds", Kind: appsearch.KindRawQA, SourceDocument: "rawqa:entry-uuid-1",
		Source: "sess-9", SourceAgent: "agy", SourceUser: "u-1", SourceEntryIDs: []string{"entry-uuid-1"}, Title: "安装 cua", Preview: "安装 cua-driver"}
	if err := a.openReadingResult(i, origin); err != nil {
		t.Fatal(err)
	}
	s := a.state()
	require(t, a.page == "知识" && a.kind == "原始记录", "raw QA hit must open 原始记录, not 记忆", a.page, a.kind)
	require(t, s.RawRecall != nil && !s.RawRecall.UnavailableOnly && s.RawRecall.SessionID == "sess-9" &&
		s.RawRecall.EntryIDs["entry-uuid-1"] && len(s.RawRecall.ArchiveIDs) == 0 && s.RawRecall.ArchiveBacked &&
		s.RawRecall.AgentID == "agy" && s.RawRecall.UserID == "u-1",
		"raw QA hit lost its session/entry target or polluted ArchiveIDs", s.RawRecall)
	require(t, qaMatchesRawRecall(s.RawRecall, QA{ID: "msg-1", ArchiveID: "42", EntryID: "entry-uuid-1"}),
		"qaMatchesRawRecall must match archived QA by EntryID when ArchiveID/ID differ")
	require(t, !qaMatchesRawRecall(s.RawRecall, QA{ID: "msg-2", ArchiveID: "43", EntryID: "entry-uuid-2"}),
		"qaMatchesRawRecall matched an unrelated archived QA")
	require(t, s.Selected != nil && s.Selected.ID == "sess-9" && s.Selected.Session != nil, "session was not selected", s.Selected)
	require(t, a.hasSearchOriginFor(s) && a.searchAnchor == nil, "return-to-search origin missing or anchor leaked a fake row")
}

func TestSearchRawQAResultWithoutSessionStillLandsInRawRecords(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	i := Item{ID: "rawqa:e-2", Dataset: "ds", Kind: appsearch.KindRawQA, SourceDocument: "rawqa:e-2", Preview: "no session"}
	require(t, a.openReadingResult(i, a.readingLocation()) == nil, "raw QA without session must not error")
	s := a.state()
	require(t, a.page == "知识" && a.kind == "原始记录" && s.RawRecall != nil && s.RawRecall.UnavailableOnly,
		"missing session should fall back to 原始记录 with the unavailable banner", a.page, a.kind, s.RawRecall)
	err := a.openReadingResult(Item{ID: "rawqa:e-3", Dataset: "gone", Kind: appsearch.KindRawQA}, a.readingLocation())
	require(t, err != nil, "unknown dataset must report an invalid scope")
}

func TestSearchRowTextStripsMarkdownAndNeverCutsWords(t *testing.T) {
	i := Item{Kind: "原始问答", Title: "检索片段", Preview: "### 一、验证结果\n- **驱动版本** 与路径：`cua-driver" + strings.Repeat(" 很长的内容", 40), SearchMatch: "关键词匹配"}
	title, preview := searchItemPrimaryText(i, "cua")
	for _, got := range []string{title, preview} {
		require(t, !strings.ContainsAny(got, "`#") && !strings.Contains(got, "**"), "markdown noise leaked into search row", got)
	}
	require(t, strings.Contains(title+preview, "cua-driver"), title, preview)
	long := Item{Kind: "会话", Title: "", Preview: "Install " + strings.Repeat("characters", 20)}
	title, _ = searchRowText(long)
	require(t, len([]rune(title)) <= 81, "title not truncated", title)
}
