package settings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	onboardingStepConnect    = 1
	onboardingStepGeneration = 2
	// macOS traffic lights occupy x: ~14..70 under TitleBarHidden; 88px (4px grid) keeps brand clear.
	onboardingTrafficLightInset float32 = 88
	onboardingColWidth          float32 = 600
	onboardingHeaderSideW       float32 = 240
)

var (
	onboardingTerminalIcon = kitui.IconSVG(`<rect x="2.5" y="4" width="15" height="12" rx="2"/><path d="m6 7 3 3-3 3m5 0h3"/>`)
	onboardingAPIIcon      = kitui.IconSVG(`<path d="M7 7 3.5 10 7 13m6-6 3.5 3-3.5 3m-2-7-2 8"/>`)
)

type onboardingChainPhase uint8

const (
	chainIdle onboardingChainPhase = iota
	chainSaving
	chainValidating
	chainActivating
	chainDone
	chainFailed
)

type onboardingState struct {
	Step         int
	Scroll       ui.ScrollState
	ShowAdvanced bool

	// Step 1: batch agent connection & transparent install preview
	SelectedAgents    map[string]bool
	SelectionSeeded   bool
	ShowInstallPaths  bool
	PreviewPrefetched map[string]bool
	BatchBusy         bool
	BatchCurrent      string
	BatchDone         int
	BatchTotal        int
	BatchErrors       map[string]string

	// Step 2: save → validate → activate chain
	ChainRun       uint64
	ChainPhase     onboardingChainPhase
	ChainFailedAt  onboardingChainPhase
	ChainError     string
	ChainStartedAt time.Time
	ChainCancel    context.CancelFunc
}

type EnvironmentSetupState struct {
	Loading, Loaded, Busy bool
	RuntimeStarted        bool
	AutoStartAttempted    bool
	OwnerStatusChecked    bool
	InitialStep           int
	Error                 string
	Status                bootstrap.LocalRuntimeStatus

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
}

func (a *Controller) isSetupOnlyRuntime() bool {
	return a.config.GenerationSetupOnly
}

func (a *Controller) onboardingStep() int {
	if a.onboarding.Step == onboardingStepGeneration {
		return onboardingStepGeneration
	}
	return onboardingStepConnect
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

func (a *Controller) onboardingChainBusy() bool {
	p := a.onboarding.ChainPhase
	return p == chainSaving || p == chainValidating || p == chainActivating
}

func (a *Controller) resetOnboardingChain() {
	ob := &a.onboarding
	if ob.ChainCancel != nil {
		ob.ChainCancel()
		ob.ChainCancel = nil
	}
	ob.ChainRun++
	ob.ChainPhase = chainIdle
	ob.ChainFailedAt = chainIdle
	ob.ChainError = ""
	ob.ChainStartedAt = time.Time{}
}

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
	config := a.config
	wasInitial := a.initialSetup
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
				return
			}
			s.Loaded, s.RuntimeStarted, s.OwnerStatusChecked, s.Error = true, true, true, ""
			a.setConfig(loaded)
			if a.host.RuntimeConfigLoaded != nil {
				a.host.RuntimeConfigLoaded(loaded)
			}
			if wasInitial && a.initialSetup {
				if complete {
					a.finishOnboarding()
					return
				}
				a.RefreshIntegrations()
				return
			}
			a.Start()
		})
	}()
}

func (a *Controller) InspectOwnerRuntimeStatusAsync() {
	s := &a.environment
	if s.Loading || s.Busy || a.config.FirstInstall == nil || a.config.ConfigFile == "" || !a.canDispatch() {
		s.OwnerStatusChecked = true
		return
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
				s.Error = bootstrap.RedactInstallerText(err.Error())
				return
			}
			s.Loaded, s.Status = true, status
			switch status.State {
			case "ready":
				s.RuntimeStarted, s.Error = true, ""
			case "stopped":
				s.RuntimeStarted = false
				if !s.AutoStartAttempted {
					a.ensureLocalRuntimeStarted()
				}
			case "error":
				s.RuntimeStarted = false
				s.Error = bootstrap.RedactInstallerText(status.Detail)
			}
		})
	}()
}

func (a *Controller) onboardingShortcuts(*ui.Context) {}

func (a *Controller) deferOnboarding() {
	if a.environment.Busy || a.onboarding.BatchBusy || a.config.ProjectControl == nil {
		return
	}
	a.resetOnboardingChain()
	if a.config.FirstInstall != nil && a.config.ConfigFile != "" {
		_ = bootstrap.SaveFirstSetupDeferred(a.config.ConfigFile)
	}
	a.initialSetup = false
	a.setupDeferredMode = true
	a.restoreFirstMemoryGuide()
	a.navigateOverview()
	a.Start()
}

func (a *Controller) finishOnboarding() {
	if a.environment.Busy || a.onboarding.BatchBusy || a.config.ProjectControl == nil {
		return
	}
	a.resetOnboardingChain()
	unconfigured := a.config.FirstInstall != nil && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly)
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
	a.Start()
}

func (a *Controller) onboardingNeedsRuntime() bool {
	return a.config.ProjectControl == nil || a.environment.Busy || (a.config.FirstInstall != nil && !a.environment.RuntimeStarted)
}

// --- Onboarding Step 1: Agent discovery, transparent preview & batch connect ---

func (a *Controller) onboardingVisibleAgents() (available, unavailable []AgentConnection) {
	for _, row := range a.integrations.Connections.Connections {
		if !isAgentVisibleInBeta(row) {
			continue
		}
		if connectionUnavailable(row) {
			unavailable = append(unavailable, row)
		} else {
			available = append(available, row)
		}
	}
	return available, unavailable
}

func onboardingRowActionable(row AgentConnection) bool {
	if onboardingConnectionConnected(row) && !needsHookRepair(row) {
		return false
	}
	return connectionCanConnect(row) || needsHookRepair(row)
}

func (a *Controller) seedOnboardingAgentSelection(available []AgentConnection) {
	ob := &a.onboarding
	if ob.SelectionSeeded || len(available) == 0 {
		return
	}
	ob.SelectionSeeded = true
	if ob.SelectedAgents == nil {
		ob.SelectedAgents = map[string]bool{}
	}
	for _, row := range available {
		if onboardingRowActionable(row) {
			ob.SelectedAgents[row.ID] = true
		}
	}
}

func (a *Controller) onboardingSelectedPending(available []AgentConnection) []AgentConnection {
	ob := &a.onboarding
	var pending []AgentConnection
	for _, row := range available {
		if onboardingRowActionable(row) && ob.SelectedAgents[row.ID] {
			pending = append(pending, row)
		}
	}
	return pending
}

func (a *Controller) prefetchOnboardingPreviews(available []AgentConnection) {
	s, ob := &a.integrations, &a.onboarding
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() || len(available) == 0 {
		return
	}
	var toFetch []string
	for _, row := range available {
		if !onboardingRowActionable(row) {
			continue
		}
		if _, has := s.ConnectionPreviews[row.ID]; has {
			continue
		}
		if ob.PreviewPrefetched[row.ID] {
			continue
		}
		setMap(&ob.PreviewPrefetched, row.ID, true)
		toFetch = append(toFetch, row.ID)
	}
	if len(toFetch) == 0 {
		return
	}
	go func() {
		apiCl, err := client.apiClient()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		results := make(map[string]controlplane.ConnectionPreview, len(toFetch))
		for _, id := range toFetch {
			var preview controlplane.ConnectionPreview
			if err := apiCl.ControlConnectionAction(ctx, http.MethodGet, id, "preview", nil, &preview); err == nil {
				results[id] = preview
			}
		}
		if len(results) == 0 {
			return
		}
		a.dispatch(func() {
			for id, preview := range results {
				setMap(&s.ConnectionPreviews, id, preview)
			}
		})
	}()
}

