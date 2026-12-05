package overview

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const RefreshInterval = 30 * time.Second

type ActivityPage struct {
	Events      []Event
	More        bool
	RecallError string
}

type Deps struct {
	Dispatcher    shell.Dispatcher
	Router        shell.Router
	Fence         shell.SessionFence
	Theme         shell.ThemeProvider
	Client        *api.Client
	ClientFactory func() (*api.Client, error)

	// Adapters capture configuration on the dispatcher before returning a worker.
	FetchBootstrap                                            func() func(context.Context) (Hydration, error)
	FetchActivity                                             func() func(context.Context) (ActivityPage, error)
	FetchSearchHistory                                        func() func(context.Context) ([]Event, error)
	Projects                                                  func() []shell.ProjectRef
	CanDispatch, IsSetupOnly, IsWindowHidden, ValidateReading func() bool
	FirstUseFiles                                             func() (clientState, config string)
	Diagnostics                                               func() DiagnosticSource
	ErrorMessage                                              func(error) string
	ReadingDenied                                             func(error) bool
	BootstrapTimeout, ActivityTimeout                         func() time.Duration
	OnBootstrapApplied                                        func(Hydration)
	OnBootstrapSettled, OnReadingDenied                       func()
	Reload                                                    func()

	OpenItem                          func(Item)
	OpenRecalled                      func(RecallEvent, string, string)
	NavigateProject                   func(string)
	SourceName                        func(Item) string
	ItemDate                          func(Item, *time.Location) (string, bool)
	TitlePending                      func(Item) bool
	WithdrawItem                      func(*Item)
	RenderAgentIcon, RenderItemBadges func(*ui.Context, Item)
	RenderTopBanners                  func(*ui.Context)
	PageEnter                         func(*ui.Context, ui.Element, string, uint64, bool)
	StaggerEnter                      func(*ui.Context, ui.Element, string, int, uint64, bool, bool)
}

type Controller struct {
	Deps
	State     *State
	FirstUse  *FirstUseState
	RefreshAt time.Time
	pose      kitui.PoseTracker
}

func New(deps Deps) Controller {
	return NewWithState(deps, new(State), new(FirstUseState))
}

func NewWithState(deps Deps, state *State, firstUse *FirstUseState) Controller {
	return Controller{Deps: deps, State: state, FirstUse: firstUse}
}

func (a *Controller) projects() []shell.ProjectRef {
	if a.Projects != nil {
		return a.Projects()
	}
	return nil
}

func (a *Controller) canDispatch() bool {
	return a.Dispatcher != nil && a.Fence != nil && (a.CanDispatch == nil || a.CanDispatch())
}

func (a *Controller) valid(fence shell.FenceSnapshot) bool {
	return fence.Valid(a.Fence) && (a.ValidateReading == nil || a.ValidateReading())
}

func (a *Controller) clientFactory() func() (*api.Client, error) {
	if a.ClientFactory != nil {
		return a.ClientFactory
	}
	client := a.Client
	return func() (*api.Client, error) {
		if client == nil {
			return nil, errors.New("控制面服务不可用，请确认服务已启动")
		}
		return client, nil
	}
}

func (a *Controller) Scope() string {
	datasets := []string{}
	seen := make(map[string]bool)
	for _, p := range a.projects() {
		if p.DatasetID != "" && !seen[p.DatasetID] {
			datasets = append(datasets, p.DatasetID)
			seen[p.DatasetID] = true
		}
	}
	sort.Strings(datasets)
	scope, _ := json.Marshal(struct {
		Identity string
		Datasets []string
	}{shell.CaptureFence(a.Fence).ReadingIdentity, datasets})
	return string(scope)
}

func (a *Controller) WithdrawScope() {
	scope := a.State.ScopeKey
	if scope == "" {
		scope = a.Scope()
	}
	generation := a.State.Generation
	if a.Fence != nil {
		a.Fence.InvalidateReading()
	}
	if a.State.Generation == generation {
		a.Invalidate("")
	}
	a.State.Snapshot = Snapshot{}
	a.State.ScopeKey = scope
	if a.OnReadingDenied != nil {
		a.OnReadingDenied()
	}
}

func (a *Controller) denied(err error) bool {
	var failure *api.APIError
	return (errors.As(err, &failure) && (failure.IsUnauthorized() || failure.IsForbidden())) ||
		(a.ReadingDenied != nil && a.ReadingDenied(err))
}

