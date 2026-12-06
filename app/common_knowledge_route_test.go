package app

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func countText(tt *ui.Tester, want string) int {
	n := 0
	for _, s := range tt.Texts() {
		if s == want {
			n++
		}
	}
	return n
}

func emptyCommonApp() *App {
	a := New(Config{ProjectControl: &ProjectControlConfig{}}, nil)
	a.Update = func(func()) {}
	a.page, a.project = "通用知识", 0
	return a
}

// U4 regression: a project-directory refresh (poll, SSE, or the menu's
// 「准备／核对通用记忆」 action) used to treat the missing common dataset as a
// removed project and bounce 「通用记忆」 back to 「总览」.
func TestCommonRouteSurvivesDirectoryRefreshWhenCommonEmpty(t *testing.T) {
	a := emptyCommonApp()
	epoch := a.epoch
	a.reconcileProjectReading(nil, nil)
	requiref(t, a.page == "通用知识" && a.project == 0, "empty common bounced to %q/%d", a.page, a.project)
	requiref(t, a.epoch == epoch, "no-op reconcile must not churn navigation epoch")
}

func TestCommonRouteSurvivesDatasetBecomingAvailable(t *testing.T) {
	a := emptyCommonApp()
	a.commonPage.MenuOpen = true
	a.Config.Common = []Project{{ID: "common", Name: "通用知识", Dataset: "common"}}
	a.reconcileProjectReading(nil, nil)
	requiref(t, a.page == "通用知识" && a.project == 0, "prepared common bounced to %q/%d", a.page, a.project)
	require(t, a.commonPage.MenuOpen, "permission menu must stay open after prepare refresh")
}

func TestCommonRouteFallsBackToFirstCommonWhenSelectedRemoved(t *testing.T) {
	old := []Project{{ID: "a", Dataset: "a"}, {ID: "b", Dataset: "b"}}
	a := emptyCommonApp()
	a.Config.Common = []Project{{ID: "c", Dataset: "c"}}
	a.project = 1
	a.reconcileProjectReading(nil, old)
	requiref(t, a.page == "通用知识" && a.project == 0, "removed common selection bounced to %q/%d", a.page, a.project)
}

func TestProjectRouteStillLeavesToOverviewWhenProjectRemoved(t *testing.T) {
	old := []Project{{ID: "p", Name: "p", Dataset: "p"}}
	a := New(Config{}, nil)
	a.Update = func(func()) {}
	a.page, a.project = "知识", 0
	a.reconcileProjectReading(old, nil)
	requiref(t, a.page == "总览", "removed project should leave to overview, got %q", a.page)
}

func TestCommonEmptyStateUnboundSingleMessage(t *testing.T) {
	a := emptyCommonApp()
	a.state().Loaded = true
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	commonFixtureImage(t, tt, "unbound-empty")
	require(t, tt.HasText("通用记忆库尚未准备") && tt.HasText("准备通用记忆"), "unbound empty state missing message or CTA", tt.Texts())
	for _, bad := range []string{"尚未连接记忆库", "还没有通用记忆", "前往设置"} {
		requiref(t, !tt.HasText(bad), "unbound empty state shows contradictory %q: %v", bad, tt.Texts())
	}
	requiref(t, countText(tt, "通用记忆库尚未准备") == 1, "message must appear once: %v", tt.Texts())
}

func TestCommonEmptyStateConnectedSingleMessage(t *testing.T) {
	a := commonUIFixture()
	s := a.state()
	s.Selected, s.Items, s.Loaded = nil, nil, true
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	commonFixtureImage(t, tt, "connected-empty")
	requiref(t, countText(tt, "还没有通用记忆") == 1, "connected empty message must appear exactly once: %v", tt.Texts())
	require(t, tt.HasText("添加记忆"), "connected empty state lost primary CTA")
}

func TestCommonMenuClickKeepsCommonPage(t *testing.T) {
	a := emptyCommonApp()
	a.state().Loaded = true
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	requireNoErr(t, tt.Click("通用记忆菜单"))
	tt.Frame()
	require(t, a.commonPage.MenuOpen, "menu did not open")
	requiref(t, a.page == "通用知识", "menu click navigated to %q", a.page)
	// Simulate the directory refresh the menu's prepare action triggers.
	a.Config.Common = []Project{{ID: "common", Name: "通用知识", Dataset: "common"}}
	a.reconcileProjectReading(nil, nil)
	tt.Frame()
	requiref(t, a.page == "通用知识", "prepare refresh navigated to %q", a.page)
}
