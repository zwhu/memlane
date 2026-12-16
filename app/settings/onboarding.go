package settings

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type onboardingStage string

const (
	onboardingStageScan   onboardingStage = "scan"
	onboardingStageReview onboardingStage = "review"
	onboardingStageApply  onboardingStage = "apply"
	onboardingStageTry    onboardingStage = "try"

	// macOS traffic lights occupy x: ~14..70 under TitleBarHidden; 88px (4px grid) keeps brand clear.
	onboardingTrafficLightInset float32 = 88
	onboardingColWidth          float32 = 640
	onboardingNarrowWidth       float32 = 520
	onboardingTryWidth          float32 = 1000
	onboardingHeaderSideW       float32 = 240
	onboardingBackupDir                 = "~/.memlane/library-native/backups/"
	onboardingSampleConvention          = "记住：预览服务统一用 4317 端口启动。"
	onboardingSampleRecallQ             = "预览服务应该用哪个端口启动？"
)

var (
	onboardingEngineIcon   = kitui.IconSVG(`<ellipse cx="10" cy="5" rx="6" ry="2.2"/><path d="M4 5v10c0 1.2 2.7 2.2 6 2.2s6-1 6-2.2V5M4 10c0 1.2 2.7 2.2 6 2.2s6-1 6-2.2"/>`)
	onboardingTerminalIcon = kitui.IconSVG(`<rect x="2.5" y="4" width="15" height="12" rx="2"/><path d="m6 7 3 3-3 3m5 0h3"/>`)
	onboardingSparkIcon    = kitui.IconSVG(`<path d="M10 2.5 11.6 7l4.4 1.6-4.4 1.6L10 14.7 8.4 10.2 4 8.6 8.4 7z"/>`)
	onboardingAPIIcon      = kitui.IconSVG(`<path d="M7 7 3.5 10 7 13m6-6 3.5 3-3.5 3m-2-7-2 8"/>`)
	onboardingLockIcon     = kitui.IconSVG(`<rect x="4" y="9" width="12" height="8" rx="1.8"/><path d="M7 9V6.8a3 3 0 0 1 6 0V9"/>`)
	onboardingHelpIcon     = kitui.IconSVG(`<circle cx="10" cy="10" r="7.5"/><path d="M8 8a2 2 0 1 1 3.2 1.6c-.7.5-1.2.9-1.2 1.8M10 14.3h.01"/>`)
	onboardingCaptureIcon  = kitui.IconSVG(`<path d="M3.5 4.5h13v9h-8l-3.5 3v-3h-1.5z"/><path d="M6.5 8h7M6.5 10.5h4.5"/>`)
	onboardingClockIcon    = kitui.IconSVG(`<circle cx="10" cy="10" r="7"/><path d="M10 6.5V10l2.5 1.5"/>`)
	onboardingBangIcon     = kitui.IconSVG(`<path d="M10 5.5v5.5M10 14h.01"/>`)
)

type onboardingProjectCandidate struct {
	ID         string
	Name       string
	Path       string
	AgentKind  string
	AgentID    string
	LastSource string
	Manual     bool
	Joined     bool
}

type onboardingApplyStatus string

const (
	applyWait onboardingApplyStatus = "wait"
	applyRun  onboardingApplyStatus = "run"
	applyBg   onboardingApplyStatus = "bg"
	applyOK   onboardingApplyStatus = "ok"
	applyWarn onboardingApplyStatus = "warn"
	applyFail onboardingApplyStatus = "fail"
	applySkip onboardingApplyStatus = "skip"
)

type onboardingApplyItem struct {
	ID        string
	Kind      string // "skill", "agent", "project", "verify", "enable", "history"
	Ref       string
	Refs      []string
	Label     string
	Sub       string
	Note      string
	Err       string
	Status    onboardingApplyStatus
	StartedAt time.Time
	Elapsed   time.Duration
}

type onboardingApplyState struct {
	Run             uint64
	Items           []onboardingApplyItem
	Current         int
	Running         bool
	Done            bool
	Failed          bool
	CreatedProjects map[string]string // clean path -> newly created ProjectID in this Apply run
	Cancel          context.CancelFunc
}

type onboardingProcSheetDraft struct {
	Mode            string // "agent_bridge" | "provider"
	ProfileID       string
	BridgeKind      string
	BridgeProvider  string
	AgentModelMode  string
	Model           string
	ReasoningEffort string
	ProviderLabel   string
	Endpoint        string
	APIKey          string
	Temperature     string
	MaxOutputTokens string
	ShowAdvanced    bool
	FromApply       bool
}

type onboardingState struct {
	Stage  onboardingStage
	Scroll ui.ScrollState

	// Discovery (Stage 1: Scan)
	WorkspacesLoading bool
	WorkspacesLoaded  bool
	WorkspacesError   string
	WorkspacesRequest uint64
	Discovered        []api.DiscoveredWorkspace
	ManualProjects    []onboardingProjectCandidate
	SelectedProjects  map[string]bool // keyed by clean path

	// Agent selection (Stage 2: Review)
	SelectedAgents    map[string]bool
	SelectionSeeded   bool
	PreviewPrefetched map[string]bool

	// Generation selection (Stage 2: Review)
	ProcChosen    bool
	ProcConfirmed bool
	ProcSkipMode  bool

	// History import (Stage 2: Review -> Stage 2b: Apply background handoff)
	ImportHistory        bool // default false
	HistoryJobRunning    bool
	HistoryJobDone       bool
	HistoryJobRunID      string
	HistoryJobSessions   int
	HistoryJobQA         int
	HistoryImportedPaths map[string]bool
	historyPollTimer     *time.Timer
	historyPollGen       uint64
	historyPollInFlight  bool

	// Apply execution (Stage 2b: Apply)
	Apply onboardingApplyState

	// Try stage (Stage 3: Try)
	TryAgentID string
	TryScroll  ui.ScrollState

	// Overlays & menus
	HelpMenuOpen   bool
	FilesSheetOpen bool
	ProcSheetOpen  bool
	ProcDraft      onboardingProcSheetDraft
	ToastMessage   string
	ToastOK        bool
	ToastUntil     time.Time

	// Entrance dedup
	SeenStages map[onboardingStage]bool
}

