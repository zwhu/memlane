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
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/projects/p/knowledge":
			q := r.URL.Query()
			if q.Get("limit") != "30" {
				t.Error("knowledge pages must request a bounded result", q)
			}
			start, err := strconv.Atoi(q.Get("cursor"))
			if q.Has("cursor") && err != nil {
				t.Error("invalid cursor", q)
			}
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
			json.NewEncoder(w).Encode(resp)
		default:
			if r.URL.Path == "/v1/datasets/dataset/documents/1/body" {
				body := preview
				json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: "1", DatasetID: "dataset", Body: &body})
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
	if len(s.Items) != 30 || s.Knowledge.TotalFiltered != 85 || len(s.Knowledge.Catalog) != 0 || !s.More {
		t.Fatalf("first batch=%d total=%d more=%v", len(s.Items), s.Knowledge.TotalFiltered, s.More)
	}
	first := s.Items[0].Key()
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, ready)
	if len(s.Items) != 60 || s.ListScroll.Y != 80 || s.Items[0].Key() != first {
		t.Fatal("append replaced batch or lost scroll")
	}
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, ready)
	seen := map[string]bool{}
	for _, i := range s.Items {
		if seen[i.Key()] || !documentKnowledge(*i.Document) {
			t.Fatal("duplicate or raw material in feed")
		}
		seen[i.Key()] = true
	}
	if len(seen) != 85 || s.More {
		t.Fatal("final batch incomplete")
	}
	a.loadKnowledgeFeed(s)
	drainReading(t, updates, ready)
	if len(s.Items) != 30 || s.Knowledge.TotalFiltered != 85 || !s.More || s.Items[0].Key() != first || s.ListScroll.Y != 80 || s.Items[0].Preview != preview {
		t.Fatal("refresh lost content, range or position")
	}
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected == nil || knowledgeCardBody(*s.Selected) != preview {
		t.Fatalf("selected detail did not retain its official body: selected=%+v error=%q", s.Selected, s.Error)
	}
	// Official denial must remove full text and copy eligibility.
	a.InvalidateReading("dataset")
	for _, i := range s.Items {
		if i.BodyLoaded || i.Preview != "" || knowledgeCardBody(i) != "" {
			t.Fatal("revoked content retained")
		}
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
			if tt.HasText(obsolete) {
				t.Fatalf("obsolete control %s", obsolete)
			}
		}
		clickProjectUI(t, tt, "复制正文")
		if tt.Clipboard() != knowledgeCardBody(s.Items[0]) {
			t.Fatal("copy did not use complete visible statement")
		}
		if _, ok := tt.Find("记忆列表"); !ok {
			t.Fatal("three-pane list missing")
		}
		if a.page != "知识" || a.kind != "知识" {
			t.Fatal("copy navigated away")
		}
		s.ListScroll.Y = min(float32(100), s.ListScroll.MaxY)
		tt.Frame()
		beforeScroll := s.ListScroll.Y
		clickProjectUI(t, tt, knowledgeCardBody(s.Items[4]))
		if s.Selected == nil || s.Selected.ID != "4" || s.ListScroll.Y != beforeScroll {
			t.Fatalf("selecting visible item changed feed scroll: sel=%v scroll=%v before=%v", s.Selected, s.ListScroll.Y, beforeScroll)
		}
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
		json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{Items: []v2KnowledgeItem{{DocID: "old", DatasetID: "dataset"}}})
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
	if s.Loaded || len(s.Items) != 0 {
		t.Fatal("late old-project catalog applied")
	}
}

