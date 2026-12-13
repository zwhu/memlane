package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type searchTestFence struct {
	epoch, authEpoch uint64
	identity         string
}

func (f *searchTestFence) Epoch() uint64           { return f.epoch }
func (f *searchTestFence) AuthEpoch() uint64       { return f.authEpoch }
func (f *searchTestFence) ReadingIdentity() string { return f.identity }
func (f *searchTestFence) InvalidateReading()      { f.authEpoch++ }

type searchTestRouter struct{ target shell.ItemTarget }

func (*searchTestRouter) NavigateOverview()                        {}
func (*searchTestRouter) NavigateProject(string)                   {}
func (*searchTestRouter) NavigateCommon()                          {}
func (*searchTestRouter) NavigateProfiles()                        {}
func (*searchTestRouter) NavigateSettings(string)                  {}
func (r *searchTestRouter) OpenItem(target shell.ItemTarget) error { r.target = target; return nil }

type searchTestTheme struct{ dark bool }

func (t searchTestTheme) Tokens() *kitui.Tokens { return kitui.TokensFor(t.dark) }
func (searchTestTheme) ReduceMotion() bool      { return true }

type searchTransport func(*http.Request) (*http.Response, error)

func (f searchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func searchAPI(t *testing.T, handler http.Handler) *api.Client {
	t.Helper()
	cfg := api.Config{BaseURL: "http://127.0.0.1"}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		_ = listener.Close()
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		cfg.BaseURL, cfg.HTTPClient = server.URL, server.Client()
	} else {
		t.Logf("loopback listener unavailable, using recorder transport: %v", err)
		cfg.HTTPClient = &http.Client{Transport: searchTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			return w.Result(), nil
		})}
	}
	client, err := api.NewClient(cfg)
	require(t, err == nil, err)
	return client
}

func awaitSearch[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("search callback stalled")
		var zero T
		return zero
	}
}

func searchProjects(scope string) []shell.ProjectRef {
	p := shell.ProjectRef{ID: "p", Name: "Memlane", DatasetID: "ds"}
	switch scope {
	case "p":
		return []shell.ProjectRef{p}
	case "":
		return []shell.ProjectRef{p, {ID: "other", DatasetID: "other-ds"}}
	default:
		return nil
	}
}

