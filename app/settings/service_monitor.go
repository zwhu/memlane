package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	handoffPauseReason       = "切换前需等旧模型的任务结束。引擎尚未确认新模型已生效。"
	SetupOnlyCompletion      = "待配置记忆提炼"
	CompletionInactiveStatus = "未启用（当前使用直连模型）"
)

type (
	MonitoredProcess        = controlplane.MonitoredProcess
	DiskMonitorState        = controlplane.DiskMonitorState
	MonitorHookError        = controlplane.MonitorHookError
	MonitorRecallQueryStats = controlplane.MonitorRecallQueryStats
)

type MonitorProjectQueueSummary struct {
	ProjectID      string `json:"project_id"`
	DatasetID      string `json:"dataset_id"`
	Pending        int    `json:"pending"`
	Processing     int    `json:"processing"`
	Failed         int    `json:"failed"`
	PublishPending int    `json:"publish_pending"`
	PublishFailed  int    `json:"publish_failed"`
}
type MonitorBusinessSummary struct {
	FilteredCount             int                          `json:"filtered_count,omitempty"`
	RecentFiltered            []api.CaptureFilterEvent     `json:"recent_filtered,omitempty"`
	ProjectsCount             int                          `json:"projects_count"`
	TodayDay                  string                       `json:"today_day,omitempty"`
	TodayKnowledgeCount       *int                         `json:"today_knowledge_count,omitempty"`
	ProjectQueues             []MonitorProjectQueueSummary `json:"project_queues,omitempty"`
	GenerationMode            string                       `json:"generation_mode"`
	GenerationReceiptVerified *bool                        `json:"generation_receipt_verified"`
	RecentProcessingMs        *float64                     `json:"recent_processing_ms"`
	HookErrorsCount           int                          `json:"hook_errors_count"`
	HookErrors                []MonitorHookError           `json:"hook_errors,omitempty"`
	BacklogFilesCount         int                          `json:"backlog_files_count,omitempty"`
	LargestGraphDBBytes       int64                        `json:"largest_graph_db_bytes,omitempty"`
	RecallQueries             *MonitorRecallQueryStats     `json:"recall_queries,omitempty"`
}
type MonitorInboxSummary struct {
	Work             *api.InboxWorkCounts `json:"work,omitempty"`
	Pending          int                  `json:"pending"`
	Processing       int                  `json:"processing"`
	Failed           int                  `json:"failed"`
	ExtractionPaused bool                 `json:"extraction_paused"`
	PauseReason      string               `json:"pause_reason,omitempty"`
}
type ServiceMonitorSnapshot struct {
	GatewayOK           *bool                       `json:"gateway_ok,omitempty"`
	EngineOK            *bool                       `json:"engine_ok,omitempty"`
	EnginePhase         string                      `json:"engine_phase,omitempty"`
	StartupError        string                      `json:"startup_error,omitempty"`
	Inbox               *MonitorInboxSummary        `json:"inbox,omitempty"`
	CheckedAtISO        string                      `json:"checked_at_iso,omitempty"`
	LastOKAtISO         string                      `json:"last_ok_at_iso,omitempty"`
	LastErrorAt         string                      `json:"last_error_at,omitempty"`
	StatusSummary       string                      `json:"status_summary,omitempty"`
	NextAction          string                      `json:"next_action,omitempty"`
	State               string                      `json:"state"`
	CheckedAt           float64                     `json:"checked_at"`
	LastOKAt            float64                     `json:"last_ok_at"`
	LatencyMs           *float64                    `json:"latency_ms"`
	ConsecutiveFailures int                         `json:"consecutive_failures"`
	LastError           string                      `json:"last_error"`
	ServiceURL          string                      `json:"service_url"`
	OwnerPID            int                         `json:"owner_pid"`
	Processes           map[string]MonitoredProcess `json:"processes"`
	Disk                *DiskMonitorState           `json:"disk"`
	Summary             *MonitorBusinessSummary     `json:"summary"`
	LogTail             []string                    `json:"log_tail"`
}
type DualStateSummary struct {
	Work                                                          *api.InboxWorkCounts
	GatewayHealthy, EngineStarting, ExtractionPaused, EngineFault bool
	Pending, Processing                                           int
	Reason                                                        string
}
type ServiceMonitorState struct {
	EngineStatus, CompletionStatus, CompletionEndpoint, CompletionErrorCode string
	CompletionProvider, CompletionModel, State, LastError, ControlError     string
	ControlErrorKind, HealthErrorKind, CopiedNotice                         string
	CompletionAgentDefault, HasLatency, HasControlLatency                   bool
	HasCompletionLatency, ControlReachable, ControlChecked                  bool
	Expanded, Polling, PollEnabled                                          bool
	ConsecutiveFailures                                                     int
	LastLatencyMs, ControlLatencyMs, CompletionLatencyMs                    float64
	LastOKAt, LastCheckedAt, NextPollAt                                     time.Time
	Snapshot                                                                *ServiceMonitorSnapshot
	Request                                                                 uint64
}