func (a *Controller) connectSelectedOnboardingAgents() {
	s, ob := &a.integrations, &a.onboarding
	client, ok := a.accessClient()
	if !ok || ob.BatchBusy || s.Busy || !a.canDispatch() {
		return
	}
	available, _ := a.onboardingVisibleAgents()
	targets := a.onboardingSelectedPending(available)
	if len(targets) == 0 {
		return
	}

	ob.BatchBusy = true
	ob.BatchDone = 0
	ob.BatchTotal = len(targets)
	ob.BatchCurrent = connectionName(targets[0].Kind)
	ob.BatchErrors = map[string]string{}

	go func() {
		apiCl, err := client.apiClient()
		if err != nil {
			msg := ControlUserError(err)
			a.dispatch(func() {
				ob.BatchBusy, ob.BatchCurrent = false, ""
				for _, row := range targets {
					setMap(&ob.BatchErrors, row.ID, msg)
				}
			})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		for i, row := range targets {
			id := row.ID
			name := connectionName(row.Kind)
			action := ternary(needsHookRepair(row), "repair", "connect")
			a.dispatch(func() {
				ob.BatchCurrent = name
				ob.BatchDone = i
			})

			var preview controlplane.ConnectionPreview
			if err := apiCl.ControlConnectionAction(ctx, http.MethodGet, id, "preview", nil, &preview); err != nil {
				msg := ControlUserError(err)
				a.dispatch(func() { setMap(&ob.BatchErrors, id, msg) })
				continue
			}
			if !preview.OK {
				reason := "配置预览存在阻塞项，请稍后在设置页查看。"
				if len(preview.Blockers) > 0 {
					reason = "无法写入（" + strings.Join(preview.Blockers, "、") + "）"
				}
				a.dispatch(func() {
					setMap(&s.ConnectionPreviews, id, preview)
					setMap(&ob.BatchErrors, id, reason)
				})
				continue
			}

			payload := map[string]any{"action": action}
			if preview.Revision > 0 {
				payload["expected_revision"] = preview.Revision
			}
			var out controlplane.ConnectionActionResult
			if err := apiCl.ControlConnectionAction(ctx, http.MethodPost, id, "apply", payload, &out); err != nil {
				msg := ControlUserError(err)
				a.dispatch(func() { setMap(&ob.BatchErrors, id, msg) })
				continue
			}
			var dir ConnectionsDirectory
			readErr := apiCl.ControlConnections(ctx, false, &dir)
			a.dispatch(func() {
				if readErr == nil {
					s.Connections = dir
				}
				setMap(&s.ConnectionPreviews, id, preview)
				delete(ob.BatchErrors, id)
				ob.BatchDone = i + 1
			})
		}

		var finalDir ConnectionsDirectory
		readErr := apiCl.ControlConnections(ctx, false, &finalDir)
		a.dispatch(func() {
			ob.BatchBusy = false
			ob.BatchCurrent = ""
			if readErr == nil {
				s.Connections = finalDir
				s.ConnectionsLoaded = true
			}
			a.RefreshProjectDirectory()
		})
	}()
}

// --- Onboarding Step 2: One-click Save → Validate → Activate pipeline ---

func (a *Controller) startOnboardingVerifyAndActivate() {
	s, ob := &a.integrations, &a.onboarding
	client, ok := a.accessClient()
	if !ok || s.Busy || a.onboardingChainBusy() || !a.canDispatch() {
		return
	}
	profile := s.draftProfile()
	if profile.Mode == "agent_bridge" && s.AgentModelPicker.ID != "" && s.AgentModelPicker.ID == s.ProfileID {
		a.syncOnboardingPickerToDraft()
		profile = s.draftProfile()
	}
	if profile.Mode == "agent_bridge" && !s.Generation.agentProfileAvailable(profile) {
		ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, "所选本机 Agent CLI 当前不可用，请确认已登录并重试。"
		return
	}
	if profile.Mode == "agent_bridge" && profile.AgentModelMode == "custom" {
		p := s.AgentModelPicker
		if p.ID == s.ProfileID && (p.Loading || p.Error != "") {
			ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, "请等待可用模型列表读取完成，或切回「跟随 CLI 设置」。"
			return
		}
		if strings.TrimSpace(profile.Model) == "" {
			ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, "请先选择要用于提炼的模型，或切回「跟随 CLI 设置」。"
			return
		}
	}
	if profile.Mode == "agent_bridge" && profile.Model == "" {
		ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, "尚未读取到所选 CLI 的模型，请确认已登录或改用模型 API。"
		return
	}
	if err := s.generationParameterError(); err != nil {
		ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, err.Error()
		return
	}
	if profile.Mode == "provider" && (strings.TrimSpace(profile.Model) == "" || strings.TrimSpace(profile.Endpoint) == "" || (profile.Provider != "ollama" && s.APIKey == "" && !s.CredentialConfigured)) {
		ob.ChainPhase, ob.ChainFailedAt, ob.ChainError = chainFailed, chainSaving, "请先填写 API 地址、模型 ID"+ternary(profile.Provider == "ollama", "。", "和 API Key。")
		return
	}

	if ob.ChainCancel != nil {
		ob.ChainCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	ob.ChainRun++
	run := ob.ChainRun
	ob.ChainCancel = cancel
	ob.ChainPhase = chainSaving
	ob.ChainFailedAt = chainIdle
	ob.ChainError = ""
	ob.ChainStartedAt = time.Now()
	s.Error, s.Message = "", ""

	profileID := s.ProfileID
	if profileID == "" {
		profileID = ternary(profile.Mode == "agent_bridge", "agent-"+profile.BridgeKind, "api-"+integrationOperation())
		s.ProfileID = profileID
	}
	key := ternary(profile.Provider == "ollama", "", s.APIKey)
	s.APIKey = ""
	s.KeyEpoch++
	revision := s.Generation.Revision
	configPath := a.config.ConfigFile
	syncFirstInstall := a.config.FirstInstall != nil && configPath != "" && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly)

	validateClient := client
	hc := controlplane.NewLoopbackHTTPClient(client.HTTP, 0)
	hc.Timeout = 7 * time.Minute
	validateClient.HTTP = hc

	fail := func(phase onboardingChainPhase, message string) {
		a.dispatch(func() {
			if ob.ChainRun != run {
				return
			}
			ob.ChainCancel = nil
			ob.ChainPhase = chainFailed
			ob.ChainFailedAt = phase
			ob.ChainError = message
		})
	}

	go func() {
		defer cancel()

		apiCl, err := client.apiClient()
		if err != nil {
			fail(chainSaving, "保存配置失败："+ControlUserError(err))
			return
		}
		validateAPICl, err := validateClient.apiClient()
		if err != nil {
			fail(chainValidating, "模型验证请求失败："+ControlUserError(err))
			return
		}

		// 1. Save profile candidate
		saveCtx, saveCancel := context.WithTimeout(ctx, 25*time.Second)
		payload := map[string]any{"expected_revision": revision, "operation_id": integrationOperation(), "profile": profile}
		if key != "" {
			payload["api_key"] = key
		}
		var saveResp struct {
			Result GenerationRef `json:"result"`
		}
		err = apiCl.ControlSaveGenerationProfile(saveCtx, profileID, payload, &saveResp)
		saveCancel()
		key = ""
		delete(payload, "api_key")
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				fail(chainSaving, "已停止验证。")
				return
			}
			fail(chainSaving, "保存配置失败："+ControlUserError(err))
			return
		}
		var dir GenerationDirectory
		if err = apiCl.ControlGeneration(ctx, &dir); err != nil {
			fail(chainSaving, "读取已保存配置失败："+ControlUserError(err))
			return
		}
		row, found := dir.row(&saveResp.Result)
		if !found {
			fail(chainSaving, "未找到已保存的配置回执，请重试。")
			return
		}
		a.dispatch(func() {
			if ob.ChainRun != run {
				return
			}
			s.Generation = dir
			s.editProfile(profileID, row)
			ob.ChainPhase = chainValidating
			ob.ChainStartedAt = time.Now()
		})

		// 2. Real model validation
		var receipt GenerationValidation
		err = validateAPICl.ControlValidateGeneration(ctx, map[string]any{
			"expected_revision": dir.Revision, "operation_id": integrationOperation(), "profile": saveResp.Result,
		}, &receipt)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				fail(chainValidating, "已停止验证。")
				return
			}
			fail(chainValidating, "模型验证请求失败："+ControlUserError(err))
			return
		}
		if receipt.Status != "passed" || !receipt.Plain || !receipt.Schema || !receipt.Quality {
			detail := firstNonEmptyText(generationValidationMessages[receipt.ErrorCode], generationValidationDiagnosticLine(receipt), "所选模型未通过结构化输出测试，请检查模型配置或改选其他模型。")
			fail(chainValidating, detail)
			return
		}
		if err = apiCl.ControlGeneration(ctx, &dir); err != nil {
			fail(chainValidating, "刷新验证状态失败："+ControlUserError(err))
			return
		}
		a.dispatch(func() {
			if ob.ChainRun != run {
				return
			}
			s.Generation = dir
			s.Validation = receipt
			ob.ChainPhase = chainActivating
		})

		// 3. Synchronous activation + persist first-install receipt
		actCtx, actCancel := context.WithTimeout(ctx, 25*time.Second)
		err = apiCl.ControlActivateGeneration(actCtx, map[string]any{
			"profile": saveResp.Result, "expected_revision": dir.Revision, "operation_id": integrationOperation(),
		}, nil)
		actCancel()
		if err != nil {
			fail(chainActivating, "启用模型失败："+ControlUserError(err))
			return
		}
		var finalDir GenerationDirectory
		readErr := apiCl.ControlGeneration(ctx, &finalDir)
		var reloaded *Config
		if syncFirstInstall {
			if activeRow, ok := finalDir.row(&saveResp.Result); ok && len(activeRow.Digest) == 64 {
				if exe, exeErr := os.Executable(); exeErr == nil {
					if prepared, openErr := bootstrap.OpenLocalRuntime(configPath, exe); openErr == nil {
						if actErr := bootstrap.ActivateFirstRuntime(ctx, prepared, bootstrap.FirstGenerationReference{ID: saveResp.Result.ID, Revision: int64(saveResp.Result.Revision)}, activeRow.Digest, int64(finalDir.Revision)); actErr == nil {
							_ = bootstrap.ClearFirstSetupDeferred(configPath)
							if cfg, loadErr := LoadConfig(configPath); loadErr == nil {
								reloaded = &cfg
							}
						}
					}
				}
			}
		}

		a.dispatch(func() {
			if ob.ChainRun != run {
				return
			}
			ob.ChainCancel = nil
			if readErr == nil {
				s.Generation = finalDir
			}
			if reloaded != nil {
				a.setConfig(*reloaded)
				a.setupDeferredMode = false
				if a.host.RuntimeConfigLoaded != nil {
					a.host.RuntimeConfigLoaded(*reloaded)
				}
			}
			ob.ChainPhase = chainDone
			ob.ChainError = ""
		})
	}()
}

