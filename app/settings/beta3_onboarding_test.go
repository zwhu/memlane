package settings

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestCaptureFocusedOnboardingScreenshots(t *testing.T) {
	if os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE") == "" {
		t.Skip("set MEMLANE_OVERVIEW_UI_EVIDENCE to capture onboarding screenshots")
	}
	darkBefore := testTokens.Dark
	t.Cleanup(func() { applyAppearance(darkBefore) })
	for _, theme := range []string{"light", "dark"} {
		t.Run(theme, func(t *testing.T) {
			dark := theme == "dark"
			applyAppearance(dark)
			a := setupLayoutFixture()
			s := &a.environment
			s.InitialStep, s.HostsLoaded = 1, true
			s.SelectedAgents = []string{"pi", "codex"}
			s.Hosts = []bootstrap.DetectedHost{
				{Kind: "pi", DisplayName: "pi", BetaPrimary: true, Detected: true, SupportsCapture: true, SupportsProcessingCLI: true},
				{Kind: "codex", DisplayName: "Codex", BetaPrimary: true, Detected: true, SupportsCapture: true, SupportsProcessingCLI: true},
			}
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetDark(dark)
			tt.SetScale(2)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			save := func(name, label string) {
				t.Helper()
				tt.Advance(time.Second)
				tt.Frame()
				beta3RequireWindowLabels(t, tt, label)
				fixtureImage(t, tt, "onboarding-"+name+"-"+theme)
			}
			save("welcome", "记忆提炼")
			a.onboarding.page = onboardingAgents
			save("selection", "从哪些 Agent 采集对话？")
			a.onboarding.page = onboardingEnv
			s.Plan.Items[0].Observation.Status = bootstrap.Available
			save("environment", "记忆库和语义搜索模型保存在这台 Mac 上。")

			s.InitialStep, s.RuntimeStarted = 3, true
			a.onboarding.page = onboardingConnect
			a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
			a.integrations.Connections.Connections = []AgentConnection{
				{ID: "pi", Kind: "pi", Status: "configured_pending_new_session"},
				{ID: "codex", Kind: "codex", Status: "configured_pending_new_session", Capture: &AgentCaptureState{State: "healthy"}},
			}
			a.integrations.ConnectionPreviews = map[string]controlplane.ConnectionPreview{
				"pi":    {Target: "/Users/example/.pi/agent/extensions/memlane.ts"},
				"codex": {Target: "/Users/example/.codex/hooks.json"},
			}
			save("connect", "重新启动 pi，在项目里新建会话并发一条消息。")
			beta3RequireWindowLabels(t, tt, "已收到新会话")

			a.onboarding.page = onboardingProcess
			a.integrations.Generation.AgentBridges = map[string]GenerationProfile{
				"pi": {Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-v4-flash"},
			}
			save("cli", "使用 pi 当前账号 · deepseek-v4-flash")
			a.chooseOnboardingGeneration("provider", "")
			save("api", onboardingAPITransferHint("OpenAI 兼容", "https://api.openai.com/v1"))
			a.integrations.ProviderLabel = "Ollama"
			a.integrations.Endpoint = "http://127.0.0.1:11434"
			save("ollama", "提炼请求发送到本机 Ollama，无需 API Key。")
		})
	}
}

func TestBeta3AgentSelectionPersistsEmptyAndMultipleChoices(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMLANE_BOOTSTRAP_ROOT", filepath.Join(root, "components"))
	cfg := Config{ConfigFile: filepath.Join(root, "runtime.json"), FirstInstallDefault: true}
	hosts := []bootstrap.DetectedHost{
		{Kind: "trae_ide", DisplayName: "TRAE CN", BetaPrimary: true, Detected: true, Version: "1.2.3", SupportsCapture: true},
		{Kind: "pi", DisplayName: "pi", BetaPrimary: true, Detected: true, Executable: "/test/bin/pi", SupportsCapture: true, SupportsProcessingCLI: true},
	}
	openWizard := func() (*testHost, chan func(), *ui.Tester) {
		a := newTestHost(cfg, os.ErrNotExist)
		a.detectLocalHosts = func(opts bootstrap.HostDetectOptions) []bootstrap.DetectedHost {
			if !opts.BetaPrimaryOnly {
				t.Error("host discovery did not request beta primary hosts")
			}
			return hosts
		}
		updates := make(chan func(), 8)
		a.dispatch = func(fn func()) { updates <- fn }
		a.refreshLocalHosts()
		tt := ui.NewTester(a.View, 1200, 820)
		drainReading(t, updates, func() bool { return a.environment.HostsLoaded })
		tt.Frame()
		return a, updates, tt
	}
	// A beta.2 selection file may have component options but no explicit Agent selection.
	if err := bootstrap.SaveSelections(bootstrap.EnvironmentOptions{Root: os.Getenv("MEMLANE_BOOTSTRAP_ROOT")}, cfg.ConfigFile); err != nil {
		t.Fatal(err)
	}
	a, updates, tt := openWizard()
	if a.environment.InitialStep != 1 || a.onboardingPage() != onboardingWelcome ||
		!slices.Equal(a.environment.SelectedAgents, []string{"trae_ide", "pi"}) || a.environment.SelectedAgentsExplicit {
		t.Fatalf("default selections or first page incorrect: %v", a.environment.SelectedAgents)
	}
	a.environment.Loaded = true
	clickProjectUI(t, tt, "开始设置")
	clickProjectUI(t, tt, "选择 pi")
	drainReading(t, updates, func() bool { return !a.environment.selectedAgentsSaving })
	a, updates, tt = openWizard()
	if !slices.Equal(a.environment.SelectedAgents, []string{"trae_ide"}) || !a.environment.SelectedAgentsExplicit {
		t.Fatalf("selection did not reload: %v", a.environment.SelectedAgents)
	}
	a.environment.Loaded = true
	clickProjectUI(t, tt, "开始设置")
	clickProjectUI(t, tt, "选择 TRAE CN")
	drainReading(t, updates, func() bool { return !a.environment.selectedAgentsSaving })
	a, updates, tt = openWizard()
	if len(a.environment.SelectedAgents) != 0 || !a.environment.SelectedAgentsExplicit {
		t.Fatalf("saved empty selection was lost: %v", a.environment.SelectedAgents)
	}
	a.environment.Loaded = true
	clickProjectUI(t, tt, "开始设置")
	clickProjectUI(t, tt, "跳过接入，继续准备环境")
	drainReading(t, updates, func() bool { return !a.environment.selectedAgentsSaving })
	if a.environment.InitialStep != 2 || a.onboardingPage() != onboardingEnv {
		t.Fatal("empty selection blocked preparing the environment")
	}
}