func TestKnowledgeThreePaneInlineDetailAndDarkAppearance(t *testing.T) {
	a := projectUIFixture()
	s := a.state()
	s.Items[0].Document.Name = ""
	s.Items[0].Body = "第一句正文。第二句正文，不能当成另一个标题。"
	s.Selected = &s.Items[0]
	for _, dark := range []bool{false, true} {
		tt := ui.NewTester(a.View, 1200, 820)
		tt.SetDark(dark)
		tt.Frame()
		if !tt.HasText("第一句正文。第二句正文，不能当成另一个标题。") || tt.HasText("展开完整标题") || tt.HasText("记忆详情弹框") {
			t.Fatalf("three-pane detail wrong (dark=%v)", dark)
		}
		if tok.Dark != dark {
			t.Fatalf("V4 tokens did not follow dark=%v", dark)
		}
	}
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
	if !tt.HasText("水合完成条目 0 正文") || !tt.HasText("水合完成条目 4 正文") {
		t.Fatal("hydrated bodies missing in three-pane list")
	}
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
	if !ok {
		t.Fatal("existing row missing")
	}
	for n := 5; n < 10; n++ {
		s.Items = append(s.Items, Item{ID: fmt.Sprint(n), Dataset: "ds", Kind: "知识", ReadingState: "pending"})
	}
	tt.Frame()
	after, _ := tt.Find(knowledgeCardBody(s.Items[0]))
	if after != before {
		t.Fatalf("pending append moved an existing row: %+v -> %+v", before, after)
	}
	for n := 5; n < 10; n++ {
		s.Items[n].Body = fmt.Sprintf("条目%d 新批次完成。", n)
		s.Items[n].BodyLoaded = true
		s.Items[n].ReadingState = "ready"
	}
	tt.Frame()
	final, _ := tt.Find(knowledgeCardBody(s.Items[0]))
	if final != before {
		t.Fatalf("completed append moved an existing row: %+v -> %+v", before, final)
	}
}

func TestKnowledgeCardRecallsUseExistingReceiptsAndDistinguishUnknown(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.Path != "/v1/knowledge/recalls" {
			t.Error("card statistics invoked a write or retrieval")
		}
		if r.URL.Query().Get("document_id") == "failed" {
			w.WriteHeader(503)
			return
		}
		count := int64(7)
		if r.URL.Query().Get("document_id") == "zero" {
			count = 0
		}
		json.NewEncoder(w).Encode(KnowledgeRecallStats{Count: count, StartedAt: "2026-11-14T02:00:00Z"})
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "manager.token")
	if err := os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600); err != nil {
		t.Fatal(err)
	}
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
			if tip != "已记录的检索命中次数尚未读到，请稍后重试。" {
				t.Fatal("missing default-value explanation")
			}
		} else {
			wantTip := "已记录的检索命中次数（仅统计已落账的 Agent 检索命中，人工阅读不计入；统计写入失败不阻断召回）。自 " + displayDate("2026-11-14T02:00:00Z") + " 起记录，旧历史不补算。"
			if tip != wantTip {
				t.Fatalf("card %d: tooltip lost full specification: got %q want %q", n, tip, wantTip)
			}
		}
		if label != want {
			t.Fatalf("card %d: %s, want %s", n, label, want)
		}
	}
	a.loadKnowledgeCardRecalls(s)
	if calls.Load() != 3 {
		t.Fatal("repaint retried every statistic")
	}
	s.Items = append(s.Items, Item{ID: "new-card", Dataset: "ds", Kind: "知识"})
	a.loadKnowledgeCardRecalls(s)
	drainReading(t, updates, func() bool { return s.Knowledge.RecallPending == 0 })
	if calls.Load() != 4 {
		t.Fatal("new batch reloaded previously checked statistics")
	}
	a.InvalidateReading("ds")
	if s.Items[0].RecallStats != nil {
		t.Fatal("invalidated card retained statistics")
	}
}

