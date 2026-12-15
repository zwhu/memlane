package app

import (
	"fmt"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type projectReadingState struct {
	MenuOpen, InfoOpen, SidebarMenuOpen bool
	SidebarProject, InfoKey             string
	Expanded                            map[string]bool
	Copied                              string
	CopyUntil                           time.Time
	InfoScroll                          ui.ScrollState
	DeleteTarget     *Item
	DeleteBusy       bool
	DeleteError      string
	ArchiveCleanup   string
	DeleteGeneration uint64
}

type readingLocation struct {
	Page, Kind, ProjectID, SettingsProject, SearchIdentity string
	Index                                                  int
	FromOverview, FeedDetail, FromSessionRecall            bool
	Floors                                                 map[*pane]int
	SettingsParent, SearchOrigin                           *readingLocation
	SearchAnchor                                           *Item
	SessionItem                                            *Item
	SessionHistory                                         []Item
	SessionPage                                            *SessionHistoryPage
	SessionReturn                                          *readingLocation
	SessionSubagentParent                                  *Item
	SessionSubagentParentPage                              *SessionHistoryPage
	SessionItems                                           []Item
	SessionRawNextCursor                                   string
	SessionMore                                            bool
	SessionLoaded                                          bool
}

func (a *App) captureSessionRecallOrigin(s *pane) *readingLocation {
	loc := a.readingLocation()
	loc.FromSessionRecall = true
	if s != nil {
		if s.Selected != nil {
			itemCopy := *s.Selected
			loc.SessionItem = &itemCopy
		}
		loc.SessionHistory = slices.Clone(s.History)
		loc.SessionPage = s.SourcePage
		loc.SessionReturn = s.SourceReturn
		if s.SubagentParent != nil {
			parentCopy := *s.SubagentParent
			loc.SessionSubagentParent = &parentCopy
		}
		loc.SessionSubagentParentPage = s.SubagentParentPage
		if s.Loaded {
			loc.SessionLoaded = true
			loc.SessionMore = s.More
			loc.SessionRawNextCursor = s.RawNextCursor
			loc.SessionItems = slices.Clone(s.Items)
		}
	}
	return loc
}

func (a *App) returnFromSessionRecall() {
	origin := a.searchOrigin
	a.searchOrigin, a.searchPane, a.searchAnchor = nil, nil, nil
	a.restoreReadingLocation(origin)
}

func (a *App) readingLocation() *readingLocation {
	p, _ := a.current()
	loc := &readingLocation{Page: a.page, Kind: a.kind, ProjectID: p.ID, Index: a.project, FromOverview: a.fromOverview, Floors: a.overviewSourceFloor, FeedDetail: a.state().Knowledge.Detail}
	if a.hasSearchOriginFor(a.state()) {
		loc.SearchOrigin, loc.SearchAnchor, loc.SearchIdentity = a.searchOrigin, a.searchAnchor, a.readingIdentity
	}
	if a.page == "设置" && a.settingsOrigin != nil {
		loc.SettingsParent, loc.SettingsProject = a.settingsOrigin, a.access.OpenProject
	}
	return loc
}

func (a *App) restoreReadingLocation(v *readingLocation) {
	if v == nil {
		return
	}
	index, ps := v.Index, a.Config.Projects
	if v.Page == "通用知识" {
		ps = a.Config.Common
	}
	if v.ProjectID != "" {
		index = -1
		for n, p := range ps {
			if p.ID == v.ProjectID {
				index = n
				break
			}
		}
		if index < 0 {
			a.navigate("总览", 0)
			return
		}
	}
	a.navigateKind(v.Page, index, v.Kind)
	a.state().Knowledge.Detail = v.FeedDetail
	if v.Page == "设置" {
		a.settingsOrigin, a.access.OpenProject = v.SettingsParent, v.SettingsProject
	}
	a.fromOverview, a.overviewSourceFloor = v.FromOverview, v.Floors
	if v.FromSessionRecall && v.SessionItem != nil {
		s := a.state()
		cancelPaneLoad(s)
		s.request++
		s.Loading = false
		cancelPaneRead(s)
		s.readRequest++
		itemCopy := *v.SessionItem
		s.Selected = &itemCopy
		s.History = slices.Clone(v.SessionHistory)
		s.SourcePage = v.SessionPage
		s.SourceReturn = v.SessionReturn
		if v.SessionSubagentParent != nil {
			parentCopy := *v.SessionSubagentParent
			s.SubagentParent = &parentCopy
		} else {
			s.SubagentParent = nil
		}
		s.SubagentParentPage = v.SessionSubagentParentPage
		if v.SessionLoaded {
			s.Items = slices.Clone(v.SessionItems)
			s.More = v.SessionMore
			s.RawNextCursor = v.SessionRawNextCursor
			s.Loaded = true
		}
		s.RawRecall = nil
		s.Reading, s.SessionTools, s.SessionSubagents, s.Error = false, false, false, ""
		if s.SubagentParent == nil && !containsReadingItem(s.Items, itemCopy.Key()) {
			s.Items = append([]Item{itemCopy}, s.Items...)
		} else if s.SubagentParent != nil && !containsReadingItem(s.Items, s.SubagentParent.Key()) {
			s.Items = append([]Item{*s.SubagentParent}, s.Items...)
		}
		s.RevealItem = itemCopy.Key()
	}
	if p, ok := a.current(); ok && v.SearchOrigin != nil && v.SearchAnchor != nil && v.SearchIdentity == a.readingIdentity && v.SearchAnchor.Dataset == p.Dataset {
		a.searchOrigin, a.searchPane, a.searchAnchor = v.SearchOrigin, a.state(), v.SearchAnchor
	}
}

var (
	readingBack  = kitui.HomeSVG(`<path d="m15 5-7 7 7 7"/>`)
	readingMore  = kitui.HomeSVG(`<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>`)
	readingInfo  = kitui.HomeSVG(`<circle cx="12" cy="12" r="9"/><path d="M12 11v6M12 6v1"/>`)
	readingCopy  = kitui.HomeSVG(`<path d="M8 8h12v13H8zM4 16V3h12"/>`)
	readingClose = kitui.HomeSVG(`<path d="m6 6 12 12M18 6 6 18"/>`)
)

func readingAction(c *ui.Context, label string, icon *ui.SVG, fn func()) ui.Element {
	return kitui.SmallIconAction(c, &tok.Tokens, label, icon, fn)
}

func (a *App) projectHeader(c *ui.Context) {
	appToolbar(c, "页面工具栏", func() {
		var back func()
		label := "返回总览"
		switch {
		case a.hasSearchOriginFor(a.state()) && a.searchOrigin.FromSessionRecall && len(a.state().History) > 0:
			back, label = func() { a.returnFromSource(a.state()) }, "返回记忆"
		case a.hasSearchOriginFor(a.state()) && a.searchOrigin.FromSessionRecall:
			back, label = a.returnFromSessionRecall, "返回会话"
		case a.hasSearchOriginFor(a.state()) && len(a.state().History) > 0:
			back, label = func() { a.returnFromSource(a.state()) }, "返回搜索结果"
		case a.hasSearchOriginFor(a.state()):
			back, label = a.returnToSearch, "返回搜索"
		case (a.page == "知识" || a.page == "通用知识") && len(a.state().History) > a.overviewSourceFloor[a.state()]:
			back, label = func() { a.returnFromSource(a.state()) }, "返回记忆"
		case a.searchPane == a.state() && a.searchAnchor != nil:
			back = a.returnToOverview
		case (a.page == "设置" || (a.page == "知识" && a.kind == "管理")) && a.settingsOrigin != nil && a.settingsOrigin.Page != "知识":
			back, label = func() { a.restoreReadingLocation(a.settingsOrigin) }, "返回项目"
			if p := a.settingsOrigin.Page; p == "通用知识" || p == "总览" || p == "设置" {
				label = "返回" + memoryKindLabel(p)
			}
		}
		if back != nil {
			readingAction(c, label, readingBack, back)
		}
		headerTitle := func(icon *ui.SVG, title string) {
			if icon != nil {
				ui.Icon(c, icon).FontSize(16).TextColor(tok.Text2).Shrink(0)
			}
			homeText(c, title, homeTopTitle).SingleLine()
		}
		switch a.page {
		case "总览":
			headerTitle(nil, "总览")
		case "通用知识":
			headerTitle(kitui.IconCommon, "通用记忆")
		case "用户画像":
			headerTitle(kitui.IconProfile, "用户画像")
		case "设置":
			title := "设置"
			if a.settingsOrigin != nil {
				title = "项目设置"
			}
			headerTitle(kitui.IconSettings, title)
		case "知识":
			if p, ok := a.current(); ok {
				headerTitle(kitui.IconFolder, p.Name)
				if p.Path != "" {
					homeText(c, p.Path, homeMeta).SingleLine().MaxLines(1).MinWidth(0)
				}
			}
		}
		ui.Spacer(c)
		if a.page == "通用知识" {
			var anchor ui.Element
			ui.Row(c).AlignItems(ui.Center).Gap(sp2).Shrink(0).Children(func() {
				if a.Config.ProjectControl != nil && a.access.Loaded {
					if lbl := a.settingsController.CommonAccessLabel(); lbl != "" {
						kitui.SmallButton(c, &tok.Tokens, lbl, nil, func() { a.commonPage.MenuOpen = !a.commonPage.MenuOpen }).Tooltip("按 Agent 设置通用记忆的只读访问权限")
					}
				}
				anchor = readingAction(c, "通用记忆菜单", readingMore, func() { a.commonPage.MenuOpen = !a.commonPage.MenuOpen })
			})
			ui.Popover(c, anchor, &a.commonPage.MenuOpen, func() {
				ui.Column(c).Width(360).Padding(12).Gap(12).Children(func() {
					if a.Config.ProjectControl == nil {
						homeText(c, "尚未配置记忆库存储服务", homeMeta)
					} else {
						a.settingsController.ViewCommonPermissions(c)
					}
				})
			})
		}
		searchWrap := ui.Box(c).Shrink(0).Children(func() {
			a.unifiedSearchTrigger(c)
		})
		a.coachTargets.SearchTrigger = searchWrap.Bounds()
	}).Height(titlebarH).Padding(0, sp4, 0, sp6).Background(tok.Bg).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).DragWindow()
}