// --- Onboarding focused V4 UI (§7.7) ---

func (a *Controller) onboardingRuntimePane(c *ui.Context, tok *kitui.Tokens) {
	s := &a.environment
	if !s.Busy && !s.AutoStartAttempted && a.canDispatch() {
		a.ensureLocalRuntimeStarted()
	}
	ui.Column(c.Key("onboarding-runtime-bootstrap")).FillWidth().Padding(kitui.Sp10, kitui.Sp6).Gap(kitui.Sp4).AlignItems(ui.Center).Children(func() {
		if s.Error != "" && !s.Busy {
			ui.Column(c.Key("onboarding-runtime-error")).FillWidth().MaxWidth(520).Padding(kitui.Sp4).Gap(kitui.Sp2).
				Radius(kitui.RadiusCard).Background(tok.Danger.Alpha(0.08)).Children(func() {
				kitui.Text(c, tok, "本地记忆服务未能就绪", kitui.RoleHeading).TextColor(tok.Danger)
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Text2).LineHeight(1.6)
			})
			kitui.PrimaryButton(c, tok, "重试启动", a.ensureLocalRuntimeStarted)
			return
		}
		kitui.Spinner(c, tok)
		kitui.Text(c, tok, "正在初始化本地记忆引擎…", kitui.RoleHeading)
		kitui.Text(c, tok, "首次启动会自动创建本地记忆库并启动本机服务，通常只需几秒。", kitui.RoleMeta).TextColor(tok.Text3)
	})
}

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

func (a *Controller) onboardingHeader(c *ui.Context, tok *kitui.Tokens, step int, waitingRuntime bool) {
	step1Done := !waitingRuntime && a.onboardingHasConnectedAgent()
	step2Done := !waitingRuntime && a.onboardingGenerationActivated()
	busy := waitingRuntime || a.onboarding.BatchBusy || a.onboardingChainBusy()

	ui.Row(c.Key("onboarding-header")).FillWidth().Height(kitui.TitlebarH).
		AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Shrink(0).DragWindow().Children(func() {
		// Left: macOS traffic-light safe inset + brand mark
		ui.Row(c).Width(onboardingHeaderSideW).Shrink(0).Padding(0, kitui.Sp4, 0, onboardingTrafficLightInset).
			AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			if a.host.BrandMark != nil {
				ui.Image(c, a.host.BrandMark).Size(20, 20).Fit(ui.Contain)
			}
			ui.Text(c, "Memlane").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
		})

		// Center: compact stepper (1. 连接 Agent → 2. 记忆提炼)
		ui.Row(c).Grow(1).MinWidth(0).Justify(ui.Center).AlignItems(ui.Center).Gap(0).Children(func() {
			renderStep := func(num int, label string, active, done, clickable bool, onClick func()) {
				row := ui.Row(c.Key(fmt.Sprintf("ob-step-%d", num))).Height(28).Padding(0, kitui.Sp2).
					Radius(kitui.Radius).AlignItems(ui.Center).Gap(6)
				if clickable && !busy && onClick != nil {
					row.Background(kitui.HoverColor(row, "ob-step-bg", ui.Transparent, tok.Hover)).OnClick(onClick)
				}
				row.Children(func() {
					badge := ui.Box(c).Size(18, 18).Radius(9).Shrink(0).AlignItems(ui.Center).Justify(ui.Center)
					switch {
					case done && !active:
						badge.Background(tok.OK).Children(func() {
							ui.Icon(c, kitui.IconCheck).FontSize(11).TextColor(tok.OnAccent)
						})
					case active:
						badge.Background(tok.Accent).Children(func() {
							ui.Text(c, fmt.Sprintf("%d", num)).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(600).TextColor(tok.OnAccent).SingleLine()
						})
					default:
						badge.Background(tok.Fill2).Children(func() {
							ui.Text(c, fmt.Sprintf("%d", num)).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(600).TextColor(tok.Text3).SingleLine()
						})
					}
					textColor, weight := tok.Text3, 400
					if active {
						textColor, weight = tok.Text1, 600
					} else if done {
						textColor, weight = tok.Text2, 500
					}
					ui.Text(c, label).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(weight).TextColor(textColor).SingleLine()
				})
			}

			renderStep(1, "连接 Agent", !waitingRuntime && step == onboardingStepConnect, step1Done, step == onboardingStepGeneration, func() {
				a.onboarding.Step = onboardingStepConnect
				a.RefreshConnections()
			})
			lineColor := tok.BorderStrong
			if step1Done {
				lineColor = tok.OK.Alpha(0.55)
			}
			ui.Box(c).Width(28).Height(1).Background(lineColor).Margin(0, kitui.Sp1)
			renderStep(2, "记忆提炼", !waitingRuntime && step == onboardingStepGeneration, step2Done, step == onboardingStepConnect, func() {
				a.onboarding.Step = onboardingStepGeneration
			})
		})

		// Right: symmetric balance spacer
		ui.Box(c).Width(onboardingHeaderSideW).Shrink(0)
	})
}

