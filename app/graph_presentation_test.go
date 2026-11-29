package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane"
	appgraph "github.com/zwhu/memlane/app/graph"
	"github.com/zwhu/memlane/app/shell"
)

func TestProjectGraphTabsStayAlignedAcrossPages(t *testing.T) {
	a := projectUIFixture()
	tt := ui.NewTester(a.View, 1200, 820)
	knowledge, ok := tt.Find("记忆")
	if !ok {
		t.Fatal("knowledge tab absent")
	}
	clickProjectUI(t, tt, "图谱")
	for frame := 0; frame < 12; frame++ {
		tt.Frame()
		graph, ok := tt.Find("记忆")
		if !ok || graph.Y != knowledge.Y || graph.X != knowledge.X || graph.H != knowledge.H {
			t.Fatalf("tabs moved on graph frame %d: knowledge=%+v graph=%+v", frame, knowledge, graph)
		}
		if a.page != "图谱" {
			t.Fatalf("graph selection changed during repaint: %s", a.page)
		}
	}
}

func TestProjectRefreshKeepsListAndReadingGeometry(t *testing.T) {
	a := projectUIFixture()
	s := a.state()
	s.Knowledge = knowledgeFeedState{Initialized: true}
	s.Items[0].Body = "Stable reading body"
	s.Selected.Title = "Stable list title"
	s.Selected.Body = "Stable reading body"
	tt := ui.NewTester(a.View, 1200, 820)
	list, ok := tt.Find("Stable reading body")
	if !ok {
		t.Fatal("list title absent")
	}
	s.Loading, s.Reading = true, true
	tt.Frame()
	afterList, _ := tt.Find("Stable reading body")
	if list != afterList {
		t.Fatalf("refresh moved content: list %+v -> %+v", list, afterList)
	}
}

func TestGraphIdenticalRefreshPreservesCanvasEpoch(t *testing.T) {
	g := &GraphHost{}
	p := shell.ProjectRef{ID: "p"}
	raw := []byte(`{"nodes":[{"id":"a","name":"A"}],"links":[],"color_maps":{}}`)
	if err := g.ApplyRaw(context.Background(), p, "ds", raw, nil); err != nil {
		t.Fatal(err)
	}
	epoch := g.Epoch()
	if err := g.ApplyRaw(context.Background(), p, "ds", raw, &epoch); err != nil {
		t.Fatal(err)
	}
	if g.Epoch() != epoch {
		t.Fatal("identical refresh replaces the official canvas frame")
	}
	stale := epoch - 1
	if err := g.ApplyRaw(context.Background(), p, "ds", raw, &stale); err == nil {
		t.Fatal("identical payload bypassed stale-result rejection")
	}
	changed := []byte(`{"nodes":[{"id":"a","name":"Updated"}],"links":[],"color_maps":{}}`)
	if err := g.ApplyRaw(context.Background(), p, "ds", changed, &epoch); err != nil {
		t.Fatal(err)
	}
	if g.Epoch() != epoch+1 {
		t.Fatal("changed graph was not published")
	}
}

func TestProjectRefreshKeepsResolvedTitleUntilHydration(t *testing.T) {
	d := lessonDocument()
	d.ContentHash = "stable"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			fmt.Fprint(w, "# Session learning (session s)\n\nResolved knowledge title.")
			return
		}
		json.NewEncoder(w).Encode([]Document{d})
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, Projects: []Project{{ID: "p", Dataset: d.Dataset}}}, nil)
	updates := make(chan func(), 100)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	a.syncReadingIdentity()
	s := a.state()
	s.Loaded = true
	s.Items = []Item{{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Document: &d, Title: "Resolved knowledge title.", ReadingState: "ready"}}
	defer func() {
		a.cancelTitles(s)
		if s.cancel != nil {
			s.cancel()
		}
	}()
	a.load(s)
	drainReading(t, updates, func() bool { return !s.Loading })
	if s.Items[0].Title != "Resolved knowledge title." {
		t.Fatalf("catalog refresh replaced readable title before hydration: %q", s.Items[0].Title)
	}
}

