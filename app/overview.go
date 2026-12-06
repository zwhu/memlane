package app

import (
	"fmt"
	"slices"
	"time"

	"github.com/zwhu/memlane/app/api"
	appoverview "github.com/zwhu/memlane/app/overview"
	"github.com/zwhu/memlane/app/shell"
)

const (
	overviewRefreshInterval = appoverview.RefreshInterval
	focusRefreshDebounce    = 2 * time.Second
)

type (
	overviewSnapshot   = appoverview.Snapshot
	firstUseState      = appoverview.FirstUseReceipt
	activityRow        = appoverview.ActivityRow
	overviewEvent      = appoverview.Event
	failureDetailModel = appoverview.FailureDetail
)

var (
	officialTime      = appoverview.OfficialTime
	middleProjectName = appoverview.MiddleProjectName
	knowledgePreview  = appoverview.KnowledgePreview
)

func overviewDiagnosticSource(c Config) appoverview.DiagnosticSource {
	return appoverview.DiagnosticSource{ServiceURL: c.ServiceURL, ServiceCommit: c.ServiceCommit, OfficialData: c.OfficialData}
}
func aggregateActivity(rows []activityRow, projects []Project) []overviewEvent {
	return appoverview.AggregateActivity(rows, overviewProjectRefs(projects))
}
func overviewProjectRefs(projects []Project) []shell.ProjectRef {
	result := make([]shell.ProjectRef, 0, len(projects))
	for _, p := range projects {
		result = append(result, projectRef(p))
	}
	return result
}

func (a *App) overviewSourceName(item Item) string {
	for _, p := range overviewProjects(a.Config) {
		if p.Dataset == item.Dataset {
			return p.Name
		}
	}
	return "来源未关联"
}

func nodeSets(d Document) []string {
	switch sets := d.Metadata["node_set"].(type) {
	case []any:
		out := make([]string, 0, len(sets))
		for _, s := range sets {
			if v, ok := s.(string); ok {
				out = append(out, v)
			}
		}
		return out
	case []string:
		return sets
	}
	return nil
}

func derivedMaterial(d Document) bool {
	return slices.ContainsFunc(nodeSets(d), func(n string) bool {
		return n == "user_sessions_from_cache" || n == "agent_trace_feedbacks" || n == "session_learnings"
	})
}

func overviewProjects(c Config) []Project {
	seen, result := map[string]bool{}, []Project(nil)
	for _, list := range [][]Project{c.Projects, c.Common} {
		for _, p := range list {
			if p.Dataset != "" && !seen[p.Dataset] {
				seen[p.Dataset] = true
				result = append(result, p)
			}
		}
	}
	return result
}

func (a *App) OnWindowFocus() {
	if a.windowInactive || a.windowHidden {
		a.SetWindowActive(true)
	}
	now := time.Now()
	if a.focusRefreshNow != nil {
		now = a.focusRefreshNow()
	}
	if !a.focusRefreshAt.IsZero() && now.Sub(a.focusRefreshAt) < focusRefreshDebounce {
		return
	}
	a.focusRefreshAt = now
	a.syncSettingsTransport()
	a.settingsController.RefreshOnFocus(a.page == "设置")
}

func (a *App) SetWindowActive(active bool) {
	if !active {
		a.windowActivation++
		a.windowInactive = true
		a.foregroundSilent.Store(true)
		return
	}
	wasInactive, wasHidden := a.windowInactive, a.windowHidden
	a.windowInactive, a.windowHidden = false, false
	a.foregroundSilent.Store(false)
	a.refreshWindowProjectDirectory(wasHidden)
	if (!wasInactive && !wasHidden) || a.Update == nil {
		if a.Update != nil {
			a.refreshAfterSilentEvents()
		}
		return
	}
	if wasHidden {
		a.InvalidateReading("")
	}
	a.windowActivation++
	activation, epoch, client := a.windowActivation, a.authEpoch, a.Client
	go func() {
		identity, base, err := readingIdentityPair(client)
		a.Update(func() {
			if activation != a.windowActivation {
				return
			}
			if epoch == a.authEpoch {
				a.applyReadingIdentity(identity, base, err)
			}
			a.refreshAfterSilentEvents()
			a.refreshReactivatedWindow(true, wasHidden)
		})
	}()
}

