package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	appoverview "github.com/zwhu/memlane/app/overview"
)

// Pure UI fixture: no Start, model, write endpoint, directory discovery, or
// daily config. Output images are opt-in and explicitly labelled fixture.
func overviewFixture(t *testing.T) *App {
	t.Helper()
	state := filepath.Join(t.TempDir(), "client-state.json")
	b, _ := json.Marshal(firstUseState{Version: 1, Completed: time.Now().UTC().Format(time.RFC3339), Date: time.Now().Format("2006-01-02"), Zone: "fixture"})
	requireNoErr(t, os.WriteFile(state, b, 0600))
	cfg := Config{ClientStateFile: state}
	for n := 0; n < 13; n++ {
		name := fmt.Sprintf("Project %02d", n)
		path := fmt.Sprintf("/synthetic/team-%02d/project", n)
		if n < 2 {
			name = "same"
		}
		if n == 2 {
			name = "跨 Agent 项目记忆与长期上下文管理客户端 memory-client-exploration"
		}
		cfg.Projects = append(cfg.Projects, Project{ID: fmt.Sprint(n), Name: name, Path: path, Dataset: fmt.Sprint(n)})
	}
	a := New(cfg, nil)
	a.monitor.EngineStatus = "已连接"
	// Static overview fixture has no server; ignore background callbacks instead
	// of executing them unsynchronized off the UI thread.
	a.Update = func(func()) {}
	a.overviewState.Loaded = true
	a.overviewState.RawLoaded = true
	a.overviewState.ActivityLoaded = true
	a.overviewState.AllProjects = true
	for n, title := range []string{
		"docs/development.md documents config/daily-runtime.example.json fields, credentials and the daily development workflow.",
		strings.Repeat("LongTechnicalIdentifier_", 22),
		"跨 Agent 项目记忆与长期上下文管理：同名项目路径、来源与逐层返回都要保持。",
		"Fourth knowledge for pagination",
	} {
		d := Document{ID: fmt.Sprint(n), Dataset: "0", Name: title, Created: time.Now().UTC().Format(time.RFC3339)}
		a.overviewState.Snapshot.Knowledge = append(a.overviewState.Snapshot.Knowledge, Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: title, Document: &d})
	}
	a.overviewState.Events = []overviewEvent{
		{Key: "complete", Title: "召回记忆", State: "已完成", Project: "synthetic", At: time.Now()},
		{Key: "running", Title: "提炼记忆", State: "处理中", Project: "synthetic", At: time.Now()},
		{Key: "failed", Title: "读取来源", State: "失败", Project: "synthetic", At: time.Now(), Record: activityRow{ID: "fixture-row", Run: "fixture-run", ErrorClass: "BrokenPipeError"}, Failures: []activityRow{{ID: "fixture-row", Run: "fixture-run", ErrorClass: "BrokenPipeError"}}},
	}
	return a
}

func fixtureImage(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	if dir := os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE"); dir != "" {
		requireNoErr(t, os.MkdirAll(dir, 0755))
		f, err := os.Create(filepath.Join(dir, "fixture-"+name+".png"))
		requireNoErr(t, err)
		defer f.Close()
		if err = png.Encode(f, tt.Image()); err != nil {
			t.Fatal(err)
		}
	}
}

// Same authored labels as the fixed A screenshot, separate from both the
// stress fixture and the live official store. No content is written to Cognee.
func overviewSelectedAFixture(t *testing.T) *App {
	a := overviewFixture(t)
	names := []string{"memlane", "same", "background-window", "跨 Agent 项目记忆与长期上下文管理客户端 / memory-client-exploration", "automatic", "same", "beta", "worktree", "base", "alpha", "race", "PA Native manual", "frontend-platform"}
	for i, name := range names {
		a.Config.Projects[i].Name = name
		a.Config.Projects[i].Path = "~/work/" + strings.ReplaceAll(name, " / ", "/")
	}
	a.Config.Projects[1].Path = "~/work/team-two/same"
	a.Config.Projects[5].Path = "~/work/team-one/same"
	a.overviewState.AllProjects = false
	titles := []string{"docs/development.md documents config/daily-runtime.example.json fields, credentials and the daily development workflow.", "Sandbox-denied httptest listeners abort `sh scripts/go.sh test ./app`.", "app/client.go sends X-Api-Key from token_file without Bearer fallback.", "技术说明先给出结果，再解释关键依据", "异步切换页面时核对请求所属对象"}
	a.overviewState.Snapshot.Knowledge = nil
	for i, title := range titles {
		at := time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), 0, 46, 0, 0, time.Local)
		if i == 0 {
			at = at.Add(10 * time.Minute)
		}
		if i >= 3 {
			at = at.AddDate(0, 0, -1)
		}
		d := Document{ID: fmt.Sprint(i), Dataset: "0", Name: title, Created: at.Format(time.RFC3339)}
		a.overviewState.Snapshot.Knowledge = append(a.overviewState.Snapshot.Knowledge, Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: title, Document: &d})
	}
	a.overviewState.Snapshot.Raw = 6
	for i := range a.overviewState.Events {
		a.overviewState.Events[i].Project = "memlane"
		a.overviewState.Events[i].Record.Dataset = "0"
		clock := []struct{ h, m int }{{14, 44}, {14, 17}, {14, 10}}[i]
		a.overviewState.Events[i].At = time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), clock.h, clock.m, 0, 0, time.Local)
	}
	return a
}

func TestOverviewActivityProjectUsesStableScope(t *testing.T) {
	a := overviewFixture(t)
	if _, ok := a.overviewPageController().ActivityProject(overviewEvent{Project: "same"}); ok {
		t.Fatal("display name used as identity")
	}
	if p, ok := a.overviewPageController().ActivityProject(overviewEvent{Project: "same", Record: activityRow{Dataset: "1"}}); !ok || p.DatasetID != "1" {
		t.Fatal("same-name project was misrouted")
	}
	a.Config.Projects[0].Dataset = "1"
	if _, ok := a.overviewPageController().ActivityProject(overviewEvent{Record: activityRow{Dataset: "1"}}); ok {
		t.Fatal("ambiguous scope was routed")
	}
}

