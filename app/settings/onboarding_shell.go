package settings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type onboardingPage uint8

const (
	onboardingWelcome onboardingPage = iota
	onboardingAgents
	onboardingEnv
	onboardingConnect
	onboardingProcess
	onboardingDone
)

const (
	onboardingWidth       = 600
	runtimeStartupStopped = "已停止等待，可以重新检查后台服务。"
	onboardingLogMaxLines = 500
	onboardingLogMaxBytes = 2048
)

var (
	onboardingTerminalIcon = kitui.IconSVG(`<rect x="2.5" y="4" width="15" height="12" rx="2"/><path d="m6 7 3 3-3 3m5 0h3"/>`)
	onboardingChatIcon     = kitui.IconSVG(`<path d="M3.5 4h13v9h-9l-4 3z"/>`)
	onboardingSparkIcon    = kitui.IconSVG(`<path d="M10 3v4m0 6v4M3 10h4m6 0h4M5 5l2 2m6 6 2 2m0-10-2 2m-6 6-2 2"/>`)
	installDisclosureOpen  = kitui.IconSVG(`<path d="m5 8 5 5 5-5"/>`)
)

type onboardingState struct {
	page, lastPage     onboardingPage
	run                uint64
	support            bool
	toast, method      string
	toastUntil, doneAt time.Time
}

type installOption uint8

const installAgent installOption = 1

type onboardingLogLine struct {
	text   string
	failed bool
}

type ownerInspectMode uint8

const (
	ownerInspectAuto ownerInspectMode = iota
	ownerInspectRetry
	ownerInspectStatusOnly
)

func wizardStageForStep(step int) string {
	return [...]string{bootstrap.WizardStageSelectAgent, bootstrap.WizardStagePrepareEnv, bootstrap.WizardStageConnectAndEnable}[step-1]
}

func (a *Controller) onboardingPage() onboardingPage {
	if a.onboarding.page != onboardingWelcome {
		return a.onboarding.page
	}
	if a.environment.InitialStep == 3 && a.environment.RuntimeStarted {
		return onboardingConnect
	}
	return onboardingEnv
}

func (a *Controller) skipsOnboardingConnections() bool {
	return a.environment.SelectedAgentsExplicit && len(a.environment.SelectedAgents) == 0
}

func (a *Controller) onboardingBusy() bool {
	s := &a.environment
	return s.Busy || s.RestartingStaleDaemon || s.onboardingStartRequested || a.integrations.Busy
}

func (a *Controller) canEnterConnectionStep() bool {
	return a.environment.RuntimeStarted && !a.environment.staleRuntimeOwner()
}

func (a *Controller) isSetupOnlyRuntime() bool {
	return a.setupDeferredMode || a.config.GenerationMode == "unconfigured" ||
		(a.config.FirstInstall != nil && a.config.FirstInstall.Setup)
}

func (a *Controller) canActivateFirstRuntimeFromSettings() bool {
	return !a.initialSetup && a.config.FirstInstall != nil && a.isSetupOnlyRuntime()
}

func (a *Controller) canDeferFirstGenerationSetup() bool {
	s := &a.environment
	return s.RuntimeStarted && !s.Busy && !s.RestartingStaleDaemon && !s.staleRuntimeOwner() &&
		!a.integrations.Busy && a.onboardingGeneration.activationRef == nil
}

func (a *Controller) setInitialStep(step int) {
	s := &a.environment
	if step < 1 || step > 3 || s.Busy || s.RestartingStaleDaemon || a.integrations.Busy || (step == 3 && !a.canEnterConnectionStep()) {
		return
	}
	if a.config.FirstInstall != nil {
		if err := bootstrap.SaveFirstWizardState(a.config.ConfigFile, step, wizardStageForStep(step)); err != nil {
			s.OnboardingRuntimeFailed, s.Error = false, bootstrap.RedactInstallerText(err.Error())
			return
		}
		if a.firstMemory.since.IsZero() {
			a.restoreFirstMemoryGuide()
		}
	}
	if step != s.InitialStep {
		s.pinnedPreviewRequested = nil
	}
	s.InitialStep = step
	a.onboarding.page = onboardingAgents + onboardingPage(step-1)
	if step == 3 && s.RuntimeStarted {
		a.refreshWizardIntegrations()
	}
}

func (a *Controller) refreshWizardIntegrations() {
	a.integrations.PinnedAgentKinds = a.environment.SelectedAgents
	a.RefreshIntegrations()
}

func (a *Controller) navigateOnboarding(page onboardingPage) {
	if a.onboardingBusy() || a.onboardingPage() == onboardingDone {
		return
	}
	if page == onboardingProcess {
		a.showOnboardingProcess()
		return
	}
	if page == onboardingAgents || page == onboardingEnv || page == onboardingConnect {
		a.setInitialStep(int(page))
	}
}

func (a *Controller) showOnboardingProcess() {
	if !a.onboardingBusy() && a.environment.InitialStep == 3 && a.environment.RuntimeStarted && !a.environment.staleRuntimeOwner() {
		a.onboarding.page = onboardingProcess
	}
}

func (a *Controller) showOnboardingDone(method string) {
	a.onboarding.page, a.onboarding.method, a.onboarding.doneAt, a.onboarding.toast = onboardingDone, method, time.Time{}, ""
}

func (a *Controller) finishOnboarding() {
	a.initialSetup = false
	a.navigateOverview()
	a.Start()
}

func (a *Controller) showOnboardingToast(message string) {
	a.onboarding.toast, a.onboarding.toastUntil = message, time.Now().Add(2200*time.Millisecond)
}

func (a *Controller) deferFirstGenerationSetup() {
	if !a.initialSetup || !a.canDeferFirstGenerationSetup() {
		return
	}
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		if err := bootstrap.SaveFirstSetupDeferred(a.config.ConfigFile); err != nil {
			a.environment.Error = "无法保存延后配置：" + bootstrap.RedactInstallerText(err.Error())
			return
		}
	}
	a.initialSetup, a.setupDeferredMode, a.setupDeferredToastDismissed = false, true, false
	a.navigateOverview()
	a.Start()
}

func (a *Controller) continueEnvironment() {
	s := &a.environment
	if a.canEnterConnectionStep() {
		a.setInitialStep(2)
		return
	}
	if a.config.FirstInstall != nil && (s.ownerInspecting || !s.OwnerStatusChecked || s.OwnerStatus == nil) {
		s.onboardingStartRequested = true
		a.InspectOwnerRuntimeStatusAsync()
		return
	}
	a.beginFirstRuntime(2)
}

// --- First runtime startup & stale owner management ---

func (s *EnvironmentSetupState) staleRuntimeOwner() bool {
	return s.OwnerStatus != nil && s.OwnerStatus.StaleVersionDetected && !s.OwnerStatus.DeveloperCheckout
}

func (a *Controller) shouldInspectDailyRuntimeOwner() bool {
	s := &a.environment
	return !a.initialSetup && a.config.FirstInstall != nil && (!s.RuntimeStarted || !s.OwnerStatusChecked || s.staleRuntimeOwner())
}

