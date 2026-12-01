package settings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
)

func TestEnvironmentManualSelectionRestoresAcrossAppInstances(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMLANE_BOOTSTRAP_ROOT", filepath.Join(root, "components"))
	cfg := Config{ConfigFile: "/synthetic/runtime.json", Python: "/original/python"}
	options := bootstrap.EnvironmentOptions{Root: os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), Python: "/manual/python", ModelCache: "/manual/cache"}
	if err := bootstrap.SaveSelections(options, cfg.ConfigFile); err != nil {
		t.Fatal(err)
	}
	a := newTestHost(cfg, nil)
	restored, err := loadEnvironmentOptions(a.config, a.environment)
	if err != nil || restored.Python != "/manual/python" || restored.ModelCache != "/manual/cache" {
		t.Fatal(restored, err)
	}
	b := newTestHost(cfg, nil)
	restored, err = loadEnvironmentOptions(b.config, b.environment)
	if err != nil || restored.Python != "/manual/python" {
		t.Fatal(restored, err)
	}
}

func TestEnvironmentPathDialogCancelPreservesSelectedPaths(t *testing.T) {
	for _, action := range []string{"取消", "关闭路径编辑"} {
		t.Run(action, func(t *testing.T) {
			a, _ := environmentFixture()
			s := &a.environment
			s.Plan.Items[0].Observation.Status = bootstrap.Available
			s.Python, s.ModelCache, s.Source = "/selected/python", "/selected/model", "/selected/source"
			s.Details, s.SelectionLoaded = true, true
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Themed(c, homeTheme).Fill().Children(func() {
					ui.Scroll(c).Fill().Children(func() { a.environmentSetup(c, false) })
				})
			}, 1200, 820)
			clickProjectUI(t, tt, "指定已有路径")
			if !s.PathDialog || s.PathDraft.Python != "/selected/python" {
				t.Fatal("editor did not snapshot the selected paths")
			}
			clickProjectUI(t, tt, "输入Python 路径")
			tt.Type("/draft")
			if s.Python != "/selected/python" || s.PathDraft.Python == s.Python {
				t.Fatalf("typing did not edit only the draft: selected=%q draft=%q", s.Python, s.PathDraft.Python)
			}
			clickProjectUI(t, tt, action)
			if s.PathDialog || s.PathDraft != (environmentPathDraft{}) || s.Python != "/selected/python" || s.ModelCache != "/selected/model" || s.Source != "/selected/source" || s.Generation != 0 {
				t.Fatal("cancel or close applied the draft or started detection")
			}
			clickProjectUI(t, tt, "指定已有路径")
			if s.PathDraft.Python != "/selected/python" || s.PathDraft.ModelCache != "/selected/model" {
				t.Fatal("reopen restored the cancelled draft")
			}
		})
	}
}

func TestEnvironmentDiagnosticExportWithoutServiceUsesNativeSaveChoice(t *testing.T) {
	a, _ := environmentFixture()
	path := filepath.Join(t.TempDir(), "failure.zip")
	a.host.ChooseDiagnosticPath = func() (string, error) { return path, nil }
	updates := make(chan func(), 4)
	a.dispatch = func(fn func()) { updates <- fn }
	a.exportEnvironmentDiagnostic()
	drainReading(t, updates, func() bool { return !a.environment.Exporting })
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if a.environment.Message != "诊断包已导出" {
		t.Fatal("diagnostic export depended on installed service")
	}
}

func environmentFixture() (*testHost, bootstrap.Item) {
	a := newTestHost(Config{}, nil)
	a.environment.Loaded = true
	item := bootstrap.Item{Requirement: bootstrap.Requirement{ID: "python", Name: "Python", Purpose: "运行本地记忆引擎", Version: "3.12.12", Source: "https://official.example.test/pinned", Destination: "/synthetic/components/python", Digest: "fixed", DownloadBytes: 10 << 20, InstalledBytes: 30 << 20}, Observation: bootstrap.Observation{Status: bootstrap.Missing}}
	a.environment.Plan = bootstrap.Plan{Items: []bootstrap.Item{item}}
	return a, item
}

func environmentTester(a *testHost) *ui.Tester {
	a.initialSetup = true
	a.environment.InitialStep = 2
	return ui.NewTester(a.View, 1200, 820)
}

