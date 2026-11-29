package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// Pure UI fixture: no Start, model, write endpoint, directory discovery, or
// daily config. Output images are opt-in and explicitly labelled fixture.
func overviewFixture(t *testing.T) *App {
	t.Helper()
	state := filepath.Join(t.TempDir(), "client-state.json")
	b, _ := json.Marshal(firstUseState{Version: 1, Completed: time.Now().UTC().Format(time.RFC3339), Date: time.Now().Format("2006-01-02"), Zone: "fixture"})
	if err := os.WriteFile(state, b, 0600); err != nil {
		t.Fatal(err)
	}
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
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "fixture-"+name+".png"))
		if err != nil {
			t.Fatal(err)
		}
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
	if _, ok := a.overviewActivityProject(overviewEvent{Project: "same"}); ok {
		t.Fatal("display name used as identity")
	}
	if i, ok := a.overviewActivityProject(overviewEvent{Project: "same", Record: activityRow{Dataset: "1"}}); !ok || i != 1 {
		t.Fatal("same-name project was misrouted")
	}
	a.Config.Projects[0].Dataset = "1"
	if _, ok := a.overviewActivityProject(overviewEvent{Record: activityRow{Dataset: "1"}}); ok {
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
			if a.overviewState.Scroll.MaxX != 0 || a.overviewState.SidebarScroll.MaxX != 0 {
				t.Fatal("horizontal overflow")
			}
			knowledge, _ := tt.Find(a.overviewState.Snapshot.Knowledge[0].Title)
			dynamic, _ := tt.Find("近期动态")
			if knowledge.X+knowledge.W > dynamic.X || knowledge.W < 200 || dynamic.X > float32(size[0]-200) {
				t.Fatalf("columns overlap or squeeze: knowledge=%+v dynamic=%+v", knowledge, dynamic)
			}
			if tt.HasText("下一页") || tt.HasText("上一页") {
				t.Fatal("obsolete pagination visible")
			}
			day := time.Now().Format("2006-01-02")
			if err := tt.Click(day + " · 新增 4 条记忆"); err != nil {
				t.Fatal(err)
			}
			if a.overviewState.Day != day {
				t.Fatal("date not selected")
			}
			if err := tt.Click("返回最近记忆"); err != nil {
				t.Fatal(err)
			}
			if a.overviewState.Day != "" {
				t.Fatal("date not cleared")
			}
			if err := tt.Click("失败操作：failed"); err != nil {
				t.Fatal(err)
			}
			if !tt.HasText("连接管道已断开") || !tt.HasText("BrokenPipeError") || !tt.HasText("展开技术信息") {
				t.Fatal("failure detail dialog missing human-readable explanation or collapsed tech toggle")
			}
			if tt.HasText("fixture-row") {
				t.Fatal("technical row ID should be collapsed by default")
			}
			if err := tt.Click("展开技术信息"); err != nil {
				t.Fatal(err)
			}
			if !tt.HasText("fixture-row") || !tt.HasText("收起技术信息") {
				t.Fatal("expanded technical section missing record ID")
			}
			if err := tt.Click("复制诊断信息"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(tt.Clipboard(), "fixture-run") || a.overviewState.CopiedEvent != "failed" || !tt.HasText("已复制诊断信息 · 不含凭据或会话正文") {
				t.Fatal("diagnostic clipboard/feedback missing")
			}
			// Close diagnostic modal before checking project layout.
			if err := tt.Click("关闭"); err != nil {
				t.Fatal(err)
			}
			if a.overviewState.ExpandedEvent != "" || tt.HasText("任务失败详情") {
				t.Fatal("failure detail dialog did not close")
			}
			if tt.HasText("项目入口") {
				t.Fatal("obsolete project grid visible on V4 overview")
			}
			footer, _ := tt.Find("服务 · 已连接")
			if footer.Y > float32(size[1]) || footer.Y < float32(size[1]-70) {
				t.Fatalf("sidebar footer moved: %+v", footer)
			}
			a.overviewState.SidebarScroll.Y = a.overviewState.SidebarScroll.MaxY
			tt.Frame()
			if err := tt.Click(fmt.Sprintf("全部 %d", len(a.Config.Projects))); err != nil {
				t.Fatal(err)
			}
			if !tt.HasText("Project 12") {
				t.Fatal("all projects dialog missing Project 12")
			}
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
	if !tt.HasText("读取中…") || tt.HasText("暂无记忆") || !tt.HasText("—") {
		t.Fatal("loading masquerades as zero/empty")
	}
	fixtureImage(t, tt, "loading")
	v.Loaded = true
	v.RawLoaded = true
	v.Loading = false
	v.ActivityLoaded = true
	v.ActivityLoading = false
	tt.Frame()
	if !tt.HasText("暂无记忆") || !tt.HasText("暂无动态") {
		t.Fatal("successful empty missing")
	}
	fixtureImage(t, tt, "empty")
	v.Snapshot.Knowledge = []Item{{ID: "kept", Title: "Last valid knowledge"}}
	v.Snapshot.Raw = 9
	v.Error = "fixture timeout"
	v.ActivityError = "fixture unavailable"
	v.Loading = true
	tt.Frame()
	if !tt.HasText("Last valid knowledge") || !tt.HasText("9") {
		t.Fatal("partial failure removed good content")
	}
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
			if left.H < 350 || right.H < 350 || left.H-right.H < -2 || left.H-right.H > 2 {
				t.Fatalf("dual columns did not fill remaining height evenly: %+v %+v", left, right)
			}
			if d := left.Y - right.Y; d < -2 || d > 2 {
				t.Fatal("panel tops differ", left, right)
			}
			if len(a.overviewDisplayedRows(time.Now())) != 20 || !tt.HasText("Synthetic event 49") || tt.HasText("Synthetic event 50") {
				t.Fatal("list caps incorrect")
			}
			if tt.HasText("下一页") || tt.HasText("查看全部动态") || tt.HasText("加载更多动态") {
				t.Fatal("obsolete footer controls visible")
			}
			tt.Scroll(right.X+20, right.Y+80, 0, 180)
			if v.ActivityScroll.Y <= 0 || v.KnowledgeScroll.Y != 0 {
				t.Fatal("activity scroll leaked")
			}
			tt.Scroll(left.X+20, left.Y+80, 0, 180)
			if v.KnowledgeScroll.Y <= 0 {
				t.Fatal("knowledge scroll failed")
			}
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
	if !ok {
		t.Fatal("missing search trigger")
	}
	if search.X+search.W < 980-sp4-1 || search.X+search.W > 980-sp4+1 {
		t.Fatalf("toolbar does not align with V4 titlebar right inset: search=%+v", search)
	}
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
	if a.overviewSourceFloor[p] != 2 {
		t.Fatal("visit did not capture the old source boundary")
	}
	// A newly followed source still unwinds once, stopping at that boundary.
	p.History = append(p.History, Item{ID: "new-source-parent"})
	a.returnToOverview()
	if a.page != "知识" || len(p.History) != 2 || a.overviewSourceFloor[p] != 2 {
		t.Fatal("new source did not stop at the visit boundary")
	}
	a.returnToOverview()
	if a.page != "总览" || len(p.History) != 2 {
		t.Fatal("old reading history consumed the homepage return")
	}
	if a.overviewState.Day != "2026-11-13" || a.overviewState.Offset != 3 || a.overviewState.Scroll.Y != 123 {
		t.Fatal("homepage state lost")
	}
	// A new explicit item selection owns a fresh source stack, even if this
	// pane had an older stack when it was re-entered from the homepage.
	a.navigate("知识", 0)
	a.selectItem(p, Item{ID: "new-item"})
	if a.overviewSourceFloor[p] != 0 {
		t.Fatal("new item retained the old source boundary")
	}
	p.History = []Item{{ID: "new-item"}}
	a.returnToOverview()
	if a.page != "知识" || len(p.History) != 0 {
		t.Fatal("fresh source did not return to its item")
	}
	a.returnToOverview()
	if a.page != "总览" {
		t.Fatal("fresh item did not return to homepage")
	}
}

func TestOverviewRefreshFailureKeepsViewAndExpandedPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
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
	if v.Snapshot.Raw != 9 || len(v.Snapshot.Knowledge) != 1 || v.Day != "2026-11-12" || v.Offset != 3 || v.Scroll.Y != 123 || v.ActivityScroll.Y != 42 || v.ActivityLimit != 60 || v.ExpandedEvent != "failed" || v.ExpandedReport != "kept report" || !v.ActivityExpanded || !v.AllProjects {
		t.Fatal("refresh reset valid content or view state")
	}
	if v.Error == "" || v.ActivityError == "" {
		t.Fatal("refresh failure hidden")
	}
}