func (a *Controller) InspectOwnerRuntimeStatusAsync() { a.inspectOwnerRuntimeStatus(ownerInspectAuto) }
func (a *Controller) inspectOwnerRuntimeStatusOnlyAsync() {
	a.inspectOwnerRuntimeStatus(ownerInspectStatusOnly)
}

func (a *Controller) ownerRuntimeInspector() func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
	if a.inspectOwnerRuntimeStatusHook != nil {
		return a.inspectOwnerRuntimeStatusHook
	}
	return func(ctx context.Context, path, root string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.InspectOwnerRuntimeStatus(ctx, path, root, a.host.RuntimeAssets)
	}
}

func (a *Controller) inspectOwnerRuntimeStatus(mode ownerInspectMode) {
	s := &a.environment
	if a.config.FirstInstall == nil || s.ownerInspecting || s.RestartingStaleDaemon || !a.canDispatch() {
		return
	}
	resumeStartup := !s.OwnerStatusChecked && !s.RuntimeStarted
	s.ownerInspecting = true
	path, root, inspect := a.config.ConfigFile, os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), a.ownerRuntimeInspector()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		status, err := inspect(ctx, path, root)
		a.dispatch(func() {
			s.ownerInspecting = false
			if path != a.config.ConfigFile || s.RestartingStaleDaemon {
				s.onboardingStartRequested = false
				return
			}
			s.OwnerStatusChecked = err == nil
			if err == nil {
				wasStale := s.staleRuntimeOwner()
				s.OwnerStatus = &status
				if wasStale && !s.staleRuntimeOwner() && mode != ownerInspectStatusOnly {
					s.FastLaneChecked = false
				}
			}
			if a.initialSetup {
				if s.onboardingStartRequested {
					s.onboardingStartRequested = false
					if err != nil {
						s.OnboardingRuntimeFailed, s.Error = false, "无法核对后台服务版本，请重新检查。"
					} else {
						a.continueEnvironment()
					}
					return
				}
				if mode == ownerInspectStatusOnly {
					s.FastLaneChecked = true
					if err != nil {
						s.OnboardingRuntimeFailed, s.Error = false, "无法核对后台服务版本，请重新检查。"
					} else if !s.staleRuntimeOwner() && !s.RuntimeStarted {
						s.RuntimeState, s.Error = "error", firstNonEmptyText(s.StaleDaemonError, "旧版后台已停止，请重新检测环境后启动服务。")
					}
					return
				}
				if err != nil && s.OwnerStatus == nil {
					s.OnboardingRuntimeFailed, s.Error = false, "无法核对后台服务版本，请重新检测。"
				}
				a.advanceFirstRuntimeStartup()
				return
			}
			if mode == ownerInspectStatusOnly {
				s.AutoRuntimeAttempted = true
			}
			if err != nil {
				s.RuntimeStartError = "无法核对后台服务状态，请重新检查。"
				return
			}
			switch {
			case s.RuntimeStarted || s.staleRuntimeOwner():
				s.RuntimeStartError = ""
			case mode == ownerInspectStatusOnly:
				s.RuntimeStartError = firstNonEmptyText(s.StaleDaemonError, "旧版后台已停止，但新版服务尚未启动，请点击重试启动。")
			case !s.AutoRuntimeAttempted || mode == ownerInspectRetry:
				a.beginFirstRuntime(0)
			}
			if mode != ownerInspectStatusOnly && resumeStartup && !s.Busy && (!s.AutoRuntimeAttempted || s.RuntimeStarted || s.staleRuntimeOwner()) {
				a.Start()
			}
		})
	}()
}

func (a *Controller) canRetryDailyRuntimeStartup() bool {
	s := &a.environment
	return !a.initialSetup && a.config.FirstInstall != nil && !s.RuntimeStarted && !s.staleRuntimeOwner() && (s.AutoRuntimeAttempted || s.RuntimeStartError != "")
}

func (a *Controller) retryDailyRuntimeStartup() {
	s := &a.environment
	if !a.canRetryDailyRuntimeStartup() || s.Busy || s.Loading || s.ownerInspecting || s.RestartingStaleDaemon || !a.canDispatch() {
		return
	}
	if s.RuntimeState == "error" || s.OwnerStatus != nil && s.OwnerStatus.OwnerLocked {
		a.refreshEnvironment()
		return
	}
	s.RuntimeStartError = ""
	a.inspectOwnerRuntimeStatus(ownerInspectRetry)
}

func (s *EnvironmentSetupState) dailyRuntimeRecoveryAction() string {
	if s.RuntimeState == "error" || s.OwnerStatus != nil && s.OwnerStatus.OwnerLocked {
		return "重新检测"
	}
	if !s.OwnerStatusChecked && !s.AutoRuntimeAttempted {
		return "重新检查"
	}
	return "重试启动"
}

func (a *Controller) advanceFirstRuntimeStartup() {
	s := &a.environment
	if !a.initialSetup || !s.Loaded || s.Loading || s.selectedAgentsSaving || s.Busy ||
		a.integrations.Busy || s.RuntimeStarted || s.FastLaneChecked ||
		(a.config.FirstInstall != nil && (!s.OwnerStatusChecked || s.OwnerStatus == nil)) {
		return
	}
	switch {
	case s.staleRuntimeOwner():
		a.setInitialStep(2)
	case s.RuntimeState == "ready":
		s.FastLaneChecked = true
		a.beginFirstRuntime(2)
	case a.onboardingPage() == onboardingConnect || a.onboardingPage() == onboardingProcess:
		a.onboarding.page = onboardingEnv
	}
}

