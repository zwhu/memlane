package settings

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestOnboardingAutoStartsRuntimeAndLoadsStepOne(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/generation":
			_ = writeJSON(w, map[string]any{
				"schema_version": 1,
				"revision":       1,
				"profiles":       map[string]any{},
				"validations":    map[string]any{},
				"agent_bridges":  map[string]any{"codex": map[string]any{"kind": "codex", "available": true}},
				"agent_catalogs": []string{},
				"active":         nil,
				"next":           nil,
			})
		case "/api/connections":
			_ = writeJSON(w, map[string]any{
				"schema_version": 1,
				"revision":       1,
				"connections": []map[string]any{
					{"id": "codex", "kind": "codex", "detected": true, "status": "not_connected", "profile": "/Users/demo/.codex"},
				},
			})
		case "/api/connections/codex/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  1,
				OK:        true,
				Kind:      "codex",
				Target:    "/Users/demo/.codex/hooks.json",
				Files:     []string{"/Users/demo/.codex/hooks.json", "/Users/demo/.codex/config.toml"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{ConfigFile: cfgPath, FirstInstallDefault: true}, os.ErrNotExist)
	require(t, a.InitialSetup(), "expected fresh missing config to enter initialSetup")

	var loadedConfigSeen bool
	a.host.RuntimeConfigLoaded = func(Config) { loadedConfigSeen = true }

	startCh := make(chan struct{}, 1)
	proceed := make(chan struct{})
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		startCh <- struct{}{}
		<-proceed
		return Config{
			ConfigFile:          path,
			FirstInstall:        &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef", Setup: true},
			GenerationSetupOnly: true,
			ProjectControl:      readingControlConfig(t, server.URL),
		}, nil
	}

	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)

	tt.Frame()
	select {
	case <-startCh:
	default:
		t.Fatal("expected onboarding first frame to trigger runtime startup")
	}
	require(t, tt.HasText("正在初始化本地记忆引擎…"), tt.Texts())

	close(proceed)
	nextStartupUpdate(t, updates)()
	require(t, loadedConfigSeen, "expected RuntimeConfigLoaded callback after startup")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true")
	require(t, a.config.ProjectControl != nil, "expected ProjectControl loaded")

	for i := 0; i < 4; i++ {
		select {
		case fn := <-updates:
			fn()
		default:
		}
	}
	tt.Frame()
	require(t, !tt.HasText("正在初始化本地记忆引擎…"), tt.Texts())
	require(t, tt.HasText("连接你常用的编码 Agent"), tt.Texts())
}

