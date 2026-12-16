package app

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
)

func TestCoachMarksFlowAndEscapeDismissal(t *testing.T) {
	a := overviewSelectedAFixture(t)
	a.overviewState.Loaded = true
	a.overviewState.Loading = false
	a.overviewState.RawLoaded = true
	a.overviewState.ActivityLoaded = true
	a.overviewState.ScopeKey = a.overviewScope()

	a.startCoachMarks()
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	require(t, tt.HasText("⌘K 随时检索"), tt.Texts())
	require(t, tt.HasText("1/4"), tt.Texts())

	clickProjectUI(t, tt, "下一条")
	tt.Frame()
	require(t, tt.HasText("每个项目一份记忆"), tt.Texts())
	require(t, tt.HasText("项目页分「记忆｜原始记录｜遗忘盒子｜文档读取｜管理」。被推翻或过时的结论自动移入遗忘盒子，只读保留，不再干扰检索。"), tt.Texts())
	require(t, tt.HasText("2/4"), tt.Texts())

	clickProjectUI(t, tt, "下一条")
	tt.Frame()
	require(t, tt.HasText("通用记忆与用户画像"), tt.Texts())
	require(t, tt.HasText("3/4"), tt.Texts())

	clickProjectUI(t, tt, "下一条")
	tt.Frame()
	require(t, tt.HasText("菜单栏海獭"), tt.Texts())
	require(t, tt.HasText("4/4"), tt.Texts())
	require(t, tt.HasText("知道了"), tt.Texts())

	clickProjectUI(t, tt, "知道了")
	tt.Frame()
	require(t, !tt.HasText("菜单栏海獭"), tt.Texts())
	require(t, a.settingsController.CoachMarksDone(), "expected coach marks marked done")

	// Replay and dismiss via Escape
	a.settingsController.ReplayCoachMarks()
	tt.Frame()
	require(t, tt.HasText("⌘K 随时检索"), tt.Texts())
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	require(t, !tt.HasText("⌘K 随时检索"), tt.Texts())
	require(t, a.settingsController.CoachMarksDone(), "expected Esc to dismiss and persist coach marks")

	// Verify CommonNav covers both 通用记忆 + 用户画像, and ProjectsSec covers header + project rows
	requiref(t, a.coachTargets.CommonNav.H >= rowHeight1*2-2,
		"expected CommonNav rect to cover both 通用记忆 and 用户画像, got H=%.1f", a.coachTargets.CommonNav.H)
	requiref(t, a.coachTargets.ProjectsSec.H > rowHeight1*2,
		"expected ProjectsSec rect to cover 项目 header + project rows, got H=%.1f", a.coachTargets.ProjectsSec.H)
}

func TestFirstUseDaysAcceptsDeferredStateWithoutCompletedTimestamp(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "app-state.json")
	now := time.Now()
	raw := `{"schema_version":1,"store_id":"store-1","first_used_date":"` + now.Format("2006-01-02") + `","first_used_timezone":"Local","deferred":true}`
	requireNoErr(t, os.WriteFile(stateFile, []byte(raw), 0o600))
	days, err := FirstUseDays(stateFile, filepath.Join(dir, "runtime.json"), now)
	requireNoErr(t, err)
	requiref(t, days == 1, "expected 1 day for deferred first use, got %d", days)
}

func TestSidebarStarterChecklistVisibilityAndRouting(t *testing.T) {
	a := overviewSelectedAFixture(t)
	a.Config.FirstInstall = &bootstrap.FirstInstallation{Schema: 1, StoreID: "store-1", Setup: true}
	a.syncSettingsTransport()
	a.overviewState.Loaded = true
	a.overviewState.Loading = false
	a.overviewState.ScopeKey = a.overviewScope()
	a.overviewState.V2TotalKnowledge = 0
	a.overviewState.Snapshot.Knowledge = nil
	a.Config.Projects = nil
	a.access.Directory.Projects = nil

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	require(t, tt.HasText("开始使用"), tt.Texts())
	require(t, tt.HasText("0/4"), tt.Texts())
	require(t, tt.HasText("连接编码 Agent"), tt.Texts())
	require(t, tt.HasText("加入项目"), tt.Texts())
	require(t, tt.HasText("设置记忆提炼"), tt.Texts())
	require(t, tt.HasText("跑通第一条记忆"), tt.Texts())

	// Clicking an incomplete item opens onboarding review
	clickProjectUI(t, tt, "加入项目")
	tt.Frame()
	require(t, a.settingsController.InitialSetup(), "expected clicking checklist item to reopen onboarding")
	require(t, tt.HasText("确认一下，就可以开始"), tt.Texts())
}

func TestSidebarStarterChecklistNoColdStartFlashWhenSetupCompleted(t *testing.T) {
	a := overviewSelectedAFixture(t)
	a.Config.FirstInstall = &bootstrap.FirstInstallation{Schema: 1, StoreID: "store-1", Setup: false}
	a.syncSettingsTransport()
	// Cold-start Frame 1: overview, connections, and generation have not loaded yet.
	a.overviewState.Loaded = false
	a.overviewState.V2TotalKnowledge = 0
	a.overviewState.Snapshot.Knowledge = nil

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	requiref(t, !tt.HasText("开始使用"), "completed setup must not flash 开始使用 before cold-start states load: %v", tt.Texts())
}

func TestCaptureOnboardingMainContinuityScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_ONBOARDING_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_ONBOARDING_DIR to capture main continuity screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	save := func(name string, tt *ui.Tester, dark bool) {
		t.Helper()
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requiref(t, err == nil, "create %s: %v", path, err)
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		_ = f.Close()
	}

	for _, dark := range []bool{false, true} {
		ov := overviewSelectedAFixture(t)
		ov.Config.FirstInstall = &bootstrap.FirstInstallation{Schema: 1, StoreID: "store-1", Setup: true}
		ov.syncSettingsTransport()
		ov.overviewState.Loaded = true
		ov.overviewState.Loading = false
		ov.overviewState.RawLoaded = true
		ov.overviewState.ActivityLoaded = true
		ov.overviewState.ScopeKey = ov.overviewScope()
		ov.SetAppearancePreferenceForTest(dark)
		ov.startCoachMarks()
		ttOv := ui.NewTester(ov.View, 1200, 820)
		save("onboarding-main-coach-starter", ttOv, dark)
	}
}