func BoolPtr(v bool) *bool { return &v }
func HasServiceMonitorEndpoint(cfg Config) bool {
	return strings.TrimSpace(cfg.ServiceURL) != "" || (cfg.ProjectControl != nil && strings.TrimSpace(cfg.ProjectControl.URL) != "")
}
func (s *ServiceMonitorSnapshot) GatewayHealthy() bool {
	return s != nil && s.GatewayOK != nil && *s.GatewayOK
}
func (a *Controller) EffectiveCompletionURL() string {
	return firstNonEmptyText(a.monitor.CompletionEndpoint, a.config.CompletionURL)
}

func (s DualStateSummary) QueueCountsText() string {
	w := s.Work
	if w == nil {
		return ternary(s.Pending == 0 && s.Processing == 0, "", fmt.Sprintf("%d 项待处理，%d 项处理中", s.Pending, s.Processing))
	}
	var parts []string
	for _, it := range []struct {
		n int
		s string
	}{
		{w.ExtractionBatches, fmt.Sprintf("%d 个提炼批次处理中（%d 条记录）", w.ExtractionBatches, w.ExtractionRecords)},
		{w.ExtractionUnbatched, fmt.Sprintf("%d 条未分批提炼记录处理中", w.ExtractionUnbatched)},
		{w.ExtractionPending, fmt.Sprintf("%d 条待提炼", w.ExtractionPending)},
		{w.CaptureProcessing, fmt.Sprintf("%d 条正在投递", w.CaptureProcessing)},
		{w.CapturePending, fmt.Sprintf("%d 条等待采集", w.CapturePending)},
		{w.ExtractionUnknown, fmt.Sprintf("%d 条提炼结果待确认", w.ExtractionUnknown)},
	} {
		if it.n > 0 {
			parts = append(parts, it.s)
		}
	}
	return strings.Join(parts, "，")
}

func classifyMonitorError(err error, control bool) string {
	if err == nil {
		return ""
	}
	if control {
		var ce *ControlResponseError
		var re *ControlReceiptError
		return ternary(IsControlAuthDenied(err), "auth", ternary((errors.As(err, &ce) && ce != nil) || (errors.As(err, &re) && re != nil), "response", "unreachable"))
	}
	var he *OfficialHTTPError
	if errors.As(err, &he) && he != nil {
		return ternary(he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden, "auth", "response")
	}
	return ternary(strings.Contains(err.Error(), "official credential unavailable"), "auth", "unreachable")
}

