package settings

import (
	"context"
	"errors"
	"net/http"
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

func TestEnvironmentNativeComponentZeroPythonPrompts(t *testing.T) {
	a, _ := environmentFixture()
	s := &a.environment
	s.Plan.Items[0].Observation.Status = bootstrap.Available
	s.Plan.Items[0].Observation.Path = "/synthetic/library-native"
	s.Details = true
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() {
			ui.Scroll(c).Fill().Children(func() { a.environmentSetup(c, false) })
		})
	}, 1200, 820)
	if !tt.HasText("Memlane 原生记忆引擎") || !tt.HasText("使用位置") || !tt.HasText("/synthetic/library-native") {
		t.Fatalf("native engine component or path missing from settings: %v", tt.Texts())
	}
	for _, forbidden := range []string{"指定已有路径", "指定已有 Python", "Python 路径", "uv 路径", "Cognee 源码目录", `uv pip install "cognee==1.6.7"`} {
		if tt.HasText(forbidden) {
			t.Fatalf("retired Python/Cognee UI element %q still rendered: %v", forbidden, tt.Texts())
		}
	}
}

func TestDailyEnvironmentDetectPopulatesNativePlanAndLocation(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "management.token")
	if err := os.WriteFile(tokenFile, []byte("daily-env-detect-management-token-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	storeRoot := filepath.Join(dir, "library-native")
	cfg := Config{
		ConfigFile:   filepath.Join(dir, "runtime.json"),
		OfficialData: storeRoot,
		ProjectControl: &ProjectControlConfig{
			URL:                 "http://127.0.0.1:61256",
			ManagementTokenFile: tokenFile,
		},
	}
	a := newTestHost(cfg, nil)
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"status":"ready","engine_ok":true}`))
			return
		}
		http.NotFound(w, r)
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	a.refreshEnvironment()
	drainReading(t, updates, func() bool { return a.environment.Loaded && !a.environment.Loading })

	if a.environment.RuntimeState != "ready" || len(a.environment.Plan.Items) != 1 {
		t.Fatalf("daily environment inspect returned empty plan: state=%q items=%+v", a.environment.RuntimeState, a.environment.Plan.Items)
	}
	if got := a.environment.Plan.Items[0].Observation.Path; got != storeRoot {
		t.Fatalf("native-engine path = %q, want %q", got, storeRoot)
	}
	a.environment.Details = true
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() {
			ui.Scroll(c).Fill().Children(func() { a.environmentSetup(c, false) })
		})
	}, 1200, 820)
	for _, want := range []string{"运行环境", "服务已就绪", "Memlane 原生记忆引擎", "可用", "使用位置", storeRoot} {
		if !tt.HasText(want) {
			t.Fatalf("daily runtime environment missing %q; texts=%v", want, tt.Texts())
		}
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
	item := bootstrap.Item{Requirement: bootstrap.Requirement{ID: "native-engine", Name: "Memlane 原生记忆引擎", Purpose: "内置 Go SQLite + FTS5 + 向量检索引擎（零 Python 依赖）", Version: "native"}, Observation: bootstrap.Observation{Status: bootstrap.Missing}}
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

func TestOnboardingNeedsInstallCopiesNativeAgentPrompt(t *testing.T) {
	a, _ := environmentFixture()
	tt := environmentTester(a)
	if !tt.HasText("准备本地记忆服务") || tt.HasText("请帮我在这台 Mac 上配好 Memlane") {
		t.Fatalf("the initial view should show the collapsed Agent helper option: %v", tt.Texts())
	}
	for _, forbidden := range []string{`uv pip install "cognee==1.6.7"`, "1. 复制命令，在终端安装", "指定已有 Python"} {
		if tt.HasText(forbidden) {
			t.Fatalf("retired Python/uv UI text %q still rendered: %v", forbidden, tt.Texts())
		}
	}
	clickProjectUI(t, tt, "让你的 Agent 帮忙检查与配置")
	clickProjectUI(t, tt, "复制提示词")
	prompt := tt.Clipboard()
	for _, want := range []string{"请帮我在这台 Mac 上配好 Memlane", "doctor --json", "原生记忆引擎", "保留已有配置和第三方 Hook", "已配置，待验证", "全程保留已有记忆库"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the copied prompt is missing %q", want)
		}
	}
	for _, forbidden := range []string{"cognee==1.6.7", "uv pip", "INSTALL.md"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("the copied prompt must not contain %q", forbidden)
		}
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