func (a *App) projectNavigation(c *ui.Context) {
	if a.layout.ProjectListWidth == 0 {
		a.layout.ProjectListWidth = listPaneW
	}
	ui.Row(c.Key("project-view-navigation")).Label("项目列表头部").Height(listHeaderH).Shrink(0).Padding(0, sp4).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Children(func() {
		a.projectTabs(c)
		ui.Spacer(c)
	})
}

func (a *App) projectTabs(c *ui.Context) {
	selected := 0
	switch {
	case a.kind == "管理" || (a.page == "设置" && a.settingsOrigin != nil):
		selected = 4
	case a.kind == "遗忘盒子":
		selected = 3
	case a.kind == "文档读取":
		selected = 2
	case a.kind != "知识":
		selected = 1
	}
	labels := []string{"记忆", "原始记录", "文档读取", "遗忘盒子", "管理"}
	activateTab := func(idx int) {
		a.projectUI.InfoOpen = false
		if idx != 0 && a.page == "知识" && a.kind == "知识" {
			a.clearInlineSource(a.state())
		}
		switch idx {
		case 0:
			a.switchProjectKind("知识")
		case 1:
			a.switchProjectKind("原始记录")
		case 2:
			if a.page == "知识" && a.kind == "文档读取" {
				a.docReadsReturnToL1()
				return
			}
			a.switchProjectKind("文档读取")
		case 3:
			a.switchProjectKind("遗忘盒子")
		case 4:
			a.openProjectSettings(a.project)
		}
	}
	if a.page == "知识" && a.kind == "文档读取" {
		if p, ok := a.current(); ok {
			if st := a.docReads[p.ID]; st != nil && st.Level > 1 {
				tabH := listHeaderH - 1
				ui.Row(c.Key("project-view-tabs-deep")).Label("项目视图").Height(tabH).Gap(sp5).AlignItems(ui.Stretch).Shrink(0).Children(func() {
					for idx, text := range labels {
						i := idx
						tab := ui.ButtonBase(c.Key(fmt.Sprintf("project-view-tab-deep-%d", i))).Role(ui.RoleTab).Label(text).
							Cursor(ui.CursorPointer).Height(tabH).Padding(0, 0).AlignItems(ui.Center).FocusRing(false).BorderWidth(0)
						color, weight := tok.Text2, 400
						if i == selected {
							color, weight = tok.Text1, 550
							accentCol := tok.Accent
							tab.DrawOver(func(p *ui.Painter, r ui.Rect) {
								p.Fill(ui.Rect{X: r.X, Y: r.Y + r.H - 2, W: r.W, H: 2}, accentCol, 1)
							})
						} else if tab.Hovered() {
							color = tok.Text1
						}
						tab.Children(func() {
							ui.Text(c, text).Font(fontUI).FontSize(fsBody).FontWeight(weight).TextColor(color).SingleLine()
						}).OnClick(func() { activateTab(i) })
					}
				})
				return
			}
		}
	}
	kitui.UnderlineTabs(c, &tok.Tokens, "project-view-tabs", "项目视图", &selected, labels, func() {
		activateTab(selected)
	})
}

