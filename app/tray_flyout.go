package app

import (
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

var v4IconWindow = kitui.IconSVG(`<rect x="3" y="4" width="14" height="12" rx="2"/><path d="M3 8h14"/>`)

// 32x32 (@2x Retina) slim tilted Fusion H1 sea otter silhouettes (H1-C) with corner status dots.
//
//go:embed brand_icons/tray_healthy.png
var trayIconHealthy []byte

//go:embed brand_icons/tray_warn_light.png
var trayIconWarnLight []byte

//go:embed brand_icons/tray_warn_dark.png
var trayIconWarnDark []byte

//go:embed brand_icons/tray_danger_light.png
var trayIconDangerLight []byte

//go:embed brand_icons/tray_danger_dark.png
var trayIconDangerDark []byte

const (
	TrayFlyoutWidth     = 300
	TrayFlyoutMinHeight = 240
	TrayFlyoutMaxHeight = 480
	trayAlertRowHeight  = 28
	trayAlertGap        = 4
)

func (a *App) SetTrayDark(dark bool) { a.desktopPrefs.TrayDark = dark }

func trayDualStateLabelFor(dual settings.DualStateSummary) string {
	if !dual.GatewayHealthy {
		return ""
	}
	counts := dual.QueueCountsText()
	switch {
	case dual.EngineStarting:
		if counts != "" {
			return "采集正常，引擎启动中 · " + counts
		}
		return "采集正常，引擎启动中"
	case dual.ExtractionPaused:
		if counts != "" {
			return "新提炼暂缓 · " + counts
		}
		return "继续接收消息，新提炼暂缓"
	case dual.EngineFault:
		return "采集正常，引擎异常"
	default:
		return ""
	}
}

func (a *App) trayHookErrors() int {
	if a.monitor.Snapshot != nil && a.monitor.Snapshot.Summary != nil {
		return a.monitor.Snapshot.Summary.HookErrorsCount
	}
	return 0
}

func (a *App) trayLowDisk() bool {
	return a.monitor.Snapshot != nil && a.monitor.Snapshot.Disk != nil && a.monitor.Snapshot.Disk.Low
}

func (a *App) trayEngineUnhealthy() bool {
	s := a.monitor.EngineStatus
	return s != "" && s != "已连接" && s != "尚未检查" && s != "启动中" && s != "状态未知"
}

func (a *App) trayStatusLevelFor(dual settings.DualStateSummary) string {
	summary := a.settingsController.TrayQueueSummary()
	switch {
	case (a.monitor.ControlChecked && !a.monitor.ControlReachable) || summary.HasErrorAlert:
		return "danger"
	case !dual.EngineStarting && (a.monitor.State == "degraded" || a.monitor.State == "exited" || a.trayEngineUnhealthy()):
		return "danger"
	case dual.EngineStarting || dual.ExtractionPaused || dual.EngineFault || a.monitor.State == "warning" || a.monitor.State == "unknown" || a.trayLowDisk() || a.trayHookErrors() > 0 || len(summary.Alerts) > 0:
		return "warn"
	default:
		return "ok"
	}
}

func (a *App) trayStatusLevel() string { return a.trayStatusLevelFor(a.settingsController.DualStateSummary()) }

// TrayIconState returns the cached 32x32 PNG bytes, template flag, and tooltip for the menu bar icon.
func (a *App) TrayIconState() (pngBytes []byte, isTemplate bool, tooltip string) {
	dual := a.settingsController.DualStateSummary()
	dualLabel := trayDualStateLabelFor(dual)
	pick := func(dark, light []byte, fallback string) ([]byte, bool, string) {
		icon := light
		if a.desktopPrefs.TrayDark {
			icon = dark
		}
		if dualLabel != "" {
			return icon, false, "Memlane · " + dualLabel
		}
		return icon, false, fallback
	}
	switch a.trayStatusLevelFor(dual) {
	case "danger":
		return pick(trayIconDangerDark, trayIconDangerLight, "Memlane · 服务或项目存在异常")
	case "warn":
		return pick(trayIconWarnDark, trayIconWarnLight, "Memlane · 有待处理提醒")
	default:
		return trayIconHealthy, true, "Memlane"
	}
}

func (a *App) trayOverallServiceStatusFor(dual settings.DualStateSummary) (dotState, label string) {
	if dual.GatewayHealthy {
		switch {
		case dual.EngineStarting:
			return "run", "采集正常，引擎启动中"
		case dual.ExtractionPaused:
			if a.monitor.State == "exited" || a.monitor.State == "degraded" {
				return "fail", "继续采集，新提炼暂缓"
			}
			return "warn", "继续采集，新提炼暂缓"
		case dual.EngineFault:
			return "fail", trayDualStateLabelFor(dual)
		}
	}
	switch {
	case a.monitor.State == "starting" || a.monitor.EngineStatus == "启动中":
		return "run", "服务 · 启动中"
	case a.monitor.State == "exited":
		return "fail", "服务 · 已停止"
	case a.monitor.State == "degraded" || a.trayEngineUnhealthy() || (a.monitor.ControlChecked && !a.monitor.ControlReachable):
		return "fail", "服务 · 异常"
	case a.monitor.State == "warning" || a.trayLowDisk() || a.trayHookErrors() > 0:
		return "warn", "服务 · 需关注"
	case a.monitor.State == "unknown" || a.monitor.EngineStatus == "状态未知":
		return "neutral", "服务 · 状态未知"
	case a.monitor.State == "ready" || a.monitor.EngineStatus == "已连接":
		return "ok", "服务 · 已连接"
	default:
		return "neutral", "服务 · 待检查"
	}
}

func (a *App) trayOverallServiceStatus() (string, string) {
	return a.trayOverallServiceStatusFor(a.settingsController.DualStateSummary())
}

func (a *App) trayChannelStatus() (string, string, ui.Color) {
	a.syncSettingsTransport()
	comp := a.settingsController.ServiceChannelComponent()
	return comp.DotState, comp.CompactStatus, comp.StatusColor
}

func (a *App) showWindowFromTray() {
	if a.HideTrayFlyoutFn != nil {
		a.HideTrayFlyoutFn()
	}
	if a.ShowMainWindowFn != nil {
		a.ShowMainWindowFn()
	}
}

func (a *App) openSettingsFromTray(section string) {
	a.showWindowFromTray()
	a.settingsOrigin, a.access.OpenProject, a.access.SettingsSection = nil, "", section
	a.navigate("设置", 0)
}

func trayWrappedLinesHeight(text string) int {
	h := 0
	for _, line := range strings.Split(text, "\n") {
		h += 16 * max(1, (len([]rune(line))+23)/24)
	}
	return h
}

// TrayFlyoutHeight fits the flyout sections at the menu bar width.
func (a *App) TrayFlyoutHeight() int {
	const header, summaryRow, settingsHeight, footer, borderAndBuffer = 44, 38, 168, 44, 8
	summary := a.settingsController.TrayQueueSummary()
	alerts := 41
	if n := len(summary.Alerts); n > 0 {
		alerts = 34 + n*(trayAlertRowHeight+trayAlertGap)
	}
	if n := len(summary.Progress); n > 0 {
		alerts += 21 + n*(trayAlertRowHeight+trayAlertGap)
	}
	height := header + summaryRow + alerts + settingsHeight + footer + borderAndBuffer
	if a.trayLowDisk() {
		height += 58
	}
	dual := a.settingsController.DualStateSummary()
	if dual.GatewayHealthy && (dual.EngineStarting || dual.ExtractionPaused || dual.EngineFault) {
		height += 38
		if counts := dual.QueueCountsText(); dual.Work != nil && counts != "" {
			height += 4 + 16*((len([]rune(counts))+23)/24)
		}
		if !dual.EngineStarting && dual.Reason != "" {
			height += trayWrappedLinesHeight(dual.Reason)
		}
	}
	if a.KeepAliveOnQuit() {
		height += 30
	}
	if msg := a.desktopPrefs.LoginError; msg != "" {
		height += 6 + trayWrappedLinesHeight(msg)
	}
	return max(TrayFlyoutMinHeight, min(TrayFlyoutMaxHeight, height))
}

// TrayFlyoutView renders the custom V4 menu bar flyout.
func (a *App) TrayFlyoutView(c *ui.Context) {
	applyAppearance(a.effectiveDark(c.Theme().Dark))
	dual := a.settingsController.DualStateSummary()
	ui.Themed(c, homeTheme).Fill().FontWeight(400).Background(tok.BgElevated).Children(func() {
		ui.Column(c.Key("tray-flyout-root")).Fill().Background(tok.BgElevated).Border(1, tok.Border).Radius(10).Clip().Children(func() {
			a.trayFlyoutHeader(c, dual)
			ui.Scroll(c.Key("tray-flyout-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(0).Children(func() {
					a.trayFlyoutDualStateSection(c, dual)
					a.trayFlyoutSummarySection(c)
					a.trayFlyoutAlertsSection(c)
					a.trayFlyoutQuickSettingsSection(c)
				})
			})
			a.trayFlyoutFooter(c)
		})
	})
}