func TestCatalogCountRefreshMaintainsCurrentRecallSort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/knowledge/recall-counts" {
			t.Error("unexpected endpoint", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"started_at": "2026-11-14T02:00:00Z", "items": []map[string]any{{"document_id": "a", "count": 6}, {"document_id": "b", "count": 7}}})
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600)
	a := New(Config{Projects: []Project{{ID: "p", Dataset: "ds"}}, ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.page, a.kind = "知识", "知识"
	a.syncReadingIdentity()
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	s.Loaded = true
	s.Knowledge.SortByRecalls = true
	s.Knowledge.Catalog = []Item{{ID: "a", Dataset: "ds", Kind: "知识", Body: "retained a", BodyLoaded: true, RecallStats: &KnowledgeRecallStats{Count: 6}}, {ID: "b", Dataset: "ds", Kind: "知识", Body: "retained b", BodyLoaded: true, RecallStats: &KnowledgeRecallStats{Count: 5}}}
	s.Items = append([]Item(nil), s.Knowledge.Catalog...)
	a.loadKnowledgeCatalogRecalls(s)
	drainReading(t, updates, func() bool { return s.Knowledge.RecallPending == 0 })
	if s.Items[0].ID != "b" || s.Knowledge.Catalog[0].ID != "b" || s.Items[1].Body != "retained a" {
		t.Fatal("refreshed order/body lost", s.Items)
	}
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
	if label != "召回 4" {
		t.Fatalf("got label %q, want %q", label, "召回 4")
	}
	for _, want := range []string{
		"已记录的检索命中次数",
		"仅统计已落账的 Agent 检索命中",
		"人工阅读不计入",
		"自 " + displayDate("2026-11-14T02:00:00Z") + " 起记录",
		"最近命中：" + displayDate("2026-11-21T08:30:00Z"),
	} {
		if !strings.Contains(tip, want) {
			t.Fatalf("tooltip %q missing %q", tip, want)
		}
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
				ServerUnread: true, ServerUnreadKnown: true,
				RecallStats: &KnowledgeRecallStats{Count: 4, StartedAt: "2026-11-14T00:00:00Z", LastRecalledAt: "2026-11-21T09:15:00Z"},
			},
			{
				ID: docZero.ID, Dataset: "ds", Kind: "知识",
				Title: docZero.Name, Date: docZero.Created, Document: &docZero,
				BodyLoaded: true, Body: "即使出现极长分类标签，分类胶囊也会在左半区内优雅省略，绝不把右侧日期挤出边界。",
				ServerUnread: true, ServerUnreadKnown: true,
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
			if !ok {
				t.Fatal("list pane header missing")
			}
			paneRight := paneRect.X + paneRect.W

			recallRect, ok := tt.Find("召回 4")
			if !ok {
				t.Fatal("compact recall label '召回 4' missing")
			}
			dateHitRect, ok := tt.Find("2026-11-21")
			if !ok {
				t.Fatal("date '2026-11-21' missing")
			}
			dateLongRect, ok := tt.Find("2026-11-20")
			if !ok {
				t.Fatal("date '2026-11-20' missing for extra-long category card")
			}
			catRect, ok := tt.Find("代码位置与关联")
			if !ok {
				t.Fatal("category chip '代码位置与关联' missing")
			}
			sortRect, ok := tt.Find("按召回次数")
			if !ok {
				t.Fatal("short sort label '按召回次数' missing")
			}

			if dateHitRect.W < 55 {
				t.Fatalf("date '2026-11-21' unexpectedly narrow/truncated: %+v", dateHitRect)
			}
			if dateHitRect.X+dateHitRect.W > paneRight+0.5 {
				t.Fatalf("date '2026-11-21' overflowed list pane right edge %.1f: %+v", paneRight, dateHitRect)
			}
			if dateLongRect.W < 55 || dateLongRect.X+dateLongRect.W > paneRight+0.5 {
				t.Fatalf("date '2026-11-20' clipped or overflowed with long category (paneRight=%.1f): %+v", paneRight, dateLongRect)
			}
			if recallRect.X+recallRect.W > dateHitRect.X-4 {
				t.Fatalf("recall chip %+v squeezed/overlapped date %+v", recallRect, dateHitRect)
			}
			if catRect.X+catRect.W > dateHitRect.X-4 {
				t.Fatalf("category chip %+v squeezed/overlapped date %+v", catRect, dateHitRect)
			}
			if sortRect.X+sortRect.W > paneRight+0.5 {
				t.Fatalf("sort dropdown %+v overflowed list pane right edge %.1f", sortRect, paneRight)
			}

			// Verify filter toolbar still keeps sort trigger inside pane even with longest category selected.
			a.state().Knowledge.CategoryFilter = "代码位置与关联"
			a.reorderKnowledge(a.state())
			tt.Frame()
			sortBtnRect, ok := tt.Find("记忆排序")
			if !ok {
				t.Fatal("sort dropdown button missing after selecting long category")
			}
			if sortBtnRect.X+sortBtnRect.W > paneRight+0.5 {
				t.Fatalf("sort dropdown button %+v overflowed paneRight %.1f with long category filter", sortBtnRect, paneRight)
			}
		})
	}
}