func TestProjectHeaderDividerAndFilterInsets(t *testing.T) {
	a := projectUIFixture()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "原始记录")
	recordTab, ok := tt.Find("记忆")
	if !ok {
		t.Fatal("record navigation absent")
	}
	divider, ok := tt.Find("Divider")
	if !ok {
		t.Fatal("raw-record split divider absent")
	}
	img := tt.Image()
	x := int(divider.X + divider.W/2)
	top, body := img.At(x, int(homeHeaderHeight+6)), img.At(x, 300)
	if top != body {
		t.Fatalf("divider stops below project tabs: x=%d header=%v body=%v", x, top, body)
	}
	clickProjectUI(t, tt, "原始记录")
	filter, ok := tt.Find("全部")
	if !ok {
		t.Fatal("record filter absent")
	}
	clickProjectUI(t, tt, "图谱")
	graph, ok := tt.Find("实体关系")
	if !ok {
		t.Fatal("graph filter absent")
	}
	// Project tabs and their secondary filters retain the same page baseline across views.
	if graph.Y != filter.Y || graph.X != filter.X {
		t.Fatalf("secondary filter insets differ: records=%+v graph=%+v", filter, graph)
	}
	graphTab, ok := tt.Find("记忆")
	if !ok || graphTab.X != recordTab.X || graphTab.Y != recordTab.Y {
		t.Fatalf("project tabs shifted between records and graph: %v %v", recordTab, graphTab)
	}
	clickProjectUI(t, tt, "记忆")
	knowledgeTab, ok := tt.Find("记忆")
	if !ok || knowledgeTab.X != recordTab.X || knowledgeTab.Y != recordTab.Y {
		t.Fatalf("project tabs shifted between records and knowledge: %v %v", recordTab, knowledgeTab)
	}
}

func TestGraphToolbarAndCodeGraphEmptyV4Alignment(t *testing.T) {
	a := projectUIFixture()
	a.Config.ProjectControl = &ProjectControlConfig{}
	a.page = "图谱"
	a.graphController.Mode = "实体关系"
	tt := ui.NewTester(a.View, 1200, 820)

	if !tt.HasText("工具消息转图谱") || !tt.HasText("刷新图谱") {
		t.Fatal("entity graph toolbar missing V4 action buttons")
	}

	// Switch to code graph (disabled) -> V4 empty state + primary CTA + codeStatus filtering.
	a.graphController.Mode = "代码结构"
	a.graphController.Error = "代码索引暂不可用"
	a.graphController.CodeStatus = "官方代码索引状态：全局缓存不应展示"
	tt.Frame()
	if !tt.HasText("代码图谱尚未开启") || !tt.HasText("开启代码图谱") || !tt.HasText("仅当前项目 · 由你选择是否开启") {
		t.Fatal("code graph empty state missing V4 elements or footer")
	}
	if !tt.HasText("代码索引暂不可用") {
		t.Fatal("code graph empty state hid graphError")
	}
	if tt.HasText("官方代码索引状态：全局缓存不应展示") {
		t.Fatal("code graph empty state leaked global restored codeStatus")
	}
	a.graphController.CodeStatus = "正在等待索引确认"
	tt.Frame()
	if !tt.HasText("正在等待索引确认") {
		t.Fatal("code graph empty state hid project-scoped codeStatus")
	}

	// Enable code graph -> toolbar shows V4 code index actions.
	a.Config.Projects[0].CodeEnabled = true
	a.graphController.Error = ""
	a.graphController.Selection = `{"id":"ent-1","name":"drainreading","stage":"entity","type":"Entity"}`
	a.Update = func(fn func()) { fn() }
	a.graphSource()
	if a.graphController.Error != "" {
		t.Fatalf("graphSource on entity node polluted graph-level Error: %q", a.graphController.Error)
	}
	if a.graphController.SourceError == "" {
		t.Fatal("graphSource on entity node did not set SourceError")
	}
	tt.Frame()
	if !tt.HasText("关闭代码索引") || !tt.HasText("更新代码图谱") || !tt.HasText("刷新图谱") {
		t.Fatal("enabled code graph toolbar missing V4 action buttons")
	}
}