func (a *Controller) onboardingStepHeading(c *ui.Context, tok *kitui.Tokens, step int, title, subtitle string) {
	ui.Column(c.Key(fmt.Sprintf("ob-heading-%d", step))).FillWidth().Gap(kitui.Sp1).Children(func() {
		ui.Text(c, fmt.Sprintf("第 %d 步，共 2 步", step)).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text3).SingleLine()
		ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
		ui.Text(c, subtitle).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6).Margin(kitui.Sp1, 0, 0, 0)
	})
}

// --- Step 1: Connect Agents (Batch + Transparent Hooks & Skill paths) ---

func onboardingFallbackSkillPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return compactHomePath(filepath.Join(home, ".agents", "skills", "memlane-recall", "SKILL.md"))
	}
	return "~/.agents/skills/memlane-recall/SKILL.md"
}

func (a *Controller) onboardingStepConnectBody(c *ui.Context, tok *kitui.Tokens) {
	s, ob := &a.integrations, &a.onboarding
	a.onboardingStepHeading(c, tok, 1, "连接你常用的编码 Agent", "用于自动采集对话并在新会话中召回记忆。所需的 Hooks 与 memlane-recall Skill 均已内置在应用中，无需联网下载。")

	if !s.Loaded && s.Loading {
		ui.Column(c.Key("ob-connect-loading")).FillWidth().Padding(kitui.Sp10, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).Children(func() {
			kitui.Spinner(c, tok)
			kitui.Text(c, tok, "正在检测本机已安装的编码 Agent…", kitui.RoleMeta).TextColor(tok.Text2)
		})
		return
	}

	available, unavailable := a.onboardingVisibleAgents()
	a.seedOnboardingAgentSelection(available)
	a.prefetchOnboardingPreviews(available)

	locked := ob.BatchBusy || s.Busy || s.Loading
	pending := a.onboardingSelectedPending(available)

	// Toolbar row above list: detected count + select all/none + re-detect
	ui.Row(c.Key("ob-connect-bar")).FillWidth().Margin(kitui.Sp6, 0, kitui.Sp2, 0).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
		ui.Text(c, fmt.Sprintf("检测到 %d 个可用 Agent", len(available))).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
		ui.Spacer(c)
		actionableCount := 0
		for _, row := range available {
			if onboardingRowActionable(row) {
				actionableCount++
			}
		}
		if actionableCount > 1 {
			allSelected := len(pending) == actionableCount
			kitui.SmallButton(c, tok, ternary(allSelected, "取消全选", "全选"), nil, func() {
				if ob.SelectedAgents == nil {
					ob.SelectedAgents = map[string]bool{}
				}
				for _, row := range available {
					if onboardingRowActionable(row) {
						ob.SelectedAgents[row.ID] = !allSelected
					}
				}
			}).Disabled(locked)
		}
		kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, func() {
			ob.PreviewPrefetched = nil
			a.RefreshConnections()
		}).Disabled(locked)
	})

	if len(available) == 0 {
		ui.Column(c.Key("ob-connect-empty")).FillWidth().Padding(kitui.Sp4).Gap(kitui.Sp2).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
			kitui.Text(c, tok, "暂未检测到支持的编码 Agent", kitui.RoleBody).FontWeight(500)
			kitui.Text(c, tok, "安装 Codex、TRAE CN、TRAE CLI、pi 或 Antigravity 后，随时可在「设置 › Agent 连接」中接入。", kitui.RoleMeta).TextColor(tok.Text2).LineHeight(1.6)
		})
		return
	}

	// Single-layer Fill1 container of detected agents
	ui.Column(c.Key("ob-connect-list")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
		Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
		for _, r := range available {
			row := r
			name := connectionName(row.Kind)
			version := row.HostVersion
			connected := onboardingConnectionConnected(row)
			repair := needsHookRepair(row)
			actionable := onboardingRowActionable(row)
			checked := actionable && ob.SelectedAgents[row.ID]
			rowErr := ob.BatchErrors[row.ID]
			isCurrent := ob.BatchBusy && ob.BatchCurrent == name

			ui.Column(c.Key("ob-agent-entry-" + row.ID)).FillWidth().Gap(0).Children(func() {
				line := ui.Row(c.Key("ob-agent-row-"+row.ID)).FillWidth().MinHeight(54).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3)
				if actionable && !locked {
					line.Background(kitui.HoverColor(line, "ob-agent-bg", ui.Transparent, tok.Hover)).OnClick(func() {
						setMap(&ob.SelectedAgents, row.ID, !checked)
					})
				}
				line.Children(func() {
					if actionable {
						onboardingCheckbox(c, tok, checked)
					} else {
						ui.Box(c).Size(18, 18).Radius(9).Shrink(0).Background(tok.OK.Alpha(0.14)).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
							ui.Icon(c, kitui.IconCheck).FontSize(11).TextColor(tok.OK)
						})
					}
					ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						agentLogo(tok, c, agentOriginalIcon(row.Kind), 20)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
							ui.Text(c, name).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							if version != "" {
								ui.Text(c, version).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
							}
						})
						sub := compactHomePath(row.Profile)
						if sub == "" {
							sub = "将写入内置 Hooks 与 MCP 配置"
						}
						if isCurrent {
							sub = "正在备份并写入连接配置…"
						}
						ui.Text(c, sub).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
					})

					switch {
					case isCurrent:
						kitui.Spinner(c, tok)
					case connected && !repair:
						label := ternary(captureVerifiedHealthy(row), "已生效", "待新会话")
						tone := ternary(captureVerifiedHealthy(row), "ok", "accent")
						kitui.Badge(c, tok, label, tone)
					case repair:
						kitui.Badge(c, tok, "需修复", "warn")
					default:
						kitui.Badge(c, tok, "未连接", "neutral")
					}
				})

				if rowErr != "" {
					ui.Row(c).FillWidth().Padding(0, kitui.Sp4, kitui.Sp2, kitui.Sp4+54).Children(func() {
						ui.Text(c, rowErr).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Danger).LineHeight(1.5)
					})
				}
				if connected && row.Kind == "trae_ide" && !captureVerifiedHealthy(row) {
					ui.Row(c).FillWidth().Padding(0, kitui.Sp4, kitui.Sp2, kitui.Sp4+54).Children(func() {
						ui.Text(c, "提示：请 ⌘Q 完全退出并重启 TRAE CN，确认「设置 → Hooks → 全局开关」已开启。").
							Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Warning).LineHeight(1.5)
					})
				}
			})
		}

		if len(unavailable) > 0 {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "ob-agents-unavailable", Title: fmt.Sprintf("未安装的其他支持 Agent（%d）", len(unavailable)),
				Desc: "安装后可随时在「设置 › Agent 连接」中接入",
			})
		}
	})

	// Transparent install notice + collapsible exact file locations (Hooks, MCP & Skill)
	a.onboardingInstallLocationsNotice(c, tok, available, pending)
}

