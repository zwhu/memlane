package gateway

import (
	"context"
	"net/http"
	"regexp"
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
	host := req.Host
	if host == "" {
		host = agent.Kind
	}
	result := hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Host: host, Kind: string(req.Kind), Content: content})
	if !result.Blocked {
		return false
	}
	input := domain.CaptureFilterEvent{
		ProjectID: project.ID, AgentID: agent.ID, HostKind: result.HostKind, SessionID: safeFilterSessionID(req.SessionID),
		ToolName: result.ToolName, Rule: result.Rule, Category: result.Category, Source: result.Source,
		Reason: result.Reason, NextAction: result.NextAction}
	var event domain.CaptureFilterEvent
	var err error
	if s.cfg.Unified != nil {
		event, err = s.cfg.Unified.RecordCaptureFilterEvent(ctx, input)
	} else {
		event, err = s.cfg.Store.RecordCaptureFilterEvent(ctx, input)
	}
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

func (s *Server) listFilteredCaptures(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	if store := s.cfg.Unified; store != nil {
		if _, err := store.GetProject(ctx, id); err != nil {
			writeDomainError(w, err)
			return
		}
		items, err := store.ListCaptureFilterEvents(ctx, id, parseLimit(r.URL.Query().Get("limit"), 20, 200))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		count, err := store.CountCaptureFilterEvents(ctx, id)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items, "filtered_count": count})
		return
	}
	if _, err := s.cfg.Store.GetProject(ctx, id); err != nil {
		writeDomainError(w, err)
		return
	}
	items, err := s.cfg.Store.ListCaptureFilterEvents(ctx, id, parseLimit(r.URL.Query().Get("limit"), 20, 200))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	count, err := s.cfg.Store.CountCaptureFilterEvents(ctx, id)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "filtered_count": count})
}

var bridgeFailureReceipt = regexp.MustCompile(`(?m)(?:^|: )HTTP 502: ([a-z0-9_]+): bridge_request_id=[a-f0-9]{32}$`)
var missingCodexModel = regexp.MustCompile(`(?m)(?:^|: )codex_model_unavailable(?:: bridge_request_id=[a-f0-9]{32})?$`)
var nativeSourceValidationCode = regexp.MustCompile(`\b(?:lesson_source_invalid|source_phrase_wrong_entry)\b`)
var nativeSchemaValidationCode = regexp.MustCompile(`\b(?:graph_endpoint_invalid|graph_edge_invalid|graph_entity_invalid|lesson_invalid|lesson_state_key_required|lesson_type_invalid|completion_schema_invalid|completion_response_invalid|conflict_review_incomplete|codex_schema_failed|pi_schema_failed|antigravity_schema_failed|antigravity_structured_output_missing)\b`)

func describeNativeValidationFailure(errText string) (code, summary, nextAction string, ok bool) {
	const retry = "请点击「一键重试」，或展开技术详情查看具体出错位置。"
	if code := nativeSourceValidationCode.FindString(errText); code != "" {
		return code, "模型输出的来源引用未通过校验", retry, true
	}
	if code := nativeSchemaValidationCode.FindString(errText); code != "" {
		return code, "模型返回的提炼内容未通过格式校验", retry, true
	}
	return "", "", "", false
}