func TestBeta3FocusedOnboardingWelcomeAndSupport(t *testing.T) {
	for _, dark := range []bool{false, true} {
		t.Run(map[bool]string{false: "light", true: "dark"}[dark], func(t *testing.T) {
			a := newTestHost(Config{}, os.ErrNotExist)
			s := &a.environment
			s.HostsLoaded, s.Loaded, s.SelectedAgents = true, true, []string{"trae_ide", "pi"}
			s.Hosts = []bootstrap.DetectedHost{
				{Kind: "trae_ide", DisplayName: "TRAE CN", BetaPrimary: true, Detected: true},
				{Kind: "pi", DisplayName: "pi", BetaPrimary: true, Detected: true, Executable: "/test/bin/pi", SupportsProcessingCLI: true},
				{Kind: "codex", DisplayName: "Codex", BetaPrimary: true, InstallCommand: "npm i -g @openai/codex", SupportsProcessingCLI: true},
			}
			show := false
			tt := ui.NewTester(func(c *ui.Context) {
				if show {
					a.View(c)
				}
			}, 1200, 820)
			tt.SetDark(dark)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			show = true
			tt.Frame()
			if !tt.HasText("换个 Agent，接着做。") || !tt.HasText("已检测到 2 个 Agent") || tt.HasText("上一步") || tt.FramePending() {
				t.Fatalf("unexpected welcome: %v", tt.Texts())
			}
			fixtureImage(t, tt, "focused-welcome-"+t.Name()[strings.LastIndex(t.Name(), "/")+1:])
			clickProjectUI(t, tt, "让 Agent 代我安装")
			if !tt.HasText("每次要改动前先给你看预览") || tt.HasText("human_steps") {
				t.Fatal("takeover dialog must show plain language before revealing the prompt")
			}
			clickProjectUI(t, tt, "查看完整指令")
			if !tt.HasText("human_steps") {
				t.Fatal("full takeover prompt not visible")
			}
			tt.Key(0, ui.KeyEscape)
			if a.onboarding.takeover || a.onboardingPage() != onboardingWelcome {
				t.Fatal("Escape failed to dismiss takeover")
			}
			clickProjectUI(t, tt, "让 Agent 代我安装")
			clickProjectUI(t, tt, "复制指令")
			expected := agentTakeoverFreshInstallPrompt([]string{"trae_ide", "pi"})
			if tt.Clipboard() != expected || a.onboarding.takeover {
				t.Fatal("copy did not include both detected Agents")
			}
			clickProjectUI(t, tt, "开始设置")
			first, ok1 := tt.Find("选择 TRAE CN")
			second, ok2 := tt.Find("选择 pi")
			if !ok1 || !ok2 || first.Y != second.Y || second.X <= first.X || tt.HasText("Codex") || tt.HasText("已安装") ||
				!tt.HasText("也可用于提炼记忆") || !tt.HasText("自动采集与召回") {
				t.Fatalf("unexpected Agent grid: %v", tt.Texts())
			}
			clickProjectUI(t, tt, "查看支持列表")
			if !tt.HasText("已检测到") || !tt.HasText("Codex") || !tt.HasText("npm i -g @openai/codex") {
				t.Fatalf("support list incomplete: %v", tt.Texts())
			}
			clickProjectUI(t, tt, "复制安装命令 Codex")
			if tt.Clipboard() != "npm i -g @openai/codex" {
				t.Fatal("support list did not copy install command")
			}
			tt.Key(0, ui.KeyEscape)
			s.Hosts[0].Detected, s.Hosts[1].Detected = false, false
			tt.Frame()
			if !tt.HasText("还没有检测到支持的 Agent") || !tt.HasText("Memlane 支持的 Agent") || !tt.HasText("跳过接入，继续准备环境") {
				t.Fatalf("zero detected state is incomplete: %v", tt.Texts())
			}
			clickProjectUI(t, tt, "上一步")
			if tt.HasText("让 Agent 代我安装") {
				t.Fatal("takeover shown without a detected Agent")
			}
		})
	}
}