func (a *App) projectReading(c *ui.Context) {
	if a.kind == "管理" {
		ui.Column(c.Key("project-management-page")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
			a.projectNavigation(c)
			a.settingsController.ViewProject(c, a.access.OpenProject)
		})
		return
	}
	if a.kind == "文档读取" {
		ui.Column(c.Key("project-doc-reads-page")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
			a.projectNavigation(c)
			a.docReadsPage(c)
		})
		return
	}
	s := a.state()
	if a.kind == "知识" {
		a.knowledgePage(c, s)
		return
	}
	if a.kind == "遗忘盒子" {
		a.forgottenPage(c, s)
		return
	}
	kitui.SplitReadingShell(c, &tok.Tokens, kitui.ReadingPaneOptions{
		Key: "project-reading-split", ListWidth: &a.layout.ProjectListWidth, ListPaneKey: "raw-list-pane",
		ListHeader: func() { a.projectNavigation(c) },
		ListBody: func() {
			body := ui.Column(c.Key(fmt.Sprintf("raw-list-body-%d", a.motionRuns.rawPage))).Grow(1).MinHeight(0).FillWidth()
			a.poseEnter.PageEnter(c, body, "raw-list-body", a.motionRuns.rawPage)
			body.Children(func() {
				ui.Column(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).Shrink(0).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
						homeText(c, "已保存的会话与工具轨迹", homeMeta).SingleLine().MinWidth(0)
						ui.Spacer(c)
						kitui.RefreshAction(c, &tok.Tokens, "刷新列表", func() { a.load(s) })
					})
					if s.RawRecall != nil {
						a.rawRecallBanner(c, s)
					}
					if s.Error != "" {
						ui.Row(c).FillWidth().Padding(sp1, 0, 0, 0).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
							homeText(c, "读取未完成 · "+s.Error, homeMeta).MaxLines(2)
							projectLink(c, "重试读取", func() { a.load(s) })
						})
					}
				})
				a.rawRecordsAutoLoad(s)
				a.itemList(c, s, false)
			})
		},
		ListFooterLabel: "原始记录加载状态",
		ListFooter: func() {
			readingCountFooterContent(c, len(s.Items), max(len(s.RawCatalog), len(s.Items)), s.Loaded, s.More, s.Error != "", true)
		},
		DetailPane: func() { a.projectDetail(c, s) },
	})
}

