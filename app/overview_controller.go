package app

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const overviewRefreshInterval = 30 * time.Second

type overviewActivityPage struct {
	Events      []overviewEvent
	More        bool
	RecallError string
}

type overviewPageDeps struct {
	app           *App
	Shell         shell.Context
	Client        *api.Client
	Projects      func() []shell.ProjectRef
	FirstUseFiles func() (clientState, config string)
	Diagnostics   func() DiagnosticSource
	Reload        func()
	OpenRecalled  func(RecallEvent, string, string)
	WithdrawItem  func(*Item)
}

type overviewPage struct {
	overviewPageDeps
	State *overviewViewState
	FirstUse   *overviewFirstUseState
	RefreshAt  time.Time
	RefreshDue bool
	pose       kitui.PoseTracker
}

func newOverviewPage(deps overviewPageDeps) overviewPage { return newOverviewPageWithState(deps, new(overviewViewState), new(overviewFirstUseState)) }
func newOverviewPageWithState(deps overviewPageDeps, state *overviewViewState, firstUse *overviewFirstUseState) overviewPage {
	return overviewPage{overviewPageDeps: deps, State: state, FirstUse: firstUse}
}

func (a *overviewPage) projects() []shell.ProjectRef {
	if a.Projects != nil {
		return a.Projects()
	}
	return nil
}
func (a *overviewPage) canDispatch() bool { return a.Shell.CanDispatch() && a.Shell.Fence != nil }
func (a *overviewPage) valid(fence shell.FenceSnapshot) bool {
	return fence.Valid(a.Shell.Fence) && (a.app == nil || a.app.syncReadingIdentity())
}
func (a *overviewPage) windowHidden() bool { return a.Shell.WindowHidden() }
func (a *overviewPage) setupOnly() bool    { return a.Shell.SetupOnly() }
func (a *overviewPage) reload() {
	if a.Reload != nil {
		a.Reload()
	} else {
		a.Load()
	}
}

func (a *overviewPage) clientFactory() func() (*api.Client, error) {
	client := a.Client
	return func() (*api.Client, error) {
		if client == nil {
			return nil, errors.New("控制面服务不可用，请确认服务已启动")
		}
		return client, nil
	}
}

func (a *overviewPage) Scope() string {
	datasets, seen := []string{}, map[string]bool{}
	for _, p := range a.projects() {
		if p.DatasetID != "" && !seen[p.DatasetID] {
			datasets, seen[p.DatasetID] = append(datasets, p.DatasetID), true
		}
	}
	sort.Strings(datasets)
	scope, _ := json.Marshal(struct {
		Identity string
		Datasets []string
	}{shell.CaptureFence(a.Shell.Fence).ReadingIdentity, datasets})
	return string(scope)
}

func (a *overviewPage) WithdrawScope() {
	scope, gen := firstNonEmpty(a.State.ScopeKey, a.Scope()), a.State.Generation
	if a.Shell.Fence != nil {
		a.Shell.Fence.InvalidateReading()
	}
	if a.State.Generation == gen {
		a.Invalidate("")
	}
	a.State.Snapshot, a.State.ScopeKey = overviewSnapshot{}, scope
}

func (a *overviewPage) denied(err error) bool {
	var failure *api.APIError
	return (errors.As(err, &failure) && (failure.IsUnauthorized() || failure.IsForbidden())) || api.ReadingUnavailable(err)
}

func (a *overviewPage) message(err error) string {
	var failure *api.APIError
	if errors.As(err, &failure) && (failure.IsUnauthorized() || failure.IsForbidden()) {
		return "没有读取权限"
	}
	return api.ControlUserError(err)
}