func monitorSnapshotOutcome(snap *ServiceMonitorSnapshot) (string, error) {
	if snap == nil {
		return "", nil
	}
	errMsg := func(fb string) error { return errors.New(firstNonEmptyText(snap.LastError, snap.StartupError, fb)) }
	switch {
	case snap.GatewayOK != nil && !*snap.GatewayOK:
		return "degraded", errMsg("gateway_not_ready")
	case snap.State == "starting" || snap.EnginePhase == "starting":
		return "starting", nil
	case snap.State == "exited" || snap.EnginePhase == "exited":
		return "exited", nil
	case snap.State == "degraded" || snap.EnginePhase == "degraded":
		return "degraded", errMsg("engine_unavailable")
	case snap.EngineOK != nil:
		return ternary(*snap.EngineOK, "ready", "degraded"), ternary(*snap.EngineOK, error(nil), errMsg("engine_not_ready"))
	case snap.State == "ready" || snap.EnginePhase == "ready":
		return "ready", nil
	default:
		return "unknown", nil
	}
}

func (a *Controller) DualStateSummary() DualStateSummary {
	m, snap := &a.monitor, a.monitor.Snapshot
	gwOK := (m.ControlReachable || (!m.ControlChecked && snap.GatewayHealthy())) && (snap == nil || snap.GatewayOK == nil || *snap.GatewayOK)
	starting := gwOK && (m.State == "starting" || (m.State == "" && snap != nil && (snap.State == "starting" || snap.EnginePhase == "starting")))
	out := DualStateSummary{GatewayHealthy: gwOK, EngineStarting: starting}
	var startupErr, snapLastErr, pauseReason, statusSummary string
	hasInbox, inboxPaused := false, false
	if snap != nil {
		startupErr, snapLastErr, statusSummary = strings.TrimSpace(snap.StartupError), strings.TrimSpace(snap.LastError), strings.TrimSpace(snap.StatusSummary)
		if snap.Inbox != nil {
			hasInbox, out.Work, out.Pending, out.Processing = true, snap.Inbox.Work, max(0, snap.Inbox.Pending), max(0, snap.Inbox.Processing)
			inboxPaused, pauseReason = snap.Inbox.ExtractionPaused, strings.TrimSpace(snap.Inbox.PauseReason)
		}
	}
	out.EngineFault = gwOK && !starting && (m.State == "degraded" || m.State == "exited" || (snap != nil && (snap.EnginePhase == "degraded" || snap.EnginePhase == "exited" || (snap.EngineOK != nil && !*snap.EngineOK))))
	out.ExtractionPaused = ternary(hasInbox, gwOK && inboxPaused, out.EngineFault)
	if out.EngineStarting || out.ExtractionPaused || out.EngineFault {
		if startupErr != "" {
			out.Reason = controlplane.RedactSecretText(startupErr)
		} else if statusSummary != "" && statusSummary != "提炼服务运行正常" && statusSummary != "记忆引擎正在处理提炼任务，运行正常" {
			out.Reason = controlplane.RedactSecretText(statusSummary)
		} else {
			out.Reason = monitorHumanError(firstNonEmptyText(snapLastErr, strings.TrimSpace(m.LastError), pauseReason), false)
		}
	}
	return out
}

func monitorHumanError(raw string, forAlert bool) string {
	if raw == "" {
		return ternary(forAlert, "本地提炼服务未能通过健康检查", "")
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") || strings.Contains(lower, "timed out"):
		return ternary(forAlert, "连接或等待提炼服务响应超时", "记忆引擎响应超时，请稍后重试或查看服务日志")
	case forAlert && (strings.Contains(lower, "engine_internal_error") || strings.Contains(lower, "official_extract_failed") || strings.Contains(lower, "http 500")):
		return "记忆提炼服务内部出错"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "unavailable") || (forAlert && (strings.Contains(lower, "http 502") || strings.Contains(lower, "http 503"))):
		return ternary(forAlert, "提炼服务暂时无法连接", "记忆引擎暂时无法连接，请查看服务状态")
	case forAlert && (strings.Contains(lower, "unauthorized") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "http 401") || strings.Contains(lower, "http 403")):
		return "提炼服务拒绝访问，请检查服务凭据"
	case !forAlert:
		return firstNonEmptyText(map[string]string{
			"engine_not_ready": "记忆引擎尚未就绪，请稍候", "no_active_profile": "尚未配置或启用记忆提炼模型", "handoff_unconfirmed": handoffPauseReason,
		}[lower], controlplane.RedactSecretText(raw))
	default:
		return readableFailure(raw, "本地提炼服务未能通过健康检查")
	}
}