func TestOverviewLayoutAndContinuousUIFixture(t *testing.T) {
	for _, size := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(size[0]), func(t *testing.T) {
			if os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE") != "" {
				selected := overviewSelectedAFixture(t)
				baseline := ui.NewTester(selected.overviewShell, size[0], size[1])
				baseline.SetScale(2)
				fixtureImage(t, baseline, fmt.Sprintf("%dx%d-selected-a", size[0], size[1]))
			}
			a := overviewFixture(t)
			// Exclude lifecycle polling; exercise the actual homepage and sidebar.
			tt := ui.NewTester(a.overviewShell, size[0], size[1])
			fixtureImage(t, tt, fmt.Sprintf("%dx%d-home", size[0], size[1]))
			require(t, !(a.overviewState.Scroll.MaxX != 0 || a.overviewState.SidebarScroll.MaxX != 0), "horizontal overflow")
			knowledge, _ := tt.Find(a.overviewState.Snapshot.Knowledge[0].Title)
			dynamic, _ := tt.Find("近期动态")
			requiref(t, !(knowledge.X+knowledge.W > dynamic.X || knowledge.W < 200 || dynamic.X > float32(size[0]-200)), "columns overlap or squeeze: knowledge=%+v dynamic=%+v", knowledge, dynamic)
			day := time.Now().Format("2006-01-02")
			requireNoErr(t, tt.Click(day+" · 新增 4 条记忆"))
			require(t, a.overviewState.Day == day, "date not selected")
			requireNoErr(t, tt.Click("返回最近记忆"))
			require(t, a.overviewState.Day == "", "date not cleared")
			requireNoErr(t, tt.Click("失败操作：failed"))
			require(t, !(!tt.HasText("连接管道已断开") || !tt.HasText("BrokenPipeError") || !tt.HasText("展开技术信息")), "failure detail dialog missing human-readable explanation or collapsed tech toggle")
			require(t, !(tt.HasText("fixture-row")), "technical row ID should be collapsed by default")
			requireNoErr(t, tt.Click("展开技术信息"))
			require(t, !(!tt.HasText("fixture-row") || !tt.HasText("收起技术信息") || tt.HasText("复制报告")), "expanded technical section missing record ID or showed duplicate copy button")
			requireNoErr(t, tt.Click("复制诊断信息"))
			require(t, !(!strings.Contains(tt.Clipboard(), "fixture-run") || a.overviewState.CopiedEvent != "failed" || !tt.HasText("已复制诊断信息") || tt.HasText("不含凭据或会话正文")), "diagnostic clipboard/feedback missing")
			// Close diagnostic modal before checking project layout.
			requireNoErr(t, tt.Click("关闭"))
			require(t, !(a.overviewState.ExpandedEvent != "" || tt.HasText("任务失败详情")), "failure detail dialog did not close")
			footer, _ := tt.Find("服务 · 已连接")
			requiref(t, !(footer.Y > float32(size[1]) || footer.Y < float32(size[1]-70)), "sidebar footer moved: %+v", footer)
			a.overviewState.SidebarScroll.Y = a.overviewState.SidebarScroll.MaxY
			tt.Frame()
			requireNoErr(t, tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))))
			require(t, tt.HasText("Project 12"), "all projects dialog missing Project 12")
		})
	}
}

func TestOverviewLoadingEmptyAndPartialFailureUI(t *testing.T) {
	a := overviewFixture(t)
	v := &a.overviewState
	v.Loaded = false
	v.RawLoaded = false
	v.Loading = true
	v.ActivityLoaded = false
	v.ActivityLoading = true
	v.Snapshot = overviewSnapshot{}
	v.Events = nil
	tt := ui.NewTester(a.overviewHome, 980, 758)
	require(t, !(!tt.HasText("读取中…") || tt.HasText("暂无记忆") || !tt.HasText("—")), "loading masquerades as zero/empty")
	fixtureImage(t, tt, "loading")
	v.Loaded = true
	v.RawLoaded = true
	v.Loading = false
	v.ActivityLoaded = true
	v.ActivityLoading = false
	tt.Frame()
	require(t, !(!tt.HasText("暂无记忆") || !tt.HasText("暂无动态")), "successful empty missing")
	fixtureImage(t, tt, "empty")
	v.Snapshot.Knowledge = []Item{{ID: "kept", Title: "Last valid knowledge"}}
	v.Snapshot.Raw = 9
	v.Error = "fixture timeout"
	v.ActivityError = "fixture unavailable"
	v.Loading = true
	tt.Frame()
	require(t, !(!tt.HasText("Last valid knowledge") || !tt.HasText("9")), "partial failure removed good content")
	fixtureImage(t, tt, "partial-refresh")
}

func TestOverviewFixedListsAreCappedAndScrollIndependently(t *testing.T) {
	for _, size := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(size[0]), func(t *testing.T) {
			a := overviewFixture(t)
			v := &a.overviewState
			v.Events = nil
			for n := 0; n < 60; n++ {
				v.Events = append(v.Events, overviewEvent{Key: fmt.Sprint(n), Title: fmt.Sprintf("Synthetic event %02d", n), State: "已完成", Project: "synthetic", At: time.Now()})
				v.Snapshot.Knowledge = append(v.Snapshot.Knowledge, Item{ID: fmt.Sprint("extra", n), Dataset: "0", Title: fmt.Sprintf("Extra knowledge %02d", n)})
			}
			tt := ui.NewTester(a.overviewShell, size[0], size[1])
			tt.Frame()
			left, _ := tt.Find("最近记忆内容")
			right, _ := tt.Find("近期动态内容")
			// V4: dual columns fill remaining height rather than a fixed 280px cap.
			requiref(t, !(left.H < 350 || right.H < 350 || left.H-right.H < -2 || left.H-right.H > 2), "dual columns did not fill remaining height evenly: %+v %+v", left, right)
			if d := left.Y - right.Y; d < -2 || d > 2 {
				t.Fatal("panel tops differ", left, right)
			}
			require(t, !(len(a.overviewPageController().DisplayedRows(time.Now())) != 20 || !tt.HasText("Synthetic event 49") || tt.HasText("Synthetic event 50")), "list caps incorrect")
			tt.Scroll(right.X+20, right.Y+80, 0, 180)
			require(t, !(v.ActivityScroll.Y <= 0 || v.KnowledgeScroll.Y != 0), "activity scroll leaked")
			tt.Scroll(left.X+20, left.Y+80, 0, 180)
			require(t, v.KnowledgeScroll.Y > 0, "knowledge scroll failed")
			fixtureImage(t, tt, fmt.Sprintf("%dx%d-v4-lists", size[0], size[1]))
		})
	}
}

