package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func TestRawRecordsScrollAppendsStableSnapshotAndRefreshes(t *testing.T) {
	var added atomic.Bool
	var firstPages, cursorPages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/raw-records":
			q := r.URL.Query()
			check(t, !(q.Get("kind") != "all" || q.Get("limit") != "30"), "unexpected raw page request", q)
			resp := api.RawRecordsPage{}
			addDoc := func(id, date string) {
				resp.Items = append(resp.Items, api.RawItem{Kind: "document",
					DocID: id, DatasetID: "ds", DocName: id + ".md", CreatedAt: date})
			}
			start, end := 0, 30
			switch q.Get("cursor") {
			case "":
				firstPages.Add(1)
				resp.NextCursor = "snapshot-30"
				if added.Load() {
					addDoc("new", "2026-11-17T00:00:00Z")
					end--
					resp.NextCursor = "updated-29"
				}
			case "snapshot-30":
				cursorPages.Add(1)
				start, end, resp.NextCursor = 30, 60, "snapshot-60"
			case "snapshot-60":
				cursorPages.Add(1)
				start, end = 60, 65
			default:
				t.Error("unexpected cursor", q)
			}
			for n := start; n < end; n++ {
				addDoc(fmt.Sprintf("raw-%02d", n), "2026-11-16T00:00:00Z")
			}
			resp.HasMore = resp.NextCursor != ""
			writeJSON(w, resp)
		case "/api/knowledge/ds/raw-00/body":
			writeJSON(w, api.DocumentBody{DocumentID: "raw-00", DatasetID: "ds", Content: "keep reading"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Name: "p", Dataset: "ds"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 300)
	a.Update = func(fn func()) { updates <- fn }
	a.page, a.kind = "知识", "原始记录"
	a.monitor.EngineStatus = "已连接"
	a.access.Next = time.Now().Add(time.Hour)
	s := a.state()
	t.Cleanup(func() {
		if s.cancel != nil {
			s.cancel()
		}
	})
	a.load(s)
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	requiref(t, !(len(s.Items) != 30 || !s.More), "first batch %d more=%v", len(s.Items), s.More)
	selected := s.Items[0]
	selected.BodyLoaded = true
	selected.Body = "keep reading"
	s.Selected = &selected
	added.Store(true)
	tt := ui.NewTester(a.View, 1200, 820)
	for n := 0; n < 12 && len(s.Items) < 65; n++ {
		tt.Scroll(350, 600, 0, 10000)
		tt.Frame()
		if s.RawAppending {
			drainReading(t, updates, func() bool { return !s.RawAppending })
		}
	}
	requiref(t, !(len(s.Items) != 65 || s.More), "scroll did not append all records: %d more=%v", len(s.Items), s.More)
	require(t, !(tt.HasText("下一页") || tt.HasText("上一页")), "manual paging remains")
	require(t, !(firstPages.Load() != 1 || cursorPages.Load() != 2), "append did not follow the two cursor pages", firstPages.Load(), cursorPages.Load())
	seen := map[string]bool{}
	for _, i := range s.Items {
		require(t, !(seen[i.Key()] || i.ID == "new"), "snapshot drift or duplicate")
		seen[i.Key()] = true
	}
	require(t, !(s.Selected == nil || s.Selected.Body != "keep reading"), "append lost reader")
	a.load(s)
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	requiref(t, !(len(s.Items) != 30 || s.Items[0].ID != "new" || !s.More || s.RawNextCursor != "updated-29" || s.Selected == nil || s.Selected.Body != "keep reading" || firstPages.Load() != 2), "refresh did not replace the cursor snapshot and retain the reader: %d %v", len(s.Items), s.More)
}

func TestRawRecordsColdStartAndSessionOpenPerformanceBudget(t *testing.T) {
	const (
		totalSessions = 120
		totalDocs     = 20
	)
	now := time.Now().UTC()
	docs := make([]Document, 0, totalDocs)
	for n := 0; n < totalDocs; n++ {
		ts := now.Add(-time.Duration(n*3) * time.Minute).Format(time.RFC3339)
		docs = append(docs, Document{
			ID:       fmt.Sprintf("raw-doc-%03d", n),
			Dataset:  "ds-main",
			Name:     fmt.Sprintf("notes_%03d.md", n),
			MIME:     "text/markdown",
			Updated:  ts,
			Created:  ts,
			Metadata: map[string]any{"node_set": []any{"project_docs"}},
		})
	}
	sessions := make([]rawSessionEntry, 0, totalSessions)
	for n := 0; n < totalSessions; n++ {
		ts := now.Add(-time.Duration(n) * time.Minute).Format(time.RFC3339)
		sessions = append(sessions, rawSessionEntry{
			Session: Session{
				ID:      fmt.Sprintf("codex_sess-%03d", n),
				Dataset: "ds-main",
				User:    "11111111-1111-1111-1111-111111111111",
				Agent:   "codex",
				Updated: ts,
				Started: ts,
			},
			Label:     fmt.Sprintf("检查原始记录性能优化第 %d 条会话主题", n),
			MsgCount:  8,
			ToolCalls: 42,
		})
	}
	items := make([]api.RawItem, 0, 30)
	for _, row := range sessions[:25] {
		items = append(items, api.RawItem{
			Kind: "session", SessionID: row.ID, DatasetID: row.Dataset, UserID: row.User, AgentID: row.Agent,
			LastActivityAt: row.Updated, Label: row.Label, MsgCount: row.MsgCount, ToolCalls: row.ToolCalls,
		})
	}
	for _, doc := range docs[:5] {
		items = append(items, api.RawItem{Kind: "document", DocID: doc.ID, DatasetID: doc.Dataset, DocName: doc.Name, CreatedAt: doc.Created})
	}
	payload, err := json.Marshal(api.RawRecordsPage{
		Items: items, HasMore: true, NextCursor: "next",
	})
	requireNoErr(t, err)

	var rawRecordsCalls atomic.Int32
	var rawHistoryCalls atomic.Int32
	var legacyFallbackCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/capabilities":
			http.NotFound(w, r)
		case r.URL.Path == "/api/raw-records":
			rawRecordsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		case r.URL.Path == "/api/raw-records/session-history":
			rawHistoryCalls.Add(1)
			sid := r.URL.Query().Get("session_id")
			page := SessionHistoryPage{
				Paging:      true,
				QAOffset:    0,
				TraceOffset: 0,
				Limit:       20,
				QAMore:      false,
				TraceMore:   true,
				SessionDetail: SessionDetail{
					Session: Session{
						ID:      sid,
						Dataset: "ds-main",
						User:    "11111111-1111-1111-1111-111111111111",
						Updated: now.Format(time.RFC3339),
					},
					Label:     "检查原始记录性能优化第 0 条会话主题",
					Count:     1,
					ToolCount: 25,
					QAs: []QA{
						{ID: "qa-1", Question: "为什么原始记录打开很慢？", Answer: "已通过只读 SQLite 聚合和分页查询加速。"},
					},
					Traces: func() []Trace {
						out := make([]Trace, 0, 20)
						for i := 0; i < 20; i++ {
							out = append(out, Trace{ID: fmt.Sprintf("tr-%d", i), Name: "Read", Status: "success"})
						}
						return out
					}(),
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = writeJSON(w, page)
		default:
			legacyFallbackCalls.Add(1)
			http.Error(w, "unexpected fallback: "+r.URL.Path, 500)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "manager.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte(strings.Repeat("m", 40)), 0600))
	cfg := Config{
		ServiceURL:     server.URL,
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: "p1", Name: "memlane", Path: "/synthetic/memlane", Dataset: "ds-main"}},
	}
	a := New(cfg, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	t0 := time.Now()
	a.navigateKind("知识", 0, "原始记录")
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && !s.Reading })
	tt := ui.NewTester(a.View, 1200, 820)
	coldReady := time.Since(t0)

	requiref(t, rawRecordsCalls.Load() == 1, "expected 1 fast raw-records call, got %d", rawRecordsCalls.Load())
	requiref(t, rawHistoryCalls.Load() == 1, "expected 1 fast history call for auto-selected item (0 N+1 title calls), got %d", rawHistoryCalls.Load())
	requiref(t, legacyFallbackCalls.Load() == 0, "unexpected legacy HTTP fallback calls: %d", legacyFallbackCalls.Load())
	checkf(t, coldReady <= 150*time.Millisecond, "cold-start Raw Records ready time %v exceeds 150ms budget", coldReady)
	requiref(t, !(!s.Loaded || len(s.Items) != 30 || !s.More || s.Selected == nil || s.Selected.Detail == nil), "raw records state incomplete: loaded=%v items=%d more=%v selected=%v", s.Loaded, len(s.Items), s.More, s.Selected != nil)
	requiref(t, !(s.Items[0].Title == s.Items[0].ID || s.Items[0].SessionSummary == ""), "session list item did not hydrate title/summary atomically: %+v", s.Items[0])

	frames := make([]time.Duration, 0, 15)
	for n := 0; n < 15; n++ {
		f0 := time.Now()
		tt.Frame()
		frames = append(frames, time.Since(f0))
	}
	sort.Slice(frames, func(i, j int) bool { return frames[i] < frames[j] })
	if median := frames[len(frames)/2]; median > 12*time.Millisecond {
		t.Errorf("raw-records median frame %v exceeds 12ms budget", median)
	}
	if worst := frames[len(frames)-1]; worst > 25*time.Millisecond {
		t.Errorf("raw-records worst frame %v exceeds 25ms budget", worst)
	}
}

