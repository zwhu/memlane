package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestProjectKnowledgeSortingKeepsAuthorizedReaderAndUsesGatewayCounts(t *testing.T) {
	const firstBody = "选中记忆的完整原文"
	const revisedBody = "换版后可读的新正文"
	type pageReply struct {
		status int
		page   api.KnowledgePage
	}
	pageRequests := make(chan url.Values, 4)
	pageReplies := make(chan pageReply, 1)
	bodyRequests := make(chan struct{}, 4)
	bodyReplies := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path == "/v1/knowledge/recall-counts" {
			t.Errorf("reading the project list made an unrelated request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/api/knowledge":
			pageRequests <- r.URL.Query()
			select {
			case result := <-pageReplies:
				if result.status != http.StatusOK {
					w.WriteHeader(result.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "project_page_unavailable"})
					return
				}
				_ = json.NewEncoder(w).Encode(result.page)
			case <-r.Context().Done():
			}
		case "/api/knowledge/ds/a/body":
			bodyRequests <- struct{}{}
			select {
			case body := <-bodyReplies:
				_ = json.NewEncoder(w).Encode(api.DocumentBody{DatasetID: "ds", DocumentID: "a", Content: body})
			case <-r.Context().Done():
			}
		case "/v1/knowledge/recalls":
			if q := r.URL.Query(); q.Get("dataset_id") != "ds" || q.Get("document_id") != "a" {
				t.Errorf("the list re-read a card count instead of using the gateway page: %s", r.URL)
			}
			// The reader can revalidate its own count independently. A failed revalidation cannot erase the catalog receipt.
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(server.CloseClientConnections)
	app := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL),
		Projects: []Project{{ID: "p", Dataset: "ds", Name: "排序验证项目"}},
	}, nil)
	updates := make(chan func(), 32)
	app.Update = func(fn func()) { updates <- fn }
	app.access.Next = time.Now().Add(time.Hour)
	tt := ui.NewTester(app.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})

	checkPageRequest := func(sort, category string) {
		t.Helper()
		select {
		case q := <-pageRequests:
			if q.Get("project_id") != "p" || q.Get("sort") != sort || q.Get("category") != category || q.Get("cursor") != "" {
				t.Fatalf("wrong first-page query for sort=%q category=%q: %v", sort, category, q)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("gateway did not receive project list request with sort=%q category=%q", sort, category)
		}
	}
	waitForBodyRequest := func() {
		t.Helper()
		select {
		case <-bodyRequests:
		case <-time.After(5 * time.Second):
			t.Fatal("gateway did not receive the selected document body request")
		}
	}
	clickProjectUI(t, tt, "排序验证项目")
	checkPageRequest("date", "")
	s := app.state()
	if !tt.HasText("正在读取记忆…") || tt.HasText("此项目暂无记忆") || tt.HasText("召回 0") || s.Selected != nil {
		t.Fatalf("the first frame claimed a result without a gateway response: %v", tt.Texts())
	}
	pageReplies <- pageReply{status: http.StatusServiceUnavailable}
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	if !tt.HasText("重试读取记忆") || tt.HasText("此项目暂无记忆") || tt.HasText("召回 0") || len(s.Items) != 0 || s.Selected != nil {
		t.Fatalf("a failed first page was presented as an empty catalog or a count: %v", tt.Texts())
	}

	a := api.CatalogItem{DocID: "a", DatasetID: "ds", Kind: "knowledge", DocLabel: "近期约定", Title: "近期约定", Category: "踩坑经验", ContentHash: "original-hash", RecallCount: 0}
	b := api.CatalogItem{DocID: "b", DatasetID: "ds", Kind: "knowledge", DocLabel: "早期约定", Title: "早期约定", Category: "项目约定", ContentHash: "older-hash", RecallCount: 5}
	replyPage := func(version string, items ...api.CatalogItem) {
		t.Helper()
		pageReplies <- pageReply{status: http.StatusOK, page: api.KnowledgePage{
			ProjectID: "p", DatasetID: "ds", CatalogVersion: version, Items: items, TotalFiltered: len(items),
			CategoryCounts: map[string]int{"踩坑经验": 1, "项目约定": 1},
		}}
	}
	assertRows := func(want ...string) {
		t.Helper()
		var ids []string
		for _, row := range s.Items {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("rendered list order=%v, want %v", ids, want)
		}
	}
	clickProjectUI(t, tt, "重试读取记忆")
	checkPageRequest("date", "")
	replyPage("initial", a, b)
	drainReading(t, updates, func() bool { return s.Loaded })
	waitForBodyRequest()
	bodyReplies <- firstBody
	drainReading(t, updates, func() bool { return !s.Reading })
	tt.Frame()
	assertRows("a", "b")
	label, tip := knowledgeCardRecall(s.Items[0])
	if label != "召回 0" || strings.Contains(tip, "自 ") || !strings.Contains(tip, "已记录的检索命中次数") ||
		!tt.HasText("召回 0") || !tt.HasText("召回 5") || !tt.HasText(firstBody) {
		t.Fatalf("confirmed zero or initial reading differs from the gateway response: label=%q tooltip=%q texts=%v", label, tip, tt.Texts())
	}
	entranceRun, bodyFade := s.Knowledge.ListEnter, app.motionRuns.docBodyFade

	clickProjectUI(t, tt, "记忆排序")
	clickProjectUI(t, tt, "按召回次数")
	checkPageRequest("recall", "")
	if !tt.HasText(firstBody) {
		t.Fatal("starting a new sort hid the selected body while the previous revision was still authorized")
	}
	b.RecallCount = 9
	replyPage("reordered", b, a)
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	assertRows("b", "a")
	if s.Selected == nil || s.Selected.ID != "a" || s.Reading || !tt.HasText(firstBody) || !tt.HasText("召回 9") || tt.HasText("召回 5") ||
		s.Knowledge.ListEnter != entranceRun || app.motionRuns.docBodyFade != bodyFade {
		t.Fatalf("reordering replaced the selected body, replayed its entrance, or retained a stale count: %v", tt.Texts())
	}

	clickProjectUI(t, tt, "记忆分类筛选")
	clickProjectUI(t, tt, "踩坑经验 (1)")
	checkPageRequest("recall", "踩坑经验")
	a.ContentHash, a.RecallCount = "revised-hash", 7
	replyPage("revised", a)
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	assertRows("a")
	if tt.HasText(firstBody) || !s.Reading || s.Selected == nil || s.Selected.BodyLoaded || !tt.HasText("召回 7") {
		t.Fatalf("changed revision kept stale content or hid the new row's count: %v", tt.Texts())
	}
	waitForBodyRequest()
	bodyReplies <- revisedBody
	drainReading(t, updates, func() bool { return !s.Reading })
	tt.Frame()
	if !tt.HasText(revisedBody) {
		t.Fatalf("replacement body did not become readable: %v", tt.Texts())
	}
	fixtureImage(t, tt, "recall-sorted-three-pane")

	clickProjectUI(t, tt, "记忆分类筛选")
	clickProjectUI(t, tt, "全部 (2)")
	checkPageRequest("recall", "")
	pageReplies <- pageReply{status: http.StatusForbidden}
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	if tt.HasText(revisedBody) || tt.HasText("召回 7") || tt.HasText("此项目暂无记忆") || s.Selected != nil {
		t.Fatalf("permission denial left the old reply on screen or was presented as empty data: %v", tt.Texts())
	}
}