func (a *Controller) PollServiceMonitor(allowLogs bool) {
	if !a.canDispatch() || a.monitor.Polling {
		return
	}
	setupOnly := a.config.GenerationSetupOnly
	controlClient, hasControl := a.accessClient()
	a.monitor.Request++
	req, includeLogs := a.monitor.Request, allowLogs && (a.monitor.Expanded || a.monitor.State == "degraded" || a.monitor.State == "exited")
	a.monitor.Polling, a.monitor.NextPollAt = true, time.Now().Add(10*time.Second)

	a.goTimeout(10*time.Second, func(ctx context.Context) func() {
		var healthErr, controlErr error
		var latencyMs, ctrlMs, compMs float64
		var hasCtrlMs, hasCompMs bool
		var snap *ServiceMonitorSnapshot
		completion, endpoint, errCode := ternary(setupOnly, SetupOnlyCompletion, "未配置"), "", ""
		var cp struct {
			Provider, Model string
			AgentDefault    json.RawMessage `json:"agent_default"`
		}
		if !hasControl {
			healthErr = errors.New("service_url_not_configured")
		} else if apiCl, err := controlClient.apiClient(); err != nil {
			controlErr, healthErr = err, err
			if !setupOnly {
				completion, endpoint = controlplane.RedactSecretText(err.Error()), controlClient.Config.URL
			}
		} else {
			t0, fetched := time.Now(), ServiceMonitorSnapshot{}
			if controlErr = apiCl.ControlRuntimeMonitor(ctx, includeLogs, &fetched); controlErr == nil {
				ctrlMs = float64(time.Since(t0).Microseconds()) / 1000.0
				hasCtrlMs, snap, latencyMs = true, &fetched, ctrlMs
				if snap.LatencyMs != nil {
					latencyMs = *snap.LatencyMs
				}
				_, healthErr = monitorSnapshotOutcome(snap)
			} else {
				healthErr = controlErr
			}
			if !setupOnly {
				t1, err := time.Now(), apiCl.ControlCompletionHealth(ctx, &cp)
				switch {
				case err == nil:
					compMs, hasCompMs, completion, endpoint = float64(time.Since(t1).Microseconds())/1000.0, true, "端点已连接（登录状态以实际请求为准）", controlClient.Config.URL
				case IsControlErrorCode(err, http.StatusServiceUnavailable, "bridge_inactive"):
					completion, endpoint = CompletionInactiveStatus, controlClient.Config.URL
				case IsControlErrorCode(err, http.StatusNotFound, "not_configured"), isControlStatus(err, http.StatusNotFound):
					completion, endpoint = "未配置", ""
				default:
					completion, endpoint = controlplane.RedactSecretText(err.Error()), controlClient.Config.URL
					var ce *ControlResponseError
					if errors.As(err, &ce) && ce != nil {
						errCode = ce.Code
					}
				}
			}
		}
		return func() {
			if req != a.monitor.Request {
				return
			}
			m := &a.monitor
			m.CompletionEndpoint, m.CompletionErrorCode = endpoint, errCode
			m.CompletionProvider, m.CompletionModel, m.CompletionAgentDefault = "", "", false
			if strings.HasPrefix(completion, "端点已连接") {
				raw := strings.TrimSpace(string(cp.AgentDefault))
				m.CompletionProvider, m.CompletionModel, m.CompletionAgentDefault = strings.TrimSpace(cp.Provider), strings.TrimSpace(cp.Model), raw != "" && raw != "null" && raw != "false" && raw != "{}"
			}
			a.ApplyServiceMonitorResult(time.Now(), healthErr, latencyMs, completion, compMs, hasCompMs, hasControl, snap, controlErr, ctrlMs, hasCtrlMs)
		}
	})
}