func setTestAppearance(t *testing.T, a *App, mode string) {
	t.Helper()
	a.Config.ConfigFile = filepath.Join(t.TempDir(), "runtime.json")
	a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client-state.json")
	a.initDesktopPreferences()
	a.setAppearancePreference(mode)
	t.Cleanup(func() { applyAppearance(false) })
}

func TestRawRecordsUIParityAndMotionWithKnowledge(t *testing.T) {
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			a := projectUIFixture()
			setTestAppearance(t, a, appearance)
			a.page = "知识"
			a.kind = "原始记录"
			s := a.state()

			// 1. Cold-start loading state: 5 skeleton rows on left, no "选择一条原始记录" flash on right, no duplicate "已载入".
			s.Loaded = false
			s.Loading = true
			s.Items = nil
			s.Selected = nil
			tt := ui.NewTester(a.View, 1200, 820)
			requiref(t, tt.HasText("正在读取原始记录…"), "[%s] missing 5-row skeleton placeholder matching knowledge view: %v", appearance, tt.Texts())
			for _, unwanted := range []string{"选择一条原始记录", "已载入 0 项", "已载入 0 条", "更新中"} {
				requiref(t, !(tt.HasText(unwanted)), "[%s] raw records loading flashed %q: %v", appearance, unwanted, tt.Texts())
			}

			// 2. Loaded state: V4 footer, KeepOffset enabled, Page Rise + Stagger Cascade + Doc Glide armed.
			now := time.Now().UTC().Format(time.RFC3339)
			sess := Session{ID: "codex_demo", Dataset: "ds", User: "u1", Updated: now}
			doc := Document{ID: "doc-1", Dataset: "ds", Name: "README.md", Updated: now, Created: now}
			allItems := []Item{
				{ID: sess.ID, Dataset: "ds", Kind: "会话", Title: "排查原始记录加载性能", SessionSummary: "已保存 3 轮问答 · 8 条工具轨迹", Date: now, Session: &sess, ReadingState: "ready", BodyLoaded: true, Detail: &SessionDetail{Session: sess, Count: 3, ToolCount: 8, QAs: []QA{{ID: "q1", Question: "Q", Answer: "A"}}}},
				{ID: doc.ID, Dataset: "ds", Kind: "文档", Title: doc.Name, Date: now, Document: &doc},
			}
			s.Loaded = true
			s.Loading = false
			s.RawCatalog = allItems
			s.Items = allItems
			s.Selected = &allItems[0]
			a.motionRuns.rawPage++
			a.motionRuns.rawList++
			tt.Frame()
			tt.Frame()
			requiref(t, s.WidgetList.KeepOffset, "[%s] raw-records list must enable WidgetList.KeepOffset", appearance)
			requiref(t, !(a.motionRuns.rawPage == 0 || a.motionRuns.rawList == 0 || a.motionRuns.docEnter == 0), "[%s] expected Page Rise, Stagger Cascade, and Doc Glide runs armed: %+v", appearance, a.motionRuns)
			requiref(t, !(!tt.HasText("已载入 2 项") || !tt.HasText("共 2 条")), "[%s] footer did not match knowledge V4 format: %v", appearance, tt.Texts())

			// 3. Sub-filter switch (全部 -> 会话 -> 文档) keeps rawPage fixed and seeds immediately without skeleton flash.
			pageRunBefore := a.motionRuns.rawPage
			listRunBefore := a.motionRuns.rawList
			a.switchProjectKind("会话")
			tt.Frame()
			if a.motionRuns.rawPage != pageRunBefore || a.motionRuns.rawList != listRunBefore+1 {
				t.Fatalf("[%s] sub-filter switch should only replay rawList (%d->%d), keep rawPage (%d->%d)",
					appearance, listRunBefore, a.motionRuns.rawList, pageRunBefore, a.motionRuns.rawPage)
			}
			requiref(t, !(tt.HasText("正在读取原始记录…") || len(a.state().Items) != 1 || a.state().Items[0].Kind != "会话"), "[%s] sub-filter switch flashed skeleton or failed immediate seed", appearance)

			// 4. Empty state renders v4EmptyState cleanly.
			a.switchProjectKind("原始记录")
			emptyPane := a.state()
			emptyPane.Items = nil
			emptyPane.RawCatalog = nil
			emptyPane.Selected = nil
			emptyPane.Loading = false
			emptyPane.Loaded = true
			tt.Frame()
			requiref(t, tt.HasText("此项目暂无原始记录") && tt.HasText("在已连接的 Agent 中开启新会话，对话会自动记录"),
				"[%s] empty raw records missing V4 empty state message or hint: %v", appearance, tt.Texts())
			requiref(t, !slices.Contains(tt.Texts(), "文档") && tt.HasText("已保存的会话与工具轨迹"),
				"[%s] raw records toolbar should omit retired segmented filter: %v", appearance, tt.Texts())

			a.switchProjectKind("文档")
			docPane := a.state()
			docPane.Items, docPane.RawCatalog, docPane.Selected, docPane.Loading, docPane.Loaded = nil, nil, nil, false, true
			tt.Frame()
			requiref(t, tt.HasText("此项目暂无文档") && !tt.HasText("在已连接的 Agent 中开启新会话，对话会自动记录"),
				"[%s] empty raw documents should not show session-only hint: %v", appearance, tt.Texts())

			// 5. ReduceMotion settles immediately without crashing or leaving frames unrendered.
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			tt.Frame()
		})
	}
}