func TestOverviewHeaderUsesContentInsets(t *testing.T) {
	a := overviewFixture(t)
	tt := ui.NewTester(a.projectHeader, 980, int(titlebarH))
	if _, ok := tt.Find("总览"); !ok {
		t.Fatal("V4 fused titlebar should show page title")
	}
	search, ok := tt.Find("搜索记忆与原始记录")
	require(t, ok, "missing search trigger")
	requiref(t, !(search.X+search.W < 980-sp4-1 || search.X+search.W > 980-sp4+1), "toolbar does not align with V4 titlebar right inset: search=%+v", search)
}

func TestOverviewReturnIgnoresHistoryFromBeforeThisVisit(t *testing.T) {
	a := overviewFixture(t)
	// No network callbacks can publish into this navigation-only fixture.
	a.Update = func(func()) {}
	a.page = "知识"
	a.project = 0
	p := a.state()
	p.History = []Item{{ID: "old-knowledge"}, {ID: "old-source"}}
	a.page = "总览"
	a.overviewState.Day = "2026-11-13"
	a.overviewState.Offset = 3
	a.overviewState.Scroll.Y = 123
	a.navigate("知识", 0)
	require(t, a.overviewSourceFloor[p] == 2, "visit did not capture the old source boundary")
	// A newly followed source still unwinds once, stopping at that boundary.
	p.History = append(p.History, Item{ID: "new-source-parent"})
	a.returnToOverview()
	require(t, !(a.page != "知识" || len(p.History) != 2 || a.overviewSourceFloor[p] != 2), "new source did not stop at the visit boundary")
	a.returnToOverview()
	require(t, !(a.page != "总览" || len(p.History) != 2), "old reading history consumed the homepage return")
	require(t, !(a.overviewState.Day != "2026-11-13" || a.overviewState.Offset != 3 || a.overviewState.Scroll.Y != 123), "homepage state lost")
	// A new explicit item selection owns a fresh source stack, even if this
	// pane had an older stack when it was re-entered from the homepage.
	a.navigate("知识", 0)
	a.selectItem(p, Item{ID: "new-item"})
	require(t, a.overviewSourceFloor[p] == 0, "new item retained the old source boundary")
	p.History = []Item{{ID: "new-item"}}
	a.returnToOverview()
	require(t, !(a.page != "知识" || len(p.History) != 0), "fresh source did not return to its item")
	a.returnToOverview()
	require(t, a.page == "总览", "fresh item did not return to homepage")
}

func TestOverviewRefreshFailureKeepsViewAndExpandedPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "p"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })
	v := &a.overviewState
	v.Loaded = true
	v.RawLoaded = true
	v.Snapshot = overviewSnapshot{Raw: 9, Knowledge: []Item{{ID: "kept"}}}
	v.Day = "2026-11-13"
	v.Offset = 3
	v.Scroll.Y = 123
	v.ActivityScroll.Y = 42
	v.ActivityLimit = 60
	v.ExpandedEvent = "failed"
	v.ExpandedReport = "kept report"
	v.ActivityExpanded = true
	v.AllProjects = true
	a.loadOverview()
	// A later selection while requests are in flight must survive their callbacks.
	v.Day = "2026-11-12"
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
	require(t, !(v.Snapshot.Raw != 9 || len(v.Snapshot.Knowledge) != 1 || v.Day != "2026-11-12" || v.Offset != 3 || v.Scroll.Y != 123 || v.ActivityScroll.Y != 42 || v.ActivityLimit != 60 || v.ExpandedEvent != "failed" || v.ExpandedReport != "kept report" || !v.ActivityExpanded || !v.AllProjects), "refresh reset valid content or view state")
	require(t, !(v.Error == "" || v.ActivityError == ""), "refresh failure hidden")
}

func TestOverviewTitleKeepsReadableSentenceForTwoLineLayout(t *testing.T) {
	body := "docs/development.md documents config/daily-runtime.example.json fields, credentials and the daily development workflow. Another sentence."
	i := Item{Kind: "知识", Document: &Document{Name: "generated.txt"}, Body: body, BodyLoaded: true}
	// Reuse the existing readable sentence parser, with a homepage-only bound.
	i.Document.Name = ""
	got := overviewReadingTitle(i)
	requiref(t, got == strings.Split(body, ". Another")[0]+".", "unexpected title %q", got)
	require(t, len([]rune(firstReadingSentence(body))) <= 81, "other reading title limit changed")
}

func TestOverviewDirectoryRefreshPreservesDateAndRejectsStaleCallbacks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "p", Name: "original"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })
	v := &a.overviewState
	v.Day = "2026-11-13"
	v.Offset = 3
	v.Scroll.Y = 100
	v.ActivityLimit = 40
	v.ExpandedEvent = "kept"
	a.Config.Projects[0].Name = "renamed"
	a.loadOverview()
	require(t, !(v.Day != "2026-11-13" || v.ExpandedEvent != "kept"), "display metadata changed content identity")
	// Hold the bootstrap response, change the range, then execute the old callback.
	oldBootstrap := <-updates
	a.Config.Common = []Project{{Dataset: "new-common"}}
	a.Client.Config = a.Config
	a.loadOverview()
	v.Day = "2026-11-12"
	oldBootstrap()
	require(t, !(!v.Loading || !v.ActivityLoading || v.Day != "2026-11-12" || v.Offset != 3 || v.Scroll.Y != 100 || v.ActivityLimit != 40), "old callback changed new range/selection")
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
}