func (a *Controller) beginFirstRuntime(step int) {
	s := &a.environment
	if s.Busy || s.Loading || s.selectedAgentsSaving || s.RestartingStaleDaemon || a.integrations.Busy || !a.canDispatch() ||
		(a.config.FirstInstall != nil && (!s.OwnerStatusChecked || s.OwnerStatus == nil || s.staleRuntimeOwner())) {
		return
	}
	if step == 0 {
		s.AutoRuntimeAttempted, s.RuntimeStartError = true, ""
	}
	s.Busy, s.Error, s.Message, s.RuntimeStage, s.RuntimeStarted = true, "", "", "启动记忆服务", false
	config, selection, wizard, prepareAndStart := a.config, *s, a.initialSetup, a.prepareAndStartFirstRuntime
	baseCtx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	if wizard {
		s.Cancel, s.OnboardingRuntimeFailed = cancel, false
	}
	go func() {
		defer cancel()
		if wizard {
			lines := makeOnboardingLogLines("[service] 初始化原生记忆引擎并启动本机记忆服务", false)
			a.dispatch(func() { s.appendOnboardingLog(lines) })
		}
		ctx, releaseStartup := bootstrap.TrackStartupContext(baseCtx)
		defer releaseStartup()
		configuration, err := config.ConfigFile, error(nil)
		if configuration == "" {
			configuration, err = bootstrap.DefaultRuntimeConfig()
		}
		var options bootstrap.EnvironmentOptions
		var prepared bootstrap.FirstRuntime
		if err == nil {
			if prepareAndStart != nil {
				prepared, err = prepareAndStart(ctx, config, selection)
			} else if options, err = loadEnvironmentOptions(config, selection); err == nil {
				var executable string
				if executable, err = os.Executable(); err == nil {
					if err = bootstrap.StartLocalRuntime(ctx, configuration, executable, a.host.RuntimeAssets, options); err == nil {
						prepared, err = bootstrap.OpenLocalRuntime(configuration, executable)
					}
				}
			}
		}
		startFailed := err != nil && !errors.Is(err, context.Canceled)
		loaded, loadError := LoadConfig(configuration)
		if err == nil {
			err = loadError
		}
		complete := false
		if err == nil {
			complete, err = bootstrap.FirstInitializationComplete(configuration)
		}
		if err == nil && !complete && step >= 1 {
			err = bootstrap.SaveFirstWizardState(configuration, step, wizardStageForStep(step))
		}
		var lines []onboardingLogLine
		if wizard {
			switch {
			case errors.Is(err, context.Canceled):
				lines = makeOnboardingLogLines("[service] "+runtimeStartupStopped, false)
			case err != nil:
				lines = makeOnboardingLogLines("[service] "+err.Error(), startFailed)
			default:
				lines = makeOnboardingLogLines("[service] 本地记忆服务已通过健康检查", false)
			}
		}
		a.dispatch(func() {
			s.Busy, s.RuntimeStage, s.FastLaneChecked = false, "", false
			defer a.refreshPendingEnvironment()
			if wizard {
				s.Cancel, s.OnboardingRuntimeFailed = nil, startFailed
				s.appendOnboardingLog(lines)
			}
			if loadError == nil && loaded.FirstInstall != nil {
				a.loadRuntimeConfig(loaded)
			}
			if err == nil {
				a.applyEnvironmentOptions(options)
			}
			if len(prepared.Plan.Items) > 0 {
				s.Plan, s.Loaded = prepared.Plan, true
			}
			s.RuntimePreparation = prepared
			if err != nil {
				if wizard && errors.Is(err, context.Canceled) {
					s.Message = runtimeStartupStopped
					return
				}
				if step == 0 {
					s.RuntimeStartError = bootstrap.RedactInstallerText(err.Error())
					a.Start()
				} else {
					s.Error = bootstrap.RedactInstallerText(err.Error())
				}
				return
			}
			s.RuntimeStarted, s.RuntimeState, s.RuntimeStartError = true, "ready", ""
			if step == 0 && !complete && a.isSetupOnlyRuntime() {
				a.initialSetup, a.setupDeferredMode = false, true
				a.Start()
				return
			}
			if complete {
				a.initialSetup, a.setupDeferredMode = false, false
				a.navigateOverview()
				a.Start()
				return
			}
			s.InitialStep, a.onboarding.page = step, onboardingAgents+onboardingPage(step-1)
			a.showOnboardingToast("本地记忆服务已就绪")
			a.refreshWizardIntegrations()
		})
	}()
}

func (a *Controller) restartStaleRuntimeOwner() {
	s := &a.environment
	if !s.OwnerStatusChecked || !s.staleRuntimeOwner() || s.OwnerStatus.OwnerFingerprint == "" ||
		s.RestartingStaleDaemon || s.ownerInspecting || s.Busy || s.selectedAgentsSaving || a.integrations.Busy || !a.canDispatch() {
		return
	}
	s.RestartingStaleDaemon, s.StaleDaemonError = true, ""
	config, selection, wizard := a.config, *s, a.initialSetup
	prepared, fingerprint := s.RuntimePreparation, s.OwnerStatus.OwnerFingerprint
	restart, inspect := a.restartStaleRuntimeOwnerHook, a.ownerRuntimeInspector()
	if restart == nil {
		restart = func(ctx context.Context, prepared bootstrap.FirstRuntime, fingerprint string) error {
			_, err := bootstrap.RestartStaleRuntimeOwner(ctx, prepared, fingerprint, a.host.RuntimeAssets)
			return err
		}
	}
	go func() {
		if wizard {
			lines := makeOnboardingLogLines("[service] 校验组件并切换至新版后台服务", false)
			a.dispatch(func() { s.appendOnboardingLog(lines) })
		}
		baseCtx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		ctx, releaseStartup := bootstrap.TrackStartupContext(baseCtx)
		defer releaseStartup()
		root, err := os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), error(nil)
		if prepared.ConfigPath == "" {
			var options bootstrap.EnvironmentOptions
			var executable string
			if options, err = loadEnvironmentOptions(config, selection); err == nil {
				if executable, err = os.Executable(); err == nil {
					prepared, err = bootstrap.PrepareLocalRuntimeForUpgrade(ctx, config.ConfigFile, executable, a.host.RuntimeAssets, options)
					if errors.Is(err, os.ErrNotExist) {
						err = errors.New("找不到既有运行配置，无法切换旧版本地服务")
					}
				}
			}
		}
		if err == nil {
			err = restart(ctx, prepared, fingerprint)
		}
		var loaded Config
		var status bootstrap.OwnerRuntimeStatus
		if err == nil {
			loaded, err = LoadConfig(prepared.ConfigPath)
		}
		if err == nil {
			if status, err = inspect(ctx, prepared.ConfigPath, root); err == nil && status.StaleVersionDetected {
				err = errors.New("后台仍在运行旧版，请核对服务状态")
			}
		}
		var lines []onboardingLogLine
		if wizard {
			if err != nil {
				lines = makeOnboardingLogLines("[service] "+err.Error(), true)
			} else {
				lines = makeOnboardingLogLines("[service] 新版后台服务已启动", false)
			}
		}
		a.dispatch(func() {
			s.RestartingStaleDaemon = false
			s.appendOnboardingLog(lines)
			if err != nil {
				s.StaleDaemonError, s.OwnerStatusChecked, s.RuntimeStarted = bootstrap.RedactInstallerText(err.Error()), false, false
				a.inspectOwnerRuntimeStatusOnlyAsync()
				return
			}
			s.OwnerStatus, s.OwnerStatusChecked, s.RuntimeStarted = &status, true, true
			s.RuntimeStartError, s.StaleDaemonError, s.RuntimePreparation = "", "", prepared
			a.loadRuntimeConfig(loaded)
			if a.host.ReloadGraphAssets != nil {
				a.host.ReloadGraphAssets(loaded.GraphAssets)
			}
			if a.initialSetup {
				a.setInitialStep(2)
			} else {
				a.RefreshIntegrations()
				a.health()
			}
		})
	}()
}

func (a *Controller) settingsFirstActivationBlocker() string {
	s := &a.integrations
	if !s.generationReady() {
		return "请先读取记忆提炼配置。"
	}
	if !s.Editor && s.Generation.Next == nil {
		return "请先选择并保存记忆提炼配置。"
	}
	return a.firstGenerationEnableBlocker()
}

