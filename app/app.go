package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

var ink = lightPalette.Text1
var muted = lightPalette.Text3
var border = lightPalette.Border
var blue = lightPalette.Fill1

type pane struct {
	Items                          []Item
	Selected                       *Item
	Offset                         int
	More, Loaded, Loading, Reading bool
	ReadingSource                  bool
	Error                          string
	Query                          string
	ListScroll                     ui.ScrollState
	Knowledge                      knowledgeFeedState
	RawCatalog                     []Item
	RawNextCursor                  string
	RawAppending                   bool
	RawRecall                      *rawRecallContext
	ForgottenNextCursor            string
	ForgottenAppending             bool
	ForgottenUnsupported           bool
	ForgottenMeta                  map[string]api.ForgottenMemory
	CommonNav                      []api.KnowledgePageOptions
	CommonCursors                  []string
	CommonPageIndex                int
	CommonNextCursor               string
	CommonPrevCursor               string
	CommonHasPrev                  bool
	CommonTotalFiltered            int
	WidgetList                     ui.ListState
	ListSelection                  int
	DetailScroll                   map[string]*ui.ScrollState
	DetailLists                    map[string]*ui.ListState
	Tools                          map[string]bool
	History                        []Item
	HomeAnchor                     *Item
	HomeOffset                     int
	HomeCategory                   string
	Locating                       bool
	RevealItem                     string
	SourcePage                     *SessionHistoryPage
	SourceReturn                   *readingLocation
	HighlightReadPath              string
	SessionTools                   bool
	SessionSubagents               bool
	SessionTab                     string
	SessionTabKey                  string
	SessionReadStartedAt           time.Time
	SessionReadDelayArmed          bool
	SubagentParent                 *Item
	SubagentParentPage             *SessionHistoryPage
	SessionLoadMaxY                float32
	request                        uint64
	readRequest                    uint64
	readCancel                     context.CancelFunc
	cancel                         context.CancelFunc
	Technical                      map[string]bool
}
type App struct {
	searchController
	readingController
	overviewController

	readingInvalidators []namedReadingInvalidator

	userProfiles                 userProfilesState
	layout                       appLayoutState
	projectUI                    projectReadingState
	docReads                     map[string]*projectDocReadsState
	settingsOrigin               *readingLocation
	access                       *settings.ProjectAccessState
	commonEdit                   commonEditorState
	commonPage                   commonKnowledgePageState
	commonGeneration             uint64
	ChooseProjectFolder          func() (string, error)
	ChooseDiagnosticPath         func() (string, error)
	OpenExistingAgent            func(string) error
	OpenExternalURL              func(string) error
	ApplyAppearanceSource        func(string)
	ReadOpenAtLoginFn            func() bool
	SetOpenAtLoginFn             func(bool) error
	ShowMainWindowFn             func()
	OpenGlobalSearchFn           func()
	HideTrayFlyoutFn             func()
	SyncTrayIconFn               func()
	QuitAppFn                    func(stopServices bool)
	RelaunchAppFn                func()
	OnCheckForUpdatesFn          func()
	InAppUpdater                 InAppUpdater
	CurrentVersion               string
	appearance                   appearanceState
	desktopPrefs                 desktopPreferencesState
	updateCheck                  updateCheckState
	diskUpdatePending            bool
	overviewPendingAfterRecovery bool

	motionRuns struct {
		projectList     uint64
		rawPage         uint64
		rawList         uint64
		forgottenPage   uint64
		forgottenList   uint64
		forgottenDetail uint64
		mgmtPage        uint64
		docScrollKey    string
		docEnter        uint64
		docBodyKey      string
		docBodyFade     uint64
	}
	poseEnter               poseEnterTracker
	projectCreate           projectCreateState
	Config                  Config
	Client                  Client
	Update                  func(func())
	page                    string
	project                 int
	kind                    string
	epoch                   uint64
	reduceMotion            bool
	authEpoch               uint64
	monitor                 *settings.ServiceMonitorState
	servicePopover          servicePopoverState
	forgottenPopover        forgottenReplacementPopoverState
	coachIndex              int
	coachTargets            coachMarkTargets
	trayPoll                *trayBackgroundPoller
	foregroundPoll          *foregroundPoller
	foregroundSilent        atomic.Bool
	eventStream             *eventStreamRunner
	eventStreamActive       atomic.Bool
	silentEventStale        atomic.Bool
	settingsController      *settings.Controller
	settingsCodeBusy        bool
	trayCache               trayFlyoutCache
	configError             string
	externalStoreNotice     string
	externalStorePollPaused bool
	md                      markdown.Options
	v4MD                    map[v4MDKey]*markdown.Options
}