func TestOverviewCurrentRuntimeReadOnly(t *testing.T) {
	path := os.Getenv("MEMLANE_OVERVIEW_READONLY_CONFIG")
	if path == "" {
		t.Skip("explicit live read-only check only")
	}
	cfg, err := LoadConfig(path)
	requireNoErr(t, err)
	a := New(cfg, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	control, ok := a.accessClient()
	require(t, ok, "explicit live overview check requires the control plane")
	directory, err := control.directory(ctx)
	requireNoErr(t, err)
	a.applyAccessDirectory(directory)
	resp, err := control.overviewBootstrap(ctx, 365, 20, 50, 50)
	requireNoErr(t, err)
	projects := overviewProjects(a.Config)
	snapshot, days, _, _ := buildOverviewFromBootstrap(projects, resp, 50)
	allowed := map[string]bool{}
	for _, p := range projects {
		allowed[p.Dataset] = true
	}
	sessions, documents := 0, 0
	for _, summary := range resp.Projects {
		if allowed[summary.DatasetID] {
			sessions += summary.SessionCount
			documents += summary.RawDocCount
		}
	}
	if resp.Common != nil && allowed[resp.Common.DatasetID] {
		documents += resp.Common.RawDocCount
	}
	require(t, !(snapshot.Raw != sessions+documents || len(snapshot.Knowledge) > min(20, resp.TotalKnowledgeCount)), "bootstrap totals or recent limit inconsistent with the rendered overview")
	seen := map[string]bool{}
	for _, item := range snapshot.Knowledge {
		require(t, !(!allowed[item.Dataset] || seen[item.Key()]), "recent knowledge contains a foreign or duplicate document", item.Key())
		seen[item.Key()] = true
	}
	first, err := appoverview.FirstUseDays(a.Config.ClientStateFile, a.Config.ConfigFile, time.Now())
	requireNoErr(t, err)
	statePath := cfg.ClientStateFile
	if statePath == "" {
		statePath = filepath.Join(filepath.Dir(path), "client-state.json")
	}
	state, _ := os.ReadFile(statePath)
	receipt := map[string]any{"checked_at": time.Now().UTC().Format(time.RFC3339), "source": "live official read-only; client date association only, no official/model/index writes", "knowledge": resp.TotalKnowledgeCount, "raw_sessions": sessions, "raw_documents": documents, "raw_total": snapshot.Raw, "knowledge_dates": days, "used_days": first, "client_state_sha256": fmt.Sprintf("%x", sha256.Sum256(state)), "projects": len(a.Config.Projects), "scopes": len(overviewProjects(a.Config))}
	data, _ := json.MarshalIndent(receipt, "", "  ")
	if dir := os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE"); dir != "" {
		requireNoErr(t, os.MkdirAll(dir, 0755))
		requireNoErr(t, os.WriteFile(filepath.Join(dir, "official-readonly.json"), data, 0644))
	}
	t.Log(string(data))
}

