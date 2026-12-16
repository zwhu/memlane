package app

import (
	kitui "github.com/zwhu/memlane/kit/ui"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

func (a *App) isExternalManagedStore() bool {
	return !a.settingsController.InitialSetup() && a.configError == "" && a.Config.FirstInstall == nil &&
		a.Config.ConfigFile != "" && settings.HasServiceMonitorEndpoint(a.Config)
}

func (a *App) isExternalManagedStoreStopped() bool {
	if !a.isExternalManagedStore() || a.monitor.EngineStatus == "已连接" ||
		a.monitor.State == "ready" || a.monitor.State == "starting" || a.monitor.State == "unknown" ||
		a.monitor.ControlReachable {
		return false
	}
	if a.monitor.ControlErrorKind == "auth" || a.monitor.ControlErrorKind == "response" ||
		a.monitor.HealthErrorKind == "auth" || a.monitor.HealthErrorKind == "response" {
		return false
	}
	if a.monitor.Snapshot.GatewayHealthy() && !a.monitor.ControlChecked {
		return false
	}
	return a.monitor.ConsecutiveFailures > 0 || a.monitor.State == "degraded" || a.monitor.State == "exited" ||
		(a.monitor.ControlChecked && !a.monitor.ControlReachable) ||
		(a.monitor.EngineStatus != "" && a.monitor.EngineStatus != "尚未检查" && a.monitor.EngineStatus != "启动中" && a.monitor.EngineStatus != "状态未知")
}

func (a *App) recheckExternalStoreConnection() {
	if !a.isExternalManagedStore() {
		return
	}
	a.externalStorePollPaused, a.externalStoreNotice = false, ""
	a.settingsController.EnableServicePolling(true)
	a.health()
	a.RefreshProjectDirectory()
	switch a.page {
	case "总览":
		a.loadOverview()
	case "设置":
		a.RefreshIntegrations()
	}
}

func (a *App) openServiceSettings() {
	a.settingsOrigin = nil
	a.access.OpenProject = ""
	a.access.SettingsSection = "服务"
	a.navigate("设置", 0)
}

func externalStoreCommands(config Config) (start, recover string) {
	target := " --config '" + strings.ReplaceAll(config.ConfigFile, "'", "'\"'\"'") + "'"
	return "sh scripts/go.sh run ./cmd/memlane dev start --no-ui" + target,
		"sh scripts/go.sh run ./cmd/memlane dev recover" + target
}

type bannerSurface struct{ bg, border, accent ui.Color }

func dualStateBannerSurface(dotState string) bannerSurface {
	tint := func(col ui.Color, darkBg, lightBg, darkBd, lightBd float32) bannerSurface {
		if tok.Dark {
			return bannerSurface{bg: col.Alpha(darkBg), border: col.Alpha(darkBd), accent: col}
		}
		return bannerSurface{bg: col.Alpha(lightBg), border: col.Alpha(lightBd), accent: col}
	}
	switch dotState {
	case "run":
		return tint(tok.Accent, 0.11, 0.06, 0.26, 0.20)
	case "warn":
		return tint(tok.Warning, 0.10, 0.07, 0.26, 0.22)
	default:
		return tint(tok.Danger, 0.10, 0.06, 0.26, 0.20)
	}
}

func (a *App) externalStoreStoppedBanner(c *ui.Context) {
	if !a.isExternalManagedStoreStopped() {
		return
	}
	start, recover := externalStoreCommands(a.Config)
	surface := dualStateBannerSurface("warn")
	ui.Column(c.Key("external-store-stopped")).FillWidth().Shrink(0).
		Padding(sp3, sp4, sp3, sp6).Gap(sp2).
		Background(surface.bg).BorderWidth(0, 0, 1, 0).BorderColor(surface.border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.StatusDot(c, &tok.Tokens, "warn")
			ui.Text(c, "外部托管记忆库服务尚未运行").Font(fontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1)
		})
		ui.Text(c, "当前配置指向已有外部或开发态记忆库，缺少 first_install 托管标记。为保护现有库归属与数据安全，打包版应用不会自动启动或接管该后台服务。").
			Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.5)
		ui.Text(c, "在 Memlane 项目目录执行启动命令。若重启后残留旧归属记录，先执行恢复命令。").
			Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
		ui.Column(c).FillWidth().Padding(sp2, sp3).Gap(sp1).Radius(radius).
			Background(tok.Bg).Border(1, tok.Border).Children(func() {
			for _, command := range []string{start, recover} {
				ui.Text(c, command).Font(fontMono).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text1).LineHeight(1.45)
			}
		})
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallPrimaryButton(c, &tok.Tokens, "重新检查连接", a.recheckExternalStoreConnection).Disabled(a.monitor.Polling)
			kitui.SmallButton(c, &tok.Tokens, "复制启动命令", kitui.IconCopy, func() {
				c.WriteClipboard(start)
				a.externalStoreNotice = "已复制启动命令"
			})
			kitui.SmallButton(c, &tok.Tokens, "复制恢复命令", kitui.IconCopy, func() {
				c.WriteClipboard(recover)
				a.externalStoreNotice = "已复制恢复命令"
			})
			if a.externalStoreNotice != "" {
				ui.Text(c, a.externalStoreNotice).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3)
			}
		})
	})
}

