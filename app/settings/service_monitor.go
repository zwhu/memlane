package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	handoffPauseReason       = "切换前需等旧模型的任务结束。引擎尚未确认新模型已生效。"
	SetupOnlyCompletion      = "待配置记忆提炼"
	CompletionInactiveStatus = "未启用（当前使用直连模型）"
	unknownEventTime         = "时间未知"
	eventTimeLayout          = "2006/01/02 15:04"
)

type MonitoredProcess struct {
	PID          int      `json:"pid"`
	Alive        *bool    `json:"alive"`
	RSSBytes     *int64   `json:"rss_bytes"`
	CPUPercent   *float64 `json:"cpu_percent"`
	ChildCount   int      `json:"child_count,omitempty"`
	SelfRSSBytes *int64   `json:"self_rss_bytes,omitempty"`
}

type DiskMonitorState struct {
	FreeBytes        int64 `json:"free_bytes"`
	MinimumFreeBytes int64 `json:"minimum_free_bytes"`
	StopFreeBytes    int64 `json:"stop_free_bytes"`
	Low              bool  `json:"low"`
}

type MonitorHookError struct {
	InstanceID string  `json:"instance_id"`
	Kind       string  `json:"kind"`
	At         float64 `json:"at"`
	Script     string  `json:"script"`
	ErrorType  string  `json:"error_type"`
	Reason     string  `json:"reason"`
}

type MonitorRecallQueryStats struct {
	StartedAt    string   `json:"started_at,omitempty"`
	TotalQueries int      `json:"total_queries"`
	HitQueries   int      `json:"hit_queries"`
	EmptyQueries int      `json:"empty_queries"`
	TotalHits    int      `json:"total_hits"`
	HitRate      *float64 `json:"hit_rate,omitempty"`
}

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
	Succeeded        int                  `json:"succeeded,omitempty"`
	Failed           int                  `json:"failed"`
	AwaitingPublish  int                  `json:"awaiting_publish"`
	PublishFailed    int                  `json:"publish_failed"`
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
	OwnerPhase          string                      `json:"owner_phase"`
	Processes           map[string]MonitoredProcess `json:"processes"`
	Disk                *DiskMonitorState           `json:"disk"`
	Summary             *MonitorBusinessSummary     `json:"summary"`
	LogTail             []string                    `json:"log_tail"`
}

type DualStateSummary struct {
	Work             *api.InboxWorkCounts
	GatewayHealthy   bool
	EngineStarting   bool
	ExtractionPaused bool
	EngineFault      bool
	Pending          int
	Processing       int
	Reason           string
}

type dualStateCacheKey struct {
	state            string
	controlChecked   bool
	controlReachable bool
	controlErrorKind string
	lastError        string
	snapshot         *ServiceMonitorSnapshot
}

type ServiceMonitorState struct {
	EngineStatus, CompletionStatus string
	CompletionEndpoint             string
	CompletionErrorCode            string
	CompletionProvider             string
	CompletionModel                string
	CompletionAgentDefault         bool
	State                          string
	ConsecutiveFailures            int
	LastLatencyMs                  float64
	HasLatency                     bool
	ControlLatencyMs               float64
	HasControlLatency              bool
	CompletionLatencyMs            float64
	HasCompletionLatency           bool
	LastOKAt                       time.Time
	LastCheckedAt                  time.Time
	LastError                      string
	ControlReachable               bool
	ControlChecked                 bool
	ControlError                   string
	ControlErrorKind               string
	HealthErrorKind                string
	Snapshot                       *ServiceMonitorSnapshot
	Expanded                       bool
	ShowRawLogs                    bool
	CopiedNotice                   string
	Polling                        bool
	PollEnabled                    bool
	NextPollAt                     time.Time
	Request                        uint64
	dualCacheKey                   dualStateCacheKey
	dualCacheValid                 bool
	dualCacheVal                   DualStateSummary
}

func BoolPtr(v bool) *bool { return &v }

func (s *ServiceMonitorSnapshot) GatewayHealthy() bool {
	return s != nil && s.GatewayOK != nil && *s.GatewayOK
}

func HasServiceMonitorEndpoint(cfg Config) bool {
	return strings.TrimSpace(cfg.ServiceURL) != "" ||
		(cfg.ProjectControl != nil && strings.TrimSpace(cfg.ProjectControl.URL) != "")
}

func (s DualStateSummary) QueueCountsText() string {
	if work := s.Work; work != nil {
		var parts []string
		if work.ExtractionBatches > 0 {
			parts = append(parts, fmt.Sprintf("%d 个提炼批次处理中（%d 条记录）", work.ExtractionBatches, work.ExtractionRecords))
		}
		if work.ExtractionUnbatched > 0 {
			parts = append(parts, fmt.Sprintf("%d 条未分批提炼记录处理中", work.ExtractionUnbatched))
		}
		if work.ExtractionPending > 0 {
			parts = append(parts, fmt.Sprintf("%d 条待提炼", work.ExtractionPending))
		}
		if work.CaptureProcessing > 0 {
			parts = append(parts, fmt.Sprintf("%d 条正在投递", work.CaptureProcessing))
		}
		if work.CapturePending > 0 {
			parts = append(parts, fmt.Sprintf("%d 条等待采集", work.CapturePending))
		}
		if work.ExtractionUnknown > 0 {
			parts = append(parts, fmt.Sprintf("%d 条提炼结果待确认", work.ExtractionUnknown))
		}
		return strings.Join(parts, "，")
	}
	if s.Pending == 0 && s.Processing == 0 {
		return ""
	}
	return fmt.Sprintf("%d 项待处理，%d 项处理中", s.Pending, s.Processing)
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func classifyControlError(err error) string {
	if err == nil {
		return ""
	}
	if IsControlAuthDenied(err) {
		return "auth"
	}
	var ctrlErr *ControlResponseError
	var receiptErr *ControlReceiptError
	if (errors.As(err, &ctrlErr) && ctrlErr != nil) || (errors.As(err, &receiptErr) && receiptErr != nil) {
		return "response"
	}
	return "unreachable"
}

func classifyHealthError(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *OfficialHTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		if httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden {
			return "auth"
		}
		return "response"
	}
	if strings.Contains(err.Error(), "official credential unavailable") {
		return "auth"
	}
	return "unreachable"
}