func TestOverviewRefreshKeepsResolvedTitles(t *testing.T) {
	const title = "Resolved first sentence."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/overview/bootstrap":
			json.NewEncoder(w).Encode(overviewBootstrapResponse{
				RecentItems: []api.CatalogItem{{DocID: "k", DatasetID: "p", Title: title, ContentHash: "stable"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{Dataset: "p"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })
	v := &a.overviewState
	require(t, !(len(v.Snapshot.Knowledge) != 1 || v.Snapshot.Knowledge[0].Title != title), "bootstrap did not provide the resolved title", v.Snapshot.Knowledge, v.Error)
	a.loadOverview()
	require(t, v.Snapshot.Knowledge[0].Title == title, "refresh hid the resolved title before publication")
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
	require(t, v.Snapshot.Knowledge[0].Title == "Resolved first sentence.", "catalog publication lost readable title")
}

func TestOverviewFailureDetailDialogReadabilityAndAppearances(t *testing.T) {
	parent := activityRow{
		ID:        "6299cdd3-51df-4c45-bd3f-c58bf80ce11e",
		Run:       "7c467ee6-3fb2-444d-ba80-9f55b90ca45b",
		Dataset:   "0",
		Operation: "improve",
		Origin:    "api",
		Outcome:   "failed",
		Created:   "2026-11-20T20:21:46.247797",
		Started:   "2026-11-20T19:57:53.712232",
		Ended:     "2026-11-20T20:21:46.240281",
	}
	child := activityRow{
		ID:         "e43280b7-f87f-4c87-bd98-cb00b76e87d8",
		Run:        "e967a7e9-d20a-4184-85e3-4886ba4ffdea",
		Parent:     parent.Run,
		Dataset:    "0",
		Pipeline:   "memify_pipeline",
		Origin:     "api",
		ErrorClass: "ConnectTimeout",
		Outcome:    "failed",
		Status:     "DATASET_PROCESSING_ERRORED",
		Created:    "2026-11-20T20:21:42.579387",
	}
	for _, tc := range []struct {
		name string
		pref string
	}{
		{name: "light", pref: appearanceLight},
		{name: "dark", pref: appearanceDark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := overviewSelectedAFixture(t)
			a.Config.ServiceURL = "http://127.0.0.1:61255"
			a.Config.ServiceCommit = "ec6f40859e5f2df9e7862dde27580ac3268ed43"
			a.setAppearancePreference(tc.pref)
			defer a.setAppearancePreference(appearanceLight)

			a.overviewState.Events = []overviewEvent{
				{
					Key:      parent.Run,
					Title:    "提炼记忆",
					State:    "失败",
					Project:  "memlane",
					At:       time.Date(2026, 11, 20, 20, 21, 46, 240281000, time.UTC),
					Record:   parent,
					Failures: []activityRow{parent, child},
				},
			}
			tt := ui.NewTester(a.overviewShell, 1200, 820)
			requireNoErr(t, tt.Click("失败操作："+parent.Run))
			assertHasText(t, tt, "提炼记忆 · 失败详情", "连接超时", "ConnectTimeout", "提炼记忆流水线", "23 分 53 秒", "展开技术信息")
			requiref(t, !(tt.HasText(child.Run)), "%s dialog leaked raw child run ID before expanding tech info", tc.name)
			fixtureImage(t, tt, "failure-dialog-"+tc.name+"-collapsed")

			requireNoErr(t, tt.Click("展开技术信息"))
			assertHasText(t, tt, "收起技术信息", child.Run, a.Config.ServiceCommit)
			fixtureImage(t, tt, "failure-dialog-"+tc.name+"-expanded")

			requireNoErr(t, tt.Click("关闭"))
			requiref(t, a.overviewState.ExpandedEvent == "", "%s dialog did not close", tc.name)
		})
	}
}

func TestDesignV3DateExpansionAndReset(t *testing.T) {
	a := overviewFixture(t)
	v := &a.overviewState
	v.Day = "2026-11-16"
	v.Snapshot.Knowledge = nil
	for n := 0; n < 80; n++ {
		d := Document{ID: fmt.Sprint(n), Dataset: "0", Created: "2026-11-16T12:00:00Z"}
		v.Snapshot.Knowledge = append(v.Snapshot.Knowledge, Item{ID: d.ID, Dataset: d.Dataset, Document: &d, Title: fmt.Sprintf("Dated sample %d", n)})
	}
	tt := ui.NewTester(a.overviewHome, 980, 758)
	require(t, !(!tt.HasText("已显示 20 条，共 80 条") || len(a.overviewPageController().DisplayedRows(time.Now())) != 20), "initial range not clear")
	clickProjectUI(t, tt, "显示全部")
	require(t, !(!tt.HasText("已显示 80 条，共 80 条") || len(a.overviewPageController().DisplayedRows(time.Now())) != 80), "show-all did not expose the full date")
	clickProjectUI(t, tt, "返回最近记忆")
	require(t, !(v.Day != "" || v.ShowAllForDay || len(a.overviewPageController().DisplayedRows(time.Now())) != 20), "recent range did not reset")
}

func TestOverviewLoadingCompletionKeepsHeatmapPosition(t *testing.T) {
	a := overviewFixture(t)
	a.Update = nil
	v := &a.overviewState
	v.Loaded, v.RawLoaded, v.Loading = false, false, true
	tt := ui.NewTester(a.View, 1512, 949)
	now := time.Now()
	heading := now.AddDate(0, 0, -364).Format("2006.01") + " — " + now.Format("2006.01")
	before, ok := tt.Find(heading)
	require(t, ok, "calendar heading missing")
	v.Loaded, v.RawLoaded, v.Loading = true, true, false
	tt.Frame()
	after, _ := tt.Find(heading)
	requiref(t, !(math.Abs(float64(before.X-after.X)) > .5 || math.Abs(float64(before.Y-after.Y)) > .5 || math.Abs(float64(before.H-after.H)) > .5), "statistics loading completion shifts heatmap: before=%+v after=%+v", before, after)
}

func TestDesktopPagesSuppressTransientLoadingAndRefreshFlicker(t *testing.T) {
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			// 1. 项目 -> 记忆：首次加载与静默刷新不出现“正在读取…”/“已载入 0 项”。
			a := projectUIFixture()
			setTestAppearance(t, a, appearance)
			s := a.state()
			s.Loaded = false
			s.Loading = true
			s.Items = nil
			s.Selected = nil
			tt := ui.NewTester(a.View, 1200, 820)
			for _, unwanted := range []string{"正在读取…", "已载入 0 项", "更新中"} {
				requiref(t, !(tt.HasText(unwanted)), "[%s] initial knowledge load flashed %q: %v", appearance, unwanted, tt.Texts())
			}

			s.Loaded = true
			s.Loading = true
			s.Items = []Item{{ID: "pending-k", Dataset: "ds", Kind: "知识"}}
			tt.Frame()
			for _, unwanted := range []string{"正在读取…", "更新中", "正在刷新"} {
				requiref(t, !(tt.HasText(unwanted)), "[%s] knowledge refresh flashed %q: %v", appearance, unwanted, tt.Texts())
			}

			// 2. 项目 -> 原始记录：切回与刷新无“更新中”/“正在读取…”，空态不闪烁消失。
			a.kind = "文档"
			raw := a.state()
			raw.Loaded = true
			raw.Loading = true
			raw.Reading = true
			d := lessonDocument()
			raw.Items = []Item{{ID: d.ID, Dataset: "ds", Kind: "文档", Title: "main.go", Body: "body", BodyLoaded: true, Document: &d}}
			raw.Selected = &raw.Items[0]
			tt.Frame()
			for _, unwanted := range []string{"更新中", "正在读取…", "已载入 1 条 · 更新中"} {
				requiref(t, !(tt.HasText(unwanted)), "[%s] raw records refresh flashed %q: %v", appearance, unwanted, tt.Texts())
			}
			raw.Items = nil
			raw.Selected = nil
			tt.Frame()
			requiref(t, tt.HasText("此项目暂无文档"), "[%s] empty raw records disappeared during background refresh: %v", appearance, tt.Texts())

			// 3. 项目 -> 图谱：a.graphController.Loading=true 时工具栏无“正在读取…”。
			a.page = "图谱"
			a.graphController.Mode = "实体关系"
			a.graphController.Loading = true
			tt.Frame()
			requiref(t, !(tt.HasText("正在读取…") || !tt.HasText("刷新图谱")), "[%s] graph toolbar flashed loading text or hid action: %v", appearance, tt.Texts())

			// 4. 项目 -> 管理：q.Loading 与未载入消息状态不闪“更新中…”/“正在读取消息状态…”。
			sa := settingsFixture()
			setTestAppearance(t, sa, appearance)
			sa.kind = "管理"
			sa.access.OpenProject = "p"
			p := sa.access.Directory.Projects[0]
			q := sa.projectQueueStateFor(p)
			q.Next = time.Now().Add(time.Hour)
			q.Loaded = false
			q.Loading = true
			stt := ui.NewTester(sa.View, 1200, 820)
			for _, unwanted := range []string{"更新中…", "正在读取消息状态…", "0 条记录", "0 份文档"} {
				requiref(t, !(stt.HasText(unwanted)), "[%s] unloaded project queue flashed %q: %v", appearance, unwanted, stt.Texts())
			}

			q.Loaded = true
			q.Loading = true
			stt.Frame()
			requiref(t, !(stt.HasText("更新中…")), "[%s] loaded project queue flashed 更新中…: %v", appearance, stt.Texts())

			// 5. 全局设置 -> Agent 连接 / 服务：按钮不抖动为“检测中…”，未载入不用“正在读取连接状态…”。
			sa.page = "设置"
			sa.settingsOrigin = nil
			sa.access.SettingsSection = "Agent 连接"
			sa.settingsController.IntegrationState().Loaded = false
			sa.settingsController.IntegrationState().Loading = true
			sa.settingsController.IntegrationState().Error = ""
			stt.Frame()
			requiref(t, !(!stt.HasText("重新检测") || stt.HasText("检测中…") || stt.HasText("正在读取连接状态…")), "[%s] agent settings flashed loading text: %v", appearance, stt.Texts())

			sa.access.SettingsSection = "服务"
			sa.monitor.Polling = true
			sa.monitor.LastCheckedAt = time.Now()
			stt.Frame()
			requiref(t, !(!stt.HasText("重新检查") || stt.HasText("检测中…")), "[%s] service card check button flashed 检测中…: %v", appearance, stt.Texts())

			// 6. 用户画像：切到已生成来源但正文读取中时，不闪出“尚未从 … 导入画像”。
			pa := profileUIFixture(t)
			setTestAppearance(t, pa, appearance)
			pa.userProfiles.Body = ""
			pa.userProfiles.Reading = true
			ptt := ui.NewTester(pa.View, 1200, 820)
			requiref(t, !(ptt.HasText("尚未从 Codex 导入画像")), "[%s] user profile flashed empty import CTA while body was loading: %v", appearance, ptt.Texts())
		})
	}
}

