package app

import (
	"fmt"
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
	DeleteTarget, RestoreTarget         *Item
	DeleteBusy, RestoreBusy             bool
	DeleteError, ArchiveCleanup         string
	RestoreError                        string
	DeleteGeneration, RestoreGeneration uint64
}

type readingLocation struct {
	Page, Kind, ProjectID string
	Index                 int
	FromOverview          bool
	Floors                map[*pane]int
	SettingsParent        *readingLocation
	SettingsProject       string
	FeedDetail            bool
	SearchOrigin          *readingLocation
	SearchAnchor          *Item
	SearchIdentity        string
}

func (a *App) readingLocation() *readingLocation {
	p, _ := a.current()
	location := &readingLocation{
		Page: a.page, Kind: a.kind, ProjectID: p.ID, Index: a.project,
		FromOverview: a.fromOverview, Floors: a.overviewSourceFloor,
		FeedDetail: a.state().Knowledge.Detail,
	}
	if a.hasSearchOriginFor(a.state()) {
		location.SearchOrigin, location.SearchAnchor, location.SearchIdentity = a.searchOrigin, a.searchAnchor, a.readingIdentity
	}
	if a.page == "设置" {
		location.SettingsParent = a.settingsOrigin
		if a.settingsOrigin != nil {
			location.SettingsProject = a.access.OpenProject
		}
	}
	return location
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
	if p, ok := a.current(); ok && v.SearchOrigin != nil && v.SearchAnchor != nil && v.SearchIdentity == a.readingIdentity && v.SearchAnchor.Dataset == p.Dataset {
		a.searchOrigin, a.searchPane, a.searchAnchor = v.SearchOrigin, a.state(), v.SearchAnchor
	}
	if v.Page == "图谱" {
		a.loadGraph()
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
		if a.hasSearchOriginFor(a.state()) {
			if len(a.state().History) > 0 {
				back, label = func() { a.returnFromSource(a.state()) }, "返回搜索结果"
			} else {
				back, label = a.returnToSearch, "返回搜索"
			}
		} else if (a.page == "知识" || a.page == "通用知识") && len(a.state().History) > a.overviewSourceFloor[a.state()] {
			back, label = func() { a.returnFromSource(a.state()) }, "返回记忆"
		} else if a.searchPane == a.state() && a.searchAnchor != nil {
			back = a.returnToOverview
		} else if (a.page == "设置" || (a.page == "知识" && a.kind == "管理")) && a.settingsOrigin != nil && a.settingsOrigin.Page != "知识" {
			back, label = func() { v := a.settingsOrigin; a.restoreReadingLocation(v) }, "返回项目"
			switch a.settingsOrigin.Page {
			case "通用知识", "总览", "设置":
				label = "返回" + memoryKindLabel(a.settingsOrigin.Page)
			}
		}
		if back != nil {
			readingAction(c, label, readingBack, back)
		}
		switch {
		case a.page == "总览":
			homeText(c, "总览", homeTopTitle).SingleLine()
		case a.page == "通用知识":
			ui.Icon(c, kitui.IconCommon).FontSize(16).TextColor(tok.Text2).Shrink(0)
			homeText(c, "通用记忆", homeTopTitle).SingleLine()
		case a.page == "用户画像":
			ui.Icon(c, kitui.IconProfile).FontSize(16).TextColor(tok.Text2).Shrink(0)
			homeText(c, "用户画像", homeTopTitle).SingleLine()
		case a.page == "设置":
			title := "设置"
			if a.settingsOrigin != nil {
				title = "项目设置"
			}
			ui.Icon(c, kitui.IconSettings).FontSize(16).TextColor(tok.Text2).Shrink(0)
			homeText(c, title, homeTopTitle).SingleLine()
		case a.page == "知识" || a.page == "图谱":
			if p, ok := a.current(); ok {
				ui.Icon(c, kitui.IconFolder).FontSize(16).TextColor(tok.Text2).Shrink(0)
				homeText(c, p.Name, homeTopTitle).SingleLine()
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
					if label := a.settingsController.CommonAccessLabel(); label != "" {
						kitui.SmallButton(c, &tok.Tokens, label, nil, func() { a.commonPage.MenuOpen = !a.commonPage.MenuOpen }).
							Tooltip("按 Agent 设置通用记忆的只读访问权限")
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
		a.unifiedSearchTrigger(c)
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
	labels, selected := []string{"记忆", "遗忘盒子", "原始记录", "图谱", "管理"}, 0
	switch {
	case a.page == "图谱":
		selected = 3
	case a.kind == "管理" || (a.page == "设置" && a.settingsOrigin != nil):
		selected = 4
	case a.kind == "遗忘盒子":
		selected = 1
	case a.kind != "知识":
		selected = 2
	}
	kitui.UnderlineTabs(c, &tok.Tokens, "project-view-tabs", "项目视图", &selected, labels, func() {
		a.projectUI.InfoOpen = false
		switch selected {
		case 0:
			a.switchProjectKind("知识")
		case 1:
			a.switchProjectKind("遗忘盒子")
		case 2:
			a.switchProjectKind("原始记录")
		case 3:
			a.navigate("图谱", a.project)
			a.loadGraph()
		case 4:
			a.openProjectSettings(a.project)
		}
	})
}

func (a *App) projectReading(c *ui.Context) {
	if a.kind == "管理" {
		ui.Column(c.Key("project-management-page")).Fill().Background(tok.Bg).Children(func() {
			a.projectNavigation(c)
			a.settingsController.ViewProject(c, a.access.OpenProject)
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
		Key:         "project-reading-split",
		ListWidth:   &a.layout.ProjectListWidth,
		ListPaneKey: "raw-list-pane",
		ListHeader:  func() { a.projectNavigation(c) },
		ListBody: func() {
			bodyKey := fmt.Sprintf("raw-list-body-%d", a.motionRuns.rawPage)
			body := ui.Column(c.Key(bodyKey)).Grow(1).MinHeight(0).FillWidth()
			a.poseEnter.PageEnter(c, body, "raw-list-body", a.motionRuns.rawPage)
			body.Children(func() {
				ui.Column(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).Shrink(0).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
						labels, selected := []string{"全部", "会话", "文档"}, 0
						if a.kind == "会话" {
							selected = 1
						} else if a.kind == "文档" {
							selected = 2
						}
						kitui.Segmented(c, &tok.Tokens, "raw-kind-seg", "原始记录筛选", &selected, labels, func() {
							kind := labels[selected]
							if selected == 0 {
								kind = "原始记录"
							}
							a.switchProjectKind(kind)
						})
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
	title := fmt.Sprintf("本次召回 · %d 条原始问答", recall.TotalHits)
	if recall.UnavailableOnly {
		title = "本次召回的原始问答已清除或暂不可用"
	}
	ui.Column(c.Key("raw-recall-banner")).FillWidth().Shrink(0).Padding(sp2, sp3).
		Radius(radius).Background(tok.AccentSofter).Gap(sp1).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Icon(c, kitui.IconRecall).FontSize(fsBody).TextColor(tok.Accent).Shrink(0)
			ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Accent).MinWidth(0).MaxLines(2)
			if !recall.UnavailableOnly && recall.UnavailableCount > 0 {
				homeText(c, fmt.Sprintf("%d 条暂不可用", recall.UnavailableCount), homeMeta).Shrink(0)
			}
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			if count := len(recall.Sessions); count > 1 {
				kitui.TextButton(c, &tok.Tokens, fmt.Sprintf("切换会话 (%d/%d)", recall.SessionIndex+1, count), func() {
					a.openRawRecallSession(s, (recall.SessionIndex+1)%count)
				})
			}
			ui.Spacer(c)
			kitui.TextButton(c, &tok.Tokens, "返回动态", func() { a.navigate("总览", 0) })
			kitui.TextButton(c, &tok.Tokens, "关闭", func() { s.RawRecall = nil })
		})
	})
}
