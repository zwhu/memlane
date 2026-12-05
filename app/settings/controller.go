package settings

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	fsCaption   = kitui.FSCaption
	fsFootnote  = kitui.FSFootnote
	fsBody      = kitui.FSBody
	fsReading   = kitui.FSReading
	fsHeading   = kitui.FSHeading
	fsTitle     = kitui.FSTitle
	sp1         = kitui.Sp1
	sp2         = kitui.Sp2
	sp3         = kitui.Sp3
	sp4         = kitui.Sp4
	sp5         = kitui.Sp5
	sp6         = kitui.Sp6
	sp8         = kitui.Sp8
	sp10        = kitui.Sp10
	radius      = kitui.Radius
	radiusSmall = kitui.RadiusSmall
	radiusMenu  = kitui.RadiusMenu
	listHeaderH = kitui.ListHeaderH
)

type Item = api.Item
type activityRow = api.ActivityRow
type overviewEvent = api.ActivityEvent

func aggregateActivity(rows []activityRow, projects []Project) []overviewEvent {
	names := make(map[string]string, len(projects))
	for _, p := range projects {
		names[p.Dataset] = p.Name
	}
	return api.AggregateActivity(rows, names)
}

// Host supplies the desktop-owned services used by Settings.
type Host struct {
	Dispatcher              shell.Dispatcher
	DispatchReady           func() bool
	Router                  shell.Router
	Session                 shell.SessionFence
	Theme                   shell.ThemeProvider
	HTTP                    *http.Client
	RuntimeAssets           fs.FS
	BrandMark               ui.ImageSource
	WindowHidden            func() bool
	WindowInactive          func() bool
	OverviewPending         func() bool
	ConfigChanged           func(Config)
	RuntimeConfigLoaded     func(Config)
	RuntimeReady            func()
	ProjectsChanged         func(previous, current Config)
	CurrentProject          func() (Project, bool)
	EditProject             func(projectID string)
	OpenProjectManagement   func(projectID string)
	BaseReadingIdentity     func() string
	ReadingPolicyChanged    func(revision string)
	InvalidateDataset       func(datasetID string)
	KnowledgeCatalogChanged func(projectID, datasetID, version string)
	ReloadGraphAssets       func(dir string)
	RefreshGraph            func()
	IndexProjectCode        func(Project)
	ProjectCodeBusy         func() bool
	ProjectCodeStatus       func(busy bool, status, problem string)
	ChooseProjectFolder     func() (string, error)
	ChooseDiagnosticPath    func() (string, error)
	OpenExistingAgent       func(string) error
	OpenExternalURL         func(string) error
	Appearance              func() string
	SetAppearance           func(string)
	KeepAliveOnQuit         func() bool
	SetKeepAliveOnQuit      func(bool)
	RefreshOpenAtLogin      func()
	OpenAtLogin             func() bool
	SetOpenAtLogin          func(bool) error
	ToggleOpenAtLogin       func(bool)
	OpenAtLoginError        func() string
	RenderVersionUpdate     func(*ui.Context)
	RenderServiceOverview   func(*ui.Context)
	ServiceConnected        func() bool
}

// Controller owns the settings and first-install state for one desktop window.
type Controller struct {
	host                Host
	config              Config
	client              Client
	dispatch            func(func())
	baseReadingIdentity string
	fallbackTokens      *kitui.Tokens

	environment                 EnvironmentSetupState
	initialSetup                bool
	onboarding                  onboardingState
	firstMemory                 firstMemoryGuide
	onboardingConnection        onboardingConnectionState
	onboardingGeneration        onboardingGenerationState
	setupDeferredMode           bool
	setupDeferredToastDismissed bool
	integrations                IntegrationState
	access                      ProjectAccessState
	toolGraph                   toolGraphUIState
	poseEnter                   kitui.PoseTracker
	commonAccessScroll          ui.ScrollState
	monitor                     ServiceMonitorState
	loginError                  string
	trayCache                   trayFlyoutCache
	codeBusy                    bool

	detectLocalHosts              func(bootstrap.HostDetectOptions) []bootstrap.DetectedHost
	prepareAndStartFirstRuntime   func(context.Context, Config, EnvironmentSetupState) (bootstrap.FirstRuntime, error)
	activateFirstRuntime          func(context.Context, bootstrap.FirstRuntime, bootstrap.FirstGenerationReference, string, int64) error
	firstInitComplete             func(string) (bool, error)
	inspectOwnerRuntimeStatusHook func(context.Context, string, string) (bootstrap.OwnerRuntimeStatus, error)
	restartStaleRuntimeOwnerHook  func(context.Context, bootstrap.FirstRuntime, string) error
	inspectLocalRuntime           func(context.Context, string, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error)
}