func (a *App) SetWindowHidden(hidden bool) {
	wasInactive, wasHidden := a.windowInactive, a.windowHidden
	a.windowActivation++
	a.windowHidden, a.windowInactive = hidden, hidden
	a.foregroundSilent.Store(hidden)
	if !hidden {
		a.syncReadingIdentity()
		a.refreshWindowProjectDirectory(wasHidden)
		if a.Update != nil {
			a.refreshAfterSilentEvents()
		}
		a.refreshReactivatedWindow(wasInactive || wasHidden, wasHidden)
	}
}

func (a *App) refreshWindowProjectDirectory(wasHidden bool) {
	if wasHidden || a.access.Next.IsZero() || !time.Now().Before(a.access.Next) {
		a.RefreshProjectDirectory()
	}
}

func (a *App) refreshReactivatedWindow(reactivated, wasHidden bool) {
	if wasHidden && a.page == "总览" && !a.overviewState.Loaded && a.access.Loaded && a.overviewState.ScopeKey != a.overviewScope() {
		a.loadOverview(true)
		return
	}
	if reactivated && a.page == "总览" && !a.overviewState.Loading && !a.overviewState.ActivityLoading && !a.searchUI.Open &&
		(a.overview.RefreshDue || a.overview.RefreshAt.IsZero() || time.Since(a.overview.RefreshAt.Add(-overviewRefreshInterval)) >= 3*time.Second) {
		a.loadOverview(true)
	}
	if a.startupDeferred.armed && a.startupDeferred.done && !a.startupDeferred.visibleDone {
		if a.overviewState.Loaded || a.page != "总览" || (!a.overviewState.Loading && a.overviewState.Error != "") {
			a.releaseVisibleStartupTasks(false)
		} else {
			a.resetDeferredStartupFallback()
		}
		return
	}
	if reactivated && a.startupDeferred.done && a.startupDeferred.visibleDone {
		a.PrewarmGraph()
		now := time.Now()
		a.refreshServiceMonitorIfDue(now)
		if p, ok := a.current(); a.page == "知识" && ok {
			for _, ap := range a.access.Directory.Projects {
				if ap.ID == p.ID {
					if q := a.settingsController.ExistingProjectQueue(ap); q != nil {
						q.Next = time.Time{}
					}
					break
				}
			}
		}
		a.refreshSidebarQueueIfDue(now)
	}
}

func (a *App) coldStartOverviewPending() bool {
	v := &a.overviewState
	return !a.overviewFirstScreenReady && a.page == "总览" && !v.Loaded && (v.Loading || (a.startupDeferred.armed && (!a.startupDeferred.done || !a.startupDeferred.visibleDone)))
}

func (a *App) markOverviewRefreshDue() {
	a.overviewPageController().MarkRefreshDue()
}

func (a *App) refreshOverviewIfDue(now time.Time) bool {
	return a.page == "总览" && !a.windowInactive && !a.windowHidden && !a.searchUI.Open && a.Update != nil && a.overviewPageController().RefreshIfDue(now)
}

