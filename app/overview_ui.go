package app

import (
	"context"
	"errors"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
)

var (
	overviewLoadTimeout     = 90 * time.Second
	overviewActivityTimeout = 60 * time.Second
)

func (a *App) overviewPageController() *overviewPage {
	if a.overview.State == nil {
		a.initOverview()
	}
	return &a.overview
}

func (a *App) initOverview() {
	a.overview = newOverviewPageWithState(overviewPageDeps{
		app:           a,
		Shell:         a.shellContext(),
		Projects:      a.overviewProjectRefs,
		FirstUseFiles: func() (string, string) { return a.Config.ClientStateFile, a.Config.ConfigFile },
		Diagnostics:   func() DiagnosticSource { return overviewDiagnosticSource(a.Config) },
		Reload:        func() { a.loadOverview(true) },
		OpenRecalled:  a.openRecalledCards,
		WithdrawItem:  clearUnavailableItem,
	}, &a.overviewState, &a.overviewFirstUse)
}

func overviewItemDate(item Item, loc *time.Location) (string, bool) {
	if item.Document != nil {
		return documentKnowledgeDay(*item.Document, loc)
	}
	return "", false
}

func (a *App) overviewProjectRefs() []shell.ProjectRef {
	projects := overviewProjectRefs(a.Config.Projects)
	for _, p := range a.Config.Common {
		ref := projectRef(p)
		ref.Common = true
		projects = append(projects, ref)
	}
	return projects
}

func (a *App) loadOverview(identityChecked ...bool) {
	if a.Update == nil {
		return
	}
	if len(identityChecked) == 0 || !identityChecked[0] {
		a.syncReadingIdentity()
	}
	page := a.overviewPageController()
	control, hasControl := a.accessClient()
	if hasControl && !a.access.Loaded {
		page.RefreshDue = false
		page.RefreshAt, page.State.Loading, page.State.ActivityLoading = time.Now().Add(overviewRefreshInterval), true, true
		return
	}
	a.resetDeferredStartupFallback()
	page.Load(a.overviewBootstrap(control, hasControl))
}

func (a *App) overviewBootstrap(control ProjectControlClient, hasControl bool) func(context.Context) (overviewHydration, error) {
	projects := overviewProjects(a.Config)
	return func(ctx context.Context) (overviewHydration, error) {
		var result overviewHydration
		if !hasControl {
			return result, errors.New("控制面服务不可用，请确认服务已启动")
		}
		resp, err := control.overviewBootstrap(ctx, 365, 20, 50, 50)
		if err != nil {
			return result, err
		}
		result.Snapshot, result.Buckets, result.Events, result.More = buildOverviewFromBootstrap(projects, resp, 50)
		result.FirstUseDays, result.Generation, result.TotalKnowledge, result.RecallStartedAt = resp.FirstUseDays, resp.Generation, resp.TotalKnowledgeCount, resp.RecallStartedAt
		if resp.ActiveExtraction != nil {
			result.ActiveExtraction = formatExtractionMethod(resp.ActiveExtraction.BridgeKind, resp.ActiveExtraction.Provider, resp.ActiveExtraction.Model)
		}
		for _, project := range resp.Projects {
			result.Projects = append(result.Projects, api.ProjectSummary{ProjectID: project.ProjectID, CatalogVersion: project.CatalogVersion})
		}
		return result, nil
	}
}

func (a *App) overviewActivityFetcher() func(context.Context) (overviewActivityPage, error) {
	control, hasControl := a.accessClient()
	client := a.Client
	return func(ctx context.Context) (overviewActivityPage, error) {
		if !hasControl {
			return overviewActivityPage{}, errors.New("本地网关尚未配置")
		}
		recalls, recallMore, runs, runsMore, err := control.recallActivityPage(ctx, 50)
		if err != nil {
			return overviewActivityPage{}, err
		}
		projects := overviewProjects(client.Config)
		baseEvents := aggregateActivity(runs, projects)
		events, mergedMore := mergeRecallActivity(baseEvents[:min(len(baseEvents), 50)], recalls, projects, 50)
		return overviewActivityPage{Events: events, More: recallMore || runsMore || len(baseEvents) > 50 || mergedMore}, nil
	}
}

func (a *App) startOverviewFirstUseDaysLoad(now time.Time) {
	a.overviewPageController().StartFirstUseDaysLoad(now)
}
func (a *App) overviewFirstUseDays(now time.Time) (int, error, bool) {
	return a.overviewPageController().FirstUseDays(now)
}
func (a *App) overviewScope() string { return a.overviewPageController().Scope() }
func (a *App) startOverviewActivity() <-chan struct{} {
	return a.overviewPageController().LoadActivity()
}
func (a *App) selectOverviewDay(day string) { a.overviewPageController().SelectDay(day) }
func (a *App) overviewHome(c *ui.Context)   { a.overviewPageController().RenderHome(c) }
func (a *App) overviewHeatmap(c *ui.Context, now time.Time) {
	a.overviewPageController().RenderHeatmap(c, now)
}
func (a *App) openOverviewFailureDetail(ev overviewEvent, loc *time.Location) {
	a.overviewPageController().OpenFailureDetail(ev, loc)
}

func (a *App) overviewTopBanners(c *ui.Context) {
	a.settingsController.ViewRuntimeAlerts(c)
	a.settingsController.ViewDeferredBanner(c)
	a.settingsController.ViewFirstMemoryGuide(c)
}

func (a *App) applyOverviewV2ProjectSummaries(summaries []api.ProjectSummary) {
	byID := make(map[string]api.ProjectSummary, len(summaries))
	for _, s := range summaries {
		if s.ProjectID != "" {
			byID[s.ProjectID] = s
		}
	}
	for _, p := range a.access.Directory.Projects {
		if summary, ok := byID[p.ID]; ok {
			q := a.projectQueueStateForAsync(p)
			if summary.CatalogVersion != "" {
				q.KnowledgeCatalogVersion = summary.CatalogVersion
			}
			q.StateVersion++
		}
	}
}

func overviewBuckets(snapshot overviewSnapshot, location *time.Location) map[string]int {
	return Buckets(snapshot.Knowledge, func(item Item) (string, bool) { return overviewItemDate(item, location) })
}

func (a *App) openOverviewItem(item Item) {
	for idx, p := range a.Config.Projects {
		if p.Dataset == item.Dataset {
			a.navigate("知识", idx)
			a.locateOverviewItem(a.state(), item)
			return
		}
	}
	for idx, p := range a.Config.Common {
		if p.Dataset == item.Dataset {
			a.navigate("通用知识", idx)
			a.commonEdit.Category = ""
			a.locateOverviewItem(a.state(), item)
			return
		}
	}
}