func TestOnboardingStepOneBatchConnectAndInstallPathTransparency(t *testing.T) {
	applied := map[string]bool{}
	revision := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/connections":
			rowStatus := func(id string) string {
				if applied[id] {
					return "configured_pending_new_session"
				}
				return "not_connected"
			}
			_ = writeJSON(w, ConnectionsDirectory{
				Revision: int64(revision),
				Connections: []AgentConnection{
					{ID: "codex", Kind: "codex", Detected: true, Status: rowStatus("codex"), Profile: "/Users/demo/.codex"},
					{ID: "trae_ide", Kind: "trae_ide", Detected: true, Status: rowStatus("trae_ide"), Profile: "/Users/demo/.trae-cn"},
				},
			})
		case "/api/connections/codex/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  int64(revision),
				OK:        true,
				Kind:      "codex",
				Target:    "/Users/demo/.codex/hooks.json",
				Files:     []string{"/Users/demo/.codex/hooks.json", "/Users/demo/.codex/config.toml"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		case "/api/connections/trae_ide/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  int64(revision),
				OK:        true,
				Kind:      "trae_ide",
				Target:    "/Users/demo/.trae-cn/hooks.json",
				Files:     []string{"/Users/demo/.trae-cn/hooks.json", "/Users/demo/Library/Application Support/Trae CN/User/mcp.json"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		case "/api/connections/codex/apply":
			applied["codex"] = true
			revision++
			_ = writeJSON(w, controlplane.ConnectionActionResult{Revision: int64(revision), Action: "connect", Applied: true})
		case "/api/connections/trae_ide/apply":
			applied["trae_ide"] = true
			revision++
			_ = writeJSON(w, controlplane.ConnectionActionResult{Revision: int64(revision), Action: "connect", Applied: true})
		case "/api/projects":
			_ = writeJSON(w, map[string]any{"projects": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: readingControlConfig(t, server.URL),
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		Connections: ConnectionsDirectory{
			Revision: 1,
			Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "not_connected", Profile: "/Users/demo/.codex"},
				{ID: "trae_ide", Kind: "trae_ide", Detected: true, Status: "not_connected", Profile: "/Users/demo/.trae-cn"},
			},
		},
	}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()
	// Prefetch preview finishes
	nextStartupUpdate(t, updates)()
	tt.Frame()

	require(t, tt.HasText("批量连接（2）"), tt.Texts())
	clickProjectUI(t, tt, "查看安装位置")
	tt.Frame()
	require(t, tt.HasText("/Users/demo/.agents/skills/memlane-recall/SKILL.md"), tt.Texts())
	require(t, tt.HasText("/Users/demo/.codex/hooks.json"), tt.Texts())
	require(t, tt.HasText("/Users/demo/.codex/config.toml"), tt.Texts())
	require(t, tt.HasText("/Users/demo/.trae-cn/hooks.json"), tt.Texts())

	// Execute batch connect
	clickProjectUI(t, tt, "批量连接（2）")
	deadline := time.After(5 * time.Second)
	for a.onboarding.BatchBusy {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for batch connect to finish")
		}
	}
	tt.Frame()
	require(t, applied["codex"] && applied["trae_ide"], "expected both agents applied in batch")
	require(t, a.onboardingHasConnectedAgent(), "expected step 1 marked connected")
	require(t, tt.HasText("下一步：记忆提炼"), tt.Texts())
}

func TestOnboardingRuntimeErrorShowsRetryAndRecovers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{ConfigFile: cfgPath, FirstInstallDefault: true}, os.ErrNotExist)

	attempts := 0
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		attempts++
		if attempts == 1 {
			return Config{}, errors.New("simulated daemon start timeout")
		}
		return Config{
			ConfigFile:     path,
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)

	tt.Frame()
	nextStartupUpdate(t, updates)()
	tt.Frame()
	require(t, tt.HasText("本地记忆服务未能就绪"), tt.Texts())
	require(t, tt.HasText("重试启动"), tt.Texts())

	clickProjectUI(t, tt, "重试启动")
	nextStartupUpdate(t, updates)()
	require(t, attempts == 2, "expected retry to invoke runtime startup a second time")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted after retry")
	require(t, a.environment.Error == "", a.environment.Error)
}

func TestDeferOnboardingPreservesDeferredModeAndNavigatesOverview(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:          filepath.Join(t.TempDir(), "runtime.json"),
		GenerationSetupOnly: true,
		ProjectControl:      &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true

	a.deferOnboarding()
	require(t, !a.InitialSetup(), "expected deferOnboarding to exit initialSetup")
	require(t, a.SetupDeferred(), "expected deferOnboarding to preserve setupDeferredMode")
	require(t, !a.UseFirstGenerationView(), "expected deferred mode not to bounce into generation setup view")
}

func TestInspectOwnerRuntimeStatusAutoStartsStoppedDaemon(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false

	var started bool
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "stopped"}, nil
	}
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		started = true
		return a.config, nil
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	a.InspectOwnerRuntimeStatusAsync()
	nextStartupUpdate(t, updates)()
	nextStartupUpdate(t, updates)()
	require(t, started, "expected stopped local runtime to be auto-started on daily relaunch")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true after auto-start")
}

func TestOnboardingHeaderRespectsTrafficLightSafeArea(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.integrations.Loaded = true
	a.integrations.ConnectionsLoaded = true

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()

	rect, ok := tt.Find("Memlane")
	require(t, ok, "expected onboarding header brand")
	requiref(t, rect.X >= onboardingTrafficLightInset,
		"onboarding brand X=%.1f overlaps macOS traffic lights (< %.1f)", rect.X, onboardingTrafficLightInset)
}