func New(c Config, err error, host Host) *Controller {
	a := &Controller{host: host, config: c, client: Client{Config: c, HTTP: host.HTTP}, fallbackTokens: kitui.LightTokens(), monitor: ServiceMonitorState{EngineStatus: "尚未检查", CompletionStatus: "尚未检查"}}
	if host.Dispatcher != nil {
		a.dispatch = host.Dispatcher.Dispatch
	}
	a.refreshBaseIdentity()
	if c.GenerationSetupOnly {
		a.access.SettingsSection = "Agent 连接"
	}
	if err != nil {
		a.initialSetup = c.ConfigFile == "" || (c.FirstInstallDefault && errors.Is(err, os.ErrNotExist))
	}
	if err == nil && c.FirstInstall != nil {
		complete, stateError := bootstrap.FirstInitializationComplete(c.ConfigFile)
		a.initialSetup = !complete
		a.restoreFirstMemoryGuide()
		if stateError != nil {
			a.environment.Error = bootstrap.RedactInstallerText(stateError.Error())
		}
		if !complete {
			if deferred, deferErr := bootstrap.FirstSetupDeferred(c.ConfigFile); deferErr != nil {
				a.environment.Error = bootstrap.RedactInstallerText(deferErr.Error())
			} else if deferred {
				a.initialSetup, a.setupDeferredMode = false, true
			}
		}
		if a.initialSetup {
			state, stepError := bootstrap.ReadFirstWizardState(c.ConfigFile)
			a.environment.InitialStep = state.Step
			if stepError != nil && a.environment.Error == "" {
				a.environment.Error = bootstrap.RedactInstallerText(stepError.Error())
			}
		}
	}
	if a.initialSetup && a.environment.InitialStep == 0 {
		a.environment.InitialStep = 2
	}
	return a
}

func (a *Controller) canDispatch() bool {
	return a.dispatch != nil && (a.host.DispatchReady == nil || a.host.DispatchReady())
}

func (a *Controller) UseTransport(config Config, http *http.Client) {
	changed := a.client.Config.ServiceURL != config.ServiceURL || a.client.Config.TokenFile != config.TokenFile
	a.config, a.client.Config, a.client.HTTP = config, config, http
	if changed {
		a.refreshBaseIdentity()
	}
}

