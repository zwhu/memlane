package settings

import (
	"context"
	"embed"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

//go:embed dependency_icons/*.svg
var dependencyIconFiles embed.FS

var dependencyBrandIcons = func() map[string]*ui.SVG {
	icons := map[string]*ui.SVG{}
	for id, file := range map[string]string{"native-engine": "runtime", "runtime": "runtime", "agent-plugin": "agent_plugin"} {
		b, err := dependencyIconFiles.ReadFile("dependency_icons/" + file + ".svg")
		if err != nil {
			panic(err)
		}
		icons[id] = ui.MustParseSVG(b)
	}
	return icons
}()

func dependencyMark(tok *kitui.Tokens, c *ui.Context, id string) {
	if mark := dependencyBrandIcons[id]; mark != nil {
		ui.Image(c, mark).Size(22, 22).Fit(ui.Contain)
		return
	}
	ui.Icon(c, kitui.IconCommon).FontSize(20).TextColor(tok.Text2)
}

func dependencyDisplayName(r bootstrap.Requirement) string {
	switch r.ID {
	case "native-engine":
		return firstNonEmptyText(r.Name, "原生记忆引擎")
	case "runtime":
		return "运行库"
	default:
		return r.Name
	}
}

func dependencyDisplayVersion(item bootstrap.Item) string {
	r, ver := item.Requirement, firstNonEmptyText(item.Observation.Version, item.Requirement.Version)
	switch r.ID {
	case "native-engine":
		if r.Purpose != "" && ver != "" {
			return ver + " · " + r.Purpose
		}
		return firstNonEmptyText(r.Purpose, ver)
	case "agent-plugin":
		if item.Observation.Version != "" {
			return item.Observation.Version
		}
		if parts := strings.SplitN(r.Version, " · ", 3); len(parts) >= 2 {
			return strings.Join(parts[:2], " · ")
		}
	}
	return ver
}

type EnvironmentSetupState struct {
	CopiedPath                                string
	Loaded, Loading, Busy, Details            bool
	Plan                                      bootstrap.Plan
	Error, Message                            string
	SelectionLoaded                           bool
	Generation                                uint64
	Cancel                                    context.CancelFunc
	InitialStep                               int
	Exporting, RuntimeStarted                 bool
	RuntimeStartError                         string
	AutoRuntimeAttempted                      bool
	RuntimeState                              string
	lockedRuntimeFailure                      bool
	nextRuntimeCheck                          time.Time
	refreshOnReturn                           bool
	startAfterExternalInstall                 bool
	installOption                             installOption
	RuntimeStage                              string
	OnboardingRuntimeFailed                   bool
	onboardingStartRequested                  bool
	OnboardingLogOpen                         bool
	OnboardingLog                             []onboardingLogLine
	onboardingLogScroll                       ui.ScrollState
	RuntimePreparation                        bootstrap.FirstRuntime
	Hosts                                     []bootstrap.DetectedHost
	HostsLoaded, HostsLoading                 bool
	HostDetectGen                             uint64
	SelectedAgents                            []string
	SelectedAgentsExplicit                    bool
	selectedAgentsSaving, selectedAgentsDirty bool
	pinnedPreviewRequested                    map[string]pinnedPreviewVersion
	OwnerStatus                               *bootstrap.OwnerRuntimeStatus
	OwnerStatusChecked, ownerInspecting       bool
	RestartingStaleDaemon                     bool
	StaleDaemonError                          string
	StaleRescueCopied, FastLaneChecked        bool
}

func loadEnvironmentOptions(config Config, _ EnvironmentSetupState) (bootstrap.EnvironmentOptions, error) {
	opts := bootstrap.EnvironmentOptions{Root: os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), ProtectedStore: config.OfficialData}
	if config.OfficialData == "" && config.ConfigFile != "" {
		if _, err := os.Lstat(config.ConfigFile); errors.Is(err, os.ErrNotExist) {
			if err := bootstrap.CheckProspectiveStoreLocation(opts.Root, config.ConfigFile); err != nil {
				return opts, err
			}
		}
	}
	if opts.Root != "" && config.OfficialData != "" {
		root, _ := filepath.Abs(opts.Root)
		store, _ := filepath.Abs(config.OfficialData)
		for p := root; ; p = filepath.Dir(p) {
			if p == store {
				return opts, errors.New("组件位置不能位于日常记忆库内")
			}
			if p == filepath.Dir(p) {
				break
			}
		}
	}
	return opts, nil
}