func (a *Controller) ApplyServiceMonitorResult(now time.Time, healthErr error, latencyMs float64, completion string, completionLatencyMs float64, hasCompletionLatency bool, hasControl bool, snap *ServiceMonitorSnapshot, controlErr error, controlLatencyMs float64, hasControlLatency bool) {
	m := &a.monitor
	m.CompletionStatus, m.Polling, m.LastCheckedAt = completion, false, now
	m.ControlChecked, m.ControlReachable = hasControl, hasControl && controlErr == nil
	m.HasControlLatency, m.HasCompletionLatency = m.ControlReachable && hasControlLatency, strings.HasPrefix(completion, "端点已连接") && hasCompletionLatency
	m.ControlLatencyMs, m.CompletionLatencyMs = ternary(m.HasControlLatency, controlLatencyMs, 0), ternary(m.HasCompletionLatency, completionLatencyMs, 0)
	m.ControlError, m.ControlErrorKind, m.HealthErrorKind = "", "", ""
	if hasControl && controlErr != nil {
		m.ControlError, m.ControlErrorKind = controlplane.RedactSecretText(controlErr.Error()), classifyMonitorError(controlErr, true)
	}
	if m.ControlReachable && snap != nil {
		m.Snapshot = snap
		if snap.Summary != nil && snap.Summary.ProjectQueues != nil {
			a.reconcileProjectQueuesFromMonitor(snap.Summary.ProjectQueues)
		}
	}
	if outcome, snapErr := monitorSnapshotOutcome(snap); outcome != "" && outcome != "ready" {
		m.State, m.HasLatency = outcome, false
		if outcome == "starting" {
			m.ConsecutiveFailures, m.EngineStatus, m.LastError = 0, "启动中", controlplane.RedactSecretText(firstNonEmptyText(snap.StartupError, snap.LastError))
		} else if outcome == "unknown" {
			m.LastError, m.EngineStatus = "", "状态未知"
		} else {
			m.ConsecutiveFailures++
			if outcome == "exited" {
				m.LastError, m.EngineStatus = controlplane.RedactSecretText(firstNonEmptyText(snap.LastError, snap.StartupError)), "服务已退出"
			} else {
				m.LastError = controlplane.RedactSecretText(snapErr.Error())
				m.EngineStatus = m.LastError
			}
		}
		return
	}
	if healthErr == nil {
		m.State, m.ConsecutiveFailures, m.LastOKAt, m.LastLatencyMs, m.HasLatency, m.LastError, m.EngineStatus = "ready", 0, now, latencyMs, true, "", "已连接"
		return
	}
	if !hasControl {
		m.HealthErrorKind = classifyMonitorError(healthErr, false)
	}
	m.ConsecutiveFailures++
	m.LastError, m.HasLatency = controlplane.RedactSecretText(healthErr.Error()), false
	warn := !m.LastOKAt.IsZero() && m.ConsecutiveFailures < 3
	m.State, m.EngineStatus = ternary(warn, "warning", "degraded"), ternary(warn, "已连接", m.LastError)
}

func (a *Controller) RefreshServiceMonitorIfDue(now time.Time) {
	if a.canDispatch() && !a.windowIsInactive() && !a.windowIsHidden() && a.monitor.PollEnabled && !a.monitor.Polling && HasServiceMonitorEndpoint(a.config) && !now.Before(a.monitor.NextPollAt) {
		a.RefreshServiceMonitor()
	}
}