func (a *Controller) activateFirstRuntimeFromSettings() {
	if !a.canActivateFirstRuntimeFromSettings() || a.settingsFirstActivationBlocker() != "" {
		return
	}
	s, g := &a.environment, a.integrations.Generation
	row, ok := g.row(g.Next)
	if !ok || !a.canDispatch() {
		return
	}
	prepared, config := s.RuntimePreparation, a.config
	activate, checkComplete := a.activateFirstRuntime, a.firstInitComplete
	if activate == nil {
		activate = bootstrap.ActivateFirstRuntime
	}
	if checkComplete == nil {
		checkComplete = bootstrap.FirstInitializationComplete
	}
	reference := bootstrap.FirstGenerationReference{ID: g.Next.ID, Revision: g.Next.Revision}
	s.Busy, s.Error, s.RuntimeStage = true, "", "启用记忆提炼"
	a.integrations.Busy, a.integrations.Loading = true, false
	a.integrations.Request++
	go func() {
		baseCtx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		ctx, releaseStartup := bootstrap.TrackStartupContext(baseCtx)
		defer releaseStartup()
		var err error
		if prepared.ConfigPath == "" {
			if exe, e := os.Executable(); e != nil {
				err = e
			} else {
				prepared, err = bootstrap.OpenLocalRuntime(config.ConfigFile, exe)
			}
		}
		if err == nil {
			err = activate(ctx, prepared, reference, row.Digest, g.Revision)
		}
		var loaded Config
		if err == nil {
			loaded, err = LoadConfig(prepared.ConfigPath)
		}
		complete := false
		if err == nil {
			complete, err = checkComplete(prepared.ConfigPath)
		}
		var clearErr error
		if err == nil && complete {
			clearErr = bootstrap.ClearFirstSetupDeferred(prepared.ConfigPath)
		}
		a.dispatch(func() {
			s.Busy, s.RuntimeStage, a.integrations.Busy = false, "", false
			if err != nil {
				s.Error = bootstrap.RedactInstallerText(err.Error())
				return
			}
			if !complete {
				s.Error = "初始化回执尚未确认，已保留原配置与进度。"
				return
			}
			a.acceptFirstRuntimeActivation(loaded, prepared, clearErr, true)
		})
	}()
}

func (a *Controller) acceptFirstRuntimeActivation(loaded Config, prepared bootstrap.FirstRuntime, clearErr error, fromSettings bool) {
	s := &a.environment
	if clearErr != nil {
		s.Error = "无法清除延后配置回执：" + bootstrap.RedactInstallerText(clearErr.Error())
		if fromSettings {
			a.integrations.Message = s.Error
		}
	}
	a.loadRuntimeConfig(loaded)
	a.monitor.CompletionStatus, a.monitor.Polling = "尚未检查", false
	a.monitor.Request++
	s.RuntimePreparation, s.RuntimeStarted, a.setupDeferredMode = prepared, true, false
	if fromSettings {
		a.initialSetup = false
		a.Start()
	}
}

// --- Onboarding log & motion primitives ---

func makeOnboardingLogLines(message string, failed bool) []onboardingLogLine {
	ts := time.Now().Format("15:04:05")
	lines := strings.Split(strings.ToValidUTF8(bootstrap.RedactInstallerText(message), ""), "\n")
	lines = lines[max(0, len(lines)-onboardingLogMaxLines):]
	out := make([]onboardingLogLine, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if len(line) > onboardingLogMaxBytes {
			end := onboardingLogMaxBytes
			for !utf8.RuneStart(line[end]) {
				end--
			}
			line = line[:end] + "…"
		}
		out = append(out, onboardingLogLine{ts + "  " + line, failed})
	}
	return out
}

func (s *EnvironmentSetupState) appendOnboardingLog(lines []onboardingLogLine) {
	if len(lines) == 0 {
		return
	}
	if excess := len(s.OnboardingLog) + len(lines) - onboardingLogMaxLines; excess > 0 {
		copy(s.OnboardingLog, s.OnboardingLog[excess:])
		s.OnboardingLog = s.OnboardingLog[:len(s.OnboardingLog)-excess]
	}
	s.OnboardingLog = append(s.OnboardingLog, lines...)
	for _, line := range lines {
		if line.failed {
			s.OnboardingLogOpen = true
			break
		}
	}
	s.onboardingLogScroll.Y = math.MaxFloat32
}

func (s *EnvironmentSetupState) onboardingLogText() string {
	lines := make([]string, len(s.OnboardingLog))
	for i, line := range s.OnboardingLog {
		lines[i] = line.text
	}
	return strings.Join(lines, "\n")
}

// --- Onboarding shell, bar, footer, env, completion & deferred banners ---

func setupHeading(tok *kitui.Tokens, c *ui.Context, text string) {
	ui.Text(c, text).Font(kitui.FontUI).FontSize(fsTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
}

func setupDescription(tok *kitui.Tokens, c *ui.Context, text string) {
	ui.Text(c, text).Font(kitui.FontUI).FontSize(fsBody).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6)
}

func onboardingHeading(tok *kitui.Tokens, c *ui.Context, title, description string) {
	ui.Column(c).FillWidth().Gap(sp1).Children(func() {
		setupHeading(tok, c, title)
		setupDescription(tok, c, description)
	})
}

func onboardingPrimary(tok *kitui.Tokens, c *ui.Context, label string, disabled bool, run func()) ui.Element {
	caption := label
	if !disabled {
		caption += "  ↵"
	}
	return kitui.PrimaryButton(c, tok, caption, run).Label(label).Height(32).Padding(0, 16).Disabled(disabled)
}

func environmentDotState(status bootstrap.Status) string {
	switch status {
	case bootstrap.Available, bootstrap.Ready:
		return "ok"
	case bootstrap.Installing:
		return "run"
	case bootstrap.Failed:
		return "fail"
	case bootstrap.Missing, bootstrap.Incompatible, "unconfirmed":
		return "warn"
	default:
		return ""
	}
}

func environmentStatusColor(tok *kitui.Tokens, status bootstrap.Status) ui.Color {
	switch status {
	case bootstrap.Available, bootstrap.Ready:
		return tok.OK
	case bootstrap.Installing:
		return tok.Accent
	case bootstrap.Failed:
		return tok.Danger
	case bootstrap.Missing, bootstrap.Incompatible, "unconfirmed":
		return tok.Warning
	default:
		return tok.Text3
	}
}

func (a *Controller) setupStageBanner(c *ui.Context, title, subtitle string, stopFn func()) {
	tok := a.tokens()
	ui.Row(c.Key("setup-stage-banner")).FillWidth().Padding(sp4).Gap(sp4).Radius(radius).Background(tok.Fill1).AlignItems(ui.Center).Children(func() {
		kitui.StageBlocks(c, tok)
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			ui.Text(c, title).Font(kitui.FontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1).LineHeight(1.4)
			if subtitle != "" {
				ui.Text(c, subtitle).Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
			}
		})
		if stopFn != nil {
			kitui.SmallButton(c, tok, "停止", nil, stopFn)
		}
	})
}