func TestOverviewTitleKeepsReadableSentenceForTwoLineLayout(t *testing.T) {
	body := "docs/development.md documents config/daily-runtime.example.json fields, credentials and the daily development workflow. Another sentence."
	i := Item{Kind: "知识", Document: &Document{Name: "generated.txt"}, Body: body, BodyLoaded: true}
	// Reuse the existing readable sentence parser, with a homepage-only bound.
	i.Document.Name = ""
	got := overviewReadingTitle(i)
	if got != strings.Split(body, ". Another")[0]+"." {
		t.Fatalf("unexpected title %q", got)
	}
	if len([]rune(firstReadingSentence(body))) > 81 {
		t.Fatal("other reading title limit changed")
	}
}

func TestOverviewDirectoryRefreshPreservesDateAndRejectsStaleCallbacks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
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
	if v.Day != "2026-11-13" || v.ExpandedEvent != "kept" {
		t.Fatal("display metadata changed content identity")
	}
	// Hold the bootstrap response, change the range, then execute the old callback.
	oldBootstrap := <-updates
	a.Config.Common = []Project{{Dataset: "new-common"}}
	a.Client.Config = a.Config
	a.loadOverview()
	v.Day = "2026-11-12"
	oldBootstrap()
	if !v.Loading || !v.ActivityLoading || v.Day != "2026-11-12" || v.Offset != 3 || v.Scroll.Y != 100 || v.ActivityLimit != 40 {
		t.Fatal("old callback changed new range/selection")
	}
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
}

