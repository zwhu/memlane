package app

import (
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestProjectCreateDialogLayoutAlignment(t *testing.T) {
	a := settingsFixture()
	a.ChooseProjectFolder = func() (string, error) { return "/Users/demo/work/selected-repo", nil }
	a.projectCreate = projectCreateState{
		Open:   true,
		Loaded: true,
		Workspaces: []DiscoveredWorkspace{
			{Path: "/Users/demo/work/my-new-service", Name: "my-new-service", AgentID: "e2e-codex-agent", AgentKind: "codex", LastSource: "hook_recall"},
			{Path: "/Users/demo/work/docs-portal", Name: "docs-portal", AgentID: "x9k2m8p1", AgentKind: "claude_code", LastSource: "mcp_recall"},
			{Path: "/Users/demo/work/legacy-api-service", Name: "legacy-api-service", AgentID: "e2e-codex-agent", AgentKind: "codex", LastSource: "host_history"},
		},
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()

	// 1. All four L2 section labels must align on the exact same left axis and share the same line height.
	labels := []string{"项目名称", "源文件夹", "近期对话发现的项目", "本机历史项目"}
	var rects []ui.Rect
	for _, label := range labels {
		r, ok := tt.Find(label)
		requiref(t, ok, "missing section label %q, got %v", label, tt.Texts())
		rects = append(rects, r)
	}
	for i := 1; i < len(rects); i++ {
		if math.Abs(float64(rects[i].X-rects[0].X)) > 0.5 {
			t.Errorf("section label %q X=%.1f does not align with %q X=%.1f", labels[i], rects[i].X, labels[0], rects[0].X)
		}
		if math.Abs(float64(rects[i].H-rects[0].H)) > 0.5 {
			t.Errorf("section label %q H=%.1f does not match %q H=%.1f", labels[i], rects[i].H, labels[0], rects[0].H)
		}
		if rects[i].Y <= rects[i-1].Y {
			t.Errorf("section label %q Y=%.1f should appear below %q Y=%.1f", labels[i], rects[i].Y, labels[i-1], rects[i-1].Y)
		}
	}

	// 2. Trailing action buttons ("+ 添加文件夹" and "+ 加入项目") must share identical width and left/right alignment.
	addFolder, ok := tt.Find("添加文件夹")
	requiref(t, ok, "missing 添加文件夹 button")
	joinChat, ok := tt.Find("一键加入项目：my-new-service")
	requiref(t, ok, "missing 一键加入项目：my-new-service button")
	joinHost, ok := tt.Find("一键加入项目：legacy-api-service")
	requiref(t, ok, "missing 一键加入项目：legacy-api-service button")
	for name, btn := range map[string]ui.Rect{
		"joinChat": joinChat,
		"joinHost": joinHost,
	} {
		if math.Abs(float64(btn.X-addFolder.X)) > 0.5 || math.Abs(float64(btn.W-addFolder.W)) > 0.5 {
			t.Errorf("%s rect (X=%.1f, W=%.1f) does not align with 添加文件夹 (X=%.1f, W=%.1f)", name, btn.X, btn.W, addFolder.X, addFolder.W)
		}
	}

	// 3. Selected folder state exposes folder name, path, and remove button cleanly.
	a.setProjectCreateFolder("/Users/demo/work/selected-repo")
	tt.Frame()
	if !tt.HasText("selected-repo") {
		t.Errorf("expected selected folder name in dialog, got %v", tt.Texts())
	}
	if _, ok := tt.Find("移除源文件夹"); !ok {
		t.Errorf("expected 移除源文件夹 action when folder is selected")
	}
}

// TestCaptureProjectCreateDialogScreenshots renders @2x light/dark snapshots across
// all project create/edit dialog states when MEMLANE_CAPTURE_UI_DIR is set.
func TestCaptureProjectCreateDialogScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture project create dialog screenshots")
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))

	save := func(name string, a *App, dark bool) {
		t.Helper()
		a.SetAppearancePreferenceForTest(dark)
		tt := ui.NewTester(a.View, 1200, 820)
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
		requireNoErr(t, f.Close())
	}

	for _, dark := range []bool{false, true} {
		// 1. Mixed sections: recent chat + host history + long path truncation
		mixed := settingsFixture()
		mixed.ChooseProjectFolder = func() (string, error) { return "", nil }
		mixed.projectCreate = projectCreateState{
			Open:   true,
			Loaded: true,
			Workspaces: []DiscoveredWorkspace{
				{Path: "/Users/demo/work/my-new-service", Name: "my-new-service", AgentID: "e2e-codex-agent", AgentKind: "codex", LastSource: "hook_recall"},
				{Path: "/Users/demo/work/engineering/platform/very-long-organization-monorepo/packages/docs-portal-web", Name: "docs-portal-web", AgentID: "x9k2m8p1", AgentKind: "claude_code", LastSource: "mcp_recall"},
				{Path: "/Users/demo/work/legacy-api-service", Name: "legacy-api-service", AgentID: "e2e-codex-agent", AgentKind: "codex", LastSource: "host_history"},
				{Path: "/Users/demo/work/plain-folder-project", Name: "plain-folder-project", LastSource: "host_history"},
			},
		}
		save("project-create-mixed", mixed, dark)

		// 2. Folder selected state
		selected := settingsFixture()
		selected.ChooseProjectFolder = func() (string, error) { return "", nil }
		selected.projectCreate = projectCreateState{
			Open:   true,
			Loaded: true,
			Name:   "memlane-desktop",
			Folder: "/Users/demo/work/AI/memlane-desktop",
			Workspaces: []DiscoveredWorkspace{
				{Path: "/Users/demo/work/my-new-service", Name: "my-new-service", AgentID: "e2e-codex-agent", AgentKind: "codex", LastSource: "hook_recall"},
			},
		}
		save("project-create-selected", selected, dark)

		// 3. Empty discovered workspaces state
		empty := settingsFixture()
		empty.ChooseProjectFolder = func() (string, error) { return "", nil }
		empty.projectCreate = projectCreateState{
			Open:   true,
			Loaded: true,
		}
		save("project-create-empty", empty, dark)

		// 4. Error & warning banners state
		errState := settingsFixture()
		errState.ChooseProjectFolder = func() (string, error) { return "", nil }
		errState.projectCreate = projectCreateState{
			Open:      true,
			Loaded:    true,
			LoadError: "暂时无法读取近期对话发现的项目",
			Message:   "请填写项目名称并添加源文件夹",
		}
		save("project-create-error", errState, dark)

		// 5. Edit project name mode
		edit := settingsFixture()
		edit.projectCreate = projectCreateState{
			Open:          true,
			TargetProject: "p",
			Name:          "memlane",
		}
		save("project-edit-name", edit, dark)
	}
}