func TestKnowledgeRecallOfficialIdentityAndDisplay(t *testing.T) {
	token := filepath.Join(t.TempDir(), "control.token")
	if err := os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/knowledge/recalls" || r.URL.Query().Get("dataset_id") != "dataset" || r.URL.Query().Get("document_id") != "document" || r.Header.Get("Authorization") != "Bearer aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Error("wrong stats identity")
		}
		json.NewEncoder(w).Encode(KnowledgeRecallStats{Count: 7, StartedAt: "2026-11-14T02:00:00Z"})
	}))
	defer server.Close()
	i := Item{Dataset: "dataset", ID: "document", Kind: "知识"}
	stats, err := (ProjectControlClient{Config: ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}).knowledgeRecall(context.Background(), i)
	if err != nil {
		t.Fatal(err)
	}
	i.RecallStats = stats
	tt := ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	if !tt.HasText("召回 7") {
		t.Fatal("count absent")
	}
	if _, tip := knowledgeCardRecall(i); tip == "" || tip == "召回 7" {
		t.Fatalf("full tooltip absent: %q", tip)
	}
	i.RecallStats = nil
	tt = ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	if !tt.HasText("召回 —") {
		t.Fatal("unknown count displayed as zero")
	}
	i.Kind = "原始记录"
	tt = ui.NewTester(func(c *ui.Context) { knowledgeRecallLabel(c, i) }, 500, 100)
	if tt.HasText("召回 —") {
		t.Fatal("raw records counted as knowledge")
	}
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
	if len(s.Items) != knowledgeBatch {
		t.Fatal("fixture did not paginate")
	}
	s.Knowledge.SortByRecalls = true
	a.reorderKnowledge(s)
	if s.Items[0].ID != "44" || !s.More {
		t.Fatal("sorted only displayed batch")
	}
	s.ListScroll.Y = 120
	s.Knowledge.SortByRecalls = false
	a.reorderKnowledge(s)
	if s.ListScroll.Y != 0 || s.Items[0].Date != "2026-11-27" {
		t.Fatal("time order or scroll reset failed")
	}
	s.Knowledge.RecallFilter = map[string]bool{"44": true, "40": true}
	a.reorderKnowledge(s)
	if len(s.Items) != 2 || s.More {
		t.Fatal("recall event filter leaked unrelated memories")
	}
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
	if tt.HasText("查看 2 条记忆") {
		t.Fatal("redundant recall link line should not appear in V4 overview activity")
	}
	clickProjectUI(t, tt, "Codex 自动召回 · 项目 · 2 条记忆")
	if a.page != "知识" || len(s.Items) != 2 || !s.Knowledge.RecallFilter["44"] {
		t.Fatal("activity failed to locate exact cards")
	}
	for _, i := range s.Items {
		if i.ID != "44" && i.ID != "40" {
			t.Fatal("unrelated card present")
		}
	}
	a.navigate("知识", 0)
	if len(s.Knowledge.RecallFilter) != 0 {
		t.Fatal("temporary recall filter survived normal navigation")
	}
}

func TestRecallActivityReplacesGenericSuccessWithExactReceiptIDs(t *testing.T) {
	rows := []overviewEvent{{Key: "raw", State: "已完成", Record: activityRow{Operation: "recall"}}, {Key: "failure", State: "失败", Record: activityRow{Operation: "recall"}}}
	receipts := []RecallEvent{{ID: "one", AgentID: "a", AgentKind: "codex", Channel: "automatic", Received: "2026-11-18T01:00:00Z", Hits: []RecallHit{{Dataset: "dataset", Document: "44"}}}, {ID: "one", AgentID: "b", AgentKind: "pi", Received: "2026-11-18T01:00:00Z", Hits: []RecallHit{{Dataset: "dataset", Document: "40"}}}}
	merged, _ := mergeRecallActivity(rows, receipts, []Project{{Name: "项目", Dataset: "dataset"}}, 50)
	if len(merged) != 3 {
		t.Fatal("duplicated raw successful calls or dropped failed calls")
	}
	keys := map[string]bool{}
	for _, row := range merged {
		if keys[row.Key] {
			t.Fatal("receipt identities merged")
		}
		keys[row.Key] = true
	}
	if keys["raw"] {
		t.Fatal("request success counted as a delivered recall")
	}
}

