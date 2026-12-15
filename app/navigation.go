package app

import (
	"strings"
	"time"
)

func (a *App) loadRecent()      { a.loadOverview() }
func (a *App) routeKey() string { return a.currentRoute().Key() }
func (a *App) state() *pane {
	return a.paneFor(a.routeKey())
}
func (a *App) projects() []Project {
	if a.page == "通用知识" {
		return a.Config.Common
	}
	return a.Config.Projects
}
func (a *App) current() (Project, bool) {
	ps := a.projects()
	if a.project >= 0 && a.project < len(ps) {
		return ps[a.project], true
	}
	return Project{}, false
}
func (a *App) navigate(page string, index int) { a.navigateKind(page, index, "") }
func (a *App) navigateKind(page string, index int, kind string) {
	a.navigateKindWithReadPath(page, index, kind, "")
}

func (a *App) openProjectRawWithReadPath(index int, readPath string) {
	a.navigateKindWithReadPath("知识", index, "原始记录", strings.TrimSpace(readPath))
}

func (a *App) navigateKindWithReadPath(page string, index int, kind, readPath string) {
	a.cancelOverviewRecall()
	a.commonPage.MenuOpen = false
	a.projectUI.InfoOpen = false
	a.projectUI.MenuOpen = false
	a.closeUnifiedSearch()
	a.clearSearchOrigin()
	if page != "设置" {
		a.settingsOrigin = nil
	}
	if a.page == "知识" || a.page == "通用知识" {
		if leaving := a.state(); leaving != nil && (leaving.ReadingSource ||
			len(leaving.History) > a.overviewSourceFloor[leaving] ||
			(leaving.SourcePage != nil && leaving.SourceReturn == nil && len(leaving.History) > 0)) {
			a.clearInlineSource(leaving)
		}
	}
	if a.page == "总览" && page != "总览" {
		a.leaveOverview(a.panes)
	}
	if page == "总览" {
		a.enterOverview()
		a.overviewPageController().StartEntrance(false)
	}
	a.epoch++
	a.closeForgottenReplacementPopover()
	for _, p := range a.panes {
		p.RawRecall = nil
		p.ReadPathFilter = ""
		p.Knowledge.RecallFilter = nil
		p.Knowledge.RecallAgentID = ""
		p.Knowledge.RecallEventID = ""
		p.Knowledge.CategoryFilter = ""
		p.Knowledge.Detail = false
		p.Knowledge.ListEnter = 0
		p.HomeAnchor, p.Locating, p.RevealItem = nil, false, ""
		if p.readCancel != nil {
			p.readCancel()
		}
		if p.ReadingSource {
			p.readRequest++
		}
		if p.cancel != nil {
			p.cancel()
			p.Loading = false
		}
		p.Reading = false
		p.ReadingSource = false
	}
	a.page = page
	if page == "用户画像" {
		a.refreshUserProfiles()
	}
	if page == "设置" {
		a.RefreshIntegrations()
		a.RefreshOpenAtLoginAsync()
		if a.startupDeferred.armed && (!a.startupDeferred.done || !a.startupDeferred.visibleDone) {
			a.finishDeferredStartup(true)
		}
	}
	a.project = index
	if page == "总览" {
		if !a.overviewState.Loaded || a.overviewState.ScopeKey != a.overviewScope() {
			a.loadOverview()
		} else if a.overview.RefreshDue || a.overview.RefreshAt.IsZero() || !time.Now().Before(a.overview.RefreshAt) {
			// Defer stale background refresh until after the 780ms enter animation
			// settles so returning from a project never hitches mid-transition.
			wasDue := a.overview.RefreshDue
			prevAttempt := a.overviewState.LastBootstrapAttemptAt
			a.overview.RefreshDue = false
			a.overview.RefreshAt = time.Now().Add(overviewRefreshInterval)
			navEpoch := a.epoch
			if a.Update != nil {
				time.AfterFunc(850*time.Millisecond, func() {
					a.Update(func() {
						if a.page != "总览" || a.epoch != navEpoch {
							if wasDue && !a.overviewState.Loading && a.overviewState.LastBootstrapAttemptAt.Equal(prevAttempt) {
								a.markOverviewRefreshDue()
							}
							return
						}
						if a.windowInactive || a.windowHidden {
							a.markOverviewRefreshDue()
							return
						}
						a.loadOverview()
					})
				})
			} else {
				a.loadOverview()
			}
		}
	}
	if page == "知识" {
		a.kind = "知识"
		if kind != "" {
			a.kind = kind
		}
		if a.kind == "管理" && index >= 0 && index < len(a.Config.Projects) {
			a.access.OpenProject = a.Config.Projects[index].ID
		}
	}
	if page == "通用知识" {
		a.kind = "知识"
	}
	if page != "总览" && page != "设置" && page != "用户画像" && !(page == "知识" && a.kind == "管理") {
		s := a.state()
		if readPath != "" && page == "知识" && isRawRecordKind(a.kind) {
			s.ReadPathFilter = readPath
			s.RawNextCursor, s.More, s.RawAppending, s.RawCatalog = "", false, false, nil
			s.History, s.SourceReturn, s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, nil, nil, false
			s.Selected, s.SourcePage, s.ListScroll.Y, s.Error = nil, nil, 0, ""
			s.readRequest++
		}
		if page == "知识" && a.kind == "知识" {
			a.requestKnowledgeFeed(s, knowledgeKeepRange)
		} else if page == "知识" && a.kind == "遗忘盒子" {
			a.loadForgottenMemories(s, false)
		} else {
			if page == "知识" && a.kind != "知识" && a.kind != "管理" {
				if s.Loaded && len(s.Items) > 0 {
					a.motionRuns.rawPage++
					a.motionRuns.rawList++
				} else {
					a.motionRuns.rawPage = 0
					a.motionRuns.rawList = 0
				}
			}
			a.load(s)
		}
	}
}

// retainCommonRoute keeps the user on the global 「通用记忆」 page when its
// dataset list changes underneath it. Unlike a project, the page owns an empty
// state (no common dataset bound yet), so a missing or just-prepared dataset
// must never bounce the user back to 「总览」. It reports whether the route was
// retained.
func (a *App) retainCommonRoute() bool {
	if a.page != "通用知识" {
		return false
	}
	if len(a.Config.Common) == 0 {
		a.project = 0
		return true
	}
	menu := a.commonPage.MenuOpen // 菜单内「准备」动作触发的刷新不应收起菜单
	a.navigate("通用知识", 0)
	a.commonPage.MenuOpen = menu
	return true
}
