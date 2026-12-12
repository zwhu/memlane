package app

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type FailureExplanation struct{ Label, Summary, Hint string }
type DiagnosticSource struct{ ServiceURL, ServiceCommit, OfficialData, ActiveExtraction string }

var (
	failureClassAliases = map[string]string{
		"context_deadline_exceeded": "engine_timeout",
		"APITimeoutError":           "TimeoutError", "TimeoutException": "TimeoutError",
		"APIConnectionError": "ConnectError", "ConnectionError": "ConnectError", "ConnectionRefusedError": "ConnectError", "ConnectionResetError": "ConnectError",
		"UnauthorizedError": "PermissionDeniedError", "AuthenticationError": "PermissionDeniedError",
		"pi_timeout": "codex_timeout", "antigravity_timeout": "codex_timeout",
		"pi_model_failed": "codex_model_failed", "antigravity_model_failed": "codex_model_failed",
		"pi_upstream_error": "codex_upstream_error",
		"pi_rate_limited":   "codex_rate_limited",
		"pi_quota_exceeded": "codex_quota_exceeded",
		"pi_context_exceeded": "codex_context_exceeded",
		"pi_output_limit": "codex_output_limit", "antigravity_output_limit": "codex_output_limit",
		"pi_authentication_required": "codex_authentication_required", "antigravity_authentication_required": "codex_authentication_required",
		"codex_auth_unavailable": "codex_authentication_required", "codex_authentication_failed": "codex_authentication_required",
		"pi_process_unavailable": "codex_process_unavailable", "antigravity_process_unavailable": "codex_process_unavailable",
		"pi_schema_failed": "codex_schema_failed", "antigravity_schema_failed": "codex_schema_failed", "antigravity_structured_output_missing": "codex_schema_failed",
		"pi_transport_closed": "codex_transport_closed", "pi_transport_closed_or_limit": "codex_transport_closed",
		"codex_transport_closed_or_limit": "codex_transport_closed",
		"antigravity_transport_closed": "codex_transport_closed", "antigravity_transport_closed_or_limit": "codex_transport_closed",
		"codex_stream_disconnected": "codex_transport_closed", "pi_stream_disconnected": "codex_transport_closed",
		"codex_connection_failed": "codex_transport_closed", "pi_connection_failed": "codex_transport_closed",
		"pi_sleep_interrupted": "codex_sleep_interrupted", "antigravity_sleep_interrupted": "codex_sleep_interrupted",
		"codex_tool_or_rpc_rejected": "codex_unexpected_tool_execution", "pi_tool_rejected": "codex_unexpected_tool_execution",
		"pi_tool_or_retry_rejected": "codex_unexpected_tool_execution", "antigravity_tool_rejected": "codex_unexpected_tool_execution",
		"antigravity_tools_not_isolated": "traex_tools_not_isolated",
		"pi_model_or_state_changed": "codex_model_or_permissions_changed", "antigravity_model_or_context_changed": "codex_model_or_permissions_changed",
		"pi_event_unrecognized": "codex_event_unrecognized",
		"pi_process_cleanup_unknown": "codex_process_cleanup_unknown", "antigravity_process_cleanup_unknown": "codex_process_cleanup_unknown",
		"cli_model_failed": "codex_model_failed", "cli_quota_exceeded": "codex_quota_exceeded", "cli_output_limit": "codex_output_limit",
		"rate_limited": "codex_rate_limited", "authorization_failed": "codex_authentication_required",
		"request_invalid": "codex_request_invalid", "extract_timeout": "codex_timeout",
		"official_extract_failed": "processing_failed",
	}
	failureExplanations = map[string]FailureExplanation{
		"engine_unavailable":    {"提炼服务暂时无法连接", "采集记录暂未完成处理，提炼服务无法连接。", "请在服务监控中检查运行状态，服务恢复后重试。"},
		"engine_internal_error": {"记忆提炼内部出错", "提炼服务仍在运行，但执行本次任务时内部发生错误。", "可展开下方「技术信息」或服务日志排查原因，必要时重启服务后重试。"},
		"engine_timeout":        {"提炼服务响应超时", "服务未在等待时间内完成请求。", "请确认本地服务和模型端点可以连接，然后重试。"},
		"capture_paused":        {"自动采集已暂停", "当前项目没有接收自动采集的新会话。", "如需恢复，请在项目设置中打开自动采集。"},
		"capture_filtered":      {"因采集规则未采集", "记录命中采集规则，原文保留在本机。", "请在项目采集状态中查看规则和原因，无需重试。"},
		"ConnectTimeout":        {"连接超时", "在尝试连接模型接口或外部服务时未能建立连接，等待超时后中断。", "常见于网络断开、电脑休眠、代理中断或目标服务暂不可达。"},
		"ReadTimeout":           {"等待响应超时", "已连接到服务，但等待返回结果超时。", "常见于模型响应较慢、处理内容较多或服务繁忙。"},
		"TimeoutError":          {"操作超时", "本次操作未能在超时限制内完成。", "常见于网络波动、电脑休眠或模型响应较慢。"},
		"ConnectError":          {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
		"BadGatewayError":       {"提炼模型代理异常", "后台提炼调用上游模型接口时返回网关错误（HTTP 502），原对话已保存在本机。", "常见于网络瞬时波动或上游连接中断，可稍后在项目「管理」中一键重试。"},
		"BrokenPipeError":       {"连接管道已断开", "与本地服务或子进程的通信管道中途断开。", "常见于进程被中断、重启或输出流提前关闭。"},
		"PermissionDeniedError": {"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"},
		"RateLimitError":        {"请求频率受限", "触发了模型接口的请求频率或额度限制。", "请稍后重试，或在「设置 › 记忆提炼」核对当前模型额度。"},
		"codex_timeout":                      {"提炼模型响应超时", "后台调用记忆提炼模型时未在限定时间内返回结果（不影响已保存的原始对话）。", "可在项目「管理」中一键重试；若持续超时，请在「设置 › 记忆提炼」检查所选提炼 CLI 与模型响应速度。"},
		"codex_transport_closed":             {"提炼模型连接中断", "后台调用记忆提炼模型期间连接中途断开或进程意外退出（不影响已保存的原始对话）。", "通常为网络波动或上游断流，可在项目「管理」中一键重试，或检查本机网络与代理设置。"},
		"codex_sleep_interrupted":            {"提炼过程中设备休眠中断", "后台提炼记忆期间设备进入休眠，导致提炼模型连接中断（原对话已保存在本机）。", "请在项目「管理」中点击「一键重试」继续提炼。"},
		"codex_model_failed":                 {"提炼模型请求失败", "后台通过所选提炼 CLI 调用模型时返回错误，未能完成本次提炼（不影响已保存的原始对话）。", "可稍后在项目「管理」中重试，或在「设置 › 记忆提炼」核对所选 CLI 的登录状态与可用模型。"},
		"codex_upstream_error":               {"提炼模型上游服务异常", "后台提炼模型所连接的上游服务暂时返回异常（不影响已保存的原始对话）。", "通常为上游模型服务短暂波动，可稍后重试或在「设置 › 记忆提炼」切换其他提炼模型。"},
		"codex_rate_limited":                 {"提炼模型请求频率受限", "后台提炼模型当前账号触发了频率限制（不影响已保存的原始对话）。", "请稍后重试，或在「设置 › 记忆提炼」切换其他提炼模型。"},
		"codex_quota_exceeded":               {"提炼模型额度不足", "后台提炼模型当前账号额度或预算不足（不影响已保存的原始对话）。", "请检查账号额度，或在「设置 › 记忆提炼」更换其他提炼方式。"},
		"codex_context_exceeded":             {"会话内容超出提炼模型上下文上限", "本次待提炼的对话长度超出了所选提炼模型的上下文窗口上限（原对话已保存在本机）。", "可在「设置 › 记忆提炼」改选上下文窗口更大的模型后重试。"},
		"codex_output_limit":                 {"提炼模型输出达到长度上限", "后台提炼模型输出达到长度上限被截断，未能生成完整记忆（原对话已保存在本机）。", "可点击重试，或在「设置 › 记忆提炼」更换提炼模型。"},
		"codex_authentication_required":      {"提炼模型登录凭据不可用", "后台提炼未读取到所选本机 CLI 的有效登录凭据，或登录态已过期（不影响已保存的原始对话）。", "请在终端重新登录对应提炼 CLI 后重试，或在「设置 › 记忆提炼」切换其他提炼方式。"},
		"codex_model_unavailable":            {"所选提炼模型不可用", "后台提炼 CLI 找不到当前配置的提炼模型，或该模型暂不可用（原对话已保存在本机）。", "请在「设置 › 记忆提炼」重新选择可用模型并启用后重试。"},
		"codex_process_unavailable":          {"提炼 CLI 进程无法启动", "后台未能正常启动所选本机提炼 CLI 进程（不影响已保存的原始对话）。", "请确认对应提炼 CLI 已正确安装并可执行，或展开下方「技术信息」排查。"},
		"codex_schema_unsupported":           {"当前提炼模型不支持结构化输出", "所选提炼模型不支持 Memlane 所需的结构化输出格式（原对话已保存在本机）。", "请在「设置 › 记忆提炼」更换支持结构化输出的模型后重试。"},
		"codex_schema_failed":                {"提炼模型输出格式不符合要求", "后台提炼模型返回的内容未能通过结构化记忆格式校验（原对话已保存在本机）。", "建议在项目「管理」中重试，或在「设置 › 记忆提炼」切换更稳定的模型。"},
		"codex_request_invalid":              {"提炼模型拒绝了本次请求", "后台提炼请求参数或内容被模型服务拒绝（原对话已保存在本机）。", "请在「设置 › 记忆提炼」核对当前模型配置，或切换其他提炼模型后重试。"},
		"codex_unexpected_tool_execution":    {"提炼模型触发了预期外的工具调用", "后台提炼期间模型尝试执行预期外的工具调用，为保证安全已中止本次提炼（原对话已保存在本机）。", "请稍后重试，或在「设置 › 记忆提炼」更换提炼模型。"},
		"traex_tools_not_isolated":           {"提炼 CLI 缺少工具隔离支持", "当前本机提炼 CLI 版本缺少必需的工具隔离参数，已拒绝执行后台提炼。", "请更新对应提炼 CLI 至最新版本，或在「设置 › 记忆提炼」改用其他提炼方式。"},
		"codex_model_or_permissions_changed": {"提炼模型或权限与配置不一致", "后台提炼 CLI 实际使用的模型或权限策略与当前提炼配置不一致，已中止本次任务。", "请在「设置 › 记忆提炼」核对配置后重试。"},
		"codex_event_unrecognized":           {"提炼 CLI 返回了无法识别的协议事件", "后台提炼期间收到无法识别的 CLI 输出事件，未能完成本次提炼。", "请检查所选提炼 CLI 版本与配置后重试。"},
		"codex_process_cleanup_unknown":      {"提炼进程清理状态未确认", "后台提炼结束后未能确认 CLI 子进程已安全退出。", "请稍后重试，或检查本机提炼 CLI 进程状态。"},
		"processing_failed":                  {"提炼模型处理失败", "后台记忆提炼未能完成本次任务（不影响已保存的原始对话）。", "可在项目「管理」中一键重试，或展开下方「技术信息」核对当前提炼方式与服务日志。"},
		"":                                   {"未返回详细原因", "任务失败，未返回具体错误类型。", "可展开下方「技术信息」核对时间与运行 ID，或复制诊断信息排查。"},
	}
	failureStageLabels = map[string]string{
		"memify_pipeline": "提炼记忆流水线", "cognify_pipeline": "提炼记忆流水线", "memify": "提炼记忆任务", "improve": "提炼记忆任务", "cognify": "提炼记忆任务",
		"add_pipeline": "记录保存流程", "add": "记录保存任务", "remember": "记录保存任务",
		"recall": "召回记忆", "search": "搜索记忆", "forget": "清理内容", "delete": "清理内容", "prune": "清理内容",
	}
	diagnosticIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,160}$`)
	diagnosticModel      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@+-]{0,159}$`)
	diagnosticClass      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,127}$`)
)

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func matchOrEmpty(re *regexp.Regexp, s string) string {
	if re.MatchString(s) {
		return s
	}
	return ""
}
func safeErrorClass(class string) string { return matchOrEmpty(diagnosticClass, class) }
func diagnosticID(value string) string   { return matchOrEmpty(diagnosticIdentifier, value) }
func diagnosticTime(value string) string {
	if _, ok := officialTime(value); ok {
		return value
	}
	return ""
}

func DescribeFailureClass(class string) FailureExplanation {
	class = safeErrorClass(class)
	if alias, ok := failureClassAliases[class]; ok {
		class = alias
	}
	if exp, ok := failureExplanations[class]; ok {
		return exp
	}
	return FailureExplanation{class, fmt.Sprintf("执行过程中返回了 %s 错误。", class), "可展开下方「技术信息」核对阶段与日志位置，或复制诊断信息排查。"}
}

func FailureReason(class string) string { return DescribeFailureClass(class).Label }

func EventFailureReason(event overviewEvent) string {
	for _, r := range orderedFailures(event.Failures) {
		if r.ErrorClass != "" {
			return FailureReason(r.ErrorClass)
		}
	}
	return "未返回详细原因"
}

func FailureStageName(row activityRow) (string, string) {
	raw := diagnosticID(firstNonEmpty(row.Operation, row.Pipeline))
	if raw == "" {
		return "未知阶段", ""
	}
	if label, ok := failureStageLabels[raw]; ok {
		return label, raw
	}
	if mapped := ActivityName(raw); mapped != "记忆活动" {
		return mapped, raw
	}
	return raw, raw
}

func FormatDurationZH(d time.Duration) string {
	if d < time.Second {
		return "小于 1 秒"
	}
	total := int(d.Round(time.Second) / time.Second)
	switch {
	case total < 60:
		return fmt.Sprintf("%d 秒", total)
	case total < 3600:
		if m, s := total/60, total%60; s == 0 {
			return fmt.Sprintf("%d 分钟", m)
		} else {
			return fmt.Sprintf("%d 分 %d 秒", m, s)
		}
	default:
		if h, m := total/3600, (total%3600)/60; m == 0 {
			return fmt.Sprintf("%d 小时", h)
		} else {
			return fmt.Sprintf("%d 小时 %d 分", h, m)
		}
	}
}

func firstOfficialTime(values ...string) (time.Time, bool) {
	for _, raw := range values {
		if t, ok := officialTime(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func FormatLocalWindow(started, ended, created string, fallback time.Time, loc *time.Location) (string, string) {
	if loc == nil {
		loc = time.Local
	}
	if s, okS := officialTime(started); okS {
		if e, okE := officialTime(ended); okE && !e.Before(s) {
			sl, el, endFmt := s.In(loc), e.In(loc), "2006/01/02 15:04:05"
			if sl.Format("2006-01-02") == el.Format("2006-01-02") {
				endFmt = "15:04:05"
			}
			return sl.Format("2006/01/02 15:04:05") + " – " + el.Format(endFmt), FormatDurationZH(e.Sub(s))
		}
	}
	if t, ok := firstOfficialTime(ended, created, started); ok {
		return t.In(loc).Format("2006/01/02 15:04:05"), ""
	}
	if !fallback.IsZero() {
		return fallback.In(loc).Format("2006/01/02 15:04:05"), ""
	}
	return "时间未知", ""
}

func orderedFailures(failures []activityRow) []activityRow {
	out := append([]activityRow(nil), failures...)
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].ErrorClass != "") != (out[j].ErrorClass != "") {
			return out[i].ErrorClass != ""
		}
		at, aOK := firstOfficialTime(out[i].Ended, out[i].Created, out[i].Started)
		bt, bOK := firstOfficialTime(out[j].Ended, out[j].Created, out[j].Started)
		if aOK != bOK {
			return aOK
		}
		if aOK && !at.Equal(bt) {
			return at.After(bt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func diagnosticModelName(value string) string {
	trimmed := strings.TrimSpace(value)
	if !diagnosticModel.MatchString(trimmed) || strings.Contains(trimmed, "://") {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "sk-") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "password") {
		return ""
	}
	return trimmed
}

func formatExtractionMethod(bridgeKind, provider, model string) string {
	host := formatExtractionHost(diagnosticID(bridgeKind), diagnosticID(provider))
	model = diagnosticModelName(model)
	switch {
	case host != "" && model != "":
		return host + " · " + model
	case host != "":
		return host
	default:
		return model
	}
}

func formatExtractionHost(bridgeKind, provider string) string {
	switch strings.ToLower(strings.TrimSpace(bridgeKind)) {
	case "traex":
		return "TRAE CLI"
	case "codex":
		return "Codex CLI"
	case "pi":
		return "pi"
	case "antigravity":
		return "Antigravity CLI"
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "ollama":
		return "Ollama"
	case "openai":
		return "OpenAI"
	case "anthropic":
		return "Anthropic"
	case "openai_compatible":
		return "OpenAI 兼容 API"
	case "deepseek":
		return "DeepSeek"
	case "openrouter":
		return "OpenRouter"
	default:
		return strings.TrimSpace(firstNonEmpty(bridgeKind, provider))
	}
}

func formatConversationOrigin(origin string) string {
	raw := diagnosticID(strings.TrimSpace(origin))
	switch strings.ToLower(raw) {
	case "antigravity", "agy":
		return "Antigravity"
	case "codex":
		return "Codex"
	case "traex":
		return "TRAE CLI"
	case "trae_ide":
		return "TRAE CN"
	case "pi":
		return "pi"
	case "claude_code":
		return "Claude Code"
	case "cursor":
		return "Cursor"
	case "opencode":
		return "OpenCode"
	default:
		return raw
	}
}

func formatConversationOriginTech(origin string) string {
	raw := diagnosticID(origin)
	if raw == "" {
		return ""
	}
	label := formatConversationOrigin(raw)
	if label != "" && label != raw {
		return fmt.Sprintf("%s (%s)", label, raw)
	}
	return raw
}

func failureExtractionDisplay(recorded, active string) string {
	if recorded != "" {
		return recorded
	}
	if active != "" {
		return "未记录（当前设置：" + active + "）"
	}
	return "未记录"
}

func BuildFailureDetail(event overviewEvent, c DiagnosticSource, loc *time.Location) failureDetailModel {
	if loc == nil {
		loc = time.Local
	}
	dialogTitle := "任务失败详情"
	if event.Title != "" {
		dialogTitle = event.Title + " · 失败详情"
	}
	detail := failureDetailModel{
		EventKey: diagnosticID(event.Key), Datasets: EventDatasets(event),
		DialogTitle: dialogTitle, OperationTitle: event.Title, Project: event.Project,
		ServiceCommit: diagnosticID(c.ServiceCommit), ActiveExtraction: strings.TrimSpace(c.ActiveExtraction),
	}
	if !event.At.IsZero() {
		detail.EventUTC = event.At.UTC().Format(time.RFC3339Nano)
	}
	if u, err := url.Parse(c.ServiceURL); err == nil && u.Scheme != "" && u.Host != "" {
		detail.ServiceEndpoint = u.Scheme + "://" + u.Host
	}
	if c.OfficialData != "" {
		detail.LogDir = filepath.Join(c.OfficialData, "logs")
	}
	rowByRun, childHasError := map[string]activityRow{}, map[string]bool{}
	for _, r := range event.Failures {
		if r.Run != "" {
			rowByRun[r.Run] = r
		}
		if r.Parent != "" && r.ErrorClass != "" {
			childHasError[r.Parent] = true
		}
	}
	for _, r := range orderedFailures(event.Failures) {
		r.ErrorClass = safeErrorClass(r.ErrorClass)
		stageLabel, stageRaw := FailureStageName(r)
		reasonLabel, isWrapper := FailureReason(r.ErrorClass), r.ErrorClass == "" && r.Run != "" && childHasError[r.Run]
		extractMethod := formatExtractionMethod(r.ExtractBridgeKind, r.ExtractProvider, r.ExtractModel)
		detail.TechRecords = append(detail.TechRecords, overviewFailureTechRecord{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass, ReasonLabel: reasonLabel, IsParentWrapper: isWrapper,
			ID: diagnosticID(r.ID), Run: diagnosticID(r.Run), Parent: diagnosticID(r.Parent), Dataset: diagnosticID(r.Dataset), Origin: diagnosticID(r.Origin),
			ExtractMethod: extractMethod,
			CreatedUTC: diagnosticTime(r.Created), StartedUTC: diagnosticTime(r.Started), EndedUTC: diagnosticTime(r.Ended),
		})
		if isWrapper {
			continue
		}
		if detail.ExtractMethod == "" && extractMethod != "" {
			detail.ExtractMethod = extractMethod
		}
		if detail.ConversationOrigin == "" && r.Origin != "" {
			detail.ConversationOrigin = formatConversationOrigin(r.Origin)
		}
		started, ended := r.Started, r.Ended
		if p, ok := rowByRun[r.Parent]; ok && r.Parent != "" {
			started, ended = firstNonEmpty(started, p.Started), firstNonEmpty(ended, p.Ended)
		}
		localTime, dur := FormatLocalWindow(started, ended, r.Created, event.At, loc)
		detail.Items = append(detail.Items, overviewFailureDetailItem{stageLabel, stageRaw, r.ErrorClass, reasonLabel, localTime, dur})
	}
	if detail.ConversationOrigin == "" && event.Record.Origin != "" {
		detail.ConversationOrigin = formatConversationOrigin(event.Record.Origin)
	}
	if len(detail.Items) > 0 {
		p, exp := detail.Items[0], DescribeFailureClass(detail.Items[0].ErrorClass)
		detail.ReasonLabel, detail.ErrorClass, detail.Summary, detail.Hint = exp.Label, p.ErrorClass, exp.Summary, exp.Hint
		detail.StageLabel, detail.StageRaw, detail.LocalTime, detail.Duration, detail.FailureCount = p.StageLabel, p.StageRaw, p.LocalTime, p.Duration, len(detail.Items)
	} else {
		exp := DescribeFailureClass("")
		detail.ReasonLabel, detail.Summary, detail.Hint = exp.Label, exp.Summary, exp.Hint
		detail.LocalTime, detail.Duration = FormatLocalWindow("", "", "", event.At, loc)
	}
	return detail
}

func FailureReport(event overviewEvent, c DiagnosticSource) string {
	return reportForDetail(event, BuildFailureDetail(event, c, time.Local))
}

func reportForDetail(event overviewEvent, detail failureDetailModel) string {
	var out strings.Builder
	writePairs := func(pairs [][2]string) {
		for _, p := range pairs {
			if p[1] != "" {
				fmt.Fprintf(&out, "%s：%s\n", p[0], p[1])
			}
		}
	}
	reason, when := detail.ReasonLabel, firstNonEmpty(detail.LocalTime, "时间未知")
	if detail.ErrorClass != "" {
		reason += "（" + detail.ErrorClass + "）"
	}
	if detail.Duration != "" {
		when += "（耗时 " + detail.Duration + "）"
	}
	extractDisplay := ""
	if detail.ExtractMethod != "" || detail.ActiveExtraction != "" || detail.StageRaw == "cognify" || detail.StageRaw == "cognify_pipeline" || detail.StageRaw == "memify" || detail.StageRaw == "memify_pipeline" {
		extractDisplay = failureExtractionDisplay(detail.ExtractMethod, detail.ActiveExtraction)
	}
	out.WriteString("# Memlane 失败诊断\n\n")
	writePairs([][2]string{
		{"操作", detail.OperationTitle}, {"状态", event.State}, {"项目", detail.Project},
		{"提炼方式", extractDisplay}, {"对话来源", detail.ConversationOrigin},
		{"主要原因", reason}, {"发生时间", when}, {"时间（UTC）", detail.EventUTC},
		{"事件 ID", detail.EventKey}, {"服务地址", detail.ServiceEndpoint}, {"记忆引擎版本", detail.ServiceCommit},
	})
	out.WriteString("\n## 失败记录\n")
	if len(detail.TechRecords) == 0 {
		out.WriteString("未返回失败详情。\n")
	}
	for _, rec := range detail.TechRecords {
		stage, note := rec.StageLabel, rec.ReasonLabel
		if rec.StageRaw != "" && rec.StageRaw != rec.StageLabel {
			stage += "（" + rec.StageRaw + "）"
		}
		if rec.IsParentWrapper {
			note = "外层任务（由子阶段错误触发，未附额外错误类型）"
		}
		recExtract := rec.ExtractMethod
		if recExtract == "" && (rec.StageRaw == "cognify" || rec.StageRaw == "cognify_pipeline" || rec.StageRaw == "memify" || rec.StageRaw == "memify_pipeline") {
			recExtract = failureExtractionDisplay("", detail.ActiveExtraction)
		}
		fmt.Fprintf(&out, "\n操作：%s\n", stage)
		writePairs([][2]string{
			{"错误类型", rec.ErrorClass}, {"说明", note}, {"提炼方式", recExtract}, {"对话来源", formatConversationOriginTech(rec.Origin)},
			{"记录 ID", rec.ID}, {"运行 ID", rec.Run}, {"父操作 ID", rec.Parent}, {"数据组", rec.Dataset},
			{"记录时间（UTC）", rec.CreatedUTC}, {"开始（UTC）", rec.StartedUTC}, {"结束（UTC）", rec.EndedUTC},
		})
	}
	if detail.LogDir != "" {
		fmt.Fprintf(&out, "\n本机日志目录：%s\n", detail.LogDir)
	}
	return out.String()
}