func TestKnowledgeSortAndRecallBadgeUI(t *testing.T) {
	a, s := recallSortFixture()
	d0 := lessonDocument()
	d0.ID = "44"
	d0.Metadata = map[string]any{"node_set": []any{"session_learnings"}, "lesson_type": "pitfall"}
	for n := range s.Knowledge.Catalog {
		if s.Knowledge.Catalog[n].ID == "44" {
			s.Knowledge.Catalog[n].Document = &d0
		}
	}
	a.reorderKnowledge(s)
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.knowledgePage(c, s) }) }, 1200, 820)
	clickProjectUI(t, tt, "记忆排序")
	clickProjectUI(t, tt, "按召回次数")
	if s.Items[0].ID != "44" || !tt.HasText("召回 9") {
		t.Fatal("sort selection did not reorder actual list")
	}
	clickProjectUI(t, tt, "记忆分类筛选")
	clickProjectUI(t, tt, "踩坑经验 (1)")
	if len(s.Items) != 1 || s.Items[0].ID != "44" {
		t.Fatalf("category filter failed: len=%d", len(s.Items))
	}
	fixtureImage(t, tt, "recall-sorted-three-pane")
}

func unreadDoc(id string) Document {
	return Document{ID: id, Dataset: "ds", Name: "记忆 " + id, Created: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), Metadata: map[string]any{"node_set": []any{"session_learnings"}, "session_date": "2026-11-16"}}
}

func TestKnowledgeUnreadServerStateAndHumanOpen(t *testing.T) {
	const endpoint = "http://127.0.0.1:16132"
	a, updates := p1TestApp(t, endpoint, endpoint, p1TempToken(t))
	project := a.access.Directory.Projects[0]
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/reading-state/mark-read" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(api.MarkReadResponse{ReadingStateView: api.ReadingStateView{UnreadCount: 0, StateRev: 2}})
	})}
	q := a.projectQueueStateFor(project)
	applyServerUnreadSnapshot(q, 1, 1, false)
	q.InboxFailed = 2
	d := unreadDoc("doc")
	d.Dataset = project.Dataset
	i := Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Document: &d, BodyLoaded: true, ServerUnreadKnown: true, ServerUnread: true}
	a.publishOverviewTitle(i)
	if !a.itemIsUnread(i) || q.UnreadCount() != 1 {
		t.Fatal("a background publication marked full content as read")
	}
	i.BodyTruncated = true
	a.markKnowledgeRead(i)
	if !a.itemIsUnread(i) || q.UnreadCount() != 1 {
		t.Fatal("truncated content was marked as read")
	}
	i.BodyTruncated = false
	a.markKnowledgeRead(i)
	a.waitKnowledgeReadFlush()
	drainReading(t, updates, func() bool { return q.ServerUnreadStateRev == 2 })
	if a.itemIsUnread(i) || q.UnreadCount() != 0 || q.InboxFailed != 2 {
		t.Fatal("human open did not clear only the unread knowledge")
	}
}

func TestKnowledgeCatalogVersionWithdrawsOnlyChangedBody(t *testing.T) {
	const endpoint = "http://127.0.0.1:16136"
	a, updates := p1TestApp(t, endpoint, endpoint, p1TempToken(t))
	a.page, a.kind = "知识", "知识"
	s := a.state()
	doc := unreadDoc("doc")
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
			_ = json.NewEncoder(w).Encode(api.DocumentBody{DatasetID: doc.Dataset, DocumentID: doc.ID, Content: content})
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
	a.handleKnowledgeCatalogVersionChanged("p1", doc.Dataset, "v2")
	apply()
	if !s.Knowledge.NewCatalogAvailable || s.Selected == nil || !s.Selected.BodyLoaded || s.Selected.Body != "旧正文" {
		t.Fatal("catalog-only change unmounted the valid selected body")
	}
	hash, content = "new", "新正文"
	a.handleKnowledgeCatalogVersionChanged("p1", doc.Dataset, "v3")
	apply()
	select {
	case <-bodyStarted:
	case <-time.After(time.Second):
		t.Fatal("updated body did not start loading")
	}
	if s.Selected == nil || s.Selected.BodyLoaded || s.Selected.Body != "" {
		t.Fatal("previous version stayed copyable while the new body was loading")
	}
}

