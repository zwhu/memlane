package app

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

func TestCaptureU6PolishScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture U6 polish screenshots")
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))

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
		requireNoErr(t, err)
		requireNoErr(t, png.Encode(f, tt.Image()))
		requireNoErr(t, f.Close())
	}

	for _, dark := range []bool{false, true} {
		// 1. 全部项目 modal (single-row list — no extra top/bottom borders)
		allProj := settingsFixture()
		allProj.SetAppearancePreferenceForTest(dark)
		allProj.Config.Projects = []Project{{ID: "p1", Name: "memlane", Path: "/Users/demo/work/memlane", Dataset: "ds-1"}}
		allProj.openAllProjects()
		save("u6-all-projects-single", ui.NewTester(allProj.View, 1200, 820), dark)

		// 2a. Tray flyout — 12 waiting items
		trWait := settingsFixture()
		trWait.SetAppearancePreferenceForTest(dark)
		trWait.desktopPrefs.Loaded = true
		trWait.desktopPrefs.KeepAliveOnQuit = true
		trWait.monitor.EngineStatus, trWait.monitor.State = "已连接", "ready"
		p := trWait.access.Directory.Projects[0]
		q := trWait.projectQueueStateFor(p)
		q.Loaded, q.InboxPending = true, 12
		save("u6-tray-waiting", ui.NewTester(trWait.TrayFlyoutView, TrayFlyoutWidth, trWait.TrayFlyoutHeight()), dark)

		// 2b. Tray flyout — mixed 1 active + 12 waiting
		q.InboxProcessing = 1
		save("u6-tray-mixed", ui.NewTester(trWait.TrayFlyoutView, TrayFlyoutWidth, trWait.TrayFlyoutHeight()), dark)

		// 3. 项目 → 管理 (unified agent names, waiting-vs-active note, cleaned danger zone)
		manage := settingsFixture()
		manage.SetAppearancePreferenceForTest(dark)
		maintain := "maintain"
		manage.applyAccessDirectory(AccessDirectory{
			Revision: 5,
			Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true},
			Agents: []AccessAgent{
				{ID: "a1", Kind: "antigravity", Name: "antigravity"},
				{ID: "a2", Kind: "codex", Name: "codex"},
				{ID: "a3", Kind: "pi", Name: "pi"},
				{ID: "a4", Kind: "trae_ide", Name: "trae_ide"},
				{ID: "a5", Kind: "traex", Name: "traex"},
			},
			Projects: []AccessProject{{
				ID: "p1", Name: "memlane", Dataset: "ds-1", Aliases: []string{"/Users/demo/work/memlane"},
				Status: "verified", DesiredRevision: 5,
				Overrides: map[string]ProjectOverride{"a1": {Access: &maintain}},
			}},
		})
		manage.page, manage.project, manage.kind = "知识", 0, "管理"
		manage.access.Loaded = true
		manage.access.OpenProject = "p1"
		mq := manage.projectQueueStateFor(manage.access.Directory.Projects[0])
		mq.Loaded, mq.Next, mq.InboxPending = true, time.Now().Add(time.Hour), 12
		save("u6-project-manage", ui.NewTester(manage.View, 1200, 1480), dark)

		// 4. 设置 → 记忆提炼 CLI list (separate 配置 button + enabled Antigravity CLI)
		gen := settingsFixture()
		gen.SetAppearancePreferenceForTest(dark)
		gen.page = "设置"
		gen.settingsController.SetSection("记忆提炼")
		g := settings.GenerationDirectory{
			Active: &settings.GenerationRef{ID: "agent-codex", Revision: 1},
			AgentBridges: map[string]settings.GenerationProfile{
				"codex":       {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"},
				"pi":          {Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-chat"},
				"traex":       {Mode: "agent_bridge", BridgeKind: "traex", Model: "doubao-seed-code"},
				"antigravity": {Mode: "agent_bridge", BridgeKind: "antigravity", Model: "Gemini 4 Neon (XHigh)"},
			},
			AgentDefaults: map[string]settings.AgentModelDefaults{
				"codex":       {Model: "gpt-5.4", ReasoningEffort: "medium"},
				"pi":          {Model: "deepseek-chat"},
				"traex":       {Model: "doubao-seed-code"},
				"antigravity": {Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh", ConfigurationSource: "agy_cli_settings"},
			},
			AgentCatalogKinds: []string{"codex", "pi", "traex", "antigravity"},
			Profiles: map[string][]settings.GenerationRow{
				"agent-codex": {{Revision: 1, Profile: settings.GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"}}},
			},
		}
		intState := gen.settingsController.IntegrationState()
		intState.Loaded, intState.GenerationLoaded, intState.DraftMode, intState.Generation = true, true, "agent_bridge", g
		save("u6-settings-generation-cli", ui.NewTester(gen.View, 1200, 820), dark)
	}
}
