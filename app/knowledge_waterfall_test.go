package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestKnowledgeFeedFiltersBeforeBatchAndKeepsScroll(t *testing.T) {
	const preview = "真实知识全文。第二句必须保留。"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/v1/projects/p/knowledge":
			q := r.URL.Query()
			check(t, q.Get("limit") == "30", "knowledge pages must request a bounded result", q)
			start, err := strconv.Atoi(q.Get("cursor"))
			check(t, !(q.Has("cursor") && err != nil), "invalid cursor", q)
			end := min(start+30, 85)
			resp := v2ProjectKnowledgeResponse{DatasetID: "dataset", TotalFiltered: 85, HasMore: end < 85}
			if resp.HasMore {
				resp.NextCursor = strconv.Itoa(end)
			}
			for n := start; n < end; n++ {
				resp.Items = append(resp.Items, v2KnowledgeItem{
					DocID: fmt.Sprint(2*n + 1), DatasetID: "dataset", UpdatedAt: "v1", PreviewText: preview,
				})
			}
			writeJSON(w, resp)
		default:
			if r.URL.Path == "/v1/datasets/dataset/documents/1/body" {
				body := preview
				writeJSON(w, v2DocumentBodyResponse{ID: "1", DatasetID: "dataset", Body: &body})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "dataset"}}}, nil)
	updates := make(chan func(), 200)
	a.Update = func(fn func()) { updates <- fn }
	a.page, a.kind = "知识", "知识"
	s := a.state()
	s.ListScroll.Y = 80
	a.loadKnowledgeFeed(s)
	ready := func() bool {
		if !s.Loaded || s.Loading || s.Knowledge.Appending {
			return false
		}
		for _, i := range s.Items {
			if i.BodyLoaded || i.Preview != preview {
				return false
			}
		}
		return true
	}
	drainReading(t, updates, ready)
	requiref(t, !(len(s.Items) != 30 || s.Knowledge.TotalFiltered != 85 || len(s.Knowledge.Catalog) != 0 || !s.More), "first batch=%d total=%d more=%v", len(s.Items), s.Knowledge.TotalFiltered, s.More)
	first := s.Items[0].Key()
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, ready)
	require(t, !(len(s.Items) != 60 || s.ListScroll.Y != 80 || s.Items[0].Key() != first), "append replaced batch or lost scroll")
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, ready)
	seen := map[string]bool{}
	for _, i := range s.Items {
		require(t, !(seen[i.Key()] || !documentKnowledge(*i.Document)), "duplicate or raw material in feed")
		seen[i.Key()] = true
	}
	require(t, !(len(seen) != 85 || s.More), "final batch incomplete")
	a.loadKnowledgeFeed(s)
	drainReading(t, updates, ready)
	require(t, !(len(s.Items) != 30 || s.Knowledge.TotalFiltered != 85 || !s.More || s.Items[0].Key() != first || s.ListScroll.Y != 80 || s.Items[0].Preview != preview), "refresh lost content, range or position")
	drainReading(t, updates, func() bool { return !s.Reading })
	requiref(t, !(s.Selected == nil || knowledgeCardBody(*s.Selected) != preview), "selected detail did not retain its official body: selected=%+v error=%q", s.Selected, s.Error)
	// Official denial must remove full text and copy eligibility.
	a.InvalidateReading("dataset")
	for _, i := range s.Items {
		require(t, !(i.BodyLoaded || i.Preview != "" || knowledgeCardBody(i) != ""), "revoked content retained")
	}
}