func TestBeta3EnvironmentTechnicalDisclosureAndProgress(t *testing.T) {
	a := setupLayoutFixture()
	s := &a.environment
	s.Plan.Items[4].Requirement.Version = "BAAI/bge-small-zh-v1.5"
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"隔离运行环境", "本地记忆引擎", "本地语义搜索模型", "Agent 接入组件", "启动本地记忆服务"} {
		if !tt.HasText(label) {
			t.Errorf("missing capability %q", label)
		}
	}
	if tt.HasText("BAAI/bge-small-zh-v1.5") {
		t.Fatal("technical detail shown before disclosure")
	}
	tt.Advance(700 * time.Millisecond)
	fixtureImage(t, tt, "beta3-setup-environment")
	clickProjectUI(t, tt, "技术清单（版本、校验值与安装位置）")
	if !tt.HasText("BAAI/bge-small-zh-v1.5") {
		t.Fatal("technical disclosure omitted model version")
	}
	clickProjectUI(t, tt, "技术清单（版本、校验值与安装位置）")
	s.Busy = true
	s.Progress = bootstrap.InstallProgress{
		Component: "embedding", Stage: "downloading", BytesDone: 42 << 20, BytesTotal: 96 << 20,
		BytesPerSec: 12.4 * (1 << 20), Mirror: "mirror.example.test", FallbackAttempt: 2, FallbackTotal: 3, Elapsed: 68 * time.Second,
	}
	tt.Frame()
	for _, label := range []string{"正在下载", "42.0 / 96.0 MiB", "12.4 MiB/s", "mirror.example.test"} {
		if !tt.HasText(label) {
			t.Errorf("missing progress metric %q, texts %v", label, tt.Texts())
		}
	}
	fixtureImage(t, tt, "beta3-setup-progress")
	s.Busy, s.ExternalWorkerActive = false, true
	s.ExternalWorker = bootstrap.InstallWorkerState{Stage: "downloading", Component: "agent-plugin", Indeterminate: true, BytesDone: 2 << 20, ElapsedMs: 14000, FallbackAttempt: 2, FallbackTotal: 4}
	tt.Frame()
	if !tt.HasText("命令行安装进行中") || tt.HasText("停止") {
		t.Fatalf("external worker not displayed as read-only: %v", tt.Texts())
	}
	a.runEnvironment(true)
	if s.Busy || !strings.Contains(s.Message, "命令行正在后台安装组件") {
		t.Fatal("local start did not guard against an external worker")
	}
}

func TestBeta3InstallPreflightCatchesNewExternalWorker(t *testing.T) {
	a := setupLayoutFixture()
	s := &a.environment
	root := t.TempDir()
	s.Environment = &bootstrap.Environment{Options: bootstrap.EnvironmentOptions{Root: root}}
	s.Review = true
	a.inspectInstallWorkerHook = func(_ context.Context, actualRoot string) (bootstrap.InstallWorkerState, bool, error) {
		if actualRoot != root {
			t.Error("installation preflight checked the wrong component root")
		}
		return bootstrap.InstallWorkerState{Stage: "downloading", OperationID: "cli-install", Component: "python"}, true, nil
	}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.runEnvironment(true)
	drainReading(t, updates, func() bool { return !s.Busy })
	if !s.ExternalWorkerActive || s.ExternalWorker.OperationID != "cli-install" || s.Review ||
		s.Journal.ApprovedDigest != "" || s.Cancel != nil {
		t.Fatal("local consent or installation was recorded after a CLI worker acquired the lock")
	}
}

func TestBeta3LegacyWizardOnlyRestartsStaleOwnerOnClick(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storeID := strings.Repeat("a", 32)
	write := func(name string, value any) {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("store-identity.json", bootstrap.StoreReceipt{Schema: 1, StoreID: storeID, SourceCommit: "fixed", OwnerID: "test-owner", KeyID: "test-key", StorageInitialized: true})
	write("runtime.json", map[string]any{
		"first_install": bootstrap.FirstInstallation{Schema: 1, StoreID: storeID, Setup: true},
		"official_data": root, "service_commit": "fixed", "token_file": filepath.Join(root, "owner.token"), "service_url": coldStartTestURL,
	})
	write("first-install-wizard.json", map[string]any{"schema": 1, "store_id": storeID, "step": 2})
	config, err := LoadConfig(filepath.Join(root, "runtime.json"))
	a := newTestHost(config, err)
	s := &a.environment
	if !a.initialSetup || s.InitialStep != 3 {
		t.Fatalf("beta.2 step was not migrated: %d, %s", s.InitialStep, s.Error)
	}
	// Simulate a resumed installation with existing verified components but an old owner.
	_, item := environmentFixture()
	item.Observation.Status = bootstrap.Available
	s.InitialStep = 1
	s.HostsLoaded, s.Loaded = true, true
	s.Plan.Items = []bootstrap.Item{item}
	s.RuntimePreparation.ConfigPath = config.ConfigFile
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	var restarts atomic.Int32
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{StaleVersionDetected: restarts.Load() == 0, OwnerFingerprint: "verified-owner"}, nil
	}
	a.restartStaleRuntimeOwnerHook = func(_ context.Context, p bootstrap.FirstRuntime, fingerprint string) error {
		if p.ConfigPath != config.ConfigFile || fingerprint != "verified-owner" {
			t.Error("restart lost configuration binding or owner fingerprint")
		}
		restarts.Add(1)
		return nil
	}
	a.InspectOwnerRuntimeStatusAsync()
	drainReading(t, updates, func() bool { return s.OwnerStatusChecked })
	tt := ui.NewTester(a.View, 1200, 820)
	if s.InitialStep != 3 || !s.FastLaneChecked || s.Busy || s.RuntimeStarted || restarts.Load() != 0 ||
		!tt.HasText("检测到旧版后台仍在运行") || !tt.HasText("立即切换至新版服务") {
		t.Fatal("ready legacy installation did not offer explicit recovery on step 3")
	}
	wizard, err := bootstrap.ReadFirstWizardState(config.ConfigFile)
	if err != nil || wizard.Stage != bootstrap.WizardStageConnectAndEnable {
		t.Fatalf("fast-lane progress was not persisted: %+v %v", wizard, err)
	}
	clickProjectUI(t, tt, "复制救援指令交给 Agent")
	if tt.Clipboard() != agentTakeoverBeta2RescuePrompt() || !tt.HasText("已复制救援指令") || restarts.Load() != 0 {
		t.Fatal("rescue copy started a restart or copied a different prompt")
	}
	tt.Advance(700 * time.Millisecond)
	fixtureImage(t, tt, "beta3-setup-stale-owner")
	daily := setupLayoutFixture()
	daily.initialSetup, daily.page, daily.access.SettingsSection = false, "设置", "服务"
	daily.environment.OwnerStatus = s.OwnerStatus
	dailyView := ui.NewTester(daily.View, 1200, 820)
	if !dailyView.HasText("检测到旧版后台仍在运行") {
		t.Fatal("service settings omitted the stale runtime banner")
	}
	daily.environment.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, DeveloperCheckout: true}
	dailyView.Frame()
	if dailyView.HasText("检测到旧版后台仍在运行") {
		t.Fatal("service settings offered to replace a developer checkout")
	}

	clickProjectUI(t, tt, "立即切换至新版服务")
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon })
	tt.Frame()
	if !s.RuntimeStarted || restarts.Load() != 1 || tt.HasText("检测到旧版后台仍在运行") {
		t.Fatalf("restart not confirmed: %q", s.StaleDaemonError)
	}
}

