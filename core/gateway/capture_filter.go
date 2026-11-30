package gateway

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"github.com/zwhu/memlane/core/domain"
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
	event, err := s.cfg.Store.RecordCaptureFilterEvent(ctx, domain.CaptureFilterEvent{
		ProjectID: project.ID, AgentID: agent.ID, HostKind: result.HostKind, SessionID: safeFilterSessionID(req.SessionID),
		ToolName: result.ToolName, Rule: result.Rule, Category: result.Category, Source: result.Source,
		Reason: result.Reason, NextAction: result.NextAction,
	})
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

func describeInboxFailure(rawErr string) (code, summary, nextAction string) {
	errText := strings.ToLower(rawErr)
	isTimeout := strings.Contains(errText, "timed out") ||
		strings.Contains(errText, "timeout") ||
		strings.Contains(errText, "deadline") ||
		strings.Contains(errText, "超时")
	switch {
	case isInboxDeliveryTimeout(errText):
		return "engine_timeout", "采集投递超时，尚未收到引擎保存回执", "请稍后点击「一键重试」。"
	case strings.Contains(errText, "extract_timeout") || (strings.Contains(errText, "extract") && isTimeout):
		code, summary, nextAction = "extract_timeout", "记忆提炼超时（耗时超过上限）", "引擎可能仍在处理大数据集，请稍后刷新或点击「一键重试」。"
	case isTimeout:
		code, summary, nextAction = "engine_timeout", "提炼服务连接超时", "请确认提炼服务可以连接，然后一键重试。"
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
	case strings.Contains(errText, "engine_internal_error"), strings.Contains(errText, "official_extract_failed"),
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
