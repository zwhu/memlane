package settings

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func settingsListSurface(tok *kitui.Tokens, c *ui.Context, content func()) {
	ui.Column(c).FillWidth().Gap(0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(content)
}

type ServiceComponentView struct {
	ID, Name, DotState, StatusText string
	StatusColor                    ui.Color
	CompactStatus, CompactMetrics  string
	DetailMetrics                  string
}

func serviceStatusColor(tok *kitui.Tokens, dotState string) ui.Color {
	switch dotState {
	case "ok":
		return tok.Text2
	case "run":
		return tok.Accent
	case "warn":
		return tok.Warning
	case "fail":
		return tok.Danger
	default:
		return tok.Text3
	}
}

func FormatDiskThreshold(limitBytes int64, fallback string) string {
	const gib = 1024 * 1024 * 1024
	if limitBytes <= 0 {
		return fallback
	}
	if limitBytes%gib == 0 {
		return fmt.Sprintf("%d GiB", limitBytes/gib)
	}
	return FormatBytesCompact(limitBytes)
}

func completionSourceLabel(m ServiceMonitorState) string {
	provider := strings.TrimSpace(m.CompletionProvider)
	if provider == "" {
		return ""
	}
	label := connectionName(provider)
	if model := strings.TrimSpace(m.CompletionModel); model != "" {
		return label + " · " + model
	}
	if m.CompletionAgentDefault {
		return label + " 默认"
	}
	return label
}

func (a *Controller) hasChannelComponent() bool {
	return a.isSetupOnlyRuntime() || a.monitor.CompletionStatus == SetupOnlyCompletion ||
		a.EffectiveCompletionURL() != "" || (a.monitor.Snapshot != nil && a.monitor.Snapshot.Processes["completion"].PID > 0)
}

func (a *Controller) ServiceControlComponent() ServiceComponentView {
	tok, m := a.tokens(), &a.monitor
	dot, status := "neutral", "待检查"
	switch {
	case a.config.ProjectControl == nil && !m.ControlChecked && m.Snapshot == nil:
		dot, status = "neutral", "未配置"
	case m.State == "warning":
		dot, status = "warn", "短暂波动"
	case m.ControlChecked && !m.ControlReachable:
		dot, status = "fail", "异常"
	case m.ControlReachable || m.Snapshot != nil:
		switch m.State {
		case "starting":
			dot, status = "run", "启动中"
		case "unknown":
			dot, status = "neutral", "状态未知"
		case "exited":
			dot, status = "fail", "服务已退出"
		case "degraded":
			dot, status = "fail", "响应异常"
		default:
			dot, status = "ok", "已连接"
		}
	}
	compactStatus := status
	if dot == "ok" && m.HasControlLatency {
		compactStatus = "已连接 · " + FormatDurationCompact(m.ControlLatencyMs)
	}
	var compactParts []string
	if m.ControlReachable && m.HasControlLatency {
		compactParts = append(compactParts, "延迟 "+FormatDurationCompact(m.ControlLatencyMs))
	}
	if m.Snapshot != nil {
		proc, ok := m.Snapshot.Processes["project_control"]
		if !ok {
			proc, ok = m.Snapshot.Processes["control"]
		}
		if ok && proc.RSSBytes != nil {
			compactParts = append(compactParts, "内存 "+FormatBytesMB(*proc.RSSBytes))
		}
		if s := m.Snapshot.Summary; s != nil {
			compactParts = append(compactParts, fmt.Sprintf("项目 %d 个", s.ProjectsCount))
			if s.HookErrorsCount > 0 {
				compactParts = append(compactParts, fmt.Sprintf("Hook 未记录 %d 项", s.HookErrorsCount))
			}
		}
	}
	detailParts := append([]string(nil), compactParts...)
	if m.Snapshot != nil && m.Snapshot.Summary != nil {
		s := m.Snapshot.Summary
		if (!a.hasChannelComponent() || m.CompletionStatus == CompletionInactiveStatus) && s.RecentProcessingMs != nil {
			detailParts = append(detailParts, "最近模型生成 "+FormatDurationCompact(*s.RecentProcessingMs))
		}
		if s.GenerationReceiptVerified != nil {
			if *s.GenerationReceiptVerified {
				detailParts = append(detailParts, "配置回执一致")
			} else {
				detailParts = append(detailParts, "配置回执待核对")
			}
		}
	}
	if a.config.ProjectControl != nil {
		if addr := SanitizedMonitorURL(a.config.ProjectControl.URL); addr != "" && addr != "未配置" {
			detailParts = append(detailParts, addr)
		}
	}
	return ServiceComponentView{
		ID: "control", Name: "接入网关", DotState: dot, StatusText: status, StatusColor: serviceStatusColor(tok, dot),
		CompactStatus: compactStatus, CompactMetrics: strings.Join(compactParts, " · "), DetailMetrics: strings.Join(detailParts, " · "),
	}
}

func (a *Controller) ServiceChannelComponent() ServiceComponentView {
	tok, m := a.tokens(), &a.monitor
	setupOnly, completionURL := a.isSetupOnlyRuntime() || m.CompletionStatus == SetupOnlyCompletion, a.EffectiveCompletionURL()
	dot, status := "neutral", "待检查"
	switch {
	case setupOnly:
		dot, status = "neutral", "待配置提炼"
	case m.CompletionStatus == CompletionInactiveStatus:
		dot, status = "neutral", "未启用"
	case m.CompletionStatus == "未配置" || (completionURL == "" && m.CompletionStatus == ""):
		dot, status = "neutral", "未配置"
	case strings.HasPrefix(m.CompletionStatus, "端点已连接"):
		dot, status = "ok", "已连接"
	case m.CompletionStatus == "" || m.CompletionStatus == "尚未检查":
		dot, status = "neutral", "待检查"
	default:
		dot, status = "warn", "待检查"
	}
	compactStatus := status
	if dot == "ok" && m.HasCompletionLatency {
		compactStatus = "已连接 · " + FormatDurationCompact(m.CompletionLatencyMs)
	}
	var compactParts []string
	switch {
	case dot == "ok":
		if m.HasCompletionLatency {
			compactParts = append(compactParts, "延迟 "+FormatDurationCompact(m.CompletionLatencyMs))
		}
		if src := completionSourceLabel(*m); src != "" {
			compactParts = append(compactParts, src)
		}
		if m.Snapshot != nil {
			if proc, ok := m.Snapshot.Processes["completion"]; ok && proc.RSSBytes != nil {
				compactParts = append(compactParts, "内存 "+FormatBytesMB(*proc.RSSBytes))
			}
			if m.Snapshot.Summary != nil && m.Snapshot.Summary.RecentProcessingMs != nil {
				compactParts = append(compactParts, "最近模型生成 "+FormatDurationCompact(*m.Snapshot.Summary.RecentProcessingMs))
			}
		}
	case m.CompletionStatus == CompletionInactiveStatus:
		compactParts = append(compactParts, "当前使用直连模型")
	case setupOnly:
		compactParts = append(compactParts, "尚未配置提炼模型")
	case dot == "warn":
		compactParts = append(compactParts, firstNonEmptyText(map[string]string{
			"bridge_profile_mismatch":              "未读取到 CLI 默认模型，请检查登录与配置",
			"generation_bridge_changed_revalidate": "CLI 配置已变更，请重新检查",
		}[m.CompletionErrorCode], "连接状态待核对"))
	}
	detailParts := append([]string(nil), compactParts...)
	if m.CompletionStatus != "未配置" {
		if u := SanitizedMonitorURL(completionURL); u != "" && u != "未配置" {
			detailParts = append(detailParts, u)
		}
	}
	return ServiceComponentView{
		ID: "channel", Name: "Agent 模型代理", DotState: dot, StatusText: status, StatusColor: serviceStatusColor(tok, dot),
		CompactStatus: compactStatus, CompactMetrics: strings.Join(compactParts, " · "), DetailMetrics: strings.Join(detailParts, " · "),
	}
}

func (a *Controller) ServiceDiskComponent() (ServiceComponentView, bool) {
	if a.monitor.Snapshot == nil || a.monitor.Snapshot.Disk == nil {
		return ServiceComponentView{}, false
	}
	tok, disk := a.tokens(), a.monitor.Snapshot.Disk
	stopLabel, minLabel := FormatDiskThreshold(disk.StopFreeBytes, "55 GiB"), FormatDiskThreshold(disk.MinimumFreeBytes, "50 GiB")
	dot, compactMetrics, detailMetrics := "ok", fmt.Sprintf("可用空间正常 · 预警线 %s", stopLabel), fmt.Sprintf("预警线 %s · 安全线 %s", stopLabel, minLabel)
	if disk.Low {
		dot, compactMetrics, detailMetrics = "fail", fmt.Sprintf("低于 %s 预警线", stopLabel), fmt.Sprintf("低于 %s 预警线，请及时清理磁盘空间", stopLabel)
	}
	statusText := FormatBytesGiB(disk.FreeBytes)
	return ServiceComponentView{
		ID: "disk", Name: "磁盘空间", DotState: dot, StatusText: statusText, StatusColor: serviceStatusColor(tok, dot),
		CompactStatus: statusText, CompactMetrics: compactMetrics, DetailMetrics: detailMetrics,
	}, true
}

func (a *Controller) ServiceComponents() []ServiceComponentView {
	rows := []ServiceComponentView{a.ServiceControlComponent()}
	if a.hasChannelComponent() {
		rows = append(rows, a.ServiceChannelComponent())
	}
	if disk, ok := a.ServiceDiskComponent(); ok {
		rows = append(rows, disk)
	}
	return rows
}

func (a *Controller) ServiceEngineStatus() (dotState, status string, color ui.Color) {
	tok, m := a.tokens(), a.monitor
	dotState, status = "neutral", m.EngineStatus
	switch m.State {
	case "ready":
		dotState, status = "ok", "已连接"
	case "starting":
		dotState, status = "run", "启动中"
	case "unknown":
		dotState, status = "neutral", "状态未知"
	case "warning":
		dotState, status = "warn", "短暂波动"
	case "exited":
		dotState, status = "fail", "服务已退出"
	case "degraded":
		dotState, status = "fail", "响应异常"
	default:
		switch {
		case m.EngineStatus == "已连接":
			dotState, status = "ok", "已连接"
		case m.EngineStatus == "启动中":
			dotState, status = "run", "启动中"
		case m.EngineStatus != "" && m.EngineStatus != "尚未检查":
			dotState, status = "fail", m.EngineStatus
		}
	}
	return dotState, status, serviceStatusColor(tok, dotState)
}

func (a *Controller) ViewServiceOverview(c *ui.Context) {
	tok, m := a.tokens(), &a.monitor
	checkedDesc := ""
	if !m.LastCheckedAt.IsZero() {
		checkedDesc = "更新于 " + m.LastCheckedAt.Local().Format("15:04:05")
	}
	kitui.Group(c, tok, "组件状态", checkedDesc, func() {
		kitui.SmallButton(c, tok, "重新检查", kitui.IconRefresh, a.health).Disabled(m.Polling)
	}, func() {
		if m.Polling && m.Snapshot == nil && m.LastCheckedAt.IsZero() {
			kitui.SkeletonGroup(c, tok, 3, 2, false, true)
			return
		}
		for _, row := range a.ServiceComponents() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "svc-row-" + row.ID, Leading: func() { kitui.StatusDot(c, tok, row.DotState) },
				Title: row.Name, Desc: row.DetailMetrics, DescMono: true, Value: row.StatusText, ValueColor: row.StatusColor,
			})
		}
		a.serviceMonitorAlerts(c)
	})
	a.serviceMonitorDetails(c)
}