func (a *Controller) initialSetupShell(c *ui.Context) {
	tok := a.tokens()
	s, o := &a.environment, &a.onboarding
	page := a.onboardingPage()
	centered := page == onboardingEnv || page == onboardingDone
	if o.run == 0 || o.lastPage != page {
		o.run++
		o.lastPage = page
	}
	if s.RuntimeStarted && !a.windowIsHidden() && !a.windowIsInactive() && a.integrations.hasPendingAgentReceipts() {
		c.After(2 * time.Second)
		a.refreshAgentReceiptsIfDue(time.Now())
	}
	if page == onboardingProcess {
		a.prepareOnboardingProcessDraft()
	}
	ui.Column(c.Key("first-use-shell")).Fill().Background(tok.Bg).Children(func() {
		a.onboardingBar(c, page)
		if centered {
			label, disabled, run := a.onboardingPrimaryAction(page)
			disabled = disabled || a.onboardingBusy()
			ui.Scroll(c.Key("first-use-centered")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				_, height := c.Size()
				ui.Column(c).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Padding(sp8, sp6).MinHeight(max(0, height-52)).Children(func() {
					body := ui.Column(c.Key(o.run)).Width(onboardingWidth).Gap(sp5)
					body.Children(func() {
						if page == onboardingEnv {
							a.staleDaemonBanner(c)
							a.onboardingEnvironment(c)
						} else {
							a.onboardingDoneContent(c, label, disabled, run)
						}
					})
					a.onboardingPageEnter(c, body, o.run)
				})
			})
		} else {
			ui.Scroll(c.Key(fmt.Sprintf("first-use-body-%d", page))).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(40, 0, sp8, 0).Children(func() {
					pane := ui.Column(c.Key(o.run)).Width(onboardingWidth).Gap(sp5)
					pane.Children(func() {
						a.staleDaemonBanner(c)
						switch page {
						case onboardingAgents:
							a.initialSelectAgentStep(c)
						case onboardingConnect:
							if s.RuntimeStarted && !s.staleRuntimeOwner() {
								a.onboardingConnect(c)
							} else if !s.staleRuntimeOwner() {
								a.onboardingConnectionRuntime(c)
							}
						case onboardingProcess:
							a.onboardingProcess(c)
						}
					})
					a.onboardingPageEnter(c, pane, o.run)
				})
			})
			label, disabled, run := a.onboardingPrimaryAction(page)
			a.onboardingFooter(c, page, label, disabled || a.onboardingBusy(), run)
		}
		if o.toast != "" && time.Now().Before(o.toastUntil) {
			c.After(time.Second)
			ui.Row(c).Absolute().Bottom(76).Left(0).Right(0).Justify(ui.Center).PassThrough().Children(func() {
				ui.Text(c, o.toast).FontSize(fsFootnote).TextColor(tok.Text1).Padding(sp2, sp4).Background(tok.BgElevated).Border(1, tok.Border).Radius(radiusMenu)
			})
		}
	})
	a.initialEnvironmentDetails(c)
	a.onboardingSupportDialog(c)
}

func (a *Controller) onboardingShortcuts(c *ui.Context) {
	page := a.onboardingPage()
	if a.environment.Details || a.onboarding.support || a.onboardingBusy() || (page == onboardingProcess && a.onboardingGeneration.inputFocused) {
		return
	}
	if _, disabled, run := a.onboardingPrimaryAction(page); !disabled && run != nil {
		c.OnShortcut(0, ui.KeyEnter, run)
	}
}

func (a *Controller) onboardingPrimaryAction(page onboardingPage) (string, bool, func()) {
	s := &a.environment
	switch page {
	case onboardingAgents:
		selected := slices.DeleteFunc(slices.Clone(s.SelectedAgents), func(kind string) bool {
			return !slices.ContainsFunc(s.Hosts, func(h bootstrap.DetectedHost) bool { return h.Kind == kind && h.BetaPrimary && h.Detected })
		})
		label := "查看接入配置"
		if s.HostsLoaded && len(selected) == 0 {
			label = "返回首页"
		}
		return label, !s.HostsLoaded || !s.RuntimeStarted, func() {
			s.SelectedAgents = selected
			a.saveSelectedAgentsAsync()
			if len(selected) == 0 {
				a.navigateOnboarding(onboardingEnv)
			} else {
				a.navigateOnboarding(onboardingConnect)
			}
		}
	case onboardingConnect:
		if !s.RuntimeStarted || s.staleRuntimeOwner() {
			return "继续", true, nil
		}
		return a.onboardingConnectAction()
	case onboardingProcess:
		return a.onboardingProcessAction()
	case onboardingDone:
		return "进入 Memlane", false, a.finishOnboarding
	}
	return "", true, nil
}

func (a *Controller) onboardingConnectionRuntime(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	onboardingHeading(tok, c, "接入 Agent", "准备好本地记忆服务后，即可确认接入所选 Agent。")
	if s.Error != "" {
		kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
	}
	if s.Busy && s.RuntimeStage != "" {
		a.setupStageBanner(c, s.RuntimeStage+"…", "等待本地服务就绪", s.Cancel)
		return
	}
	if a.config.FirstInstall != nil && (!s.OwnerStatusChecked || s.OwnerStatus == nil) {
		kitui.SmallButton(c, tok, "重新检查", kitui.IconRefresh, a.inspectOwnerRuntimeStatusOnlyAsync).Disabled(s.ownerInspecting)
		return
	}
	kitui.SmallButton(c, tok, "重试启动", kitui.IconRefresh, func() { a.beginFirstRuntime(3) }).Disabled(s.Loading || s.selectedAgentsSaving)
}

func (a *Controller) onboardingBar(c *ui.Context, page onboardingPage) {
	tok, s := a.tokens(), &a.environment
	bar := ui.Row(c.Key("first-use-topbar")).FillWidth().Height(52).Shrink(0).Padding(0, sp4).AlignItems(ui.Center)
	if page != onboardingEnv && page != onboardingDone {
		bar.BorderWidth(0, 0, 1, 0).BorderColor(tok.Border)
	}
	bar.Children(func() {
		ui.Row(c).Width(240).Height(52).Padding(0, 0, 0, 72).Gap(sp2).DragWindow().AlignItems(ui.Center).Children(func() {
			ui.Image(c, a.host.BrandMark).Size(20, 20).Fit(ui.Contain)
			kitui.Text(c, tok, "Memlane", kitui.RoleBody).FontWeight(600)
		})
		ui.Row(c).Grow(1).Height(52).DragWindow()
		ui.Row(c).Width(240).Height(52).Justify(ui.End).AlignItems(ui.Center).DragWindow().Children(func() {
			if page != onboardingDone {
				kitui.GhostButton(c, tok, "遇到问题", kitui.IconInfo, nil).PopoverMenuButton(func(m *ui.Menu) {
					if m.Item("查看环境详情").Chosen() {
						s.Details = true
					}
					if m.Item("复制诊断，交给 Agent 排查").Chosen() {
						a.copyOnboardingDiagnostic(c)
					}
					if m.Item("导出诊断包…").Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil).Chosen() {
						a.exportEnvironmentDiagnostic()
					}
				})
			}
		})
	})
}

