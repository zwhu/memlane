package gateway

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

type CaptureFilterEventView = domain.CaptureFilterEvent

var filterSessionID = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,160}$`)

func safeFilterSessionID(id string) string {
	if filterSessionID.MatchString(id) && !hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Content: id}).Blocked {
		return id
	}
	return ""
}

func (s *Server) filterCapture(w http.ResponseWriter, ctx context.Context, req captureRequest, agent domain.Agent, project domain.Project, content any) bool {
	result := hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Host: cmp.Or(req.Host, agent.Kind), Kind: string(req.Kind), Content: content})
	if !result.Blocked {
		return false
	}
	event, err := s.recordCaptureFilter(ctx, project.ID, agent.ID, req.SessionID, result)
	if err != nil {
		writeDomainError(w, err)
		return true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "accepted": false, "filtered": true, "status": "filtered",
		"project_id": project.ID, "dataset_id": project.DatasetID, "filter_id": event.ID,
		"filter_rule": event.Rule, "filter_category": event.Category, "filter_source": event.Source,
		"filter_reason": event.Reason, "next_action": event.NextAction, "occurred_at": event.OccurredAt,
	})
	return true
}

func (s *Server) recordCaptureFilter(ctx context.Context, projectID, agentID, sessionID string, result hooks.CaptureFilterResult) (domain.CaptureFilterEvent, error) {
	return s.store.RecordCaptureFilterEvent(ctx, domain.CaptureFilterEvent{
		ProjectID: projectID, AgentID: agentID, HostKind: result.HostKind, SessionID: safeFilterSessionID(sessionID),
		ToolName: result.ToolName, Rule: result.Rule, Category: result.Category, Source: result.Source,
		Reason: result.Reason, NextAction: result.NextAction,
	})
}

var bridgeFailureReceipt = regexp.MustCompile(`(?m)(?:^|: )HTTP 50[234]: ([a-z0-9_]+): bridge_request_id=[a-f0-9]{32}$`)
var bridgeCodeToken = regexp.MustCompile(`\b[a-z][a-z0-9_]*\b`)
var missingCodexModel = regexp.MustCompile(`(?m)(?:^|: )codex_model_unavailable(?:: bridge_request_id=[a-f0-9]{32})?$`)
var nativeEvidenceValidationCode = regexp.MustCompile(`\bevidence_rejected\b`)
var nativeSourceValidationCode = regexp.MustCompile(`\b(?:lesson_source_invalid|source_phrase_wrong_entry)\b`)
var nativeSchemaValidationCode = regexp.MustCompile(`\b(?:lesson_invalid|lesson_state_key_required|lesson_type_invalid|completion_schema_invalid|completion_response_invalid|conflict_review_incomplete|codex_schema_failed|pi_schema_failed|antigravity_schema_failed|antigravity_structured_output_missing)\b`)

func describeNativeValidationFailure(errText string) (code, summary, nextAction string, ok bool) {
	const retry = "请点击「一键重试」，或展开技术详情查看具体出错位置。"
	if nativeEvidenceValidationCode.MatchString(errText) {
		return "evidence_rejected", "模型提炼的结论未通过原文证据校验", "请点击「一键重试」，或展开技术详情查看具体被拒原因。", true
	}
	if code := nativeSourceValidationCode.FindString(errText); code != "" {
		return code, "模型输出的来源引用未通过校验", retry, true
	}
	if code := nativeSchemaValidationCode.FindString(errText); code != "" {
		return code, "模型返回的提炼内容未通过格式校验", retry, true
	}
	return "", "", "", false
}

func describeBridgeFailureCode(code string, hasReceipt bool) (inboxFailureDescription, bool) {
	switch code {
	case "pi_sleep_interrupted", "codex_sleep_interrupted", "antigravity_sleep_interrupted":
		return inboxFailureDescription{
			code:       code,
			summary:    bridgeExtractionSummary(code),
			nextAction: "已超过自动重试次数，请点击「一键重试」。",
		}, true
	case "pi_timeout", "codex_timeout", "antigravity_timeout":
		return inboxFailureDescription{
			code:       code,
			summary:    bridgeExtractionSummary(code),
			nextAction: "请稍后点击「一键重试」；若持续超时，请检查模型响应速度或网络状态。",
		}, true
	}
	if !engine.IsBridgeExtractionFailure(code) {
		return inboxFailureDescription{}, false
	}
	switch code {
	case "traex_tools_not_isolated":
		return inboxFailureDescription{
			code:       code,
			summary:    "当前 TRAE CLI 缺少必需的工具隔离参数",
			nextAction: "请更新 TRAE CLI 至支持工具隔离参数的版本，或改用其他提炼方式后重试。",
		}, true
	case "codex_context_exceeded", "pi_context_exceeded":
		return inboxFailureDescription{
			code:       code,
			summary:    "提炼请求超过模型上下文上限",
			nextAction: "请切换到上下文更大的模型，再点击「一键重试」。",
		}, true
	case "pi_output_limit":
		return inboxFailureDescription{
			code:       code,
			summary:    "模型输出达到长度上限被截断",
			nextAction: "请点击「一键重试」，或在模型设置中调整输出上限。",
		}, true
	}
	if hasReceipt {
		return inboxFailureDescription{
			code:       code,
			summary:    bridgeExtractionSummary(code),
			nextAction: "请检查提炼配置后重试，技术详情包含桥接请求 ID。",
		}, true
	}
	if nativeSchemaValidationCode.MatchString(code) {
		return inboxFailureDescription{}, false
	}
	return inboxFailureDescription{
		code:       code,
		summary:    bridgeExtractionSummary(code),
		nextAction: bareBridgeFailureAction(code),
	}, true
}

func matchBareBridgeFailure(errText string) (inboxFailureDescription, bool) {
	for _, token := range bridgeCodeToken.FindAllString(errText, -1) {
		if desc, ok := describeBridgeFailureCode(token, false); ok {
			return desc, true
		}
	}
	return inboxFailureDescription{}, false
}

func bareBridgeFailureAction(code string) string {
	switch code {
	case "pi_authentication_required":
		return "请检查 Pi 登录状态或模型凭据，更新后再点击「一键重试」。"
	case "codex_authentication_required", "antigravity_authentication_required":
		return "请检查宿主登录状态或模型凭据，更新后再点击「一键重试」。"
	case "pi_auto_compaction_unexpected":
		return "请检查 Pi 配置后点击「一键重试」。"
	case "pi_event_unrecognized":
		return "请检查 Pi 版本与配置后点击「一键重试」。"
	case "codex_event_unrecognized":
		return "请检查 Codex 版本与配置后点击「一键重试」。"
	case "codex_process_cleanup_unknown":
		return "请稍后点击「一键重试」，或检查本机宿主进程状态。"
	default:
		return "请检查提炼配置后点击「一键重试」。"
	}
}

func describeInboxFailure(rawErr string) (code, summary, nextAction string) {
	if missingCodexModel.MatchString(rawErr) {
		return "codex_model_unavailable", "所选本机 CLI 找不到当前提炼模型", "请在「记忆提炼」设置中更换模型，启用后回到这里点「一键重试」。"
	}
	if match := bridgeFailureReceipt.FindStringSubmatch(rawErr); len(match) != 0 {
		if desc, ok := describeBridgeFailureCode(match[1], true); ok {
			return desc.code, desc.summary, desc.nextAction
		}
	}
	errText := strings.ToLower(rawErr)
	isTimeout := containsFailureText(errText, "timed out", "timeout", "deadline", "超时")
	nativeCode, nativeSummary, nativeAction, isNativeValidation := describeNativeValidationFailure(errText)
	bareBridge, isBareBridge := matchBareBridgeFailure(errText)
	switch {
	case errText == "unsupported_capability":
		return "unsupported_capability", "当前记忆引擎不支持此提炼操作", ""
	case strings.Contains(errText, "official_extract_failed"):
		return "official_extract_failed", "记忆提炼失败，原因未记录", "请点击「一键重试」，或展开技术详情查看回执。"
	case strings.Contains(errText, "model_context_window_exceeded"):
		return "model_context_window_exceeded", "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"
	case strings.Contains(errText, "schema_validation_failed"):
		return "schema_validation_failed", "模型返回的内容未通过提炼格式校验", "请检查提炼模型设置后重试。"
	case isInboxDeliveryTimeout(errText):
		return "engine_timeout", "采集投递超时，尚未收到引擎保存回执", "请稍后点击「一键重试」。"
	case isBareBridge:
		return bareBridge.code, bareBridge.summary, bareBridge.nextAction
	case strings.Contains(errText, "extract_timeout") || (strings.Contains(errText, "extract") && isTimeout):
		code, summary, nextAction = "extract_timeout", "记忆提炼超时（耗时超过上限）", "引擎可能仍在处理大数据集，请稍后刷新或点击「一键重试」。"
	case isTimeout:
		code, summary, nextAction = "engine_timeout", "提炼服务连接超时", "请确认提炼服务可以连接，然后一键重试。"
	case isNativeValidation:
		return nativeCode, nativeSummary, nativeAction
	default:
		failure := matchInboxFailure(errText)
		code, summary, nextAction = failure.code, failure.summary, failure.nextAction
	}
	if plainFailureMessage(rawErr) {
		summary = rawErr
	}
	return code, summary, nextAction
}

type inboxFailureDescription struct {
	code, summary, nextAction string
}

var inboxFailurePatterns = []struct {
	terms []string
	inboxFailureDescription
}{
	{[]string{"fd_limit_exceeded", "too many open files", "os error 24", "emfile"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（文件句柄不足）", "请重启本地服务以刷新文件句柄上限，然后点击「一键重试」。"}},
	{[]string{"graph_wal_corrupted", "corrupted wal", "wal file is corrupted"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（图谱存储日志损坏）", "请重启本地服务以自动修复损坏的图谱日志，然后点击「一键重试」。"}},
	{[]string{"graph_db_size_limit", "maximum database size", "max_db_size"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（图谱缓存空间达到上限）", "请重启本地服务以重置图谱缓存并应用更高上限，然后点击「一键重试」。"}},
	{[]string{"disk_full", "no space left on device", "enospc"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（磁盘空间不足）", "请清理本机可用磁盘空间后再点击「一键重试」。"}},
	{[]string{"database_locked", "database is locked"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（本地存储被占用）", "请稍后点击「一键重试」，或展开技术详情排查。"}},
	{[]string{"vector_store_error", "graph_store_error", "storage_io_error", "lanceerror", "lance error"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（本地存储异常）", "引擎服务仍在运行，请展开技术详情或服务日志排查存储状态后再重试。"}},
	{[]string{"out_of_memory"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错（内存不足）", "请释放本机内存后点击「一键重试」。"}},
	{[]string{"engine_internal_error", "http 500", "internal server error"},
		inboxFailureDescription{"engine_internal_error", "记忆提炼内部出错", "引擎服务仍在运行，请展开技术详情或服务日志排查后点击「一键重试」。"}},
	{[]string{"pi_stream_disconnected", "codex_stream_disconnected"},
		inboxFailureDescription{"engine_unavailable", "提炼模型连接中途断开", "网络恢复后将自动重试，也可点击「一键重试」。"}},
	{[]string{"pi_transport_closed_or_limit", "pi_transport_closed", "codex_transport_closed_or_limit", "codex_transport_closed", "antigravity_transport_closed_or_limit", "antigravity_transport_closed"},
		inboxFailureDescription{"engine_unavailable", "宿主提炼进程意外退出或连接中断", "网络或本机环境恢复后将自动重试，也可点击「一键重试」。"}},
	{[]string{"pi_upstream_error", "codex_upstream_error"},
		inboxFailureDescription{"engine_unavailable", "上游模型服务暂时异常", "服务恢复后将自动重试，也可点击「一键重试」。"}},
	{[]string{"pi_connection_failed", "codex_connection_failed"},
		inboxFailureDescription{"engine_unavailable", "无法连接到模型服务", "请检查网络或代理设置，恢复后将自动重试或点击「一键重试」。"}},
	{[]string{"connection refused", "engine_unavailable", "unavailable", "http 502", "503"},
		inboxFailureDescription{"engine_unavailable", "提炼服务暂时无法连接", "请检查网络或服务状态，恢复后再重试。"}},
	{[]string{"pi_authentication_required"},
		inboxFailureDescription{"pi_authentication_required", "宿主尚未登录或模型凭据无效，提炼无法继续", "请检查 Pi 登录状态或模型凭据，更新后再点击「一键重试」。"}},
	{[]string{"codex_authentication_failed"},
		inboxFailureDescription{"authorization_failed", "本机 CLI 登录状态或模型凭据无效", "请检查所选 CLI 的登录状态或模型凭据，更新后再点击「一键重试」。"}},
	{[]string{"unauthorized", "forbidden", "authentication", "401", "403"},
		inboxFailureDescription{"authorization_failed", "提炼服务拒绝了请求", "请检查模型凭据和访问权限，更新后再重试。"}},
	{[]string{"pi_quota_exceeded"},
		inboxFailureDescription{"pi_quota_exceeded", "模型额度或预算不足", "请检查模型账户余额或额度后重试。"}},
	{[]string{"codex_quota_exceeded"},
		inboxFailureDescription{"cli_quota_exceeded", "模型额度或预算不足", "请检查模型账户余额或额度后重试。"}},
	{[]string{"codex_rate_limited", "rate limit", "rate_limit", "429", "quota_exceeded"},
		inboxFailureDescription{"rate_limited", "模型服务请求过于频繁", "请稍后重试。"}},
	{[]string{"pi_context_exceeded"},
		inboxFailureDescription{"pi_context_exceeded", "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"}},
	{[]string{"codex_context_exceeded"},
		inboxFailureDescription{"codex_context_exceeded", "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"}},
	{[]string{"pi_output_limit"},
		inboxFailureDescription{"pi_output_limit", "模型输出达到长度上限被截断", "请点击「一键重试」，或在模型设置中调整输出上限。"}},
	{[]string{"codex_output_limit"},
		inboxFailureDescription{"cli_output_limit", "模型输出达到长度上限被截断", "请点击「一键重试」，或在模型设置中调整输出上限。"}},
	{[]string{"codex_request_invalid"},
		inboxFailureDescription{"request_invalid", "提炼请求被模型服务拒绝", "请检查模型配置后点击「一键重试」。"}},
	{[]string{"pi_terminal_incomplete"},
		inboxFailureDescription{"pi_terminal_incomplete", "模型响应未完整结束", "请点击「一键重试」，或检查模型服务稳定性。"}},
	{[]string{"pi_tool_or_retry_rejected"},
		inboxFailureDescription{"pi_tool_or_retry_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"}},
	{[]string{"pi_tool_rejected"},
		inboxFailureDescription{"pi_tool_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"}},
	{[]string{"pi_auto_compaction_unexpected"},
		inboxFailureDescription{"pi_auto_compaction_unexpected", "Pi 在提炼时意外触发上下文压缩", "请检查 Pi 配置后点击「一键重试」。"}},
	{[]string{"pi_event_unrecognized"},
		inboxFailureDescription{"pi_event_unrecognized", "提炼时收到无法识别的宿主协议事件", "请检查 Pi 版本与配置后点击「一键重试」。"}},
	{[]string{"pi_model_failed"},
		inboxFailureDescription{"pi_model_failed", "模型提炼请求失败", "请点击「一键重试」，或检查模型状态与配置。"}},
	{[]string{"codex_model_failed"},
		inboxFailureDescription{"cli_model_failed", "本机 CLI 模型提炼请求失败", "请点击「一键重试」，或在「设置 › 记忆提炼」核对所选 CLI 的登录状态与可用模型。"}},
}

func containsFailureText(text string, terms ...string) bool {
	return slices.ContainsFunc(terms, func(term string) bool { return strings.Contains(text, term) })
}

func matchInboxFailure(errText string) inboxFailureDescription {
	for _, pattern := range inboxFailurePatterns {
		if containsFailureText(errText, pattern.terms...) {
			return pattern.inboxFailureDescription
		}
	}
	switch {
	case strings.Contains(errText, "digest") && strings.Contains(errText, "mismatch"):
		return inboxFailureDescription{"digest_mismatch", "提炼服务的配置与当前模型设置不一致", "请在模型设置中检查当前配置，应用后再重试。"}
	case strings.Contains(errText, "capture_paused"):
		return inboxFailureDescription{"capture_paused", "项目自动采集已暂停", "开启自动采集后，新会话将继续采集。"}
	case strings.Contains(errText, "capture_filtered"):
		return inboxFailureDescription{"capture_filtered", "记录因采集规则未采集", "请查看规则命中原因，无需手动重试。"}
	default:
		return inboxFailureDescription{"processing_failed", "采集记录暂未处理完成", "请点击「一键重试」，或展开技术详情排查。"}
	}
}

func bridgeExtractionSummary(code string) string {
	switch code {
	case "antigravity_authentication_required", "codex_authentication_required", "pi_authentication_required":
		return "宿主尚未登录或模型凭据无效，提炼无法继续"
	case "codex_unexpected_tool_execution", "codex_tool_or_rpc_rejected", "pi_tool_rejected", "pi_tool_or_retry_rejected", "antigravity_tool_rejected":
		return "提炼时宿主请求执行工具或发起交互"
	case "antigravity_tools_not_isolated":
		return "当前提炼配置无法隔离宿主工具"
	case "codex_model_or_permissions_changed":
		return "宿主实际使用的模型或权限与提炼配置不一致"
	case "codex_process_cleanup_unknown":
		return "无法确认宿主提炼进程是否已退出"
	case "codex_event_unrecognized", "pi_event_unrecognized":
		return "提炼时收到无法识别的宿主协议事件"
	case "pi_auto_compaction_unexpected":
		return "Pi 在提炼时意外触发上下文压缩"
	case "codex_timeout", "pi_timeout", "antigravity_timeout":
		return "等待模型提炼响应超时"
	case "codex_sleep_interrupted", "pi_sleep_interrupted", "antigravity_sleep_interrupted":
		return "提炼过程中设备休眠，连接已中断"
	default:
		return "宿主返回的内容未通过提炼格式校验"
	}
}

func isInboxDeliveryTimeout(rawErr string) bool {
	errText := strings.ToLower(rawErr)
	return strings.Contains(errText, "ingest inbox") && strings.Contains(errText, "engine_timeout")
}

func plainFailureMessage(raw string) bool {
	hasChinese := false
	for _, r := range raw {
		if unicode.Is(unicode.Han, r) {
			hasChinese = true
		} else if !strings.ContainsRune(" ，。；、！？（）", r) {
			return false
		}
	}
	return hasChinese
}