func (a *Controller) onboardingInstallLocationsNotice(c *ui.Context, tok *kitui.Tokens, available, pending []AgentConnection) {
	s, ob := &a.integrations, &a.onboarding

	skillPath := ""
	rowsForDetail := pending
	if len(rowsForDetail) == 0 {
		rowsForDetail = available
	}
	for _, row := range rowsForDetail {
		if prev, ok := s.ConnectionPreviews[row.ID]; ok && prev.SkillPath != "" {
			skillPath = compactHomePath(prev.SkillPath)
			break
		}
	}
	if skillPath == "" {
		skillPath = onboardingFallbackSkillPath()
	}

	ui.Column(c.Key("ob-install-locations")).FillWidth().Margin(kitui.Sp4, 0, 0, 0).
		Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp2).Radius(kitui.RadiusCard).
		Background(tok.Fill1).Border(1, tok.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, "本地内置 Hooks 与 Skill，写入前自动备份").
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine()
				ui.Text(c, "仅增删带 Memlane 标识的条目，不改动其他插件；同时安装共享召回 Skill。").
					Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5)
			})
			kitui.SmallButton(c, tok, ternary(ob.ShowInstallPaths, "收起路径", "查看安装位置"), nil, func() {
				ob.ShowInstallPaths = !ob.ShowInstallPaths
			})
		})

		if ob.ShowInstallPaths {
			ui.Column(c.Key("ob-install-paths-body")).FillWidth().Padding(kitui.Sp3).Gap(kitui.Sp2).
				Background(tok.Bg).Border(1, tok.Border).Radius(kitui.Radius).Children(func() {
				// 1. Shared skill location
				ui.Column(c).FillWidth().Gap(2).Children(func() {
					ui.Text(c, "共享记忆召回 Skill（供所有 Agent 按需调用）").
						Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text2).SingleLine()
					ui.Text(c, skillPath).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
				})

				// 2. Per-agent Hooks / MCP / extension paths
				for _, row := range rowsForDetail {
					prev, hasPrev := s.ConnectionPreviews[row.ID]
					files := prev.Files
					if len(files) == 0 && prev.Target != "" {
						files = []string{prev.Target}
					}
					ui.Column(c.Key("ob-path-"+row.ID)).FillWidth().Gap(2).Padding(kitui.Sp1, 0, 0, 0).Children(func() {
						ui.Text(c, connectionName(row.Kind)+"（Hooks / MCP / 扩展）").
							Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text2).SingleLine()
						if len(files) > 0 {
							for _, f := range files {
								ui.Text(c, compactHomePath(f)).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
							}
						} else if hasPrev {
							ui.Text(c, compactHomePath(row.Profile)).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
						} else {
							ui.Text(c, firstNonEmptyText(compactHomePath(row.Profile), "正在读取精确配置路径…")).
								Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
						}
					})
				}

				ui.Text(c, "原配置自动备份至 ~/.memlane/library-native/backups/").
					Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).Padding(kitui.Sp1, 0, 0, 0).SingleLine()
			})
		}
	})
}

// --- Step 2: Generation Model Selection (CLI + custom model picker / Direct API) ---

func (a *Controller) ensureOnboardingGenerationDraft() {
	s := &a.integrations
	if s.Editor {
		return
	}
	mode := s.GenerationDraftMode
	if mode == "" {
		if row, ok := s.Generation.row(s.Generation.Active); ok {
			mode = row.Profile.Mode
		} else if s.hasAvailableProcessingBridge() {
			mode = "agent_bridge"
		} else {
			mode = "provider"
		}
	}
	a.chooseGenerationSource(mode)
	// Smart default: prefer a processing CLI that the user just connected in Step 1.
	if s.DraftMode == "agent_bridge" && s.Generation.Active == nil {
		for _, conn := range s.Connections.Connections {
			if onboardingConnectionConnected(conn) && s.availableProcessingBridge(conn.Kind) {
				for _, g := range generationWorkspaceGroups(s.Generation, "agent_bridge", false) {
					for _, item := range g.Items {
						if item.Icon == conn.Kind {
							a.selectGenerationProfile(item.ID, item.Row)
							return
						}
					}
				}
			}
		}
	}
	if s.DraftMode == "provider" && strings.TrimSpace(s.ProviderLabel) == "" {
		s.ProviderLabel = "OpenAI"
	}
}

func (a *Controller) onboardingStepGenerationBody(c *ui.Context, tok *kitui.Tokens) {
	s, ob := &a.integrations, &a.onboarding
	a.onboardingStepHeading(c, tok, 2, "选择用于整理记忆的模型", "负责在后台把采集到的对话提炼成结构化记忆，可复用本机 CLI 或接入模型 API。")

	if !s.GenerationLoaded && s.Loading {
		ui.Column(c.Key("onboarding-gen-loading")).FillWidth().Padding(kitui.Sp10, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).Children(func() {
			kitui.Spinner(c, tok)
			kitui.Text(c, tok, "正在检测本机可用的提炼模型…", kitui.RoleMeta).TextColor(tok.Text2)
		})
		return
	}
	if !s.generationReady() {
		ui.Column(c.Key("onboarding-gen-error")).FillWidth().Margin(kitui.Sp6, 0, 0, 0).Padding(kitui.Sp4).Gap(kitui.Sp3).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).AlignItems(ui.Start).Children(func() {
			kitui.Text(c, tok, "暂时无法读取提炼模型配置", kitui.RoleBody).FontWeight(500)
			if s.GenerationError != "" {
				kitui.Text(c, tok, s.GenerationError, kitui.RoleMeta).TextColor(tok.Danger)
			}
			kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshIntegrations)
		})
		return
	}

	a.ensureOnboardingGenerationDraft()
	locked := s.Busy || a.onboardingChainBusy()

	// Two-card source selector (V4 §7.7 opt-grid)
	ui.Row(c.Key("ob-source-cards")).FillWidth().Margin(kitui.Sp6, 0, 0, 0).Gap(kitui.Sp3).AlignItems(ui.Stretch).Children(func() {
		sourceCard := func(mode string, icon *ui.SVG, title, desc string) {
			on := s.DraftMode == mode
			card := ui.Column(c.Key("ob-source-" + mode)).Grow(1).MinWidth(0).Padding(kitui.Sp4).Gap(kitui.Sp2).
				Radius(kitui.RadiusCard)
			if on {
				card.Background(tok.AccentSofter).Border(1.5, tok.Accent)
			} else {
				card.Border(1, tok.Border)
				if !locked {
					card.Background(kitui.HoverColor(card, "ob-src-bg", tok.Bg, tok.Hover))
				} else {
					card.Background(tok.Bg)
				}
			}
			if !locked {
				card.OnClick(func() {
					if s.DraftMode != mode {
						a.resetOnboardingChain()
						a.closeAgentModelPicker()
						a.chooseGenerationSource(mode)
						if mode == "provider" && strings.TrimSpace(s.ProviderLabel) == "" {
							s.ProviderLabel = "OpenAI"
						}
					}
				})
			}
			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					icBg, icFg := tok.Fill2, tok.Text2
					if on {
						icBg, icFg = tok.AccentSoft, tok.Accent
					}
					ui.Box(c).Size(30, 30).Radius(kitui.RadiusCard).Background(icBg).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						ui.Icon(c, icon).FontSize(16).TextColor(icFg)
					})
					ui.Spacer(c)
					onboardingRadioDot(c, tok, on)
				})
				ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).Margin(kitui.Sp1, 0, 0, 0).SingleLine()
				ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.5)
			})
		}

		sourceCard("agent_bridge", onboardingTerminalIcon, "使用本机 Agent CLI", "复用已登录的命令行工具，无需 API Key")
		sourceCard("provider", onboardingAPIIcon, "直接调用模型 API", "接入 OpenAI 兼容接口或本机 Ollama 服务")
	})

	if s.DraftMode == "agent_bridge" {
		a.onboardingAgentCLISection(c, tok, locked)
	} else {
		a.onboardingProviderSection(c, tok, locked)
	}

	if ob.ChainPhase != chainIdle {
		a.onboardingChainPanel(c, tok)
	}
}