func TestOnboardingEnvironmentStartsAndRetriesAfterOwnerCheck(t *testing.T) {
	config, _ := beta3SetupRuntimeConfig(t)
	a, item := environmentFixture()
	a.config, a.client.Config = config, config
	s := &a.environment
	item.Observation.Status = bootstrap.Available
	s.Plan.Items = []bootstrap.Item{item}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	var inspections, startups atomic.Int32
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		inspections.Add(1)
		return bootstrap.OwnerRuntimeStatus{State: "stopped"}, nil
	}
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		if startups.Add(1) == 1 {
			return bootstrap.FirstRuntime{}, errors.New("启动失败 API_KEY=secret-value")
		}
		return bootstrap.FirstRuntime{ConfigPath: config.ConfigFile}, nil
	}
	a.inspectLocalRuntime = func(context.Context, string, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "stopped", Plan: bootstrap.Plan{Items: []bootstrap.Item{item}}}, nil
	}
	tt := environmentTester(a)

	a.InspectOwnerRuntimeStatusAsync()
	drainReading(t, updates, func() bool { return !s.ownerInspecting })
	if s.Busy || startups.Load() != 0 {
		t.Fatal("inspection alone started the service")
	}
	clickProjectUI(t, tt, "启动服务")
	drainReading(t, updates, func() bool { return !s.Busy })
	tt.Frame()
	if !s.OnboardingRuntimeFailed || !s.OnboardingLogOpen || a.onboardingPage() != onboardingEnv ||
		strings.Contains(s.onboardingLogText(), "secret-value") || !tt.HasText("重新检测") || tt.HasText("重新启动服务") {
		t.Fatal("startup failure did not remain recoverable with a safe log")
	}

	// Ownership may be unknown when the runtime configuration has only just
	// been written by the first startup attempt. One retry must do both jobs.
	s.OwnerStatusChecked, s.OwnerStatus = false, nil
	clickProjectUI(t, tt, "重新检测")
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	clickProjectUI(t, tt, "启动服务")
	if !s.ownerInspecting || !s.onboardingStartRequested || s.Busy {
		t.Fatal("retry did not await owner inspection")
	}
	drainReading(t, updates, func() bool { return !s.ownerInspecting && !s.onboardingStartRequested && !s.Busy })
	if inspections.Load() != 2 || startups.Load() != 2 || !s.RuntimeStarted || a.onboardingPage() != onboardingEnv ||
		a.onboarding.toast != "本地记忆服务已就绪" || !strings.Contains(s.onboardingLogText(), "健康检查") {
		t.Fatalf("valid recovery did not start and advance exactly once: inspections=%d starts=%d page=%d error=%q", inspections.Load(), startups.Load(), a.onboardingPage(), s.Error)
	}
}

func TestExplicitMissingRuntimeDoesNotBecomeAnotherFirstInstallation(t *testing.T) {
	app := newTestHost(Config{ConfigFile: "/synthetic/daily/runtime.json"}, os.ErrNotExist)
	if app.initialSetup {
		t.Fatal("missing existing configuration silently became a new library")
	}
	fresh := newTestHost(Config{ConfigFile: "/synthetic/default/runtime.json", FirstInstallDefault: true}, os.ErrNotExist)
	if !fresh.initialSetup {
		t.Fatal("default first installation unavailable")
	}
}

func TestSettingsEnvironmentShowsRedactedErrorsWithDetailsCollapsed(t *testing.T) {
	a, _ := environmentFixture()
	a.environment.Error = "下载失败 API_KEY=private-secret https://user:private-password@example.test/file"
	tt := ui.NewTester(func(c *ui.Context) { a.environmentSetup(c, false) }, 1200, 820)
	for _, expanded := range []bool{false, true} {
		a.environment.Details = expanded
		tt.Frame()
		if !tt.HasText("准备未完成") || !tt.HasText("下载失败") ||
			tt.HasText("private-secret") || tt.HasText("private-password") {
			t.Fatalf("unsafe or hidden error summary: %v", tt.Texts())
		}
	}
}

