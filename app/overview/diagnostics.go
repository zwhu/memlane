package overview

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
	expEngineTimeout = FailureExplanation{"提炼服务响应超时", "服务未在等待时间内完成请求。", "请确认本地服务和模型端点可以连接，然后重试。"}
	expOpTimeout     = FailureExplanation{"操作超时", "本次操作未能在超时限制内完成。", "常见于网络波动、电脑休眠或模型响应较慢。"}
	expConnectFail   = FailureExplanation{"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"}
	expAuthDenied    = FailureExplanation{"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"}

	failureExplanations = map[string]FailureExplanation{
		"engine_unavailable":        {"提炼服务暂时无法连接", "采集记录暂未完成处理，提炼服务无法连接。", "请在服务监控中检查运行状态，服务恢复后重试。"},
		"engine_internal_error":     {"记忆提炼内部出错", "提炼服务仍在运行，但执行本次任务时内部发生错误。", "可展开下方「技术信息」或服务日志排查原因，必要时重启服务后重试。"},
		"engine_timeout":            expEngineTimeout,
		"context_deadline_exceeded": expEngineTimeout,
		"capture_paused":            {"自动采集已暂停", "当前项目没有接收自动采集的新会话。", "如需恢复，请在项目设置中打开自动采集。"},
		"capture_filtered":          {"因采集规则未采集", "记录命中采集规则，原文保留在本机。", "请在项目采集状态中查看规则和原因，无需重试。"},
		"ConnectTimeout":            {"连接超时", "在尝试连接模型接口或外部服务时未能建立连接，等待超时后中断。", "常见于网络断开、电脑休眠、代理中断或目标服务暂不可达。"},
		"ReadTimeout":               {"等待响应超时", "已连接到服务，但等待返回结果超时。", "常见于模型响应较慢、处理内容较多或服务繁忙。"},
		"TimeoutError":              expOpTimeout,
		"APITimeoutError":           expOpTimeout,
		"TimeoutException":          expOpTimeout,
		"ConnectError":              expConnectFail,
		"APIConnectionError":        expConnectFail,
		"ConnectionError":           expConnectFail,
		"ConnectionRefusedError":    expConnectFail,
		"ConnectionResetError":      expConnectFail,
		"BadGatewayError":           {"Agent 模型代理异常", "上游模型代理返回网关错误（HTTP 502），未能完成本次生成。", "常见于代理/网络瞬时波动或 Codex 上游连接中断，可稍后重试。"},
		"BrokenPipeError":           {"连接管道已断开", "与本地服务或子进程的通信管道中途断开。", "常见于进程被中断、重启或输出流提前关闭。"},
		"PermissionDeniedError":     expAuthDenied,
		"UnauthorizedError":         expAuthDenied,
		"AuthenticationError":       expAuthDenied,
		"RateLimitError":            {"请求频率受限", "触发了模型接口的请求频率或额度限制。", "请稍后重试，或在「设置 › 记忆提炼」核对当前模型额度。"},
		"":                          {"官方未提供详细原因", "官方记录仅标注任务失败，未返回具体错误类型。", "可展开下方「技术信息」核对时间与运行 ID，或复制诊断信息排查。"},
	}

	failureStageLabels = map[string]string{
		"memify_pipeline": "提炼记忆流水线", "cognify_pipeline": "提炼记忆流水线",
		"memify": "提炼记忆任务", "improve": "提炼记忆任务", "cognify": "提炼记忆任务",
		"add_pipeline": "采集材料流水线", "add": "采集材料任务", "remember": "采集材料任务",
		"code_graph_pipeline": "更新代码图谱流水线", "recall": "召回记忆", "search": "搜索记忆",
		"forget": "清理内容", "delete": "清理内容", "prune": "清理内容",
	}

	diagnosticIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,160}$`)
	diagnosticClass      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,127}$`)
)

const failureBoundaryNote = "此信息来自已有官方记录和本机日志位置，不代表已修复或已重试。未包含凭据、请求内容或会话正文。请结合任务时间和调用位置分析原因，先核对当前进程与任务所有权，再决定修复或重试。"

func DescribeFailureClass(class string) FailureExplanation {
	class = safeErrorClass(class)
	if exp, ok := failureExplanations[class]; ok {
		return exp
	}
	return FailureExplanation{class, fmt.Sprintf("执行过程中返回了 %s 错误。", class), "可展开下方「技术信息」核对阶段与日志位置，或复制诊断信息排查。"}
}

func FailureReason(class string) string { return DescribeFailureClass(class).Label }

func EventFailureReason(event Event) string {
	for _, r := range orderedFailures(event.Failures) {
		if r.ErrorClass != "" {
			return FailureReason(r.ErrorClass)
		}
	}
	return "官方未提供详细原因"
}