func TestOverviewCurrentRuntimeReadOnly(t *testing.T) {
	path := os.Getenv("MEMLANE_OVERVIEW_READONLY_CONFIG")
	if path == "" {
		t.Skip("explicit live read-only check only")
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	a := New(cfg, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	control, ok := a.accessClient()
	if !ok {
		t.Fatal("explicit live overview check requires the control plane")
	}
	directory, err := control.directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.applyAccessDirectory(directory)
	resp, err := control.overviewBootstrap(ctx, "", 365, 20, 50, 50)
	if err != nil {
		t.Fatal(err)
	}
	projects := overviewProjects(a.Config)
	snapshot, days, _, _ := buildOverviewFromV2Bootstrap(projects, resp, 50)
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
	if snapshot.Raw != sessions+documents || len(snapshot.Knowledge) > min(20, resp.TotalKnowledgeCount) {
		t.Fatal("bootstrap totals or recent limit inconsistent with the rendered overview")
	}
	seen := map[string]bool{}
	for _, item := range snapshot.Knowledge {
		if !allowed[item.Dataset] || seen[item.Key()] {
			t.Fatal("recent knowledge contains a foreign or duplicate document", item.Key())
		}
		seen[item.Key()] = true
	}
	first, err := firstUseDays(a.Config, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	statePath := cfg.ClientStateFile
	if statePath == "" {
		statePath = filepath.Join(filepath.Dir(path), "client-state.json")
	}
	state, _ := os.ReadFile(statePath)
	receipt := map[string]any{"checked_at": time.Now().UTC().Format(time.RFC3339), "source": "live official read-only; client date association only, no official/model/index writes", "knowledge": resp.TotalKnowledgeCount, "raw_sessions": sessions, "raw_documents": documents, "raw_total": snapshot.Raw, "knowledge_dates": days, "used_days": first, "client_state_sha256": fmt.Sprintf("%x", sha256.Sum256(state)), "projects": len(a.Config.Projects), "scopes": len(overviewProjects(a.Config))}
	data, _ := json.MarshalIndent(receipt, "", "  ")
	if dir := os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE"); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "official-readonly.json"), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(string(data))
}

func TestOverviewRefreshKeepsResolvedTitles(t *testing.T) {
	const title = "Resolved first sentence."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/overview/bootstrap":
			json.NewEncoder(w).Encode(v2OverviewBootstrapResponse{
				RecentItems: []v2KnowledgeItem{{DocID: "k", DatasetID: "p", Title: title, ContentHash: "stable"}},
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
	if len(v.Snapshot.Knowledge) != 1 || v.Snapshot.Knowledge[0].Title != title {
		t.Fatal("bootstrap did not provide the resolved title", v.Snapshot.Knowledge, v.Error)
	}
	a.recentScope = "already preheated old catalog"
	a.loadOverview()
	if v.Snapshot.Knowledge[0].Title != title {
		t.Fatal("refresh hid the resolved title before publication")
	}
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
	if v.Snapshot.Knowledge[0].Title != "Resolved first sentence." || a.recentScope != "" {
		t.Fatal("catalog publication lost readable title or blocked title hydration")
	}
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
			if err := tt.Click("失败操作：" + parent.Run); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"提炼记忆 · 失败详情", "连接超时", "ConnectTimeout", "提炼记忆流水线", "23 分 53 秒", "展开技术信息"} {
				if !tt.HasText(want) {
					t.Fatalf("%s collapsed dialog missing %q", tc.name, want)
				}
			}
			if tt.HasText(child.Run) {
				t.Fatalf("%s dialog leaked raw child run ID before expanding tech info", tc.name)
			}
			fixtureImage(t, tt, "failure-dialog-"+tc.name+"-collapsed")

			if err := tt.Click("展开技术信息"); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"收起技术信息", child.Run, a.Config.ServiceCommit} {
				if !tt.HasText(want) {
					t.Fatalf("%s expanded dialog missing %q", tc.name, want)
				}
			}
			fixtureImage(t, tt, "failure-dialog-"+tc.name+"-expanded")

			if err := tt.Click("关闭"); err != nil {
				t.Fatal(err)
			}
			if a.overviewState.ExpandedEvent != "" {
				t.Fatalf("%s dialog did not close", tc.name)
			}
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
	if !tt.HasText("已显示 20 条，共 80 条") || len(a.overviewDisplayedRows(time.Now())) != 20 {
		t.Fatal("initial range not clear")
	}
	clickProjectUI(t, tt, "显示全部")
	if !tt.HasText("已显示 80 条，共 80 条") || len(a.overviewDisplayedRows(time.Now())) != 80 {
		t.Fatal("show-all did not expose the full date")
	}
	clickProjectUI(t, tt, "返回最近记忆")
	if v.Day != "" || v.ShowAllForDay || len(a.overviewDisplayedRows(time.Now())) != 20 {
		t.Fatal("recent range did not reset")
	}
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
	if !ok {
		t.Fatal("calendar heading missing")
	}
	v.Loaded, v.RawLoaded, v.Loading = true, true, false
	tt.Frame()
	after, _ := tt.Find(heading)
	if math.Abs(float64(before.X-after.X)) > .5 || math.Abs(float64(before.Y-after.Y)) > .5 || math.Abs(float64(before.H-after.H)) > .5 {
		t.Fatalf("statistics loading completion shifts heatmap: before=%+v after=%+v", before, after)
	}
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
				if tt.HasText(unwanted) {
					t.Fatalf("[%s] initial knowledge load flashed %q: %v", appearance, unwanted, tt.Texts())
				}
			}

			s.Loaded = true
			s.Loading = true
			s.Items = []Item{{ID: "pending-k", Dataset: "ds", Kind: "知识"}}
			tt.Frame()
			for _, unwanted := range []string{"正在读取…", "更新中", "正在刷新"} {
				if tt.HasText(unwanted) {
					t.Fatalf("[%s] knowledge refresh flashed %q: %v", appearance, unwanted, tt.Texts())
				}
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
				if tt.HasText(unwanted) {
					t.Fatalf("[%s] raw records refresh flashed %q: %v", appearance, unwanted, tt.Texts())
				}
			}
			raw.Items = nil
			raw.Selected = nil
			tt.Frame()
			if !tt.HasText("此项目暂无文档") {
				t.Fatalf("[%s] empty raw records disappeared during background refresh: %v", appearance, tt.Texts())
			}

			// 3. 项目 -> 图谱：a.graphController.Loading=true 时工具栏无“正在读取…”。
			a.page = "图谱"
			a.graphController.Mode = "实体关系"
			a.graphController.Loading = true
			tt.Frame()
			if tt.HasText("正在读取…") || !tt.HasText("刷新图谱") {
				t.Fatalf("[%s] graph toolbar flashed loading text or hid action: %v", appearance, tt.Texts())
			}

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
			q.BacklogLoading = true
			stt := ui.NewTester(sa.View, 1200, 820)
			for _, unwanted := range []string{"更新中…", "正在读取消息状态…", "0 条记录", "0 份文档"} {
				if stt.HasText(unwanted) {
					t.Fatalf("[%s] unloaded project queue flashed %q: %v", appearance, unwanted, stt.Texts())
				}
			}

			q.Loaded = true
			q.Loading = true
			stt.Frame()
			if stt.HasText("更新中…") {
				t.Fatalf("[%s] loaded project queue flashed 更新中…: %v", appearance, stt.Texts())
			}

			// 5. 全局设置 -> Agent 连接 / 服务：按钮不抖动为“检测中…”，未载入不用“正在读取连接状态…”。
			sa.page = "设置"
			sa.settingsOrigin = nil
			sa.access.SettingsSection = "Agent 连接"
			sa.settingsController.IntegrationState().Loaded = false
			sa.settingsController.IntegrationState().Loading = true
			sa.settingsController.IntegrationState().Error = ""
			stt.Frame()
			if !stt.HasText("重新检测") || stt.HasText("检测中…") || stt.HasText("正在读取连接状态…") {
				t.Fatalf("[%s] agent settings flashed loading text: %v", appearance, stt.Texts())
			}

			sa.access.SettingsSection = "服务"
			sa.monitor.Polling = true
			sa.monitor.LastCheckedAt = time.Now()
			stt.Frame()
			if !stt.HasText("重新检查") || stt.HasText("检测中…") {
				t.Fatalf("[%s] service card check button flashed 检测中…: %v", appearance, stt.Texts())
			}

			// 6. 用户画像：切到已生成来源但正文读取中时，不闪出“尚未从 … 导入画像”。
			pa := profileUIFixture(t)
			setTestAppearance(t, pa, appearance)
			pa.userProfiles.Body = ""
			pa.userProfiles.Reading = true
			ptt := ui.NewTester(pa.View, 1200, 820)
			if ptt.HasText("尚未从 Codex 导入画像") {
				t.Fatalf("[%s] user profile flashed empty import CTA while body was loading: %v", appearance, ptt.Texts())
			}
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
	failed := activityRow{ID: "failure-row", Run: "run-id", Dataset: "p", Operation: "recall", Origin: "api", ErrorClass: "BrokenPipeError", Created: "2026-11-13T03:34:38.850027", Outcome: "failed"}
	event := overviewEvent{Key: "run-id", Title: "召回记忆", State: "失败", Project: "Project", At: time.Date(2026, 11, 13, 3, 34, 38, 0, time.UTC), Failures: []activityRow{failed}}
	report := failureReport(event, Config{OfficialData: root, ServiceURL: "http://user:secret-url-password@127.0.0.1:61255/?key=secret-query-token", TokenFile: "secret-token-file", ServiceCommit: "fixed-commit"})
	for _, want := range []string{"BrokenPipeError", "run-id", "failure-row", "_flush_std_streams", "fixed-commit", "127.0.0.1:61255"} {
		if !strings.Contains(report, want) {
			t.Fatalf("missing %q in report", want)
		}
	}
	for _, secret := range []string{"secret-log-token", "private-session-text", "private-error-payload", "secret-url-password", "secret-query-token", "secret-token-file", "Authorization:"} {
		if strings.Contains(report, secret) {
			t.Fatalf("sensitive payload copied: %s", secret)
		}
	}
	if !strings.Contains(report, "尚未按任务 ID 精确确认") {
		t.Fatal("temporal candidate claimed to be an exact join")
	}
	failed.Created = "2026-11-13T06:00:00Z"
	if got := failureLogCandidate(root, failed); got != "" {
		t.Fatal("unrelated historical log matched")
	}
}

func TestOverviewFailureReportDoesNotInventMissingDetails(t *testing.T) {
	event := overviewEvent{Key: "x", State: "失败"}
	report := failureReport(event, Config{})
	if !strings.Contains(report, "官方未返回失败详情") || !strings.Contains(report, "发生时间：时间未知") || strings.Contains(report, "BrokenPipeError") {
		t.Fatal("invented failure context")
	}
}

func TestOverviewChildFailureRetainsItsOriginalDiagnosticIdentity(t *testing.T) {
	rows := []activityRow{
		{ID: "accepted", Run: "operation", Dataset: "p", Operation: "improve", Background: true, Outcome: "succeeded", Created: "2026-11-13T03:30:53Z"},
		{ID: "failed-row", Run: "pipeline", Parent: "operation", Dataset: "p", Pipeline: "memify_pipeline", ErrorClass: "BrokenPipeError", Outcome: "failed", Status: "DATASET_PROCESSING_ERRORED", Created: "2026-11-13T03:30:52Z"},
	}
	events := aggregateActivity(rows, []Project{{Dataset: "p", Name: "Project"}})
	if len(events) != 1 || events[0].State != "失败" || len(events[0].Failures) != 1 || events[0].Failures[0].Run != "pipeline" {
		t.Fatalf("child failure lost: %+v", events)
	}
	if eventFailureReason(events[0]) != "连接管道已断开" {
		t.Fatal("human readable error missing")
	}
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
	detail := buildFailureDetail(event, cfg, cst)
	if detail.ReasonLabel != "连接超时" || detail.ErrorClass != "ConnectTimeout" {
		t.Fatalf("unexpected primary reason: %+v", detail)
	}
	if detail.StageLabel != "提炼记忆流水线" || detail.StageRaw != "memify_pipeline" {
		t.Fatalf("unexpected stage: %+v", detail)
	}
	if detail.FailureCount != 1 || len(detail.Items) != 1 {
		t.Fatalf("expected parent wrapper collapsed from Items, got count=%d items=%+v", detail.FailureCount, detail.Items)
	}
	if detail.Items[0].LocalTime != "2026/11/21 04:20:26 – 04:21:42" || detail.Items[0].Duration != "1 分 16 秒" {
		t.Fatalf("unexpected child local time/duration: %+v", detail.Items[0])
	}
	if len(detail.TechRecords) != 2 || detail.TechRecords[0].StageRaw != "memify_pipeline" || !detail.TechRecords[1].IsParentWrapper {
		t.Fatalf("unexpected tech records ordering/wrapper flag: %+v", detail.TechRecords)
	}

	// Child missing Started/Ended borrows outer parent timing window for readability (23m53s)
	// while TechRecords keeps raw empty UTC fields untouched.
	childNoTiming := child
	childNoTiming.Started, childNoTiming.Ended = "", ""
	eventBorrowed := event
	eventBorrowed.Failures = []activityRow{parent, childNoTiming}
	borrowed := buildFailureDetail(eventBorrowed, cfg, cst)
	if borrowed.LocalTime != "2026/11/21 03:57:53 – 04:21:46" || borrowed.Duration != "23 分 53 秒" {
		t.Fatalf("unexpected borrowed window: time=%q dur=%q", borrowed.LocalTime, borrowed.Duration)
	}
	if borrowed.TechRecords[0].StartedUTC != "" || borrowed.TechRecords[0].EndedUTC != "" {
		t.Fatalf("raw tech record fabricated child timestamps: %+v", borrowed.TechRecords[0])
	}

	report := failureReport(event, cfg)
	if idxErr, idxParent := strings.Index(report, "ConnectTimeout"), strings.Index(report, "操作：提炼记忆任务（improve）"); idxErr < 0 || idxParent < 0 || idxErr > idxParent {
		t.Fatalf("expected ConnectTimeout prioritized before improve wrapper in report:\n%s", report)
	}
	if strings.Contains(report, "错误类型：\n") || strings.Contains(report, "父操作 ID：\n") {
		t.Fatalf("report retained blank label lines:\n%s", report)
	}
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
	detail := buildFailureDetail(event, Config{}, time.UTC)
	if detail.FailureCount != 2 || len(detail.Items) != 2 {
		t.Fatalf("expected 2 merged failures, got %+v", detail)
	}
	if detail.Items[0].ErrorClass != "BadGatewayError" || detail.Items[1].ErrorClass != "ConnectTimeout" {
		t.Fatalf("expected newest failure first, got %+v", detail.Items)
	}
}

func TestOverviewFailureDurationLocalWindowAndExplanations(t *testing.T) {
	if got := formatDurationZH(400 * time.Millisecond); got != "小于 1 秒" {
		t.Fatalf("sub-second=%q", got)
	}
	if got := formatDurationZH(42 * time.Second); got != "42 秒" {
		t.Fatalf("seconds=%q", got)
	}
	if got := formatDurationZH(5 * time.Minute); got != "5 分钟" {
		t.Fatalf("exact minutes=%q", got)
	}
	if got := formatDurationZH(23*time.Minute + 52528*time.Millisecond); got != "23 分 53 秒" {
		t.Fatalf("minutes+seconds=%q", got)
	}
	if got := formatDurationZH(2*time.Hour + 15*time.Minute); got != "2 小时 15 分" {
		t.Fatalf("hours+minutes=%q", got)
	}
	cst := time.FixedZone("CST", 8*3600)
	win, dur := formatLocalWindow("2026-11-20T15:50:00Z", "2026-11-20T16:10:00Z", "", time.Time{}, cst)
	if win != "2026/11/20 23:50:00 – 2026/11/21 00:10:00" || dur != "20 分钟" {
		t.Fatalf("cross-day window=%q dur=%q", win, dur)
	}
	fb, fbDur := formatLocalWindow("", "", "", time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC), cst)
	if fb != "2026/11/20 20:00:00" || fbDur != "" {
		t.Fatalf("fallback=%q dur=%q", fb, fbDur)
	}
	if unk, _ := formatLocalWindow("", "", "", time.Time{}, cst); unk != "时间未知" {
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
		"":                          "官方未提供详细原因",
		"CustomError":               "CustomError",
		"engine_unavailable":        "提炼服务暂时无法连接",
		"engine_internal_error":     "记忆提炼内部出错",
		"engine_timeout":            "提炼服务响应超时",
		"context_deadline_exceeded": "提炼服务响应超时",
		"capture_paused":            "自动采集已暂停",
		"capture_filtered":          "因采集规则未采集",
	} {
		exp := describeFailureClass(class)
		if exp.Label != want || exp.Summary == "" || exp.Hint == "" {
			t.Fatalf("class=%q got=%+v wantLabel=%q", class, exp, want)
		}
	}
}

// Verify the SDK rendering seam, including scope isolation, rather than
// snapshotting the homepage's individual style constants.
func TestOverviewAntialiasingKeepsGeometryAndSiblingRendering(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Core Text rendering check")
	}
	render := func(flat bool) (*image.RGBA, ui.Rect, ui.Rect) {
		theme := *ui.LightTheme()
		theme.Antialiased = flat
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Background(ui.Hex("#ffffff")).Children(func() {
				ui.Themed(c, &theme).Height(70).FillWidth().Children(func() {
					ui.Text(c, "Memory connected 项目记忆").FontSize(22).FontWeight(400).TextColor(ui.Hex("#748395"))
				})
				ui.Text(c, "Sibling reading remains unchanged").FontSize(16).FontWeight(400).TextColor(ui.Hex("#748395"))
			})
		}, 400, 120)
		text, _ := tt.Find("Memory connected 项目记忆")
		sibling, _ := tt.Find("Sibling reading remains unchanged")
		name := "font-normal"
		if flat {
			name = "font-antialiased"
		}
		fixtureImage(t, tt, name)
		return tt.Image(), text, sibling
	}
	normal, nBox, nSibling := render(false)
	flat, fBox, fSibling := render(true)
	if nBox != fBox || nSibling != fSibling {
		t.Fatal("antialiasing changed layout geometry")
	}
	coverage := func(im *image.RGBA, box ui.Rect) uint64 {
		var sum uint64
		for y := int(box.Y); y < int(box.Y+box.H); y++ {
			for x := int(box.X); x < int(box.X+box.W); x++ {
				p := im.RGBAAt(x, y)
				sum += uint64(255-p.R) + uint64(255-p.G) + uint64(255-p.B)
			}
		}
		return sum
	}
	n, f := coverage(normal, nBox), coverage(flat, fBox)
	if f >= n {
		t.Fatalf("opt-in did not reduce Core Text smoothing coverage: normal=%d flat=%d", n, f)
	}
	for y := 70; y < 120; y++ {
		for x := 0; x < 400; x++ {
			if normal.RGBAAt(x, y) != flat.RGBAAt(x, y) {
				t.Fatal("homepage antialiasing leaked into sibling rendering")
			}
		}
	}
	t.Logf("same geometry, coverage normal=%d antialiased=%d, sibling unchanged", n, f)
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
	grouped := groupOverviewFailures(rows)
	if len(grouped) != 4 || grouped[0].Title != "daily-cli 失败 ×2" || len(grouped[0].Failures) != 2 {
		t.Fatal("same failure was not grouped independently per project")
	}
	report := failureReport(grouped[0], Config{})
	if !strings.Contains(report, "one") || !strings.Contains(report, "two") || len(rows[0].Failures) != 0 {
		t.Fatal("grouping lost diagnostics or modified original activity data")
	}
}