func (a *Controller) serviceMonitorAlerts(c *ui.Context) {
	tok, m := a.tokens(), &a.monitor
	if m.State == "exited" || m.State == "degraded" || m.State == "warning" {
		color := tok.Danger
		if m.State == "warning" {
			color = tok.Warning
		}
		ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() { kitui.Text(c, tok, m.alertText(), kitui.RoleMeta).TextColor(color).LineHeight(1.5) })
	}
	if m.Snapshot == nil || m.Snapshot.Summary == nil {
		return
	}
	s := m.Snapshot.Summary
	if len(s.HookErrors) > 0 {
		for _, he := range s.HookErrors {
			ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() {
				kitui.Text(c, tok, formatMonitorHookErrorLine(he), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
			})
		}
	} else if s.HookErrorsCount > 0 {
		ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() {
			kitui.Text(c, tok, fmt.Sprintf("Hook 未记录（%d 项）：请展开「Agent 连接」核对对应 Agent 状态。", s.HookErrorsCount), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
		})
	}
	if s.FilteredCount > 0 || len(s.RecentFiltered) > 0 {
		kitui.Row(c, tok, kitui.RowOptions{Key: "svc-filtered", Title: "因采集规则未采集", Desc: filteredCaptureDescription(s.RecentFiltered), Leading: func() { kitui.StatusDot(c, tok, "warn") }})
	}
}

