package settings

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const serviceCopiedNoticeDuration = 2500 * time.Millisecond

type ServiceComponentView struct {
	ID, Name, DotState, StatusText string
	StatusColor                    ui.Color
	CompactStatus, CompactMetrics  string
	DetailMetrics                  string
}

var serviceStateMeta = map[string][2]string{
	"ready": {"ok", "已连接"}, "starting": {"run", "启动中"}, "unknown": {"neutral", "状态未知"},
	"warning": {"warn", "短暂波动"}, "exited": {"fail", "服务已退出"}, "degraded": {"fail", "响应异常"},
}

func serviceStatusColor(tok *kitui.Tokens, dot string) ui.Color {
	if c, ok := map[string]ui.Color{"ok": tok.Text2, "run": tok.Accent, "warn": tok.Warning, "fail": tok.Danger}[dot]; ok {
		return c
	}
	return tok.Text3
}

func FormatDiskThreshold(limitBytes int64, fallback string) string {
	if limitBytes <= 0 {
		return fallback
	}
	return ternary(limitBytes%(1<<30) == 0, fmt.Sprintf("%d GiB", limitBytes>>30), FormatBytesCompact(limitBytes))
}

func (a *Controller) makeServiceComponent(id, name, dot, status, rawURL string, hasLat bool, latMs float64, compact, extra []string) ServiceComponentView {
	detail := append(append([]string(nil), compact...), extra...)
	if u := SanitizedMonitorURL(rawURL); rawURL != "" && u != "未配置" {
		detail = append(detail, u)
	}
	return ServiceComponentView{id, name, dot, status, serviceStatusColor(a.tokens(), dot),
		ternary(dot == "ok" && hasLat, "已连接 · "+FormatDurationCompact(latMs), status),
		strings.Join(compact, " · "), strings.Join(detail, " · ")}
}

func (a *Controller) hasChannelComponent() bool {
	return a.config.GenerationSetupOnly || a.monitor.CompletionStatus == SetupOnlyCompletion ||
		a.EffectiveCompletionURL() != "" || (a.monitor.Snapshot != nil && a.monitor.Snapshot.Processes["completion"].PID > 0)
}

func appendProcessRSS(dst []string, snap *ServiceMonitorSnapshot, roles ...string) []string {
	if snap == nil {
		return dst
	}
	for _, r := range roles {
		if p, ok := snap.Processes[r]; ok && p.RSSBytes != nil {
			return append(dst, "内存 "+FormatBytesMB(*p.RSSBytes))
		}
	}
	return dst
}

func (a *Controller) ServiceControlComponent() ServiceComponentView {
	m, dot, status := &a.monitor, "neutral", "待检查"
	switch {
	case a.config.ProjectControl == nil && !m.ControlChecked && m.Snapshot == nil:
		status = "未配置"
	case m.State == "warning":
		dot, status = "warn", "短暂波动"
	case m.ControlChecked && !m.ControlReachable:
		dot, status = "fail", "异常"
	case m.ControlReachable || m.Snapshot != nil:
		dot, status = "ok", "已连接"
		if meta, ok := serviceStateMeta[m.State]; ok {
			dot, status = meta[0], meta[1]
		}
	}
	var compact, extra []string
	if m.ControlReachable && m.HasControlLatency {
		compact = append(compact, "延迟 "+FormatDurationCompact(m.ControlLatencyMs))
	}
	compact = appendProcessRSS(compact, m.Snapshot, "project_control", "control")
	if m.Snapshot != nil && m.Snapshot.Summary != nil {
		s := m.Snapshot.Summary
		compact = append(compact, fmt.Sprintf("项目 %d 个", s.ProjectsCount))
		if s.HookErrorsCount > 0 {
			compact = append(compact, fmt.Sprintf("Hook 未记录 %d 项", s.HookErrorsCount))
		}
		if (!a.hasChannelComponent() || m.CompletionStatus == CompletionInactiveStatus) && s.RecentProcessingMs != nil {
			extra = append(extra, "最近模型生成 "+FormatDurationCompact(*s.RecentProcessingMs))
		}
		if s.GenerationReceiptVerified != nil {
			extra = append(extra, ternary(*s.GenerationReceiptVerified, "配置回执一致", "配置回执待核对"))
		}
	}
	rawURL := ""
	if a.config.ProjectControl != nil {
		rawURL = a.config.ProjectControl.URL
	}
	return a.makeServiceComponent("control", "接入网关", dot, status, rawURL, m.HasControlLatency, m.ControlLatencyMs, compact, extra)
}