func TestSearchExplicitEnterRecentAndContext(t *testing.T) {
	var searches atomic.Int32
	requests := make(chan api.SearchRequest, 8)
	client := searchAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search/recent":
			fmt.Fprint(w, `{"recent_items":[{"dataset_id":"ds","doc_id":"recent","kind":"knowledge","title":"Recent"}]}`)
		case "/api/search":
			searches.Add(1)
			var input api.SearchRequest
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if r.Method != http.MethodPost || input.Query != "wal" || !input.Semantic || input.Filter != "all" {
				t.Errorf("wrong search request %+v", input)
			}
			requests <- input
			fmt.Fprint(w, `{"ok":true,"items":[{"dataset_id":"ds","doc_id":"doc","kind":"knowledge","title":"WAL notes"},{"dataset_id":"ds","session_id":"s","user_id":"u","kind":"session","title":"Session"},{"dataset_id":"denied","doc_id":"secret","kind":"knowledge"}],"semantic_hits":[{"dataset_id":"ds","document_id":"doc2","title":"Related","snippet":"Another result"}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	updates := make(chan func(), 8)
	router, fence := &searchTestRouter{}, &searchTestFence{identity: "test-reader"}
	p := searchProjects("p")[0]
	restoreCount := 0
	c := newSearchPageController(searchPageDeps{Client: client, Shell: shell.Context{Dispatcher: shell.DispatchFunc(func(fn func()) { updates <- fn }), Router: router,
		Fence: fence}, Catalog: searchProjects, OnRestoreOrigin: func() { restoreCount++ }})
	c.Open(false, "project", p, true)
	awaitSearch(t, updates)()
	require(t, !(c.State.Scope != "p" || len(c.VisibleRows()) != 1 || c.VisibleRows()[0].ID != "recent"), "fresh project search did not show scoped recent results")
	c.State.Query = "wal"
	c.CancelChanged()
	require(t, !(len(c.VisibleRows()) != 0 || c.State.Loading || searches.Load() != 0), "query editing fetched or exposed old rows")
	c.ToggleCurrentProject(p.ID)
	require(t, !(c.State.Scope != "" || searches.Load() != 0), "scope change submitted uncommitted query")
	c.ToggleCurrentProject(p.ID)
	c.SubmitOrOpen()
	awaitSearch(t, updates)()
	input := awaitSearch(t, requests)
	requiref(t, !(input.ProjectID != "p" || input.DatasetID != "ds" || len(c.VisibleRows()) != 3), "search scope or result mapping changed: %+v %+v", input, c.VisibleRows())
	c.SetType("原始记录")
	visible := c.VisibleRows()
	requiref(t, !(len(visible) != 1 || visible[0].ID != "s" || visible[0].Session == nil || visible[0].Session.User != "u"), "type filter or session identity lost: %+v", visible)
	c.State.KeyboardSelection, c.State.Scroll.Y = true, 48
	c.SubmitOrOpen()
	requiref(t, !(router.target.ItemID != "s" || c.State.Open || searches.Load() != 1), "Enter did not open the selected row: %+v", router.target)
	c.ReturnToSearch()
	if restoreCount != 1 || !c.State.Open || c.State.Scroll.Y != 48 || c.State.Query != "wal" ||
		c.State.Scope != p.ID || c.State.Type != "原始记录" || !c.State.KeyboardSelection || len(c.VisibleRows()) != 1 {
		t.Fatalf("search context changed: %+v", c.State)
	}
}

func TestInFlightSearchIsCanceledWhenQueryChanges(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	updates := make(chan func(), 4)
	c := newSearchPageController(searchPageDeps{Catalog: searchProjects, Shell: shell.Context{Dispatcher: shell.DispatchFunc(func(fn func()) { updates <- fn })}})
	c.Fetch = func(string) searchFetcher {
		return func(ctx context.Context, query string, publish func(searchPublication)) {
			close(started)
			<-ctx.Done()
			close(canceled)
			publish(searchPublication{Rows: []Item{{ID: query}}, Done: true, Loaded: true})
		}
	}
	c.State.Query = "old"
	c.Submit()
	awaitSearch(t, started)
	c.State.Query = "new"
	c.CancelChanged()
	awaitSearch(t, canceled)
	awaitSearch(t, updates)()
	require(t, !(c.State.Loading || c.State.Submitted != "" || len(c.State.Rows) != 0), "canceled results crossed request fence")
}

func TestSearchReadingFenceAndAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		change func(*searchTestFence)
	}{
		{"auth epoch", 200, func(f *searchTestFence) { f.authEpoch++ }},
		{"reading identity", 200, func(f *searchTestFence) { f.identity = "new-reader" }},
		{"unauthorized", 401, nil},
		{"forbidden", 403, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := searchAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					fmt.Fprint(w, `{"ok":true,"items":[{"dataset_id":"ds","doc_id":"stale","kind":"knowledge"}]}`)
					return
				}
				fmt.Fprint(w, `{"error":"reading_denied","message":"denied"}`)
			}))
			updates := make(chan func(), 2)
			f := &searchTestFence{identity: "reader"}
			c := newSearchPageController(searchPageDeps{Client: client, Catalog: searchProjects, Shell: shell.Context{Fence: f, Dispatcher: shell.DispatchFunc(func(fn func()) { updates <- fn })}})
			c.State.Open, c.State.Query = true, "wal"
			c.Submit()
			finish := awaitSearch(t, updates)
			if tc.change != nil {
				tc.change(f)
			}
			finish()
			require(t, !(len(c.State.Rows) != 0 || c.State.Loading), "stale or denied search exposed its rows")
			require(t, !(tc.change == nil && (c.State.Open || f.authEpoch != 1)), "authorization rejection did not invalidate reading")
		})
	}
}

func TestSearchText(t *testing.T) {
	wrapped := "Lesson-Type: fix\nState-Key: test\n# Session learning (session uuid)\nSession ID: 32\nWAL fix"
	if got := stripSearchWrapperPrefixes(wrapped); got != "WAL fix" {
		t.Fatal(got)
	}
	require(t, !(!looksLikeBareUUID("b416c2c6-7d13-4ef0-87c4-3b2662aa0a01") || looksLikeBareUUID("readable document")), "UUID recognition changed")
	require(t, !(!KeywordMatch("WAL", "日志", "wal 日志") || KeywordMatch("WAL", "日志", "wal missing") || KeywordMatch("WAL", "", "")), "keyword matching changed")
	preview := strings.Repeat("界", 90) + " WAL " + strings.Repeat("体", 150)
	if excerpt := HitExcerpt(preview, "wal"); !strings.HasPrefix(excerpt, "…") || !strings.HasSuffix(excerpt, "…") || !strings.Contains(excerpt, "WAL") {
		t.Fatal(excerpt)
	}
	for _, row := range []struct{ text, term, want string }{{"No WAL yet", "wal", "WAL"}, {"Use K now", "k", "K"}, {"κόσμος", "Σ", "σς"}, {"搜索 搜索词", "搜索词", "搜索词"}} {
		spans := HighlightSpans(ui.Span{Text: row.text}, []string{row.term}, ui.Hex("#ffeebb"))
		var found, joined string
		for _, span := range spans {
			joined += span.Text
			if span.Radius > 0 {
				found += span.Text
			}
		}
		requiref(t, !(joined != row.text || found != row.want), "highlighting %q produced %q / %q", row.text, joined, found)
	}
}

func TestSearchPaletteLightDarkAndControls(t *testing.T) {
	for _, dark := range []bool{false, true} {
		p := searchProjects("p")[0]
		c := newSearchPageController(searchPageDeps{Shell: shell.Context{Theme: searchTestTheme{dark}}, TargetProject: func() (shell.ProjectRef, bool) { return p, true }, Catalog: searchProjects})
		c.State.Open = true
		c.State.Focus = true
		tt := ui.NewTester(c.RenderDialog, 1200, 820)
		if box, ok := tt.Find("搜索记忆与原始记录弹框"); !ok || box.W != 640 {
			t.Fatalf("dark=%v palette geometry: %+v", dark, box)
		}
		for _, label := range []string{"全部", "记忆", "原始记录", "仅当前项目", "Esc"} {
			if !tt.HasText(label) {
				if _, ok := tt.Find(label); !ok {
					t.Errorf("dark=%v missing %q", dark, label)
				}
			}
		}
		if err := tt.Click("仅当前项目"); err != nil || c.State.Scope != p.ID {
			t.Fatalf("scope chip failed: %q %v", c.State.Scope, err)
		}
		if err := tt.Click("记忆"); err != nil || c.State.Type != "知识" {
			t.Fatalf("segmented filter failed: %q %v", c.State.Type, err)
		}
	}
}

func TestMapCatalogItemKindNormalizationAndMachineNameFiltering(t *testing.T) {
	allowed := map[string]bool{"ds": true}
	resp := api.SearchResponse{
		Items: []api.SearchItem{
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-upper", Kind: "  Knowledge ", Title: "Upper knowledge"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-common", Kind: "common", Title: "Common note"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-direct", Kind: "direct_memory", Title: "Direct save"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-uctx", Kind: "USER_CONTEXT", Title: "User context"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-mem", Kind: "memory", Title: "Memory note"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-cat", Kind: "", CommonCategory: "约定", Title: "Common by category"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "d-raw", Kind: "raw_doc", Title: "", DocName: "README.md"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "d-rawdoc", Kind: " RAW_DOCUMENT ", Title: "", DocName: "text_0123456789abcdef0123456789abcdef.md"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-machine-title", Kind: "knowledge", Title: "text_0123456789abcdef0123456789abcdef", DocName: "text_0123456789abcdef0123456789abcdef"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "k-machine-fallback", Kind: "direct_memory", Title: "user_context-0123456789abcdef0123456789abcdef.txt", DocLabel: "Readable label", DocName: "user_context-0123456789abcdef0123456789abcdef.txt"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", SessionID: "sess-1", Kind: " RAW_SESSION ", Title: "b416c2c6-7d13-4ef0-87c4-3b2662aa0a01"}},
		},
		SemanticHits: []api.SearchHit{
			{DatasetID: "ds", DocumentID: "sem-1", Title: "text_0123456789abcdef0123456789abcdef", Snippet: "WAL checkpoint tuning"},
		},
	}

	got := MapSearchResponse(resp, "WAL", allowed)
	byID := make(map[string]Item, len(got))
	for _, item := range got {
		byID[item.ID] = item
	}

	for _, id := range []string{"k-upper", "k-common", "k-direct", "k-uctx", "k-mem", "k-cat", "k-machine-title", "k-machine-fallback"} {
		item, ok := byID[id]
		requiref(t, !(!ok || item.Kind != "知识" || !isKnowledge(item)), "item %s did not normalize to 知识: %+v", id, item)
	}
	requiref(t, !(byID["d-raw"].Kind != "文档" || byID["d-raw"].Title != "README.md"), "raw_doc mapping failed: %+v", byID["d-raw"])
	requiref(t, !(byID["d-rawdoc"].Kind != "文档" || byID["d-rawdoc"].Title != ""), "raw_document leaked machine name or wrong kind: %+v", byID["d-rawdoc"])
	requiref(t, byID["k-machine-title"].Title == "", "machine title leaked into Item: %+v", byID["k-machine-title"])
	if title, _ := resultText(byID["k-machine-title"], ""); title != "记忆" {
		t.Fatalf("palette fallback leaked machine name: %q", title)
	}
	requiref(t, byID["k-machine-fallback"].Title == "Readable label", "readable DocLabel fallback lost: %+v", byID["k-machine-fallback"])
	requiref(t, !(byID["sess-1"].Kind != "会话" || byID["sess-1"].Session == nil || byID["sess-1"].Title != ""), "raw_session normalization failed: %+v", byID["sess-1"])
	requiref(t, byID["sem-1"].Title == "", "semantic hit leaked machine name: %+v", byID["sem-1"])
	if title, _ := resultText(byID["sem-1"], "WAL"); title != "WAL checkpoint tuning" {
		t.Fatalf("semantic hit fallback did not use snippet: %q", title)
	}
}

func TestFormatSearchErrorHumanizedMessages(t *testing.T) {
	cases := []struct {
		name  string
		query string
		err   error
		want  string
	}{
		{
			name:  "api gateway timeout",
			query: "gemma-2",
			err:   &api.APIError{Status: http.StatusGatewayTimeout, Code: "engine_timeout", Message: "engine request timed out", Endpoint: "/api/search"},
			want:  "搜索超时，本地记忆服务响应较慢，请稍后重试",
		},
		{
			name:  "recent api gateway timeout",
			query: "",
			err:   &api.APIError{Status: http.StatusGatewayTimeout, Code: "engine_timeout", Message: "engine request timed out", Endpoint: "/api/search/recent"},
			want:  "最近内容读取超时，本地记忆服务响应较慢，请稍后重试",
		},
		{
			name:  "client timeout wrapped in url.Error hides loopback URL",
			query: "gemma-2",
			err:   &url.Error{Op: "Post", URL: "http://127.0.0.1:61997/api/search", Err: context.DeadlineExceeded},
			want:  "搜索超时，本地记忆服务响应较慢，请稍后重试",
		},
		{
			name:  "engine unavailable",
			query: "gemma-2",
			err:   &api.APIError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: "engine unavailable", Endpoint: "/api/search"},
			want:  "记忆引擎暂不可用，请稍后重试",
		},
		{
			name:  "connection refused hides raw dial error",
			query: "gemma-2",
			err:   &url.Error{Op: "Post", URL: "http://127.0.0.1:61997/api/search", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
			want:  "无法连接本地记忆服务，请检查服务状态后重试",
		},
		{
			name:  "unknown transport url.Error never leaks loopback URL",
			query: "gemma-2",
			err:   &url.Error{Op: "Post", URL: "http://127.0.0.1:61997/api/search", Err: errors.New("unexpected EOF")},
			want:  "搜索失败，连接本地服务异常，请重试",
		},
		{
			name:  "mapped control error",
			query: "gemma-2",
			err:   &api.APIError{Status: http.StatusServiceUnavailable, Code: "catalog_index_rebuilding", Message: "rebuilding", Endpoint: "/api/search"},
			want:  "搜索失败：索引正在构建中，请稍候刷新",
		},
		{
			name:  "invalid query bad request",
			query: strings.Repeat("x", 300),
			err:   &api.APIError{Status: http.StatusBadRequest, Code: "invalid_argument", Message: "invalid argument", Endpoint: "/api/search"},
			want:  "搜索条件无效，请缩短关键词后重试",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatSearchError(tc.query, tc.err)
			if got != tc.want {
				t.Fatalf("formatSearchError(%q, %v) = %q, want %q", tc.query, tc.err, got, tc.want)
			}
			if strings.Contains(got, "127.0.0.1") || strings.Contains(got, "Client.Timeout") || strings.Contains(got, "http://") {
				t.Fatalf("formatSearchError leaked raw transport details: %q", got)
			}
		})
	}

	// End-to-end APIFetcher verification against a 504 engine_timeout response.
	client := searchAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		fmt.Fprint(w, `{"error":"engine_timeout","message":"engine request timed out"}`)
	}))
	c := newSearchPageController(searchPageDeps{Client: client, Catalog: searchProjects})
	var pub searchPublication
	c.APIFetcher("p")(context.Background(), "gemma-2", func(p searchPublication) { pub = p })
	if pub.Loaded || pub.Message != "搜索超时，本地记忆服务响应较慢，请稍后重试" {
		t.Fatalf("APIFetcher 504 publication = %+v", pub)
	}
}

func TestSearchCJKSegmentationHighlightAndExcerpt(t *testing.T) {
	// Unspaced Chinese query matches segmented body text & centers excerpt.
	if !KeywordMatch("检索架构", "基于 FTS5 的全文检索与实现方案", "全文检索实现") {
		t.Fatal("KeywordMatch failed for unspaced Chinese query 全文检索实现")
	}
	if !KeywordMatch("检索架构", "基于 FTS5 的全文检索与实现方案", "FTS5全文检索") {
		t.Fatal("KeywordMatch failed for mixed ASCII+CJK query FTS5全文检索")
	}
	preview := strings.Repeat("前导背景说明文字", 15) + "核心基于 FTS5 的全文检索与实现方案" + strings.Repeat("后续补充说明内容", 25)
	excerpt := HitExcerpt(preview, "全文检索实现")
	if !strings.HasPrefix(excerpt, "…") || !strings.HasSuffix(excerpt, "…") || !strings.Contains(excerpt, "全文检索") {
		t.Fatalf("HitExcerpt did not center around CJK hit: %q", excerpt)
	}
	terms := queryTerms("全文检索实现")
	spans := HighlightSpans(ui.Span{Text: "基于 FTS5 的全文检索与实现"}, terms, ui.Hex("#ffeebb"))
	var highlighted, joined string
	for _, sp := range spans {
		joined += sp.Text
		if sp.Radius > 0 {
			highlighted += sp.Text
		}
	}
	if joined != "基于 FTS5 的全文检索与实现" || !strings.Contains(highlighted, "全文") || !strings.Contains(highlighted, "实现") {
		t.Fatalf("HighlightSpans CJK = joined:%q highlighted:%q (terms=%v)", joined, highlighted, terms)
	}

	// Punctuated Chinese queries must never emit raw punctuation into queryTerms or break KeywordMatch.
	for _, tc := range []struct {
		query string
		body  string
	}{
		{"如何防抖？", "输入框使用 150ms 防抖避免重复请求"},
		{"全文检索，实现", "基于 FTS5 的全文检索与实现方案"},
		{"“默认不快查”", "普通 Hook 链路默认不快查，仅首轮触发"},
	} {
		gotTerms := queryTerms(tc.query)
		for _, term := range gotTerms {
			if term == "," || term == "?" || term == "，" || term == "？" || term == "“" || term == "”" {
				t.Fatalf("queryTerms(%q) leaked punctuation %q: %v", tc.query, term, gotTerms)
			}
		}
		if !KeywordMatch("", tc.body, tc.query) {
			t.Fatalf("KeywordMatch failed for punctuated query %q (terms=%v) against %q", tc.query, gotTerms, tc.body)
		}
	}
}

func TestMapSearchResponseRanksBM25AboveUnscoredCatalog(t *testing.T) {
	allowed := map[string]bool{"ds": true}
	resp := api.SearchResponse{
		Items: []api.SearchItem{
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "cat-only", DocumentID: "cat-only", Kind: "knowledge", Title: "最新但无 BM25 分数"}},
			{CatalogItem: api.CatalogItem{DatasetID: "ds", DocID: "both-doc", DocumentID: "both-doc", Kind: "knowledge", Title: "合并条目"}},
		},
		SemanticHits: []api.SearchHit{
			{DatasetID: "ds", DocumentID: "fts-top", Title: "高分 FTS 命中", Snippet: "精确命中正文", Score: 18.5},
			{DatasetID: "ds", DocumentID: "both-doc", Title: "合并条目", Snippet: "带正文摘要的高分命中", Score: 12.0},
		},
	}
	got := MapSearchResponse(resp, "精确命中", allowed)
	if len(got) != 3 {
		t.Fatalf("MapSearchResponse len = %d, want 3: %+v", len(got), got)
	}
	if got[0].ID != "fts-top" || got[1].ID != "both-doc" || got[2].ID != "cat-only" {
		t.Fatalf("unexpected ranking order: got [%s, %s, %s], want [fts-top, both-doc, cat-only]", got[0].ID, got[1].ID, got[2].ID)
	}
	if got[1].Preview != "带正文摘要的高分命中" {
		t.Fatalf("merged catalog+FTS item lost snippet: %+v", got[1])
	}
}