func TestOnboardingStepTwoCustomAgentModelSyncsToVerifyAndActivate(t *testing.T) {
	var savedProfile GenerationProfile
	var validated, activated bool
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation/agent-models":
			_ = writeJSON(w, map[string]any{
				"models": []agentModelOption{
					{Model: "gpt-6.2-astra", DisplayName: "GPT-6.2 Astra", Efforts: []string{"medium", "high", "xhigh"}, DefaultEffort: "high"},
					{Model: "gpt-6.2-mini", DisplayName: "GPT-6.2 Mini", Efforts: []string{"low", "medium"}, DefaultEffort: "medium"},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/generation/profiles/agent-codex":
			var body struct {
				Profile GenerationProfile `json:"profile"`
			}
			require(t, json.NewDecoder(r.Body).Decode(&body) == nil, "decode put profile")
			savedProfile = body.Profile
			_ = writeJSON(w, map[string]any{"result": GenerationRef{ID: "agent-codex", Revision: 2}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generation/validate":
			validated = true
			_ = writeJSON(w, GenerationValidation{Status: "passed", Plain: true, Schema: true, Quality: true, Digest: digest})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generation/activate":
			activated = true
			_ = writeJSON(w, map[string]any{"active_committed": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
			dir := GenerationDirectory{
				Revision:     2,
				AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-astra"}},
				Profiles: map[string][]GenerationRow{
					"agent-codex": {{Revision: 2, Digest: digest, Profile: savedProfile}},
				},
			}
			if activated {
				dir.Active = &GenerationRef{ID: "agent-codex", Revision: 2}
			}
			_ = writeJSON(w, dir)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: readingControlConfig(t, server.URL),
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Step = onboardingStepGeneration
	a.integrations = IntegrationState{
		Loaded:           true,
		GenerationLoaded: true,
		Generation: GenerationDirectory{
			Revision:     1,
			Profiles:     map[string][]GenerationRow{},
			AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-astra"}},
		},
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()

	clickProjectUI(t, tt, "自定义模型：Codex CLI")
	nextStartupUpdate(t, updates)()
	tt.Frame()
	require(t, a.integrations.AgentModelPicker.ID == "agent-codex", "expected codex model picker open")
	require(t, len(a.integrations.AgentModelPicker.Models) == 2, "expected 2 agent models loaded")

	a.integrations.AgentModelPicker.Draft.AgentModelMode = "custom"
	a.integrations.AgentModelPicker.selectModel(1)
	a.integrations.AgentModelPicker.Draft.ReasoningEffort = "low"
	tt.Frame()
	require(t, tt.HasText("gpt-6.2-mini / low"), tt.Texts())

	clickProjectUI(t, tt, "验证并启用")
	for i := 0; i < 3; i++ {
		nextStartupUpdate(t, updates)()
	}
	tt.Frame()

	require(t, validated && activated, "expected full validate + activate pipeline")
	requiref(t, savedProfile.AgentModelMode == "custom" && savedProfile.Model == "gpt-6.2-mini" && savedProfile.ReasoningEffort == "low",
		"unexpected saved custom agent profile: %+v", savedProfile)
	require(t, a.onboarding.ChainPhase == chainDone, "expected chainDone")
	require(t, tt.HasText("完成进入 Memlane"), tt.Texts())
}

func TestCaptureOnboardingScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_ONBOARDING_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_ONBOARDING_DIR to capture onboarding @2x screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	defer applyAppearance(false)

	save := func(name string, a *Controller, dark bool) {
		t.Helper()
		applyAppearance(dark)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Themed(c, homeTheme).Fill().FontWeight(400).Children(func() { a.ViewOnboarding(c) })
		}, 1200, 820)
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

	sampleConnections := []AgentConnection{
		{ID: "trae_ide", Kind: "trae_ide", Detected: true, HostVersion: "3.4.24", Status: "not_connected", Profile: "~/.trae-cn"},
		{ID: "codex", Kind: "codex", Detected: true, HostVersion: "26.1201.41126", Status: "not_connected", Profile: "~/.codex"},
		{ID: "pi", Kind: "pi", Detected: true, HostVersion: "0.84.1", Status: "not_connected", Profile: "~/.pi/agent"},
		{ID: "traex", Kind: "traex", Detected: true, HostVersion: "0.219.0", Status: "not_connected", Profile: "~/.trae"},
		{ID: "antigravity", Kind: "antigravity", Detected: true, HostVersion: "1.150.3.1601", Status: "not_connected", Profile: "~/.gemini/config"},
	}
	samplePreviews := map[string]controlplane.ConnectionPreview{
		"trae_ide":    {OK: true, Files: []string{"~/.trae-cn/hooks.json", "~/Library/Application Support/Trae CN/User/mcp.json"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"codex":       {OK: true, Files: []string{"~/.codex/hooks.json", "~/.codex/config.toml"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"pi":          {OK: true, Files: []string{"~/.pi/agent/extensions/memlane-cognee/index.ts", "~/.pi/agent/extensions/memlane-cognee/tools.ts"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"traex":       {OK: true, Files: []string{"~/.trae/cli/hooks.json", "~/.trae/traecli.toml"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"antigravity": {OK: true, Files: []string{"~/.gemini/config/hooks.json", "~/.gemini/config/mcp_config.json"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
	}

	for _, dark := range []bool{false, true} {
		// 1a. Step 1: Connect agents (batch default selected)
		aStep1 := newTestHost(Config{
			ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil)
		aStep1.initialSetup = true
		aStep1.environment.RuntimeStarted = true
		aStep1.integrations = IntegrationState{
			Loaded:             true,
			ConnectionsLoaded:  true,
			Connections:        ConnectionsDirectory{Connections: sampleConnections},
			ConnectionPreviews: samplePreviews,
		}
		save("onboarding-01-connect", aStep1.Controller, dark)

		// 1b. Step 1: Install paths expanded
		aStep1Paths := newTestHost(Config{
			ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil)
		aStep1Paths.initialSetup = true
		aStep1Paths.environment.RuntimeStarted = true
		aStep1Paths.onboarding.ShowInstallPaths = true
		aStep1Paths.integrations = IntegrationState{
			Loaded:             true,
			ConnectionsLoaded:  true,
			Connections:        ConnectionsDirectory{Connections: sampleConnections},
			ConnectionPreviews: samplePreviews,
		}
		save("onboarding-01-connect-paths", aStep1Paths.Controller, dark)

		// 2. Step 2: Generation model with custom model picker expanded
		aStep2 := newTestHost(Config{
			ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil)
		aStep2.initialSetup = true
		aStep2.environment.RuntimeStarted = true
		aStep2.onboarding.Step = onboardingStepGeneration
		aStep2.integrations = IntegrationState{
			Loaded:              true,
			ConnectionsLoaded:   true,
			GenerationLoaded:    true,
			Editor:              true,
			ProfileID:           "agent-codex",
			DraftMode:           "agent_bridge",
			GenerationDraftMode: "agent_bridge",
			BridgeKind:          "codex",
			AgentModelMode:      "custom",
			Model:               "gpt-6.2-mini",
			ReasoningEffort:     "medium",
			Connections: ConnectionsDirectory{
				Connections: []AgentConnection{{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session"}},
			},
			AgentModelPicker: agentModelPicker{
				ID: "agent-codex",
				Draft: GenerationProfile{
					Mode: "agent_bridge", BridgeKind: "codex", AgentModelMode: "custom",
					Model: "gpt-6.2-mini", ReasoningEffort: "medium",
				},
				Models: []agentModelOption{
					{Model: "gpt-6.2-astra", DisplayName: "GPT-6.2 Astra", Efforts: []string{"medium", "high", "xhigh"}, DefaultEffort: "high"},
					{Model: "gpt-6.2-mini", DisplayName: "GPT-6.2 Mini", Efforts: []string{"low", "medium"}, DefaultEffort: "medium"},
				},
			},
			Generation: GenerationDirectory{
				Revision: 1,
				Profiles: map[string][]GenerationRow{},
				AgentBridges: map[string]GenerationProfile{
					"codex":       {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-astra"},
					"antigravity": {Mode: "agent_bridge", BridgeKind: "antigravity"},
					"pi":          {Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-flash", BridgeProvider: "deepseek"},
					"traex":       {Mode: "agent_bridge", BridgeKind: "traex", Model: "GPT-6.2-Sol"},
				},
			},
		}
		save("onboarding-02-generation-picker", aStep2.Controller, dark)
	}
}
