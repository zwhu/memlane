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
type DiagnosticSource struct{ ServiceURL, ServiceCommit, OfficialData string }

var (
	failureClassAliases = map[string]string{
		"context_deadline_exceeded": "engine_timeout",
		"APITimeoutError":           "TimeoutError", "TimeoutException": "TimeoutError",
		"APIConnectionError": "ConnectError", "ConnectionError": "ConnectError", "ConnectionRefusedError": "ConnectError", "ConnectionResetError": "ConnectError",
		"UnauthorizedError": "PermissionDeniedError", "AuthenticationError": "PermissionDeniedError",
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
		"BadGatewayError":       {"Agent 模型代理异常", "上游模型代理返回网关错误（HTTP 502），未能完成本次生成。", "常见于代理/网络瞬时波动或 Codex 上游连接中断，可稍后重试。"},
		"BrokenPipeError":       {"连接管道已断开", "与本地服务或子进程的通信管道中途断开。", "常见于进程被中断、重启或输出流提前关闭。"},
		"PermissionDeniedError":           {"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"},
		"RateLimitError":                  {"请求频率受限", "触发了模型接口的请求频率或额度限制。", "请稍后重试，或在「设置 › 记忆提炼」核对当前模型额度。"},
		"codex_model_failed":              {"CLI 模型请求失败", "后台通过本机 CLI 调用模型时返回错误，未能完成本次提炼。", "可稍后重试，或在「设置 › 记忆提炼」核对所选 CLI 的登录状态与可用模型。"},
		"codex_upstream_error":            {"CLI 上游模型服务异常", "本机 CLI 所连接的模型服务暂时返回上游错误，未能完成本次请求。", "通常为上游模型服务短暂波动，可稍后重试或切换其他提炼模型。"},
		"codex_rate_limited":              {"CLI 模型请求频率受限", "本机 CLI 当前账号触发了模型服务的频率或额度限制。", "请稍后重试，或在「设置 › 记忆提炼」核对账号额度或切换其他模型。"},
		"codex_context_exceeded":          {"会话内容超出模型上下文限制", "本次待提炼的对话内容长度超出了所选 CLI 模型的上下文窗口上限。", "可改选上下文窗口更大的模型，或拆分单次会话长度后重试。"},
		"codex_auth_unavailable":          {"CLI 登录凭据不可用", "未读取到所选本机 CLI 的有效登录凭据，或登录态已过期。", "请在终端重新登录对应 CLI 后重试，或在「设置 › 记忆提炼」切换其他提炼方式。"},
		"codex_process_unavailable":       {"本机 CLI 进程无法启动", "未能正常启动所选本机 CLI 的后台模型桥接进程。", "请确认对应 CLI 已正确安装并可执行，或展开下方「技术信息」排查。"},
		"codex_schema_failed":             {"模型输出格式不符合要求", "所选 CLI 模型返回的内容未能通过结构化记忆格式校验。", "建议在「设置 › 记忆提炼」中切换更稳定的模型后重试。"},
		"codex_unexpected_tool_execution": {"CLI 执行了预期外的工具调用", "后台提炼期间 CLI 触发了预期外的工具调用，为保证安全已中止本次任务。", "请稍后重试，或在「设置 › 记忆提炼」更换提炼模型。"},
		"":                                {"未返回详细原因", "任务失败，未返回具体错误类型。", "可展开下方「技术信息」核对时间与运行 ID，或复制诊断信息排查。"},
	}
	failureStageLabels = map[string]string{
		"memify_pipeline": "提炼记忆流水线", "cognify_pipeline": "提炼记忆流水线", "memify": "提炼记忆任务", "improve": "提炼记忆任务", "cognify": "提炼记忆任务",
		"add_pipeline": "记录保存流程", "add": "记录保存任务", "remember": "记录保存任务",
		"recall": "召回记忆", "search": "搜索记忆", "forget": "清理内容", "delete": "清理内容", "prune": "清理内容",
	}
	diagnosticIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,160}$`)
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

func BuildFailureDetail(event overviewEvent, c DiagnosticSource, loc *time.Location) failureDetailModel {
	if loc == nil {
		loc = time.Local
	}
	dialogTitle := "任务失败详情"
	if event.Title != "" {
		dialogTitle = event.Title + " · 失败详情"
	}
	detail := failureDetailModel{EventKey: diagnosticID(event.Key), Datasets: EventDatasets(event), DialogTitle: dialogTitle, OperationTitle: event.Title, Project: event.Project, ServiceCommit: diagnosticID(c.ServiceCommit)}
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
		detail.TechRecords = append(detail.TechRecords, overviewFailureTechRecord{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass, ReasonLabel: reasonLabel, IsParentWrapper: isWrapper,
			ID: diagnosticID(r.ID), Run: diagnosticID(r.Run), Parent: diagnosticID(r.Parent), Dataset: diagnosticID(r.Dataset), Origin: diagnosticID(r.Origin),
			CreatedUTC: diagnosticTime(r.Created), StartedUTC: diagnosticTime(r.Started), EndedUTC: diagnosticTime(r.Ended),
		})
		if isWrapper {
			continue
		}
		started, ended := r.Started, r.Ended
		if p, ok := rowByRun[r.Parent]; ok && r.Parent != "" {
			started, ended = firstNonEmpty(started, p.Started), firstNonEmpty(ended, p.Ended)
		}
		localTime, dur := FormatLocalWindow(started, ended, r.Created, event.At, loc)
		detail.Items = append(detail.Items, overviewFailureDetailItem{stageLabel, stageRaw, r.ErrorClass, reasonLabel, localTime, dur})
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
	out.WriteString("# Memlane 失败诊断\n\n")
	writePairs([][2]string{{"操作", detail.OperationTitle}, {"状态", event.State}, {"项目", detail.Project}, {"主要原因", reason}, {"发生时间", when}, {"时间（UTC）", detail.EventUTC}, {"事件 ID", detail.EventKey}, {"服务地址", detail.ServiceEndpoint}, {"记忆引擎版本", detail.ServiceCommit}})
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
		fmt.Fprintf(&out, "\n操作：%s\n", stage)
		writePairs([][2]string{{"错误类型", rec.ErrorClass}, {"说明", note}, {"记录 ID", rec.ID}, {"运行 ID", rec.Run}, {"父操作 ID", rec.Parent}, {"数据组", rec.Dataset}, {"来源", rec.Origin}, {"记录时间（UTC）", rec.CreatedUTC}, {"开始（UTC）", rec.StartedUTC}, {"结束（UTC）", rec.EndedUTC}})
	}
	if detail.LogDir != "" {
		fmt.Fprintf(&out, "\n本机日志目录：%s\n", detail.LogDir)
	}
	return out.String()
}