func TestCodeActivityStatusHumanizedAndScoped(t *testing.T) {
	completed := formatCodeActivityStatus(codeActivityState{
		Status:        "DATASET_PROCESSING_COMPLETED",
		Run:           "807eee39-a3d0-47a6-b597-a0ad9082657f",
		LatestEndedAt: "2026-11-12T18:00:12Z",
	})
	if strings.Contains(completed, "DATASET_PROCESSING_COMPLETED") || strings.Contains(completed, "807eee39") {
		t.Fatalf("completed code status leaked raw enum or run UUID: %q", completed)
	}
	if !strings.Contains(completed, "代码图谱已就绪") || !strings.Contains(completed, "更新代码图谱") {
		t.Fatalf("completed code status missing humanized manual-update hint: %q", completed)
	}

	active := formatCodeActivityStatus(codeActivityState{Active: true, Status: "DATASET_PROCESSING_STARTED"})
	if !strings.Contains(active, "正在更新中") {
		t.Fatalf("active code status not humanized: %q", active)
	}

	empty := formatCodeActivityStatus(codeActivityState{})
	if !strings.Contains(empty, "尚未生成代码图谱") {
		t.Fatalf("empty code status not humanized: %q", empty)
	}

	// Disabled project must also suppress new humanized global restored code status strings.
	a := projectUIFixture()
	a.Config.ProjectControl = &ProjectControlConfig{}
	a.page = "图谱"
	a.graphController.Mode = "代码结构"
	a.graphController.CodeStatus = completed
	tt := ui.NewTester(a.View, 1200, 820)
	if tt.HasText(completed) {
		t.Fatalf("disabled code graph leaked humanized restored status: %q", completed)
	}

	// Enabled project renders the humanized code status strip inside window bounds.
	a.Config.Projects[0].CodeEnabled = true
	tt.Frame()
	strip, ok := tt.Find(completed)
	if !ok || strip.W <= 0 || strip.X+strip.W > 1200 {
		t.Fatalf("enabled code graph status strip missing or clipped: ok=%v rect=%+v", ok, strip)
	}
}

func TestEmbeddedGraphAssetsVerifyAndLazyLoad(t *testing.T) {
	// Constructing App without GraphAssets must not eagerly allocate or load graph assets.
	a := New(Config{}, nil)
	if a.graphController.Host != nil {
		t.Fatal("expected New(Config{}, nil) not to eagerly allocate GraphHost")
	}

	sub, err := fs.Sub(memlane.RuntimeAssets, "web/official-graph/dist")
	if err != nil {
		t.Fatalf("fs.Sub embedded graph assets failed: %v", err)
	}
	host, err := RegisterGraphFS(sub)
	if err != nil {
		t.Fatalf("RegisterGraphFS failed: %v", err)
	}
	for _, required := range []string{"index.html", "app.js", "app.css", "host.css", "build.json"} {
		if len(host.Asset(required)) == 0 {
			t.Fatalf("missing embedded graph asset %q", required)
		}
	}

	cached, err := loadEmbeddedGraphHost()
	if err != nil {
		t.Fatalf("loadEmbeddedGraphHost failed: %v", err)
	}
	if len(cached.Asset("app.js")) == 0 || cached == host {
		t.Fatalf("expected fresh GraphHost backed by cached verified embedded assets")
	}
}