func TestOverviewFailureReportIncludesEvidenceWithoutSensitiveLogPayloads(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "logs"), 0700)
	log := `2026-11-13T03:34:38.830027 [ERROR] Recall endpoint error BrokenPipeError
Traceback (most recent call last):
  File "/runtime/multiprocessing/util.py", line 442, in _flush_std_streams
    sys.stderr.flush()
Authorization: Bearer secret-log-token
Question: private-session-text
BrokenPipeError: private-error-payload
2026-11-13T03:34:39.000000 [INFO] unrelated event
`
	os.WriteFile(filepath.Join(root, "logs", "official.log"), []byte(log), 0600)
	failed := activityRow{ID: "failure-row", Run: "run-id", Dataset: "p", Operation: "recall", Origin: "api", ErrorClass: "engine_unavailable", Created: "2026-11-13T03:34:38.850027", Outcome: "failed"}
	event := overviewEvent{Key: "run-id", Title: "召回记忆", State: "失败", Project: "Project", At: time.Date(2026, 11, 13, 3, 34, 38, 0, time.UTC), Failures: []activityRow{failed}}
	report := appoverview.FailureReport(event, overviewDiagnosticSource(Config{OfficialData: root, ServiceURL: "http://user:secret-url-password@127.0.0.1:61255/?key=secret-query-token", TokenFile: "secret-token-file", ServiceCommit: "fixed-commit"}))
	for _, want := range []string{"engine_unavailable", "run-id", "failure-row", "fixed-commit", "127.0.0.1:61255"} {
		requiref(t, strings.Contains(report, want), "missing %q in report", want)
	}
	for _, secret := range []string{"secret-log-token", "private-session-text", "private-error-payload", "secret-url-password", "secret-query-token", "secret-token-file", "Authorization:"} {
		requiref(t, !(strings.Contains(report, secret)), "sensitive payload copied: %s", secret)
	}
}

func TestOverviewFailureReportDoesNotInventMissingDetails(t *testing.T) {
	event := overviewEvent{Key: "x", State: "失败"}
	report := appoverview.FailureReport(event, appoverview.DiagnosticSource{})
	require(t, !(!strings.Contains(report, "未返回失败详情") || !strings.Contains(report, "发生时间：时间未知") || strings.Contains(report, "BrokenPipeError")), "invented failure context")
}

func TestOverviewChildFailureRetainsItsOriginalDiagnosticIdentity(t *testing.T) {
	rows := []activityRow{
		{ID: "accepted", Run: "operation", Dataset: "p", Operation: "improve", Background: true, Outcome: "succeeded", Created: "2026-11-13T03:30:53Z"},
		{ID: "failed-row", Run: "pipeline", Parent: "operation", Dataset: "p", Pipeline: "memify_pipeline", ErrorClass: "BrokenPipeError", Outcome: "failed", Status: "DATASET_PROCESSING_ERRORED", Created: "2026-11-13T03:30:52Z"},
	}
	events := aggregateActivity(rows, []Project{{Dataset: "p", Name: "Project"}})
	requiref(t, !(len(events) != 1 || events[0].State != "失败" || len(events[0].Failures) != 1 || events[0].Failures[0].Run != "pipeline"), "child failure lost: %+v", events)
	require(t, appoverview.EventFailureReason(events[0]) == "连接管道已断开", "human readable error missing")
}

func TestOverviewFailureDetailCollapsesParentWrapperAndFormatsScreenshotScenario(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "logs"), 0700)
	parent := activityRow{
		ID:        "6299cdd3-51df-4c45-bd3f-c58bf80ce11e",
		Run:       "7c467ee6-3fb2-444d-ba80-9f55b90ca45b",
		Dataset:   "0785e3d2-881a-58c4-883e-cc3d2dcf76ef",
		Operation: "improve",
		Origin:    "api",
		Outcome:   "failed",
		Created:   "2026-11-20T20:21:46.247797",
		Started:   "2026-11-20T19:57:53.712232",
		Ended:     "2026-11-20T20:21:46.240281",
	}
	child := activityRow{
		ID:         "e43280b7-f87f-4c87-bd98-cb00b76e87d8",
		Run:        "e967a7e9-d20a-4184-85e3-4886ba4ffdea",
		Parent:     parent.Run,
		Dataset:    parent.Dataset,
		Pipeline:   "memify_pipeline",
		Origin:     "api",
		ErrorClass: "ConnectTimeout",
		Outcome:    "failed",
		Status:     "DATASET_PROCESSING_ERRORED",
		Created:    "2026-11-20T20:21:42.579387",
		Started:    "2026-11-20T20:20:26.078927",
		Ended:      "2026-11-20T20:21:42.565162",
	}
	event := overviewEvent{
		Key:      parent.Run,
		Title:    "提炼记忆",
		State:    "失败",
		Project:  "memlane",
		At:       time.Date(2026, 11, 20, 20, 21, 46, 240281000, time.UTC),
		Record:   parent,
		Failures: []activityRow{parent, child},
	}
	cfg := Config{
		OfficialData:  root,
		ServiceURL:    "http://127.0.0.1:61255",
		ServiceCommit: "ec6f40859e5f2df9e7862dde27580ac3268ed43",
	}
	cst := time.FixedZone("CST", 8*3600)
	src := overviewDiagnosticSource(cfg)
	detail := appoverview.BuildFailureDetail(event, src, cst)
	requiref(t, !(detail.ReasonLabel != "连接超时" || detail.ErrorClass != "ConnectTimeout"), "unexpected primary reason: %+v", detail)
	requiref(t, !(detail.StageLabel != "提炼记忆流水线" || detail.StageRaw != "memify_pipeline"), "unexpected stage: %+v", detail)
	requiref(t, !(detail.FailureCount != 1 || len(detail.Items) != 1), "expected parent wrapper collapsed from Items, got count=%d items=%+v", detail.FailureCount, detail.Items)
	requiref(t, !(detail.Items[0].LocalTime != "2026/11/21 04:20:26 – 04:21:42" || detail.Items[0].Duration != "1 分 16 秒"), "unexpected child local time/duration: %+v", detail.Items[0])
	requiref(t, !(len(detail.TechRecords) != 2 || detail.TechRecords[0].StageRaw != "memify_pipeline" || !detail.TechRecords[1].IsParentWrapper), "unexpected tech records ordering/wrapper flag: %+v", detail.TechRecords)

	// Child missing Started/Ended borrows outer parent timing window for readability (23m53s)
	// while TechRecords keeps raw empty UTC fields untouched.
	childNoTiming := child
	childNoTiming.Started, childNoTiming.Ended = "", ""
	eventBorrowed := event
	eventBorrowed.Failures = []activityRow{parent, childNoTiming}
	borrowed := appoverview.BuildFailureDetail(eventBorrowed, src, cst)
	requiref(t, !(borrowed.LocalTime != "2026/11/21 03:57:53 – 04:21:46" || borrowed.Duration != "23 分 53 秒"), "unexpected borrowed window: time=%q dur=%q", borrowed.LocalTime, borrowed.Duration)
	requiref(t, !(borrowed.TechRecords[0].StartedUTC != "" || borrowed.TechRecords[0].EndedUTC != ""), "raw tech record fabricated child timestamps: %+v", borrowed.TechRecords[0])

	report := appoverview.FailureReport(event, src)
	if idxErr, idxParent := strings.Index(report, "ConnectTimeout"), strings.Index(report, "操作：提炼记忆任务（improve）"); idxErr < 0 || idxParent < 0 || idxErr > idxParent {
		t.Fatalf("expected ConnectTimeout prioritized before improve wrapper in report:\n%s", report)
	}
	requiref(t, !(strings.Contains(report, "错误类型：\n") || strings.Contains(report, "父操作 ID：\n")), "report retained blank label lines:\n%s", report)
}