func (a *App) trayFlyoutHeader(c *ui.Context, dual settings.DualStateSummary) {
	dotState, statusLabel := a.trayOverallServiceStatusFor(dual)
	ui.Row(c.Key("tray-head")).FillWidth().Shrink(0).Padding(sp2, sp3).Gap(sp2).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		ui.Image(c, tok.BrandMark).Size(18, 18).Fit(ui.Contain).Shrink(0)
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.StatusDot(c, &tok.Tokens, dotState)
			ui.Text(c, statusLabel).Font(fontUI).FontSize(fsFootnote).FontWeight(550).TextColor(tok.Text1).SingleLine()
		})
		trayIconButton(c, "tray-open-window", "打开主窗口", v4IconWindow, a.showWindowFromTray)
		trayIconButton(c, "tray-open-search", "⌘K 搜索", kitui.IconSearch, func() {
			if a.HideTrayFlyoutFn != nil {
				a.HideTrayFlyoutFn()
			}
			if a.OpenGlobalSearchFn != nil {
				a.OpenGlobalSearchFn()
				return
			}
			if a.ShowMainWindowFn != nil {
				a.ShowMainWindowFn()
			}
			a.OpenSearch()
		})
	})
}

func trayIconButton(c *ui.Context, key, label string, icon *ui.SVG, fn func()) ui.Element {
	btn := ui.ButtonBase(c.Key(key)).Role(ui.RoleButton).Label(label).Tooltip(label).Cursor(ui.CursorPointer).
		Size(24, 24).Radius(radiusSmall).BorderWidth(0).AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
	btn.Background(kitui.HoverColor(btn, key+"-bg", ui.Transparent, tok.Hover))
	kitui.ButtonPress(btn, 0.92)
	col := tok.Text2
	if btn.Hovered() {
		col = tok.Text1
	}
	return btn.Children(func() { ui.Icon(c, icon).FontSize(14).TextColor(col) }).OnClick(fn)
}