type EnvironmentSetupState struct {
	Loading, Loaded, Busy bool
	RuntimeStarted        bool
	AutoStartAttempted    bool
	OwnerStatusChecked    bool
	InitialStep           int
	Error                 string
	Status                bootstrap.LocalRuntimeStatus

	startingRetryCount    int
	startingRetryInterval time.Duration
	startingRetryTimer    *time.Timer

	startRuntimeHook   func(ctx context.Context, configPath string) (Config, error)
	inspectRuntimeHook func(ctx context.Context, configPath string) (bootstrap.LocalRuntimeStatus, error)
}

type firstMemoryGuide struct {
	since       time.Time
	path, store string
	probe       *firstMemoryProbe
	message     string
}

type firstMemoryProbe struct {
	identity        string
	authEpoch       uint64
	next            time.Time
	loading, failed bool
	progress        api.FirstMemoryProgress
	tryTimer        *time.Timer
}

func (p *firstMemoryProbe) stopTryTimer() {
	if p != nil && p.tryTimer != nil {
		p.tryTimer.Stop()
		p.tryTimer = nil
	}
}

// StarterChecklistItem describes one entry in the sidebar "开始使用 N/4" checklist.
type StarterChecklistItem struct {
	ID     string
	Label  string
	Done   bool
	Target onboardingStage
}

func (a *Controller) isSetupOnlyRuntime() bool {
	return a.config.GenerationSetupOnly
}

func (a *Controller) onboardingStage() onboardingStage {
	switch a.onboarding.Stage {
	case onboardingStageReview, onboardingStageApply, onboardingStageTry:
		return a.onboarding.Stage
	default:
		return onboardingStageScan
	}
}

func (a *Controller) goOnboardingStage(stage onboardingStage) {
	ob := &a.onboarding
	if ob.Apply.Running {
		return
	}
	ob.Stage = stage
	ob.HelpMenuOpen = false
	ob.FilesSheetOpen = false
	ob.ProcSheetOpen = false
	ob.Scroll.Y = 0
	if stage == onboardingStageReview {
		if a.firstMemory.probe != nil {
			a.firstMemory.probe.stopTryTimer()
		}
		a.RefreshIntegrations()
		a.RefreshProjectDirectory()
		a.loadOnboardingDiscoveredWorkspaces()
	} else if stage == onboardingStageTry {
		a.ensureOnboardingFirstMemorySince()
		if a.firstMemory.probe != nil {
			a.firstMemory.probe.stopTryTimer()
			a.firstMemory.probe.next = time.Time{}
		}
	} else if a.firstMemory.probe != nil {
		a.firstMemory.probe.stopTryTimer()
	}
}

func (a *Controller) showOnboardingToast(msg string, ok bool) {
	a.onboarding.ToastMessage = msg
	a.onboarding.ToastOK = ok
	a.onboarding.ToastUntil = time.Now().Add(2400 * time.Millisecond)
}

func (a *Controller) onboardingHasConnectedAgent() bool {
	for _, row := range a.integrations.Connections.Connections {
		if !isAgentVisibleInBeta(row) {
			continue
		}
		if onboardingConnectionConnected(row) {
			return true
		}
	}
	return false
}

func onboardingConnectionConnected(row AgentConnection) bool {
	switch row.Status {
	case "connected", "verified", "configured_pending_new_session", "environment_receipt_unconfirmed":
		return true
	default:
		return false
	}
}

func (a *Controller) onboardingGenerationActivated() bool {
	return a.integrations.Generation.Active != nil
}

func (a *Controller) onboardingAnyProjectJoined() bool {
	return len(a.config.Projects) > 0 || len(a.access.Directory.Projects) > 0
}

func (a *Controller) onboardingNeedsRuntime() bool {
	return a.config.ProjectControl == nil || a.environment.Busy || (a.config.FirstInstall != nil && !a.environment.RuntimeStarted)
}

func (ob *onboardingState) stopHistoryPoll() {
	if ob == nil {
		return
	}
	ob.historyPollGen++
	if ob.historyPollTimer != nil {
		ob.historyPollTimer.Stop()
		ob.historyPollTimer = nil
	}
	ob.historyPollInFlight = false
}

func (a *Controller) cancelOnboardingApply() {
	ap := &a.onboarding.Apply
	if ap.Cancel != nil {
		ap.Cancel()
		ap.Cancel = nil
	}
	ap.Run++
	ap.Running = false
	a.onboarding.stopHistoryPoll()
}

// --- Runtime bootstrap ---

func (a *Controller) localEnvironmentOptions(config Config) (bootstrap.EnvironmentOptions, error) {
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

func (a *Controller) startOrJoinLocalRuntime(ctx context.Context, config Config) (Config, bool, error) {
	configPath := config.ConfigFile
	if configPath == "" {
		var err error
		configPath, err = bootstrap.DefaultRuntimeConfig()
		if err != nil {
			return Config{}, false, err
		}
	}
	if hook := a.environment.startRuntimeHook; hook != nil {
		loaded, err := hook(ctx, configPath)
		if err != nil {
			return Config{}, false, err
		}
		complete, _ := bootstrap.FirstInitializationComplete(loaded.ConfigFile)
		return loaded, complete, nil
	}
	opts, err := a.localEnvironmentOptions(config)
	if err != nil {
		return Config{}, false, err
	}
	exe, err := os.Executable()
	if err != nil {
		return Config{}, false, err
	}
	if err := bootstrap.StartLocalRuntime(ctx, configPath, exe, a.host.RuntimeAssets, opts); err != nil {
		return Config{}, false, err
	}
	loaded, err := LoadConfig(configPath)
	if err != nil {
		return Config{}, false, err
	}
	complete, _ := bootstrap.FirstInitializationComplete(configPath)
	return loaded, complete, nil
}

func (a *Controller) ensureLocalRuntimeStarted() {
	s := &a.environment
	if s.Busy || !a.canDispatch() {
		return
	}
	s.Busy, s.AutoStartAttempted, s.Error = true, true, ""
	if !a.access.Loaded {
		a.access.DirectoryError = ""
	}
	config := a.config
	wasInitial := a.initialSetup
	log.Printf("本地后台服务未运行或版本已更新，正在启动/热替换本地服务：config=%s", config.ConfigFile)
	go func() {
		baseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ctx, release := bootstrap.TrackStartupContext(baseCtx)
		defer release()
		loaded, complete, err := a.startOrJoinLocalRuntime(ctx, config)
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				s.Error = bootstrap.RedactInstallerText(err.Error())
				log.Printf("自动启动/热替换本地服务失败：%s", s.Error)
				if !a.access.Loaded && a.access.DirectoryError == "" {
					a.access.DirectoryError = s.Error
				}
				return
			}
			log.Printf("本地后台服务已就绪：config=%s", loaded.ConfigFile)
			s.Loaded, s.RuntimeStarted, s.OwnerStatusChecked, s.Error = true, true, true, ""
			alreadyHydrated := !wasInitial && !a.initialSetup && a.access.Loaded
			if alreadyHydrated {
				if len(loaded.Projects) == 0 && len(a.config.Projects) > 0 {
					loaded.Projects = slices.Clone(a.config.Projects)
				}
				if len(loaded.Common) == 0 && len(a.config.Common) > 0 {
					loaded.Common = slices.Clone(a.config.Common)
				}
			}
			a.setConfig(loaded)
			if a.host.RuntimeConfigLoaded != nil {
				a.host.RuntimeConfigLoaded(loaded)
			}
			if wasInitial && a.initialSetup {
				if complete && a.onboarding.Stage == "" {
					a.finishOnboarding()
					return
				}
				a.RefreshIntegrations()
				a.RefreshProjectDirectory()
				a.loadOnboardingDiscoveredWorkspaces()
				return
			}
			if alreadyHydrated {
				a.RefreshProjectDirectory()
				a.RefreshIntegrations()
				a.RefreshServiceMonitor()
				return
			}
			a.Start()
		})
	}()
}

