package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	appgraph "github.com/zwhu/memlane/app/graph"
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
	require(t, ok, "list title absent")
	s.Loading, s.Reading = true, true
	tt.Frame()
	afterList, _ := tt.Find("Stable reading body")
	requiref(t, list == afterList, "refresh moved content: list %+v -> %+v", list, afterList)
}

func TestGraphIdenticalRefreshPreservesCanvasEpoch(t *testing.T) {
	g := &GraphHost{}
	p := shell.ProjectRef{ID: "p"}
	raw := []byte(`{"nodes":[{"id":"a","name":"A"}],"links":[],"color_maps":{}}`)
	requireNoErr(t, g.ApplyRaw(context.Background(), p, "ds", raw, nil))
	epoch := g.Epoch()
	requireNoErr(t, g.ApplyRaw(context.Background(), p, "ds", raw, &epoch))
	require(t, g.Epoch() == epoch, "identical refresh replaces the official canvas frame")
	stale := epoch - 1
	if err := g.ApplyRaw(context.Background(), p, "ds", raw, &stale); err == nil {
		t.Fatal("identical payload bypassed stale-result rejection")
	}
	changed := []byte(`{"nodes":[{"id":"a","name":"Updated"}],"links":[],"color_maps":{}}`)
	requireNoErr(t, g.ApplyRaw(context.Background(), p, "ds", changed, &epoch))
	require(t, g.Epoch() == epoch+1, "changed graph was not published")
}

func TestProjectHeaderDividerAndFilterInsets(t *testing.T) {
	a := projectUIFixture()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "原始记录")
	recordTab, ok := tt.Find("记忆")
	require(t, ok, "record navigation absent")
	divider, ok := tt.Find("Divider")
	require(t, ok, "raw-record split divider absent")
	img := tt.Image()
	x := int(divider.X + divider.W/2)
	top, body := img.At(x, int(titlebarH+6)), img.At(x, 300)
	requiref(t, top == body, "divider stops below project tabs: x=%d header=%v body=%v", x, top, body)
	clickProjectUI(t, tt, "原始记录")
	filter, ok := tt.Find("全部")
	require(t, ok, "record filter absent")
	clickProjectUI(t, tt, "图谱")
	require(t, tt.HasText("实体关系"), "graph heading absent")
	require(t, !(tt.HasText("代码图谱")), "retired code graph mode still visible")
	_ = filter
	graphTab, ok := tt.Find("记忆")
	requiref(t, !(!ok || graphTab.X != recordTab.X || graphTab.Y != recordTab.Y), "project tabs shifted between records and graph: %v %v", recordTab, graphTab)
	clickProjectUI(t, tt, "记忆")
	knowledgeTab, ok := tt.Find("记忆")
	requiref(t, !(!ok || knowledgeTab.X != recordTab.X || knowledgeTab.Y != recordTab.Y), "project tabs shifted between records and knowledge: %v %v", recordTab, knowledgeTab)
}

func TestGraphToolbarAndCodeGraphEmptyV4Alignment(t *testing.T) {
	a := projectUIFixture()
	a.Config.ProjectControl = &ProjectControlConfig{}
	a.page = "图谱"
	a.graphController.Mode = "实体关系"
	tt := ui.NewTester(a.View, 1200, 820)

	require(t, tt.HasText("刷新图谱"), "entity graph toolbar missing refresh action button")
	require(t, !tt.HasText("预览建图范围"), "retired manual tool graph preview action still visible in graph toolbar")

	// Entity node source lookup sets SourceError without polluting graph-level Error.
	a.graphController.Error = ""
	a.graphController.Selection = `{"id":"ent-1","name":"drainreading","stage":"entity","type":"Entity"}`
	a.Update = func(fn func()) { fn() }
	a.graphSource()
	requiref(t, a.graphController.Error == "", "graphSource on entity node polluted graph-level Error: %q", a.graphController.Error)
	require(t, a.graphController.SourceError != "", "graphSource on entity node did not set SourceError")
	tt.Frame()
	require(t, !(tt.HasText("代码图谱") || tt.HasText("关闭代码索引") || tt.HasText("更新代码图谱")), "retired static code graph controls still visible in graph toolbar")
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
	requireNoErr(t, g.ApplyRaw(context.Background(), shell.ProjectRef{ID: "old"}, "old-dataset", raw, nil))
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
	require(t, !(!g.IsRendering() || !g.HasPending()), "latest frame not retained")
	require(t, len(sent) == 0, "started overlapping render workers")
	var reported []error
	g.SetOnRenderError(func(err error) { reported = append(reported, err) })
	close(release)
	graphTestReceive(t, updates)()
	code := graphTestReceive(t, sent)
	requiref(t, !(!strings.Contains(code, `"project":"latest"`) || !strings.Contains(code, `"dataset":"latest-dataset"`)), "stale pending frame rendered: %s", code)
	require(t, len(reported) == 0, "old render error leaked into new scope")
	graphTestReceive(t, updates)()
	require(t, !(g.IsRendering() || g.HasPending()), "render queue did not settle")
	require(t, len(reported) == 1, "current render failure was not reported")
}

func TestGraphBindingStateIsDispatchedAndCancellationIsSafe(t *testing.T) {
	updates := make(chan func(), 1)
	g := appgraph.NewTestHost(func(fn func()) { updates <- fn }, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	mutated := false
	go func() { done <- g.OnUI(ctx, func() error { mutated = true; return nil }) }()
	update := graphTestReceive(t, updates)
	require(t, !(mutated), "binding modified UI state on SDK worker")
	cancel()
	require(t, errors.Is(graphTestReceive(t, done), context.Canceled), "binding did not cancel")
	update()
	require(t, !(mutated), "canceled binding changed UI state")
}