func TestKnowledgeThreePaneSelectionCopyAndScroll(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1536, 1024}} {
		a := projectUIFixture()
		s := a.state()
		s.Knowledge = knowledgeFeedState{Initialized: true}
		s.Items = nil
		for n := 0; n < 9; n++ {
			d := lessonDocument()
			d.ID = fmt.Sprint(n)
			d.Dataset = "ds"
			body := fmt.Sprintf("第 %d 条记忆：%s", n, strings.Repeat("保留真实知识内容，不能凭空生成标题。", n%3+1))
			s.Items = append(s.Items, Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Document: &d, Body: "# Session learning (session s)\n\n" + body, BodyLoaded: true, ReadingState: "ready", Date: "2026-11-16", Source: "s"})
		}
		s.Knowledge.Catalog = append([]Item(nil), s.Items...)
		s.Selected = &s.Items[0]
		tt := ui.NewTester(a.View, wh[0], wh[1])
		fixtureImage(t, tt, fmt.Sprintf("knowledge-three-pane-%d", wh[0]))
		for _, obsolete := range []string{"最近知识", "最近更新", "上一页", "下一页", "展开完整标题", "搜索当前内容"} {
			requiref(t, !(tt.HasText(obsolete)), "obsolete control %s", obsolete)
		}
		clickProjectUI(t, tt, "复制正文")
		require(t, tt.Clipboard() == knowledgeCardBody(s.Items[0]), "copy did not use complete visible statement")
		if _, ok := tt.Find("记忆列表"); !ok {
			t.Fatal("three-pane list missing")
		}
		require(t, !(a.page != "知识" || a.kind != "知识"), "copy navigated away")
		s.ListScroll.Y = min(float32(100), s.ListScroll.MaxY)
		tt.Frame()
		beforeScroll := s.ListScroll.Y
		clickProjectUI(t, tt, knowledgeCardBody(s.Items[4]))
		requiref(t, !(s.Selected == nil || s.Selected.ID != "4" || s.ListScroll.Y != beforeScroll), "selecting visible item changed feed scroll: sel=%v scroll=%v before=%v", s.Selected, s.ListScroll.Y, beforeScroll)
	}
}

func TestKnowledgeFeedRejectsLateProjectReply(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/p/knowledge" {
			http.NotFound(w, r)
			return
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		writeJSON(w, v2ProjectKnowledgeResponse{Items: []v2KnowledgeItem{{DocID: "old", DatasetID: "dataset"}}})
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "dataset"}}}, nil)
	a.page, a.kind = "知识", "知识"
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	a.loadKnowledgeFeed(s)
	<-started
	a.epoch++
	close(release)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(time.Second):
		t.Fatal("missing callback")
	}
	require(t, !(s.Loaded || len(s.Items) != 0), "late old-project catalog applied")
}

func TestKnowledgeThreePaneAsyncHydrationUpdatesListAndReader(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	s := a.state()
	s.Knowledge = knowledgeFeedState{Initialized: true}
	s.Items = nil
	for n := 0; n < 5; n++ {
		d := lessonDocument()
		d.ID = fmt.Sprint(n)
		d.Dataset = "ds"
		s.Items = append(s.Items, Item{ID: d.ID, Dataset: "ds", Kind: "知识", Document: &d, ReadingState: "pending"})
	}
	s.Selected = &s.Items[0]
	tt := ui.NewTester(a.View, 1200, 820)
	for n := range s.Items {
		s.Items[n].Body = fmt.Sprintf("水合完成条目 %d 正文", n)
		s.Items[n].BodyLoaded = true
		s.Items[n].ReadingState = "ready"
	}
	s.Selected = &s.Items[0]
	tt.Frame()
	require(t, !(!tt.HasText("水合完成条目 0 正文") || !tt.HasText("水合完成条目 4 正文")), "hydrated bodies missing in three-pane list")
	fixtureImage(t, tt, "three-pane-hydrated")
}