const (
	ownerStartingRetryInterval = time.Second
	ownerStartingMaxRetries    = 15
)

func (a *Controller) InspectOwnerRuntimeStatusAsync() {
	s := &a.environment
	if s.Loading || s.Busy || a.config.FirstInstall == nil || a.config.ConfigFile == "" || !a.canDispatch() {
		s.OwnerStatusChecked = true
		return
	}
	if s.startingRetryTimer != nil {
		s.startingRetryTimer.Stop()
		s.startingRetryTimer = nil
	}
	s.Loading = true
	config := a.config
	inspectHook := s.inspectRuntimeHook
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var (
			status bootstrap.LocalRuntimeStatus
			err    error
		)
		if inspectHook != nil {
			status, err = inspectHook(ctx, config.ConfigFile)
		} else {
			var opts bootstrap.EnvironmentOptions
			opts, err = a.localEnvironmentOptions(config)
			if err == nil {
				var exe string
				exe, err = os.Executable()
				if err == nil {
					status, err = bootstrap.InspectLocalRuntime(ctx, config.ConfigFile, exe, a.host.RuntimeAssets, opts)
				}
			}
		}
		a.dispatch(func() {
			s.Loading, s.OwnerStatusChecked = false, true
			if err != nil {
				s.startingRetryCount = 0
				s.Error = bootstrap.RedactInstallerText(err.Error())
				return
			}
			s.Loaded, s.Status = true, status
			switch status.State {
			case "ready":
				s.startingRetryCount = 0
				if status.StaleRuntime {
					s.RuntimeStarted = false
					if !s.AutoStartAttempted {
						a.ensureLocalRuntimeStarted()
					}
				} else {
					s.RuntimeStarted, s.Error = true, ""
				}
			case "starting":
				s.RuntimeStarted = false
				if s.startingRetryCount < ownerStartingMaxRetries && !s.Busy && a.canDispatch() {
					s.startingRetryCount++
					interval := s.startingRetryInterval
					if interval <= 0 {
						interval = ownerStartingRetryInterval
					}
					if s.startingRetryTimer != nil {
						s.startingRetryTimer.Stop()
					}
					s.startingRetryTimer = time.AfterFunc(interval, func() {
						a.dispatch(func() {
							s.startingRetryTimer = nil
							a.InspectOwnerRuntimeStatusAsync()
						})
					})
				}
			case "stopped":
				s.startingRetryCount = 0
				s.RuntimeStarted = false
				if !s.AutoStartAttempted {
					a.ensureLocalRuntimeStarted()
				}
			case "error":
				s.startingRetryCount = 0
				s.RuntimeStarted = false
				s.Error = bootstrap.RedactInstallerText(status.Detail)
			}
		})
	}()
}

// --- Entering & Exiting Onboarding ---

func (a *Controller) OpenOnboardingReview() {
	a.initialSetup = true
	a.sawOnboarding = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.HelpMenuOpen = false
	a.onboarding.FilesSheetOpen = false
	a.onboarding.ProcSheetOpen = false
	a.onboarding.SelectionSeeded = false
	a.onboarding.Scroll.Y = 0
	if a.config.ProjectControl != nil {
		a.environment.RuntimeStarted = true
		a.RefreshIntegrations()
		a.RefreshProjectDirectory()
		a.loadOnboardingDiscoveredWorkspaces()
	}
}

func (a *Controller) OpenOnboardingTry() {
	a.initialSetup = true
	a.sawOnboarding = true
	a.onboarding.Stage = onboardingStageTry
	a.onboarding.HelpMenuOpen = false
	a.onboarding.FilesSheetOpen = false
	a.onboarding.ProcSheetOpen = false
	a.onboarding.Scroll.Y = 0
	a.ensureOnboardingFirstMemorySince()
	if a.firstMemory.probe != nil {
		a.firstMemory.probe.next = time.Time{}
	}
	if a.config.ProjectControl != nil {
		a.environment.RuntimeStarted = true
		a.RefreshIntegrations()
		a.RefreshProjectDirectory()
	}
}

func (a *Controller) ReplayCoachMarks() {
	a.SetCoachMarksDone(false)
	if a.host.ReplayCoachMarks != nil {
		a.host.ReplayCoachMarks()
	} else {
		a.navigateOverview()
	}
}

func (a *Controller) deferOnboarding() {
	if a.environment.Busy || a.onboarding.Apply.Running {
		return
	}
	a.cancelOnboardingApply()
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		_ = bootstrap.SaveFirstSetupDeferred(a.config.ConfigFile)
	}
	a.initialSetup = false
	a.setupDeferredMode = true
	a.restoreFirstMemoryGuide()
	a.navigateOverview()
	if a.host.OnboardingExited != nil {
		a.host.OnboardingExited(!a.coachMarksDone)
	}
	a.Start()
}