func (a *Controller) syncOnboardingPickerToDraft() {
	s := &a.integrations
	p := &s.AgentModelPicker
	if p.ID == "" || p.ID != s.ProfileID || s.DraftMode != "agent_bridge" {
		return
	}
	s.AgentModelMode = p.Draft.AgentModelMode
	if p.Draft.AgentModelMode == "custom" {
		s.Model = p.Draft.Model
		s.BridgeProvider = p.Draft.BridgeProvider
		s.ReasoningEffort = p.Draft.ReasoningEffort
	} else {
		s.ReasoningEffort = ""
		if defaults, ok := s.Generation.AgentBridges[p.Draft.BridgeKind]; ok {
			s.Model = defaults.Model
			s.BridgeProvider = defaults.BridgeProvider
		}
	}
}

func (a *Controller) toggleOnboardingAgentPicker(item generationProfileItem) {
	s := &a.integrations
	if s.Busy || a.onboardingChainBusy() {
		return
	}
	if s.AgentModelPicker.ID == item.ID {
		a.syncOnboardingPickerToDraft()
		a.closeAgentModelPicker()
		return
	}
	row := item.Row
	if s.ProfileID == item.ID && s.DraftMode == "agent_bridge" && s.AgentModelMode == "custom" {
		row.Profile = s.draftProfile()
	}
	a.toggleAgentModelPicker(item.ID, row)
}

func (a *Controller) onboardingAgentModelInlinePicker(c *ui.Context, tok *kitui.Tokens, locked bool) {
	s := &a.integrations
	p := &s.AgentModelPicker
	if p.ID == "" {
		return
	}
	ui.Column(c.Key("ob-agent-picker-"+p.ID)).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+36).Children(func() {
		ui.Column(c).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp3).
			Background(tok.Bg).Border(1, tok.Border).Radius(kitui.Radius).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
				ui.Text(c, "模型设置").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine()
				ui.Spacer(c)
				mode := ternary(p.Draft.AgentModelMode == "custom", 1, 0)
				kitui.Segmented(c, tok, "ob-agent-model-mode", "提炼模型设置", &mode, []string{"跟随 CLI 设置", "为提炼单独选择"}, func() {
					if !locked {
						p.Draft.AgentModelMode = ternary(mode == 1, "custom", "")
						a.syncOnboardingPickerToDraft()
						a.resetOnboardingChain()
					}
				}).Disabled(locked)
			})
			if p.Draft.AgentModelMode == "custom" {
				a.agentModelPickerFields(c, locked)
				a.syncOnboardingPickerToDraft()
				hint := "仅用于 Memlane 后台提炼，不改变 CLI 自身默认配置。"
				if idx, ok := p.selectedModel(); ok && len(p.Models[idx].Efforts) == 0 {
					hint = "此模型由 CLI 管理思考强度，仅用于 Memlane 后台提炼。"
				}
				ui.Text(c, hint).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5)
			} else {
				ui.Text(c, "当前跟随 CLI 设置："+generationDefaultModel(s.Generation, p.Draft.BridgeKind)).
					Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5)
			}
		})
	})
}

func (a *Controller) onboardingAgentCLISection(c *ui.Context, tok *kitui.Tokens, locked bool) {
	s := &a.integrations
	groups := generationWorkspaceGroups(s.Generation, "agent_bridge", false)
	var items []generationProfileItem
	for _, g := range groups {
		for _, item := range g.Items {
			if s.availableProcessingBridge(item.Icon) {
				items = append(items, item)
			}
		}
	}

	ui.Column(c.Key("ob-cli-section")).FillWidth().Margin(kitui.Sp5, 0, 0, 0).Gap(kitui.Sp2).Children(func() {
		if len(items) == 0 {
			ui.Column(c.Key("ob-cli-empty")).FillWidth().Padding(kitui.Sp4).Gap(kitui.Sp3).
				Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).AlignItems(ui.Start).Children(func() {
				kitui.Text(c, tok, "暂未检测到可用于后台提炼的本机 CLI", kitui.RoleBody).FontWeight(500)
				kitui.Text(c, tok, "安装并登录 Codex、TRAE CLI、pi 或 Antigravity（agy）后即可直接复用，也可以改用模型 API。", kitui.RoleMeta).TextColor(tok.Text2).LineHeight(1.6)
				ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
					kitui.SmallButton(c, tok, "改用模型 API", nil, func() {
						a.resetOnboardingChain()
						a.closeAgentModelPicker()
						a.chooseGenerationSource("provider")
					})
					kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshIntegrations)
				})
			})
			return
		}

		ui.Column(c.Key("ob-cli-list")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
			Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
			for _, item := range items {
				it := item
				selected := s.ProfileID == it.ID || (s.DraftMode == "agent_bridge" && s.BridgeKind == it.Icon)
				active := s.Generation.Active != nil && s.Generation.Active.ID == it.ID
				pickerOpen := selected && s.AgentModelPicker.ID == it.ID
				canCustomize := supportsAgentModelPicker(it.Icon)

				displayProfile := it.Row.Profile
				if selected && s.DraftMode == "agent_bridge" && s.BridgeKind == it.Icon {
					displayProfile = s.draftProfile()
				}
				modelLine := firstNonEmptyText(generationAgentModelLabel(s.Generation, displayProfile), generationDefaultModel(s.Generation, it.Icon))

				ui.Column(c.Key("ob-cli-entry-" + it.Icon)).FillWidth().Gap(0).Children(func() {
					row := ui.Row(c.Key("ob-cli-row-"+it.Icon)).FillWidth().MinHeight(54).Padding(kitui.Sp2, kitui.Sp4).
						AlignItems(ui.Center).Gap(kitui.Sp3)
					if !locked {
						row.Background(kitui.HoverColor(row, "ob-cli-bg", ui.Transparent, tok.Hover)).OnClick(func() {
							if !selected {
								a.resetOnboardingChain()
								a.closeAgentModelPicker()
								a.selectGenerationProfile(it.ID, it.Row)
							}
						})
					}
					row.Children(func() {
						ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
							agentLogo(tok, c, agentBrandIcon(it.Icon), 20)
						})
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Text(c, it.Title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							if modelLine != "" {
								ui.Text(c, modelLine).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
							}
						})
						if selected && canCustomize {
							kitui.SmallButton(c, tok, ternary(pickerOpen, "收起", "自定义模型"), nil, func() {
								a.toggleOnboardingAgentPicker(it)
							}).Label(ternary(pickerOpen, "收起模型设置：", "自定义模型：") + it.Title).Disabled(locked)
						}
						if active {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
								kitui.StatusDot(c, tok, "ok")
								ui.Text(c, "已启用").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.OK).SingleLine()
							})
						} else {
							onboardingRadioDot(c, tok, selected)
						}
					})
					if pickerOpen {
						a.onboardingAgentModelInlinePicker(c, tok, locked)
					}
				})
			}
		})

		ui.Text(c, "提炼时将通过所选 CLI 当前登录的账号调用模型，Memlane 不保存你的账号密码。").
			Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5).Padding(kitui.Sp1, kitui.Sp1, 0, kitui.Sp1)
	})
}