func TestKnowledgeThreePanePendingAppendKeepsExistingRows(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	s := a.state()
	s.Knowledge = knowledgeFeedState{Initialized: true}
	s.Items = nil
	for n := 0; n < 5; n++ {
		d := lessonDocument()
		d.ID = fmt.Sprint(n)
		body := fmt.Sprintf("条目%d %s", n, strings.Repeat("正文内容长短不同，按完整文本排列。", n%2+1))
		s.Items = append(s.Items, Item{ID: d.ID, Dataset: "ds", Kind: "知识", Document: &d, Body: body, BodyLoaded: true, ReadingState: "ready"})
	}
	s.Selected = &s.Items[0]
	tt := ui.NewTester(a.View, 1200, 820)
	before, ok := tt.Find(knowledgeCardBody(s.Items[0]))
	require(t, ok, "existing row missing")
	for n := 5; n < 10; n++ {
		s.Items = append(s.Items, Item{ID: fmt.Sprint(n), Dataset: "ds", Kind: "知识", ReadingState: "pending"})
	}
	tt.Frame()
	after, _ := tt.Find(knowledgeCardBody(s.Items[0]))
	requiref(t, after == before, "pending append moved an existing row: %+v -> %+v", before, after)
	for n := 5; n < 10; n++ {
		s.Items[n].Body = fmt.Sprintf("条目%d 新批次完成。", n)
		s.Items[n].BodyLoaded = true
		s.Items[n].ReadingState = "ready"
	}
	tt.Frame()
	final, _ := tt.Find(knowledgeCardBody(s.Items[0]))
	requiref(t, final == before, "completed append moved an existing row: %+v -> %+v", before, final)
}