func (a *Controller) message(err error) string {
	if a.ErrorMessage != nil {
		return a.ErrorMessage(err)
	}
	var failure *api.APIError
	if errors.As(err, &failure) && (failure.IsUnauthorized() || failure.IsForbidden()) {
		return "没有读取权限"
	}
	return err.Error()
}

func (a *Controller) Load() {
	if !a.canDispatch() {
		return
	}
	v := a.State
	a.RefreshAt = time.Now().Add(RefreshInterval)
	a.CancelAll()
	scope := a.Scope()
	if v.ScopeKey != scope {
		*v = State{ScopeKey: scope, Generation: v.Generation, ActivityGeneration: v.ActivityGeneration,
			Day: v.Day, Offset: v.Offset, ActivityLimit: v.ActivityLimit, AllProjects: v.AllProjects, ActivityExpanded: v.ActivityExpanded, Scroll: v.Scroll, SidebarScroll: v.SidebarScroll, LastNavIndY: v.LastNavIndY,
			KnowledgeScroll: v.KnowledgeScroll, ActivityScroll: v.ActivityScroll, SearchHistory: v.SearchHistory,
			SnapshotVersion: v.SnapshotVersion + 1,
			PageRun:         v.PageRun, KnowledgeRun: v.KnowledgeRun, ActivityRun: v.ActivityRun}
	}
	timeout := 90 * time.Second
	if a.BootstrapTimeout != nil {
		timeout = a.BootstrapTimeout()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	v.BootstrapCancel = cancel
	v.Loading, v.ActivityLoading = true, true
	generation, activityGeneration := v.Generation, v.ActivityGeneration
	fence, dispatcher := shell.CaptureFence(a.Fence), a.Dispatcher
	fetch := a.fetchBootstrap(a.projects())
	go func() {
		defer cancel()
		data, err := fetch(ctx)
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		dispatcher.Dispatch(func() {
			if generation != v.Generation || !a.valid(fence) {
				return
			}
			a.applyBootstrap(data, err, activityGeneration)
		})
	}()
}

func (a *Controller) applyBootstrap(data Hydration, err error, activityGeneration uint64) {
	v := a.State
	v.Loading = false
	if a.OnBootstrapSettled != nil {
		defer a.OnBootstrapSettled()
	}
	if err != nil {
		withdraw := a.denied(err)
		if withdraw {
			a.WithdrawScope()
		}
		v.Error = a.message(err)
		if withdraw || activityGeneration == v.ActivityGeneration {
			v.ActivityLoading = false
			v.ActivityError = v.Error
		}
		return
	}
	wasLoaded := v.Loaded
	v.Loaded, v.RawLoaded = true, true
	v.Error = ""
	v.Snapshot = data.Snapshot
	v.SnapshotVersion++
	v.V2Generation, v.V2TotalKnowledge, v.V2DayBuckets = data.Generation, data.TotalKnowledge, data.Buckets
	v.V2LoadedAt = time.Now()
	v.V2RecallStartedAt = data.RecallStartedAt
	if !wasLoaded {
		a.StartEntrance(v.PageRun == 0)
	}
	if activityGeneration == v.ActivityGeneration {
		v.ActivityLoading, v.ActivityLoaded, v.More = false, true, data.More
		v.Events, v.ActivityError, v.RecallError = data.Events, "", ""
		v.GroupedEvents = nil
		v.activityFetchedAt = time.Now()
		if data.HistoryLoaded {
			v.History, v.HistoryLoaded, v.HistoryError = data.History, true, ""
		}
		if v.SearchHistory && !data.HistoryLoaded {
			a.LoadActivity()
		}
	}
	if a.OnBootstrapApplied != nil {
		a.OnBootstrapApplied(data)
	}
}

func (a *Controller) SelectDay(day string) {
	v := a.State
	v.heatmapTapDay, v.heatmapRingPrevDay = day, v.Day
	if day == "" {
		v.heatmapTapDay = v.Day
	}
	v.heatmapTapStart, v.heatmapRingStart = time.Time{}, time.Time{}
	v.heatmapTapPending, v.heatmapRingPending = true, true
	v.Day, v.ShowAllForDay, v.KnowledgeScroll.Y = day, false, 0
	v.KnowledgeRun++
}

func (a *Controller) date(item Item, loc *time.Location) (string, bool) {
	if a.ItemDate != nil {
		return a.ItemDate(item, loc)
	}
	return item.Date, item.Date != ""
}

func (a *Controller) KnowledgeRows(now time.Time) []Item {
	v := a.State
	if v.Day == "" {
		return v.Snapshot.Knowledge
	}
	var rows []Item
	for _, item := range v.Snapshot.Knowledge {
		if day, ok := a.date(item, now.Location()); ok && day == v.Day {
			rows = append(rows, item)
		}
	}
	return rows
}

func (a *Controller) DisplayedRows(now time.Time) []Item {
	rows := a.KnowledgeRows(now)
	if a.State.Day != "" && a.State.ShowAllForDay {
		return rows
	}
	return rows[:min(20, len(rows))]
}

func (a *Controller) CancelActivity() {
	v := a.State
	if v.ActivityCancel != nil {
		v.ActivityCancel()
		v.ActivityCancel = nil
	}
	v.ActivityGeneration++
	v.ActivityLoading = false
}

func (a *Controller) LoadActivity() <-chan struct{} {
	done := make(chan struct{})
	if !a.canDispatch() {
		close(done)
		return done
	}
	v := a.State
	a.CancelActivity()
	timeout := 60 * time.Second
	if a.ActivityTimeout != nil {
		timeout = a.ActivityTimeout()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	v.ActivityCancel, v.ActivityLoading = cancel, true
	req, history := v.ActivityGeneration, v.SearchHistory
	fence, dispatcher := shell.CaptureFence(a.Fence), a.Dispatcher
	var fetch func(context.Context) (ActivityPage, error)
	switch {
	case history:
		historyFetch := a.fetchHistory()
		fetch = func(ctx context.Context) (ActivityPage, error) {
			events, err := historyFetch(ctx)
			return ActivityPage{Events: events}, err
		}
	case a.FetchActivity != nil:
		fetch = a.FetchActivity()
	default:
		bootstrap := a.fetchBootstrap(a.projects())
		fetch = func(ctx context.Context) (ActivityPage, error) {
			data, err := bootstrap(ctx)
			return ActivityPage{Events: data.Events, More: data.More}, err
		}
	}
	go func() {
		defer cancel()
		page, err := fetch(ctx)
		close(done)
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		dispatcher.Dispatch(func() {
			if req != v.ActivityGeneration || !a.valid(fence) {
				return
			}
			v.ActivityLoading = false
			if a.OnBootstrapSettled != nil && !v.Loading {
				defer a.OnBootstrapSettled()
			}
			if a.denied(err) {
				a.WithdrawScope()
			}
			if history {
				if err != nil {
					v.HistoryError = a.message(err)
					return
				}
				v.History, v.HistoryLoaded, v.HistoryError = page.Events, true, ""
			} else {
				if err != nil {
					v.ActivityError = a.message(err)
					return
				}
				v.Events, v.More, v.RecallError = page.Events, page.More, page.RecallError
				v.ActivityLoaded, v.ActivityError = true, ""
				v.activityFetchedAt = time.Now()
			}
			v.GroupedEvents = nil
		})
	}()
	return done
}

func (a *Controller) SetSearchHistory(history bool) {
	v := a.State
	if v.SearchHistory == history {
		return
	}
	a.CancelActivity()
	v.SearchHistory, v.ActivityExpanded, v.ActivityScroll.Y = history, false, 0
	v.ActivityRun++
	if !history && v.ActivityLoaded && time.Since(v.activityFetchedAt) < 15*time.Second {
		return
	}
	a.LoadActivity()
}

func (a *Controller) RefreshIfDue(now time.Time) bool {
	if !a.canDispatch() || a.windowHidden() || a.State.Loading || a.State.ActivityLoading {
		return false
	}
	if a.RefreshAt.IsZero() {
		a.RefreshAt = now.Add(RefreshInterval)
		return false
	}
	if now.Before(a.RefreshAt) {
		return false
	}
	a.reload()
	return true
}

func (a *Controller) reload() {
	if a.Reload != nil {
		a.Reload()
	} else {
		a.Load()
	}
}

func (a *Controller) windowHidden() bool {
	return a.IsWindowHidden != nil && a.IsWindowHidden()
}

func (a *Controller) setupOnly() bool {
	return a.IsSetupOnly != nil && a.IsSetupOnly()
}

func (a *Controller) StartEntrance(cold bool) {
	v := a.State
	v.ColdStartMotion = cold
	v.PageRun++
	v.KnowledgeRun++
	v.ActivityRun++
	v.HeatmapGrowStart = time.Time{}
}