func (a *Controller) onboardingProviderSection(c *ui.Context, tok *kitui.Tokens, locked bool) {
	s, ob := &a.integrations, &a.onboarding
	isOllama := s.draftProfile().Provider == "ollama"
	fieldKey := func(name string) *ui.Context {
		return c.Key(fmt.Sprintf("ob-prov-%s-%s-%d", name, s.ProfileID, s.KeyEpoch))
	}
	labeledInput := func(label, key, a11y, placeholder string, value *string, password, mono bool) {
		ui.Column(c).Grow(1).MinWidth(0).Gap(kitui.Sp1).Children(func() {
			ui.Text(c, label).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
			inp := ui.TextInput(fieldKey(key), value).Label(a11y).Placeholder(placeholder).FillWidth().Background(tok.Bg).Disabled(locked)
			if password {
				inp.Password()
			}
			if mono {
				inp.Font(kitui.FontMono).FontSize(kitui.FSFootnote)
			}
		})
	}

	ui.Column(c.Key("ob-provider-section")).FillWidth().Margin(kitui.Sp5, 0, 0, 0).Gap(kitui.Sp2).Children(func() {
		ui.Column(c.Key("ob-provider-card")).FillWidth().Padding(kitui.Sp4).Gap(kitui.Sp4).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
			ui.Column(c).FillWidth().Gap(kitui.Sp1).Children(func() {
				ui.Text(c, "服务类型").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
				ui.Select(fieldKey("provider"), &s.ProviderLabel, []string{"OpenAI", "Anthropic", "Gemini", "OpenAI 兼容", "Ollama"}).FillWidth().Background(tok.Bg).Disabled(locked)
			})
			ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
				epPlaceholder := ternary(isOllama, "http://127.0.0.1:11434", "https://api.openai.com/v1")
				modelPlaceholder := ternary(isOllama, "例如 qwen2.5:14b", "例如 gpt-4.1-mini")
				labeledInput("接口地址", "endpoint", "Provider API 地址", epPlaceholder, &s.Endpoint, false, true)
				labeledInput("模型 ID", "model", "提炼模型 ID", modelPlaceholder, &s.Model, false, true)
			})
			if !isOllama {
				keyPlaceholder := ternary(s.CredentialConfigured, "已保存密钥，留空保持不变", "输入服务商 API Key")
				labeledInput("API Key", "apikey", "Provider API Key", keyPlaceholder, &s.APIKey, true, true)
			}
			ui.Column(c.Key("ob-provider-advanced")).FillWidth().Gap(kitui.Sp2).Children(func() {
				toggle := ui.Row(c.Key("ob-adv-toggle")).AlignItems(ui.Center).Gap(kitui.Sp1).Padding(kitui.Sp1, 0).
					OnClick(func() { ob.ShowAdvanced = !ob.ShowAdvanced })
				toggle.Children(func() {
					ui.Icon(c, ternary(ob.ShowAdvanced, kitui.IconDown, kitui.IconChev)).FontSize(12).TextColor(tok.Text3)
					ui.Text(c, "高级参数（采样温度、最大输出 Token）").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).SingleLine()
				})
				if ob.ShowAdvanced {
					ui.Row(c).FillWidth().Gap(kitui.Sp3).Padding(kitui.Sp1, 0, 0, 0).Children(func() {
						labeledInput("采样温度（可选）", "temperature", "模型采样温度", "留空使用默认，例如 0.6", &s.Temperature, false, true)
						labeledInput("最大输出 Token（可选）", "output-tokens", "模型最大输出 Token", "留空使用默认，例如 16384", &s.MaxOutputTokens, false, true)
					})
				}
			})
		})

		note := "对话和工具记录会发送到上述接口地址，费用按服务商规则计算。"
		if isOllama {
			note = "提炼请求仅发送到本机 Ollama 服务，无需 API Key。"
		}
		ui.Text(c, note).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5).Padding(kitui.Sp1, kitui.Sp1, 0, kitui.Sp1)
	})
}

func (a *Controller) onboardingChainPanel(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	if a.onboardingChainBusy() {
		c.After(500 * time.Millisecond)
	}
	steps := []struct {
		phase onboardingChainPhase
		label string
	}{
		{chainSaving, "保存配置"},
		{chainValidating, "向所选模型发送测试请求"},
		{chainActivating, "启用记忆提炼"},
	}

	ui.Column(c.Key("ob-chain-panel")).FillWidth().Margin(kitui.Sp5, 0, 0, 0).Gap(kitui.Sp3).Children(func() {
		ui.Column(c).FillWidth().Padding(kitui.Sp4).Gap(kitui.Sp1).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
			for _, st := range steps {
				state := "wait"
				switch {
				case ob.ChainPhase == chainDone:
					state = "ok"
				case ob.ChainPhase == chainFailed:
					if st.phase < ob.ChainFailedAt {
						state = "ok"
					} else if st.phase == ob.ChainFailedAt {
						state = "fail"
					}
				case st.phase < ob.ChainPhase:
					state = "ok"
				case st.phase == ob.ChainPhase:
					state = "run"
				}
				ui.Row(c.Key(fmt.Sprintf("ob-chain-%d", st.phase))).FillWidth().Height(28).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
					ui.Box(c).Size(18, 18).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						switch state {
						case "ok":
							ui.Icon(c, kitui.IconCheck).FontSize(14).TextColor(tok.OK)
						case "fail":
							kitui.StatusDot(c, tok, "danger")
						case "run":
							kitui.Spinner(c, tok)
						default:
							ui.Box(c).Size(6, 6).Radius(3).Background(tok.BorderStrong)
						}
					})
					lblColor := tok.Text3
					if state == "ok" || state == "run" {
						lblColor = tok.Text1
					} else if state == "fail" {
						lblColor = tok.Danger
					}
					ui.Text(c, st.label).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(ternary(state == "run", 500, 400)).TextColor(lblColor).Grow(1).MinWidth(0).SingleLine()
					if state == "run" && st.phase == chainValidating && !ob.ChainStartedAt.IsZero() {
						sec := max(0, int(time.Since(ob.ChainStartedAt).Seconds()))
						hint := fmt.Sprintf("%ds", sec)
						if sec >= 15 {
							hint = fmt.Sprintf("响应较慢 · %ds", sec)
						}
						ui.Text(c, hint).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
					}
				})
			}
		})

		if ob.ChainPhase == chainFailed && ob.ChainError != "" {
			ui.Column(c.Key("ob-chain-error")).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp1).
				Radius(kitui.RadiusCard).Background(tok.Danger.Alpha(0.08)).Children(func() {
				ui.Text(c, "验证未通过").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(600).TextColor(tok.Danger).SingleLine()
				ui.Text(c, ob.ChainError).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6)
			})
		}
	})
}

