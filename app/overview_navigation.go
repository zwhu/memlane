package app

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *App) overviewShell(c *ui.Context) {
	applyAppearance(a.effectiveDark(c.Theme().Dark))
	ui.Themed(c, homeTheme).Fill().FontWeight(400).Children(func() { a.mainShell(c) })
}

func overviewReadingTitle(i Item) string {
	if i.Document != nil && readableDocumentTitle(*i.Document) == "" && i.BodyLoaded {
		if title := firstReadingSentenceLimit(itemPresentation(i).VisibleBody, 240); title != "" {
			return title
		}
	}
	return i.Title
}

func (a *App) returnToOverview() {
	if (a.page == "知识" || a.page == "通用知识") && len(a.state().History) > a.overviewSourceFloor[a.state()] {
		a.returnFromSource(a.state())
		return
	}
	a.navigate("总览", 0)
}

func (a *App) overviewNavigation(c *ui.Context) {
	a.refreshSidebarQueueIfDue(time.Now())
	a.refreshServiceMonitorIfDue(time.Now())
	selected := a.page
	if a.page == "知识" && a.project >= 0 && a.project < len(a.Config.Projects) {
		selected = "project:" + a.Config.Projects[a.project].ID
	} else if a.page == "设置" && a.settingsOrigin != nil {
		selected = "project:" + a.access.OpenProject
	}
	sidebar := ui.Themed(c, sidebarTheme).Width(sidebarW).Shrink(0).Background(tok.SidebarTint)
	if !c.Vibrancy() {
		sidebar.Background(tok.Sidebar)
	}
	sidebar.Children(func() {
		ui.Row(c).Height(titlebarH).Shrink(0).DragWindow()
		ui.Row(c).Height(32).Shrink(0).Padding(0, sp4, sp2, sp4).AlignItems(ui.Center).Gap(sp1).DragWindow().Children(func() {
			ui.Image(c, tok.BrandMark).Size(20, 20).Fit(ui.Contain)
			homeText(c, "Memlane", homeBrand)
		})
		var activeItem, ind, sb ui.Element
		ui.Column(c.Key("sidebar-nav-host")).FillWidth().Grow(1).MinHeight(0).Children(func() {
			ui.Box(c.Key("sidebar-nav-bg")).Size(0, 0).Shrink(0).PassThrough().Children(func() {
				ind = ui.Box(c.Key("sidebar-nav-indicator")).Margin(0, 0, 0, sp2).Width(sidebarW - 2*sp2).Height(rowHeight1).Radius(radius).Background(tok.AccentSoft).PassThrough()
			})
			var commonRect, profileRect, projectsRect ui.Rect
			sb = ui.Sidebar(c.Key("main-sidebar"), &selected, func() {
				themedEntry := func(wrapKey string, on bool, build func()) {
					th := sidebarTheme
					if on {
						th = sidebarSelectedTheme
					}
					ui.Themed(c.Key(wrapKey), th).FillWidth().Background(ui.Transparent).Children(build)
				}
				navEntry := func(id, label string, linear, solid *ui.SVG) {
					on := selected == id
					themedEntry("nav-wrap-"+id, on, func() {
						ico := linear
						if on {
							ico = solid
						}
						item := ui.SidebarItem(c.Key("nav-item-"+id), id, ico, label).Height(rowHeight1).Gap(sp2).Padding(0, sp2)
						if id == "通用知识" {
							commonRect = item.Bounds()
						} else if id == "用户画像" {
							profileRect = item.Bounds()
						}
						if on {
							activeItem = item
						}
						sidebarSelection(item, on, activeItem.Bounds().H > 0)
					})
				}
				navEntry("总览", "总览", tok.SidebarOverview, tok.SolidOverview)
				navEntry("通用知识", "通用记忆", tok.SidebarCommon, tok.SolidCommon)
				navEntry("用户画像", "用户画像", tok.SidebarProfile, tok.SolidProfile)

				ui.Box(c).Height(sp5).Shrink(0)
				projHeader := ui.Row(c).Padding(0, sp1, sp1, sp2).AlignItems(ui.Center).Gap(sp1).Children(func() {
					ui.Text(c, "项目").Font(fontUI).FontSize(fsCaption).FontWeight(550).TextColor(tok.Text3)
					ui.Spacer(c)
					allLabel := fmt.Sprintf("全部 %d", len(a.Config.Projects))
					allBtn := ui.ButtonBase(c).Role(ui.RoleButton).Label(allLabel).Cursor(ui.CursorPointer).Height(22).Padding(0, 8).Radius(radiusSmall).BorderWidth(0)
					allBtn.Background(kitui.HoverColor(allBtn, "all-proj-bg", ui.Transparent, tok.Hover)).Children(func() {
						ui.Text(c, allLabel).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).SingleLine()
					}).OnClick(a.openAllProjects)
					a.projectAddMenu(c)
				})
				projectsRect = projHeader.Bounds()
				labels := settings.ProjectLabels(a.Config.Projects)
				for idx, proj := range a.Config.Projects {
					if a.projectIsHidden(proj) {
						continue
					}
					id := "project:" + proj.ID
					on, p, lbl := selected == id, proj, labels[idx]
					themedEntry("project-wrap-"+p.ID, on, func() {
						ico := tok.SidebarFolder
						if on {
							ico = tok.SolidFolder
						}
						item := ui.SidebarItem(c.Key("project-nav-"+p.ID), id, ico, middleProjectName(lbl)).
							Label(lbl).Tooltip(p.Name+" · "+p.Path).MinHeight(rowHeight1).Height(rowHeight1).FillWidth().MinWidth(0).Gap(sp2).Padding(0, sp2)
						a.projectVisibilityMenu(c, item, p)
						projectsRect = coachRectUnion(projectsRect, item.Bounds())
						if on {
							activeItem = item
						}
						sidebarSelection(item, on, activeItem.Bounds().H > 0)
					})
				}
			}).FillWidth().Grow(1).MinHeight(0).Padding(0, sp2).Background(ui.Transparent).TrackScroll(&a.overviewState.SidebarScroll).OnChange(func() {
				for idx, p := range a.Config.Projects {
					if selected == "project:"+p.ID {
						a.navigate("知识", idx)
						return
					}
				}
				a.navigate(selected, 0)
			})
			a.coachTargets.CommonNav = coachRectUnion(commonRect, profileRect)
			a.coachTargets.ProjectsSec = coachRectClamp(projectsRect, sb.Bounds())
		})
		active := activeItem
		if selected == "设置" {
			active = ui.Element{}
		}
		navSlide := ui.Animation{Spring: ui.SpringOptions{Duration: 240 * time.Millisecond, Bounce: 0}}
		kitui.SyncSpringIndicator(c, ind, sb, active, &a.overviewState.LastNavIndY, kitui.SpringIndicatorOptions{ClipToHost: true, Animation: &navSlide})

		a.sidebarStarterChecklist(c)

		ui.Toolbar(c, func() {
			on := a.page == "设置" && a.settingsOrigin == nil
			entry := ui.ButtonBase(c).Role(ui.RoleButton).Cursor(ui.CursorPointer).Label("设置").FillWidth().Height(rowHeight1).Padding(0, sp2).Gap(sp2).Radius(radius).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
			icoCol, txtCol, weight := tok.Text2, tok.Text1, 500
			if on {
				entry.Background(tok.AccentSoft)
				icoCol, txtCol, weight = tok.Accent, tok.Accent, 550
			} else {
				entry.Background(kitui.HoverColor(entry, "settings-nav-bg", ui.Transparent, tok.Hover))
			}
			kitui.ButtonPress(entry, 0.98)
			entry.Children(func() {
				ico := tok.SidebarSettings
				if on {
					ico = tok.SolidSettings
				}
				ui.Icon(c, ico).FontSize(16).TextColor(icoCol)
				ui.Text(c, "设置").Font(fontUI).FontSize(fsBody).FontWeight(weight).TextColor(txtCol)
			}).OnClick(func() { a.settingsOrigin, a.access.OpenProject = nil, ""; a.navigate("设置", 0) })
		}).Height(40).Shrink(0).Padding(0, sp2)

		appFooter(c, "侧栏状态栏").Padding(0, sp3, 0, sp4).Gap(sp2).Children(func() {
			overallDot, overallLabel := a.trayOverallServiceStatus()
			svcBtn := ui.ButtonBase(c.Key("sidebar-service-status")).Role(ui.RoleButton).Label(overallLabel).Cursor(ui.CursorPointer).
				Grow(1).MinWidth(0).Height(28).Padding(0, 4).Radius(radiusSmall).BorderWidth(0).AlignItems(ui.Center).Justify(ui.Start).Gap(sp2)
			a.coachTargets.ServiceStatus = svcBtn.Bounds()
			btnHovered, btnFocused := svcBtn.Hovered(), svcBtn.Focused()
			svcBtn.Background(kitui.HoverColor(svcBtn, "svc-foot-bg", ui.Transparent, tok.Hover)).Children(func() {
				kitui.StatusDot(c, &tok.Tokens, overallDot)
				homeText(c, overallLabel, homeMeta).SingleLine()
			}).OnClick(func() { a.servicePopover.hoverIntent().MarkClicked(); a.openSidebarServiceSettings() })
			a.syncServicePopoverHover(btnHovered, a.servicePopover.popoverPanelHover, btnFocused)
			a.sidebarServicePopover(c, svcBtn, overallDot, overallLabel)
			a.sidebarAppearanceButton(c)
		})
	})
}