func describeInboxFailure(rawErr string) (code, summary, nextAction string) {
	if missingCodexModel.MatchString(rawErr) {
		return "codex_model_unavailable", "Codex 找不到当前提炼模型", "请在「记忆提炼」设置中更换模型，启用后回到这里点「一键重试」。"
	}
	if match := bridgeFailureReceipt.FindStringSubmatch(rawErr); len(match) != 0 && engine.IsBridgeExtractionFailure(match[1]) {
		code = match[1]
		switch code {
		case "traex_tools_not_isolated":
			return code, "当前 TRAE 版本的工具隔离尚未验证", "已验证 TRAE CLI 0.217.0。可改用已验证版本或选择其他已验证的提炼方式后重试。"
		case "codex_context_exceeded":
			return code, "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"
		}
		return code, bridgeExtractionSummary(code), "请检查提炼配置后重试，技术详情包含桥接请求 ID。"
	}
	errText := strings.ToLower(rawErr)
	isTimeout := strings.Contains(errText, "timed out") ||
		strings.Contains(errText, "timeout") ||
		strings.Contains(errText, "deadline") ||
		strings.Contains(errText, "超时")
	nativeCode, nativeSummary, nativeAction, isNativeValidation := describeNativeValidationFailure(errText)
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
	case strings.Contains(errText, "extract_timeout") || (strings.Contains(errText, "extract") && isTimeout):
		code, summary, nextAction = "extract_timeout", "记忆提炼超时（耗时超过上限）", "引擎可能仍在处理大数据集，请稍后刷新或点击「一键重试」。"
	case isTimeout:
		code, summary, nextAction = "engine_timeout", "提炼服务连接超时", "请确认提炼服务可以连接，然后一键重试。"
	case isNativeValidation:
		return nativeCode, nativeSummary, nativeAction
	case strings.Contains(errText, "fd_limit_exceeded"), strings.Contains(errText, "too many open files"),
		strings.Contains(errText, "os error 24"), strings.Contains(errText, "emfile"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（文件句柄不足）", "请重启本地服务以刷新文件句柄上限，然后点击「一键重试」。"
	case strings.Contains(errText, "graph_wal_corrupted"), strings.Contains(errText, "corrupted wal"),
		strings.Contains(errText, "wal file is corrupted"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（图谱存储日志损坏）", "请重启本地服务以自动修复损坏的图谱日志，然后点击「一键重试」。"
	case strings.Contains(errText, "graph_db_size_limit"), strings.Contains(errText, "maximum database size"),
		strings.Contains(errText, "max_db_size"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（图谱缓存空间达到上限）", "请重启本地服务以重置图谱缓存并应用更高上限，然后点击「一键重试」。"
	case strings.Contains(errText, "disk_full"), strings.Contains(errText, "no space left on device"), strings.Contains(errText, "enospc"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（磁盘空间不足）", "请清理本机可用磁盘空间后再点击「一键重试」。"
	case strings.Contains(errText, "database_locked"), strings.Contains(errText, "database is locked"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（本地存储被占用）", "请稍后点击「一键重试」，或展开技术详情排查。"
	case strings.Contains(errText, "vector_store_error"), strings.Contains(errText, "graph_store_error"),
		strings.Contains(errText, "storage_io_error"), strings.Contains(errText, "lanceerror"), strings.Contains(errText, "lance error"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（本地存储异常）", "引擎服务仍在运行，请展开技术详情或服务日志排查存储状态后再重试。"
	case strings.Contains(errText, "out_of_memory"), strings.Contains(errText, "out of memory"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错（内存不足）", "请释放本机内存后点击「一键重试」。"
	case strings.Contains(errText, "engine_internal_error"),
		strings.Contains(errText, "http 500"), strings.Contains(errText, "internal server error"):
		code, summary, nextAction = "engine_internal_error", "记忆提炼内部出错", "引擎服务仍在运行，请展开技术详情或服务日志排查后点击「一键重试」。"
	case strings.Contains(errText, "connection refused"), strings.Contains(errText, "engine_unavailable"),
		strings.Contains(errText, "unavailable"), strings.Contains(errText, "http 502"), strings.Contains(errText, "503"):
		code, summary, nextAction = "engine_unavailable", "提炼服务暂时无法连接", "请检查服务状态，恢复后再重试。"
	case strings.Contains(errText, "unauthorized"), strings.Contains(errText, "forbidden"), strings.Contains(errText, "authentication"), strings.Contains(errText, "401"), strings.Contains(errText, "403"):
		code, summary, nextAction = "authorization_failed", "提炼服务拒绝了请求", "请检查模型凭据和访问权限，更新后再重试。"
	case strings.Contains(errText, "rate limit"), strings.Contains(errText, "rate_limit"), strings.Contains(errText, "429"):
		code, summary, nextAction = "rate_limited", "模型服务请求过于频繁", "请稍后重试。"
	case strings.Contains(errText, "digest") && strings.Contains(errText, "mismatch"):
		code, summary, nextAction = "digest_mismatch", "提炼服务的配置与当前模型设置不一致", "请在模型设置中检查当前配置，应用后再重试。"
	case strings.Contains(errText, "capture_paused"):
		return "capture_paused", "项目自动采集已暂停", "开启自动采集后，新会话将继续采集。"
	case strings.Contains(errText, "capture_filtered"):
		return "capture_filtered", "记录因采集规则未采集", "请查看规则命中原因，无需手动重试。"
	default:
		code, summary, nextAction = "processing_failed", "采集记录暂未处理完成", "请点击「一键重试」，或展开技术详情排查。"
	}
	if plainFailureMessage(rawErr) {
		summary = rawErr
	}
	return code, summary, nextAction
}

func bridgeExtractionSummary(code string) string {
	switch code {
	case "antigravity_authentication_required", "codex_authentication_required":
		return "宿主尚未登录，提炼无法继续"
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
		return "等待宿主提炼响应超时"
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