func TestBeta3StepThreePinsAndPreviewsSelectedAgentsInBothThemes(t *testing.T) {
	darkBefore := testTokens.Dark
	t.Cleanup(func() { applyAppearance(darkBefore) })
	for _, theme := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(theme.name, func(t *testing.T) {
			applyAppearance(theme.dark)
			a := setupLayoutFixture()
			a.config.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: p1TestTokenFile(t)}
			a.config.GenerationFile = filepath.Join(t.TempDir(), "generation.json")
			a.config.AgentHosts = map[string]struct {
				Executable string `json:"executable"`
			}{
				"pi":    {Executable: "/synthetic/pi"},
				"codex": {Executable: "/synthetic/codex"},
			}
			a.environment.RuntimeStarted = true
			a.environment.SelectedAgents = []string{"pi"}
			updates := make(chan func(), 16)
			a.dispatch = func(fn func()) { updates <- fn }
			var previews, mutations atomic.Int32
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					mutations.Add(1)
					t.Errorf("selected-agent preload issued %s %s", r.Method, r.URL.Path)
					return
				}
				switch r.URL.Path {
				case "/v1/connections":
					json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 8, Connections: []AgentConnection{
						{ID: "codex", Kind: "codex", Detected: true, HostVersion: "2.0.0", Status: "not_connected"},
						{ID: "pi", Kind: "pi", Detected: true, HostVersion: "1.0.0", Status: "not_connected"},
					}})
				case "/v1/generation":
					json.NewEncoder(w).Encode(GenerationDirectory{})
				case "/v1/connections/pi/preview":
					previews.Add(1)
					json.NewEncoder(w).Encode(controlplane.ConnectionPreview{
						OK: true, InstanceID: "pi", Kind: "pi", Target: "/test/pi/settings.json", Status: "not_connected", ProposedSHA256: "reviewed", Revision: 8,
					})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})}
			a.setInitialStep(3)
			drainReading(t, updates, func() bool { return a.integrations.Loaded && !a.integrations.Loading && !a.integrations.Busy })
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetDark(theme.dark)
			tt.Advance(700 * time.Millisecond)
			if !tt.HasText("/test/pi/settings.json") || tt.HasText("Codex") ||
				!tt.HasText("全部接入（1）") || previews.Load() != 1 || mutations.Load() != 0 {
				t.Fatalf("invalid step 3 (%s): previews=%d, mutations=%d, texts=%v", theme.name, previews.Load(), mutations.Load(), tt.Texts())
			}
			fixtureImage(t, tt, "beta3-setup-connect-"+theme.name)
		})
	}
}

func TestBeta3InitializedOverviewOnlySwitchesStaleDaemonOnClick(t *testing.T) {
	config, writeConfig := beta3SetupRuntimeConfig(t)
	writeConfig(false)
	config, err := LoadConfig(config.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	a := newTestHost(config, nil)
	s := &a.environment
	s.RuntimePreparation.ConfigPath = config.ConfigFile
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "old-owner"}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	var restarts atomic.Int32
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{}, nil
	}
	a.restartStaleRuntimeOwnerHook = func(_ context.Context, _ bootstrap.FirstRuntime, fingerprint string) error {
		if fingerprint != "old-owner" {
			t.Errorf("unexpected daemon fingerprint %q", fingerprint)
		}
		restarts.Add(1)
		return nil
	}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })}
	tt := ui.NewTester(a.View, 1200, 820)
	if a.initialSetup || a.page != "总览" || !tt.HasText("检测到旧版后台仍在运行") ||
		!tt.HasText("立即切换至新版服务") || s.RestartingStaleDaemon || restarts.Load() != 0 {
		t.Fatalf("returning user was not offered an explicit switch: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "立即切换至新版服务")
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon })
	tt.Frame()
	if restarts.Load() != 1 || !s.RuntimeStarted || tt.HasText("检测到旧版后台仍在运行") {
		t.Fatalf("explicit switch did not clear the banner: %s", s.StaleDaemonError)
	}
}

func TestBeta3IdleStepThreeWakesToRefreshAgentReceipts(t *testing.T) {
	root := t.TempDir()
	a := setupLayoutFixture()
	a.config.ProjectControl = beta3ControlConfig(t, root)
	a.environment.RuntimeStarted, a.environment.InitialStep = true, 3
	s := &a.integrations
	s.Loaded, s.NextReceiptCheck = true, time.Now().Add(time.Hour)
	s.Connections.Connections = []AgentConnection{{ID: "pi", Kind: "pi", Status: "configured_pending_new_session"}}
	var reads atomic.Int32
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/connections" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		reads.Add(1)
		json.NewEncoder(w).Encode(ConnectionsDirectory{})
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	frames := 0
	tt := ui.NewTester(func(c *ui.Context) {
		frames++
		a.initialSetupShell(c)
	}, 1200, 820)
	tt.Advance(3 * time.Second)
	if reads.Load() != 0 || s.ReceiptCheckLoading {
		t.Fatal("a receipt was checked before its deadline")
	}
	s.NextReceiptCheck = time.Now().Add(-time.Second)
	tt.Advance(2 * time.Second)
	if !s.ReceiptCheckLoading {
		t.Fatal("idle Step 3 did not wake to check receipts")
	}
	drainReading(t, updates, func() bool { return !s.ReceiptCheckLoading })
	if reads.Load() != 1 {
		t.Fatalf("idle Step 3 checked receipts %d times", reads.Load())
	}
	s.Connections.Connections = []AgentConnection{{
		ID: "pi", Kind: "pi", Status: "configured_pending_new_session", NewSessions: 1,
		Capture: &AgentCaptureState{State: "healthy"},
	}}
	s.NextReceiptCheck = time.Time{}
	tt.Frame() // redraw when the receipt update is applied
	framesAfterReceipt := frames
	tt.Advance(5 * time.Second)
	if frames != framesAfterReceipt || reads.Load() != 1 || s.ReceiptCheckLoading {
		t.Fatal("Step 3 scheduled another wake after the pending receipt settled")
	}
}