func (a *App) openSidebarServiceSettings() {
	a.closeServicePopover()
	a.settingsOrigin, a.access.OpenProject, a.access.SettingsSection, a.monitor.Expanded = nil, "", "服务", false
	a.navigate("设置", 0)
}

func (a *App) closeServicePopover() {
	a.servicePopover.hoverIntent().SetOpen(false)
	a.servicePopover.PopoverOpen, a.servicePopover.popoverBtnHover, a.servicePopover.popoverPanelHover = false, false, false
}

func (a *App) syncServicePopoverHover(btnHover, panelHover, btnFocus bool) {
	intent := a.servicePopover.hoverIntent()
	if intent.Open() != a.servicePopover.PopoverOpen {
		intent.SetOpen(a.servicePopover.PopoverOpen)
	}
	a.servicePopover.popoverBtnHover, a.servicePopover.popoverPanelHover = btnHover, panelHover
	var updateFn func(func())
	if a.Update != nil {
		updateFn = func(fn func()) {
			a.Update(func() {
				if fn != nil {
					fn()
				}
				a.servicePopover.PopoverOpen = intent.Open()
			})
		}
	}
	intent.Sync(btnHover, panelHover, btnFocus, nil, a.servicePopover.panelBounds, updateFn)
	a.servicePopover.PopoverOpen = intent.Open()
}