func TestOverviewFailureDetailMergedMultipleFailures(t *testing.T) {
	earlier := activityRow{ID: "a1", Run: "r1", Pipeline: "memify_pipeline", ErrorClass: "ConnectTimeout", Created: "2026-11-20T18:00:00Z"}
	later := activityRow{ID: "a2", Run: "r2", Pipeline: "cognify_pipeline", ErrorClass: "BadGatewayError", Created: "2026-11-20T19:00:00Z"}
	event := overviewEvent{
		Key:      "r2",
		Title:    "memlane 失败 ×2",
		State:    "失败",
		Project:  "memlane",
		At:       time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC),
		Failures: []activityRow{earlier, later},
	}
	detail := appoverview.BuildFailureDetail(event, appoverview.DiagnosticSource{}, time.UTC)
	requiref(t, !(detail.FailureCount != 2 || len(detail.Items) != 2), "expected 2 merged failures, got %+v", detail)
	requiref(t, !(detail.Items[0].ErrorClass != "BadGatewayError" || detail.Items[1].ErrorClass != "ConnectTimeout"), "expected newest failure first, got %+v", detail.Items)
}

func TestOverviewFailureDurationLocalWindowAndExplanations(t *testing.T) {
	if got := appoverview.FormatDurationZH(400 * time.Millisecond); got != "小于 1 秒" {
		t.Fatalf("sub-second=%q", got)
	}
	if got := appoverview.FormatDurationZH(42 * time.Second); got != "42 秒" {
		t.Fatalf("seconds=%q", got)
	}
	if got := appoverview.FormatDurationZH(5 * time.Minute); got != "5 分钟" {
		t.Fatalf("exact minutes=%q", got)
	}
	if got := appoverview.FormatDurationZH(23*time.Minute + 52528*time.Millisecond); got != "23 分 53 秒" {
		t.Fatalf("minutes+seconds=%q", got)
	}
	if got := appoverview.FormatDurationZH(2*time.Hour + 15*time.Minute); got != "2 小时 15 分" {
		t.Fatalf("hours+minutes=%q", got)
	}
	cst := time.FixedZone("CST", 8*3600)
	win, dur := appoverview.FormatLocalWindow("2026-11-20T15:50:00Z", "2026-11-20T16:10:00Z", "", time.Time{}, cst)
	requiref(t, !(win != "2026/11/20 23:50:00 – 2026/11/21 00:10:00" || dur != "20 分钟"), "cross-day window=%q dur=%q", win, dur)
	fb, fbDur := appoverview.FormatLocalWindow("", "", "", time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC), cst)
	requiref(t, !(fb != "2026/11/20 20:00:00" || fbDur != ""), "fallback=%q dur=%q", fb, fbDur)
	if unk, _ := appoverview.FormatLocalWindow("", "", "", time.Time{}, cst); unk != "时间未知" {
		t.Fatalf("unknown=%q", unk)
	}
	for class, want := range map[string]string{
		"ConnectTimeout":            "连接超时",
		"ReadTimeout":               "等待响应超时",
		"TimeoutError":              "操作超时",
		"ConnectError":              "网络连接失败",
		"BadGatewayError":           "Agent 模型代理异常",
		"BrokenPipeError":           "连接管道已断开",
		"PermissionDeniedError":     "访问被拒绝",
		"RateLimitError":            "请求频率受限",
		"":                          "未返回详细原因",
		"CustomError":               "CustomError",
		"engine_unavailable":        "提炼服务暂时无法连接",
		"engine_internal_error":     "记忆提炼内部出错",
		"engine_timeout":            "提炼服务响应超时",
		"context_deadline_exceeded": "提炼服务响应超时",
		"capture_paused":            "自动采集已暂停",
		"capture_filtered":          "因采集规则未采集",
	} {
		exp := appoverview.DescribeFailureClass(class)
		requiref(t, !(exp.Label != want || exp.Summary == "" || exp.Hint == ""), "class=%q got=%+v wantLabel=%q", class, exp, want)
	}
}