func (a *Controller) ProjectAccessState() *ProjectAccessState   { return &a.access }
func (a *Controller) ServiceMonitorState() *ServiceMonitorState { return &a.monitor }
func (a *Controller) IntegrationState() *IntegrationState       { return &a.integrations }
func (a *Controller) EnvironmentState() *EnvironmentSetupState  { return &a.environment }
func (a *Controller) SetupDeferred() bool                       { return a.setupDeferredMode }
func (a *Controller) ToolGraphOpen() bool                       { return a.toolGraph.Open }
func (a *Controller) TraySummaryComputations() uint64           { return a.trayCache.summaryComputations }
func (a *Controller) ResetTraySummaryCache()                    { a.trayCache = trayFlyoutCache{} }
func (a *Controller) SetInitialSetupForHost(initial bool)       { a.initialSetup = initial }
func (a *Controller) CurrentConfig() Config                     { return a.config }
func (a *Controller) UseFirstGenerationView() bool              { return a.config.GenerationSetupOnly && !a.setupDeferredMode }
func (a *Controller) InitialSetup() bool                        { return a.initialSetup }
func (a *Controller) SetupOnlyRuntime() bool                    { return a.isSetupOnlyRuntime() }
func (a *Controller) SetSection(section string)                 { a.access.SettingsSection = section }
func (a *Controller) ViewGlobal(c *ui.Context)                  { a.globalSettingsPage(c) }
func (a *Controller) ViewCommonPermissions(c *ui.Context)       { a.commonDatasetSettings(c) }
func (a *Controller) ViewDeferredBanner(c *ui.Context)          { a.setupDeferredGenerationBanner(c, true) }
func (a *Controller) ViewFirstGeneration(c *ui.Context)         { a.generationSetupPage(c) }
func (a *Controller) OnboardingShortcuts(c *ui.Context)         { a.onboardingShortcuts(c) }
func (a *Controller) RefreshServiceMonitor()                    { a.refreshServiceMonitor() }
func (a *Controller) EnableServicePolling(enabled bool)         { a.monitor.PollEnabled = enabled }
func (a *Controller) health()                                   { a.refreshServiceMonitor() }

func (a *Controller) ViewOnboarding(c *ui.Context) {
	if a.host.Theme != nil && a.host.Theme.ReduceMotion() {
		c.DisableAnimations()
	}
	a.initialSetupShell(c)
}

func (a *Controller) ViewProject(c *ui.Context, projectID string) {
	a.access.OpenProject = projectID
	a.projectSettingsPage(c)
}

func (a *Controller) ViewDialogs(c *ui.Context) {
	a.toolGraphDialog(c)
	a.projectRemoveModal(c)
}

func (a *Controller) tokens() *kitui.Tokens {
	if a.host.Theme != nil {
		return a.host.Theme.Tokens()
	}
	return a.fallbackTokens
}

func (a *Controller) windowIsHidden() bool           { return a.host.WindowHidden != nil && a.host.WindowHidden() }
func (a *Controller) windowIsInactive() bool         { return a.host.WindowInactive != nil && a.host.WindowInactive() }
func (a *Controller) coldStartOverviewPending() bool { return a.host.OverviewPending != nil && a.host.OverviewPending() }

func (a *Controller) setConfig(config Config) {
	changed := a.client.Config.ServiceURL != config.ServiceURL || a.client.Config.TokenFile != config.TokenFile
	a.config, a.client.Config = config, config
	if changed {
		a.refreshBaseIdentity()
	}
	if a.host.ConfigChanged != nil {
		a.host.ConfigChanged(config)
	}
}

func (a *Controller) loadRuntimeConfig(config Config) {
	a.setConfig(config)
	a.restoreFirstMemoryGuide()
	if a.host.RuntimeConfigLoaded != nil {
		a.host.RuntimeConfigLoaded(config)
	}
}

func (a *Controller) Start() {
	if a.initialSetup {
		if a.onboardingPage() == onboardingDone {
			return
		}
		a.refreshLocalHosts()
		if a.config.FirstInstall != nil {
			a.InspectOwnerRuntimeStatusAsync()
			if a.environment.RuntimeStarted && a.environment.InitialStep == 3 {
				a.refreshWizardIntegrations()
			}
		}
		if !a.environment.RuntimeStarted {
			a.refreshEnvironment()
		}
		return
	}
	if a.config.FirstInstall != nil && !a.environment.RuntimeStarted && !a.environment.OwnerStatusChecked {
		a.InspectOwnerRuntimeStatusAsync()
		return
	}
	if a.config.GenerationSetupOnly && !a.setupDeferredMode {
		a.InspectOwnerRuntimeStatusAsync()
		a.RefreshIntegrations()
		return
	}
	if a.host.RuntimeReady != nil {
		a.host.RuntimeReady()
		return
	}
	a.RefreshProjectDirectory()
	a.RefreshIntegrations()
	a.health()
}