func (a *App) trayFlyoutDualStateSection(c *ui.Context, dual settings.DualStateSummary) {
	label := trayDualStateLabelFor(dual)
	if !dual.GatewayHealthy || label == "" {
		return
	}
	title, details := label, ""
	if dual.Work != nil {
		if details = dual.QueueCountsText(); details != "" {
			title, _, _ = strings.Cut(label, " · ")
		}
	}
	dotState := "warn"
	if dual.EngineStarting {
		dotState = "run"
	} else if dual.EngineFault || a.monitor.State == "exited" || a.monitor.State == "degraded" {
		dotState = "fail"
	}
	surface := dualStateBannerSurface(dotState)
	row := ui.ButtonBase(c.Key("tray-dual-state")).Role(ui.RoleButton).Label(label).Cursor(ui.CursorPointer).
		FillWidth().Padding(sp2, sp3).Gap(sp1).BorderWidth(0, 0, 1, 0).BorderColor(surface.border).AlignItems(ui.Stretch).Justify(ui.Start)
	row.Background(kitui.HoverColor(row, "tray-dual-state-bg", surface.bg, tok.Hover)).Children(func() {
		ui.Column(c).FillWidth().Gap(sp1).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				kitui.StatusDot(c, &tok.Tokens, dotState)
				ui.Text(c, title).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text1).SingleLine().Grow(1).MinWidth(0)
				ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(tok.Text3).Shrink(0)
			})
			if details != "" {
				ui.Text(c, details).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text1).LineHeight(1.4)
			}
			if !dual.EngineStarting && dual.Reason != "" {
				ui.Text(c, dual.Reason).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text2).LineHeight(1.4)
			}
		})
	}).OnClick(func() { a.openSettingsFromTray("服务") })
}

func (a *App) trayFlyoutSummarySection(c *ui.Context) {
	todayText := "—"
	if count, known := a.trayTodayMemoryStatus(time.Now()); known {
		todayText = fmt.Sprintf("%d 条", count)
	}
	ui.Column(c.Key("tray-summary")).FillWidth().Padding(sp2, sp3).Gap(sp2).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		kitui.MetricRow(c, &tok.Tokens, "今日新增记忆", todayText, true, nil).
			Tooltip("按原始记录日期统计，与总览「今天新增」口径一致")
		if a.trayLowDisk() {
			kitui.AlertBanner(c, &tok.Tokens, "tray-low-disk", "warn", "磁盘空间偏低", "请前往「设置 › 服务」查看可用空间", nil)
		}
	})
}