func renderDualStateBanner(c *ui.Context, key, dotState, headline, subline string, actions func()) {
	surface := dualStateBannerSurface(dotState)
	ui.Row(c.Key(key)).FillWidth().Shrink(0).
		Padding(sp3, sp4, sp3, sp6).Gap(sp4).AlignItems(ui.Center).
		Background(surface.bg).BorderWidth(0, 0, 1, 0).BorderColor(surface.border).Children(func() {
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Gap(sp2).Children(func() {
			ui.Box(c).Padding(6, 0, 0, 0).Shrink(0).Children(func() { kitui.StatusDot(c, &tok.Tokens, dotState) })
			ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
				ui.Text(c, headline).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.4)
				if subline != "" {
					ui.Text(c, subline).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
				}
			})
		})
		ui.Row(c).AlignItems(ui.Center).Gap(sp2).Shrink(0).Children(actions)
	})
}

func (a *App) localRuntimeStartingBanner(c *ui.Context) {
	if a.access.Loaded || !a.settingsController.LocalRuntimeStarting() {
		return
	}
	renderLocalRuntimeStartingBanner(c)
}

func renderLocalRuntimeStartingBanner(c *ui.Context) {
	renderDualStateBanner(c, "local-runtime-starting", "run",
		"正在启动本地记忆服务",
		"服务就绪后会自动加载项目与记忆数据。",
		nil)
}

func (a *App) serviceDualStateBanner(c *ui.Context) {
	if a.isExternalManagedStoreStopped() {
		return
	}
	summary := a.settingsController.DualStateSummary()
	if !summary.GatewayHealthy {
		return
	}
	if summary.EngineStarting {
		subline := ""
		if counts := summary.QueueCountsText(); counts != "" {
			subline = "采集与提炼队列中，" + counts + "。"
		}
		renderDualStateBanner(c, "service-engine-starting", "run",
			"记忆引擎正在启动，已可正常浏览历史记忆并继续采集对话。", subline, func() {
				kitui.SmallButton(c, &tok.Tokens, "查看服务详情", nil, a.openServiceSettings)
			})
		return
	}
	if !summary.ExtractionPaused && !summary.EngineFault {
		return
	}
	key, dotState, headline := "service-engine-fault", "fail", "记忆引擎连接异常，历史浏览与对话采集仍可继续。"
	if summary.ExtractionPaused {
		key, headline = "service-extraction-paused", "继续接收新消息，暂缓启动新提炼任务。"
		if counts := summary.QueueCountsText(); counts != "" {
			headline += "采集与提炼队列中，" + counts + "。"
		}
		if a.monitor.State != "exited" && a.monitor.State != "degraded" {
			dotState = "warn"
		}
	}
	subline := ""
	if summary.Reason != "" {
		subline = "原因：" + summary.Reason
	}
	renderDualStateBanner(c, key, dotState, headline, subline, func() {
		kitui.SmallButton(c, &tok.Tokens, "查看服务与日志", nil, a.openServiceSettings)
		kitui.SmallButton(c, &tok.Tokens, "重新检查", kitui.IconRefresh, a.health).Disabled(a.monitor.Polling)
	})
}

func (a *App) diskUpdateBanner(c *ui.Context) {
	a.pendingUpdateFailedBanner(c)
	a.updateRelaunchConfirmDialog(c)
	if !a.diskUpdatePending {
		return
	}
	renderDualStateBanner(c, "disk-update-pending", "warn",
		"检测到新版本已写入磁盘",
		"重启应用以切换至新版客户端与后台服务，未保存的修改请先保存或完成。",
		func() {
			kitui.SmallPrimaryButton(c, &tok.Tokens, "立即重启生效", func() {
				if a.RelaunchAppFn != nil {
					a.RelaunchAppFn()
				}
			})
		})
}