func (a *Controller) ServiceChannelComponent() ServiceComponentView {
	m := &a.monitor
	setupOnly, completionURL := a.config.GenerationSetupOnly || m.CompletionStatus == SetupOnlyCompletion, a.EffectiveCompletionURL()
	dot, status := "neutral", "待检查"
	var compact []string
	switch {
	case setupOnly:
		status, compact = "待配置提炼", []string{"尚未配置提炼模型"}
	case m.CompletionStatus == CompletionInactiveStatus:
		status, compact = "未启用", []string{"当前使用直连模型"}
	case m.CompletionStatus == "未配置" || (completionURL == "" && m.CompletionStatus == ""):
		status = "未配置"
	case strings.HasPrefix(m.CompletionStatus, "端点已连接"):
		dot, status = "ok", "已连接"
		if m.HasCompletionLatency {
			compact = append(compact, "延迟 "+FormatDurationCompact(m.CompletionLatencyMs))
		}
		if p := strings.TrimSpace(m.CompletionProvider); p != "" {
			compact = append(compact, connectionName(p)+ternary(strings.TrimSpace(m.CompletionModel) != "", " · "+strings.TrimSpace(m.CompletionModel), ternary(m.CompletionAgentDefault, " 默认", "")))
		}
		compact = appendProcessRSS(compact, m.Snapshot, "completion")
		if m.Snapshot != nil && m.Snapshot.Summary != nil && m.Snapshot.Summary.RecentProcessingMs != nil {
			compact = append(compact, "最近模型生成 "+FormatDurationCompact(*m.Snapshot.Summary.RecentProcessingMs))
		}
	case m.CompletionStatus != "" && m.CompletionStatus != "尚未检查":
		dot, status = "warn", "待检查"
		compact = []string{firstNonEmptyText(map[string]string{
			"bridge_profile_mismatch": "未读取到 CLI 默认模型，请检查登录与配置", "generation_bridge_changed_revalidate": "CLI 配置已变更，请重新检查",
		}[m.CompletionErrorCode], "连接状态待核对")}
	}
	rawURL := ternary(m.CompletionStatus != "未配置", completionURL, "")
	if a.config.ProjectControl != nil && rawURL != "" && SanitizedMonitorURL(rawURL) == SanitizedMonitorURL(a.config.ProjectControl.URL) {
		rawURL = ""
	}
	return a.makeServiceComponent("channel", "Agent 模型代理", dot, status, rawURL, m.HasCompletionLatency, m.CompletionLatencyMs, compact, nil)
}

func (a *Controller) ServiceComponents() []ServiceComponentView {
	rows := []ServiceComponentView{a.ServiceControlComponent()}
	if a.hasChannelComponent() {
		rows = append(rows, a.ServiceChannelComponent())
	}
	if a.monitor.Snapshot != nil && a.monitor.Snapshot.Disk != nil {
		d := a.monitor.Snapshot.Disk
		stop, minLabel, text := FormatDiskThreshold(d.StopFreeBytes, "55 GiB"), FormatDiskThreshold(d.MinimumFreeBytes, "50 GiB"), FormatBytesGiB(d.FreeBytes)
		dot, compact, detail := ternary(d.Low, "fail", "ok"), ternary(d.Low, "低于 "+stop+" 预警线", "可用空间正常 · 预警线 "+stop), ternary(d.Low, "低于 "+stop+" 预警线，请及时清理磁盘空间", fmt.Sprintf("预警线 %s · 安全线 %s", stop, minLabel))
		rows = append(rows, ServiceComponentView{"disk", "磁盘空间", dot, text, serviceStatusColor(a.tokens(), dot), text, compact, detail})
	}
	return rows
}