func trayRowButton(c *ui.Context, key, bgKey, label string, minH, padX float32, fn func(), body func(hovered bool)) {
	btn := ui.ButtonBase(c.Key(key)).Role(ui.RoleButton).Label(label).Cursor(ui.CursorPointer).
		FillWidth().MinHeight(minH).Padding(sp1, padX).Gap(sp2).Radius(radiusSmall).BorderWidth(0).
		AlignItems(ui.Center).Justify(ui.Start)
	btn.Background(kitui.HoverColor(btn, bgKey, ui.Transparent, tok.Hover))
	kitui.ButtonPress(btn, 0.99)
	hovered := btn.Hovered()
	btn.Children(func() { body(hovered) }).OnClick(fn)
}

func (a *App) trayFlyoutAlertsSection(c *ui.Context) {
	summary := a.settingsController.TrayQueueSummary()
	queueRow := func(key, bgKey, ariaLabel, dotState, name, badgeText, badgeTone string, projectIndex int) {
		trayRowButton(c, key, bgKey, ariaLabel, trayAlertRowHeight, sp2, func() {
			a.showWindowFromTray()
			if projectIndex >= 0 {
				a.openProjectQueueStatus(projectIndex)
			}
		}, func(bool) {
			kitui.StatusDot(c, &tok.Tokens, dotState)
			ui.Text(c, name).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine().Grow(1).MinWidth(0)
			kitui.Badge(c, &tok.Tokens, badgeText, badgeTone)
			ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(tok.Text4).Shrink(0)
		})
	}
	ui.Column(c.Key("tray-alerts")).FillWidth().Padding(sp2, sp3).Gap(trayAlertGap).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		if len(summary.Alerts) == 0 {
			kitui.StatusRow(c, &tok.Tokens, kitui.StatusRowOptions{Key: "tray-all-ok", State: "ok", Label: "所有项目消息状态正常"}).MinHeight(24)
		} else {
			ui.Text(c, "项目待处理提醒").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3).SingleLine()
			for _, al := range summary.Alerts {
				dotState, badgeTone := "warn", "warn"
				if al.ErrorCount > 0 {
					dotState, badgeTone = "fail", "danger"
				}
				queueRow("tray-alert-"+al.ProjectID, "tray-alert-bg", fmt.Sprintf("打开项目提醒：%s", al.ProjectName),
					dotState, al.ProjectName, fmt.Sprintf("%d 项待处理", al.ActionCount+al.ErrorCount), badgeTone, al.ProjectIndex)
			}
		}
		if len(summary.Progress) > 0 {
			ui.Row(c).FillWidth().Padding(sp1, 0, 0, 0).Children(func() {
				ui.Text(c, "进行中与待提炼").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3).SingleLine()
			})
			for _, prog := range summary.Progress {
				queueRow("tray-progress-"+prog.ProjectID, "tray-progress-bg", fmt.Sprintf("查看项目进度：%s", prog.ProjectName),
					"run", prog.ProjectName, fmt.Sprintf("%d 项进行中", prog.Count), "accent", prog.ProjectIndex)
			}
		}
	})
}

func (a *App) trayFlyoutQuickSettingsSection(c *ui.Context) {
	selected, keepAlive, openAtLogin := appearanceModeIndex(a.AppearancePreference()), a.KeepAliveOnQuit(), a.OpenAtLogin()
	notify := func() {
		if a.Update != nil {
			a.Update(nil)
		}
	}
	settingRow := func(minH float32, label string, ctrl func()) {
		ui.Row(c).FillWidth().MinHeight(minH).AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Text(c, label).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text1).SingleLine()
			ui.Spacer(c)
			ctrl()
		})
	}
	navLink := func(key, label, section string) {
		trayRowButton(c, key, key+"-bg", label, 26, sp1, func() { a.openSettingsFromTray(section) }, func(hovered bool) {
			txtCol, chevCol := tok.Text2, tok.Text4
			if hovered {
				txtCol, chevCol = tok.Text1, tok.Text2
			}
			ui.Text(c, label).Font(fontUI).FontSize(fsFootnote).TextColor(txtCol).SingleLine().Grow(1).MinWidth(0)
			ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(chevCol).Shrink(0)
		})
	}
	ui.Column(c.Key("tray-settings")).FillWidth().Padding(sp2, sp3).Gap(sp1).Children(func() {
		settingRow(28, "外观", func() {
			kitui.Segmented(c, &tok.Tokens, "tray-appearance", "外观模式", &selected, []string{"跟随系统", "浅色", "深色"}, func() {
				a.setAppearancePreference(appearanceModes[selected])
				notify()
			})
		})
		settingRow(26, "退出时保持后台运行", func() {
			kitui.Switch(c, &tok.Tokens, "tray-keep-alive", &keepAlive, "", func() {
				a.SetKeepAliveOnQuit(keepAlive)
				notify()
			}).Label("退出时保持后台运行开关")
		})
		settingRow(26, "登录时静默启动", func() {
			kitui.Switch(c, &tok.Tokens, "tray-open-at-login", &openAtLogin, "", func() {
				a.ToggleOpenAtLogin(openAtLogin)
				notify()
			}).Label("登录时静默启动开关")
		})
		if a.desktopPrefs.LoginError != "" {
			ui.Text(c, a.desktopPrefs.LoginError).Font(fontUI).FontSize(fsCaption).TextColor(tok.Warning).LineHeight(1.4)
		}
		ui.Column(c).FillWidth().Padding(sp1, 0, 0, 0).Gap(0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
			navLink("tray-go-processing", "记忆提炼设置", "记忆提炼")
			navLink("tray-go-service", "服务与组件详情", "服务")
		})
	})
}

