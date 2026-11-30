package app

import (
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
	a.externalStorePollPaused = false
	a.settingsController.EnableServicePolling(true)
	a.externalStoreNotice = ""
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
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	target := " --config " + quote(config.ConfigFile)
	return "sh scripts/go.sh run ./cmd/memlane dev start --no-ui" + target,
		"sh scripts/go.sh run ./cmd/memlane dev recover" + target
}

type bannerSurface struct {
	bg     ui.Color
	border ui.Color
	accent ui.Color
}

func dualStateBannerSurface(dotState string) bannerSurface {
	switch dotState {
	case "run":
		if tok.Dark {
			return bannerSurface{bg: tok.Accent.Alpha(0.11), border: tok.Accent.Alpha(0.26), accent: tok.Accent}
		}
		return bannerSurface{bg: tok.Accent.Alpha(0.06), border: tok.Accent.Alpha(0.20), accent: tok.Accent}
	case "warn":
		if tok.Dark {
			return bannerSurface{bg: tok.Warning.Alpha(0.10), border: tok.Warning.Alpha(0.26), accent: tok.Warning}
		}
		return bannerSurface{bg: tok.Warning.Alpha(0.07), border: tok.Warning.Alpha(0.22), accent: tok.Warning}
	default:
		if tok.Dark {
			return bannerSurface{bg: tok.Danger.Alpha(0.10), border: tok.Danger.Alpha(0.26), accent: tok.Danger}
		}
		return bannerSurface{bg: tok.Danger.Alpha(0.06), border: tok.Danger.Alpha(0.20), accent: tok.Danger}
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
			v4StatusDot(c, "warn")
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
			v4SmallPrimaryButton(c, "重新检查连接", a.recheckExternalStoreConnection).Disabled(a.monitor.Polling)
			v4SmallButton(c, "复制启动命令", v4IconCopy, func() {
				c.WriteClipboard(start)
				a.externalStoreNotice = "已复制启动命令"
			})
			v4SmallButton(c, "复制恢复命令", v4IconCopy, func() {
				c.WriteClipboard(recover)
				a.externalStoreNotice = "已复制恢复命令"
			})
			if a.externalStoreNotice != "" {
				ui.Text(c, a.externalStoreNotice).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3)
			}
		})
	})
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
		surface := dualStateBannerSurface("run")
		ui.Row(c.Key("service-engine-starting")).FillWidth().Shrink(0).
			Padding(sp3, sp4, sp3, sp6).Gap(sp4).AlignItems(ui.Center).
			Background(surface.bg).BorderWidth(0, 0, 1, 0).BorderColor(surface.border).Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Gap(sp2).Children(func() {
				ui.Box(c).Padding(6, 0, 0, 0).Shrink(0).Children(func() { v4StatusDot(c, "run") })
				ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
					ui.Text(c, "记忆引擎正在启动，已可正常浏览历史记忆并继续采集对话。").
						Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.4)
					if counts := summary.QueueCountsText(); counts != "" {
						ui.Text(c, "采集与提炼队列中，"+counts+"。").
							Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
					}
				})
			})
			ui.Row(c).AlignItems(ui.Center).Gap(sp2).Shrink(0).Children(func() {
				v4SmallButton(c, "查看服务详情", nil, a.openServiceSettings)
			})
		})
		return
	}
	if a.page == "设置" && a.settingsController.ShowsHandoffPauseInline(summary) {
		return
	}
	if !summary.ExtractionPaused && !summary.EngineFault {
		return
	}
	headline := "记忆引擎连接异常，历史浏览与对话采集仍可继续。"
	dotState := "fail"
	key := "service-engine-fault"
	if summary.ExtractionPaused {
		key = "service-extraction-paused"
		headline = "继续接收新消息，暂缓启动新提炼任务。"
		if counts := summary.QueueCountsText(); counts != "" {
			headline += "采集与提炼队列中，" + counts + "。"
		}
		if a.monitor.State != "exited" && a.monitor.State != "degraded" {
			dotState = "warn"
		}
	}
	surface := dualStateBannerSurface(dotState)
	ui.Row(c.Key(key)).FillWidth().Shrink(0).
		Padding(sp3, sp4, sp3, sp6).Gap(sp4).AlignItems(ui.Center).
		Background(surface.bg).BorderWidth(0, 0, 1, 0).BorderColor(surface.border).Children(func() {
		ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Gap(sp2).Children(func() {
			ui.Box(c).Padding(6, 0, 0, 0).Shrink(0).Children(func() { v4StatusDot(c, dotState) })
			ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
				ui.Text(c, headline).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.4)
				if summary.Reason != "" {
					ui.Text(c, "原因："+summary.Reason).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
				}
			})
		})
		ui.Row(c).AlignItems(ui.Center).Gap(sp2).Shrink(0).Children(func() {
			v4SmallButton(c, "查看服务与日志", nil, a.openServiceSettings)
			v4SmallButton(c, "重新检查", v4IconRefresh, a.health).Disabled(a.monitor.Polling)
		})
	})
}