func (a *App) locateOverviewItem(s *pane, item Item) {
	p, ok := a.current()
	if !ok || p.Dataset != item.Dataset {
		return
	}
	cancelPaneRead(s)
	s.readRequest++
	ctx, cancel, _, _, _ := a.beginPaneLoad(s, 45*time.Second)
	fence := a.captureLoadFence(s)
	preservePos, prevOffset, wasLoaded, anchor := s.HomeAnchor != nil && s.Selected != nil && s.Selected.Key() == item.Key(), s.Offset, s.Loaded, item
	s.HomeAnchor, s.HomeOffset, s.HomeCategory = &anchor, s.Offset, a.commonCategoryFilter()
	common := a.page == "通用知识"
	if !common {
		s.Knowledge.Initialized, s.Knowledge.Appending, s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed, s.Knowledge.PendingChange = true, false, false, false, api.KnowledgeChange{}
	}
	s.Loading, s.Locating, s.Reading, s.Error = true, true, false, ""
	if s.Selected == nil || s.Selected.Key() != item.Key() {
		s.Selected = nil
	}
	category, recallStartedAt := a.commonCategoryFilter(), a.overviewState.V2RecallStartedAt
	control, hasControl := a.accessClient()
	go func() {
		defer cancel()
		var rows []Item
		var found Item
		var resp api.KnowledgePage
		var err error
		switch {
		case !hasControl:
			err = fmt.Errorf("控制面服务不可用，无法定位这条记忆")
		case !common:
			resp, err = control.listKnowledgePage(ctx, p.ID, "date", "", "", "", knowledgeBatch, api.KnowledgePageOptions{AnchorDocID: item.ID})
		default:
			resp, err = control.commonPage(ctx, p.Dataset, category, knowledgeBatch, api.KnowledgePageOptions{AnchorDocID: item.ID})
		}
		if err != nil {
			if isControlNotFound(err) {
				err = fmt.Errorf("无法在当前官方目录中定位这条记忆，请重新读取")
			}
		} else {
			rows = mapKnowledgePage(resp.Items, recallStartedAt)
			for _, m := range rows {
				if m.Key() == item.Key() {
					found = m
				}
			}
			if found.ID == "" {
				err = fmt.Errorf("无法在当前官方目录中定位这条记忆，请重新读取")
			}
		}
		a.Update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Loading, s.Locating = false, false
			if err != nil {
				s.Error = formatControlError(err)
				a.handleReadingFailure(item, err)
				return
			}
			oldByKey := make(map[string]Item, len(s.Items))
			for _, old := range s.Items {
				oldByKey[old.Key()] = old
			}
			for n, row := range rows {
				if old, ok := oldByKey[row.Key()]; ok && old.BodyLoaded && row.Document != nil && (row.Document.ContentHash != "" || row.Document.Updated != "") && keyForReading("", row, "") == keyForReading("", old, "") {
					rows[n].Body, rows[n].BodyLoaded, rows[n].BodyTruncated, rows[n].ReadingState = old.Body, true, old.BodyTruncated, "ready"
				}
				if row.Key() == found.Key() {
					found = rows[n]
				}
			}
			s.Error, s.Offset, s.HomeOffset, s.Items, s.More, s.Loaded, s.HomeAnchor = "", 0, 0, rows, resp.HasMore, true, &found
			if common {
				s.CommonNav, s.CommonCursors, s.CommonPageIndex = []api.KnowledgePageOptions{{AnchorDocID: found.ID}}, []string{""}, 0
				applyCommonPageMeta(s, resp)
			} else {
				a.applyKnowledgePageMeta(s, p, resp, resp.TotalFiltered)
			}
			if !preservePos || prevOffset != 0 {
				s.RevealItem = found.Key()
			}
			if !common && !wasLoaded {
				a.startKnowledgeListEntrance(s)
			}
			a.selectItem(s, found)
		})
	}()
}

func (a *App) publishOverviewTitle(item Item) {
	if item.Document == nil {
		return
	}
	gen := fmt.Sprint(a.overviewState.Generation)
	for n, row := range a.overviewState.Snapshot.Knowledge {
		if row.Key() == item.Key() && keyForReading(a.readingIdentity, row, gen) == keyForReading(a.readingIdentity, item, gen) {
			a.overviewState.Snapshot.Knowledge[n].Title, a.overviewState.Snapshot.Knowledge[n].ReadingState = overviewReadingTitle(item), "ready"
		}
	}
}