func TestKnowledgeCardRecallsUseExistingReceiptsAndDistinguishUnknown(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		check(t, !(r.Method != "GET" || r.URL.Path != "/v1/knowledge/recalls"), "card statistics invoked a write or retrieval")
		if r.URL.Query().Get("document_id") == "failed" {
			w.WriteHeader(503)
			return
		}
		count := int64(7)
		if r.URL.Query().Get("document_id") == "zero" {
			count = 0
		}
		writeJSON(w, KnowledgeRecallStats{Count: count, StartedAt: "2026-11-14T02:00:00Z"})
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "manager.token")
	requireNoErr(t, os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600))
	a := New(Config{Projects: []Project{{ID: "p", Dataset: "ds"}}, ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.page, a.kind = "知识", "知识"
	a.syncReadingIdentity()
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	s.Loaded = true
	s.Items = []Item{{ID: "hit", Dataset: "ds", Kind: "知识"}, {ID: "zero", Dataset: "ds", Kind: "知识"}, {ID: "failed", Dataset: "ds", Kind: "知识"}}
	a.loadKnowledgeCardRecalls(s)
	drainReading(t, updates, func() bool { return s.Knowledge.RecallPending == 0 })
	for n, want := range []string{"召回 7", "召回 0", "召回 —"} {
		label, tip := knowledgeCardRecall(s.Items[n])
		if n == 2 {
			require(t, tip == "已记录的检索命中次数尚未读到，请稍后重试。", "missing default-value explanation")
		} else {
			wantTip := "已记录的检索命中次数（仅统计已落账的 Agent 检索命中，人工阅读不计入；统计写入失败不阻断召回）。自 " + displayDate("2026-11-14T02:00:00Z") + " 起记录，旧历史不补算。"
			requiref(t, tip == wantTip, "card %d: tooltip lost full specification: got %q want %q", n, tip, wantTip)
		}
		requiref(t, label == want, "card %d: %s, want %s", n, label, want)
	}
	a.loadKnowledgeCardRecalls(s)
	require(t, calls.Load() == 3, "repaint retried every statistic")
	s.Items = append(s.Items, Item{ID: "new-card", Dataset: "ds", Kind: "知识"})
	a.loadKnowledgeCardRecalls(s)
	drainReading(t, updates, func() bool { return s.Knowledge.RecallPending == 0 })
	require(t, calls.Load() == 4, "new batch reloaded previously checked statistics")
	a.InvalidateReading("ds")
	require(t, s.Items[0].RecallStats == nil, "invalidated card retained statistics")
}

func TestKnowledgeCardRecallShortLabelAndFullTooltip(t *testing.T) {
	item := Item{
		ID:      "k1",
		Dataset: "ds",
		Kind:    "知识",
		RecallStats: &KnowledgeRecallStats{
			Count:          4,
			StartedAt:      "2026-11-14T02:00:00Z",
			LastRecalledAt: "2026-11-21T08:30:00Z",
		},
	}
	label, tip := knowledgeCardRecall(item)
	requiref(t, label == "召回 4", "got label %q, want %q", label, "召回 4")
	for _, want := range []string{
		"已记录的检索命中次数",
		"仅统计已落账的 Agent 检索命中",
		"人工阅读不计入",
		"自 " + displayDate("2026-11-14T02:00:00Z") + " 起记录",
		"最近命中：" + displayDate("2026-11-21T08:30:00Z"),
	} {
		requiref(t, strings.Contains(tip, want), "tooltip %q missing %q", tip, want)
	}
	item.RecallStats = &KnowledgeRecallStats{Count: 0, StartedAt: "2026-11-14T02:00:00Z"}
	if label, tip := knowledgeCardRecall(item); label != "召回 0" || !strings.Contains(tip, "已记录的检索命中次数") {
		t.Fatalf("zero count got label=%q tip=%q", label, tip)
	}
	item.RecallStats = nil
	if label, tip := knowledgeCardRecall(item); label != "召回 —" || tip != "已记录的检索命中次数尚未读到，请稍后重试。" {
		t.Fatalf("nil stats got label=%q tip=%q", label, tip)
	}
}

func TestKnowledgeCardMetadataRowFitsNarrowAndDefaultPane(t *testing.T) {
	makeApp := func(listWidth float32) *App {
		a := projectUIFixture()
		a.layout.ProjectListWidth = listWidth
		a.page, a.kind = "知识", "知识"
		docHit := Document{
			ID:      "hit-location",
			Dataset: "ds",
			Name:    "定位召回与分类渲染",
			Created: "2026-11-21T09:15:00Z",
			Metadata: map[string]any{
				"node_set":    []any{"session_learnings"},
				"session_id":  "codex:s1",
				"lesson_type": "location",
			},
		}
		docZero := Document{
			ID:      "zero-long-cat",
			Dataset: "ds",
			Name:    "超长自定义分类不挤出日期",
			Created: "2026-11-20T10:00:00Z",
			Metadata: map[string]any{
				"node_set":    []any{"session_learnings"},
				"session_id":  "codex:s2",
				"lesson_type": "very_long_unrecognized_category_identifier_name",
			},
		}
		docMissing := Document{
			ID:      "missing-pitfall",
			Dataset: "ds",
			Name:    "缺失召回统计态",
			Created: "2026-11-19T10:00:00Z",
			Metadata: map[string]any{
				"node_set":    []any{"session_learnings"},
				"session_id":  "pi:s3",
				"lesson_type": "pitfall",
			},
		}
		items := []Item{
			{
				ID: docHit.ID, Dataset: "ds", Kind: "知识",
				Title: docHit.Name, Date: docHit.Created, Document: &docHit,
				BodyLoaded: true, Body: "左侧卡片在窄栏下保持紧凑召回标签、分类标签与日期完整显示，不被裁切。",
				RecallStats: &KnowledgeRecallStats{Count: 4, StartedAt: "2026-11-14T00:00:00Z", LastRecalledAt: "2026-11-21T09:15:00Z"},
			},
			{
				ID: docZero.ID, Dataset: "ds", Kind: "知识",
				Title: docZero.Name, Date: docZero.Created, Document: &docZero,
				BodyLoaded: true, Body: "即使出现极长分类标签，分类胶囊也会在左半区内优雅省略，绝不把右侧日期挤出边界。",
				RecallStats: &KnowledgeRecallStats{Count: 0, StartedAt: "2026-11-14T00:00:00Z"},
			},
			{
				ID: docMissing.ID, Dataset: "ds", Kind: "知识",
				Title: docMissing.Name, Date: docMissing.Created, Document: &docMissing,
				BodyLoaded: true, Body: "统计尚未读取完成时显示简洁占位，不撑宽卡片底部元数据行。",
			},
		}
		s := a.state()
		s.Loaded = true
		s.Knowledge.Initialized = true
		s.Knowledge.CountsLoaded = true
		s.Knowledge.SortByRecalls = true
		s.Knowledge.Catalog = items
		s.Items = items
		s.Selected = &items[0]
		return a
	}

	for _, listW := range []float32{360, 300} {
		t.Run(fmt.Sprintf("pane_%0.0f", listW), func(t *testing.T) {
			a := makeApp(listW)
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			tt.Advance(time.Second)
			tt.Frame()

			paneRect, ok := tt.Find("项目列表头部")
			require(t, ok, "list pane header missing")
			paneRight := paneRect.X + paneRect.W

			recallRect, ok := tt.Find("召回 4")
			require(t, ok, "compact recall label '召回 4' missing")
			dateHitRect, ok := tt.Find("2026-11-21")
			require(t, ok, "date '2026-11-21' missing")
			dateLongRect, ok := tt.Find("2026-11-20")
			require(t, ok, "date '2026-11-20' missing for extra-long category card")
			catRect, ok := tt.Find("代码位置与关联")
			require(t, ok, "category chip '代码位置与关联' missing")
			sortRect, ok := tt.Find("按召回次数")
			require(t, ok, "short sort label '按召回次数' missing")

			requiref(t, dateHitRect.W >= 55, "date '2026-11-21' unexpectedly narrow/truncated: %+v", dateHitRect)
			requiref(t, dateHitRect.X+dateHitRect.W <= paneRight+0.5, "date '2026-11-21' overflowed list pane right edge %.1f: %+v", paneRight, dateHitRect)
			requiref(t, !(dateLongRect.W < 55 || dateLongRect.X+dateLongRect.W > paneRight+0.5), "date '2026-11-20' clipped or overflowed with long category (paneRight=%.1f): %+v", paneRight, dateLongRect)
			requiref(t, recallRect.X+recallRect.W <= dateHitRect.X-4, "recall chip %+v squeezed/overlapped date %+v", recallRect, dateHitRect)
			requiref(t, catRect.X+catRect.W <= dateHitRect.X-4, "category chip %+v squeezed/overlapped date %+v", catRect, dateHitRect)
			requiref(t, sortRect.X+sortRect.W <= paneRight+0.5, "sort dropdown %+v overflowed list pane right edge %.1f", sortRect, paneRight)

			// Verify filter toolbar still keeps sort trigger inside pane even with longest category selected.
			a.state().Knowledge.CategoryFilter = "代码位置与关联"
			a.reorderKnowledge(a.state())
			tt.Frame()
			sortBtnRect, ok := tt.Find("记忆排序")
			require(t, ok, "sort dropdown button missing after selecting long category")
			requiref(t, sortBtnRect.X+sortBtnRect.W <= paneRight+0.5, "sort dropdown button %+v overflowed paneRight %.1f with long category filter", sortBtnRect, paneRight)
		})
	}
}

func TestKnowledgeRecallOfficialIdentityAndDisplay(t *testing.T) {
	token := filepath.Join(t.TempDir(), "control.token")
	requireNoErr(t, os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check(t, !(r.URL.Path != "/v1/knowledge/recalls" || r.URL.Query().Get("dataset_id") != "dataset" || r.URL.Query().Get("document_id") != "document" || r.Header.Get("Authorization") != "Bearer aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), "wrong stats identity")
		writeJSON(w, KnowledgeRecallStats{Count: 7, StartedAt: "2026-11-14T02:00:00Z"})
	}))
	defer server.Close()
	i := Item{Dataset: "dataset", ID: "document", Kind: "知识"}
	stats, err := (ProjectControlClient{Config: ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}).knowledgeRecall(context.Background(), i)
	requireNoErr(t, err)
	i.RecallStats = stats
	tt := ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	require(t, tt.HasText("召回 7"), "count absent")
	if _, tip := knowledgeCardRecall(i); tip == "" || tip == "召回 7" {
		t.Fatalf("full tooltip absent: %q", tip)
	}
	i.RecallStats = nil
	tt = ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	require(t, tt.HasText("召回 —"), "unknown count displayed as zero")
	i.Kind = "原始记录"
	tt = ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	require(t, !(tt.HasText("召回 —")), "raw records counted as knowledge")
}

func recallSortFixture() (*App, *pane) {
	a := New(Config{Projects: []Project{{ID: "project", Name: "项目", Dataset: "dataset"}}}, nil)
	a.page, a.kind = "知识", "知识"
	s := a.state()
	s.Loaded = true
	s.Knowledge.Initialized = true
	s.Knowledge.CountsLoaded = true
	for n := 0; n < 45; n++ {
		i := Item{ID: fmt.Sprint(n), Dataset: "dataset", Kind: "知识", Date: fmt.Sprintf("2026-11-%02d", 27-n%26), Body: fmt.Sprintf("记忆正文 %d", n), BodyLoaded: true, ReadingState: "ready", RecallStats: &KnowledgeRecallStats{Count: 0, StartedAt: "2026-11-01"}}
		if n == 44 {
			i.RecallStats.Count = 9
		}
		s.Knowledge.Catalog = append(s.Knowledge.Catalog, i)
	}
	a.reorderKnowledge(s)
	return a, s
}

func TestRecallSortIncludesUndisplayedCatalogAndStableTimeTies(t *testing.T) {
	a, s := recallSortFixture()
	require(t, len(s.Items) == knowledgeBatch, "fixture did not paginate")
	s.Knowledge.SortByRecalls = true
	a.reorderKnowledge(s)
	require(t, !(s.Items[0].ID != "44" || !s.More), "sorted only displayed batch")
	s.ListScroll.Y = 120
	s.Knowledge.SortByRecalls = false
	a.reorderKnowledge(s)
	require(t, !(s.ListScroll.Y != 0 || s.Items[0].Date != "2026-11-27"), "time order or scroll reset failed")
	s.Knowledge.RecallFilter = map[string]bool{"44": true, "40": true}
	a.reorderKnowledge(s)
	require(t, !(len(s.Items) != 2 || s.More), "recall event filter leaked unrelated memories")
}

func TestRecallActivityFiltersExactReceiptsWithoutRunningRetrieval(t *testing.T) {
	a, s := recallSortFixture()
	a.page = "总览"
	event := RecallEvent{ID: "event", AgentID: "codex", Hits: []RecallHit{{Dataset: "dataset", Document: "44"}, {Dataset: "dataset", Document: "40"}}}
	a.overviewState.ActivityLoaded = true
	a.overviewState.Events = []overviewEvent{{Key: "recall-event", Title: "Codex 自动召回", Project: "项目", State: "已完成", Recall: &event}}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.overviewActivities(c, time.Now()) })
	}, 400, 300)
	require(t, !(tt.HasText("查看 2 条记忆")), "redundant recall link line should not appear in V4 overview activity")
	clickProjectUI(t, tt, "Codex 自动召回 · 项目 · 2 条记忆")
	require(t, !(a.page != "知识" || len(s.Items) != 2 || !s.Knowledge.RecallFilter["44"]), "activity failed to locate exact cards")
	for _, i := range s.Items {
		require(t, !(i.ID != "44" && i.ID != "40"), "unrelated card present")
	}
	a.navigate("知识", 0)
	require(t, len(s.Knowledge.RecallFilter) == 0, "temporary recall filter survived normal navigation")
}