func FailureStageName(row ActivityRow) (display, raw string) {
	raw = diagnosticID(firstNonEmpty(row.Operation, row.Pipeline))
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

func activityRowTime(r ActivityRow) (time.Time, bool) {
	for _, raw := range []string{r.Ended, r.Created, r.Started} {
		if t, ok := OfficialTime(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func FormatLocalWindow(started, ended, created string, fallback time.Time, loc *time.Location) (string, string) {
	if loc == nil {
		loc = time.Local
	}
	if s, okS := OfficialTime(started); okS {
		if e, okE := OfficialTime(ended); okE && !e.Before(s) {
			sl, el := s.In(loc), e.In(loc)
			endFmt := "2006/01/02 15:04:05"
			if sl.Format("2006-01-02") == el.Format("2006-01-02") {
				endFmt = "15:04:05"
			}
			return sl.Format("2006/01/02 15:04:05") + " – " + el.Format(endFmt), FormatDurationZH(e.Sub(s))
		}
	}
	for _, raw := range []string{ended, created, started} {
		if t, ok := OfficialTime(raw); ok {
			return t.In(loc).Format("2006/01/02 15:04:05"), ""
		}
	}
	if !fallback.IsZero() {
		return fallback.In(loc).Format("2006/01/02 15:04:05"), ""
	}
	return "时间未知", ""
}

func orderedFailures(failures []ActivityRow) []ActivityRow {
	out := append([]ActivityRow(nil), failures...)
	if len(out) <= 1 {
		return out
	}
	sort.SliceStable(out, func(i, j int) bool {
		if aHas, bHas := out[i].ErrorClass != "", out[j].ErrorClass != ""; aHas != bHas {
			return aHas
		}
		at, aOK := activityRowTime(out[i])
		bt, bOK := activityRowTime(out[j])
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

func BuildFailureDetail(event Event, c DiagnosticSource, loc *time.Location) FailureDetail {
	if loc == nil {
		loc = time.Local
	}
	dialogTitle := "任务失败详情"
	if event.Title != "" {
		dialogTitle = event.Title + " · 失败详情"
	}
	detail := FailureDetail{
		EventKey: diagnosticID(event.Key), Datasets: EventDatasets(event), DialogTitle: dialogTitle,
		OperationTitle: event.Title, Project: event.Project, ServiceCommit: diagnosticID(c.ServiceCommit), BoundaryNote: failureBoundaryNote,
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
	rowByRun, childHasError := map[string]ActivityRow{}, map[string]bool{}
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
		reasonLabel := FailureReason(r.ErrorClass)
		isWrapper := r.ErrorClass == "" && r.Run != "" && childHasError[r.Run]
		detail.TechRecords = append(detail.TechRecords, FailureTechRecord{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass, ReasonLabel: reasonLabel,
			IsParentWrapper: isWrapper, ID: diagnosticID(r.ID), Run: diagnosticID(r.Run), Parent: diagnosticID(r.Parent),
			Dataset: diagnosticID(r.Dataset), Origin: diagnosticID(r.Origin),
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
		detail.Items = append(detail.Items, FailureDetailItem{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass,
			ReasonLabel: reasonLabel, LocalTime: localTime, Duration: dur,
		})
	}
	if len(detail.Items) > 0 {
		p := detail.Items[0]
		exp := DescribeFailureClass(p.ErrorClass)
		detail.ReasonLabel, detail.ErrorClass, detail.Summary, detail.Hint = exp.Label, p.ErrorClass, exp.Summary, exp.Hint
		detail.StageLabel, detail.StageRaw, detail.LocalTime, detail.Duration, detail.FailureCount = p.StageLabel, p.StageRaw, p.LocalTime, p.Duration, len(detail.Items)
	} else {
		exp := DescribeFailureClass("")
		detail.ReasonLabel, detail.Summary, detail.Hint = exp.Label, exp.Summary, exp.Hint
		detail.LocalTime, detail.Duration = FormatLocalWindow("", "", "", event.At, loc)
	}
	return detail
}

func FailureReport(event Event, c DiagnosticSource) string {
	return reportForDetail(event, BuildFailureDetail(event, c, time.Local))
}

func reportForDetail(event Event, detail FailureDetail) string {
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
		reason = fmt.Sprintf("%s（%s）", detail.ReasonLabel, detail.ErrorClass)
	}
	if detail.Duration != "" {
		when += fmt.Sprintf("（耗时 %s）", detail.Duration)
	}
	out.WriteString("# Memlane 失败诊断\n\n")
	writePairs([][2]string{
		{"操作", detail.OperationTitle}, {"状态", event.State}, {"项目", detail.Project},
		{"主要原因", reason}, {"发生时间", when}, {"时间（UTC）", detail.EventUTC},
		{"事件 ID", detail.EventKey}, {"官方服务", detail.ServiceEndpoint}, {"记忆引擎版本", detail.ServiceCommit},
	})
	out.WriteString("\n## 官方失败记录\n")
	if len(detail.TechRecords) == 0 {
		out.WriteString("官方未返回失败详情。\n")
	}
	for _, rec := range detail.TechRecords {
		stage, note := rec.StageLabel, rec.ReasonLabel
		if rec.StageRaw != "" && rec.StageRaw != rec.StageLabel {
			stage = fmt.Sprintf("%s（%s）", rec.StageLabel, rec.StageRaw)
		}
		if rec.IsParentWrapper {
			note = "外层任务（由子阶段错误触发，未附额外错误类型）"
		}
		fmt.Fprintf(&out, "\n操作：%s\n", stage)
		writePairs([][2]string{
			{"错误类型", rec.ErrorClass}, {"说明", note}, {"记录 ID", rec.ID}, {"运行 ID", rec.Run},
			{"父操作 ID", rec.Parent}, {"数据组", rec.Dataset}, {"来源", rec.Origin},
			{"记录时间（官方 UTC）", rec.CreatedUTC}, {"开始（UTC）", rec.StartedUTC}, {"结束（UTC）", rec.EndedUTC},
		})
	}
	if detail.LogDir != "" {
		fmt.Fprintf(&out, "\n本机官方日志目录：%s\n", detail.LogDir)
	}
	fmt.Fprintf(&out, "\n## 排查边界\n\n%s\n", detail.BoundaryNote)
	return out.String()
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func safeErrorClass(class string) string {
	if diagnosticClass.MatchString(class) {
		return class
	}
	return ""
}

func diagnosticID(value string) string {
	if diagnosticIdentifier.MatchString(value) {
		return value
	}
	return ""
}

func diagnosticTime(value string) string {
	if _, ok := OfficialTime(value); ok {
		return value
	}
	return ""
}