func (a *Controller) navigateOverview() {
	if a.host.Router != nil {
		a.host.Router.NavigateOverview()
	}
}

func (a *Controller) authEpoch() uint64 {
	if a.host.Session == nil {
		return 0
	}
	return a.host.Session.AuthEpoch()
}

func (a *Controller) ClearProjectQueues(dataset string) {
	for key, q := range a.access.Queues {
		i := strings.LastIndexByte(key, '/')
		if dataset != "" && (i < 0 || !api.SameDataset(key[i+1:], dataset)) {
			continue
		}
		resetProjectQueue(q)
	}
}

func (a *Controller) invalidateReading(dataset string) {
	if a.host.InvalidateDataset != nil {
		a.host.InvalidateDataset(dataset)
		return
	}
	a.ClearProjectQueues(dataset)
	if a.host.Session != nil {
		a.host.Session.InvalidateReading()
	}
}

func (a *Controller) setReadingPolicyRevision(revision string) {
	if a.client.PolicyRevision == revision {
		return
	}
	a.client.PolicyRevision = revision
	if a.host.ReadingPolicyChanged != nil {
		a.host.ReadingPolicyChanged(revision)
	} else {
		a.invalidateReading("")
	}
}

func (a *Controller) refreshBaseIdentity() {
	if a.host.BaseReadingIdentity == nil {
		_, a.baseReadingIdentity, _ = readingIdentityPair(a.client)
	}
}

func (a *Controller) cachedBaseReadingIdentity() string {
	if a.host.BaseReadingIdentity != nil {
		return a.host.BaseReadingIdentity()
	}
	return a.baseReadingIdentity
}

func (a *Controller) currentProject() (Project, bool) {
	if a.host.CurrentProject != nil {
		return a.host.CurrentProject()
	}
	return Project{}, false
}

func (a *Controller) handleKnowledgeCatalogVersionChanged(projectID, datasetID, version string) {
	if a.host.KnowledgeCatalogChanged != nil {
		a.host.KnowledgeCatalogChanged(projectID, datasetID, version)
	}
}

func (a *Controller) openProjectCreation(id string) {
	if a.host.EditProject != nil {
		a.host.EditProject(id)
	}
}

func (a *Controller) openSettingsFromDeferredBanner() {
	a.SetSection("记忆提炼")
	a.access.OpenProject = ""
	if a.host.Router != nil {
		a.host.Router.NavigateSettings("记忆提炼")
	}
}

func (a *Controller) AppearancePreference() string {
	if a.host.Appearance != nil {
		return a.host.Appearance()
	}
	return "system"
}

func (a *Controller) setAppearancePreference(mode string) {
	if a.host.SetAppearance != nil {
		a.host.SetAppearance(mode)
	}
}

func (a *Controller) KeepAliveOnQuit() bool {
	return a.host.KeepAliveOnQuit == nil || a.host.KeepAliveOnQuit()
}

func (a *Controller) SetKeepAliveOnQuit(keep bool) {
	if a.host.SetKeepAliveOnQuit != nil {
		a.host.SetKeepAliveOnQuit(keep)
	}
}

func (a *Controller) OpenAtLogin() bool {
	return a.host.OpenAtLogin != nil && a.host.OpenAtLogin()
}

func (a *Controller) ToggleOpenAtLogin(open bool) {
	if a.host.ToggleOpenAtLogin != nil {
		a.host.ToggleOpenAtLogin(open)
		return
	}
	if a.host.SetOpenAtLogin != nil {
		a.loginError = ""
		if err := a.host.SetOpenAtLogin(open); err != nil {
			a.loginError = "无法更新登录启动设置：" + err.Error()
		}
	}
}