func (a *Controller) onboardingFooter(c *ui.Context, page onboardingPage, label string, disabled bool, run func()) {
	tok := a.tokens()
	ui.Row(c.Key("first-use-footer")).FillWidth().Height(64).Shrink(0).Padding(0, sp6).Gap(sp2).
		AlignItems(ui.Center).Background(tok.Bg).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		hint := ""
		switch page {
		case onboardingConnect:
			hint = a.onboardingConnectHint()
			if a.canDeferOnboardingConnections() || a.onboardingConnection.BatchRunning {
				kitui.GhostButton(c, tok, "稍后接入", nil, a.deferOnboardingConnections).Disabled(a.onboardingBusy())
			}
		case onboardingProcess:
			hint = "验证会向所选模型发送测试请求。"
			kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, a.deferFirstGenerationSetup).Disabled(!a.canDeferFirstGenerationSetup())
		}
		if page == onboardingProcess {
			ui.Column(c).Grow(1).MinWidth(0).AlignItems(ui.End).Gap(sp1).Children(func() {
				if account := a.onboardingGenerationAccountHint(); account != "" {
					ui.Text(c, account).FontSize(fsFootnote).TextColor(tok.Text2).SingleLine()
				}
				ui.Text(c, hint).FontSize(fsFootnote).TextColor(tok.Text2).SingleLine()
			})
		} else {
			ui.Text(c, hint).FontSize(fsFootnote).TextColor(tok.Text3).Grow(1).MinWidth(0).SingleLine().TextAlign(ui.Center)
		}
		backPage, backLabel := onboardingEnv, "返回首页"
		if page == onboardingConnect {
			backPage, backLabel = onboardingAgents, "返回选择 Agent"
		}
		kitui.OutlineButton(c, tok, backLabel, nil, func() { a.navigateOnboarding(backPage) }).Height(32).Padding(0, 16).Disabled(a.onboardingBusy())
		if page == onboardingProcess {
			if edit := a.onboardingProcessEditAction(); edit != nil {
				kitui.OutlineButton(c, tok, "修改配置", nil, edit).Height(32).Padding(0, 16)
			}
		}
		onboardingPrimary(tok, c, label, disabled, run)
	})
}

func (s *EnvironmentSetupState) localRuntimeState() string {
	switch {
	case s.Busy && s.RuntimeStage != "":
		return "starting"
	case s.OnboardingRuntimeFailed:
		return "error"
	case s.RuntimeStarted:
		return "ready"
	case s.RuntimeState != "":
		return s.RuntimeState
	case s.Loaded && len(s.Plan.Items) > 0 && !s.Plan.Complete():
		return "needs_install"
	case s.Loaded && s.Plan.Complete():
		return "stopped"
	default:
		return ""
	}
}

func (a *Controller) copyOnboardingDiagnostic(c *ui.Context) {
	_, prompt := a.environmentDiagnostic()
	if a.environment.localRuntimeState() == "error" {
		if recovery := a.runtimeRecoveryPrompt(); recovery != "" {
			prompt += "\n\n" + recovery
		}
	}
	c.WriteClipboard(prompt)
	a.showOnboardingToast("已复制诊断，请在 Agent 的新会话中粘贴")
}

func (a *Controller) onboardingEnvironment(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	state := s.localRuntimeState()
	title, detail := "正在检查本机环境", ""
	switch state {
	case "needs_install":
		title, detail = "准备本地记忆服务", "原生记忆引擎随应用内置，无需安装 Python 或 uv。处理后回到这里，Memlane 会自动检查结果。"
	case "stopped":
		title, detail = "Memlane 服务已停止", "原生记忆引擎已内置就绪。启动服务后，可以连接 Agent 或配置记忆提炼。"
	case "starting":
		title, detail = "正在启动 Memlane 服务", "正在等待记忆引擎与接入网关就绪"
		if !a.windowIsHidden() && !a.windowIsInactive() {
			if !s.Busy && !c.Now().Before(s.nextRuntimeCheck) {
				s.nextRuntimeCheck = c.Now().Add(2 * time.Second)
				a.refreshEnvironment()
			}
			c.After(2 * time.Second)
		}
	case "ready":
		title, detail = "本地记忆服务已就绪", "可以先连接 Agent，也可以先选择提炼模型。"
	case "error":
		title, detail = "Memlane 服务需要处理", "查看诊断，处理报告的问题后重新检测。"
		if s.recoverableLockedRuntime() {
			detail = "后台仍在运行。可复制恢复步骤，先检查并停止原进程，再启动服务。"
		}
	}
	ui.Column(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
		setupHeading(tok, c, title)
		if detail != "" {
			setupDescription(tok, c, detail)
		}
	})
	switch state {
	case "needs_install":
		a.installOptions(c)
	case "ready":
		a.onboardingReadyActions(c)
	case "stopped":
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
			kitui.PrimaryButton(c, tok, "启动服务", a.continueEnvironment).Disabled(s.Loading || s.RestartingStaleDaemon || s.staleRuntimeOwner())
		})
	case "error":
		kitui.Group(c, tok, "", "", nil, func() {
			kitui.Row(c, tok, kitui.RowOptions{Key: "runtime-issue", Title: "查看诊断", Clickable: true,
				DescExtra: func() { kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Text2) },
				OnClick:   func() { s.Details = true },
				Leading:   func() { kitui.StatusDot(c, tok, "warn") }})
		})
	case "starting", "":
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() { kitui.Spinner(c, tok) })
	}
	if s.Message != "" && s.Message != "已复制" {
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() { kitui.Text(c, tok, s.Message, kitui.RoleMeta) })
	}
	if state == "needs_install" || state == "error" {
		ui.Row(c).FillWidth().Gap(sp2).Justify(ui.Center).Children(func() {
			kitui.GhostButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshEnvironment).Disabled(s.Loading)
			if state == "error" && s.recoverableLockedRuntime() {
				a.copyRuntimeRecoveryAction(c)
			} else {
				kitui.GhostButton(c, tok, "查看环境详情", nil, func() { s.Details = true }).Disabled(s.Loading || s.Busy)
			}
		})
	}
}

func (a *Controller) onboardingReadyActions(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	var connected, awaiting int
	for _, row := range a.integrations.Connections.Connections {
		switch label, _ := a.onboardingConnectionStatus(row); label {
		case "已生效":
			connected++
		case "待新会话":
			awaiting++
		}
	}
	var states []string
	if connected > 0 {
		states = append(states, fmt.Sprintf("%d 个已连接", connected))
	}
	if awaiting > 0 {
		states = append(states, fmt.Sprintf("%d 个待新会话", awaiting))
	}
	kitui.Group(c, tok, "", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{Key: "ready-agents", Value: strings.Join(states, " · "), Title: "连接 Agent",
			DescExtra: func() {
				kitui.Text(c, tok, "选择要记录哪些 Agent 的对话。", kitui.RoleMeta).TextColor(tok.Text2)
			},
			Clickable: true, Disabled: !s.RuntimeStarted, Leading: func() { ui.Icon(c, onboardingChatIcon).FontSize(fsHeading).TextColor(tok.Text2) },
			OnClick: func() { a.navigateOnboarding(onboardingAgents); a.refreshLocalHosts() }})
		kitui.Row(c, tok, kitui.RowOptions{Key: "ready-generation", Title: "配置记忆提炼",
			DescExtra: func() {
				kitui.Text(c, tok, "选择用于提炼记忆的模型。", kitui.RoleMeta).TextColor(tok.Text2)
			},
			Clickable: true, Disabled: !s.RuntimeStarted, Leading: func() { ui.Icon(c, onboardingSparkIcon).FontSize(fsHeading).TextColor(tok.Text2) },
			OnClick: func() { a.setInitialStep(3); a.showOnboardingProcess() }})
	})
	ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
		kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, a.deferFirstGenerationSetup).Disabled(!a.canDeferFirstGenerationSetup())
	})
}