func (a *Controller) finishOnboarding() {
	if a.environment.Busy || a.onboarding.Apply.Running {
		return
	}
	a.cancelOnboardingApply()
	unconfigured := a.config.FirstInstall != nil && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly) && !a.onboardingGenerationActivated()
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		if unconfigured {
			_ = bootstrap.SaveFirstSetupDeferred(a.config.ConfigFile)
		} else {
			_ = bootstrap.SaveFirstWizardState(a.config.ConfigFile, 3, bootstrap.WizardStageConnectAndEnable)
			_ = bootstrap.ClearFirstSetupDeferred(a.config.ConfigFile)
		}
	}
	a.initialSetup = false
	a.setupDeferredMode = unconfigured
	a.restoreFirstMemoryGuide()
	a.navigateOverview()
	if a.host.OnboardingExited != nil {
		a.host.OnboardingExited(!a.coachMarksDone)
	}
	a.Start()
}

// --- Sidebar Starter Checklist & Coach Persistence ---

func (a *Controller) StarterChecklistItems(hasAnyMemory bool) []StarterChecklistItem {
	firstDone := hasAnyMemory || (a.firstMemory.probe != nil && a.firstMemory.probe.progress.State == "ready")
	return []StarterChecklistItem{
		{ID: "agents", Label: "连接编码 Agent", Done: a.onboardingHasConnectedAgent(), Target: onboardingStageReview},
		{ID: "projects", Label: "加入项目", Done: a.onboardingAnyProjectJoined(), Target: onboardingStageReview},
		{ID: "proc", Label: "设置记忆提炼", Done: a.onboardingGenerationActivated(), Target: onboardingStageReview},
		{ID: "first", Label: "跑通第一条记忆", Done: firstDone, Target: onboardingStageTry},
	}
}

func (a *Controller) ShouldShowStarterChecklist(hasAnyMemory, overviewLoaded bool) bool {
	if a.starterHidden {
		return false
	}
	if a.config.FirstInstall == nil && !a.setupDeferredMode && !a.sawOnboarding {
		return false
	}
	stillInFirstSetup := a.config.FirstInstall != nil && a.config.FirstInstall.Setup
	if !stillInFirstSetup && !a.setupDeferredMode && !a.sawOnboarding {
		firstDone := hasAnyMemory || (a.firstMemory.probe != nil && a.firstMemory.probe.progress.State == "ready")
		if (!a.onboardingHasConnectedAgent() && !a.integrations.ConnectionsLoaded) ||
			(!a.onboardingAnyProjectJoined() && !a.access.Loaded) ||
			(!a.onboardingGenerationActivated() && !a.integrations.Loaded) ||
			(!firstDone && !overviewLoaded) {
			return false
		}
	}
	items := a.StarterChecklistItems(hasAnyMemory)
	done := 0
	for _, it := range items {
		if it.Done {
			done++
		}
	}
	if done >= len(items) && !a.sawOnboarding {
		return false
	}
	return true
}

func (a *Controller) HideStarterChecklist() {
	a.starterHidden = true
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		_ = bootstrap.SetStarterChecklistHidden(a.config.ConfigFile, true)
	}
}

func (a *Controller) CoachMarksDone() bool { return a.coachMarksDone }

func (a *Controller) SetCoachMarksDone(done bool) {
	a.coachMarksDone = done
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		_ = bootstrap.SetCoachMarksDone(a.config.ConfigFile, done)
	}
}

// --- Shared Onboarding Primitives ---

func onboardingRadioDot(c *ui.Context, tok *kitui.Tokens, selected bool) {
	dot := ui.Box(c).Size(18, 18).Radius(9).Shrink(0).AlignItems(ui.Center).Justify(ui.Center)
	if selected {
		dot.Background(tok.Accent).Children(func() {
			ui.Box(c).Size(6, 6).Radius(3).Background(tok.OnAccent)
		})
	} else {
		dot.Background(tok.Bg).Border(1.5, tok.BorderStrong)
	}
}

func onboardingCheckbox(c *ui.Context, tok *kitui.Tokens, checked bool) {
	box := ui.Box(c).Size(18, 18).Radius(kitui.RadiusSmall).Shrink(0).AlignItems(ui.Center).Justify(ui.Center)
	if checked {
		box.Background(tok.Accent).Children(func() {
			ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.OnAccent)
		})
	} else {
		box.Background(tok.Bg).Border(1.5, tok.BorderStrong)
	}
}

func onboardingStatusCircle(c *ui.Context, tok *kitui.Tokens, state string) {
	switch state {
	case "run":
		ui.Box(c).Size(18, 18).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			kitui.Spinner(c, tok)
		})
	case "bg":
		ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.AccentSoft).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			kitui.Spinner(c, tok)
		})
	case "ok":
		ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.OK.Alpha(0.14)).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Icon(c, kitui.IconCheck).FontSize(11).TextColor(tok.OK)
		})
	case "warn":
		ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.Warning.Alpha(0.16)).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Icon(c, onboardingBangIcon).FontSize(11).TextColor(tok.Warning)
		})
	case "fail":
		ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.Danger.Alpha(0.14)).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Icon(c, kitui.IconClose).FontSize(11).TextColor(tok.Danger)
		})
	default:
		ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.Fill2).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Box(c).Size(5, 5).Radius(3).Background(tok.Text4)
		})
	}
}

func onboardingIconTile(c *ui.Context, tok *kitui.Tokens, icon *ui.SVG) {
	ui.Box(c).Size(24, 24).Radius(kitui.Radius).Shrink(0).Background(tok.Fill2).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
		ui.Icon(c, icon).FontSize(14).TextColor(tok.Text2)
	})
}

// --- Top Bar (52px, traffic lights safe area, 3-phase indicator, help menu) ---