func TestBeta3StaleOwnerUpgradeRequiresExistingRuntimeConfig(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the onboarding environment requires macOS")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMLANE_BOOTSTRAP_ROOT", filepath.Join(root, "components"))
	configPath := filepath.Join(root, "runtime.json")
	a := newTestHost(Config{ConfigFile: configPath, OfficialData: filepath.Join(root, "store")}, nil)
	s := &a.environment
	s.SelectionLoaded, s.Python, s.UV = true, "/bin/sh", "/bin/sh"
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "verified-owner"}
	a.restartStaleRuntimeOwnerHook = func(context.Context, bootstrap.FirstRuntime, string) error {
		t.Error("stale owner restart ran without an existing runtime configuration")
		return os.ErrInvalid
	}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.restartStaleRuntimeOwner()
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon })
	if !strings.Contains(s.StaleDaemonError, "open "+configPath+":") {
		t.Fatalf("upgrade preparation did not report the missing runtime configuration: %q", s.StaleDaemonError)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("upgrade preparation created runtime configuration: %v", err)
	}
}

func TestBeta3DailyStartupFailureRequiresExplicitRetry(t *testing.T) {
	for _, mode := range []string{"daily", "deferred"} {
		t.Run(mode, func(t *testing.T) {
			config, writeConfig := beta3SetupRuntimeConfig(t)
			if mode == "deferred" {
				if err := bootstrap.SaveFirstSetupDeferred(config.ConfigFile); err != nil {
					t.Fatal(err)
				}
			} else {
				writeConfig(false)
				var err error
				config, err = LoadConfig(config.ConfigFile)
				if err != nil {
					t.Fatal(err)
				}
			}
			a := newTestHost(config, nil)
			s := &a.environment
			if a.initialSetup || a.setupDeferredMode != (mode == "deferred") {
				t.Fatal("fixture did not open the expected runtime")
			}
			updates := make(chan func(), 64)
			a.dispatch = func(fn func()) { updates <- fn }
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })}
			a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
				return bootstrap.OwnerRuntimeStatus{}, nil
			}
			var attempts atomic.Int32
			a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
				attempts.Add(1)
				return bootstrap.FirstRuntime{}, errors.New("synthetic startup failure")
			}
			waitForStartup := func(want int32) {
				t.Helper()
				drainReading(t, updates, func() bool { return !s.ownerInspecting && !s.Busy })
				if got := attempts.Load(); got != want || !s.AutoRuntimeAttempted || s.RuntimeStarted ||
					s.RuntimeStartError != "synthetic startup failure" {
					t.Fatalf("expected %d failed startup attempts, got %d with attempted=%t started=%t error=%q",
						want, got, s.AutoRuntimeAttempted, s.RuntimeStarted, s.RuntimeStartError)
				}
			}

			a.Start()
			waitForStartup(1)
			a.Start()
			waitForStartup(1)
			a.RefreshOnFocus(a.page == "设置")
			waitForStartup(1)

			tt := ui.NewTester(a.View, 1200, 820)
			if !tt.HasText("记忆服务启动失败") || !tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
				t.Fatal("overview did not show the startup failure")
			}
			a.config.ServiceEnvironmentFile = filepath.Join(t.TempDir(), "missing-environment.json")
			s.Error = "environment error from previous detection"
			a.page, a.access.SettingsSection = "设置", "服务"
			tt.Frame()
			if !s.Loading || s.Error != "" || s.RuntimeStartError != "synthetic startup failure" ||
				!tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
				t.Fatal("opening service settings hid the runtime recovery action")
			}
			drainReading(t, updates, func() bool { return !s.Loading })
			tt.Frame()
			if !tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
				t.Fatal("completing environment detection hid the runtime recovery action")
			}
			s.Error = "environment error from previous detection"
			a.refreshEnvironment()
			if s.Error != "" || s.RuntimeStartError != "synthetic startup failure" {
				t.Fatal("explicit environment refresh cleared the runtime startup error")
			}
			drainReading(t, updates, func() bool { return !s.Loading })
			tt.SetDark(true)
			if !tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
				t.Fatal("service settings lost the runtime recovery action in dark appearance")
			}
			a.page = "总览"
			tt.Frame()
			if !tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
				t.Fatal("overview lost the runtime recovery action after environment detection")
			}
			tt.SetDark(false)
			clickProjectUI(t, tt, "重试启动")
			waitForStartup(2)
		})
	}
}

func beta3DailyRuntimeApp(t *testing.T) (*testHost, chan func()) {
	t.Helper()
	config, writeConfig := beta3SetupRuntimeConfig(t)
	writeConfig(false)
	config, err := LoadConfig(config.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	a := newTestHost(config, nil)
	updates := make(chan func(), 64)
	a.dispatch = func(fn func()) { updates <- fn }
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })}
	return a, updates
}

