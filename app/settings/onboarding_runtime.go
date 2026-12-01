package settings

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (s *EnvironmentSetupState) staleRuntimeOwner() bool {
	return s.OwnerStatus != nil && s.OwnerStatus.StaleVersionDetected && !s.OwnerStatus.DeveloperCheckout
}

func (a *Controller) shouldInspectDailyRuntimeOwner() bool {
	s := &a.environment
	return !a.initialSetup && a.config.FirstInstall != nil &&
		(!s.RuntimeStarted || !s.OwnerStatusChecked || s.staleRuntimeOwner())
}

type ownerInspectMode uint8

const (
	ownerInspectAuto ownerInspectMode = iota
	ownerInspectRetry
	ownerInspectStatusOnly
)

func (a *Controller) InspectOwnerRuntimeStatusAsync() {
	a.inspectOwnerRuntimeStatus(ownerInspectAuto)
}

func (a *Controller) inspectOwnerRuntimeStatusOnlyAsync() {
	a.inspectOwnerRuntimeStatus(ownerInspectStatusOnly)
}

func (a *Controller) inspectOwnerRuntimeStatus(mode ownerInspectMode) {
	s := &a.environment
	if a.config.FirstInstall == nil || s.ownerInspecting || s.RestartingStaleDaemon || !a.canDispatch() {
		return
	}
	resumeStartup := !s.OwnerStatusChecked && !s.RuntimeStarted
	s.ownerInspecting = true
	path, root := a.config.ConfigFile, os.Getenv("MEMLANE_BOOTSTRAP_ROOT")
	inspect := a.ownerRuntimeInspector()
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
						s.OnboardingRuntimeFailed = false
						s.Error = "无法核对后台服务版本，请重新检查。"
					} else {
						a.continueEnvironment()
					}
					return
				}
				if mode == ownerInspectStatusOnly {
					s.FastLaneChecked = true
					if err != nil {
						s.OnboardingRuntimeFailed = false
						s.Error = "无法核对后台服务版本，请重新检查。"
					} else if !s.staleRuntimeOwner() && !s.RuntimeStarted {
						s.RuntimeState, s.Error = "error", s.StaleDaemonError
						if s.Error == "" {
							s.Error = "旧版后台已停止，请重新检测环境后启动服务。"
						}
					}
					return
				}
				if err != nil && s.OwnerStatus == nil {
					s.OnboardingRuntimeFailed = false
					s.Error = "无法核对后台服务版本，请重新检测。"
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
				s.RuntimeStartError = s.StaleDaemonError
				if s.RuntimeStartError == "" {
					s.RuntimeStartError = "旧版后台已停止，但新版服务尚未启动，请点击重试启动。"
				}
			case !s.AutoRuntimeAttempted || mode == ownerInspectRetry:
				a.beginFirstRuntime(0)
			}
			if mode != ownerInspectStatusOnly && resumeStartup && !s.Busy &&
				(!s.AutoRuntimeAttempted || s.RuntimeStarted || s.staleRuntimeOwner()) {
				a.Start()
			}
		})
	}()
}

func (a *Controller) canRetryDailyRuntimeStartup() bool {
	s := &a.environment
	return !a.initialSetup && a.config.FirstInstall != nil &&
		!s.RuntimeStarted && !s.staleRuntimeOwner() && (s.AutoRuntimeAttempted || s.RuntimeStartError != "")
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
	if message == "" {
		message = "后台服务尚未启动，请检测后查看状态。"
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "daily-runtime-startup-error", Title: title, Error: message,
		Control: func() {
			if s.recoverableLockedRuntime() {
				a.copyRuntimeRecoveryAction(c)
				return
			}
			kitui.SmallButton(c, tok, action, kitui.IconRefresh, a.retryDailyRuntimeStartup).Disabled(s.ownerInspecting || s.Busy || s.Loading)
		},
	})
}

func (a *Controller) ownerRuntimeInspector() func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error) {
	if a.inspectOwnerRuntimeStatusHook != nil {
		return a.inspectOwnerRuntimeStatusHook
	}
	return func(ctx context.Context, path, root string) (bootstrap.OwnerRuntimeStatus, error) {
		return bootstrap.InspectOwnerRuntimeStatus(ctx, path, root, a.host.RuntimeAssets)
	}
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
		root := os.Getenv("MEMLANE_BOOTSTRAP_ROOT")
		var err error
		if prepared.ConfigPath == "" {
			options, optionsErr := loadEnvironmentOptions(config, selection)
			err = optionsErr
			var executable string
			if err == nil {
				executable, err = os.Executable()
			}
			if err == nil {
				prepared, err = bootstrap.PrepareLocalRuntimeForUpgrade(ctx, config.ConfigFile, executable, a.host.RuntimeAssets, options)
				if errors.Is(err, os.ErrNotExist) {
					err = errors.New("找不到既有运行配置，无法切换旧版本地服务")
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
			status, err = inspect(ctx, prepared.ConfigPath, root)
			if err == nil && status.StaleVersionDetected {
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
				s.StaleDaemonError = bootstrap.RedactInstallerText(err.Error())
				s.OwnerStatusChecked = false
				s.RuntimeStarted = false
				a.inspectOwnerRuntimeStatusOnlyAsync()
				return
			}
			s.OwnerStatus, s.OwnerStatusChecked, s.RuntimeStarted = &status, true, true
			s.RuntimeStartError, s.StaleDaemonError = "", ""
			s.RuntimePreparation = prepared
			a.loadRuntimeConfig(loaded)
			a.reloadGraphAssetsAfterOwnerSwitch(loaded.GraphAssets)
			if a.initialSetup {
				a.setInitialStep(2)
			} else {
				a.RefreshIntegrations()
				a.health()
			}
		})
	}()
}

func (a *Controller) reloadGraphAssetsAfterOwnerSwitch(dir string) {
	if a.host.ReloadGraphAssets != nil {
		a.host.ReloadGraphAssets(dir)
	}
}

func (a *Controller) staleDaemonBanner(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	if !s.staleRuntimeOwner() {
		return
	}
	ui.Column(c.Key("stale-daemon-banner")).FillWidth().Padding(sp4).Gap(sp2).
		Radius(radius).Background(tok.Warning.Alpha(0.08)).Border(1, tok.Warning.Alpha(0.25)).Children(func() {
		kitui.Text(c, tok, "检测到旧版后台仍在运行", kitui.RoleBody).FontWeight(600).TextColor(tok.Warning)
		kitui.Text(c, tok, "为兼容新版功能并保留现有记忆库与已下载组件（零重新下载），请一键切换至新版服务。", kitui.RoleMeta)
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