func (a *Controller) onboardingFooter(c *ui.Context, tok *kitui.Tokens, step int, waitingRuntime bool) {
	s, ob := &a.integrations, &a.onboarding
	chainBusy := a.onboardingChainBusy()
	activated := a.onboardingGenerationActivated()
	available, _ := a.onboardingVisibleAgents()
	pending := a.onboardingSelectedPending(available)
	connectedCount := 0
	for _, row := range available {
		if onboardingConnectionConnected(row) {
			connectedCount++
		}
	}

	ui.Row(c.Key("onboarding-footer")).FillWidth().Height(64).Padding(0, kitui.Sp6).AlignItems(ui.Center).Gap(kitui.Sp3).
		BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Shrink(0).Background(tok.Bg).Children(func() {
		if step == onboardingStepConnect {
			kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, a.deferOnboarding).Disabled(waitingRuntime || ob.BatchBusy)
		} else {
			kitui.OutlineButton(c, tok, "上一步", nil, func() {
				a.onboarding.Step = onboardingStepConnect
				a.RefreshConnections()
			}).Disabled(waitingRuntime || chainBusy)
		}

		// Middle subtle hint
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
			switch {
			case waitingRuntime:
			case step == onboardingStepConnect && ob.BatchBusy:
				kitui.Spinner(c, tok)
				ui.Text(c, fmt.Sprintf("正在连接 %s（%d/%d）…", ob.BatchCurrent, ob.BatchDone+1, ob.BatchTotal)).
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).SingleLine()
			case step == onboardingStepConnect && len(pending) > 0:
				ui.Text(c, "写入内置 Hooks 与 Skill，原配置自动备份").
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
			case step == onboardingStepConnect && connectedCount > 0:
				kitui.StatusDot(c, tok, "ok")
				ui.Text(c, fmt.Sprintf("已连接 %d 个 Agent，接下来配置记忆提炼", connectedCount)).
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).SingleLine()
			case step == onboardingStepConnect:
				ui.Text(c, "随时可在「设置 › Agent 连接」中接入").
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
			case step == onboardingStepGeneration && activated:
				kitui.StatusDot(c, tok, "ok")
				ui.Text(c, "已启用 · "+generationLabel(s.Generation, s.Generation.Active)).
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text2).SingleLine()
			case step == onboardingStepGeneration && chainBusy:
				ui.Text(c, "正在核对模型连通性与结构化输出…").
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
			default:
				ui.Text(c, "验证会向所选模型发送一次测试请求").
					Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
			}
		})

		// Right actions: strictly ONE primary CTA per screen
		if step == onboardingStepConnect {
			switch {
			case ob.BatchBusy:
				kitui.PrimaryButton(c, tok, fmt.Sprintf("正在连接（%d/%d）", ob.BatchDone+1, ob.BatchTotal), func() {}).Disabled(true)
			case len(pending) > 0:
				kitui.OutlineButton(c, tok, ternary(connectedCount > 0, "下一步", "先跳过"), nil, func() {
					a.onboarding.Step = onboardingStepGeneration
				}).Disabled(waitingRuntime)
				kitui.PrimaryButton(c, tok, fmt.Sprintf("批量连接（%d）", len(pending)), a.connectSelectedOnboardingAgents).Disabled(waitingRuntime || s.Busy || s.Loading)
			default:
				kitui.PrimaryButton(c, tok, "下一步：记忆提炼", func() {
					a.onboarding.Step = onboardingStepGeneration
				}).Disabled(waitingRuntime)
			}
		} else {
			switch {
			case chainBusy:
				kitui.OutlineButton(c, tok, "停止验证", nil, a.resetOnboardingChain)
			case activated:
				kitui.PrimaryButton(c, tok, "完成进入 Memlane", a.finishOnboarding).Disabled(waitingRuntime)
			default:
				kitui.OutlineButton(c, tok, "稍后配置，先进入", nil, a.deferOnboarding).Disabled(waitingRuntime)
				cta := ternary(ob.ChainPhase == chainFailed, "重新验证并启用", "验证并启用")
				kitui.PrimaryButton(c, tok, cta, a.startOnboardingVerifyAndActivate).Disabled(waitingRuntime || !s.generationReady() || s.Busy)
			}
		}
	})
}

func (a *Controller) initialSetupShell(c *ui.Context) {
	tok := a.tokens()
	step := a.onboardingStep()
	waitingRuntime := a.onboardingNeedsRuntime()
	if !waitingRuntime && !a.integrations.Loaded && !a.integrations.Loading && a.config.ProjectControl != nil {
		a.RefreshIntegrations()
	}
	ui.Column(c.Key("onboarding-shell")).Fill().Background(tok.Bg).Children(func() {
		a.onboardingHeader(c, tok, step, waitingRuntime)
		ui.Scroll(c.Key("onboarding-body")).Grow(1).MinHeight(0).FillWidth().TrackScroll(&a.onboarding.Scroll).
			Background(tok.Bg).Children(func() {
			ui.Column(c.Key("onboarding-center")).FillWidth().AlignItems(ui.Center).
				Padding(kitui.Sp10, kitui.Sp8, kitui.Sp8, kitui.Sp8).Children(func() {
				ui.Column(c.Key("onboarding-col")).FillWidth().MaxWidth(onboardingColWidth).Children(func() {
					switch {
					case waitingRuntime:
						a.onboardingRuntimePane(c, tok)
					case step == onboardingStepConnect:
						a.onboardingStepConnectBody(c, tok)
					default:
						a.onboardingStepGenerationBody(c, tok)
					}
				})
			})
		})
		a.onboardingFooter(c, tok, step, waitingRuntime)
	})
}

// --- First memory guide ---

func (a *Controller) restoreFirstMemoryGuide() {
	g := firstMemoryGuide{}
	if first := a.config.FirstInstall; first != nil {
		g.path, g.store = a.config.ConfigFile, first.StoreID
		g.since, _ = bootstrap.FirstMemoryGuideSince(g.path)
	}
	a.firstMemory = g
}

func (a *Controller) activeFirstMemoryGuide() bool {
	g, cfg := &a.firstMemory, a.config
	return !g.since.IsZero() && cfg.FirstInstall != nil && g.store == cfg.FirstInstall.StoreID && g.path == cfg.ConfigFile
}

func (a *Controller) pollFirstMemory(c *ui.Context) {
	g := &a.firstMemory
	id, epoch := a.cachedBaseReadingIdentity(), a.authEpoch()
	p := g.probe
	if p == nil || p.identity != id || p.authEpoch != epoch {
		p = &firstMemoryProbe{identity: id, authEpoch: epoch}
		g.probe, g.message = p, ""
	}
	if a.windowIsHidden() || a.windowIsInactive() || !a.canDispatch() {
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
		c.After(until)
		return
	}
	p.loading = true
	since := g.since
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
			if a.authEpoch() != epoch || a.cachedBaseReadingIdentity() != id || !a.activeFirstMemoryGuide() ||
				a.config.ProjectControl == nil || *a.config.ProjectControl != control.Config {
				a.firstMemory.probe = nil
				return
			}
			p.progress, p.failed, p.next = result, err != nil, time.Now().Add(5*time.Second)
			if err == nil && result.State == "ready" {
				if !a.guideProjectAvailable(result) {
					a.RefreshProjectDirectory()
				}
				p.next = time.Now().Add(30 * time.Second)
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
