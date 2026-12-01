package settings

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
)

type EnvironmentSetupState struct {
	PathDialog                              bool
	PathDraft                               environmentPathDraft
	CopiedPath                              string
	Loaded, Loading, Busy, Details, Manual  bool
	Plan                                    bootstrap.Plan
	Error, Message                          string
	Python, UV, Source, Archive, ModelCache string
	Plugin                                  string
	SelectionLoaded                         bool
	Generation                              uint64
	Cancel                                  context.CancelFunc
	InitialStep                             int
	Exporting                               bool
	RuntimeStarted                          bool
	RuntimeStartError                       string
	AutoRuntimeAttempted                    bool
	RuntimeState                            string
	lockedRuntimeFailure                    bool
	nextRuntimeCheck                        time.Time
	refreshOnReturn                         bool
	startAfterExternalInstall               bool
	installOption                           installOption
	RuntimeStage                            string
	OnboardingRuntimeFailed                 bool
	onboardingStartRequested                bool
	OnboardingLogOpen                       bool
	OnboardingLog                           []onboardingLogLine
	onboardingLogScroll                     ui.ScrollState
	RuntimePreparation                      bootstrap.FirstRuntime

	Hosts                                     []bootstrap.DetectedHost
	HostsLoaded, HostsLoading                 bool
	HostDetectGen                             uint64
	SelectedAgents                            []string
	SelectedAgentsExplicit                    bool
	selectedAgentsSaving, selectedAgentsDirty bool
	pinnedPreviewRequested                    map[string]pinnedPreviewVersion
	OwnerStatus                               *bootstrap.OwnerRuntimeStatus
	OwnerStatusChecked                        bool
	ownerInspecting                           bool
	RestartingStaleDaemon                     bool
	StaleDaemonError                          string
	StaleRescueCopied                         bool
	FastLaneChecked                           bool
}

func loadEnvironmentOptions(config Config, s EnvironmentSetupState) (bootstrap.EnvironmentOptions, error) {
	options := bootstrap.EnvironmentOptions{Root: os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), Python: s.Python, UV: s.UV, Source: s.Source, Archive: s.Archive, ModelCache: s.ModelCache, Plugin: s.Plugin, ProtectedStore: config.OfficialData}
	if !s.SelectionLoaded {
		options.Python, options.Source, options.Archive = config.Python, config.OfficialSource, config.OfficialArchive
		if config.ProjectControl != nil {
			options.Plugin = config.ProjectControl.PluginDir
		}
		if config.ServiceEnvironmentFile != "" {
			// Decode only model selection metadata; never expose the environment or
			// credentials to diagnostics, clipboard or component subprocesses.
			b, err := os.ReadFile(config.ServiceEnvironmentFile)
			if err != nil {
				return options, err
			}
			var fields struct {
				HFHome string `json:"HF_HOME"`
			}
			if err := json.Unmarshal(b, &fields); err != nil {
				return options, err
			}
			options.ModelCache = fields.HFHome
		}
		selection, err := bootstrap.LoadSelections(options.Root, config.ConfigFile)
		if err == nil {
			options.Python, options.UV, options.Source, options.Archive, options.ModelCache = selection.Python, selection.UV, selection.Source, selection.Archive, selection.ModelCache
			if selection.Plugin != "" {
				options.Plugin = selection.Plugin
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return options, err
		}
	}
	if config.OfficialData == "" && config.ConfigFile != "" {
		if _, err := os.Lstat(config.ConfigFile); errors.Is(err, os.ErrNotExist) {
			if err := bootstrap.CheckProspectiveStoreLocation(options.Root, config.ConfigFile); err != nil {
				return options, err
			}
		}
	}
	if options.Root != "" && config.OfficialData != "" {
		root, _ := filepath.Abs(options.Root)
		store, _ := filepath.Abs(config.OfficialData)
		for p := root; ; p = filepath.Dir(p) {
			if p == store {
				return options, errors.New("组件位置不能位于日常记忆库内")
			}
			if p == filepath.Dir(p) {
				break
			}
		}
	}
	return options, nil
}