func (a *Controller) applyEnvironmentOptions(_ bootstrap.EnvironmentOptions) { a.environment.SelectionLoaded = true }
func (a *Controller) refreshEnvironment()                                    { a.detectEnvironment(false) }

func (a *Controller) refreshEnvironmentAfterFocus() {
	if a.environment.Loading || a.environment.Busy {
		a.environment.refreshOnReturn = true
		return
	}
	a.refreshEnvironment()
}

func (a *Controller) refreshPendingEnvironment() bool {
	if !a.environment.refreshOnReturn {
		return false
	}
	a.environment.refreshOnReturn = false
	a.refreshEnvironment()
	return a.environment.Loading
}

func (a *Controller) detectEnvironment(saveSelection bool) {
	s := &a.environment
	if s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Loading, s.Error = true, ""
	s.Generation++
	gen, config, selection := s.Generation, a.config, *s
	if saveSelection {
		selection.SelectionLoaded = true
	}
	startedWizard, checkComplete, inspectOwner, inspect := a.initialSetup && s.RuntimeStarted, a.firstInitComplete, a.ownerRuntimeInspector(), a.inspectLocalRuntime
	if checkComplete == nil {
		checkComplete = bootstrap.FirstInitializationComplete
	}
	if control, hasControl := a.client.controlClient(); inspect == nil && !a.initialSetup && config.FirstInstall == nil && hasControl {
		storeRoot := firstNonEmptyText(config.OfficialData, config.StoreRoot)
		inspect = func(ctx context.Context, _ string, _ bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
			client, err := newAppAPIClient(control)
			if err != nil {
				return bootstrap.LocalRuntimeStatus{}, err
			}
			health, err := client.Health(ctx)
			if err != nil {
				return bootstrap.LocalRuntimeStatus{}, err
			}
			switch {
			case health.OK && health.EngineOK:
				return bootstrap.LocalRuntimeStatus{State: "ready", Plan: bootstrap.NativeEnginePlan(storeRoot, bootstrap.Ready, "")}, nil
			case health.Status == "starting":
				return bootstrap.LocalRuntimeStatus{State: "starting", Plan: bootstrap.NativeEnginePlan(storeRoot, bootstrap.Available, "")}, nil
			default:
				const detail = "网关或记忆引擎健康检查未通过"
				return bootstrap.LocalRuntimeStatus{State: "error", Detail: detail, Plan: bootstrap.NativeEnginePlan(storeRoot, bootstrap.Failed, detail)}, nil
			}
		}
	}
	if inspect == nil {
		inspect = func(ctx context.Context, path string, opts bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
			exe, err := os.Executable()
			if err != nil {
				return bootstrap.LocalRuntimeStatus{}, err
			}
			return bootstrap.InspectLocalRuntime(ctx, path, exe, a.host.RuntimeAssets, opts)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		opts, err := loadEnvironmentOptions(config, selection)
		path := config.ConfigFile
		if err == nil && path == "" {
			path, err = bootstrap.DefaultRuntimeConfig()
		}
		if err == nil && saveSelection {
			err = bootstrap.SaveSelections(opts, path)
		}
		var status bootstrap.LocalRuntimeStatus
		if err == nil {
			status, err = inspect(ctx, path, opts)
		}
		var completed Config
		if err == nil && status.State == "ready" && startedWizard && config.FirstInstall != nil {
			if complete, e := checkComplete(path); e != nil {
				err = e
			} else if complete {
				completed, err = LoadConfig(path)
			}
		}
		if err != nil {
			status.State, status.Detail = "error", err.Error()
		}
		var issueOwner *bootstrap.OwnerRuntimeStatus
		checkIssueOwner := err == nil && status.State == "error" && len(status.Plan.Items) == 0 && config.FirstInstall != nil
		if checkIssueOwner {
			if owner, oErr := inspectOwner(ctx, path, opts.Root); oErr == nil {
				issueOwner = &owner
			}
		}
		a.dispatch(func() {
			if s.Generation != gen || config.ConfigFile != a.config.ConfigFile {
				s.Loading = false
				return
			}
			wasMissing := s.localRuntimeState() == "needs_install"
			s.Loading, s.Loaded, s.lockedRuntimeFailure = false, true, checkIssueOwner && issueOwner != nil
			if checkIssueOwner {
				s.OwnerStatus, s.OwnerStatusChecked = issueOwner, issueOwner != nil
			}
			s.Error, s.OnboardingRuntimeFailed = bootstrap.RedactInstallerText(status.Detail), false
			if err == nil {
				a.applyEnvironmentOptions(opts)
			}
			if len(status.Plan.Items) > 0 || status.State == "needs_install" || (status.State == "ready" && !s.Plan.Complete()) {
				s.Plan = status.Plan
			}
			s.RuntimeState = status.State
			s.startAfterExternalInstall = a.initialSetup && status.State == "stopped" && (wasMissing || s.startAfterExternalInstall)
			if completed.FirstInstall != nil && a.initialSetup && a.onboardingPage() != onboardingDone {
				a.loadRuntimeConfig(completed)
				a.finishOnboarding()
				return
			}
			if status.State != "ready" && s.RuntimeStarted {
				s.RuntimeStarted = false
				if a.initialSetup && a.onboardingPage() >= onboardingAgents && a.onboardingPage() < onboardingDone {
					a.onboarding.page = onboardingEnv
				}
			}
			if a.refreshPendingEnvironment() {
				return
			}
			if s.startAfterExternalInstall {
				s.startAfterExternalInstall = false
				a.continueEnvironment()
				return
			}
			a.advanceFirstRuntimeStartup()
		})
	}()
}

// --- Diagnostics & recovery ---

func (a *Controller) environmentDiagnosticInput() bootstrap.DiagnosticInput {
	s, plan := &a.environment, a.environment.Plan
	in := bootstrap.DiagnosticInput{Operation: "first-install", Stage: "环境准备", Platform: "macOS", Error: s.Error, Actions: []string{"检测已有依赖", "保留已有环境及记忆库"}, Plan: &plan}
	if len(s.OnboardingLog) > 0 && (a.initialSetup || in.InstallerLog == "") {
		in.InstallerLog = s.onboardingLogText()
	}
	if s.RuntimeStage != "" {
		in.Stage = s.RuntimeStage
		in.Actions = append(in.Actions, "保留首次内容库及后台所有权，等待真实服务回执")
	}
	return in
}

func (a *Controller) environmentDiagnostic() (string, string) {
	report, prompt, err := bootstrap.Diagnostics(a.environmentDiagnosticInput())
	if err != nil {
		return "", err.Error()
	}
	return report, prompt
}

func (a *Controller) exportEnvironmentDiagnostic() {
	s := &a.environment
	if s.Exporting || a.host.ChooseDiagnosticPath == nil {
		return
	}
	path, err := a.host.ChooseDiagnosticPath()
	if err != nil {
		s.Error = bootstrap.RedactInstallerText(err.Error())
		return
	}
	if path == "" {
		return
	}
	input := a.environmentDiagnosticInput()
	s.Exporting = true
	go func() {
		err := bootstrap.ExportDiagnostic(path, input)
		a.dispatch(func() {
			s.Exporting = false
			if err != nil {
				s.Error = bootstrap.RedactInstallerText(err.Error())
			} else {
				s.Message = "诊断包已导出"
			}
		})
	}()
}

func environmentLabel(status bootstrap.Status) string {
	switch status {
	case bootstrap.Available, bootstrap.Ready:
		return "可用"
	case bootstrap.Installing:
		return "正在安装"
	case bootstrap.Failed:
		return "失败"
	case bootstrap.Cancelled:
		return "已停止"
	case "unconfirmed":
		return "准备结果待核对"
	case bootstrap.Incompatible:
		return "不兼容"
	default:
		return "需要安装"
	}
}

func (s *EnvironmentSetupState) recoverableLockedRuntime() bool {
	owner := s.OwnerStatus
	if !s.lockedRuntimeFailure || !s.OwnerStatusChecked || owner == nil || !owner.OwnerLocked || owner.State != "ready" ||
		owner.OwnerPhase == "starting" || owner.DeveloperCheckout || s.staleRuntimeOwner() || len(owner.OwnerFingerprint) != 64 {
		return false
	}
	_, err := hex.DecodeString(owner.OwnerFingerprint)
	return err == nil
}

func recoveryShellArg(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }

func (a *Controller) runtimeRecoveryPrompt() string {
	s := &a.environment
	if !s.recoverableLockedRuntime() {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "/Applications/Memlane.app/Contents/MacOS/Memlane"
	}
	flags := ""
	if a.config.ConfigFile != "" {
		flags += " --config " + recoveryShellArg(a.config.ConfigFile)
	}
	if root := os.Getenv("MEMLANE_BOOTSTRAP_ROOT"); root != "" {
		flags += " --component-root " + recoveryShellArg(root)
	}
	cmd, fp := recoveryShellArg(exe), s.OwnerStatus.OwnerFingerprint
	return "请帮我恢复本机 Memlane。记忆服务未通过健康检查，但仍有已核对的后台进程持有库锁。保留已有记忆库、配置、凭据和 Agent 连接。\n\n" +
		"先只读执行，核对将停止的进程和返回的 owner_fingerprint。\n" + cmd + " stop --dry-run --json" + flags + "\n\n" +
		"将预览和影响告诉我，等我确认。仅当预览允许停止且返回的指纹仍为 " + fp + " 时执行。指纹有变化就重新检查。\n" +
		cmd + " stop --apply --owner-fingerprint " + fp + " --json" + flags + "\n\n" +
		"只有 stop 的退出码为 0 且确认旧进程已停止时才启动。\n" + cmd + " start --json" + flags + "\n\n" +
		"启动后检查接入网关和记忆引擎。若有错误，报告脱敏结果。\n" + cmd + " doctor --json" + flags
}

func (a *Controller) copyRuntimeRecoveryAction(c *ui.Context) {
	s := &a.environment
	kitui.SmallButton(c, a.tokens(), "复制恢复步骤", kitui.IconCopy, func() {
		if prompt := a.runtimeRecoveryPrompt(); prompt != "" {
			c.WriteClipboard(prompt)
			s.Message = "已复制恢复步骤"
			if a.initialSetup {
				a.showOnboardingToast(s.Message)
			}
		}
	}).Disabled(s.Loading || s.Busy || s.ownerInspecting || s.RestartingStaleDaemon)
}

// --- Settings › Service environment view ---

func (a *Controller) environmentSetup(c *ui.Context, initial bool) {
	tok := a.tokens()
	if initial {
		a.onboardingEnvironment(c)
		a.initialEnvironmentDetails(c)
		return
	}
	s := &a.environment
	if !s.Loaded && !s.Loading && a.canDispatch() {
		a.refreshEnvironment()
	}
	state := s.localRuntimeState()
	ui.Column(c.Key("settings-environment-section")).FillWidth().Gap(sp3).Children(func() {
		kitui.Group(c, tok, "运行环境", "", func() {
			if badge, ok := map[string][2]string{
				"ready": {"服务已就绪", "ok"}, "stopped": {"服务已停止", "warn"}, "needs_install": {"待安装", "warn"}, "error": {"需要处理", "warn"},
			}[state]; ok {
				kitui.Badge(c, tok, badge[0], badge[1])
			}
			if state == "starting" || s.Loading {
				kitui.Spinner(c, tok)
			}
			kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshEnvironment).Disabled(s.Loading || s.Busy)
			label := "查看详情"
			if s.Details {
				label = "收起详情"
			}
			kitui.SmallButton(c, tok, label, nil, func() { s.Details = !s.Details })
		}, func() {
			if s.Loading && !s.Loaded {
				kitui.SkeletonGroup(c, tok, 3, 2, true, true)
				return
			}
			for _, row := range s.Plan.Items {
				status, dotState, desc := row.Observation.Status, environmentDotState(row.Observation.Status), dependencyDisplayVersion(row)
				if row.Observation.Reason != "" && (s.Details || (status != bootstrap.Available && status != bootstrap.Ready)) {
					desc += "\n" + bootstrap.RedactInstallerText(row.Observation.Reason)
				}
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "environment-" + row.Requirement.ID, Title: dependencyDisplayName(row.Requirement), Desc: desc,
					Leading: func() {
						ui.Row(c).AlignItems(ui.Center).Gap(sp2).Children(func() { kitui.StatusDot(c, tok, dotState); dependencyMark(tok, c, row.Requirement.ID) })
					},
					Value: environmentLabel(status), ValueColor: serviceStatusColor(tok, dotState),
				})
			}
		})
		if s.Error != "" {
			ui.Column(c).FillWidth().Padding(sp3, sp4).Gap(sp1).Radius(radius).Background(tok.Danger.Alpha(0.08)).Children(func() {
				ui.Text(c, "准备未完成").Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Danger)
				summary := ui.Text(c, bootstrap.RedactInstallerText(s.Error)).Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text2).LineHeight(1.6)
				if !s.Details {
					summary.MaxLines(2)
				}
			})
		}
		if state == "error" && s.recoverableLockedRuntime() && !a.canRetryDailyRuntimeStartup() {
			a.copyRuntimeRecoveryAction(c)
		}
		if state == "needs_install" {
			a.installOptions(c)
		} else if state == "stopped" && a.config.FirstInstall != nil && !a.canRetryDailyRuntimeStartup() && !s.staleRuntimeOwner() {
			kitui.SmallPrimaryButton(c, tok, "启动服务", func() { a.inspectOwnerRuntimeStatus(ownerInspectRetry) }).
				Disabled(s.Loading || s.Busy || s.ownerInspecting || s.RestartingStaleDaemon)
		}
		if s.Message != "" {
			kitui.Text(c, tok, s.Message, kitui.RoleMeta)
		}
		if s.Details {
			a.environmentLocations(c)
			ui.Row(c.Key("environment-detail-actions")).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(sp2, 0, 0, 0).Children(func() {
				kitui.SmallButton(c, tok, "复制诊断材料", kitui.IconCopy, func() {
					report, _ := a.environmentDiagnostic()
					c.WriteClipboard(report)
					s.Message = "脱敏诊断材料已复制"
				})
				kitui.SmallButton(c, tok, "导出诊断包", nil, a.exportEnvironmentDiagnostic).Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil)
			})
		}
	})
}