func monitorSnapshotOutcome(snap *ServiceMonitorSnapshot) (string, error) {
	if snap == nil {
		return "", nil
	}
	if snap.GatewayOK != nil && !*snap.GatewayOK {
		return "degraded", errors.New(firstNonEmptyText(snap.LastError, snap.StartupError, "gateway_not_ready"))
	}
	if snap.State == "starting" || snap.EnginePhase == "starting" {
		return "starting", nil
	}
	if snap.State == "exited" || snap.EnginePhase == "exited" {
		return "exited", nil
	}
	if snap.State == "degraded" || snap.EnginePhase == "degraded" {
		return "degraded", errors.New(firstNonEmptyText(snap.LastError, snap.StartupError, "engine_unavailable"))
	}
	if snap.EngineOK != nil {
		if *snap.EngineOK {
			return "ready", nil
		}
		return "degraded", errors.New(firstNonEmptyText(snap.LastError, snap.StartupError, "engine_not_ready"))
	}
	if snap.State == "ready" || snap.EnginePhase == "ready" {
		return "ready", nil
	}
	return "unknown", nil
}

func (a *Controller) DualStateSummary() DualStateSummary {
	m := &a.monitor
	snap := m.Snapshot
	key := dualStateCacheKey{
		state: m.State, controlChecked: m.ControlChecked, controlReachable: m.ControlReachable,
		controlErrorKind: m.ControlErrorKind, lastError: m.LastError, snapshot: snap,
	}
	if m.dualCacheValid && m.dualCacheKey == key {
		return m.dualCacheVal
	}
	gatewayHealthy := m.ControlReachable || (!m.ControlChecked && snap.GatewayHealthy())
	if snap != nil && snap.GatewayOK != nil && !*snap.GatewayOK {
		gatewayHealthy = false
	}
	engineStarting := gatewayHealthy && (m.State == "starting" ||
		(m.State == "" && snap != nil && (snap.State == "starting" || snap.EnginePhase == "starting")))
	var pending, processing int
	var work *api.InboxWorkCounts
	var startupErr, snapLastErr, pauseReason, statusSummary string
	hasInbox, inboxPaused := false, false
	if snap != nil {
		startupErr, snapLastErr, statusSummary = strings.TrimSpace(snap.StartupError), strings.TrimSpace(snap.LastError), strings.TrimSpace(snap.StatusSummary)
		if snap.Inbox != nil {
			hasInbox, work = true, snap.Inbox.Work
			pending, processing = max(0, snap.Inbox.Pending), max(0, snap.Inbox.Processing)
			inboxPaused, pauseReason = snap.Inbox.ExtractionPaused, strings.TrimSpace(snap.Inbox.PauseReason)
		}
	}
	engineFault := gatewayHealthy && !engineStarting && (m.State == "degraded" || m.State == "exited" ||
		(snap != nil && (snap.EnginePhase == "degraded" || snap.EnginePhase == "exited" || (snap.EngineOK != nil && !*snap.EngineOK))))
	extractionPaused := engineFault
	if hasInbox {
		extractionPaused = gatewayHealthy && inboxPaused
	}
	reason := ""
	if engineStarting || extractionPaused || engineFault {
		reason = humanDualStateReason(startupErr, statusSummary, snapLastErr, strings.TrimSpace(m.LastError), pauseReason)
	}
	summary := DualStateSummary{
		Work: work, GatewayHealthy: gatewayHealthy, EngineStarting: engineStarting,
		ExtractionPaused: extractionPaused, EngineFault: engineFault,
		Pending: pending, Processing: processing, Reason: reason,
	}
	m.dualCacheKey, m.dualCacheVal, m.dualCacheValid = key, summary, true
	return summary
}

func (a *Controller) ShowsHandoffPauseInline(summary DualStateSummary) bool {
	if summary.EngineFault || !summary.ExtractionPaused || summary.Reason != handoffPauseReason ||
		a.access.SettingsSection != "记忆提炼" || !a.integrations.generationReady() {
		return false
	}
	row := a.inlineAgentHandoff()
	return row != nil && isConfirmingHandoffStatus(row.Status)
}