func (a *Controller) serviceMonitorDetails(c *ui.Context) {
	tok, m := a.tokens(), &a.monitor
	expanded, logCount := m.Expanded || m.State == "degraded" || m.State == "exited", 0
	if m.Snapshot != nil {
		logCount = len(m.Snapshot.LogTail)
	}
	kitui.Group(c, tok, "诊断", firstNonEmptyText(m.CopiedNotice, "日志默认收起，已脱敏"), func() {
		kitui.SmallButton(c, tok, "复制诊断", kitui.IconCopy, func() { c.WriteClipboard(a.ServiceDiagnosticText()); m.CopiedNotice = "已复制诊断信息" }).Label("复制服务诊断")
	}, func() {
		rowDesc := fmt.Sprintf("最近 %d 条记录 · 点击展开详情", logCount)
		if expanded {
			rowDesc = fmt.Sprintf("最近 %d 条记录 · 点击收起详情", logCount)
		}
		ui.Column(c.Key("svc-diag-wrap")).FillWidth().Gap(0).Children(func() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "svc-diag-toggle", Title: "服务日志与诊断信息", Desc: rowDesc, Clickable: true, HideChevron: true,
				Control: func() {
					ico := kitui.IconChev
					if expanded {
						ico = kitui.IconDown
					}
					ui.Icon(c, ico).FontSize(14).TextColor(tok.Text3).Shrink(0)
				},
				OnClick: func() {
					m.Expanded = !m.Expanded
					if m.Expanded {
						a.refreshServiceMonitor()
					}
				},
			})
			if !expanded {
				return
			}
			ui.Column(c.Key("svc-diag-panel")).FillWidth().Padding(0, sp4, sp4, sp4).Gap(sp2).Children(func() {
				if m.LastError != "" && m.State != "ready" {
					kitui.Text(c, tok, "最近技术错误："+m.LastError, kitui.RoleMeta).LineHeight(1.5)
				}
				if m.Snapshot == nil || len(m.Snapshot.LogTail) == 0 {
					kitui.Text(c, tok, "暂无服务日志记录。", kitui.RoleMeta)
					return
				}
				lines := m.Snapshot.LogTail
				if len(lines) > 8 {
					lines = lines[len(lines)-8:]
				}
				heading, toggleLabel := "最近服务动态（已脱敏）：", "查看原始日志"
				if m.ShowRawLogs {
					heading, toggleLabel = "最近服务原始日志（已脱敏）：", "查看可读摘要"
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
					kitui.Text(c, tok, heading, kitui.RoleMeta).Grow(1).MinWidth(0)
					kitui.SmallButton(c, tok, toggleLabel, nil, func() { m.ShowRawLogs = !m.ShowRawLogs })
				})
				ui.Column(c).FillWidth().Padding(sp3).Gap(4).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
					for _, line := range lines {
						if m.ShowRawLogs {
							ui.Text(c, stripANSIEscapes(line)).Font(kitui.FontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text2).LineHeight(1.55)
							continue
						}
						display, level := formatServiceLogLine(line)
						if display == "" {
							continue
						}
						col := tok.Text2
						if level == "error" {
							col = tok.Danger
						} else if level == "warning" {
							col = tok.Warning
						}
						ui.Text(c, display).Font(kitui.FontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(col).LineHeight(1.55)
					}
				})
			})
		})
	})
}
