package settings

import (
	"errors"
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
	Shell                   shell.Context
	HTTP                    *http.Client
	Prefs                   shell.DesktopPreferences
	OverviewPending         func() bool
	ConfigChanged           func(Config)
	RuntimeReady            func()
	ProjectsChanged         func(previous, current Config)
	EditProject             func(projectID string)
	OpenProjectManagement   func(projectID string)
	BaseReadingIdentity     func() string
	ReadingPolicyChanged    func(revision string)
	InvalidateDataset       func(datasetID string)
	KnowledgeCatalogChanged func(projectID, datasetID, version string)
	RefreshGraph            func()
	ChooseProjectFolder     func() (string, error)
	OpenExternalURL         func(string) error
	RenderVersionUpdate     func(*ui.Context)
	RenderServiceOverview   func(*ui.Context)
}

// Controller owns the settings and first-install state for one desktop window.
type Controller struct {
	host                Host
	config              Config
	client              Client
	dispatch            func(func())
	baseReadingIdentity string
	fallbackTokens      *kitui.Tokens

	environment        EnvironmentSetupState
	initialSetup       bool
	onboarding         onboardingState
	firstMemory        firstMemoryGuide
	setupDeferredMode  bool
	integrations       IntegrationState
	access             ProjectAccessState
	toolGraph          toolGraphUIState
	poseEnter          kitui.PoseTracker
	commonAccessScroll ui.ScrollState
	monitor            ServiceMonitorState
	loginError         string
	trayCache          trayFlyoutCache
	codeBusy           bool
}

func New(c Config, err error, host Host) *Controller {
	a := &Controller{host: host, config: c, client: Client{Config: c, HTTP: host.HTTP}, fallbackTokens: kitui.LightTokens(), monitor: ServiceMonitorState{EngineStatus: "尚未检查", CompletionStatus: "尚未检查"}}
	if host.Shell.Dispatcher != nil {
		a.dispatch = host.Shell.Dispatcher.Dispatch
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
	return a.dispatch != nil && (a.host.Shell.Window == nil || a.host.Shell.Window.CanDispatch())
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
func (a *Controller) SetupDeferred() bool                       { return a.setupDeferredMode }
func (a *Controller) ToolGraphOpen() bool                       { return a.toolGraph.Open }
func (a *Controller) TraySummaryComputations() uint64           { return a.trayCache.summaryComputations }
func (a *Controller) ResetTraySummaryCache()                    { a.trayCache = trayFlyoutCache{} }
func (a *Controller) SetInitialSetupForHost(initial bool)       { a.initialSetup = initial }
func (a *Controller) CurrentConfig() Config                     { return a.config }
func (a *Controller) UseFirstGenerationView() bool {
	return a.config.GenerationSetupOnly && !a.setupDeferredMode
}
func (a *Controller) InitialSetup() bool                  { return a.initialSetup }
func (a *Controller) SetupOnlyRuntime() bool              { return a.isSetupOnlyRuntime() }
func (a *Controller) SetSection(section string)           { a.access.SettingsSection = section }
func (a *Controller) ViewGlobal(c *ui.Context)            { a.globalSettingsPage(c) }
func (a *Controller) ViewCommonPermissions(c *ui.Context) { a.commonDatasetSettings(c) }
func (a *Controller) ViewDeferredBanner(c *ui.Context)    {}
func (a *Controller) ViewFirstGeneration(c *ui.Context)   { a.generationSetupPage(c) }
func (a *Controller) OnboardingShortcuts(c *ui.Context)   { a.onboardingShortcuts(c) }
func (a *Controller) RefreshServiceMonitor()              { a.refreshServiceMonitor() }
func (a *Controller) EnableServicePolling(enabled bool)   { a.monitor.PollEnabled = enabled }
func (a *Controller) health()                             { a.refreshServiceMonitor() }

func (a *Controller) ViewOnboarding(c *ui.Context) {
	if a.host.Shell.ReduceMotion() {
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
	if tok := a.host.Shell.Tokens(); tok != nil {
		return tok
	}
	return a.fallbackTokens
}

func (a *Controller) windowIsHidden() bool {
	return a.host.Shell.WindowHidden()
}
func (a *Controller) windowIsInactive() bool {
	return a.host.Shell.WindowInactive()
}
func (a *Controller) coldStartOverviewPending() bool {
	return a.host.OverviewPending != nil && a.host.OverviewPending()
}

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

func (a *Controller) Start() {
	if a.initialSetup {
		if a.config.ProjectControl != nil {
			a.RefreshIntegrations()
		}
		return
	}
	if a.config.GenerationSetupOnly && !a.setupDeferredMode {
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
	if a.host.Shell.Router != nil {
		a.host.Shell.Router.NavigateOverview()
	}
}

func (a *Controller) authEpoch() uint64 {
	if a.host.Shell.Fence == nil {
		return 0
	}
	return a.host.Shell.Fence.AuthEpoch()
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
	if a.host.Shell.Fence != nil {
		a.host.Shell.Fence.InvalidateReading()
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
	if ref, ok := a.host.Shell.ActiveProject(); ok {
		return Project{ID: ref.ID, Name: ref.Name, Path: ref.Path, Dataset: ref.DatasetID}, true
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
	if a.host.Shell.Router != nil {
		a.host.Shell.Router.NavigateSettings("记忆提炼")
	}
}

func (a *Controller) AppearancePreference() string {
	if a.host.Prefs != nil {
		return a.host.Prefs.Appearance()
	}
	return "system"
}

func (a *Controller) setAppearancePreference(mode string) {
	if a.host.Prefs != nil {
		a.host.Prefs.SetAppearance(mode)
	}
}

func (a *Controller) KeepAliveOnQuit() bool {
	return a.host.Prefs == nil || a.host.Prefs.KeepAliveOnQuit()
}

func (a *Controller) SetKeepAliveOnQuit(keep bool) {
	if a.host.Prefs != nil {
		a.host.Prefs.SetKeepAliveOnQuit(keep)
	}
}

func (a *Controller) OpenAtLogin() bool {
	return a.host.Prefs != nil && a.host.Prefs.OpenAtLogin()
}

func (a *Controller) ToggleOpenAtLogin(open bool) {
	if a.host.Prefs != nil {
		a.host.Prefs.ToggleOpenAtLogin(open)
	}
}

func (a *Controller) RefreshOnFocus(inSettings bool) {
	if a.environment.RuntimeStarted || (!a.initialSetup && inSettings) {
		a.RefreshIntegrations()
	}
}

func (a *Controller) ViewRuntimeAlerts(*ui.Context) {}

func (a *Controller) ViewDeferredToast(*ui.Context, bool) {}

func (a *Controller) RefreshVisibleStatus(now time.Time) {
	if a.windowIsHidden() || a.windowIsInactive() || a.initialSetup || a.UseFirstGenerationView() {
		return
	}
	if !now.Before(a.access.Next) {
		a.RefreshProjectDirectory()
	}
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