func runOverviewAsync[T any](a *overviewPage, timeout time.Duration, cancelSlot *context.CancelFunc, done chan struct{}, fetch func(context.Context) (T, error), apply func(T, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	*cancelSlot = cancel
	fence, dispatcher := shell.CaptureFence(a.Shell.Fence), a.Shell.Dispatcher
	go func() {
		defer cancel()
		data, err := fetch(ctx)
		if done != nil {
			close(done)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		dispatcher.Dispatch(func() {
			if a.valid(fence) {
				apply(data, err)
			}
		})
	}()
}

func (a *overviewPage) Load(bootstrap ...func(context.Context) (overviewHydration, error)) {
	if !a.canDispatch() {
		return
	}
	v := a.State
	a.RefreshDue = false
	a.RefreshAt = time.Now().Add(overviewRefreshInterval)
	a.CancelAll()
	if scope := a.Scope(); v.ScopeKey != scope {
		*v = overviewViewState{
			ScopeKey: scope, Generation: v.Generation, ActivityGeneration: v.ActivityGeneration, Day: v.Day, Offset: v.Offset,
			ActivityLimit: v.ActivityLimit, AllProjects: v.AllProjects, ActivityExpanded: v.ActivityExpanded, Scroll: v.Scroll,
			SidebarScroll: v.SidebarScroll, LastNavIndY: v.LastNavIndY, KnowledgeScroll: v.KnowledgeScroll, ActivityScroll: v.ActivityScroll,
			SearchHistory: v.SearchHistory, SnapshotVersion: v.SnapshotVersion + 1, PageRun: v.PageRun, KnowledgeRun: v.KnowledgeRun, ActivityRun: v.ActivityRun,
		}
	}
	v.Loading, v.ActivityLoading = true, true
	v.LastBootstrapAttemptAt = time.Now()
	gen, actGen := v.Generation, v.ActivityGeneration
	fetch := a.fetchBootstrap(a.projects())
	if len(bootstrap) > 0 && bootstrap[0] != nil {
		fetch = bootstrap[0]
	}
	runOverviewAsync(a, overviewLoadTimeout, &v.BootstrapCancel, nil, fetch, func(data overviewHydration, err error) {
		if gen == v.Generation {
			a.applyBootstrap(data, err, actGen)
		}
	})
}

func (a *overviewPage) applyBootstrap(data overviewHydration, err error, activityGeneration uint64) {
	v := a.State
	v.Loading = false
	now := time.Now()
	v.LastBootstrapAttemptAt = now
	if a.app != nil {
		defer a.app.onOverviewBootstrapSettled()
	}
	if err != nil {
		withdraw := a.denied(err)
		if withdraw {
			a.WithdrawScope()
		}
		v.Error = a.message(err)
		if withdraw || activityGeneration == v.ActivityGeneration {
			v.ActivityLoading, v.ActivityError = false, v.Error
		}
		return
	}
	wasLoaded := v.Loaded
	v.Loaded, v.RawLoaded, v.Error, v.Snapshot = true, true, "", data.Snapshot
	v.SnapshotVersion++
	v.V2Generation, v.V2TotalKnowledge, v.V2DayBuckets, v.V2LoadedAt, v.V2RecallStartedAt = data.Generation, data.TotalKnowledge, data.Buckets, now, data.RecallStartedAt
	if data.ActiveExtraction != "" {
		v.ActiveExtraction = data.ActiveExtraction
	}
	if !wasLoaded {
		a.StartEntrance(v.PageRun == 0)
	}
	if activityGeneration == v.ActivityGeneration {
		v.ActivityLoading, v.ActivityLoaded, v.More, v.Events, v.ActivityError, v.RecallError, v.GroupedEvents = false, true, data.More, data.Events, "", "", nil
		v.activityFetchedAt = time.Now()
		if data.HistoryLoaded {
			v.History, v.HistoryLoaded, v.HistoryError = data.History, true, ""
		} else if v.SearchHistory {
			a.LoadActivity()
		}
	}
	if a.app != nil {
		a.app.overviewFirstUse.FallbackDays = data.FirstUseDays
		a.app.applyOverviewV2ProjectSummaries(data.Projects)
	}
}

func (a *overviewPage) SelectDay(day string) {
	v := a.State
	v.heatmapTapDay, v.heatmapRingPrevDay = firstNonEmpty(day, v.Day), v.Day
	v.heatmapTapStart, v.heatmapRingStart, v.heatmapTapPending, v.heatmapRingPending = time.Time{}, time.Time{}, true, true
	v.Day, v.ShowAllForDay, v.KnowledgeScroll.Y = day, false, 0
	v.KnowledgeRun++
}

func (a *overviewPage) date(item Item, loc *time.Location) (string, bool) {
	if a.app != nil {
		return overviewItemDate(item, loc)
	}
	return item.Date, item.Date != ""
}

func (a *overviewPage) KnowledgeRows(now time.Time) []Item {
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

func (a *overviewPage) DisplayedRows(now time.Time) []Item {
	rows := a.KnowledgeRows(now)
	if a.State.Day != "" && a.State.ShowAllForDay {
		return rows
	}
	return rows[:min(20, len(rows))]
}

func (a *overviewPage) CancelActivity() {
	v := a.State
	if v.ActivityCancel != nil {
		v.ActivityCancel()
		v.ActivityCancel = nil
	}
	v.ActivityGeneration++
	v.ActivityLoading = false
}

func (a *overviewPage) LoadActivity() <-chan struct{} {
	done := make(chan struct{})
	if !a.canDispatch() {
		close(done)
		return done
	}
	v := a.State
	a.CancelActivity()
	v.ActivityLoading = true
	req, history := v.ActivityGeneration, v.SearchHistory
	var fetch func(context.Context) (overviewActivityPage, error)
	switch {
	case history:
		historyFetch := a.fetchHistory()
		fetch = func(ctx context.Context) (overviewActivityPage, error) {
			events, err := historyFetch(ctx)
			return overviewActivityPage{Events: events}, err
		}
	case a.app != nil:
		fetch = a.app.overviewActivityFetcher()
	default:
		bootstrap := a.fetchBootstrap(a.projects())
		fetch = func(ctx context.Context) (overviewActivityPage, error) {
			data, err := bootstrap(ctx)
			return overviewActivityPage{Events: data.Events, More: data.More}, err
		}
	}
	runOverviewAsync(a, overviewActivityTimeout, &v.ActivityCancel, done, fetch, func(page overviewActivityPage, err error) {
		if req != v.ActivityGeneration {
			return
		}
		v.ActivityLoading = false
		if a.app != nil && !v.Loading {
			defer a.app.onOverviewBootstrapSettled()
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
			v.Events, v.More, v.RecallError, v.ActivityLoaded, v.ActivityError, v.activityFetchedAt = page.Events, page.More, page.RecallError, true, "", time.Now()
		}
		v.GroupedEvents = nil
	})
	return done
}

func (a *overviewPage) SetSearchHistory(history bool) {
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

// MarkRefreshDue marks the overview snapshot stale so the next eligible
// RefreshIfDue or page re-entry reloads immediately rather than deferring for
// overviewRefreshInterval when RefreshAt is zero.
func (a *overviewPage) MarkRefreshDue() {
	a.RefreshDue = true
	a.RefreshAt = time.Time{}
}

func (a *overviewPage) RefreshIfDue(now time.Time) bool {
	if !a.canDispatch() || a.windowHidden() || a.State.Loading || a.State.ActivityLoading {
		return false
	}
	if a.RefreshDue {
		a.reload()
		return true
	}
	if a.RefreshAt.IsZero() {
		a.RefreshAt = now.Add(overviewRefreshInterval)
		return false
	}
	if now.Before(a.RefreshAt) {
		return false
	}
	a.reload()
	return true
}

func (a *overviewPage) StartEntrance(cold bool) {
	v := a.State
	v.ColdStartMotion, v.HeatmapGrowStart = cold, time.Time{}
	v.PageRun++
	v.KnowledgeRun++
	v.ActivityRun++
}