func TestRawRecordsLargeDocumentVirtualizationAndPerfBudget(t *testing.T) {
	var docBuilder strings.Builder
	for sec := 0; sec < 80; sec++ {
		fmt.Fprintf(&docBuilder, "## Doc Section %03d", sec)
		if sec == 0 {
			docBuilder.WriteString(" TOP_MARKER")
		}
		docBuilder.WriteString("\n\n")
		for p := 0; p < 5; p++ {
			fmt.Fprintf(&docBuilder,
				"Section %03d paragraph %d documents `app/detail_virtualized.go` chunking, balanced fenced blocks, table preservation, and stationary header rendering across light and dark appearances without destroying the panel container.\n\n",
				sec, p,
			)
		}
		if sec%10 == 0 {
			docBuilder.WriteString("| Module | Responsibility | Status |\n| --- | --- | --- |\n| reader | virtualized list | active |\n| cache | bounded lru | active |\n\n")
		}
		if sec%4 == 0 {
			docBuilder.WriteString("```go\n")
			lineCount := 18
			if sec == 4 {
				lineCount = 180
			}
			for l := 0; l < lineCount; l++ {
				if sec == 4 && l == 179 {
					docBuilder.WriteString("func longBlockLine179() string { return \"ok\" }\n")
				} else {
					fmt.Fprintf(&docBuilder, "func section%03dStep%03d(v int) int { return v + %d }\n", sec, l, l)
				}
			}
			docBuilder.WriteString("```\n\n")
		}
	}
	body := docBuilder.String()
	if len(body) < 520*1024 {
		// Pad deterministically past 520 KB so benchmark matches real large raw records.
		padUnit := strings.Repeat("Large raw document padding line with `code` and **markdown** tokens for realistic layout stress testing.\n\n", 10)
		var big strings.Builder
		big.WriteString(body)
		for sec := 80; big.Len() < 540*1024; sec++ {
			fmt.Fprintf(&big, "## Extra Section %03d\n\n", sec)
			big.WriteString(padUnit)
		}
		body = big.String()
	}
	body += "\nEND_TAIL_MARKER_SECTION_079\n"
	requiref(t, len(body) >= 500*1024, "expected >500KB test document, got %d bytes", len(body))

	chunks := splitMarkdownChunks(body)
	requiref(t, len(chunks) > 50, "expected >50 markdown chunks, got %d", len(chunks))
	for idx, ch := range chunks {
		fences := 0
		for _, line := range strings.Split(ch, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				fences++
			}
		}
		requiref(t, fences%2 == 0, "chunk %d has unbalanced code fence (%d fence lines):\n%s", idx, fences, ch)
	}
	joined := strings.Join(chunks, "\n")
	for _, marker := range []string{"TOP_MARKER", "func longBlockLine179()", "END_TAIL_MARKER_SECTION_079"} {
		requiref(t, strings.Contains(joined, marker), "chunking dropped expected marker %q", marker)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			a := projectUIFixture()
			setTestAppearance(t, a, appearance)
			a.kind = "原始记录"
			s := a.state()
			doc := Document{ID: "large-doc", Dataset: "ds-main", Name: "large_architecture_spec.md", Updated: now, Created: now}
			item := Item{ID: doc.ID, Dataset: "ds-main", Kind: "文档", Title: doc.Name, Date: now, Document: &doc, BodyLoaded: true, Body: body}
			s.Loaded = true
			s.Items = []Item{item}
			s.RawCatalog = s.Items
			s.Selected = &item

			tt, measureFrame := newFrameBudgetTester(t, a.View, 1200, 820)
			tt.Advance(200 * time.Millisecond)
			tt.Frame()
			fixtureImage(t, tt, "raw-large-doc-"+appearance)
			requiref(t, tt.HasText("Doc Section 000 TOP_MARKER"), "[%s] missing top marker in virtualized document", appearance)
			requiref(t, !(tt.HasText("END_TAIL_MARKER_SECTION_079")), "[%s] tail marker should not be built while scrolled at top", appearance)

			scroll := projectDetailScroll(s, item.Key())
			frames := make([]time.Duration, 0, 15)
			for n := 0; n < 15; n++ {
				scroll.Y += 480
				frames = append(frames, measureFrame())
			}
			sort.Slice(frames, func(i, j int) bool { return frames[i] < frames[j] })
			if med := frames[len(frames)/2]; med > 12*time.Millisecond {
				t.Errorf("[%s] large document scroll median frame %v exceeds 12ms budget", appearance, med)
			}
			if worst := frames[len(frames)-1]; worst > 25*time.Millisecond {
				t.Errorf("[%s] large document scroll worst frame %v exceeds 25ms budget", appearance, worst)
			}

			scroll.Y = scroll.MaxY
			tt.Frame()
			tt.Frame()
			requiref(t, tt.HasText("END_TAIL_MARKER_SECTION_079"), "[%s] scrolling to bottom did not render tail marker (scrollY=%v maxY=%v)", appearance, scroll.Y, scroll.MaxY)
			requiref(t, !(tt.HasText("Doc Section 000 TOP_MARKER")), "[%s] top marker should be unmounted when scrolled to bottom", appearance)

			a.InvalidateReading("ds-main")
			if a.detailChunks.Len() != 0 || len(s.DetailLists) != 0 {
				t.Fatalf("[%s] InvalidateReading failed to clear chunk cache (%d) or detail lists (%d)",
					appearance, a.detailChunks.Len(), len(s.DetailLists))
			}
		})
	}
}

