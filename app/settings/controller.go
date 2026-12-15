package settings

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// Host supplies the desktop-owned services used by Settings.
type Host struct {
	Shell                   shell.Context
	HTTP                    *http.Client
	Prefs                   shell.DesktopPreferences
	RuntimeAssets           fs.FS
	BrandMark               ui.ImageSource
	OverviewPending         func() bool
	ConfigChanged           func(Config)
	RuntimeConfigLoaded     func(Config)
	RuntimeReady            func()
	ProjectsChanged         func(previous, current Config)
	EditProject                func(projectID string)
	OpenProjectManagement      func(projectID string)
	OpenProjectRawWithReadPath func(projectID, readPath string)
	BaseReadingIdentity     func() string
	ReadingPolicyChanged    func(revision string)
	InvalidateDataset       func(datasetID string)
	KnowledgeCatalogChanged func(projectID, datasetID, version string)
	ChooseProjectFolder     func() (string, error)
	OpenExternalURL         func(string) error
	RenderVersionUpdate     func(*ui.Context)
	OnboardingExited        func(triggerCoach bool)
	ReplayCoachMarks        func()
	TotalKnowledgeCount     func() int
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
	starterHidden      bool
	coachMarksDone     bool
	sawOnboarding      bool
	integrations       IntegrationState
	access             ProjectAccessState
	commonAccessScroll ui.ScrollState
	monitor            ServiceMonitorState
	trayCache          trayFlyoutCache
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
		a.sawOnboarding = a.initialSetup
	} else if c.FirstInstall != nil {
		complete, _ := bootstrap.FirstInitializationComplete(c.ConfigFile)
		a.initialSetup = !complete
		a.sawOnboarding = a.initialSetup
		a.restoreFirstMemoryGuide()
		if hidden, hErr := bootstrap.StarterChecklistHidden(c.ConfigFile); hErr == nil {
			a.starterHidden = hidden
		}
		if done, cErr := bootstrap.CoachMarksDone(c.ConfigFile); cErr == nil {
			a.coachMarksDone = done
		}
		if !complete {
			if deferred, deferErr := bootstrap.FirstSetupDeferred(c.ConfigFile); deferErr == nil && deferred {
				a.initialSetup, a.setupDeferredMode = false, true
			}
		}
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
func (a *Controller) TraySummaryComputations() uint64           { return a.trayCache.summaryComputations }
func (a *Controller) ResetTraySummaryCache()                    { a.trayCache = trayFlyoutCache{} }
func (a *Controller) SetInitialSetupForHost(initial bool)       { a.initialSetup = initial }
func (a *Controller) CurrentConfig() Config                     { return a.config }
func (a *Controller) UseFirstGenerationView() bool {
	return a.config.GenerationSetupOnly && !a.setupDeferredMode
}
func (a *Controller) InitialSetup() bool     { return a.initialSetup }
func (a *Controller) SetupOnlyRuntime() bool { return a.config.GenerationSetupOnly }

// LocalRuntimeStarting reports whether the managed local runtime is currently
// being inspected or auto-started before initial directory hydration finishes.
func (a *Controller) LocalRuntimeStarting() bool {
	return a.environment.Busy || (a.environment.Loading && !a.environment.OwnerStatusChecked)
}

// HasPendingUserWork reports whether the user has an active setup flow,
// unsaved settings draft, or in-flight mutation/validation that should block
// automatic app relaunch on disk binary updates.
func (a *Controller) HasPendingUserWork() bool {
	if a == nil {
		return false
	}
	if a.initialSetup || a.UseFirstGenerationView() || a.onboarding.Apply.Running || a.onboarding.ProcSheetOpen {
		return true
	}
	if a.environment.Busy || a.access.Busy || a.access.RemoveOpen || a.access.RemoveBusy {
		return true
	}
	for _, st := range a.access.HistoryImports {
		if st != nil && (st.Scanning || st.Importing) {
			return true
		}
	}
	s := &a.integrations
	if s.Busy || s.GenerationAgentApply || s.GenerationProviderDialog || s.DeleteOpen || s.AgentModelPicker.ID != "" {
		return true
	}
	if s.ValidationOperation != "" && generationValidationActive(s.Validation) {
		return true
	}
	if s.Editor && s.Saved != nil && !s.cleanSaved() {
		return true
	}
	return false
}
func (a *Controller) SetSection(section string)           { a.access.SettingsSection = section }
func (a *Controller) ViewGlobal(c *ui.Context)            { a.globalSettingsPage(c) }
func (a *Controller) ViewCommonPermissions(c *ui.Context) { a.commonDatasetSettings(c) }
func (a *Controller) ViewDeferredBanner(*ui.Context)      {}
func (a *Controller) ViewRuntimeAlerts(*ui.Context)       {}
func (a *Controller) ViewDeferredToast(*ui.Context, bool) {}
func (a *Controller) OnboardingShortcuts(c *ui.Context)   { a.onboardingShortcuts(c) }
func (a *Controller) ViewFirstGeneration(c *ui.Context)   { a.generationSetupPage(c) }
func (a *Controller) RefreshServiceMonitor()              { a.PollServiceMonitor(true) }
func (a *Controller) EnableServicePolling(enabled bool)   { a.monitor.PollEnabled = enabled }
func (a *Controller) ViewProject(c *ui.Context, id string) {
	a.access.OpenProject = id
	a.projectSettingsPage(c)
}
func (a *Controller) ViewDialogs(c *ui.Context) { a.projectRemoveModal(c) }
func (a *Controller) ViewOnboarding(c *ui.Context) {
	if a.host.Shell.ReduceMotion() {
		c.DisableAnimations()
	}
	a.initialSetupShell(c)
}

func (a *Controller) tokens() *kitui.Tokens {
	if tok := a.host.Shell.Tokens(); tok != nil {
		return tok
	}
	return a.fallbackTokens
}
func (a *Controller) windowIsHidden() bool   { return a.host.Shell.WindowHidden() }
func (a *Controller) windowIsInactive() bool { return a.host.Shell.WindowInactive() }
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
		if a.onboardingNeedsRuntime() {
			if !a.environment.Busy && !a.environment.AutoStartAttempted {
				a.ensureLocalRuntimeStarted()
			}
			return
		}
		if a.config.ProjectControl != nil {
			a.RefreshIntegrations()
		}
		return
	}
	if a.UseFirstGenerationView() {
		a.RefreshIntegrations()
		return
	}
	if a.host.RuntimeReady != nil {
		a.host.RuntimeReady()
		return
	}
	a.RefreshProjectDirectory()
	a.RefreshIntegrations()
	a.RefreshServiceMonitor()
}