func (a *App) trayFlyoutFooter(c *ui.Context) {
	keepAlive, primaryLabel := a.KeepAliveOnQuit(), "退出并停止服务"
	if keepAlive {
		primaryLabel = "退出界面（后台保活）"
	}
	ui.Column(c.Key("tray-footer")).FillWidth().Shrink(0).Padding(sp2, sp3).Gap(sp1).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		kitui.OutlineButton(c, &tok.Tokens, primaryLabel, nil, func() { a.requestQuit(!keepAlive) }).
			Key("tray-quit-primary").FillWidth().Justify(ui.Center)
		if keepAlive {
			hardBtn := ui.ButtonBase(c.Key("tray-quit-hard")).Role(ui.RoleButton).Label("彻底停止并退出").Cursor(ui.CursorPointer).
				FillWidth().Height(24).Padding(0, sp2).Radius(radiusSmall).BorderWidth(0).AlignItems(ui.Center).Justify(ui.Center)
			hardBtn.Background(kitui.HoverColor(hardBtn, "tray-quit-hard-bg", ui.Transparent, tok.Danger.Alpha(0.10)))
			kitui.ButtonPress(hardBtn, 0.98)
			hardBtn.Children(func() {
				ui.Text(c, "彻底停止并退出").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Danger).SingleLine()
			}).OnClick(a.openForceQuitConfirm)
		}
	})
}

type trayTodayCacheKey struct {
	gen, monitorAt, overviewAt  uint64
	loaded, monitorHas          bool
	knowledgeCount, monitorCount int
	day                         string
}

type trayFlyoutCache struct {
	key                               trayTodayCacheKey
	todayCount                        int
	todayKnown, todayValid            bool
	todayComputations                 uint64
}

func (a *App) trayTodayMemoryCount(now time.Time) int {
	count, _ := a.trayTodayMemoryStatus(now)
	return count
}

func (a *App) trayTodayMemoryStatus(now time.Time) (int, bool) {
	v, day := &a.overviewState, now.Format("2006-01-02")
	var monitorHas bool
	var monitorCount int
	var monitorAt uint64
	if snap := a.monitor.Snapshot; snap != nil && snap.Summary != nil && snap.Summary.TodayKnowledgeCount != nil && snap.Summary.TodayDay == day {
		monitorHas, monitorCount, monitorAt = true, max(0, *snap.Summary.TodayKnowledgeCount), uint64(a.monitor.LastCheckedAt.UnixNano())
	}
	overviewHas := v.Loaded || len(v.Snapshot.Knowledge) > 0 || len(v.V2DayBuckets) > 0
	if !monitorHas && !overviewHas {
		return 0, false
	}
	totalCount := v.V2TotalKnowledge
	if totalCount == 0 {
		totalCount = len(v.Snapshot.Knowledge)
	}
	key := trayTodayCacheKey{
		gen: v.Generation, loaded: v.Loaded, knowledgeCount: totalCount, day: day,
		monitorHas: monitorHas, monitorCount: monitorCount, monitorAt: monitorAt, overviewAt: uint64(v.V2LoadedAt.UnixNano()),
	}
	tc := &a.trayCache
	if tc.todayValid && tc.key == key {
		return tc.todayCount, tc.todayKnown
	}
	count := monitorCount
	if !monitorHas || (overviewHas && v.Loaded && monitorAt < key.overviewAt) {
		count = a.overviewPageController().CachedBuckets(now)[day]
	}
	tc.key, tc.todayCount, tc.todayKnown, tc.todayValid = key, count, true, true
	tc.todayComputations++
	return count, true
}