func TestDetailChunkCacheHitSessionQATraceAndByteEviction(t *testing.T) {
	// 1. Direct cache hit & byte-budget eviction (oldest-stamp evicted first, oversize uncached).
	cache := kitui.NewChunkCacheWithLimits(16, 300)
	var splits int
	makeChunk := func(ch string, n int) func() []string {
		return func() []string {
			splits++
			return []string{strings.Repeat(ch, n)}
		}
	}
	c1 := cache.GetOrSplit("ds", "id1", "s1", markdownContentKey("a"), makeChunk("a", 120))
	c1Again := cache.GetOrSplit("ds", "id1", "s1", markdownContentKey("a"), makeChunk("a", 120))
	requiref(t, !(splits != 1 || len(c1) != 1 || c1[0] != c1Again[0]), "expected cache hit with 1 split, got splits=%d", splits)
	// Insert s2 (120B, total 240B), then touch s1 so s2 becomes oldest, then insert s3 (120B -> evicts s2).
	cache.GetOrSplit("ds", "id1", "s2", markdownContentKey("b"), makeChunk("b", 120))
	cache.GetOrSplit("ds", "id1", "s1", markdownContentKey("a"), makeChunk("a", 120))
	cache.GetOrSplit("ds", "id1", "s3", markdownContentKey("c"), makeChunk("c", 120))
	requiref(t, !(cache.TotalBytes() > cache.MaxBytes() || cache.Len() != 2), "byte eviction violated cap: entries=%d totalBytes=%d maxBytes=%d", cache.Len(), cache.TotalBytes(), cache.MaxBytes())
	// s1 should still hit (was refreshed); s2 should have been evicted.
	before := splits
	cache.GetOrSplit("ds", "id1", "s1", markdownContentKey("a"), makeChunk("a", 120))
	requiref(t, splits == before, "recently used entry s1 was evicted prematurely (splits %d->%d)", before, splits)
	// Oversize entry (> maxBytes) must be returned without exceeding cap or being stored.
	oversize := cache.GetOrSplit("ds", "id1", "big", markdownContentKey("big"), makeChunk("z", 500))
	requiref(t, !(len(oversize) != 1 || len(oversize[0]) != 500 || cache.TotalBytes() > cache.MaxBytes()), "oversize entry broke cache bounds: totalBytes=%d maxBytes=%d", cache.TotalBytes(), cache.MaxBytes())
	cache.InvalidateObject("ds", "id1")
	requiref(t, !(cache.Len() != 0 || cache.TotalBytes() != 0), "InvalidateObject left entries=%d totalBytes=%d", cache.Len(), cache.TotalBytes())

	// 2. Session with 12 large QAs (24 slots) + 4 expanded traces fits without thrashing; short QAs stay uncached.
	a := projectUIFixture()
	s := a.state()
	largeText := strings.Repeat("Large session markdown paragraph with `code` and **bold** text.\n\n", 140)
	require(t, shouldVirtualizeMarkdown(largeText), "test largeText must trigger virtualization")
	qas := make([]QA, 0, 13)
	qas = append(qas, QA{ID: "short", Question: "short question", Answer: "short answer"})
	for n := 0; n < 12; n++ {
		qas = append(qas, QA{
			ID:       fmt.Sprintf("qa-%02d", n),
			Question: fmt.Sprintf("## Q%d\n\n%s", n, largeText),
			Answer:   fmt.Sprintf("## A%d\n\n%s", n, largeText),
		})
	}
	traces := make([]Trace, 0, 4)
	sess := Session{ID: "sess-cache", Dataset: "ds-main", User: "u1"}
	item := Item{
		ID:      sess.ID,
		Dataset: "ds-main",
		Kind:    "会话",
		Session: &sess,
		Detail:  &SessionDetail{Session: sess, Count: len(qas), ToolCount: 4, QAs: qas},
	}
	for n := 0; n < 4; n++ {
		tr := Trace{
			ID:     fmt.Sprintf("tr-%02d", n),
			Name:   "Bash",
			Status: "ok",
			Params: json.RawMessage(fmt.Sprintf(`{"cmd":"echo %d"}`, n)),
			Result: json.RawMessage(`{"out":"` + strings.Repeat("x", 4000) + `"}`),
		}
		traces = append(traces, tr)
		s.Tools[item.Key()+"/"+tr.ID] = true
	}
	item.Detail.Traces = traces

	rows1 := buildSessionDetailRows(a, s, item, false)
	require(t, len(rows1) != 0, "expected session detail rows")
	requiref(t, a.detailChunks.Len() == 28, "expected 28 cached slots (24 large QA + 4 expanded traces, excluding short QA), got %d", a.detailChunks.Len())
	clockBefore := a.detailChunks.Clock()
	rows2 := buildSessionDetailRows(a, s, item, false)
	requiref(t, !(len(rows2) != len(rows1) || a.detailChunks.Len() != 28), "second build altered row/cache count: rows %d->%d entries=%d", len(rows1), len(rows2), a.detailChunks.Len())
	requiref(t, a.detailChunks.Clock() == clockBefore+28, "expected 28 pure cache hits advancing clock by 28, got %d->%d", clockBefore, a.detailChunks.Clock())
	// Mutating trace Error must invalidate that trace's content key and update output.
	item.Detail.Traces[0].Error = "trace error changed"
	rows3 := buildSessionDetailRows(a, s, item, false)
	foundUpdated := false
	for _, r := range rows3 {
		if r.kind == detailRowTraceBody && strings.Contains(r.text, "trace error changed") {
			foundUpdated = true
			break
		}
	}
	require(t, foundUpdated, "mutated trace content did not invalidate cached trace chunks")
}