func TestBeta3FirstDailyOwnerInspectionFailureOffersRecheck(t *testing.T) {
	a, updates := beta3DailyRuntimeApp(t)
	s := &a.environment
	var inspections, startups atomic.Int32
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		if inspections.Add(1) <= 2 {
			return bootstrap.OwnerRuntimeStatus{}, errors.New("synthetic inspection failure")
		}
		return bootstrap.OwnerRuntimeStatus{State: "stopped"}, nil
	}
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		startups.Add(1)
		return bootstrap.FirstRuntime{}, nil
	}
	a.Start()
	drainReading(t, updates, func() bool { return !s.ownerInspecting })
	if s.OwnerStatusChecked || s.AutoRuntimeAttempted || startups.Load() != 0 || s.RuntimeStartError == "" {
		t.Fatal("first inspection did not leave an explicit recovery state")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("无法核对后台服务状态") || !tt.HasText("重新检查") {
		t.Fatal("overview did not offer owner recheck")
	}
	s.Loaded = true
	a.page, a.access.SettingsSection = "设置", "服务"
	tt.Frame()
	if !tt.HasText("无法核对后台服务状态") || !tt.HasText("重新检查") {
		t.Fatal("service settings did not offer owner recheck")
	}
	clickProjectUI(t, tt, "重新检查")
	drainReading(t, updates, func() bool { return !s.ownerInspecting && !s.Busy })
	tt.Frame()
	if s.OwnerStatusChecked || s.AutoRuntimeAttempted || inspections.Load() != 2 || startups.Load() != 0 ||
		!tt.HasText("重新检查") || tt.HasText("重试启动") {
		t.Fatal("repeated inspection failure did not preserve the recheck action")
	}
	clickProjectUI(t, tt, "重新检查")
	drainReading(t, updates, func() bool { return !s.ownerInspecting && !s.Busy })
	if !s.OwnerStatusChecked || !s.RuntimeStarted || s.RuntimeStartError != "" || inspections.Load() != 3 || startups.Load() != 1 {
		t.Fatal("explicit recheck did not start the runtime exactly once")
	}
}

func TestBeta3WizardFailedStaleOwnerRestartAfterStopRequiresExplicitStartup(t *testing.T) {
	config, _ := beta3SetupRuntimeConfig(t)
	config.ServiceEnvironmentFile = filepath.Join(t.TempDir(), "missing-environment.json")
	a := newTestHost(config, nil)
	s := &a.environment
	if !a.initialSetup {
		t.Fatal("fixture did not open the wizard")
	}
	_, item := environmentFixture()
	item.Observation.Status = bootstrap.Available
	s.InitialStep, s.Loaded, s.HostsLoaded, s.FastLaneChecked = 3, true, true, true
	s.Plan.Items = []bootstrap.Item{item}
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "old-owner"}
	s.RuntimePreparation.ConfigPath = config.ConfigFile

	updates := make(chan func(), 64)
	a.dispatch = func(fn func()) { updates <- fn }
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })}
	a.detectLocalHosts = func(bootstrap.HostDetectOptions) []bootstrap.DetectedHost { return nil }
	a.inspectInstallWorkerHook = func(context.Context, string) (bootstrap.InstallWorkerState, bool, error) {
		return bootstrap.InstallWorkerState{}, false, nil
	}
	const restartError = "synthetic failure after stopping old owner"
	a.restartStaleRuntimeOwnerHook = func(context.Context, bootstrap.FirstRuntime, string) error {
		return errors.New(restartError)
	}
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{State: "stopped"}, nil
	}
	var startups atomic.Int32
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		startups.Add(1)
		return bootstrap.FirstRuntime{}, nil
	}

	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "立即切换至新版服务")
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon && !s.ownerInspecting })
	tt.Frame()
	if s.InitialStep != 3 || s.staleRuntimeOwner() || !s.OwnerStatusChecked || !s.FastLaneChecked ||
		s.Busy || s.RuntimeStarted || startups.Load() != 0 || s.Error != restartError ||
		!tt.HasText(restartError) || !tt.HasText("重试启动") {
		t.Fatalf("wizard did not remain stopped with explicit recovery: error=%q, busy=%t, startups=%d", s.Error, s.Busy, startups.Load())
	}

	a.RefreshOnFocus(a.page == "设置")
	drainReading(t, updates, func() bool {
		return !s.ownerInspecting && !s.workerInspecting && !s.HostsLoading && !s.Loading
	})
	if s.Busy || s.RuntimeStarted || startups.Load() != 0 {
		t.Fatal("window focus implicitly started the wizard runtime")
	}
	tt.SetDark(true)
	tt.Frame()
	clickProjectUI(t, tt, "重试启动")
	if !s.Busy || s.Error != "" {
		t.Fatal("wizard retry did not start or clear the recovery error")
	}
	drainReading(t, updates, func() bool { return !s.Busy && !a.integrations.Loading })
	if s.InitialStep != 3 || !s.RuntimeStarted || s.AutoRuntimeAttempted || startups.Load() != 1 {
		t.Fatal("explicit retry did not start the wizard runtime exactly once on step 3")
	}
}

func TestBeta3FailedStaleOwnerRestartAfterStopRequiresExplicitStartup(t *testing.T) {
	a, updates := beta3DailyRuntimeApp(t)
	s := &a.environment
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "old-owner"}
	s.RuntimePreparation.ConfigPath = a.config.ConfigFile
	a.restartStaleRuntimeOwnerHook = func(context.Context, bootstrap.FirstRuntime, string) error {
		return errors.New("synthetic failure after stopping old owner")
	}
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{State: "stopped"}, nil
	}
	var startups atomic.Int32
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		startups.Add(1)
		return bootstrap.FirstRuntime{}, nil
	}
	a.restartStaleRuntimeOwner()
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon && !s.ownerInspecting })
	if s.staleRuntimeOwner() || s.RuntimeStarted || s.Busy || startups.Load() != 0 ||
		s.RuntimeStartError != "synthetic failure after stopping old owner" {
		t.Fatal("restart failure did not remain stopped with its recovery error")
	}
	a.RefreshOnFocus(a.page == "设置")
	drainReading(t, updates, func() bool { return !s.ownerInspecting })
	if s.Busy || startups.Load() != 0 {
		t.Fatal("window focus implicitly started the runtime")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText(s.RuntimeStartError) || !tt.HasText("重试启动") {
		t.Fatal("stopped runtime did not show explicit recovery")
	}
	clickProjectUI(t, tt, "重试启动")
	drainReading(t, updates, func() bool { return !s.ownerInspecting && !s.Busy })
	if !s.RuntimeStarted || s.RuntimeStartError != "" || startups.Load() != 1 {
		t.Fatal("explicit retry did not start the runtime exactly once")
	}
}