func TestProjectMiddleNamesAndKnowledgePreview(t *testing.T) {
	a := middleProjectName("memlane-ollama-thinking-coding-model-a")
	b := middleProjectName("memlane-ollama-thinking-coding-model-b")
	if a == b || !strings.HasSuffix(a, "del-a") || !strings.Contains(a, "…") {
		t.Fatal("project suffix identity was lost")
	}
	if knowledgePreview("python3 -m unittest -v passes 4 tests with 0 failures") != "python3 -m unittest -v passes 4 tests with 0 failures" {
		t.Fatal("test output was rewritten")
	}
	item := Item{Kind: "知识", Title: "python3 -m unittest -v passes 4 tests with 0 failures"}
	if projectDisplayTitle(item) != "" {
		t.Fatal("list preview became a fabricated detail title")
	}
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
	if a.refreshOverviewIfDue(now) {
		t.Fatal("background window polled")
	}
	a.windowInactive = false
	a.searchUI.Open = true
	if a.refreshOverviewIfDue(now) {
		t.Fatal("search overlay triggered refresh")
	}
	a.searchUI.Open = false
	if !a.refreshOverviewIfDue(now) || a.refreshOverviewIfDue(now) {
		t.Fatal("due refresh missing or overlapped")
	}
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
	if v.Day != "2026-11-13" || v.Offset != 3 || v.Scroll.Y != 81 || v.ActivityScroll.Y != 29 || !v.ActivityExpanded || v.ExpandedEvent != "kept" || v.Snapshot.Raw != 17 {
		t.Fatal("automatic refresh lost valid content or reading state")
	}
	if a.refreshOverviewIfDue(time.Now()) {
		t.Fatal("failure ignored poll interval")
	}
	a.overview.RefreshAt = now.Add(-overviewRefreshInterval)
	a.SetWindowActive(false)
	a.SetWindowActive(true)
	drainReading(t, updates, func() bool { return v.Loading })
	if !v.Loading {
		t.Fatal("foreground did not refresh stale homepage")
	}
	drainReading(t, updates, func() bool { return !v.Loading && !v.ActivityLoading })
}