func (a *Controller) applyEnvironmentOptions(options bootstrap.EnvironmentOptions) {
	s := &a.environment
	if s.SelectionLoaded {
		return
	}
	s.Python, s.UV, s.Source, s.Archive, s.ModelCache = options.Python, options.UV, options.Source, options.Archive, options.ModelCache
	s.Plugin = options.Plugin
	s.SelectionLoaded = true
}

func (a *Controller) refreshEnvironment() {
	a.detectEnvironment(false)
}

func (a *Controller) refreshEnvironmentAfterFocus() {
	s := &a.environment
	if s.Loading || s.Busy {
		s.refreshOnReturn = true
		return
	}
	a.refreshEnvironment()
}

func (a *Controller) refreshPendingEnvironment() bool {
	s := &a.environment
	if !s.refreshOnReturn {
		return false
	}
	s.refreshOnReturn = false
	a.refreshEnvironment()
	return s.Loading
}

func (a *Controller) detectEnvironment(saveSelection bool) {
	s := &a.environment
	if s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Loading, s.Error = true, ""
	s.Generation++
	generation := s.Generation
	config, selection := a.config, *s
	if saveSelection {
		selection.SelectionLoaded = true
	}
	startedWizard := a.initialSetup && s.RuntimeStarted
	checkComplete := a.firstInitComplete
	if checkComplete == nil {
		checkComplete = bootstrap.FirstInitializationComplete
	}
	inspectOwner := a.ownerRuntimeInspector()
	inspect := a.inspectLocalRuntime
	control, hasControl := a.client.controlClient()
	if inspect == nil && !a.initialSetup && config.FirstInstall == nil && hasControl {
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
				return bootstrap.LocalRuntimeStatus{State: "ready"}, nil
			case health.Status == "starting":
				return bootstrap.LocalRuntimeStatus{State: "starting"}, nil
			default:
				return bootstrap.LocalRuntimeStatus{State: "error", Detail: "网关或记忆引擎健康检查未通过"}, nil
			}
		}
	}
	if inspect == nil {
		inspect = func(ctx context.Context, path string, options bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
			executable, err := os.Executable()
			if err != nil {
				return bootstrap.LocalRuntimeStatus{}, err
			}
			return bootstrap.InspectLocalRuntime(ctx, path, executable, a.host.RuntimeAssets, options)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		options, err := loadEnvironmentOptions(config, selection)
		path := config.ConfigFile
		if err == nil && path == "" {
			path, err = bootstrap.DefaultRuntimeConfig()
		}
		if err == nil && saveSelection {
			err = bootstrap.SaveSelections(options, path)
		}
		var status bootstrap.LocalRuntimeStatus
		if err == nil {
			status, err = inspect(ctx, path, options)
		}
		var completed Config
		if err == nil && status.State == "ready" && startedWizard && config.FirstInstall != nil {
			var complete bool
			complete, err = checkComplete(path)
			if err == nil && complete {
				completed, err = LoadConfig(path)
			}
		}
		if err != nil {
			status.State, status.Detail = "error", err.Error()
		}
		var issueOwner *bootstrap.OwnerRuntimeStatus
		checkIssueOwner := err == nil && status.State == "error" && len(status.Plan.Items) == 0 && config.FirstInstall != nil
		if checkIssueOwner {
			if owner, ownerErr := inspectOwner(ctx, path, options.Root); ownerErr == nil {
				issueOwner = &owner
			}
		}
		a.dispatch(func() {
			if s.Generation != generation || config.ConfigFile != a.config.ConfigFile {
				s.Loading = false
				return
			}
			wasMissing := s.localRuntimeState() == "needs_install"
			s.Loading, s.Loaded = false, true
			s.lockedRuntimeFailure = checkIssueOwner && issueOwner != nil
			if checkIssueOwner {
				s.OwnerStatus, s.OwnerStatusChecked = issueOwner, issueOwner != nil
			}
			s.Error = bootstrap.RedactInstallerText(status.Detail)
			s.OnboardingRuntimeFailed = false
			if err == nil {
				a.applyEnvironmentOptions(options)
			}
			if len(status.Plan.Items) > 0 || status.State == "needs_install" || status.State == "ready" && !s.Plan.Complete() {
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