func TestRecallActivityReplacesGenericSuccessWithExactReceiptIDs(t *testing.T) {
	rows := []overviewEvent{{Key: "raw", State: "已完成", Record: activityRow{Operation: "recall"}}, {Key: "failure", State: "失败", Record: activityRow{Operation: "recall"}}}
	receipts := []RecallEvent{{ID: "one", AgentID: "a", AgentKind: "codex", Channel: "automatic", Received: "2026-11-18T01:00:00Z", Hits: []RecallHit{{Dataset: "dataset", Document: "44"}}}, {ID: "one", AgentID: "b", AgentKind: "pi", Received: "2026-11-18T01:00:00Z", Hits: []RecallHit{{Dataset: "dataset", Document: "40"}}}}
	merged, _ := mergeRecallActivity(rows, receipts, []Project{{Name: "项目", Dataset: "dataset"}}, 50)
	require(t, len(merged) == 3, "duplicated raw successful calls or dropped failed calls")
	keys := map[string]bool{}
	for _, row := range merged {
		require(t, !(keys[row.Key]), "receipt identities merged")
		keys[row.Key] = true
	}
	require(t, !(keys["raw"]), "request success counted as a delivered recall")
}

func knowledgeTestDoc(id string) Document {
	return Document{ID: id, Dataset: "ds", Name: "记忆 " + id, Created: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), Metadata: map[string]any{"node_set": []any{"session_learnings"}, "session_date": "2026-11-16"}}
}

