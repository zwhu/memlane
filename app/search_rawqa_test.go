package app

import (
	"context"
	"github.com/zwhu/memlane/app/shell"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/app/api"
)

func TestRawQAHitsLeaveMemoryGroupAndCarrySessionTarget(t *testing.T) {
	allowed := map[string]bool{"ds": true}
	resp := api.SearchResponse{SemanticHits: []api.SearchHit{
		{DatasetID: "ds", DocumentID: "rawqa:e-1", Title: "### 安装 cua", Snippet: "**安装** cua-driver",
			SessionID: "sess-9", AgentID: "agy", SourceEntryIDs: []string{"e-1"}, NativeKind: "qa", SourceType: "raw_qa"},
		{DatasetID: "ds", DocumentID: "rawqa:e-2", Snippet: "legacy hit", Metadata: map[string]any{"native_kind": "qa", "session_id": "sess-2", "source_entry_ids": []any{"e-2", "e-3"}}},
		{DatasetID: "ds", DocumentID: "rawqa:e-4", Snippet: "no kind at all"},
		{DatasetID: "ds", DocumentID: "mem-1", Snippet: "distilled", SessionID: "sess-src", NativeKind: "memory", SourceType: "memory"},
		{DatasetID: "ds", DocumentID: "rawqa:looks-like-raw", Snippet: "memory with raw id", NativeKind: "direct"},
		{DatasetID: "ds", DocumentID: "file-1", Snippet: "doc", Metadata: map[string]any{"native_kind": "file"}},
	}}
	got := map[string]Item{}
	for _, i := range MapSearchResponse(resp, "cua", allowed) {
		got[i.ID] = i
	}
	first := got["rawqa:e-1"]
	if !IsRawQA(first) || isKnowledge(first) || first.Source != "sess-9" || first.SourceAgent != "agy" || len(first.SourceEntryIDs) != 1 || first.SourceEntryIDs[0] != "e-1" {
		t.Fatalf("raw QA hit mis-mapped: %+v", first)
	}
	second := got["rawqa:e-2"]
	if !IsRawQA(second) || second.Source != "sess-2" || strings.Join(second.SourceEntryIDs, ",") != "e-2,e-3" {
		t.Fatalf("metadata fallback lost session/entries: %+v", second)
	}
	if third := got["rawqa:e-4"]; !IsRawQA(third) || len(third.SourceEntryIDs) != 1 || third.SourceEntryIDs[0] != "e-4" || third.Source != "" {
		t.Fatalf("prefix fallback wrong: %+v", third)
	}
	if mem := got["mem-1"]; !isKnowledge(mem) || IsRawQA(mem) {
		t.Fatalf("source_type=memory must stay 记忆 even with a session id: %+v", mem)
	}
	if mem := got["rawqa:looks-like-raw"]; !isKnowledge(mem) || IsRawQA(mem) {
		t.Fatalf("native_kind=direct beats the rawqa prefix: %+v", mem)
	}
	if doc := got["file-1"]; isKnowledge(doc) || doc.Kind != KindRawDocument {
		t.Fatalf("native_kind=file must be a raw record: %+v", doc)
	}
}

func TestRawQAHitsAreGroupedUnderRawRecordsAndFilterToRawTab(t *testing.T) {
	c := newSearchPageController(searchPageDeps{})
	c.State.Submitted = c.Signature()
	c.State.Loaded, c.State.Type = true, "原始记录"
	c.publish("cua", searchPublication{Sequence: 1, Loaded: true, Done: true, Rows: []Item{
		{ID: "rawqa:e-1", Dataset: "ds", Kind: KindRawQA},
		{ID: "mem-1", Dataset: "ds", Kind: "知识"},
	}})
	rows := c.VisibleRows()
	if len(rows) != 1 || rows[0].ID != "rawqa:e-1" {
		t.Fatalf("原始记录 tab must hold the raw QA hit only: %+v", rows)
	}
	c.SetType("记忆")
	rows = c.VisibleRows()
	if len(rows) != 1 || rows[0].ID != "mem-1" {
		t.Fatalf("记忆 tab must not contain raw QA: %+v", rows)
	}
}