func humanDualStateReason(startupErr, statusSummary, snapLastErr, monitorLastErr, pauseReason string) string {
	if startupErr != "" {
		return controlplane.RedactSecretText(startupErr)
	}
	if statusSummary != "" && statusSummary != "提炼服务运行正常" && statusSummary != "记忆引擎正在处理提炼任务，运行正常" {
		return controlplane.RedactSecretText(statusSummary)
	}
	raw := firstNonEmptyText(snapLastErr, monitorLastErr, pauseReason)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "engine_timeout") || strings.Contains(lower, "engine request timed out"):
		return "记忆引擎响应超时，请稍后重试或查看服务日志"
	case lower == "engine_unavailable" || strings.Contains(lower, "connection refused"):
		return "记忆引擎暂时无法连接，请查看服务状态"
	case lower == "engine_not_ready":
		return "记忆引擎尚未就绪，请稍候"
	case lower == "no_active_profile":
		return "尚未配置或启用记忆提炼模型"
	case lower == "handoff_unconfirmed":
		return handoffPauseReason
	}
	return controlplane.RedactSecretText(raw)
}

func (m ServiceMonitorState) EffectiveCompletionURL(configured string) string {
	return firstNonEmptyText(m.CompletionEndpoint, configured)
}

func (a *Controller) EffectiveCompletionURL() string {
	return a.monitor.EffectiveCompletionURL(a.config.CompletionURL)
}

func (a *Controller) refreshServiceMonitor() { a.PollServiceMonitor(true) }

func (a *Controller) PollServiceMonitor(allowLogs bool) {
	if !a.canDispatch() || a.monitor.Polling {
		return
	}
	client := a.client
	completionURL, setupOnly := a.config.CompletionURL, a.isSetupOnlyRuntime()
	controlClient, hasControl := a.accessClient()
	a.monitor.Request++
	request := a.monitor.Request
	a.monitor.Polling = true
	a.monitor.NextPollAt = time.Now().Add(10 * time.Second)
	includeLogs := a.monitor.Expanded || a.monitor.State == "degraded" || a.monitor.State == "exited"

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var healthErr, controlErr error
		var latencyMs, controlLatencyMs float64
		var hasControlLatency bool
		var snap *ServiceMonitorSnapshot
		if hasControl {
			var fetched ServiceMonitorSnapshot
			path := "/v1/runtime/monitor"
			if allowLogs && includeLogs {
				path += "?include_logs=1"
			}
			ctrlStarted := time.Now()
			controlErr = controlClient.request(ctx, "GET", path, nil, &fetched)
			if controlErr == nil {
				controlLatencyMs = float64(time.Since(ctrlStarted).Microseconds()) / 1000.0
				hasControlLatency, snap = true, &fetched
				latencyMs = controlLatencyMs
				if snap.LatencyMs != nil {
					latencyMs = *snap.LatencyMs
				}
				_, healthErr = monitorSnapshotOutcome(snap)
			} else {
				healthErr = controlErr
			}
		} else if strings.TrimSpace(client.Config.ServiceURL) != "" {
			started := time.Now()
			_, healthErr = client.request(ctx, "GET", "/health", nil)
			latencyMs = float64(time.Since(started).Microseconds()) / 1000.0
		} else {
			healthErr = errors.New("service_url_not_configured")
		}

		completion, completionEndpoint, completionErrorCode := "未配置", "", ""
		var completionPayload struct {
			Provider     string          `json:"provider"`
			Model        string          `json:"model"`
			AgentDefault json.RawMessage `json:"agent_default"`
		}
		var completionLatencyMs float64
		var hasCompletionLatency bool
		probeStandalone := func() {
			if completionURL == "" {
				return
			}
			cc := Client{Config: Config{ServiceURL: completionURL}, HTTP: client.HTTP}
			started := time.Now()
			if body, e := cc.request(ctx, "GET", "/health", nil); e == nil {
				completionLatencyMs = float64(time.Since(started).Microseconds()) / 1000.0
				hasCompletionLatency = true
				completion = "端点已连接（登录状态以实际请求为准）"
				_ = json.Unmarshal(body, &completionPayload)
			} else {
				completion = e.Error()
			}
			completionEndpoint = completionURL
		}
		switch {
		case setupOnly:
			completion = SetupOnlyCompletion
		case hasControl:
			started := time.Now()
			err := controlClient.request(ctx, "GET", "/v1/completion/health", nil, &completionPayload)
			switch {
			case err == nil:
				completionLatencyMs = float64(time.Since(started).Microseconds()) / 1000.0
				hasCompletionLatency = true
				completion, completionEndpoint = "端点已连接（登录状态以实际请求为准）", controlClient.Config.URL
			case IsControlErrorCode(err, http.StatusServiceUnavailable, "bridge_inactive"):
				completion, completionEndpoint = CompletionInactiveStatus, controlClient.Config.URL
			case IsControlErrorCode(err, http.StatusNotFound, "not_configured"):
				completion, completionEndpoint = "未配置", ""
			case isControlStatus(err, http.StatusNotFound):
				normComp := strings.TrimRight(strings.TrimSpace(completionURL), "/")
				normCtrl := strings.TrimRight(strings.TrimSpace(controlClient.Config.URL), "/")
				if normComp != "" && normComp != normCtrl {
					probeStandalone()
				} else if normComp != "" {
					completion, completionEndpoint = controlplane.RedactSecretText(err.Error()), controlClient.Config.URL
				}
			default:
				completion, completionEndpoint = controlplane.RedactSecretText(err.Error()), controlClient.Config.URL
				var ctrlErr *ControlResponseError
				if errors.As(err, &ctrlErr) && ctrlErr != nil {
					completionErrorCode = ctrlErr.Code
				}
			}
		case completionURL != "":
			probeStandalone()
		}

		a.dispatch(func() {
			if request != a.monitor.Request {
				return
			}
			a.monitor.CompletionEndpoint, a.monitor.CompletionErrorCode = completionEndpoint, completionErrorCode
			if strings.HasPrefix(completion, "端点已连接") {
				a.monitor.CompletionProvider = strings.TrimSpace(completionPayload.Provider)
				a.monitor.CompletionModel = strings.TrimSpace(completionPayload.Model)
				rawDefault := strings.TrimSpace(string(completionPayload.AgentDefault))
				a.monitor.CompletionAgentDefault = rawDefault != "" && rawDefault != "null" && rawDefault != "false" && rawDefault != "{}"
			} else {
				a.monitor.CompletionProvider, a.monitor.CompletionModel, a.monitor.CompletionAgentDefault = "", "", false
			}
			a.ApplyServiceMonitorResult(time.Now(), healthErr, latencyMs, completion, completionLatencyMs, hasCompletionLatency, hasControl, snap, controlErr, controlLatencyMs, hasControlLatency)
		})
	}()
}