func TestRawSessionFromAPIPreservesCountsAndSuppressesRawIDLabel(t *testing.T) {
	hydrated := rawSessionFromAPI(api.RawItem{
		SessionID: "antigravity-6431",
		DatasetID: "ds",
		Title:     "之前有个设计是 mcp 和 hooks 的取舍",
		Label:     "之前有个设计是 mcp 和 hooks 的取舍",
		MsgCount:  2,
		ToolCalls: 216,
	})
	requiref(t, !(hydrated.Label != "之前有个设计是 mcp 和 hooks 的取舍" || hydrated.MsgCount != 2 || hydrated.ToolCalls != 216), "unexpected hydrated entry: %+v", hydrated)

	rawOnly := rawSessionFromAPI(api.RawItem{
		SessionID: "antigravity-c9f08ea7",
		DatasetID: "ds",
		Title:     "antigravity-c9f08ea7",
		Label:     "",
		MsgCount:  0,
		ToolCalls: 1,
	})
	requiref(t, !(rawOnly.Label != "" || rawOnly.ToolCalls != 1), "expected empty label when title equals raw session_id, got %+v", rawOnly)
}

func TestRawPagePreservesSubagentPreviewAndOrphanFlags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/raw-records" || r.URL.Query().Get("project_id") != "p-sub" {
			http.Error(w, "unexpected request: "+r.URL.String(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.RawRecordsPage{
			Items: []api.RawItem{
				{
					DatasetID:       "ds-sub",
					ProjectID:       "p-sub",
					Kind:            "session",
					SessionID:       "parent-1",
					UserID:          "u1",
					Title:           "主会话任务",
					Label:           "主会话任务",
					MsgCount:        2,
					ToolCalls:       3,
					IsTopLevel:      true,
					ChildCount:      6,
					ChildrenHasMore: true,
					ChildrenPreview: []api.RawItem{
						{
							DatasetID:       "ds-sub",
							Kind:            "session",
							SessionID:       "child-1",
							UserID:          "u1",
							Title:           "子会话研究",
							Label:           "子会话研究",
							MsgCount:        1,
							ToolCalls:       4,
							IsSubagent:      true,
							ParentSessionID: "parent-1",
							SubagentRole:    "research",
							NestingDepth:    1,
						},
					},
				},
				{
					DatasetID:    "ds-sub",
					ProjectID:    "p-sub",
					Kind:         "session",
					SessionID:    "orphan-1",
					UserID:       "u1",
					Title:        "orphan-1",
					ToolCalls:    5,
					IsTopLevel:   true,
					IsSubagent:   true,
					SubagentRole: "explorer",
					NestingDepth: 1,
				},
			},
		})
	}))
	defer server.Close()

	tokenFile := filepath.Join(t.TempDir(), "manager.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte(strings.Repeat("t", 32)), 0o600))
	client := ProjectControlClient{Config: ProjectControlConfig{URL: server.URL, ManagementTokenFile: tokenFile}}
	resp, err := client.rawPage(context.Background(), "p-sub", "session", "")
	requireNoErr(t, err)
	items, err := rawRecordsToItems("ds-sub", resp)
	requireNoErr(t, err)
	requiref(t, len(items) == 2, "expected 2 items, got %d: %+v", len(items), items)
	parent := items[0]
	if parent.SubagentTotalCount != 6 || !parent.SubagentsHasMore || len(parent.Subagents) != 1 {
		t.Fatalf("parent subagents mapping failed: total=%d hasMore=%v subs=%+v",
			parent.SubagentTotalCount, parent.SubagentsHasMore, parent.Subagents)
	}
	if child := parent.Subagents[0]; child.ID != "child-1" || child.Session == nil || !child.Session.IsSubagent || child.Session.SubagentRole != "research" || child.ParentTitle != "主会话任务" {
		t.Fatalf("mapped preview child = %+v", child)
	}
	orphan := items[1]
	requiref(t, !(orphan.Session == nil || !orphan.Session.IsSubagent || orphan.Session.SubagentRole != "explorer"), "orphan subagent flag lost through /api/raw-records: %+v", orphan.Session)
}