func (a *Controller) RefreshOnFocus(inSettings bool) {
	if a.environment.RuntimeStarted || (!a.initialSetup && inSettings) {
		a.RefreshIntegrations()
	}
	if a.initialSetup {
		a.refreshLocalHosts()
		a.InspectOwnerRuntimeStatusAsync()
		a.refreshEnvironmentAfterFocus()
		return
	}
	if a.shouldInspectDailyRuntimeOwner() {
		a.InspectOwnerRuntimeStatusAsync()
	}
	if inSettings && a.access.SettingsSection == "服务" {
		a.refreshEnvironmentAfterFocus()
	}
}

func (a *Controller) ViewRuntimeAlerts(c *ui.Context) {
	if a.environment.staleRuntimeOwner() || a.canRetryDailyRuntimeStartup() {
		ui.Column(c).FillWidth().Shrink(0).Margin(0, 0, sp3, 0).Children(func() {
			a.staleDaemonBanner(c)
			a.dailyRuntimeStartupError(c)
		})
	}
}

func (a *Controller) ViewDeferredToast(c *ui.Context, inSettings bool) {
	if a.showSetupDeferredToast(inSettings) {
		a.setupDeferredToast(c)
	}
}

func (a *Controller) RefreshVisibleStatus(now time.Time) {
	if a.windowIsHidden() || a.windowIsInactive() || a.initialSetup || a.UseFirstGenerationView() {
		return
	}
	if !now.Before(a.access.Next) {
		a.RefreshProjectDirectory()
	}
	a.refreshGenerationHandoffIfDue(now)
	a.refreshCurrentProjectQueueIfDue(now)
	a.RefreshSidebarQueueIfDue(now)
	a.RefreshServiceMonitorIfDue(now)
}

func (a *Controller) refreshCurrentProjectQueueIfDue(now time.Time) {
	if a.windowIsInactive() || a.windowIsHidden() || a.coldStartOverviewPending() || !a.canDispatch() || !a.access.Loaded || a.access.Busy {
		return
	}
	p, ok := a.activeAccessProject()
	if !ok {
		return
	}
	if q := a.ProjectQueue(p); !q.Loading && !a.access.Busy && (!q.Loaded || !now.Before(q.Next)) {
		a.LoadProjectQueue(q, p)
	}
}

func (a *Controller) activeAccessProject() (AccessProject, bool) {
	targetID, targetDataset := a.access.OpenProject, ""
	if targetID == "" {
		if p, ok := a.currentProject(); ok {
			targetID, targetDataset = p.ID, p.Dataset
		}
	}
	if targetID == "" && targetDataset == "" {
		return AccessProject{}, false
	}
	for _, p := range a.access.Directory.Projects {
		if targetID != "" && p.ID == targetID {
			return p, true
		}
	}
	if targetDataset != "" {
		for _, p := range a.access.Directory.Projects {
			if p.Dataset == targetDataset {
				return p, true
			}
		}
	}
	return AccessProject{}, false
}

// ProjectLabels disambiguates colliding project names using shortest unique path suffixes.
func ProjectLabels(projects []Project) []string {
	labels, used := make([]string, len(projects)), map[string]bool{"全部项目": true}
	for i, p := range projects {
		label, dup := p.Name, 0
		for _, other := range projects {
			if other.Name == p.Name {
				dup++
			}
		}
		if dup > 1 || used[label] {
			parts, ctx := strings.Split(filepath.Dir(filepath.Clean(p.Path)), string(filepath.Separator)), "未关联路径"
			if p.Path != "" {
				for n := 1; n <= len(parts); n++ {
					ctx = filepath.Join(parts[len(parts)-n:]...)
					unique := true
					for j, other := range projects {
						if j == i || other.Name != p.Name {
							continue
						}
						op := strings.Split(filepath.Dir(filepath.Clean(other.Path)), string(filepath.Separator))
						if ctx == filepath.Join(op[max(0, len(op)-n):]...) {
							unique = false
							break
						}
					}
					if unique {
						break
					}
				}
			}
			label += " · " + ctx
		}
		for used[label] {
			label += " · " + strconv.Itoa(i+1)
		}
		labels[i], used[label] = label, true
	}
	return labels
}