func (a *Controller) ApplyServiceMonitorResult(now time.Time, healthErr error, latencyMs float64, completion string, completionLatencyMs float64, hasCompletionLatency bool, hasControl bool, snap *ServiceMonitorSnapshot, controlErr error, controlLatencyMs float64, hasControlLatency bool) {
	m := &a.monitor
	prevEngineReady := m.State == "ready"
	m.CompletionStatus, m.Polling, m.LastCheckedAt = completion, false, now
	m.ControlChecked, m.ControlReachable = hasControl, hasControl && controlErr == nil
	if m.ControlReachable && hasControlLatency {
		m.ControlLatencyMs, m.HasControlLatency = controlLatencyMs, true
	} else {
		m.ControlLatencyMs, m.HasControlLatency = 0, false
	}
	if strings.HasPrefix(completion, "端点已连接") && hasCompletionLatency {
		m.CompletionLatencyMs, m.HasCompletionLatency = completionLatencyMs, true
	} else {
		m.CompletionLatencyMs, m.HasCompletionLatency = 0, false
	}
	if hasControl && controlErr != nil {
		m.ControlError, m.ControlErrorKind = controlplane.RedactSecretText(controlErr.Error()), classifyControlError(controlErr)
	} else {
		m.ControlError, m.ControlErrorKind = "", ""
	}
	if hasControl && controlErr == nil && snap != nil {
		m.Snapshot = snap
		if snap.Summary != nil && snap.Summary.ProjectQueues != nil {
			a.reconcileProjectQueuesFromMonitor(snap.Summary.ProjectQueues)
		}
	}
	m.HealthErrorKind = ""

	if snap != nil {
		outcome, snapErr := monitorSnapshotOutcome(snap)
		switch outcome {
		case "starting":
			m.State, m.ConsecutiveFailures, m.HasLatency, m.EngineStatus = "starting", 0, false, "启动中"
			m.LastError = controlplane.RedactSecretText(firstNonEmptyText(snap.StartupError, snap.LastError))
			return
		case "exited":
			m.State, m.HasLatency, m.EngineStatus = "exited", false, "服务已退出"
			m.ConsecutiveFailures++
			m.LastError = controlplane.RedactSecretText(firstNonEmptyText(snap.LastError, snap.StartupError))
			return
		case "unknown":
			m.State, m.HasLatency, m.LastError, m.EngineStatus = "unknown", false, "", "状态未知"
			return
		case "degraded":
			m.ConsecutiveFailures++
			m.LastError = controlplane.RedactSecretText(snapErr.Error())
			m.State, m.HasLatency, m.EngineStatus = "degraded", false, m.LastError
			return
		}
	}
	if healthErr == nil {
		m.State, m.ConsecutiveFailures, m.LastOKAt, m.LastLatencyMs, m.HasLatency, m.LastError, m.EngineStatus =
			"ready", 0, now, latencyMs, true, "", "已连接"
		if !prevEngineReady && a.config.ProjectControl != nil && strings.TrimSpace(a.config.ProjectControl.URL) != "" {
			InvalidateControlCapabilitiesCache(a.config.ProjectControl.URL)
		}
		return
	}
	if !hasControl {
		m.HealthErrorKind = classifyHealthError(healthErr)
	}
	m.ConsecutiveFailures++
	m.LastError, m.HasLatency = controlplane.RedactSecretText(healthErr.Error()), false
	if !m.LastOKAt.IsZero() && m.ConsecutiveFailures < 3 {
		m.State, m.EngineStatus = "warning", "已连接"
		return
	}
	m.State, m.EngineStatus = "degraded", m.LastError
}

func (a *Controller) RefreshServiceMonitorIfDue(now time.Time) {
	if !a.canDispatch() || a.windowIsInactive() || a.windowIsHidden() || !a.monitor.PollEnabled || a.monitor.Polling || !HasServiceMonitorEndpoint(a.config) || now.Before(a.monitor.NextPollAt) {
		return
	}
	a.refreshServiceMonitor()
}

// --- Formatting, Log Translation & Diagnostics ---

func FormatBytesMB(b int64) string  { return fmt.Sprintf("%.0f MB", float64(b)/(1024*1024)) }
func FormatBytesGiB(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1024*1024*1024)) }