func TestMarkKnowledgeReadAsyncCoalescedThroughGateway(t *testing.T) {
	const url = "http://127.0.0.1:16141"
	a, updates := p1TestApp(t, url, url, p1TempToken(t))
	project := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(project)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	batches := make(chan []string, 3)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/reading-state/mark-read" {
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var req api.MarkReadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		batches <- req.DocIDs
		_ = json.NewEncoder(w).Encode(api.MarkReadResponse{ReadingStateView: api.ReadingStateView{StateRev: int64(calls.Load())}})
	})}
	mark := func(id string, loaded, truncated bool) {
		doc := unreadDoc(id)
		a.markKnowledgeRead(Item{ID: id, Dataset: project.Dataset, Kind: "知识", Document: &doc, BodyLoaded: loaded, BodyTruncated: truncated})
	}
	mark("unloaded", false, false)
	mark("truncated", true, true)
	if len(q.ReadIDs) != 0 {
		t.Fatal("partial body changed unread state")
	}
	mark("first", true, false)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("mark-read did not start")
	}
	mark("second", true, false)
	mark("third", true, false)
	if !q.ReadIDs["third"] {
		t.Fatal("optimistic update did not happen on the UI thread")
	}
	close(release)
	a.waitKnowledgeReadFlush()
	for len(updates) > 0 {
		(<-updates)()
	}
	first, second := <-batches, <-batches
	if calls.Load() != 2 || len(first) != 1 || len(second) != 2 || q.ServerUnreadStateRev != 2 {
		t.Fatalf("unexpected batches %v %v, revision %d", first, second, q.ServerUnreadStateRev)
	}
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
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_cursor"})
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
				UnreadCount:    5,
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

	if len(s.Knowledge.Catalog) != 0 {
		t.Fatalf("expected empty client Catalog in V2Mode, got %d", len(s.Knowledge.Catalog))
	}
	baseTotal, counts := a.knowledgeCategoryCounts(s)
	if baseTotal != 450 || counts["踩坑经验"] != 300 {
		t.Fatalf("unexpected server category counts: total=%d counts=%v", baseTotal, counts)
	}

	// Seed per-item measurement & scroll state for early items to verify eviction.
	s.Knowledge.Measurements = map[string]knowledgeCardMeasurement{s.Items[0].Key(): {Height: 80}}
	s.Knowledge.Columns = map[string]int{s.Items[0].Key(): 0}
	firstKey := s.Items[0].Key()
	s.Selected = nil // allow eviction of firstKey when window slides past 300

	for page := 1; page < 15; page++ {
		a.appendKnowledgeBatch(s)
		drainReading(t, updates, func() bool { return !s.Knowledge.Appending })
	}
	if len(s.Items) != maxActiveListItems {
		t.Fatalf("expected sliding window cap %d, got %d", maxActiveListItems, len(s.Items))
	}
	if s.Items[len(s.Items)-1].ID != "k-0449" {
		t.Fatalf("expected tail item k-0449, got %s", s.Items[len(s.Items)-1].ID)
	}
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
	if !s.Knowledge.V2Mode || s.Error != "" {
		t.Fatalf("expected invalid_cursor to reset cleanly to page 1 in V2Mode, v2=%v err=%q", s.Knowledge.V2Mode, s.Error)
	}

	// Verify openRecalledCards sends paired recall_agent_id + recall_event_id.
	a.openRecalledCards(RecallEvent{
		ID:      "ev-99",
		AgentID: "ag-codex",
		Hits:    []RecallHit{{Dataset: "ds-1", Document: "k-0000"}},
	}, "ds-1")
	s = a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading })
	mu.Lock()
	gotAgent, gotEvent := sawRecallAgent, sawRecallEvent
	mu.Unlock()
	if gotAgent != "ag-codex" || gotEvent != "ev-99" {
		t.Fatalf("expected paired recall_agent_id/recall_event_id, got agent=%q event=%q", gotAgent, gotEvent)
	}
}