func (a *Controller) navigateOverview() {
	if a.host.Shell.Router != nil {
		a.host.Shell.Router.NavigateOverview()
	}
}
func (a *Controller) authEpoch() uint64 {
	if a.host.Shell.Fence != nil {
		return a.host.Shell.Fence.AuthEpoch()
	}
	return 0
}
func (a *Controller) ClearProjectQueues(dataset string) {
	for key, q := range a.access.Queues {
		if i := strings.LastIndexByte(key, '/'); dataset == "" || (i >= 0 && api.SameDataset(key[i+1:], dataset)) {
			resetProjectQueue(q)
		}
	}
	for id, st := range a.access.HistoryImports {
		if st == nil {
			delete(a.access.HistoryImports, id)
			continue
		}
		if dataset == "" || api.SameDataset(st.DatasetID, dataset) {
			st.stopPoll()
			st.RequestSeq++
			delete(a.access.HistoryImports, id)
		}
	}
	for id, st := range a.access.DocReads {
		if st == nil || dataset == "" || api.SameDataset(st.DatasetID, dataset) {
			if st != nil {
				st.LoadSeq++
				st.EnrichSeq++
			}
			delete(a.access.DocReads, id)
		}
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
func (a *Controller) KeepAliveOnQuit() bool {
	return a.host.Prefs == nil || a.host.Prefs.KeepAliveOnQuit()
}
func (a *Controller) OpenAtLogin() bool { return a.host.Prefs != nil && a.host.Prefs.OpenAtLogin() }

func (a *Controller) RefreshOnFocus(inSettings bool) {
	if a.environment.RuntimeStarted || (!a.initialSetup && inSettings) {
		a.RefreshIntegrations()
	}
}

func (a *Controller) RefreshVisibleStatus(now time.Time) {
	if a.windowIsHidden() || a.windowIsInactive() || a.initialSetup || a.UseFirstGenerationView() {
		return
	}
	if !now.Before(a.access.Next) {
		a.RefreshProjectDirectory()
	}
	if !a.coldStartOverviewPending() && a.canDispatch() && a.access.Loaded && !a.access.Busy {
		if p, ok := a.activeAccessProject(); ok {
			if q := a.ProjectQueue(p); !q.Loading && (!q.Loaded || !now.Before(q.Next)) {
				a.LoadProjectQueue(q, p)
			}
		}
	}
	a.RefreshSidebarQueueIfDue(now)
	a.RefreshServiceMonitorIfDue(now)
}

func (a *Controller) activeAccessProject() (AccessProject, bool) {
	targetID, targetDataset := a.access.OpenProject, ""
	if targetID == "" {
		if ref, ok := a.host.Shell.ActiveProject(); ok {
			targetID, targetDataset = ref.ID, ref.DatasetID
		}
	}
	var byDS *AccessProject
	for i := range a.access.Directory.Projects {
		p := a.access.Directory.Projects[i]
		if targetID != "" && p.ID == targetID {
			return p, true
		}
		if byDS == nil && targetDataset != "" && p.Dataset == targetDataset {
			byDS = &a.access.Directory.Projects[i]
		}
	}
	if byDS != nil {
		return *byDS, true
	}
	return AccessProject{}, false
}

// ProjectLabels disambiguates colliding project names using shortest unique path suffixes.
func ProjectLabels(projects []Project) []string {
	counts, labels, used := make(map[string]int, len(projects)), make([]string, len(projects)), map[string]bool{"全部项目": true}
	for _, p := range projects {
		counts[p.Name]++
	}
	pathParts := func(path string) []string {
		return strings.Split(filepath.Dir(filepath.Clean(path)), string(filepath.Separator))
	}
	for i, p := range projects {
		label := p.Name
		if counts[p.Name] > 1 || used[label] {
			ctx := "未关联路径"
			if p.Path != "" {
				parts := pathParts(p.Path)
				for n := 1; n <= len(parts); n++ {
					ctx = filepath.Join(parts[len(parts)-n:]...)
					if !slices.ContainsFunc(projects, func(o Project) bool {
						op := pathParts(o.Path)
						return o != p && o.Name == p.Name && ctx == filepath.Join(op[max(0, len(op)-n):]...)
					}) {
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