func TestOnboardingExternalInstallCopiesDisplayedInstructions(t *testing.T) {
	a, _ := environmentFixture()
	tt := environmentTester(a)
	const command = `uv pip install "cognee==1.6.7"`
	if !tt.HasText("安装本地记忆服务") || tt.HasText(command) || tt.HasText("请帮我在这台 Mac 上配好 Memlane") {
		t.Fatal("the initial view should show both collapsed installation options")
	}
	first := slices.Index(tt.Texts(), "1. 复制命令，在终端安装")
	second := slices.Index(tt.Texts(), "2. 让你的 Agent 帮忙安装")
	if first < 0 || second <= first {
		t.Fatalf("installation options differ from the confirmed preview: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "1. 复制命令，在终端安装")
	clickProjectUI(t, tt, "复制命令")
	if got := tt.Clipboard(); got != command {
		t.Fatalf("terminal clipboard = %q", got)
	}
	clickProjectUI(t, tt, "2. 让你的 Agent 帮忙安装")
	clickProjectUI(t, tt, "复制提示词")
	prompt := tt.Clipboard()
	for _, want := range []string{"请帮我在这台 Mac 上配好 Memlane", "doctor --json", command, "uv pip check", "保留已有配置和第三方 Hook", "已配置，待验证", "全程保留已有记忆库"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the copied prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, "INSTALL.md") {
		t.Fatal("instructions must be complete in the clipboard")
	}
}

func TestOnboardingReturningFromTerminalRefreshesInFlightDetection(t *testing.T) {
	a, item := environmentFixture()
	s := &a.environment
	a.initialSetup, s.InitialStep = true, 2
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	calls := make(chan chan bootstrap.LocalRuntimeStatus, 2)
	started := make(chan struct{}, 1)
	finishStart := make(chan struct{})
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		started <- struct{}{}
		<-finishStart
		return bootstrap.FirstRuntime{}, context.Canceled
	}
	a.inspectLocalRuntime = func(context.Context, string, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		response := make(chan bootstrap.LocalRuntimeStatus, 1)
		calls <- response
		return <-response, nil
	}
	waitForInspection := func() chan bootstrap.LocalRuntimeStatus {
		t.Helper()
		select {
		case response := <-calls:
			return response
		case <-time.After(3 * time.Second):
			t.Fatal("did not check live environment")
			return nil
		}
	}

	tt := environmentTester(a)
	a.refreshEnvironment()
	beforeExternalInstall := waitForInspection()
	a.RefreshOnFocus(false)
	beforeExternalInstall <- bootstrap.LocalRuntimeStatus{State: "needs_install", Plan: s.Plan}
	drainReading(t, updates, func() bool {
		return !s.HostsLoading && s.Generation == 2
	})
	item.Observation.Status = bootstrap.Available
	waitForInspection() <- bootstrap.LocalRuntimeStatus{State: "stopped", Plan: bootstrap.Plan{Items: []bootstrap.Item{item}}}
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("returning with prepared dependencies did not start the service")
	}
	if !tt.HasText("正在启动 Memlane 服务") || slices.Contains(tt.Texts(), "连接 Agent") {
		t.Fatalf("connection must wait for the service health checks: %v", tt.Texts())
	}
	close(finishStart)
	drainReading(t, updates, func() bool { return !s.Busy })
	a.refreshEnvironment()
	waitForInspection() <- bootstrap.LocalRuntimeStatus{State: "stopped", Plan: bootstrap.Plan{Items: []bootstrap.Item{item}}}
	drainReading(t, updates, func() bool { return !s.Loading })
	if s.Busy {
		t.Fatal("repeated refresh of an already stopped service restarted the launch")
	}
}

func TestOnboardingLockedUnhealthyRuntimeCopiesBoundRecovery(t *testing.T) {
	config, _ := beta3SetupRuntimeConfig(t)
	a, _ := environmentFixture()
	a.config, a.client.Config = config, config
	const fingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	a.inspectLocalRuntime = func(context.Context, string, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "error", Detail: "记忆引擎已退出 API_KEY=secret-value"}, nil
	}
	a.inspectOwnerRuntimeStatusHook = func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.OwnerRuntimeStatus{State: "ready", OwnerLocked: true, OwnerFingerprint: fingerprint, OwnerPhase: "ready"}, nil
	}
	updates := make(chan func(), 24)
	a.dispatch = func(fn func()) { updates <- fn }
	a.prepareAndStartFirstRuntime = func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error) {
		t.Error("copying recovery instructions must not start or stop the service")
		return bootstrap.FirstRuntime{}, nil
	}
	tt := environmentTester(a)
	a.refreshEnvironment()
	drainReading(t, updates, func() bool { return !a.environment.Loading })
	tt.Frame()
	if !tt.HasText("记忆引擎已退出") || tt.HasText("重新启动服务") || tt.HasText("secret-value") {
		t.Fatalf("incorrect locked service actions: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "复制恢复步骤")
	for _, want := range []string{"stop --dry-run --json", "stop --apply --owner-fingerprint " + fingerprint, "start --json", "等我确认", "stop 的退出码为 0"} {
		if !strings.Contains(tt.Clipboard(), want) {
			t.Fatalf("missing %q in recovery instructions", want)
		}
	}
	if strings.Contains(tt.Clipboard(), "secret-value") {
		t.Fatal("recovery instructions exposed the raw failure")
	}
}