func TestKnowledgeCatalogVersionWithdrawsOnlyChangedBody(t *testing.T) {
	const endpoint = "http://127.0.0.1:16136"
	a, updates := p1TestApp(t, endpoint, endpoint, p1TempToken(t))
	a.page, a.kind = "知识", "知识"
	s := a.state()
	doc := knowledgeTestDoc("doc")
	doc.Dataset, doc.ContentHash = "ds-1", "old"
	s.Selected = &Item{ID: doc.ID, Dataset: doc.Dataset, Kind: "知识", Document: &doc, BodyLoaded: true, Body: "旧正文"}
	s.Loaded, s.Knowledge.Detail = true, true
	s.Knowledge.CatalogVersion = "v1"
	hash, content := "old", "旧正文"
	bodyStarted := make(chan struct{})
	releaseBody := make(chan struct{})
	t.Cleanup(func() { close(releaseBody) })
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/knowledge/ds-1/doc":
			_ = json.NewEncoder(w).Encode(api.DocumentDetail{CatalogItem: api.CatalogItem{
				DocID: doc.ID, DatasetID: doc.Dataset, ContentHash: hash,
			}, Content: content})
		case "/api/knowledge/ds-1/doc/body":
			close(bodyStarted)
			<-releaseBody
			_ = writeJSON(w, api.DocumentBody{DatasetID: doc.Dataset, DocumentID: doc.ID, Content: content})
		default:
			http.NotFound(w, r)
		}
	})}
	apply := func() {
		t.Helper()
		select {
		case fn := <-updates:
			fn()
		case <-time.After(time.Second):
			t.Fatal("catalog version check did not publish")
		}
	}
	a.verifySelectedKnowledgeVersion(s)
	apply()
	require(t, !(s.Selected == nil || !s.Selected.BodyLoaded || s.Selected.Body != "旧正文"), "catalog-only change unmounted the valid selected body")
	hash, content = "new", "新正文"
	a.verifySelectedKnowledgeVersion(s)
	apply()
	select {
	case <-bodyStarted:
	case <-time.After(time.Second):
		t.Fatal("updated body did not start loading")
	}
	require(t, !(s.Selected == nil || s.Selected.BodyLoaded || s.Selected.Body != ""), "previous version stayed copyable while the new body was loading")
}