func (a *Controller) onboardingHeader(c *ui.Context, tok *kitui.Tokens, stage onboardingStage) {
	ob := &a.onboarding
	busy := ob.Apply.Running
	showPhases := stage != onboardingStageScan
	curPhase := stage
	if stage == onboardingStageApply {
		curPhase = onboardingStageReview
	}
	phases := []struct {
		id    onboardingStage
		label string
	}{
		{onboardingStageScan, "准备"},
		{onboardingStageReview, "确认"},
		{onboardingStageTry, "试一下"},
	}
	curIdx := 0
	for i, p := range phases {
		if p.id == curPhase {
			curIdx = i
			break
		}
	}
	firstReady := a.firstMemory.probe != nil && a.firstMemory.probe.progress.State == "ready"
	canTry := a.onboardingHasConnectedAgent() || a.onboardingAnyProjectJoined()

	bar := ui.Row(c.Key("onboarding-header")).FillWidth().Height(kitui.TitlebarH).
		AlignItems(ui.Center).Shrink(0).DragWindow()
	if showPhases {
		bar.BorderWidth(0, 0, 1, 0).BorderColor(tok.Border)
	}
	bar.Children(func() {
		// Left: macOS traffic-light safe inset + brand mark
		ui.Row(c).Width(onboardingHeaderSideW).Shrink(0).Padding(0, kitui.Sp4, 0, onboardingTrafficLightInset).
			AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			if a.host.BrandMark != nil {
				ui.Image(c, a.host.BrandMark).Size(20, 20).Fit(ui.Contain)
			}
			ui.Text(c, "Memlane").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
		})

		// Center: 3-phase indicator (准备 · 确认 · 试一下)
		ui.Row(c).Grow(1).MinWidth(0).Justify(ui.Center).AlignItems(ui.Center).Gap(kitui.Sp1).Children(func() {
			if !showPhases {
				return
			}
			for i, p := range phases {
				if i > 0 {
					ui.Box(c).Width(20).Height(1).Background(tok.BorderStrong).Margin(0, kitui.Sp1)
				}
				on := i == curIdx
				done := i < curIdx || (p.id == onboardingStageTry && firstReady)
				clickable := !on && !busy && p.id != onboardingStageScan && (p.id == onboardingStageReview || canTry)
				target := p.id
				row := ui.Row(c.Key("ob-phase-"+string(p.id))).Height(26).Padding(0, kitui.Sp2).
					Radius(kitui.Radius).AlignItems(ui.Center).Gap(6)
				if clickable {
					row.Cursor(ui.CursorPointer).Background(kitui.HoverColor(row, "ob-phase-bg", ui.Transparent, tok.Hover)).OnClick(func() {
						a.goOnboardingStage(target)
					})
				}
				row.Children(func() {
					dotCol := tok.BorderStrong
					dotSize := float32(6)
					if on {
						dotCol = tok.Accent
						dotSize = 8
					} else if done {
						dotCol = tok.OK
					}
					ui.Box(c).Size(dotSize, dotSize).Radius(dotSize / 2).Background(dotCol).Shrink(0)
					textCol, weight := tok.Text3, 400
					if on {
						textCol, weight = tok.Text1, 500
					} else if done {
						textCol = tok.Text2
					}
					ui.Text(c, p.label).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(weight).TextColor(textCol).SingleLine()
				})
			}
		})

		// Right: "遇到问题" help menu
		ui.Row(c).Width(onboardingHeaderSideW).Shrink(0).Padding(0, kitui.Sp4, 0, 0).Justify(ui.End).AlignItems(ui.Center).Children(func() {
			helpBtn := kitui.GhostButton(c, tok, "遇到问题", onboardingHelpIcon, func() {
				ob.HelpMenuOpen = !ob.HelpMenuOpen
			}).Height(26).Padding(0, kitui.Sp2)
			kitui.DropdownMenu(c, tok, helpBtn, "ob-help-menu", &ob.HelpMenuOpen, true, []kitui.MenuItem{
				{Label: "复制诊断，交给 Agent 排查", OnSelect: func() {
					c.WriteClipboard(a.ServiceDiagnosticText())
					a.showOnboardingToast("已复制脱敏诊断，可交给 Agent 排查", true)
				}},
				{Label: "查看将写入的文件", OnSelect: func() {
					ob.FilesSheetOpen = true
				}},
			})
		})
	})
}

// --- Bottom Bar (64px, hidden on scan) ---

func (a *Controller) onboardingFooter(c *ui.Context, tok *kitui.Tokens, stage onboardingStage) {
	if stage == onboardingStageScan {
		return
	}
	ob := &a.onboarding

	ui.Row(c.Key("onboarding-footer")).FillWidth().Height(64).Padding(0, kitui.Sp6).AlignItems(ui.Center).Gap(kitui.Sp3).
		BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Shrink(0).Background(tok.Bg).Children(func() {
		switch stage {
		case onboardingStageReview:
			kitui.GhostButton(c, tok, "稍后设置", nil, a.deferOnboarding)
			summary, hasPending := a.onboardingReviewSummary()
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Children(func() {
				ui.Text(c, summary).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).
					TextColor(tok.Text3).Grow(1).MinWidth(0).SingleLine()
			})
			switch {
			case hasPending:
				kitui.PrimaryButton(c, tok, "应用", a.startOnboardingApply).Height(32).Padding(0, kitui.Sp4)
			case a.onboardingHasConnectedAgent() || a.onboardingAnyProjectJoined():
				kitui.PrimaryButton(c, tok, "下一步：试一下", func() {
					a.goOnboardingStage(onboardingStageTry)
				}).Height(32).Padding(0, kitui.Sp4)
			default:
				kitui.PrimaryButton(c, tok, "应用", func() {}).Height(32).Padding(0, kitui.Sp4).Disabled(true)
			}

		case onboardingStageApply:
			ap := &ob.Apply
			kitui.GhostButton(c, tok, "返回修改", nil, func() {
				a.goOnboardingStage(onboardingStageReview)
			}).Disabled(ap.Running)
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
				switch {
				case ap.Running:
					kitui.Spinner(c, tok)
					curLabel := "应用"
					if ap.Current >= 0 && ap.Current < len(ap.Items) {
						curLabel = ap.Items[ap.Current].Label
					}
					ui.Text(c, "正在"+curLabel+"…").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
				case ap.Failed:
					ui.Text(c, "其他设置已生效").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
				default:
					hasBg := false
					for _, it := range ap.Items {
						if it.Status == applyBg {
							hasBg = true
							break
						}
					}
					footHint := "原配置已备份到 " + onboardingBackupDir
					if hasBg {
						footHint = "历史对话正在后台导入，不影响现在试用或关窗"
					}
					ui.Text(c, footHint).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
				}
			})
			switch {
			case ap.Running:
				kitui.PrimaryButton(c, tok, "正在应用…", func() {}).Height(32).Padding(0, kitui.Sp4).Disabled(true)
			case ap.Failed:
				kitui.OutlineButton(c, tok, "稍后再配，继续", nil, a.skipOnboardingVerify).Height(32).Padding(0, kitui.Sp3)
				kitui.PrimaryButton(c, tok, "重试验证", a.retryOnboardingVerify).Height(32).Padding(0, kitui.Sp4)
			default:
				kitui.PrimaryButton(c, tok, "下一步：试一下", func() {
					a.goOnboardingStage(onboardingStageTry)
				}).Height(32).Padding(0, kitui.Sp4)
			}

		case onboardingStageTry:
			p := api.FirstMemoryProgress{}
			if a.firstMemory.probe != nil {
				p = a.firstMemory.probe.progress
			}
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
				switch {
				case p.State == "ready" && p.CrossAgentRecalled:
					kitui.StatusDot(c, tok, "ok")
					ui.Text(c, "完整跑通：采集 → 提炼 → 跨 Agent 召回").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).SingleLine()
				case p.State == "ready":
					ui.Text(c, "第一条记忆已生成，再换个 Agent 问问看").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
				default:
					ui.Text(c, "进入主界面后也会继续监听，不必在这里等").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
				}
			})
			kitui.PrimaryButton(c, tok, "进入 Memlane", a.finishOnboarding).Height(32).Padding(0, kitui.Sp4)
		}
	})
}

