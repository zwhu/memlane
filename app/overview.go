package app

import (
	"context"
	"fmt"
	"time"

	"github.com/zwhu/memlane/app/api"
	appoverview "github.com/zwhu/memlane/app/overview"
	"github.com/zwhu/memlane/app/settings"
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

func overviewProjectRefs(projects []Project) []shell.ProjectRef {
	result := make([]shell.ProjectRef, 0, len(projects))
	for _, p := range projects {
		result = append(result, projectRef(p))
	}
	return result
}

func aggregateActivity(rows []activityRow, projects []Project) []overviewEvent {
	return appoverview.AggregateActivity(rows, overviewProjectRefs(projects))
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
	var result []string
	switch sets := d.Metadata["node_set"].(type) {
	case []any:
		for _, s := range sets {
			if v, ok := s.(string); ok {
				result = append(result, v)
			}
		}
	case []string:
		result = sets
	}
	return result
}

func derivedMaterial(d Document) bool {
	for _, n := range nodeSets(d) {
		if n == "user_sessions_from_cache" || n == "agent_trace_feedbacks" || n == "session_learnings" {
			return true
		}
	}
	return false
}

func overviewProjects(c Config) []Project {
	seen := map[string]bool{}
	var result []Project
	for _, p := range append(append([]Project(nil), c.Projects...), c.Common...) {
		if p.Dataset != "" && !seen[p.Dataset] {
			seen[p.Dataset] = true
			result = append(result, p)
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
	a.refreshFocusAsync()
}

func (a *App) refreshFocusAsync() {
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
	update := a.Update
	if (!wasInactive && !wasHidden) || update == nil {
		return
	}
	if wasHidden {
		a.InvalidateReading("")
	}
	a.windowActivation++
	activation, epoch, client := a.windowActivation, a.authEpoch, a.Client
	go func() {
		identity, base, err := readingIdentityPair(client)
		update(func() {
			if activation != a.windowActivation {
				return
			}
			if epoch == a.authEpoch {
				a.applyReadingIdentity(identity, base, err)
			}
			a.refreshReactivatedWindow(true, wasHidden)
		})
	}()
}

func (a *App) SetWindowHidden(hidden bool) {
	wasInactive, wasHidden := a.windowInactive, a.windowHidden
	a.windowActivation++
	a.windowHidden, a.windowInactive = hidden, hidden
	a.foregroundSilent.Store(hidden)
	if hidden {
		return
	}
	a.syncReadingIdentity()
	a.refreshWindowProjectDirectory(wasHidden)
	a.refreshReactivatedWindow(wasInactive || wasHidden, wasHidden)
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
	if reactivated && a.page == "总览" && !a.overviewState.Loading && !a.overviewState.ActivityLoading && !a.searchUI.Open {
		if a.overview.RefreshAt.IsZero() || time.Since(a.overview.RefreshAt.Add(-overviewRefreshInterval)) >= 3*time.Second {
			a.loadOverview(true)
		}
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
		if a.page == "知识" {
			if p, ok := a.current(); ok {
				for _, ap := range a.access.Directory.Projects {
					if ap.ID == p.ID {
						if q := a.settingsController.ExistingProjectQueue(ap); q != nil {
							q.Next = time.Time{}
						}
						break
					}
				}
			}
		}
		a.refreshSidebarQueueIfDue(now)
	}
}

func (a *App) coldStartOverviewPending() bool {
	v := &a.overviewState
	return !a.overviewFirstScreenReady && a.page == "总览" && !v.Loaded &&
		(v.Loading || (a.startupDeferred.armed && (!a.startupDeferred.done || !a.startupDeferred.visibleDone)))
}

func (a *App) refreshOverviewIfDue(now time.Time) bool {
	if a.page != "总览" || a.windowInactive || a.windowHidden || a.searchUI.Open || a.Update == nil {
		return false
	}
	return a.overviewPageController().RefreshIfDue(now)
}

func (a *App) locateOverviewItem(s *pane, item Item) {
	p, ok := a.current()
	if !ok || p.Dataset != item.Dataset {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.readCancel != nil {
		s.readCancel()
	}
	s.readRequest++
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.cancel = cancel
	s.request++
	request, epoch, authEpoch := s.request, a.epoch, a.authEpoch
	preservePosition := s.HomeAnchor != nil && s.Selected != nil && s.Selected.Key() == item.Key()
	previousOffset, wasLoaded := s.Offset, s.Loaded
	anchor := item
	s.HomeAnchor, s.HomeOffset, s.HomeCategory = &anchor, s.Offset, a.commonCategoryFilter()
	common := a.page == "通用知识"
	if !common {
		s.Knowledge.Initialized, s.Knowledge.Appending, s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed = true, false, false, false
		s.Knowledge.PendingChange = api.KnowledgeChange{}
	}
	s.Loading, s.Locating, s.Reading, s.Error = true, true, false, ""
	if s.Selected == nil || s.Selected.Key() != item.Key() {
		s.Selected = nil
	}
	category, recallStartedAt := a.commonCategoryFilter(), a.overviewState.V2RecallStartedAt
	control, hasControl := a.accessClient()
	go func() {
		defer cancel()
		var (
			rows, found       = []Item(nil), Item{}
			resp              api.KnowledgePage
			err               error
		)
		if !hasControl {
			err = fmt.Errorf("控制面服务不可用，无法定位这条记忆")
		} else if !common {
			resp, err = control.listKnowledgePage(ctx, p.ID, "date", "", "", "", knowledgeBatch, api.KnowledgePageOptions{AnchorDocID: item.ID})
		} else {
			resp, err = control.commonPage(ctx, p.Dataset, category, knowledgeBatch, api.KnowledgePageOptions{AnchorDocID: item.ID})
		}
		if err != nil {
			if isControlNotFound(err) {
				err = fmt.Errorf("无法在当前官方目录中定位这条记忆，请重新读取")
			}
		} else {
			rows = make([]Item, 0, len(resp.Items))
			for _, r := range resp.Items {
				if catalogItemDocID(r) == "" {
					continue
				}
				mapped := catalogItemToItem(r, recallStartedAt)
				if mapped.Key() == item.Key() {
					found = mapped
				}
				rows = append(rows, mapped)
			}
			if found.ID == "" {
				err = fmt.Errorf("无法在当前官方目录中定位这条记忆，请重新读取")
			}
		}
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.request || !a.syncReadingIdentity() {
				return
			}
			s.Loading, s.Locating = false, false
			if err != nil {
				s.Error = settings.ControlUserError(err)
				a.handleReadingFailure(item, err)
				return
			}
			oldByKey := map[string]Item{}
			for _, old := range s.Items {
				oldByKey[old.Key()] = old
			}
			for n, row := range rows {
				if old, ok := oldByKey[row.Key()]; ok && old.BodyLoaded &&
					row.Document != nil && (row.Document.ContentHash != "" || row.Document.Updated != "") &&
					keyForReading("", row, "") == keyForReading("", old, "") {
					rows[n].Body, rows[n].BodyLoaded, rows[n].BodyTruncated, rows[n].ReadingState = old.Body, true, old.BodyTruncated, "ready"
				}
				if row.Key() == found.Key() {
					found = rows[n]
				}
			}
			s.Error, s.Offset, s.HomeOffset, s.Items, s.More, s.Loaded = "", 0, 0, rows, resp.HasMore, true
			if common {
				s.CommonNav, s.CommonCursors, s.CommonPageIndex = []api.KnowledgePageOptions{{AnchorDocID: found.ID}}, []string{""}, 0
				s.CommonNextCursor, s.CommonPrevCursor, s.CommonHasPrev, s.CommonTotalFiltered = resp.NextCursor, resp.PrevCursor, resp.HasPrev, resp.TotalFiltered
			} else {
				s.Knowledge.NextCursor, s.Knowledge.PrevCursor, s.Knowledge.HasPrev = resp.NextCursor, resp.PrevCursor, resp.HasPrev
				s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed, s.Knowledge.PendingChange = false, false, api.KnowledgeChange{}
				s.Knowledge.TotalFiltered, s.Knowledge.ServerCategoryCounts, s.Knowledge.ServerBaseTotal = resp.TotalFiltered, resp.CategoryCounts, resp.TotalFiltered
				s.Knowledge.CatalogVersion, s.Knowledge.LatestChange, s.Knowledge.CheckedVersion = resp.CatalogVersion, resp.LatestChange, resp.CatalogVersion
				s.Knowledge.CountsLoaded, s.Knowledge.CountsError = true, ""
				a.syncProjectCatalogVersion(p.ID, p.Dataset, resp.CatalogVersion)
			}
			s.HomeAnchor = &found
			if !preservePosition || previousOffset != 0 {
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
	generation := fmt.Sprint(a.overviewState.Generation)
	for n, row := range a.overviewState.Snapshot.Knowledge {
		if row.Key() == item.Key() && keyForReading(a.readingIdentity, row, generation) == keyForReading(a.readingIdentity, item, generation) {
			a.overviewState.Snapshot.Knowledge[n].Title = overviewReadingTitle(item)
			a.overviewState.Snapshot.Knowledge[n].ReadingState = "ready"
		}
	}
}