func (a *Controller) onboardingDoneContent(c *ui.Context, primary string, disabled bool, run func()) {
	tok := a.tokens()
	if a.onboarding.doneAt.IsZero() {
		a.onboarding.doneAt = c.Now()
	}
	onboardingCompletionMark(tok, c, a.onboarding.doneAt)
	ui.Column(c).AlignItems(ui.Center).Gap(8).Children(func() {
		setupHeading(tok, c, "记忆提炼已启用")
		setupDescription(tok, c, "本地记忆服务正在运行。关闭窗口后它会在菜单栏继续工作。")
	})
	rows := a.onboardingConnectionRows()
	var verified, pending int
	for _, row := range rows {
		switch label, _ := a.onboardingConnectionStatus(row); label {
		case "已生效":
			verified++
		case "待新会话":
			pending++
		}
	}
	connectionSummary, connectionDot := "暂未接入", ""
	if len(rows) > 0 {
		connectionSummary = fmt.Sprintf("%d 个已生效 · %d 个待新会话", verified, pending)
		if left := len(rows) - verified - pending; left > 0 {
			connectionSummary += fmt.Sprintf(" · %d 个未接入", left)
		}
		if pending > 0 {
			connectionDot = "run"
		} else if verified > 0 {
			connectionDot = "ok"
		}
	}
	kitui.Group(c, tok, "", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{Title: "本地记忆服务", Desc: "记忆引擎与接入网关 · 仅本机访问",
			Leading: func() { kitui.StatusDot(c, tok, "ok") }, Value: "运行中", ValueColor: tok.OK})
		kitui.Row(c, tok, kitui.RowOptions{Title: "Agent 接入", Desc: connectionSummary, Leading: func() { kitui.StatusDot(c, tok, connectionDot) },
			Control: func() {
				ui.Row(c).Gap(4).Children(func() {
					for _, row := range rows {
						icon := ui.Image(c, agentOriginalIcon(row.Kind)).Size(18, 18).Fit(ui.Contain).Label(connectionName(row.Kind))
						if label, _ := a.onboardingConnectionStatus(row); label != "已生效" && label != "待新会话" {
							icon.Opacity(0.35)
						}
					}
				})
			}})
		kitui.Row(c, tok, kitui.RowOptions{Title: "记忆提炼", Desc: a.onboarding.method, Leading: func() { kitui.StatusDot(c, tok, "ok") }})
	})
	a.ViewFirstMemoryGuide(c)
	onboardingPrimary(tok, c, primary, disabled, run).Height(36).Padding(0, sp5).Margin(sp4, 0, 0, 0)
}

func (a *Controller) onboardingInstallLog(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	icon := kitui.IconChev
	if s.OnboardingLogOpen {
		icon = kitui.IconDown
	}
	kitui.GhostButton(c, tok, fmt.Sprintf("服务日志（%d 行）", len(s.OnboardingLog)), icon, func() {
		s.OnboardingLogOpen = !s.OnboardingLogOpen
		if s.OnboardingLogOpen {
			s.onboardingLogScroll.Y = math.MaxFloat32
		}
	}).AlignSelf(ui.Start)
	if !s.OnboardingLogOpen {
		return
	}
	ui.Scroll(c.Key("onboarding-install-log")).FillWidth().Height(min(180, float32(len(s.OnboardingLog))*17+16)).
		Radius(8).Background(tok.Fill1).TrackScroll(&s.onboardingLogScroll).Children(func() {
		ui.Column(c).FillWidth().Padding(sp2).Children(func() {
			for _, entry := range s.OnboardingLog {
				color := tok.Text2
				if entry.failed {
					color = tok.Danger
				}
				ui.Text(c, entry.text).Font("SF Mono").FontSize(fsCaption).LineHeight(1.65).TextColor(color)
			}
		})
	})
	ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
		kitui.SmallButton(c, tok, "复制日志", kitui.IconCopy, func() {
			c.WriteClipboard(s.onboardingLogText())
			a.showOnboardingToast("已复制服务日志")
		})
		ui.Text(c, "已脱敏，不含密钥或聊天内容").FontSize(fsCaption).TextColor(tok.Text3)
	})
}

func (a *Controller) initialEnvironmentDetails(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	if !s.Details {
		return
	}
	kitui.Dialog(c, tok, &s.Details, kitui.DialogOptions{
		Key: "first-use-environment-details", Title: "环境详情", Width: kitui.DialogLarge, ScrollBody: true,
		Hint: "路径与校验结果已脱敏，不含任何密钥或聊天内容", CancelText: "关闭", HideConfirm: true,
		ExtraFooter: func() {
			kitui.SmallButton(c, tok, "复制诊断材料", kitui.IconCopy, func() {
				report, _ := a.environmentDiagnostic()
				c.WriteClipboard(report)
				s.Message = "脱敏诊断材料已复制"
			})
			kitui.SmallButton(c, tok, "导出诊断包", nil, a.exportEnvironmentDiagnostic).Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil)
		},
		Body: func() {
			if s.Error != "" {
				ui.Text(c, s.Error).Font(kitui.FontUI).FontSize(fsFootnote).TextColor(tok.Danger).LineHeight(1.6)
			}
			if len(s.OnboardingLog) > 0 {
				a.onboardingInstallLog(c)
			}
			kitui.Group(c, tok, "已检测组件路径", "", nil, func() {
				for _, row := range s.Plan.Items {
					status, desc := row.Observation.Status, row.Observation.Path
					if reason := bootstrap.RedactInstallerText(row.Observation.Reason); reason != "" {
						if desc != "" {
							desc += " · " + reason
						} else {
							desc = reason
						}
					}
					kitui.Row(c, tok, kitui.RowOptions{
						Key: "details-" + row.Requirement.ID, Title: dependencyDisplayName(row.Requirement) + " · " + dependencyDisplayVersion(row),
						Desc: desc, DescMono: true,
						Leading:    func() { kitui.StatusDot(c, tok, environmentDotState(status)) },
						Value:      environmentLabel(status),
						ValueColor: environmentStatusColor(tok, status),
					})
				}
			})
		},
	})
}

func (a *Controller) dailyRuntimeStartupError(c *ui.Context) {
	tok := a.tokens()
	if !a.canRetryDailyRuntimeStartup() {
		return
	}
	s := &a.environment
	action, title, message := s.dailyRuntimeRecoveryAction(), "记忆服务启动失败", s.RuntimeStartError
	if action == "重新检查" {
		title = "无法核对后台服务状态"
	}
	if s.RuntimeState == "error" && s.Error != "" {
		message = s.Error
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "daily-runtime-startup-error", Title: title, Error: firstNonEmptyText(message, "后台服务尚未启动，请检测后查看状态。"),
		Control: func() {
			if s.recoverableLockedRuntime() {
				a.copyRuntimeRecoveryAction(c)
				return
			}
			kitui.SmallButton(c, tok, action, kitui.IconRefresh, a.retryDailyRuntimeStartup).Disabled(s.ownerInspecting || s.Busy || s.Loading)
		},
	})
}