func (a *Controller) ViewServiceOverview(c *ui.Context) {
	tok, m := a.tokens(), &a.monitor
	checkedDesc := ternary(!m.LastCheckedAt.IsZero(), "更新于 "+m.LastCheckedAt.Local().Format("15:04:05"), "")
	kitui.Group(c, tok, "组件状态", checkedDesc, func() {
		kitui.SmallButton(c, tok, "重新检查", kitui.IconRefresh, a.RefreshServiceMonitor).Disabled(m.Polling)
	}, func() {
		if m.Polling && m.Snapshot == nil && m.LastCheckedAt.IsZero() {
			kitui.SkeletonGroup(c, tok, 3, 2, false, true)
			return
		}
		for _, row := range a.ServiceComponents() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "svc-row-" + row.ID, LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, row.DotState) },
				Title: row.Name, Desc: row.DetailMetrics, Value: row.StatusText, ValueColor: row.StatusColor,
			})
		}
		a.serviceMonitorAlerts(c)
	})
	if m.CopiedNotice != "" && !m.CopiedAt.IsZero() {
		if elapsed := c.Now().Sub(m.CopiedAt); elapsed < serviceCopiedNoticeDuration {
			c.After(serviceCopiedNoticeDuration - elapsed)
		} else {
			m.CopiedNotice, m.CopiedAt = "", time.Time{}
		}
	}
	expanded, logCount := m.Expanded || m.State == "degraded" || m.State == "exited", 0
	if m.Snapshot != nil {
		logCount = len(m.Snapshot.LogTail)
	}
	kitui.Group(c, tok, "诊断", firstNonEmptyText(m.CopiedNotice, "日志默认收起，已脱敏"), func() {
		kitui.SmallButton(c, tok, "复制诊断", kitui.IconCopy, func() {
			c.WriteClipboard(a.ServiceDiagnosticText())
			m.CopiedNotice, m.CopiedAt = "已复制诊断信息", c.Now()
		}).Label("复制服务诊断")
	}, func() {
		ui.Column(c.Key("svc-diag-item")).FillWidth().Gap(0).Children(func() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "svc-diag-toggle", Title: "服务日志与诊断信息", Clickable: true, HideChevron: true,
				Desc: fmt.Sprintf("最近 %d 条记录 · 点击%s详情", logCount, ternary(expanded, "收起", "展开")),
				Control: func() {
					ui.Icon(c, ternary(expanded, kitui.IconDown, kitui.IconChev)).FontSize(14).TextColor(tok.Text3).Shrink(0)
				},
				OnClick: func() {
					m.Expanded = !m.Expanded
					if m.Expanded {
						a.RefreshServiceMonitor()
					}
				},
			})
			if !expanded {
				return
			}
			ui.Column(c.Key("svc-diag-panel")).FillWidth().Padding(0, kitui.Sp4, kitui.Sp4, kitui.Sp4).Children(func() {
				ui.Column(c).FillWidth().Padding(kitui.Sp3).Gap(kitui.Sp2).Background(tok.Bg).Border(1, tok.Border).Radius(kitui.RadiusCard).Children(func() {
					if m.LastError != "" && m.State != "ready" {
						kitui.Text(c, tok, "最近技术错误："+m.LastError, kitui.RoleMeta).LineHeight(1.5)
					}
					if m.Snapshot == nil || len(m.Snapshot.LogTail) == 0 {
						kitui.Text(c, tok, "暂无服务日志记录。", kitui.RoleMeta)
						return
					}
					kitui.Text(c, tok, "最近服务日志（已脱敏）：", kitui.RoleMeta)
					var lines []string
					for _, line := range m.Snapshot.LogTail[max(0, len(m.Snapshot.LogTail)-8):] {
						if cleaned := strings.TrimSpace(line); cleaned != "" {
							lines = append(lines, cleaned)
						}
					}
					if len(lines) > 0 {
						ui.Text(c, strings.Join(lines, "\n")).FillWidth().
							Font(kitui.FontMono).FontSize(kitui.FSCaption).FontFeatures("tnum").TextColor(tok.Text2).LineHeight(1.55)
					}
				})
			})
		})
	})
	kitui.Group(c, tok, "首装引导", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "svc-reopen-onboarding", Title: "重新打开首装引导",
			Desc: "回到确认页检查或补齐设置，已完成的部分会保留",
			Control: func() {
				kitui.SmallButton(c, tok, "打开", nil, a.OpenOnboardingReview).Label("重新打开首装引导")
			},
		})
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "svc-replay-coach", Title: "重新播放界面提示",
			Desc: "⌘K、项目记忆、通用记忆与菜单栏海獭",
			Control: func() {
				kitui.SmallButton(c, tok, "播放", nil, a.ReplayCoachMarks).Label("重新播放界面提示")
			},
		})
	})
}

func (a *Controller) serviceMonitorAlerts(c *ui.Context) {
	tok, m := a.tokens(), &a.monitor
	if m.State == "exited" || m.State == "degraded" || m.State == "warning" {
		paddedMetaRow(c, tok, m.alertText(), ternary(m.State == "warning", tok.Warning, tok.Danger))
	}
	if m.Snapshot == nil || m.Snapshot.Summary == nil {
		return
	}
	s := m.Snapshot.Summary
	for _, he := range s.HookErrors {
		paddedMetaRow(c, tok, formatMonitorHookErrorLine(he), tok.Warning)
	}
	if len(s.HookErrors) == 0 && s.HookErrorsCount > 0 {
		paddedMetaRow(c, tok, fmt.Sprintf("Hook 未记录（%d 项）：请展开「Agent 连接」核对对应 Agent 状态。", s.HookErrorsCount), tok.Warning)
	}
	if s.FilteredCount > 0 || len(s.RecentFiltered) > 0 {
		statusDotRow(c, tok, "svc-filtered", "因采集规则未采集", filteredCaptureDescription(s.RecentFiltered), "warn", nil)
	}
}