// --- Shell & Keyboard Shortcuts ---

func (a *Controller) onboardingShortcuts(c *ui.Context) {
	ob := &a.onboarding
	if c.Shortcut(0, ui.KeyEscape) {
		if ob.HelpMenuOpen {
			ob.HelpMenuOpen = false
			return
		}
		if ob.ProcSheetOpen {
			ob.ProcSheetOpen = false
			return
		}
		if ob.FilesSheetOpen {
			ob.FilesSheetOpen = false
			return
		}
	}
	if ob.HelpMenuOpen || ob.ProcSheetOpen || ob.FilesSheetOpen {
		return
	}
	if c.Shortcut(0, ui.KeyEnter) {
		switch a.onboardingStage() {
		case onboardingStageScan:
			if a.onboardingScanComplete() {
				a.goOnboardingStage(onboardingStageReview)
			}
		case onboardingStageReview:
			_, hasPending := a.onboardingReviewSummary()
			if hasPending {
				a.startOnboardingApply()
			} else if a.onboardingHasConnectedAgent() || a.onboardingAnyProjectJoined() {
				a.goOnboardingStage(onboardingStageTry)
			}
		case onboardingStageApply:
			if !ob.Apply.Running {
				if ob.Apply.Failed {
					a.retryOnboardingVerify()
				} else if ob.Apply.Done {
					a.goOnboardingStage(onboardingStageTry)
				}
			}
		case onboardingStageTry:
			a.finishOnboarding()
		}
	}
}

func (a *Controller) onboardingToastOverlay(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	if ob.ToastMessage == "" {
		return
	}
	rem := time.Until(ob.ToastUntil)
	if rem <= 0 {
		ob.ToastMessage = ""
		return
	}
	c.After(rem)
	ui.Row(c.Key("ob-toast-layer")).Absolute().Left(0).Right(0).Bottom(84).Justify(ui.Center).PassThrough().Children(func() {
		ui.Row(c.Key("ob-toast")).Padding(kitui.Sp2, kitui.Sp4).Gap(6).Radius(kitui.RadiusCard).
			Background(tok.Text1).AlignItems(ui.Center).Children(func() {
			if ob.ToastOK {
				ui.Icon(c, kitui.IconCheck).FontSize(13).TextColor(tok.OK).Shrink(0)
			}
			ui.Text(c, ob.ToastMessage).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Bg).SingleLine()
		})
	})
}

func (a *Controller) initialSetupShell(c *ui.Context) {
	tok := a.tokens()
	stage := a.onboardingStage()
	if !a.onboardingNeedsRuntime() && !a.integrations.Loaded && !a.integrations.Loading && a.config.ProjectControl != nil {
		a.RefreshIntegrations()
	}
	if !a.onboardingNeedsRuntime() && !a.onboarding.WorkspacesLoaded && !a.onboarding.WorkspacesLoading && a.config.ProjectControl != nil {
		a.loadOnboardingDiscoveredWorkspaces()
	}
	ui.Box(c.Key("onboarding-root")).Fill().Background(tok.Bg).Children(func() {
		ui.Column(c.Key("onboarding-shell")).Fill().Background(tok.Bg).Children(func() {
			a.onboardingHeader(c, tok, stage)
			switch stage {
			case onboardingStageTry:
				ui.Box(c.Key("onboarding-try-wrap")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
					a.onboardingTryBody(c, tok)
				})
			default:
				ui.Scroll(c.Key("onboarding-body-" + string(stage))).Grow(1).MinHeight(0).FillWidth().TrackScroll(&a.onboarding.Scroll).
					Background(tok.Bg).Children(func() {
					colW := onboardingColWidth
					padTop := kitui.Sp8
					if stage == onboardingStageScan || stage == onboardingStageApply {
						colW = onboardingNarrowWidth
					}
					if stage == onboardingStageScan {
						padTop = kitui.Sp10
					}
					ui.Column(c.Key("onboarding-center")).FillWidth().AlignItems(ui.Center).
						Padding(padTop, kitui.Sp8, kitui.Sp8, kitui.Sp8).Children(func() {
						ui.Column(c.Key("onboarding-col")).FillWidth().MaxWidth(colW).Children(func() {
							switch stage {
							case onboardingStageScan:
								a.onboardingScanBody(c, tok)
							case onboardingStageReview:
								a.onboardingReviewBody(c, tok)
							case onboardingStageApply:
								a.onboardingApplyBody(c, tok)
							}
						})
					})
				})
			}
			a.onboardingFooter(c, tok, stage)
		})
		a.onboardingFilesSheet(c, tok)
		a.onboardingProcSheet(c, tok)
		a.onboardingToastOverlay(c, tok)
	})
}