func TestOverviewFailureGroupingPreservesDiagnosticsAndProjectBoundaries(t *testing.T) {
	at := time.Now()
	rows := []overviewEvent{
		{Key: "one", Project: "daily-cli", State: "失败", At: at, Record: activityRow{Run: "one", ErrorClass: "BrokenPipeError"}},
		{Key: "two", Project: "daily-cli", State: "失败", At: at, Record: activityRow{Run: "two", ErrorClass: "BrokenPipeError"}},
		{Key: "other", Project: "memlane", State: "失败", At: at, Record: activityRow{Run: "other", ErrorClass: "BrokenPipeError"}},
		{Key: "different-cause", Project: "daily-cli", State: "失败", At: at, Record: activityRow{Run: "different", ErrorClass: "PermissionDeniedError"}},
		{Key: "same-name-other-dataset", Project: "daily-cli", State: "失败", At: at, Record: activityRow{Run: "separate", Dataset: "other-project", ErrorClass: "BrokenPipeError"}},
	}
	grouped := appoverview.GroupFailures(rows)
	require(t, !(len(grouped) != 4 || grouped[0].Title != "daily-cli 失败 ×2" || len(grouped[0].Failures) != 2), "same failure was not grouped independently per project")
	report := appoverview.FailureReport(grouped[0], appoverview.DiagnosticSource{})
	require(t, !(!strings.Contains(report, "one") || !strings.Contains(report, "two") || len(rows[0].Failures) != 0), "grouping lost diagnostics or modified original activity data")
}

func TestProjectMiddleNamesAndKnowledgePreview(t *testing.T) {
	a := middleProjectName("memlane-ollama-thinking-coding-model-a")
	b := middleProjectName("memlane-ollama-thinking-coding-model-b")
	require(t, !(a == b || !strings.HasSuffix(a, "del-a") || !strings.Contains(a, "…")), "project suffix identity was lost")
	require(t, knowledgePreview("python3 -m unittest -v passes 4 tests with 0 failures") == "python3 -m unittest -v passes 4 tests with 0 failures", "test output was rewritten")
	item := Item{Kind: "知识", Title: "python3 -m unittest -v passes 4 tests with 0 failures"}
	require(t, projectDisplayTitle(item) == "", "list preview became a fabricated detail title")
}

func TestOverviewRefreshAutomaticAndPreservesView(t *testing.T) {
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	a := New(Config{ServiceURL: coldStartTestURL, Projects: []Project{{ID: "p", Dataset: "p"}}}, nil)
	a.Client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 30)
	a.Update = func(fn func()) { updates <- fn }
	v := &a.overviewState
	v.ScopeKey = a.overviewScope()
	v.Loaded = true
	v.RawLoaded = true
	v.ActivityLoaded = true
	v.Day = "2026-11-13"
	v.Offset = 3
	v.Scroll.Y = 81
	v.ActivityScroll.Y = 29
	v.ActivityExpanded = true
	v.ExpandedEvent = "kept"
	v.Snapshot.Raw = 17
	now := time.Now()
	a.overview.RefreshAt = now.Add(-time.Second)
	a.windowInactive = true
	require(t, !(a.refreshOverviewIfDue(now)), "background window polled")
	a.windowInactive = false
	a.searchUI.Open = true
	require(t, !(a.refreshOverviewIfDue(now)), "search overlay triggered refresh")
	a.searchUI.Open = false
	require(t, !(!a.refreshOverviewIfDue(now) || a.refreshOverviewIfDue(now)), "due refresh missing or overlapped")
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
	require(t, !(v.Day != "2026-11-13" || v.Offset != 3 || v.Scroll.Y != 81 || v.ActivityScroll.Y != 29 || !v.ActivityExpanded || v.ExpandedEvent != "kept" || v.Snapshot.Raw != 17), "automatic refresh lost valid content or reading state")
	require(t, !(a.refreshOverviewIfDue(time.Now())), "failure ignored poll interval")
	a.overview.RefreshAt = now.Add(-overviewRefreshInterval)
	a.SetWindowActive(false)
	a.SetWindowActive(true)
	drainReading(t, updates, func() bool { return v.Loading })
	require(t, v.Loading, "foreground did not refresh stale homepage")
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
}

func TestOverviewRecentRowCompactHeightDateRightAlignAndHidesZeroRecall(t *testing.T) {
	a := overviewFixture(t)
	v := &a.overviewState
	day := "2026-12-07"
	v.Snapshot.Knowledge = []Item{
		{
			ID:           "zero-recall",
			Dataset:      "0",
			Kind:         "知识",
			Title:        "成本预估与实际净增行数对照",
			Date:         day,
			ReadingState: "ready",
			Document:     &Document{ID: "zero-recall", FirstSourceDate: day, Created: day + "T08:00:00Z"},
			RecallStats:  &KnowledgeRecallStats{Count: 0},
		},
		{
			ID:           "long-zero-recall",
			Dataset:      "0",
			Kind:         "知识",
			Title:        "Memlane dev 更新流程：守护进程优雅停止重编译，桌面端替换 .app 后重开窗口并校验健康状态",
			Date:         day,
			ReadingState: "ready",
			Document:     &Document{ID: "long-zero-recall", FirstSourceDate: day, Created: day + "T08:00:00Z"},
			RecallStats:  &KnowledgeRecallStats{Count: 0},
		},
		{
			ID:           "pos-recall",
			Dataset:      "0",
			Kind:         "知识",
			Title:        "带 enum 的新 Schema 真机回环基线",
			Date:         "2026-12-06",
			ReadingState: "ready",
			Document:     &Document{ID: "pos-recall", FirstSourceDate: "2026-12-06", Created: "2026-12-06T08:00:00Z"},
			RecallStats:  &KnowledgeRecallStats{Count: 3, StartedAt: day + "T00:00:00Z"},
		},
	}
	tt := ui.NewTester(a.overviewShell, 1200, 820)
	tt.Frame()

	row1, ok := tt.Find("成本预估与实际净增行数对照")
	require(t, ok, "missing first recent memory row")
	requiref(t, row1.H >= 52 && row1.H <= 68, "single-line recent row height should be compact (~54-62px), got %.1f", row1.H)

	row2, ok := tt.Find("Memlane dev 更新流程：守护进程优雅停止重编译，桌面端替换 .app 后重开窗口并校验健康状态")
	require(t, ok, "missing long-title recent memory row")
	requiref(t, row2.H-row1.H >= -1 && row2.H-row1.H <= 1, "long title should clamp to single line with same row height: short=%.1f long=%.1f", row1.H, row2.H)

	date1, ok := tt.Find(day)
	require(t, ok, "missing right-aligned date on first row")
	// Date should sit near the right edge of the row (accounting for right padding + chevron + gap).
	requiref(t, date1.X+date1.W >= row1.X+row1.W-52, "date should be right-aligned in row: row=%+v date=%+v", row1, date1)

	require(t, !tt.HasText("召回 0"), "list should hide zero recall chip")
	require(t, tt.HasText("召回 3"), "list should show positive recall chip")
}