func FormatBytesCompact(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func FormatDurationCompact(ms float64) string {
	if ms < 0 {
		ms = 0
	}
	if ms >= 999.5 {
		return fmt.Sprintf("%.1f s", ms/1000.0)
	}
	return fmt.Sprintf("%.0f ms", ms)
}

func SanitizedMonitorURL(raw string) string {
	if raw == "" {
		return "未配置"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "未配置"
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

var (
	ansiEscapeRe       = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	controlCharRe      = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f]`)
	structlogLineRe    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})?)\s+\[\s*(info|warning|warn|error|critical|debug)\s*\]\s*(.+)$`)
	structlogLoggerRe  = regexp.MustCompile(`\s+\[([A-Za-z0-9_.:()-]+)\]\s*$`)
	routingIndexRe     = regexp.MustCompile(`^Dataset routing index for [^:]+:\s*(\d+)\s+row\(s\)\s+written,\s*(\d+)\s+removed$`)
	taskStartedRe      = regexp.MustCompile("^(?:Coroutine|Async Generator) task started:\\s*`([^`]+)`$")
	taskCompletedRe    = regexp.MustCompile("^(?:Coroutine|Async Generator) task completed:\\s*`([^`]+)`$")
	pipelineCompleteRe = regexp.MustCompile("^Pipeline item completed:\\s*`[^`]+`$")
	neighborhoodRe     = regexp.MustCompile(`^Neighborhood retrieval \(1-hop\):\s*(\d+)\s+nodes and\s*(\d+)\s+edges in\s*([^\s]+)$`)
	recallRe           = regexp.MustCompile(`^recall:\s*(\d+)\s+results across\b`)
	humanEngineTasks   = map[string]string{
		"build_document_index":          "建立文档索引",
		"load_dataset_content":          "加载项目内容",
		"add_data_points":               "写入知识图谱节点",
		"extract_graph_and_summarize":   "提炼图谱与摘要",
		"find_indexed_chunks":           "检查已索引片段",
		"extract_chunks_from_documents": "切分文档片段",
		"classify_documents":            "分类文档",
	}
)

func stripANSIEscapes(s string) string {
	return controlCharRe.ReplaceAllString(ansiEscapeRe.ReplaceAllString(s, ""), "")
}

func formatServiceLogTimestamp(raw string) string {
	if t, ok := parseEventTime(raw); ok {
		return t.Local().Format("2006/01/02 15:04:05")
	}
	return unknownEventTime
}

func humanEngineTask(name string) string {
	if label, ok := humanEngineTasks[name]; ok {
		return label
	}
	return name
}

func translateEngineInfoMessage(msg string) string {
	if m := routingIndexRe.FindStringSubmatch(msg); m != nil {
		if m[1] == "0" && m[2] == "0" {
			return "更新项目索引路由（无变更）"
		}
		return fmt.Sprintf("更新项目索引路由（写入 %s 条，移除 %s 条）", m[1], m[2])
	}
	if m := taskStartedRe.FindStringSubmatch(msg); m != nil {
		return "开始后台任务：" + humanEngineTask(m[1])
	}
	if m := taskCompletedRe.FindStringSubmatch(msg); m != nil {
		return "完成后台任务：" + humanEngineTask(m[1])
	}
	if pipelineCompleteRe.MatchString(msg) {
		return "记忆提炼管线完成一条记录"
	}
	if msg == "improve: global context index updated" {
		return "全局上下文索引已更新"
	}
	if m := neighborhoodRe.FindStringSubmatch(msg); m != nil {
		return fmt.Sprintf("图谱关联检索（%s 个节点、%s 条关系，耗时 %s）", m[1], m[2], m[3])
	}
	if m := recallRe.FindStringSubmatch(msg); m != nil {
		return fmt.Sprintf("记忆召回完成（命中 %s 条）", m[1])
	}
	if strings.HasPrefix(msg, "Skipping startup recovery for ") {
		return "跳过启动恢复（存在进行中的提炼任务）"
	}
	return msg
}

func formatStructuredServiceLog(cleaned string) (string, string, bool) {
	if !strings.HasPrefix(cleaned, "{") {
		return "", "", false
	}
	var entry struct {
		Event       string   `json:"event"`
		At          string   `json:"at"`
		ElapsedMs   *float64 `json:"elapsed_ms"`
		BackendKind string   `json:"backend_kind"`
		Component   string   `json:"component"`
	}
	if err := json.Unmarshal([]byte(cleaned), &entry); err != nil || entry.Event == "" {
		return "", "", false
	}
	switch entry.Event {
	case "capture_filtered":
		return formatServiceLogTimestamp(entry.At) + " · 警告 · 因采集规则未采集，请查看规则命中原因。", "warning", true
	case "inbox_failed", "capture_failed":
		return formatServiceLogTimestamp(entry.At) + " · 错误 · 采集记录处理失败，请查看队列详情。", "error", true
	case "request_finished":
	default:
		return "", "", false
	}
	var parts []string
	if entry.BackendKind != "" && entry.BackendKind != "unknown" {
		parts = append(parts, entry.BackendKind)
	} else if entry.Component != "" {
		parts = append(parts, entry.Component)
	}
	if entry.ElapsedMs != nil {
		if *entry.ElapsedMs >= 1000 {
			parts = append(parts, fmt.Sprintf("耗时 %.1fs", *entry.ElapsedMs/1000.0))
		} else {
			parts = append(parts, fmt.Sprintf("耗时 %.0f ms", *entry.ElapsedMs))
		}
	}
	detail := "完成处理请求"
	if len(parts) > 0 {
		detail += "（" + strings.Join(parts, "，") + "）"
	}
	return formatServiceLogTimestamp(entry.At) + " · 正常 · " + detail, "info", true
}

func formatServiceLogLine(raw string) (string, string) {
	cleaned := strings.TrimSpace(stripANSIEscapes(raw))
	if cleaned == "" {
		return "", ""
	}
	if display, level, ok := formatStructuredServiceLog(cleaned); ok {
		return display, level
	}
	if m := structlogLineRe.FindStringSubmatch(cleaned); m != nil {
		ts, rawLevel, msg := formatServiceLogTimestamp(m[1]), strings.ToLower(m[2]), strings.TrimSpace(m[3])
		if lm := structlogLoggerRe.FindStringSubmatch(msg); lm != nil && lm[1] != "REDACTED" {
			msg = strings.TrimSpace(msg[:len(msg)-len(lm[0])])
		}
		level, levelLabel := "info", "正常"
		switch rawLevel {
		case "warning", "warn":
			level, levelLabel = "warning", "警告"
		case "error", "critical":
			level, levelLabel = "error", "错误"
		case "debug":
			level, levelLabel = "debug", "调试"
		default:
			msg = translateEngineInfoMessage(msg)
		}
		return fmt.Sprintf("%s · %s · %s", ts, levelLabel, msg), level
	}
	lower, level := strings.ToLower(cleaned), ""
	switch {
	case strings.Contains(lower, "error") || strings.Contains(lower, "exited") || strings.Contains(lower, "failed") || strings.Contains(lower, "traceback"):
		level = "error"
	case strings.Contains(lower, "warn"):
		level = "warning"
	}
	ts, message := plainServiceLogParts(cleaned)
	switch {
	case strings.HasPrefix(message, "gateway inbox:"):
		return ts + " · 错误 · 采集队列处理遇到异常，请查看原始日志。", "error"
	case strings.HasPrefix(message, "gateway store:"):
		return ts + " · 错误 · 网关无法访问本地数据，请查看原始日志。", "error"
	case strings.HasPrefix(message, "capture_filtered"):
		return ts + " · 警告 · 因采集规则未采集，请查看规则命中原因。", "warning"
	}
	return ts + " · " + message, level
}

func plainServiceLogParts(cleaned string) (string, string) {
	const layout = "2006/01/02 15:04:05"
	if len(cleaned) > len(layout) && cleaned[len(layout)] == ' ' {
		if t, err := time.ParseInLocation(layout, cleaned[:len(layout)], time.Local); err == nil {
			return t.Format(layout), strings.TrimSpace(cleaned[len(layout):])
		}
	}
	prefix, message, _ := strings.Cut(cleaned, " ")
	if t, ok := parseEventTime(prefix); ok && strings.Contains(prefix, "T") {
		return t.Local().Format(layout), message
	}
	return unknownEventTime, cleaned
}

func formatMonitorHookErrorLine(e MonitorHookError) string {
	agentLabel := "Agent"
	if e.Kind != "" {
		agentLabel = connectionName(e.Kind)
	}
	reason := firstNonEmptyText(hookErrorSummary(&AgentHookError{ErrorType: e.ErrorType, Reason: e.Reason}), "未记录原因")
	return fmt.Sprintf("Hook 未记录（%s · %s）：%s", agentLabel, formatUnixTimeLocal(e.At), reason)
}

func (a *Controller) ServiceSummary() string {
	m := a.monitor
	var parts []string
	if m.HasLatency {
		parts = append(parts, "延迟 "+FormatDurationCompact(m.LastLatencyMs))
	} else if m.Snapshot != nil && m.Snapshot.LatencyMs != nil {
		parts = append(parts, "延迟 "+FormatDurationCompact(*m.Snapshot.LatencyMs))
	}
	if m.Snapshot != nil {
		if proc, ok := m.Snapshot.Processes["official"]; ok && proc.RSSBytes != nil {
			parts = append(parts, "内存 "+FormatBytesMB(*proc.RSSBytes))
		}
		if m.Snapshot.Disk != nil && m.Snapshot.Disk.FreeBytes > 0 {
			parts = append(parts, "磁盘余量 "+FormatBytesGiB(m.Snapshot.Disk.FreeBytes))
		}
		if m.Snapshot.Summary != nil && m.Snapshot.Summary.HookErrorsCount > 0 {
			parts = append(parts, fmt.Sprintf("Hook 未记录 %d", m.Snapshot.Summary.HookErrorsCount))
		}
	}
	return strings.Join(parts, " · ")
}

func (a *Controller) ServiceDiagnosticText() string {
	m := a.monitor
	var b strings.Builder
	fmt.Fprintf(&b, "记忆引擎状态: %s\n", firstNonEmptyText(m.State, m.EngineStatus))
	fmt.Fprintf(&b, "服务地址: %s\n", SanitizedMonitorURL(a.config.ServiceURL))
	fmt.Fprintf(&b, "最近检查时间：%s\n最近正常时间：%s\n", m.checkedTime(), m.lastOKTime())
	if m.HasLatency {
		fmt.Fprintf(&b, "健康检查延迟: %.1f ms\n", m.LastLatencyMs)
	}
	if m.ConsecutiveFailures > 0 {
		fmt.Fprintf(&b, "连续失败次数: %d\n", m.ConsecutiveFailures)
	}
	if m.LastError != "" {
		fmt.Fprintf(&b, "最近错误: %s\n", m.LastError)
	}
	if m.ControlChecked {
		if m.ControlReachable {
			if m.HasControlLatency {
				fmt.Fprintf(&b, "接入网关状态: 已连接 (延迟 %.1f ms)\n", m.ControlLatencyMs)
			} else {
				b.WriteString("接入网关状态: 已连接\n")
			}
		} else if m.ControlError != "" {
			fmt.Fprintf(&b, "接入网关状态: 异常 (%s)\n", m.ControlError)
		}
	}
	if m.Snapshot != nil {
		for _, role := range []string{"official", "project_control", "completion"} {
			proc, ok := m.Snapshot.Processes[role]
			if !ok {
				continue
			}
			line := fmt.Sprintf("进程 %s: pid=%d", role, proc.PID)
			if proc.Alive != nil {
				line += fmt.Sprintf(" alive=%v", *proc.Alive)
			}
			if proc.RSSBytes != nil {
				line += " rss=" + FormatBytesMB(*proc.RSSBytes)
			}
			if proc.SelfRSSBytes != nil && (proc.RSSBytes == nil || *proc.SelfRSSBytes != *proc.RSSBytes) {
				line += " self_rss=" + FormatBytesMB(*proc.SelfRSSBytes)
			}
			if proc.ChildCount > 0 {
				line += fmt.Sprintf(" children=%d", proc.ChildCount)
			}
			b.WriteString(line + "\n")
		}
		if m.Snapshot.Disk != nil {
			fmt.Fprintf(&b, "磁盘可用空间: %s (低空间预警=%v)\n", FormatBytesGiB(m.Snapshot.Disk.FreeBytes), m.Snapshot.Disk.Low)
		}
		if s := m.Snapshot.Summary; s != nil {
			fmt.Fprintf(&b, "项目数: %d | Hook 未记录数: %d\n", s.ProjectsCount, s.HookErrorsCount)
			if s.FilteredCount > 0 || len(s.RecentFiltered) > 0 {
				fmt.Fprintf(&b, "因采集规则未采集：%d 条\n", max(s.FilteredCount, len(s.RecentFiltered)))
				for _, event := range s.RecentFiltered {
					fmt.Fprintf(&b, "  %s · %s\n", event.Rule, formatFilteredCaptureLine(event))
				}
			}
			for _, he := range s.HookErrors {
				b.WriteString("  " + formatMonitorHookErrorLine(he) + "\n")
			}
			if s.RecentProcessingMs != nil {
				fmt.Fprintf(&b, "最近模型生成耗时: %s\n", FormatDurationCompact(*s.RecentProcessingMs))
			}
			if s.GenerationReceiptVerified != nil {
				fmt.Fprintf(&b, "模型回执校验: %v\n", *s.GenerationReceiptVerified)
			}
			if s.BacklogFilesCount > 0 || s.LargestGraphDBBytes > 0 {
				fmt.Fprintf(&b, "积压文件数: %d | 最大图谱库: %s\n", s.BacklogFilesCount, FormatBytesCompact(s.LargestGraphDBBytes))
			}
			if s.RecallQueries != nil && s.RecallQueries.TotalQueries > 0 {
				rate := ""
				if s.RecallQueries.HitRate != nil {
					rate = fmt.Sprintf(" (命中率 %.1f%%)", *s.RecallQueries.HitRate*100)
				}
				fmt.Fprintf(&b, "记忆召回统计: 查询 %d 次 | 命中 %d 次%s\n", s.RecallQueries.TotalQueries, s.RecallQueries.HitQueries, rate)
			}
		}
		if len(m.Snapshot.LogTail) > 0 {
			b.WriteString("日志尾部（已脱敏）:\n")
			for _, line := range m.Snapshot.LogTail {
				b.WriteString("  " + stripANSIEscapes(line) + "\n")
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// --- Status & Time Formatters ---

func parseEventTime(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006/01/02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func formatEventTimeLocal(raw string) string {
	if t, ok := parseEventTime(raw); ok {
		return t.Local().Format(eventTimeLayout)
	}
	return unknownEventTime
}

func formatUnixTimeLocal(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) || sec >= math.MaxInt64 {
		return unknownEventTime
	}
	return time.Unix(int64(sec), 0).Local().Format(eventTimeLayout)
}

func formatAutoCaptureStatus(enabled bool, updatedAt, actor, reason string) (title, desc, tone string) {
	ts := formatEventTimeLocal(updatedAt)
	if enabled {
		desc = "新会话将自动采集并异步提炼记忆。"
		if ts != unknownEventTime {
			desc = "开启于 " + ts + " · " + desc
		}
		return "自动采集已开启 · 正常", desc, "ok"
	}
	why := "原因未记录"
	switch {
	case actor == "system":
		why = "由系统暂停"
	case reason == "user_disabled" || actor == "user":
		why = "由用户关闭"
	}
	return "自动采集已关闭", fmt.Sprintf("自动采集已暂停 · %s · %s；关闭期间的新会话不会自动采集，开启右侧开关可恢复。", ts, why), "neutral"
}

func readableFailure(raw, fallback string) string {
	han := false
	for _, r := range raw {
		if unicode.Is(unicode.Han, r) {
			han = true
		} else if !strings.ContainsRune(" ，。；、！？（）", r) {
			return fallback
		}
	}
	if han {
		return raw
	}
	return fallback
}

func formatInboxFailureUI(rawErr, lastErrorAt string, recent []api.InboxFailure) (headline, detail, tech string) {
	headline = readableFailure(rawErr, "采集记录暂未处理完成")
	detail = "点击右侧「一键重试」重新处理，或展开技术详情排查。"
	var diagnostics []string
	if len(recent) > 0 {
		failure := recent[0]
		if failure.Summary != "" {
			headline = failure.Summary
		}
		if lastErrorAt == "" {
			lastErrorAt = failure.LastErrorAt
		}
		if failure.NextAction != "" {
			detail = failure.NextAction
		}
		for _, f := range recent {
			attempt := ""
			if f.ExtractAttemptID != "" {
				attempt = "\n提炼尝试 " + f.ExtractAttemptID
				if f.ExtractFailedPhase != "" {
					attempt += " · " + f.ExtractFailedPhase
				}
			}
			technical := controlplane.RedactSecretText(f.LastError)
			if f.ErrorCode != "" && !strings.Contains(technical, f.ErrorCode) {
				technical = f.ErrorCode + " · " + technical
			}
			diagnostics = append(diagnostics, fmt.Sprintf("%s · 尝试 %d 次 · %s%s\n%s", f.ID, f.Attempts,
				formatEventTimeLocal(f.LastErrorAt), attempt, technical))
		}
	} else if rawErr != "" {
		if strings.Contains(rawErr, "official_extract_failed") {
			headline = "记忆提炼失败，原因未记录"
		}
		diagnostics = append(diagnostics, controlplane.RedactSecretText(rawErr))
	}
	return headline, formatEventTimeLocal(lastErrorAt) + " · " + detail, strings.Join(diagnostics, "\n\n")
}

func formatFilteredCaptureLine(ev api.CaptureFilterEvent) string {
	line := formatEventTimeLocal(ev.OccurredAt) + " · " + ev.Reason
	if ev.NextAction != "" {
		line += " " + ev.NextAction
	}
	return line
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
	if !observed.IsZero() {
		return observed.Local().Format(eventTimeLayout)
	}
	return unknownEventTime
}

func (m *ServiceMonitorState) checkedTime() string {
	if m.Snapshot != nil && m.ControlReachable {
		return monitorDisplayTime(m.Snapshot.CheckedAtISO, m.Snapshot.CheckedAt, m.LastCheckedAt)
	}
	if m.Snapshot != nil && m.LastCheckedAt.IsZero() {
		return monitorDisplayTime(m.Snapshot.CheckedAtISO, m.Snapshot.CheckedAt, time.Time{})
	}
	return monitorDisplayTime("", 0, m.LastCheckedAt)
}

func (m *ServiceMonitorState) lastOKTime() string {
	if m.Snapshot != nil && (m.Snapshot.LastOKAtISO != "" || m.Snapshot.LastOKAt > 0) {
		return monitorDisplayTime(m.Snapshot.LastOKAtISO, m.Snapshot.LastOKAt, m.LastOKAt)
	}
	return monitorDisplayTime("", 0, m.LastOKAt)
}

func (m *ServiceMonitorState) alertText() string {
	cause := readableFailure(m.LastError, "本地提炼服务未能通过健康检查")
	switch raw := strings.ToLower(m.LastError); {
	case strings.Contains(raw, "timeout"), strings.Contains(raw, "deadline"):
		cause = "连接或等待提炼服务响应超时"
	case strings.Contains(raw, "engine_internal_error"), strings.Contains(raw, "official_extract_failed"), strings.Contains(raw, "http 500"):
		cause = "记忆提炼服务内部出错"
	case strings.Contains(raw, "connection refused"), strings.Contains(raw, "unavailable"), strings.Contains(raw, "http 502"), strings.Contains(raw, "http 503"):
		cause = "提炼服务暂时无法连接"
	case strings.Contains(raw, "unauthorized"), strings.Contains(raw, "forbidden"), strings.Contains(raw, "http 401"), strings.Contains(raw, "http 403"):
		cause = "提炼服务拒绝访问，请检查服务凭据"
	}
	action, ts := "请展开服务日志核对原因，必要时手动重启服务。", m.checkedTime()
	if snap := m.Snapshot; snap != nil && (m.State == "exited" && snap.State == "exited" || m.State != "exited" && snap.State == "degraded") {
		if snap.StatusSummary != "" {
			cause = snap.StatusSummary
		}
		if snap.NextAction != "" {
			action = snap.NextAction
		}
		if snap.LastErrorAt != "" {
			ts = formatEventTimeLocal(snap.LastErrorAt)
		} else if m.State == "exited" {
			ts = unknownEventTime
		}
	}
	switch m.State {
	case "exited":
		if !strings.Contains(cause, "服务未自动重启") {
			cause = "记忆引擎已退出，服务未自动重启"
		}
	case "warning":
		cause = fmt.Sprintf("检测到短暂健康波动（连续失败 %d/3 次）：%s", m.ConsecutiveFailures, cause)
		action = "正在继续检查；若持续失败，请展开服务日志排查。"
	}
	return cause + " · " + ts + " · " + action
}