// --- First memory guide (shared by Try page and Overview relay bar) ---

func (a *Controller) ensureOnboardingFirstMemorySince() {
	g := &a.firstMemory
	if !g.since.IsZero() {
		return
	}
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		if since, err := bootstrap.EnsureFirstMemoryGuideSince(a.config.ConfigFile); err == nil && !since.IsZero() {
			g.since = since
			g.path = a.config.ConfigFile
			g.store = a.config.FirstInstall.StoreID
			return
		}
	}
	g.since = time.Now().UTC()
	g.path = a.config.ConfigFile
	if a.config.FirstInstall != nil {
		g.store = a.config.FirstInstall.StoreID
	}
}

func (a *Controller) restoreFirstMemoryGuide() {
	prev := a.firstMemory
	g := firstMemoryGuide{}
	if first := a.config.FirstInstall; first != nil {
		g.path, g.store = a.config.ConfigFile, first.StoreID
		g.since, _ = bootstrap.FirstMemoryGuideSince(g.path)
	}
	if prev.probe != nil && !g.since.IsZero() &&
		prev.path == g.path && prev.store == g.store && prev.since.Equal(g.since) {
		prev.probe.stopTryTimer()
		prev.probe.next = time.Time{}
		g.probe = prev.probe
	} else if prev.probe != nil {
		prev.probe.stopTryTimer()
	}
	a.firstMemory = g
}

func (a *Controller) activeFirstMemoryGuide() bool {
	g, cfg := &a.firstMemory, a.config
	return !g.since.IsZero() && cfg.FirstInstall != nil && g.store == cfg.FirstInstall.StoreID && g.path == cfg.ConfigFile
}

func (a *Controller) pollFirstMemory(c *ui.Context) {
	a.pollFirstMemoryInterval(c, 5*time.Second)
}

func (a *Controller) scheduleTryMemoryPoll(p *firstMemoryProbe, delay time.Duration) {
	if p == nil || !a.canDispatch() {
		return
	}
	p.stopTryTimer()
	if delay < 500*time.Millisecond {
		delay = 500 * time.Millisecond
	}
	p.tryTimer = time.AfterFunc(delay, func() {
		if !a.canDispatch() {
			return
		}
		a.dispatch(func() {
			if a.firstMemory.probe != p {
				return
			}
			p.tryTimer = nil
			if a.initialSetup && a.onboardingStage() == onboardingStageTry && !a.windowIsHidden() {
				a.pollFirstMemoryInterval(nil, 2*time.Second)
			}
		})
	})
}

func (a *Controller) pollFirstMemoryInterval(c *ui.Context, interval time.Duration) {
	g := &a.firstMemory
	id, epoch := a.cachedBaseReadingIdentity(), a.authEpoch()
	p := g.probe
	if p == nil || p.identity != id || p.authEpoch != epoch {
		if p != nil {
			p.stopTryTimer()
		}
		p = &firstMemoryProbe{identity: id, authEpoch: epoch}
		g.probe, g.message = p, ""
	}
	inTry := a.initialSetup && a.onboardingStage() == onboardingStageTry
	if a.windowIsHidden() || (!inTry && a.windowIsInactive()) || !a.canDispatch() {
		p.stopTryTimer()
		return
	}
	control, ok := a.accessClient()
	if !ok {
		p.failed, p.progress = true, api.FirstMemoryProgress{}
		return
	}
	if p.loading {
		return
	}
	if until := time.Until(p.next); until > 0 {
		if c != nil {
			c.After(until)
		}
		if inTry && p.tryTimer == nil {
			a.scheduleTryMemoryPoll(p, until)
		}
		return
	}
	p.stopTryTimer()
	p.loading = true
	since := g.since
	if since.IsZero() {
		since = time.Now().UTC().Add(-10 * time.Minute)
	}
	a.goTimeout(8*time.Second, func(ctx context.Context) func() {
		var result api.FirstMemoryProgress
		apiClient, err := control.apiClient()
		if err == nil {
			result, err = apiClient.FirstMemoryProgress(ctx, since)
		}
		return func() {
			if a.firstMemory.probe != p {
				return
			}
			p.loading = false
			stillInTry := a.initialSetup && a.onboardingStage() == onboardingStageTry
			if a.authEpoch() != epoch || a.cachedBaseReadingIdentity() != id || (!stillInTry && !a.activeFirstMemoryGuide()) ||
				a.config.ProjectControl == nil || *a.config.ProjectControl != control.Config {
				p.stopTryTimer()
				a.firstMemory.probe = nil
				return
			}
			nextDelay := interval
			if err == nil && result.State == "ready" {
				if !a.guideProjectAvailable(result) {
					a.RefreshProjectDirectory()
				}
				if result.CrossAgentRecalled {
					nextDelay = 30 * time.Second
				} else if !stillInTry {
					nextDelay = 10 * time.Second
				}
			}
			p.progress, p.failed, p.next = result, err != nil, time.Now().Add(nextDelay)
			if stillInTry && !a.windowIsHidden() {
				a.scheduleTryMemoryPoll(p, nextDelay)
			}
		}
	})
}

func (a *Controller) guideProjectAvailable(p api.FirstMemoryProgress) bool {
	return slices.ContainsFunc(a.config.Projects, func(proj Project) bool {
		return proj.ID == p.ProjectID && api.SameDataset(proj.Dataset, p.DatasetID)
	})
}

var firstMemoryStateHints = map[string]string{
	"captured": "已采集这条会话。", "queued": "已采集这条会话，正在等待提炼。", "processing": "正在从这条会话中提炼记忆。",
	"publishing": "正在将提炼结果写入记忆目录。", "capture_failed": "这条会话采集失败，可在项目管理中查看原因。",
	"publish_failed": "提炼已完成，记忆目录更新失败。", "failed": "这条会话提炼失败，可在项目管理中查看原因。",
	"no_memory": "这条会话已处理，尚未生成可查看的记忆。", "unknown": "这条会话的提炼结果待核对。", "ready": "第一条记忆已生成",
}