func (a *App) rawRecallBanner(c *ui.Context, s *pane) {
	recall := s.RawRecall
	fromSessionRecall := a.hasSearchOriginFor(s) && a.searchOrigin.FromSessionRecall
	fromSearch := a.hasSearchOriginFor(s) && !fromSessionRecall
	title := fmt.Sprintf("本次召回 · %d 条原始问答", recall.TotalHits)
	if fromSearch {
		title = "搜索命中 · 原始问答"
	}
	if recall.UnavailableOnly {
		title = "本次召回的原始问答已清除或暂不可用"
		if fromSearch {
			title = "该原始问答已清除或暂不可用"
		}
	}
	ui.Column(c.Key("raw-recall-banner")).FillWidth().Shrink(0).Padding(sp2, sp3).Radius(radius).Background(tok.AccentSofter).Gap(sp1).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Icon(c, kitui.IconRecall).FontSize(fsBody).TextColor(tok.Accent).Shrink(0)
			ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Accent).MinWidth(0).MaxLines(2)
			if !recall.UnavailableOnly && recall.UnavailableCount > 0 {
				homeText(c, fmt.Sprintf("%d 条暂不可用", recall.UnavailableCount), homeMeta).Shrink(0)
			}
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			if count := len(recall.Sessions); count > 1 {
				kitui.TextButton(c, &tok.Tokens, fmt.Sprintf("切换会话 (%d/%d)", recall.SessionIndex+1, count), func() { a.openRawRecallSession(s, (recall.SessionIndex+1)%count) })
			}
			ui.Spacer(c)
			if fromSessionRecall {
				kitui.TextButton(c, &tok.Tokens, "返回会话", a.returnFromSessionRecall)
			} else if fromSearch {
				kitui.TextButton(c, &tok.Tokens, "返回搜索", a.returnToSearch)
			} else {
				kitui.TextButton(c, &tok.Tokens, "返回动态", func() { a.navigate("总览", 0) })
			}
			kitui.TextButton(c, &tok.Tokens, "关闭", func() { s.RawRecall = nil })
		})
	})
}