func FormatBytesMB(b int64) string  { return fmt.Sprintf("%.0f MB", float64(b)/(1<<20)) }
func FormatBytesGiB(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }
func FormatBytesCompact(b int64) string {
	for _, u := range []struct {
		n int64
		s string
	}{{1 << 30, "GiB"}, {1 << 20, "MB"}, {1 << 10, "KB"}} {
		if b >= u.n {
			return fmt.Sprintf("%.1f %s", float64(b)/float64(u.n), u.s)
		}
	}
	return fmt.Sprintf("%d B", b)
}
func FormatDurationCompact(ms float64) string {
	return ternary(ms >= 999.5, fmt.Sprintf("%.1f s", ms/1000.0), fmt.Sprintf("%.0f ms", max(0.0, ms)))
}
func SanitizedMonitorURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && raw != "" && u.Host != "" {
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		return u.String()
	}
	return "未配置"
}
func formatMonitorHookErrorLine(e MonitorHookError) string {
	return fmt.Sprintf("Hook 未记录（%s · %s）：%s", ternary(e.Kind != "", connectionName(e.Kind), "Agent"),
		formatUnixTimeLocal(e.At), firstNonEmptyText(hookErrorSummary(&AgentHookError{ErrorType: e.ErrorType, Reason: e.Reason}), "未记录原因"))
}
func formatFilteredCaptureLine(ev api.CaptureFilterEvent) string {
	return formatEventTimeLocal(ev.OccurredAt) + " · " + ev.Reason + ternary(ev.NextAction != "", " "+ev.NextAction, "")
}
func filteredCaptureDescription(events []api.CaptureFilterEvent) string {
	if len(events) > 0 {
		return formatFilteredCaptureLine(events[0])
	}
	return "时间未知 · 暂无规则命中详情。"
}
func monitorDisplayTime(iso string, unix float64, observed time.Time) string {
	if iso != "" {
		return formatEventTimeLocal(iso)
	}
	if unix > 0 {
		return formatUnixTimeLocal(unix)
	}
	return ternary(!observed.IsZero(), observed.Local().Format(eventTimeLayout), unknownEventTime)
}
func (m *ServiceMonitorState) checkedTime() string {
	if m.Snapshot != nil && (m.ControlReachable || m.LastCheckedAt.IsZero()) {
		return monitorDisplayTime(m.Snapshot.CheckedAtISO, m.Snapshot.CheckedAt, ternary(m.ControlReachable, m.LastCheckedAt, time.Time{}))
	}
	return monitorDisplayTime("", 0, m.LastCheckedAt)
}