type v4MDKey struct {
	dark bool
	size float32
}

func New(c Config, err error) *App {
	ensureAppLanguage()
	a := &App{Config: c, Client: Client{Config: c}, page: "总览", kind: "知识", coachIndex: -1}
	// Cold-start entrance motion is armed atomically once overviewBootstrap
	// delivers the real snapshot (~40-90ms), preventing un-animated flash or double play.
	if c.GenerationSetupOnly {
		a.page = "设置"
	}
	a.initReading(a.Client)
	a.initDesktopPreferences()
	a.initPendingUpdateReceipt()
	a.loadProjectVisibility()
	a.initOverview()
	a.initSearch()
	a.md = markdown.Options{Theme: &markdown.Theme{FontSize: 12, LineHeight: 1.9, Text: ink, Muted: muted, CodeSize: 11.0 / 12, CodeBlockBackground: lightPalette.Fill1, CodeBlockBorder: border}, CodeBlock: func(c *ui.Context, b *markdown.CodeBlockView) {
		ui.Column(c).Background(tok.Fill1).Border(1, tok.Border).Radius(radius).Children(func() {
			row := ui.Row(c).Padding(8, 12).Gap(4).AlignItems(ui.Center)
			row.Children(func() {
				ui.Text(c, strings.ToUpper(b.Language)).FontSize(fsCaption).TextColor(muted)
				hoverCopyAction(c, row, "复制代码", func() { c.WriteClipboard(b.Code()) })
			})
			b.Body(c).Label("代码横向滚动")
		})
	}}
	a.settingsController = settings.New(c, err, a.settingsHost())
	a.access = a.settingsController.ProjectAccessState()
	a.monitor = a.settingsController.ServiceMonitorState()
	if a.settingsController.SetupDeferred() {
		a.page = "总览"
	}
	if err != nil {
		a.configError = err.Error()
	}
	a.ensureReadingInvalidators()
	return a
}

type appRoute struct {
	Page    string
	Project int
	Kind    string
}

func (r appRoute) Key() string { return fmt.Sprintf("%s/%d/%s", r.Page, r.Project, r.Kind) }

func (r appRoute) IsProjectScoped() bool {
	return r.Page == "知识" || r.Page == "通用知识"
}

func parsePaneRoute(key string) (appRoute, bool) {
	parts := strings.SplitN(key, "/", 3)
	if len(parts) != 3 {
		return appRoute{}, false
	}
	index, err := strconv.Atoi(parts[1])
	if err != nil {
		return appRoute{}, false
	}
	return appRoute{Page: parts[0], Project: index, Kind: parts[2]}, true
}

func (a *App) currentRoute() appRoute {
	return appRoute{Page: a.page, Project: a.project, Kind: a.kind}
}

// SetDiskUpdatePending toggles the top restart banner shown when an updated
// app binary is written to disk while the user has unsaved work in progress.
func (a *App) SetDiskUpdatePending(pending bool) {
	if a == nil {
		return
	}
	a.diskUpdatePending = pending
}

// DiskUpdatePending reports whether the disk-update restart banner is active.
func (a *App) DiskUpdatePending() bool {
	return a != nil && a.diskUpdatePending
}

// HasPendingUserWork reports whether unsaved drafts or in-progress mutations
// should defer automatic relaunch to the manual top-bar confirmation banner.
func (a *App) HasPendingUserWork() bool {
	if a == nil {
		return false
	}
	if a.projectCreate.Open || a.commonEdit.Open || a.commonEdit.Busy || a.commonEdit.HasDraft() {
		return true
	}
	if a.userProfiles.Open || a.userProfiles.Busy || a.userProfiles.DeleteOpen || a.userProfiles.Draft != "" {
		return true
	}
	if a.settingsController != nil && a.settingsController.HasPendingUserWork() {
		return true
	}
	return false
}