func (a *Controller) environmentLocations(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	type loc struct{ label, path string }
	var rows []loc
	seen := map[string]int{}
	for _, item := range s.Plan.Items {
		if item.Observation.Path == "" {
			continue
		}
		name := dependencyDisplayName(item.Requirement)
		if i, ok := seen[item.Observation.Path]; ok {
			rows[i].label += " / " + name
			continue
		}
		seen[item.Observation.Path] = len(rows)
		rows = append(rows, loc{name, item.Observation.Path})
	}
	if len(rows) == 0 {
		return
	}
	ui.Column(c.Key("environment-locations")).FillWidth().Gap(4).Padding(12, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		ui.Row(c).FillWidth().MinHeight(24).AlignItems(ui.Center).Children(func() {
			kitui.Text(c, tok, "使用位置", kitui.RoleMeta).FontWeight(500).TextColor(tok.Text1)
			ui.Spacer(c)
			if s.CopiedPath != "" {
				kitui.Text(c, tok, "路径已复制", kitui.RoleMeta).TextColor(tok.OK)
			}
		})
		for _, r := range rows {
			line := ui.Row(c.Key("environment-location-" + r.path)).FillWidth().MinWidth(0).MinHeight(26).AlignItems(ui.Center).Gap(12)
			line.Children(func() {
				kitui.Text(c, tok, r.label, kitui.RoleMeta).Width(132).Shrink(0).SingleLine().Tooltip(r.label)
				kitui.Text(c, tok, compactHomePath(r.path), kitui.RoleMeta).FontSize(12).TextColor(tok.Text2).Grow(1).MinWidth(0).SingleLine().Tooltip(r.path)
				kitui.HoverCopyAction(c, tok, line, kitui.IconCopy, "复制"+r.label+"位置", func() { c.WriteClipboard(r.path); s.CopiedPath = r.path })
			})
		}
	})
}