func (a *Controller) staleDaemonBanner(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	if !s.staleRuntimeOwner() {
		return
	}
	ui.Column(c.Key("stale-daemon-banner")).FillWidth().Padding(sp4).Gap(sp2).
		Radius(radius).Background(tok.Warning.Alpha(0.08)).Border(1, tok.Warning.Alpha(0.25)).Children(func() {
		kitui.Text(c, tok, "检测到旧版后台仍在运行", kitui.RoleBody).FontWeight(600).TextColor(tok.Warning)
		kitui.Text(c, tok, "为兼容新版功能并保留现有记忆库，请一键切换至新版服务。", kitui.RoleMeta)
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallPrimaryButton(c, tok, "立即切换至新版服务", a.restartStaleRuntimeOwner).
				Disabled(!s.OwnerStatusChecked || s.RestartingStaleDaemon || s.ownerInspecting || s.Busy || s.selectedAgentsSaving || a.integrations.Busy || s.OwnerStatus.OwnerFingerprint == "")
			if !s.OwnerStatusChecked && !s.ownerInspecting && !s.RestartingStaleDaemon {
				kitui.SmallButton(c, tok, "重新检查", kitui.IconRefresh, a.inspectOwnerRuntimeStatusOnlyAsync)
			}
			kitui.SmallButton(c, tok, "复制救援指令交给 Agent", kitui.IconCopy, func() {
				c.WriteClipboard(agentTakeoverBeta2RescuePrompt())
				s.StaleRescueCopied = true
			})
		})
		if s.RestartingStaleDaemon {
			kitui.Text(c, tok, "正在切换后台服务…", kitui.RoleMeta)
		}
		if s.StaleRescueCopied {
			kitui.Text(c, tok, "已复制救援指令，请在 Agent 的新会话中粘贴执行", kitui.RoleMeta)
		}
		if s.StaleDaemonError != "" {
			kitui.Text(c, tok, s.StaleDaemonError, kitui.RoleMeta).TextColor(tok.Danger)
		}
	})
}

func (a *Controller) installOptions(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	open := s.installOption == installAgent
	kitui.Group(c, tok, "", "", nil, func() {
		kitui.Row(c.Key(installAgent), tok, kitui.RowOptions{
			Title: "让你的 Agent 帮忙检查与配置", Clickable: true, HideChevron: true,
			Leading: func() { ui.Icon(c, onboardingChatIcon).FontSize(fsHeading).TextColor(tok.Text2) },
			Control: func() {
				chevron := kitui.IconChev
				if open {
					chevron = installDisclosureOpen
				}
				ui.Icon(c, chevron).FontSize(fsReading).TextColor(tok.Text3)
			},
			OnClick: func() {
				if open {
					s.installOption = 0
				} else {
					s.installOption = installAgent
				}
			},
		})
		if open {
			ui.Column(c.Key("复制提示词")).FillWidth().Gap(sp2).Padding(sp3, sp4).Children(func() {
				kitui.Text(c, tok, "复制给能使用本机终端的 Agent，它会检查原生运行资源、启动服务并接入你选择的 Agent。", kitui.RoleMeta).TextColor(tok.Text2)
				ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
					kitui.SmallButton(c, tok, "复制提示词", kitui.IconCopy, func() {
						c.WriteClipboard(agentSetupPrompt)
						s.Message = "已复制"
						a.showOnboardingToast(s.Message)
					})
				})
				ui.Scroll(c).FillWidth().Height(224).Children(func() {
					ui.Text(c, agentSetupPrompt).FillWidth().Padding(sp2, sp3).Font(kitui.FontUI).FontSize(fsFootnote).TextColor(tok.Text1).LineHeight(1.55)
				})
			})
		}
	})
}

func toastPrimaryButtonTextColor(tok *kitui.Tokens) ui.Color {
	if tok.Dark {
		return tok.Bg
	}
	return tok.OnAccent
}

func (a *Controller) setupDeferredToast(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	title, desc := "尚未配置记忆提炼", "已先进入主界面，新会话暂不自动整理成记忆。完成 CLI 登录或配置模型 API 后即可开启。"
	if s.GenerationLoaded && s.GenerationError == "" && len(s.Generation.AgentBridges) == 0 && !a.hasDetectedProcessingCLI() {
		title = "尚未安装记忆提炼 CLI"
		desc = "已先进入主界面，对话采集可正常使用；如需自动整理成记忆，请安装本机 CLI 或配置模型 API。"
	}
	dismiss := func() { a.setupDeferredToastDismissed = true }
	ui.Column(c.Key("setup-deferred-toast")).Absolute().Right(sp5).Bottom(sp5).Width(360).
		Padding(sp3, sp4).Gap(sp2).Background(tok.BgElevated).Border(1, tok.Border).
		Radius(radiusMenu).Shadow(0, 12, 32, 0, tok.ShadowLift).Children(func() {
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.StatusDot(c, tok, "warn")
			kitui.Text(c, tok, title, kitui.RolePanelHeading).Grow(1).MinWidth(0)
			kitui.GhostButton(c, tok, "", kitui.IconClose, dismiss).Label("关闭记忆提炼提示").Size(24, 24)
		})
		kitui.Text(c, tok, desc, kitui.RoleBody).LineHeight(1.5)
		ui.Row(c).FillWidth().Gap(sp2).Justify(ui.End).Children(func() {
			kitui.SmallButton(c, tok, "知道了", nil, dismiss)
			kitui.SmallPrimaryButton(c, tok, "去配置", func() { dismiss(); a.openSettingsFromDeferredBanner() }).Label("去配置")
		})
	})
}

func (a *Controller) setupDeferredGenerationBanner(c *ui.Context, showAction bool) {
	tok := a.tokens()
	if a.initialSetup || !a.isSetupOnlyRuntime() {
		return
	}
	ui.Row(c.Key("setup-deferred-generation-banner")).FillWidth().Shrink(0).Padding(sp2, sp3).Gap(sp2).AlignItems(ui.Center).
		Background(tok.Fill1).Border(1, tok.Border).Radius(radius).Children(func() {
		kitui.Text(c, tok, "尚未配置记忆提炼模型，新会话暂不自动提炼", kitui.RoleMeta).Grow(1).MinWidth(0)
		if showAction {
			kitui.SmallButton(c, tok, "立即配置", nil, a.openSettingsFromDeferredBanner)
		}
	})
}

func (a *Controller) showSetupDeferredToast(inSettings bool) bool {
	return !a.setupDeferredToastDismissed && !a.initialSetup && a.isSetupOnlyRuntime() &&
		a.integrations.Generation.Active == nil && !(inSettings && a.access.SettingsSection == "记忆提炼")
}