func (a *Controller) ServiceDiagnosticText() string {
	m, lastOK := a.monitor, monitorDisplayTime("", 0, a.monitor.LastOKAt)
	if m.Snapshot != nil && (m.Snapshot.LastOKAtISO != "" || m.Snapshot.LastOKAt > 0) {
		lastOK = monitorDisplayTime(m.Snapshot.LastOKAtISO, m.Snapshot.LastOKAt, m.LastOKAt)
	}
	var b strings.Builder
	add := func(cond bool, f string, args ...any) {
		if cond {
			fmt.Fprintf(&b, f+"\n", args...)
		}
	}
	add(true, "记忆引擎状态: %s\n服务地址: %s\n最近检查时间：%s\n最近正常时间：%s", firstNonEmptyText(m.State, m.EngineStatus), SanitizedMonitorURL(a.config.ServiceURL), m.checkedTime(), lastOK)
	add(m.HasLatency, "健康检查延迟: %.1f ms", m.LastLatencyMs)
	add(m.ConsecutiveFailures > 0, "连续失败次数: %d", m.ConsecutiveFailures)
	add(m.LastError != "", "最近错误: %s", m.LastError)
	add(m.ControlChecked && m.ControlReachable, "接入网关状态: 已连接%s", ternary(m.HasControlLatency, fmt.Sprintf(" (延迟 %.1f ms)", m.ControlLatencyMs), ""))
	add(m.ControlChecked && !m.ControlReachable && m.ControlError != "", "接入网关状态: 异常 (%s)", m.ControlError)
	if snap := m.Snapshot; snap != nil {
		for _, role := range []string{"official", "project_control", "completion"} {
			if p, ok := snap.Processes[role]; ok {
				s := fmt.Sprintf("pid=%d", p.PID)
				if p.Alive != nil {
					s += fmt.Sprintf(" alive=%v", *p.Alive)
				}
				if p.RSSBytes != nil {
					s += " rss=" + FormatBytesMB(*p.RSSBytes)
				}
				if p.SelfRSSBytes != nil && (p.RSSBytes == nil || *p.SelfRSSBytes != *p.RSSBytes) {
					s += " self_rss=" + FormatBytesMB(*p.SelfRSSBytes)
				}
				if p.ChildCount > 0 {
					s += fmt.Sprintf(" children=%d", p.ChildCount)
				}
				add(true, "进程 %s: %s", role, s)
			}
		}
		if d := snap.Disk; d != nil {
			add(true, "磁盘可用空间: %s (低空间预警=%v)", FormatBytesGiB(d.FreeBytes), d.Low)
		}
		if s := snap.Summary; s != nil {
			add(true, "项目数: %d | Hook 未记录数: %d", s.ProjectsCount, s.HookErrorsCount)
			for _, ev := range s.RecentFiltered {
				add(true, "  %s · %s", ev.Rule, formatFilteredCaptureLine(ev))
			}
			for _, he := range s.HookErrors {
				add(true, "  %s", formatMonitorHookErrorLine(he))
			}
			if s.RecentProcessingMs != nil {
				add(true, "最近模型生成耗时: %s", FormatDurationCompact(*s.RecentProcessingMs))
			}
			if s.GenerationReceiptVerified != nil {
				add(true, "模型回执校验: %v", *s.GenerationReceiptVerified)
			}
			add(s.BacklogFilesCount > 0 || s.LargestGraphDBBytes > 0, "积压文件数: %d | 最大图谱库: %s", s.BacklogFilesCount, FormatBytesCompact(s.LargestGraphDBBytes))
			if rq := s.RecallQueries; rq != nil && rq.TotalQueries > 0 {
				rate := ""
				if rq.HitRate != nil {
					rate = fmt.Sprintf(" (命中率 %.1f%%)", *rq.HitRate*100)
				}
				add(true, "记忆召回统计: 查询 %d 次 | 命中 %d 次%s", rq.TotalQueries, rq.HitQueries, rate)
			}
		}
		add(len(snap.LogTail) > 0, "日志尾部（已脱敏）:")
		for _, line := range snap.LogTail {
			add(strings.TrimSpace(line) != "", "  %s", strings.TrimSpace(line))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *ServiceMonitorState) alertText() string {
	cause, action, ts := monitorHumanError(m.LastError, true), "请展开服务日志核对原因，必要时手动重启服务。", m.checkedTime()
	if snap := m.Snapshot; snap != nil && (m.State == "exited" && snap.State == "exited" || m.State != "exited" && snap.State == "degraded") {
		cause, action = firstNonEmptyText(snap.StatusSummary, cause), firstNonEmptyText(snap.NextAction, action)
		ts = ternary(snap.LastErrorAt != "", formatEventTimeLocal(snap.LastErrorAt), ternary(m.State == "exited", unknownEventTime, ts))
	}
	if m.State == "exited" && !strings.Contains(cause, "服务未自动重启") {
		cause = "记忆引擎已退出，服务未自动重启"
	} else if m.State == "warning" {
		cause, action = fmt.Sprintf("检测到短暂健康波动（连续失败 %d/3 次）：%s", m.ConsecutiveFailures, cause), "正在继续检查；若持续失败，请展开服务日志排查。"
	}
	return cause + " · " + ts + " · " + action
}