func TestRecentResponseIncludesRawSessionsWhenNothingDistilled(t *testing.T) {
	resp := api.RecentSearchResponse{SessionItems: []api.SearchItem{
		{CatalogItem: api.CatalogItem{DatasetID: "ds", SessionID: "s-1", Kind: "session", Title: "排查登录"}, UserID: "u", LastActivityAt: "2026-12-06T08:00:00Z"},
		{CatalogItem: api.CatalogItem{DatasetID: "other", SessionID: "s-x", Kind: "session"}},
		{CatalogItem: api.CatalogItem{DatasetID: "ds", SessionID: "s-2"}},
	}}
	rows := MapRecentResponse(resp, map[string]bool{"ds": true})
	if len(rows) != 2 {
		t.Fatalf("recent raw sessions dropped: %+v", rows)
	}
	if rows[0].Kind != "会话" || rows[0].Session == nil || rows[0].Session.User != "u" || rows[0].Date != "2026-12-06T08:00:00Z" || isKnowledge(rows[0]) {
		t.Fatalf("session row mis-mapped: %+v", rows[0])
	}
	if rows[1].Kind != "会话" || rows[1].ID != "s-2" {
		t.Fatalf("kind-less session row should still be a session: %+v", rows[1])
	}
}

func TestRecentResponseMergesMemoriesAndSessionsAndMatchesDatasetSpelling(t *testing.T) {
	const upper, lower = "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	resp := api.RecentSearchResponse{
		RecentItems:  []api.CatalogItem{{DatasetID: upper, DocID: "k-1", Kind: "knowledge", Title: "记忆一"}},
		SessionItems: []api.SearchItem{{CatalogItem: api.CatalogItem{DatasetID: upper, SessionID: "s-1", Kind: "session"}}},
	}
	rows := MapRecentResponse(resp, map[string]bool{lower: true})
	if len(rows) != 2 || !isKnowledge(rows[0]) || rows[1].Kind != "会话" {
		t.Fatalf("recent merge or dataset spelling failed: %+v", rows)
	}
}

func TestEmptyMessageNeverReportsZeroRecentItems(t *testing.T) {
	tests := []struct {
		q, kind   string
		submitted bool
		total     int
		want      string
	}{
		{"", "全部", true, 0, "暂无最近记忆或原始记录"},
		{"", "知识", true, 0, "暂无最近记忆"},
		{"", "原始记录", true, 0, "暂无最近原始记录"},
		{"", "原始记录", true, 3, "暂无最近原始记录，切换到「全部」查看其他内容"},
		{"cua", "全部", false, 0, "按回车开始搜索"},
		{"cua", "全部", true, 0, "没有找到结果"},
		{"cua", "知识", true, 2, "没有找到匹配的记忆，切换到「全部」查看其他结果"},
	}
	for _, tt := range tests {
		if got := EmptyMessage(tt.q, tt.kind, tt.submitted, tt.total); got != tt.want {
			t.Errorf("EmptyMessage(%q,%q,%v,%d) = %q, want %q", tt.q, tt.kind, tt.submitted, tt.total, got, tt.want)
		}
	}
}