// TestReviewFixReadingStateBatch200StateRevAndNoLegacyFile verifies GO-P0-03 / GO-P1-02:
// 1. mark-read batches strictly cap at <=200 doc_ids per POST.
// 2. Out-of-order state_rev and unread_count_known=false never regress unread count.
// 3. FlushPendingState drains pending async mark-read writes within bounded timeout.
func TestReviewFixReadingStateBatch200StateRevAndNoLegacyFile(t *testing.T) {

	var mu sync.Mutex
	var batchSizes []int
	var callIdx int

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureReadingState},
			})
		case "/v1/reading-state/mark-read":
			var req v2ReadingStateMarkReadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			batchSizes = append(batchSizes, len(req.DocIDs))
			callIdx++
			cur := callIdx
			mu.Unlock()
			if len(req.DocIDs) > 200 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "batch_too_large"})
				return
			}
			// Simulate: chunk 1 -> rev=10 count=55 known=true;
			// chunk 2 -> rev=11 count=0 known=false (unsynced catalog must not clobber!);
			// chunk 3 -> stale rev=5 count=99 known=true (must be ignored!).
			resp := v2ReadingStateMarkReadResponse{ScopeHash: "sh-1", Marked: len(req.DocIDs)}
			switch cur {
			case 1:
				resp.UnreadCount = 55
				resp.UnreadCountKnown = boolPtr(true)
				resp.StateRev = 10
			case 2:
				resp.UnreadCount = 0
				resp.UnreadCountKnown = boolPtr(false)
				resp.StateRev = 11
			default:
				resp.UnreadCount = 99
				resp.UnreadCountKnown = boolPtr(true)
				resp.StateRev = 5
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.ServerUnreadKnown = true
	q.ServerUnreadCount = 300
	ids := make([]string, 255)
	for n := range ids {
		ids[n] = fmt.Sprintf("doc-%03d", n)
	}
	a.enqueueKnowledgeReadMarks(ids, q, p)

	a.FlushPendingState(2 * time.Second)
	for {
		select {
		case fn := <-updates:
			fn()
		default:
			goto afterFirst
		}
	}
afterFirst:
	mu.Lock()
	sizes := append([]int(nil), batchSizes...)
	mu.Unlock()
	if len(sizes) != 2 || sizes[0] != 200 || sizes[1] != 55 {
		t.Fatalf("expected chunked batch sizes [200 55], got %v", sizes)
	}
	// Chunk 2 returned unread_count_known=false so count must remain 300 (not clobbered to 0) and rev=11!
	if q.ServerUnreadStateRev != 11 || q.ServerUnreadCount != 300 {
		t.Fatalf("unread_count_known=false clobbered count: rev=%d count=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}

	// Send a third mark-read that receives stale state_rev=5 with count=99 -> must NOT overwrite rev=11!
	a.enqueueKnowledgeReadMark("doc-extra", q, p)
	a.FlushPendingState(2 * time.Second)
	for {
		select {
		case fn := <-updates:
			fn()
		default:
			goto afterSecond
		}
	}
afterSecond:
	if q.ServerUnreadStateRev != 11 || q.ServerUnreadCount != 300 {
		t.Fatalf("stale state_rev=5 regressed unread state: rev=%d count=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}
}

// TestReviewFixR2UnreadStateRevMonotonicFlushAndMarkAllRace verifies R2-GO-P1-02, R2-GO-P1-03, R2-GO-P1-08:
// 1. GET snapshots with stale unread_state_rev cannot overwrite newer ServerUnreadCount.
// 2. FlushPendingState returns error when mark-read or cold-store write fails.
// 3. Concurrent clearProjectNotificationsAsync runs cleanly with knowledge writer serialization.
func TestReviewFixR2UnreadStateRevMonotonicFlushAndMarkAllRace(t *testing.T) {

	var markFail atomic.Bool
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureReadingState, v2FeatureMessageSummary},
			})
		case "/v1/reading-state/mark-read":
			if markFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "boom"})
				return
			}
			_ = json.NewEncoder(w).Encode(v2ReadingStateMarkReadResponse{ScopeHash: "sh", Marked: 1, UnreadCount: 2, StateRev: 10})
		case "/v1/reading-state/mark-all-read":
			_ = json.NewEncoder(w).Encode(v2ReadingStateMarkAllReadResponse{ScopeHash: "sh", UnreadCount: 0, StateRev: 11})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)

	// 1. Monotonic unread_state_rev snapshot protection.
	if !applyServerUnreadSnapshot(q, 5, 10, false) || q.ServerUnreadCount != 5 || q.ServerUnreadStateRev != 10 {
		t.Fatalf("expected rev=10 count=5 applied, got rev=%d cnt=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}
	if applyServerUnreadSnapshot(q, 99, 8, false) || q.ServerUnreadCount != 5 {
		t.Fatalf("stale rev=8 overwrote count: rev=%d cnt=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}
	if applyServerUnreadSnapshot(q, 88, 0, false) || q.ServerUnreadCount != 5 {
		t.Fatalf("rev=0 snapshot overwrote tracked rev=10: rev=%d cnt=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}
	if applyServerUnreadSnapshot(q, 4, 10, true) || q.ServerUnreadCount != 5 {
		t.Fatalf("same-rev snapshot while writer pending overwrote count: rev=%d cnt=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}
	if !applyServerUnreadSnapshot(q, 3, 12, false) || q.ServerUnreadCount != 3 || q.ServerUnreadStateRev != 12 {
		t.Fatalf("newer rev=12 failed to apply: rev=%d cnt=%d", q.ServerUnreadStateRev, q.ServerUnreadCount)
	}

	// 2. FlushPendingState returns error on unsaved mark-read failure, and retries cleanly on next flush.
	markFail.Store(true)
	a.enqueueKnowledgeReadMark("doc-fail", q, p)
	if err := a.FlushPendingState(2 * time.Second); err == nil {
		t.Fatalf("FlushPendingState must return error when mark-read failed")
	}
	markFail.Store(false)
	if err := a.FlushPendingState(2 * time.Second); err != nil {
		t.Fatalf("FlushPendingState retry after recovery must succeed, got %v", err)
	}

	// 3. Double-click concurrent clearProjectNotificationsAsync under -race.
	// Flush waits for writes, but their UI updates can still be buffered.
	for len(updates) > 0 {
		(<-updates)()
	}
	q.Loaded = true
	version := q.StateVersion
	a.clearProjectNotificationsAsync(q, p)
	a.clearProjectNotificationsAsync(q, p)
	drainReading(t, updates, func() bool { return q.StateVersion >= version+2 })
	if q.UnreadState.Error != "" {
		t.Fatalf("concurrent clearProjectNotificationsAsync failed: read=%q", q.UnreadState.Error)
	}
}

func TestReviewFixR4MarkAllReceiptPreservesSameRevisionUnread(t *testing.T) {
	t.Parallel()
	a := &App{}
	q := &ProjectQueueState{UnreadState: UnreadState{ServerUnreadStateRev: 5}}
	before := q.ServerUnreadSnapshot
	if !applyServerUnreadSnapshot(q, 1, 5, false) {
		t.Fatal("expected same-revision unread snapshot to be accepted")
	}
	q.UnreadPreview = []Item{{ID: "late"}}

	a.applyMarkAllReadReceipt(q, "ds-1", api.MarkReadResponse{ReadingStateView: api.ReadingStateView{StateRev: 5}}, before, q.KnowledgeCatalogVersion)
	if q.ServerUnreadCount != 1 || len(q.UnreadPreview) != 1 || q.UnreadPreview[0].ID != "late" {
		t.Fatal("delayed mark-all cleared a new unread at the same reading revision")
	}
}