func TestGraphPendingShowsOfficialUnprocessedScopeWithoutStartingWork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/projects/p/tool-graph/preview" {
			t.Error("unexpected mutation or project", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"session_count":2,"tool_steps":47,"review_token":"scope"}`)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(strings.Repeat("synthetic", 5)), 0600); err != nil {
		t.Fatal(err)
	}
	a := projectUIFixture()
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	p, _ := a.current()
	a.loadGraphPending(p)
	drainReading(t, updates, func() bool { return !a.graphPending.Busy })
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.graphPendingHint(c, p) }) }, 1200, 820)
	if !tt.HasText("另有 2 个会话、47 条工具调用消息（tool_message）未转图谱 · 体积大、耗 Token 多，一般无需转换") || !tt.HasText("查看详情") {
		t.Fatal("pending official scope is not visible", tt.Texts())
	}
	fixtureImage(t, tt, "graph-pending-hint")
	a.graphPending.Preview.Steps = 0
	tt.Frame()
	if tt.HasText("查看详情") {
		t.Fatal("empty scope displayed as pending")
	}
	a.graphPending.Preview = nil
	a.graphPending.Error = "未转图谱的工具调用消息暂无法核对"
	tt.Frame()
	if !tt.HasText("未转图谱的工具调用消息暂无法核对") {
		t.Fatal("failure silently shown as no pending work")
	}
	other := p
	other.ID = "another"
	tt = ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.graphPendingHint(c, other) }) }, 1200, 820)
	if tt.HasText("未转图谱的工具调用消息暂无法核对") {
		t.Fatal("scope leaked across projects")
	}

	// Busy state renders compact V4 banner without action button.
	a.graphPending = graphPendingState{
		Project:  p.ID,
		Dataset:  p.Dataset,
		Identity: a.readingIdentity,
		Revision: a.access.Directory.Revision,
		Busy:     true,
	}
	tt = ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.graphPendingHint(c, p) }) }, 1200, 820)
	if !tt.HasText("正在核对未转图谱的工具调用消息…") || tt.HasText("查看详情") {
		t.Fatal("busy graph pending banner state unexpected")
	}
}

func graphTestReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(time.Second):
		t.Fatal("graph worker failed to progress")
		var zero T
		return zero
	}
}

// The real failure was UI clear waiting for a renderer that itself needs UI
// progress. Keep the renderer stuck while exercising the actual state methods.
func TestGraphBlockedJSDoesNotBlockUIAndCoalescesLatest(t *testing.T) {
	updates := make(chan func(), 20)
	sent := make(chan string, 20)
	release := make(chan struct{})
	g := appgraph.NewTestHost(func(fn func()) { updates <- fn }, func(ctx context.Context, code string) (any, error) {
		sent <- code
		<-release // Model JS which has not completed, even after cancellation.
		return nil, errors.New("old renderer failed")
	})
	raw := json.RawMessage(`{"nodes":[{"id":"node"}],"links":[],"color_maps":{}}`)
	if err := g.ApplyRaw(context.Background(), shell.ProjectRef{ID: "old"}, "old-dataset", raw, nil); err != nil {
		t.Fatal(err)
	}
	graphTestReceive(t, sent)
	done := make(chan struct{})
	go func() {
		// This goroutine is the fixture's single UI owner; workers only enqueue updates.
		for n := 0; n < 50; n++ {
			g.Clear()
		}
		_ = g.ApplyRaw(context.Background(), shell.ProjectRef{ID: "latest"}, "latest-dataset", raw, nil)
		close(done)
	}()
	graphTestReceive(t, done)
	if !g.IsRendering() || !g.HasPending() {
		t.Fatal("latest frame not retained")
	}
	if len(sent) != 0 {
		t.Fatal("started overlapping render workers")
	}
	var reported []error
	g.SetOnRenderError(func(err error) { reported = append(reported, err) })
	close(release)
	graphTestReceive(t, updates)()
	code := graphTestReceive(t, sent)
	if !strings.Contains(code, `"project":"latest"`) || !strings.Contains(code, `"dataset":"latest-dataset"`) {
		t.Fatalf("stale pending frame rendered: %s", code)
	}
	if len(reported) != 0 {
		t.Fatal("old render error leaked into new scope")
	}
	graphTestReceive(t, updates)()
	if g.IsRendering() || g.HasPending() {
		t.Fatal("render queue did not settle")
	}
	if len(reported) != 1 {
		t.Fatal("current render failure was not reported")
	}
}

func TestGraphBindingStateIsDispatchedAndCancellationIsSafe(t *testing.T) {
	updates := make(chan func(), 1)
	g := appgraph.NewTestHost(func(fn func()) { updates <- fn }, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	mutated := false
	go func() { done <- g.OnUI(ctx, func() error { mutated = true; return nil }) }()
	update := graphTestReceive(t, updates)
	if mutated {
		t.Fatal("binding modified UI state on SDK worker")
	}
	cancel()
	if !errors.Is(graphTestReceive(t, done), context.Canceled) {
		t.Fatal("binding did not cancel")
	}
	update()
	if mutated {
		t.Fatal("canceled binding changed UI state")
	}
}

func TestGraphClearCancelsOutstandingJSWait(t *testing.T) {
	updates := make(chan func(), 2)
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	g := appgraph.NewTestHost(func(fn func()) { updates <- fn }, func(ctx context.Context, _ string) (any, error) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		return nil, ctx.Err()
	})
	raw := json.RawMessage(`{"nodes":[],"links":[],"color_maps":{}}`)
	if err := g.ApplyRaw(context.Background(), shell.ProjectRef{ID: "p"}, "ds", raw, nil); err != nil {
		t.Fatal(err)
	}
	graphTestReceive(t, started)
	g.Clear()
	graphTestReceive(t, canceled)
	graphTestReceive(t, updates)()
	graphTestReceive(t, started)
	g.Close()
	graphTestReceive(t, canceled)
	graphTestReceive(t, updates)()
	if g.IsRendering() || g.HasPending() {
		t.Fatal("closed graph retained pending work")
	}
}