func TestBeta3FailedStaleOwnerRestartReinspectsFingerprint(t *testing.T) {
	a, updates := beta3DailyRuntimeApp(t)
	s := &a.environment
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "old-owner"}
	s.RuntimePreparation.ConfigPath = a.config.ConfigFile
	var restarts atomic.Int32
	a.restartStaleRuntimeOwnerHook = func(_ context.Context, _ bootstrap.FirstRuntime, fingerprint string) error {
		attempt := restarts.Add(1)
		if (attempt == 1 && fingerprint != "old-owner") || (attempt == 2 && fingerprint != "new-owner") {
			t.Errorf("restart used fingerprint %q", fingerprint)
		}
		return errors.New("synthetic owner change during restart")
	}
	var inspections atomic.Int32
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		if inspections.Add(1) == 1 {
			return bootstrap.OwnerRuntimeStatus{}, errors.New("synthetic inspection failure")
		}
		return bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "new-owner"}, nil
	}

	a.restartStaleRuntimeOwner()
	nextStartupUpdate(t, updates)()
	if s.RestartingStaleDaemon || s.OwnerStatusChecked || !s.ownerInspecting || s.StaleDaemonError == "" {
		t.Fatal("failed restart did not surface the error and invalidate the old owner check")
	}
	drainReading(t, updates, func() bool { return !s.ownerInspecting })
	tt := ui.NewTester(a.View, 1200, 820)
	if s.OwnerStatusChecked || s.RuntimeStartError == "" || !tt.HasText("重新检查") || !tt.HasText("立即切换至新版服务") {
		t.Fatal("failed follow-up inspection did not offer recheck")
	}
	clickProjectUI(t, tt, "立即切换至新版服务")
	if s.RestartingStaleDaemon {
		t.Fatal("switch button accepted an unverified fingerprint")
	}
	a.restartStaleRuntimeOwner()
	if s.RestartingStaleDaemon || restarts.Load() != 1 {
		t.Fatal("unverified fingerprint allowed an owner switch")
	}
	clickProjectUI(t, tt, "重新检查")
	drainReading(t, updates, func() bool { return !s.ownerInspecting })
	if !s.OwnerStatusChecked || s.OwnerStatus.OwnerFingerprint != "new-owner" {
		t.Fatalf("owner fingerprint was not refreshed: %+v", s.OwnerStatus)
	}
	clickProjectUI(t, tt, "立即切换至新版服务")
	drainReading(t, updates, func() bool { return !s.RestartingStaleDaemon && !s.ownerInspecting })
	if restarts.Load() != 2 {
		t.Fatal("verified fingerprint did not re-enable switching")
	}
}

func TestBeta3StaleOwnerRestartPublishesRuntimeAndGraphAssets(t *testing.T) {
	config, writeConfig := beta3SetupRuntimeConfig(t)
	writeConfig(false)
	raw, err := os.ReadFile(config.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]any
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatal(err)
	}
	assets := filepath.Join(t.TempDir(), "new-assets")
	updated["graph_assets"] = assets
	raw, err = json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ConfigFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	config.GraphAssets = filepath.Join(t.TempDir(), "old-assets")
	a := newTestHost(config, nil)
	s := &a.environment
	s.OwnerStatusChecked = true
	s.OwnerStatus = &bootstrap.OwnerRuntimeStatus{StaleVersionDetected: true, OwnerFingerprint: "old-owner"}
	s.RuntimePreparation.ConfigPath = config.ConfigFile

	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("{}"))
	})}
	var loaded, reloaded string
	a.host.RuntimeConfigLoaded = func(config Config) { loaded = config.GraphAssets }
	a.host.ReloadGraphAssets = func(dir string) {
		if loaded != assets || a.CurrentConfig().GraphAssets != assets {
			t.Fatal("graph reload ran before the new runtime config was published")
		}
		reloaded = dir
	}
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{}, nil
	}
	a.restartStaleRuntimeOwnerHook = func(context.Context, bootstrap.FirstRuntime, string) error {
		return nil
	}

	a.restartStaleRuntimeOwner()
	nextStartupUpdate(t, updates)()
	if !s.RuntimeStarted || reloaded != assets {
		t.Fatalf("restart did not publish the graph asset directory: %q", reloaded)
	}
}

func setupLayoutFixture() *testHost {
	a, item := environmentFixture()
	a.initialSetup = true
	a.environment.InitialStep = 2
	a.environment.Plan.Items = nil
	for _, d := range []struct{ id, name, version string }{{"uv", "uv", "0.12.3"}, {"python", "Python", "3.12.12"}, {"runtime", "运行库", "LanceDB 0.39.0 · FastEmbed 0.9.1"}, {"cognee-source", "Cognee", "ec6f408"}, {"embedding", "向量模型", "fixed"}, {"agent-plugin", "Agent 插件", "1.8.0 · a176248"}} {
		row := item
		row.Requirement.ID = d.id
		row.Requirement.Name = d.name
		row.Requirement.Version = d.version
		row.Requirement.Source = "https://official.example.test/" + strings.Repeat("fixed-source/", 12) + d.id
		a.environment.Plan.Items = append(a.environment.Plan.Items, row)
	}
	return a
}