func (a *Controller) firstMemoryHint(p api.FirstMemoryProgress) (string, string) {
	if hint, ok := firstMemoryStateHints[p.State]; ok {
		if p.State == "ready" && p.CrossAgentRecalled {
			return "第一条记忆已生成并完成跨 Agent 召回", ""
		}
		return hint, ""
	}
	s := &a.integrations
	if s.ConnectionsError != "" {
		return "暂时无法读取 Agent 接入状态。", "重新检测"
	}
	verified, attention := false, ""
	var pendingNames []string
	for _, row := range s.Connections.Connections {
		switch row.Status {
		case "connected", "verified":
			verified = true
		case "configured_pending_new_session":
			name := connectionName(row.Kind)
			if !slices.Contains(pendingNames, name) {
				pendingNames = append(pendingNames, name)
			}
		case "needs_repair", "needs_trust":
			attention = connectionName(row.Kind) + " 的接入配置需要检查。"
		}
	}
	if len(pendingNames) == 1 {
		return "新开一次 " + pendingNames[0] + " 对话后即可开始记录。", ""
	}
	if len(pendingNames) > 1 {
		sample := strings.Join(pendingNames[:min(2, len(pendingNames))], "、")
		if len(pendingNames) > 2 {
			sample += fmt.Sprintf(" 等 %d 个 Agent", len(pendingNames))
		}
		return "在已接入的 " + sample + " 中新开一次对话，即可开始记录。", ""
	}
	if verified {
		return "已收到新会话，正在等待第一条采集记录。", ""
	}
	if attention != "" {
		return attention, "检查 Agent 接入"
	}
	if !s.ConnectionsLoaded {
		return "正在核对 Agent 接入状态…", ""
	}
	return "接入 Agent 后即可采集项目会话。", "接入第一个 Agent"
}

func (a *Controller) openFirstMemory(p api.FirstMemoryProgress, source bool) {
	if a.host.Shell.Router == nil || !a.guideProjectAvailable(p) {
		a.firstMemory.message = "暂时无法打开，请重新核对项目。"
		a.RefreshProjectDirectory()
		return
	}
	target := shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "知识", ItemID: p.DocID, SourceDocument: p.DocID, FromOverview: true}
	if source {
		target = shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "会话", ItemID: p.SessionID, ArchiveSession: true, AgentID: p.AgentID, UserID: p.UserID, FromOverview: true}
	}
	if err := a.host.Shell.Router.OpenItem(target); err != nil {
		a.firstMemory.message = "这条记录暂时无法打开，请重新核对。"
		return
	}
	if a.initialSetup {
		a.initialSetup = false
		a.Start()
	}
}

func (a *Controller) ViewFirstMemoryGuide(c *ui.Context) {
	if !a.activeFirstMemoryGuide() {
		return
	}
	g := &a.firstMemory
	a.pollFirstMemory(c)
	p := g.probe.progress
	if a.integrations.hasPendingAgentReceipts() {
		a.refreshAgentReceiptsIfDue(time.Now())
	}
	hint, action := a.firstMemoryHint(p)
	if g.probe.failed {
		hint, action = "暂时无法读取首条记忆进度。", ""
	}
	tok := a.tokens()
	dotState := "run"
	bg, borderCol := tok.Fill1, tok.Border
	switch {
	case g.probe.failed || p.State == "failed" || p.State == "capture_failed" || p.State == "publish_failed":
		dotState = "fail"
	case p.State == "ready":
		dotState = "ok"
		bg, borderCol = tok.AccentSofter, tok.Accent.Alpha(0.24)
	}
	ui.Column(c.Key("first-memory-guide-wrap")).FillWidth().Shrink(0).Margin(kitui.Sp3, 0, kitui.Sp2, 0).Gap(kitui.Sp1).Children(func() {
		ui.Row(c.Key("first-memory-guide")).FillWidth().Height(36).Shrink(0).AlignItems(ui.Center).
			Padding(0, kitui.Sp3).Gap(kitui.Sp2).Radius(kitui.Radius).
			Background(bg).Border(1, borderCol).Children(func() {
			kitui.StatusDot(c, tok, dotState)
			ui.Text(c, hint).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).
				TextColor(tok.Text2).Grow(1).MinWidth(0).SingleLine()
			if action == "重新检测" {
				kitui.SmallButton(c, tok, action, kitui.IconRefresh, a.RefreshConnections).Disabled(a.integrations.Loading || a.integrations.Busy)
			} else if action != "" {
				kitui.SmallButton(c, tok, action, nil, func() {
					if a.host.Shell.Router != nil {
						a.host.Shell.Router.NavigateSettings("Agent 连接")
					}
				})
			} else if !g.probe.failed && p.State != "ready" && a.onboardingHasConnectedAgent() && a.onboardingAnyProjectJoined() {
				kitui.SmallButton(c, tok, "回到试一下", nil, a.OpenOnboardingTry)
			}
			if p.State == "ready" && p.DocID != "" {
				kitui.SmallButton(c, tok, "查看记忆", nil, func() { a.openFirstMemory(p, false) })
				kitui.SmallButton(c, tok, "查看来源会话", nil, func() { a.openFirstMemory(p, true) })
			}
			dismiss := ui.ButtonBase(c.Key("first-memory-guide-dismiss")).Role(ui.RoleButton).Label("收起引导").
				Cursor(ui.CursorPointer).Height(24).Padding(0, kitui.Sp2).Radius(kitui.RadiusSmall).
				AlignItems(ui.Center).Shrink(0).BorderWidth(0)
			dismiss.Background(kitui.HoverColor(dismiss, "fmg-dismiss-bg", ui.Transparent, tok.Hover))
			txtCol := tok.Text3
			if dismiss.Hovered() {
				txtCol = tok.Text1
			}
			dismiss.OnClick(func() {
				if err := bootstrap.DismissFirstMemoryGuide(g.path, g.since); err != nil {
					g.message = "无法保存引导状态，请重试。"
					return
				}
				a.firstMemory = firstMemoryGuide{}
			}).Children(func() {
				ui.Text(c, "收起引导").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(txtCol).SingleLine()
			})
		})
		if g.message != "" {
			kitui.Text(c, tok, g.message, kitui.RoleMeta).TextColor(tok.Danger)
		}
	})
}