func TestScalingP1RawRecordsCursorV2AndSubagentChildrenPagination(t *testing.T) {
	token := p1TestTokenFile(t)
	var childCalls atomic.Int32

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{"raw_records_v2"},
			})
		case "/api/raw-records":
			cursor := r.URL.Query().Get("cursor")
			pageIdx := 0
			if cursor != "" {
				_, _ = fmt.Sscanf(cursor, "raw-%d", &pageIdx)
			}
			items := make([]api.RawItem, 0, 30)
			for i := 0; i < 30; i++ {
				sid := fmt.Sprintf("codex_s-%04d", pageIdx*30+i)
				entry := api.RawItem{
					Kind:           "session",
					SessionID:      sid,
					DatasetID:      "ds-1",
					ProjectID:      "p1",
					UserID:         "u1",
					AgentID:        "codex",
					LastActivityAt: "2026-11-21T10:00:00Z",
					Label:          "会话 " + sid,
					MsgCount:       3,
				}
				if pageIdx == 0 && i == 0 {
					entry.ChildCount = 7
					entry.ChildrenHasMore = true
					for cIdx := 0; cIdx < 5; cIdx++ {
						entry.ChildrenPreview = append(entry.ChildrenPreview, api.RawItem{
							Kind: "session", SessionID: fmt.Sprintf("codex_sub-%d", cIdx), DatasetID: "ds-1",
							IsSubagent: true, ParentSessionID: sid, LastActivityAt: "2026-11-21T10:00:00Z",
							Label: fmt.Sprintf("子会话 %d", cIdx),
						})
					}
				}
				items = append(items, entry)
			}
			nextCursor := ""
			hasMore := pageIdx < 11
			if hasMore {
				nextCursor = fmt.Sprintf("raw-%d", pageIdx+1)
			}
			_ = json.NewEncoder(w).Encode(api.RawRecordsPage{
				Items:      items,
				NextCursor: nextCursor,
				HasMore:    hasMore,
			})
		case "/api/projects/p1/raw-records/sessions/codex_s-0000/children":
			childCalls.Add(1)
			_ = json.NewEncoder(w).Encode(api.RawRecordsPage{
				Items: []api.RawItem{
					{Kind: "session", SessionID: "codex_sub-5", DatasetID: "ds-1", IsSubagent: true, ParentSessionID: "codex_s-0000", Label: "子会话 5"},
					{Kind: "session", SessionID: "codex_sub-6", DatasetID: "ds-1", IsSubagent: true, ParentSessionID: "codex_s-0000", Label: "子会话 6"},
				},
				HasMore: false,
			})
		case "/api/raw-records/session-history":
			_ = json.NewEncoder(w).Encode(SessionHistoryPage{
				Paging: true, Limit: 20,
				SessionDetail: SessionDetail{
					Session: Session{ID: "codex_s-0000", Dataset: "ds-1", User: "u1", Updated: "2026-11-21T10:00:00Z"},
					Label:   "会话 codex_s-0000",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	a, updates := p1TestApp(t, control.URL, control.URL, token)
	a.navigateKind("知识", 0, "原始记录")
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && !s.Reading })

	requiref(t, !(len(s.Items) != 30 || len(s.Items[0].Subagents) != 5 || !s.Items[0].SubagentsHasMore), "unexpected raw records v2 page 1: len=%d sub=%d hasMore=%v", len(s.Items), len(s.Items[0].Subagents), s.Items[0].SubagentsHasMore)
	// Load more subagent children via /children.
	a.loadMoreSubagents(s, *s.Selected)
	drainReading(t, updates, func() bool { return s.Selected != nil && !s.Selected.SubagentsLoading })
	requiref(t, !(childCalls.Load() != 1 || len(s.Selected.Subagents) != 7 || s.Selected.SubagentsHasMore), "expected 7 children after /children call, got calls=%d len=%d more=%v", childCalls.Load(), len(s.Selected.Subagents), s.Selected.SubagentsHasMore)

	// Paginate 11 more pages (360 total) and assert <=300 sliding window.
	for page := 1; page < 12; page++ {
		a.appendRawRecords(s)
		drainReading(t, updates, func() bool { return !s.RawAppending })
	}
	requiref(t, len(s.Items) == maxActiveListItems, "expected raw records sliding window %d, got %d", maxActiveListItems, len(s.Items))
}