func TestScalingP1ProjectKnowledgeCursorV2AndSlidingWindow(t *testing.T) {
	token := p1TestTokenFile(t)
	var sawRecallAgent, sawRecallEvent string
	var mu sync.Mutex

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureKnowledgeCursor, v2FeatureLocalBodyFastpath},
			})
		case "/v1/projects/p1/knowledge":
			q := r.URL.Query()
			mu.Lock()
			if q.Get("recall_agent_id") != "" {
				sawRecallAgent = q.Get("recall_agent_id")
				sawRecallEvent = q.Get("recall_event_id")
			}
			mu.Unlock()
			cursor := q.Get("cursor")
			if cursor == "bad-cursor" {
				w.WriteHeader(http.StatusBadRequest)
				_ = writeJSON(w, map[string]string{"error": "invalid_cursor"})
				return
			}
			pageIdx := 0
			if cursor != "" {
				_, _ = fmt.Sscanf(cursor, "p-%d", &pageIdx)
			}
			items := make([]v2KnowledgeItem, 0, 30)
			for i := 0; i < 30; i++ {
				id := fmt.Sprintf("k-%04d", pageIdx*30+i)
				items = append(items, v2KnowledgeItem{
					DocID:         id,
					DatasetID:     "ds-1",
					ProjectID:     "p1",
					Title:         "记忆 " + id,
					EffectiveDate: "2026-11-21",
					Kind:          "knowledge",
					Category:      "踩坑经验",
					LessonType:    "pitfall",
					PreviewText:   "预览内容 " + id,
					RecallCount:   int64(i),
				})
			}
			nextCursor := ""
			hasMore := pageIdx < 14
			if hasMore {
				nextCursor = fmt.Sprintf("p-%d", pageIdx+1)
			}
			_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
				ProjectID:      "p1",
				DatasetID:      "ds-1",
				CatalogVersion: "v10",
				Sort:           q.Get("sort"),
				TotalFiltered:  450,
				CategoryCounts: map[string]int{"踩坑经验": 300, "项目约定": 150},
				Items:          items,
				NextCursor:     nextCursor,
				HasMore:        hasMore,
			})
		case "/v1/datasets/ds-1/documents/k-0000/body":
			bodyText := "完整正文 k-0000"
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID: "k-0000", DatasetID: "ds-1", Body: &bodyText, Source: "local_fastpath",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	a, updates := p1TestApp(t, control.URL, control.URL, token)
	a.navigate("知识", 0)
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && !s.Reading })

	requiref(t, len(s.Knowledge.Catalog) == 0, "expected empty client Catalog in V2Mode, got %d", len(s.Knowledge.Catalog))
	baseTotal, counts := a.knowledgeCategoryCounts(s)
	requiref(t, !(baseTotal != 450 || counts["踩坑经验"] != 300), "unexpected server category counts: total=%d counts=%v", baseTotal, counts)

	// Seed per-item measurement & scroll state for early items to verify eviction.
	s.Knowledge.Measurements = map[string]knowledgeCardMeasurement{s.Items[0].Key(): {Height: 80}}
	s.Knowledge.Columns = map[string]int{s.Items[0].Key(): 0}
	firstKey := s.Items[0].Key()
	s.Selected = nil // allow eviction of firstKey when window slides past 300

	for page := 1; page < 15; page++ {
		a.appendKnowledgeBatch(s)
		drainReading(t, updates, func() bool { return !s.Knowledge.Appending })
	}
	requiref(t, len(s.Items) == maxActiveListItems, "expected sliding window cap %d, got %d", maxActiveListItems, len(s.Items))
	requiref(t, s.Items[len(s.Items)-1].ID == "k-0449", "expected tail item k-0449, got %s", s.Items[len(s.Items)-1].ID)
	if _, stillMeasured := s.Knowledge.Measurements[firstKey]; stillMeasured {
		t.Fatalf("expected evicted item %s pruned from Measurements", firstKey)
	}

	// Verify 400 invalid_cursor explicitly resets to page 1 in V2Mode (never falling back to legacy).
	s.More = true
	s.Knowledge.NextCursor = "bad-cursor"
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, func() bool {
		return !s.Knowledge.Appending && !s.Loading && len(s.Items) == 30 && s.Items[0].ID == "k-0000"
	})
	requiref(t, !(!s.Knowledge.V2Mode || s.Error != ""), "expected invalid_cursor to reset cleanly to page 1 in V2Mode, v2=%v err=%q", s.Knowledge.V2Mode, s.Error)

	// Verify openRecalledCards sends paired recall_agent_id + recall_event_id.
	a.openRecalledCards(RecallEvent{
		ID:      "ev-99",
		AgentID: "ag-codex",
		Hits:    []RecallHit{{Dataset: "ds-1", Document: "k-0000"}},
	}, "ds-1", "knowledge")
	s = a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading })
	mu.Lock()
	gotAgent, gotEvent := sawRecallAgent, sawRecallEvent
	mu.Unlock()
	requiref(t, !(gotAgent != "ag-codex" || gotEvent != "ev-99"), "expected paired recall_agent_id/recall_event_id, got agent=%q event=%q", gotAgent, gotEvent)
}