func TestFocusedOnboardingStageMappingAndKeyboard(t *testing.T) {
	a := setupLayoutFixture()
	s := &a.environment
	s.InitialStep, s.HostsLoaded = 1, true
	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	if a.onboardingPage() != onboardingWelcome {
		t.Fatal("fresh startup must show welcome")
	}
	tt.Key(0, ui.KeyEnter)
	if a.onboardingPage() != onboardingAgents || s.InitialStep != 1 {
		t.Fatal("welcome Enter didn't enter step 1")
	}
	tt.Key(0, ui.KeyEnter)
	if a.onboardingPage() != onboardingEnv || s.InitialStep != 2 {
		t.Fatal("step 1 Enter didn't enter step 2")
	}
	a.navigateOnboarding(onboardingConnect)
	if a.onboardingPage() != onboardingEnv {
		t.Fatal("connection allowed before runtime start")
	}
	before, ok := tt.Find("准备本地记忆环境")
	if !ok || before.X != 300 || before.Y < 92 || before.Y > 115 {
		t.Fatalf("environment content alignment: %+v, found=%v", before, ok)
	}
	footer, ok := tt.Find("上一步")
	if !ok || footer.Y < 756 || footer.Y+footer.H > 820 {
		t.Fatalf("footer alignment: %+v, found=%v", footer, ok)
	}
	clickProjectUI(t, tt, "遇到问题")
	clickProjectUI(t, tt, "查看环境详情")
	if !s.Details || !tt.HasText("已检测组件路径") {
		t.Fatal("help menu did not open environment details")
	}
	tt.Key(0, ui.KeyEnter)
	if s.Busy || a.onboardingPage() != onboardingEnv {
		t.Fatal("modal Enter escaped into wizard")
	}
	tt.Key(0, ui.KeyEscape)
	if s.Details {
		t.Fatal("Escape did not close environment details")
	}
	s.RuntimeStarted = true
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.navigateOnboarding(onboardingConnect)
	tt.Frame()
	if s.InitialStep != 3 || a.onboardingPage() != onboardingProcess || !tt.HasText("用哪个模型提炼记忆？") {
		t.Fatalf("empty selection did not skip connection: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "返回选择 Agent")
	if a.onboardingPage() != onboardingAgents {
		t.Fatal("could not revise empty selection")
	}
	s.SelectedAgents = []string{"pi"}
	a.navigateOnboarding(onboardingConnect)
	if a.onboardingPage() != onboardingConnect {
		t.Fatal("selected host must be reviewed before connecting")
	}
	a.showOnboardingProcess()
	tt.Frame()
	clickProjectUI(t, tt, "上一步")
	if a.onboardingPage() != onboardingConnect {
		t.Fatal("back did not return to selected host")
	}
}

func TestFocusedOnboardingDoneMotionAndSummary(t *testing.T) {
	for _, options := range []struct {
		name         string
		dark, reduce bool
	}{{"light", false, false}, {"dark-reduced", true, true}} {
		t.Run(options.name, func(t *testing.T) {
			a := setupLayoutFixture()
			a.environment.RuntimeStarted = true
			a.environment.SelectedAgents = []string{"pi"}
			a.integrations.Connections.Connections = []AgentConnection{{ID: "pi", Kind: "pi", Status: "configured_pending_new_session"}}
			a.showOnboardingDone("pi · tested-model")
			show := false
			tt := ui.NewTester(func(c *ui.Context) {
				if show {
					a.View(c)
				}
			}, 1200, 820)
			tt.SetDark(options.dark)
			tt.SetPreferences(ui.Preferences{ReduceMotion: options.reduce})
			show = true
			tt.Frame()
			if options.reduce && tt.FramePending() {
				t.Fatal("done animation requested another frame under ReduceMotion")
			}
			tt.Advance(time.Second)
			for _, title := range []string{"记忆提炼已启用", "本地记忆服务", "Agent 接入", "pi · tested-model", "1 个待新会话", onboardingRestartHint("pi")} {
				if !tt.HasText(title) {
					t.Fatalf("done missing %q: %v", title, tt.Texts())
				}
			}
			if tt.HasText("遇到问题") || tt.HasText("上一步") || tt.FramePending() {
				t.Fatal("done retained navigation or animation after settling")
			}
			fixtureImage(t, tt, "focused-done-"+options.name)
			tt.Key(0, ui.KeyEnter)
			if a.initialSetup || a.page != "总览" {
				t.Fatal("done Enter did not open overview")
			}
		})
	}
}

func TestSettingsEnvironmentShowsLadybugInRuntimeSummary(t *testing.T) {
	darkBefore := testTokens.Dark
	t.Cleanup(func() { applyAppearance(darkBefore) })
	a := setupLayoutFixture()
	a.environment.Environment = &bootstrap.Environment{
		Runtime: bootstrap.RuntimeDriver{Lock: []byte("lancedb==0.39.0\nladybug==0.19.0\nfastembed==0.9.1\n")},
	}
	const summary = "LanceDB 0.39.0 · Ladybug 0.19.0 · FastEmbed 0.9.1"
	for _, appearance := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(appearance.name, func(t *testing.T) {
			applyAppearance(appearance.dark)
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Themed(c, homeTheme).Fill().Children(func() {
					ui.Scroll(c).Fill().Children(func() { a.environmentSetup(c, false) })
				})
			}, 1200, 820)
			tt.SetDark(appearance.dark)
			tt.Frame()
			if !tt.HasText(summary) {
				t.Fatalf("runtime summary missing %q", summary)
			}
			fixtureImage(t, tt, "environment-runtime-"+appearance.name)
		})
	}
}

func TestOnboardingMascotPausesWhenWindowLosesFocus(t *testing.T) {
	a := setupLayoutFixture()
	a.environment.InitialStep, a.environment.HostsLoaded = 1, true
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Advance(time.Second)
	if !tt.FramePending() {
		t.Fatal("focused welcome mascot is not animating")
	}
	a.windowInactive = true
	tt.Frame()
	if tt.FramePending() {
		t.Fatal("unfocused welcome mascot still requests animation frames")
	}
	a.windowInactive = false
	tt.Frame()
	if !tt.FramePending() {
		t.Fatal("welcome mascot did not resume after focus returned")
	}
}