func (a *App) sidebarServicePopover(c *ui.Context, anchor ui.Element, overallDot, overallLabel string) {
	if !a.servicePopover.PopoverOpen {
		return
	}
	a.syncSettingsTransport()
	checkedLabel := "尚未检查"
	if !a.monitor.LastCheckedAt.IsZero() {
		checkedLabel = "更新于 " + a.monitor.LastCheckedAt.Local().Format("15:04:05")
	}
	panelHovered := false
	ui.PopoverBase(c.Key("sidebar-service-popover"), anchor, &a.servicePopover.PopoverOpen, func(panel ui.Element) {
		panel.AttachTo(anchor, ui.AnchorTopStart, ui.AnchorBottomStart).Margin(0, 0, 8, 0).Width(312).Padding(0).Gap(0).
			Radius(radiusPopover).Background(tok.BgElevated).Border(1, tok.Border).Shadow(0, 10, 28, 0, tok.ShadowLift).Label("服务组件状态").Transition(kitui.DialogTransition())
		panelHovered = panel.Hovered() || panel.FocusWithin()
		a.servicePopover.panelBounds = panel.Bounds()
		panel.Children(func() {
			ui.Row(c).FillWidth().Padding(sp3, sp3, sp2, sp3).Gap(sp2).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				kitui.StatusDot(c, &tok.Tokens, overallDot)
				ui.Text(c, overallLabel).Font(fontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
				ui.Spacer(c)
				ui.Text(c, checkedLabel).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
			})
			components := a.settingsController.ServiceComponents()
			ui.Column(c).FillWidth().Padding(sp1, sp3).Gap(1).Dividers(1, tok.Border).Children(func() {
				for _, comp := range components {
					ui.Row(c).FillWidth().Padding(sp2, 0).Gap(sp2).AlignItems(ui.Start).Children(func() {
						ui.Box(c).Padding(4, 0, 0, 0).Shrink(0).Children(func() { kitui.StatusDot(c, &tok.Tokens, comp.DotState) })
						ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
								ui.Text(c, comp.Name).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text1).LineHeight(1.35).Grow(1).MinWidth(0).SingleLine()
								ui.Text(c, comp.StatusText).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(comp.StatusColor).Shrink(0).SingleLine()
							})
							if comp.CompactMetrics != "" {
								ui.Text(c, comp.CompactMetrics).Font(fontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).LineHeight(1.4)
							}
						})
					})
				}
			})
			ui.Row(c).FillWidth().Padding(sp2, sp3).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
				detailBtn := ui.ButtonBase(c.Key("sp-go-service")).Role(ui.RoleButton).Label("在设置中查看详情").Cursor(ui.CursorPointer).
					FillWidth().Height(28).Padding(0, sp2).Radius(radius).BorderWidth(0).AlignItems(ui.Center).Justify(ui.SpaceBetween)
				detailBtn.Background(kitui.HoverColor(detailBtn, "sp-go-bg", ui.Transparent, tok.AccentSofter)).Children(func() {
					ui.Text(c, "在设置中查看详情").Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Accent).SingleLine()
					ui.Icon(c, kitui.IconChev).FontSize(14).TextColor(tok.Accent).Shrink(0)
				}).OnClick(a.openSidebarServiceSettings)
			})
		})
	})
	a.syncServicePopoverHover(a.servicePopover.popoverBtnHover, panelHovered, false)
}

type servicePopoverState struct {
	PopoverOpen, popoverBtnHover, popoverPanelHover bool
	panelBounds                                     ui.Rect
	intent                                          *kitui.HoverIntent
}

func (s *servicePopoverState) hoverIntent() *kitui.HoverIntent {
	if s.intent == nil {
		s.intent = kitui.DefaultHoverIntent()
	}
	return s.intent
}