func TestV2RawRecordsAcceptsEquivalentDatasetIdentities(t *testing.T) {
	const compact = "123456789abc4def8123123456789abc"
	const hyphenated = "12345678-9abc-4def-8123-123456789abc"
	const other = "22345678-9abc-4def-8123-123456789abc"
	response := api.RawRecordsPage{Items: []api.RawItem{
		{Kind: "session", SessionID: "archived", DatasetID: hyphenated, UserID: "user", AgentID: "agent", ArchiveBacked: true},
		{Kind: "document", DocID: "document", DatasetID: hyphenated},
	}}
	rows, err := rawRecordsToItems(compact, response)
	requiref(t, !(err != nil || len(rows) != 2 || !rows[0].Session.ArchiveBacked), "equivalent datasets rejected: rows=%+v err=%v", rows, err)
	for i := range response.Items {
		response.Items[i].DatasetID = other
		if _, err := rawRecordsToItems(compact, response); err == nil {
			t.Fatal("accepted a different dataset")
		}
		response.Items[i].DatasetID = hyphenated
	}
}

func TestTraceRetentionStatusAndExpandedStoredContent(t *testing.T) {
	for _, palette := range []*kitui.Tokens{kitui.LightTokens(), kitui.DarkTokens()} {
		if traceStatusColor(Trace{Status: "unknown"}, palette) != palette.Text3 ||
			traceStatusColor(Trace{Status: "error"}, palette) != palette.Danger ||
			traceStatusColor(Trace{Status: "success"}, palette) != palette.OK {
			t.Fatal("Trace status picked the wrong color token")
		}
	}
	a := &App{detailChunks: newDetailChunkCache()}
	i := Item{ID: "s", Dataset: "ds", Session: &Session{ID: "s", ArchiveBacked: true}}
	s := &pane{Tools: map[string]bool{i.Key() + "/25": true}}
	trace := Trace{ID: "tool-1", ArchiveID: "25", Name: "Bash", Status: "error",
		Params: json.RawMessage(`{"command":"cat README.md"}`),
		Result: json.RawMessage(`"kept head ⟦omitted 5000 runes⟧ kept tail"`), Error: "real diagnostic"}
	rows := appendTraceRows(nil, a, s, i, []Trace{trace}, func(key string) string { return key })
	requiref(t, !(len(rows) < 2 || !rows[0].expanded || rows[0].trace.Truncated), "storage omission requested another transport read: %+v", rows[0])
	var body strings.Builder
	for _, row := range rows[1:] {
		body.WriteString(row.text)
	}
	for _, text := range []string{"cat README.md", "kept head", "omitted 5000 runes", "kept tail", "real diagnostic"} {
		checkf(t, strings.Contains(body.String(), text), "expanded record lost %q", text)
	}
}
