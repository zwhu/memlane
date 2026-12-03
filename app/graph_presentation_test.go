package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	appgraph "github.com/zwhu/memlane/app/graph"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/app/shell"
)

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
	if !tt.HasText("实体关系") {
		t.Fatal("graph heading absent")
	}
	if tt.HasText("代码图谱") {
		t.Fatal("retired code graph mode still visible")
	}
	_ = filter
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

	if !tt.HasText("预览建图范围") || !tt.HasText("刷新图谱") {
		t.Fatal("entity graph toolbar missing V4 action buttons")
	}

	// Entity node source lookup sets SourceError without polluting graph-level Error.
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
	if tt.HasText("代码图谱") || tt.HasText("关闭代码索引") || tt.HasText("更新代码图谱") {
		t.Fatal("retired static code graph controls still visible in graph toolbar")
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
	a.page = "图谱"
	a.graphController.Mode = "实体关系"
	a.loadGraphPending(p)
	drainReading(t, updates, func() bool { return !a.graphPending.Busy })
	tt := ui.NewTester(a.View, 1200, 820)
	// MyGo Texts includes both the button's accessibility label and its visible text.
	hasSinglePreviewButton := func() bool { return strings.Count(strings.Join(tt.Texts(), "\n"), "预览建图范围") == 2 }
	const pending = "当前可建图：缓存中的 2 个会话 · 47 条工具记录 · 建图消耗较多 LLM Token"
	if !tt.HasText(pending) || !hasSinglePreviewButton() {
		t.Fatal("pending official scope is not visible", tt.Texts())
	}
	fixtureImage(t, tt, "graph-pending-hint")
	for _, status := range []string{"queued", "running", "stopping"} {
		a.graphPending.Preview.Job = &settings.ToolGraphJob{Status: status}
		tt.Frame()
		if !tt.HasText(pending+"（已有建图任务进行中）") || !hasSinglePreviewButton() {
			t.Fatalf("active scope %s did not retain a single preview action: %v", status, tt.Texts())
		}
	}
	a.graphPending.Preview.Steps = 0
	tt.Frame()
	if !tt.HasText("已有建图任务进行中") || !hasSinglePreviewButton() {
		t.Fatal("active job should remain visible when there is no new scope", tt.Texts())
	}
	a.graphPending.Preview.Job = nil
	tt.Frame()
	if tt.HasText(pending) || tt.HasText("已有建图任务进行中") || !hasSinglePreviewButton() {
		t.Fatal("empty scope should keep only the toolbar preview action", tt.Texts())
	}
	a.graphPending.Preview = nil
	a.graphPending.Error = "暂无法核对可建图的工具记录"
	tt.Frame()
	if !tt.HasText("暂无法核对可建图的工具记录") {
		t.Fatal("failure silently shown as no pending work")
	}
	other := p
	other.ID = "another"
	tt = ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.graphPendingHint(c, other) }) }, 1200, 820)
	if tt.HasText("暂无法核对可建图的工具记录") {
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
	if !tt.HasText("正在核对可建图的工具记录…") || tt.HasText("预览建图范围") {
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
