package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestProjectMemoryEntryKeepsNavigationAndRevealsBodyBeforeRecallStats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reduce bool
	}{
		{name: "light"},
		{name: "dark-reduce-motion", reduce: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstPage := make(chan struct{})
			body := make(chan struct{})
			stats := make(chan struct{})
			lateStarted, lateRelease := make(chan struct{}), make(chan struct{})
			rereadStarted, rereadRelease := make(chan struct{}), make(chan struct{})
			var retry atomic.Int32
			var projectEmptied, holdReread atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wait := func(ch <-chan struct{}) bool {
					select {
					case <-r.Context().Done():
						return false
					case <-ch:
						return true
					}
				}
				switch r.URL.Path {
				case "/api/knowledge":
					project := r.URL.Query().Get("project_id")
					if project == "late" {
						close(lateStarted)
						<-lateRelease
					}
					if project == "retry" && retry.Add(1) == 1 {
						http.Error(w, "暂时不可用", http.StatusServiceUnavailable)
						return
					}
					response := api.KnowledgePage{ProjectID: project, DatasetID: project, CatalogVersion: "v1"}
					if project != "empty" && !(project == "main" && projectEmptied.Load()) {
						if !wait(firstPage) {
							return
						}
						response.Items = []api.CatalogItem{
							{DocID: "1", DatasetID: project, Title: "第一条 " + project, DocLabel: "第一条 " + project},
							{DocID: "2", DatasetID: project, Title: "第二条 " + project, DocLabel: "第二条 " + project},
						}
						response.TotalFiltered = 2
					}
					json.NewEncoder(w).Encode(response)
				case "/api/knowledge/main/1/body":
					if holdReread.Load() {
						close(rereadStarted)
						<-rereadRelease
					}
					if wait(body) {
						json.NewEncoder(w).Encode(api.DocumentBody{DatasetID: "main", DocumentID: "1", Content: "完整正文在统计之前可读"})
					}
				case "/v1/knowledge/recalls":
					if wait(stats) {
						json.NewEncoder(w).Encode(KnowledgeRecallStats{Count: 7, StartedAt: "2026-12-01T00:00:00Z"})
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			defer func() {
				for _, ch := range []chan struct{}{firstPage, body, stats, lateRelease, rereadRelease} {
					select {
					case <-ch:
					default:
						close(ch)
					}
				}
			}()
			a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL),
				Projects: []Project{
					{ID: "main", Dataset: "main", Name: "有记忆项目"},
					{ID: "late", Dataset: "late", Name: "迟到项目"},
					{ID: "empty", Dataset: "empty", Name: "空项目"},
					{ID: "retry", Dataset: "retry", Name: "重试项目"},
				}}, nil)
			updates := make(chan func(), 128)
			a.Update = func(fn func()) { updates <- fn }
			a.access.Next = time.Now().Add(time.Hour)
			a.SetAppearancePreferenceForTest(tc.reduce)
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetScale(2)
			tt.SetDark(tc.reduce)
			tt.SetPreferences(ui.Preferences{ReduceMotion: tc.reduce})
			clickProjectUI(t, tt, "有记忆项目")
			assertVisible := func(label string) ui.Rect {
				t.Helper()
				r, ok := tt.Find(label)
				if !ok || r.W <= 0 || r.H <= 0 {
					t.Fatalf("%s is missing from the rendered window", label)
				}
				return r
			}
			assertStationary := func(label string, before ui.Rect) {
				t.Helper()
				if after := assertVisible(label); after != before {
					t.Fatalf("%s moved from %+v to %+v", label, before, after)
				}
			}
			s := a.state()
			tabs, filters, footer := assertVisible("项目列表头部"), assertVisible("记忆分类筛选"), assertVisible("记忆加载状态")
			assertVisible("正在读取记忆…")
			if s.Knowledge.ListEnter != 0 || tt.HasText("此项目暂无记忆") || tt.HasText("选择一条记忆") {
				t.Fatal("loading showed settled empty or started the list entrance")
			}
			fixtureImage(t, tt, "project-entry-loading-"+tc.name)

			close(firstPage)
			drainReading(t, updates, func() bool { return s.Loaded })
			tt.Frame()
			tt.Advance(time.Second)
			// Paint-only frames don't rebuild the Tester's text geometry.
			tt.Frame()
			assertStationary("项目列表头部", tabs)
			assertStationary("记忆分类筛选", filters)
			assertStationary("记忆加载状态", footer)
			list := assertVisible("记忆列表")
			header := assertVisible("项目内容工具栏")
			run, fade := s.Knowledge.ListEnter, a.motionRuns.docBodyFade
			if s.Selected == nil || s.Selected.ID != "1" || run == 0 || !s.Reading || tt.HasText("完整正文在统计之前可读") {
				t.Fatal("first page lacked its entrance, default selection or pending body")
			}
			fixtureImage(t, tt, "project-entry-first-batch-"+tc.name)

			close(body)
			drainReading(t, updates, func() bool { return !s.Reading })
			tt.Frame()
			tt.Advance(500 * time.Millisecond)
			tt.Frame()
			assertVisible("完整正文在统计之前可读")
			assertStationary("记忆列表", list)
			assertStationary("项目内容工具栏", header)
			if s.Knowledge.ListEnter != run || a.motionRuns.docBodyFade != fade+1 || s.Selected.RecallStats.Count == 7 {
				t.Fatal("the body replayed list entry, did not fade, or waited on recall stats")
			}
			fixtureImage(t, tt, "project-entry-body-"+tc.name)
			fade++
			close(stats)
			drainReading(t, updates, func() bool { return s.Selected.RecallStats.Count == 7 })
			tt.Frame()
			if a.motionRuns.docBodyFade != fade {
				t.Fatal("late recall metadata replayed the body entrance")
			}

			clickProjectUI(t, tt, "迟到项目")
			select {
			case <-lateStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("late project request did not start")
			}
			late := a.state()
			clickProjectUI(t, tt, "有记忆项目")
			close(lateRelease)
			assertVisible("记忆列表")
			assertVisible("完整正文在统计之前可读")
			drainReading(t, updates, func() bool { return !s.Loading })
			tt.Frame()
			assertStationary("记忆列表", list)
			if a.state() != s || s.Knowledge.ListEnter != 0 || late.Loaded || tt.HasText("第一条 late") {
				t.Fatal("hot entry replayed the list entrance or accepted the prior project's reply")
			}

			clickProjectUI(t, tt, "空项目")
			empty := a.state()
			drainReading(t, updates, func() bool { return empty.Loaded })
			tt.Frame()
			assertVisible("此项目暂无记忆")
			if tt.HasText("正在读取记忆…") || empty.Knowledge.ListEnter != 0 {
				t.Fatal("empty project retained its loading state or started a row entrance")
			}

			clickProjectUI(t, tt, "重试项目")
			failed := a.state()
			drainReading(t, updates, func() bool { return failed.Error != "" })
			tt.Frame()
			assertVisible("重试读取记忆")
			if tt.HasText("此项目暂无记忆") || failed.Knowledge.ListEnter != 0 {
				t.Fatal("failed load appeared empty or started a row entrance")
			}
			clickProjectUI(t, tt, "重试读取记忆")
			drainReading(t, updates, func() bool { return failed.Loaded })
			tt.Frame()
			if !tt.HasText("第一条 retry") || failed.Knowledge.ListEnter <= run {
				t.Fatal("successful retry did not enter with newly loaded rows")
			}

			clickProjectUI(t, tt, "有记忆项目")
			drainReading(t, updates, func() bool { return !s.Loading })
			assertVisible("完整正文在统计之前可读")
			holdReread.Store(true)
			a.selectReadingItem(s, *s.Selected, false)
			select {
			case <-rereadStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("selected body re-read did not start")
			}

			projectEmptied.Store(true)
			previousRead := s.readRequest
			a.requestKnowledgeFeed(s, knowledgeKeepRange)
			drainReading(t, updates, func() bool { return !s.Loading })
			tt.Frame()
			assertVisible("此项目暂无记忆")
			if s.Selected != nil || s.Reading || s.readRequest <= previousRead || tt.HasText("完整正文在统计之前可读") {
				t.Fatal("authoritative empty result left the previous text or its request in the reader")
			}
			close(rereadRelease)
		})
	}
}