func TestCleanMarkdownTextRemovesNoise(t *testing.T) {
	tests := []struct{ in, want string }{
		{"### 一、验证结果\n- **驱动版本** 与路径：`cua-driver`", "一、验证结果 驱动版本 与路径：cua-driver"},
		{"3. **授予 macOS 系统权", "授予 macOS 系统权"},
		{"安装 `cua-driver（同时", "安装 cua-driver（同时"},
		{"1) first\n2) second", "first second"},
		{"> quoted\n\n```go\nx := 1\n```\n[链接](http://x.y/z) ![图](a.png)", "quoted x := 1 链接 图"},
		{"find src/**/*.go and `__init__`", "find src/**/*.go and __init__"},
		{"plain text stays", "plain text stays"},
		{"", ""},
	}
	for _, tt := range tests {
		got := CleanMarkdownText(tt.in)
		if got != tt.want {
			t.Errorf("CleanMarkdownText(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if again := CleanMarkdownText(got); again != got {
			t.Errorf("CleanMarkdownText not idempotent for %q: %q -> %q", tt.in, got, again)
		}
		if strings.ContainsAny(got, "`") || strings.Contains(got, "###") {
			t.Errorf("markdown noise left in %q", got)
		}
	}
}

func TestTruncateTextRespectsWordAndRuneBoundaries(t *testing.T) {
	if got := TruncateText("short", 10); got != "short" {
		t.Fatalf("short text changed: %q", got)
	}
	if got := TruncateText("install the driver carefully now", 22); got != "install the driver…" {
		t.Fatalf("mid-word cut: %q", got)
	}
	cjk := "这是一个很长的中文句子用于测试截断是否安全"
	got := TruncateText(cjk, 8)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 9 || !strings.HasSuffix(got, "…") || !strings.HasPrefix(cjk, strings.TrimSuffix(got, "…")) {
		t.Fatalf("CJK truncation unsafe: %q", got)
	}
	if got := TruncateText("supercalifragilistic", 8); got != "supercal…" {
		t.Fatalf("one long token must still be cut: %q", got)
	}
	if got := TruncateText("ends with comma, then more words", 15); got != "ends with comma…" {
		t.Fatalf("trailing punctuation kept: %q", got)
	}
}

func TestHitExcerptStartsAndEndsOnWordBoundaries(t *testing.T) {
	text := strings.Repeat("alphabet ", 8) + "export GEMINI_API_KEY then run cua driver " + strings.Repeat("characters ", 20)
	got := HitExcerpt(text, "cua")
	body := strings.Trim(got, "…")
	if !strings.Contains(got, "cua") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("excerpt missing hit or ellipses: %q", got)
	}
	for _, word := range strings.Fields(body) {
		if word != "export" && word != "GEMINI_API_KEY" && word != "then" && word != "run" && word != "cua" && word != "driver" && word != "alphabet" && word != "characters" {
			t.Fatalf("excerpt split a word (%q) in %q", word, got)
		}
	}
}

func TestResultTextCleansMarkdownForRows(t *testing.T) {
	i := Item{Kind: KindRawQA, Title: "", Preview: "### 步骤\n1. **安装** `cua-driver", SearchMatch: "关键词匹配"}
	title, preview := resultText(i, "cua")
	if title != "步骤 安装 cua-driver" || preview != "" {
		t.Fatalf("title=%q preview=%q", title, preview)
	}
}

type recentOnlySearcher struct{ resp api.RecentSearchResponse }

func (s recentOnlySearcher) Search(context.Context, api.SearchRequest) (api.SearchResponse, error) {
	return api.SearchResponse{}, nil
}
func (s recentOnlySearcher) RecentSearch(context.Context, int) (api.RecentSearchResponse, error) {
	return s.resp, nil
}

func TestEmptyQueryFetchShowsRawSessionsInsteadOfZeroRecent(t *testing.T) {
	c := newSearchPageController(searchPageDeps{searchClient: recentOnlySearcher{api.RecentSearchResponse{SessionItems: []api.SearchItem{
		{CatalogItem: api.CatalogItem{DatasetID: "ds", SessionID: "s-1", Kind: "session", Title: "排查登录"}},
	}}}, Catalog: func(string) []shell.ProjectRef { return []shell.ProjectRef{{ID: "p", DatasetID: "ds"}} }})
	var pub searchPublication
	c.APIFetcher("")(context.Background(), "", func(p searchPublication) { pub = p })
	if pub.Err != nil || !pub.Loaded || len(pub.Rows) != 1 || pub.Rows[0].Kind != "会话" {
		t.Fatalf("raw-only library must list recent sessions: %+v", pub)
	}
}
