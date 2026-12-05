package overview

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type FailureExplanation struct{ Label, Summary, Hint string }
type DiagnosticSource struct{ ServiceURL, ServiceCommit, OfficialData string }

var failureExplanations = map[string]FailureExplanation{
	"engine_unavailable":        {"提炼服务暂时无法连接", "采集记录暂未完成处理，提炼服务无法连接。", "请在服务监控中检查运行状态，服务恢复后重试。"},
	"engine_internal_error":     {"记忆提炼内部出错", "提炼服务仍在运行，但执行本次任务时内部发生错误。", "可展开下方「技术信息」或服务日志排查原因，必要时重启服务后重试。"},
	"engine_timeout":            {"提炼服务响应超时", "服务未在等待时间内完成请求。", "请确认本地服务和模型端点可以连接，然后重试。"},
	"context_deadline_exceeded": {"提炼服务响应超时", "服务未在等待时间内完成请求。", "请确认本地服务和模型端点可以连接，然后重试。"},
	"capture_paused":            {"自动采集已暂停", "当前项目没有接收自动采集的新会话。", "如需恢复，请在项目设置中打开自动采集。"},
	"capture_filtered":          {"因采集规则未采集", "记录命中采集规则，原文保留在本机。", "请在项目采集状态中查看规则和原因，无需重试。"},
	"ConnectTimeout":            {"连接超时", "在尝试连接模型接口或外部服务时未能建立连接，等待超时后中断。", "常见于网络断开、电脑休眠、代理中断或目标服务暂不可达。"},
	"ReadTimeout":               {"等待响应超时", "已连接到服务，但等待返回结果超时。", "常见于模型响应较慢、处理内容较多或服务繁忙。"},
	"TimeoutError":              {"操作超时", "本次操作未能在超时限制内完成。", "常见于网络波动、电脑休眠或模型响应较慢。"},
	"APITimeoutError":           {"操作超时", "本次操作未能在超时限制内完成。", "常见于网络波动、电脑休眠或模型响应较慢。"},
	"TimeoutException":          {"操作超时", "本次操作未能在超时限制内完成。", "常见于网络波动、电脑休眠或模型响应较慢。"},
	"ConnectError":              {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
	"APIConnectionError":        {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
	"ConnectionError":           {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
	"ConnectionRefusedError":    {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
	"ConnectionResetError":      {"网络连接失败", "无法与模型接口或本地服务建立或维持连接。", "请检查网络连接、代理设置以及本地服务运行状态。"},
	"BadGatewayError":           {"Agent 模型代理异常", "上游模型代理返回网关错误（HTTP 502），未能完成本次生成。", "常见于代理/网络瞬时波动或 Codex 上游连接中断，可稍后重试。"},
	"BrokenPipeError":           {"连接管道已断开", "与本地服务或子进程的通信管道中途断开。", "常见于进程被中断、重启或输出流提前关闭。"},
	"PermissionDeniedError":     {"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"},
	"UnauthorizedError":         {"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"},
	"AuthenticationError":       {"访问被拒绝", "服务拒绝了本次请求的凭据或访问权限。", "请检查模型 API Key、访问权限或本地服务凭据。"},
	"RateLimitError":            {"请求频率受限", "触发了模型接口的请求频率或额度限制。", "请稍后重试，或在「设置 › 记忆提炼」核对当前模型额度。"},
	"":                          {"官方未提供详细原因", "官方记录仅标注任务失败，未返回具体错误类型。", "可展开下方「技术信息」核对时间与运行 ID，或复制诊断信息排查。"},
}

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
	raw = row.Operation
	if raw == "" {
		raw = row.Pipeline
	}
	raw = diagnosticID(raw)
	switch raw {
	case "memify_pipeline", "cognify_pipeline":
		return "提炼记忆流水线", raw
	case "memify", "improve", "cognify":
		return "提炼记忆任务", raw
	case "add_pipeline":
		return "采集材料流水线", raw
	case "add", "remember":
		return "采集材料任务", raw
	case "code_graph_pipeline":
		return "更新代码图谱流水线", raw
	case "recall":
		return "召回记忆", raw
	case "search":
		return "搜索记忆", raw
	case "forget", "delete", "prune":
		return "清理内容", raw
	case "":
		return "未知阶段", ""
	default:
		if mapped := ActivityName(raw); mapped != "记忆活动" {
			return mapped, raw
		}
		return raw, raw
	}
}

func FormatDurationZH(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "小于 1 秒"
	}
	total := int(d.Round(time.Second) / time.Second)
	if total < 60 {
		return fmt.Sprintf("%d 秒", total)
	}
	if total < 3600 {
		if m, s := total/60, total%60; s == 0 {
			return fmt.Sprintf("%d 分钟", m)
		} else {
			return fmt.Sprintf("%d 分 %d 秒", m, s)
		}
	}
	h, m := total/3600, (total%3600)/60
	if m == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分", h, m)
}

func activityRowTime(r ActivityRow) (time.Time, bool) {
	for _, raw := range []string{r.Ended, r.Created, r.Started} {
		if t, ok := OfficialTime(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func FormatLocalWindow(started, ended, created string, fallback time.Time, loc *time.Location) (localTime, duration string) {
	if loc == nil {
		loc = time.Local
	}
	s, okS := OfficialTime(started)
	e, okE := OfficialTime(ended)
	if okS && okE && !e.Before(s) {
		sl, el := s.In(loc), e.In(loc)
		if sl.Format("2006-01-02") == el.Format("2006-01-02") {
			localTime = fmt.Sprintf("%s – %s", sl.Format("2006/01/02 15:04:05"), el.Format("15:04:05"))
		} else {
			localTime = fmt.Sprintf("%s – %s", sl.Format("2006/01/02 15:04:05"), el.Format("2006/01/02 15:04:05"))
		}
		return localTime, FormatDurationZH(e.Sub(s))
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
		aHas, bHas := out[i].ErrorClass != "", out[j].ErrorClass != ""
		if aHas != bHas {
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

const failureBoundaryNote = "此信息来自已有官方记录和本机日志位置，不代表已修复或已重试。未包含凭据、请求内容或会话正文。请结合任务时间和调用位置分析原因，先核对当前进程与任务所有权，再决定修复或重试。"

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
	if c.ServiceURL != "" {
		if endpoint, err := url.Parse(c.ServiceURL); err == nil && endpoint.Scheme != "" && endpoint.Host != "" {
			detail.ServiceEndpoint = fmt.Sprintf("%s://%s", endpoint.Scheme, endpoint.Host)
		}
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
	ordered := orderedFailures(event.Failures)
	detail.TechRecords = make([]FailureTechRecord, 0, len(ordered))
	detail.Items = make([]FailureDetailItem, 0, len(ordered))
	for _, r := range ordered {
		r.ErrorClass = safeErrorClass(r.ErrorClass)
		stageLabel, stageRaw := FailureStageName(r)
		reasonLabel := FailureReason(r.ErrorClass)
		isWrapper := r.ErrorClass == "" && r.Run != "" && childHasError[r.Run]
		candidate := FailureLogCandidate(c.OfficialData, r)
		if candidate != "" {
			detail.HasLogCandidate = true
		}
		detail.TechRecords = append(detail.TechRecords, FailureTechRecord{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass, ReasonLabel: reasonLabel,
			IsParentWrapper: isWrapper, ID: diagnosticID(r.ID), Run: diagnosticID(r.Run), Parent: diagnosticID(r.Parent),
			Dataset: diagnosticID(r.Dataset), Origin: diagnosticID(r.Origin), CreatedUTC: diagnosticTime(r.Created),
			StartedUTC: diagnosticTime(r.Started), EndedUTC: diagnosticTime(r.Ended), LogCandidate: candidate,
		})
		if isWrapper {
			continue
		}
		started, ended := r.Started, r.Ended
		if (started == "" || ended == "") && r.Parent != "" {
			if parentRow, ok := rowByRun[r.Parent]; ok {
				if started == "" {
					started = parentRow.Started
				}
				if ended == "" {
					ended = parentRow.Ended
				}
			}
		}
		localTime, dur := FormatLocalWindow(started, ended, r.Created, event.At, loc)
		detail.Items = append(detail.Items, FailureDetailItem{
			StageLabel: stageLabel, StageRaw: stageRaw, ErrorClass: r.ErrorClass,
			ReasonLabel: reasonLabel, LocalTime: localTime, Duration: dur,
		})
	}
	if len(detail.Items) > 0 {
		primary := detail.Items[0]
		exp := DescribeFailureClass(primary.ErrorClass)
		detail.ReasonLabel, detail.ErrorClass, detail.Summary, detail.Hint = exp.Label, primary.ErrorClass, exp.Summary, exp.Hint
		detail.StageLabel, detail.StageRaw, detail.LocalTime, detail.Duration, detail.FailureCount = primary.StageLabel, primary.StageRaw, primary.LocalTime, primary.Duration, len(detail.Items)
	} else {
		exp := DescribeFailureClass("")
		detail.ReasonLabel, detail.Summary, detail.Hint = exp.Label, exp.Summary, exp.Hint
		detail.LocalTime, detail.Duration = FormatLocalWindow("", "", "", event.At, loc)
	}
	return detail
}

var (
	diagnosticIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,160}$`)
	diagnosticClass      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,127}$`)
	stackFrame           = regexp.MustCompile(`^File "([^"<>?@[:cntrl:]]{1,350}\.py)", line ([0-9]{1,8}), in ([a-zA-Z0-9_.<>]{1,100})$`)
	logTimestamp         = regexp.MustCompile(`^(\d{4}-\d\d-\d\dT\S+)\s`)
)

func FailureLogCandidate(root string, failure ActivityRow) string {
	if root == "" || !diagnosticClass.MatchString(failure.ErrorClass) {
		return ""
	}
	target, ok := OfficialTime(failure.Created)
	if !ok {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(root, "logs", "*.log"))
	sort.Slice(files, func(i, j int) bool {
		a, e := os.Stat(files[i])
		b, f := os.Stat(files[j])
		return e == nil && (f != nil || a.ModTime().After(b.ModTime()))
	})
	if len(files) > 3 {
		files = files[:3]
	}
	best, distance := "", 6*time.Second
	for _, name := range files {
		file, err := os.Open(name)
		if err != nil {
			continue
		}
		stat, err := file.Stat()
		if err != nil {
			file.Close()
			continue
		}
		if _, err = file.Seek(max(int64(0), stat.Size()-512*1024), io.SeekStart); err != nil {
			file.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(file, 512*1024))
		file.Close()
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for i := 0; i < len(lines); i++ {
			match := logTimestamp.FindStringSubmatch(lines[i])
			if len(match) < 2 {
				continue
			}
			at, valid := OfficialTime(match[1])
			if !valid {
				continue
			}
			delta := target.Sub(at)
			if delta < 0 {
				delta = -delta
			}
			if delta >= distance {
				continue
			}
			end := i + 1
			for end < len(lines) && logTimestamp.FindStringSubmatch(lines[end]) == nil {
				end++
			}
			block := lines[i:end]
			if !strings.Contains(strings.Join(block, "\n"), failure.ErrorClass) {
				continue
			}
			var frames []string
			for _, line := range block {
				if frame := stackFrame.FindStringSubmatch(strings.TrimSpace(line)); frame != nil {
					frames = append(frames, fmt.Sprintf(`File "%s", line %s, in %s`, frame[1], frame[2], frame[3]))
				}
			}
			if len(frames) == 0 {
				continue
			}
			if len(frames) > 24 {
				frames = frames[len(frames)-24:]
			}
			best, distance = fmt.Sprintf("日志：%s\n时间：%s\n%s", name, match[1], strings.Join(frames, "\n")), delta
		}
	}
	return best
}

func FailureReport(event Event, c DiagnosticSource) string {
	return reportForDetail(event, BuildFailureDetail(event, c, time.Local))
}

func reportForDetail(event Event, detail FailureDetail) string {
	var out strings.Builder
	writeKV := func(label, val string) {
		if val != "" {
			fmt.Fprintf(&out, "%s：%s\n", label, val)
		}
	}
	out.WriteString("# Memlane 失败诊断\n\n")
	writeKV("操作", detail.OperationTitle)
	writeKV("状态", event.State)
	writeKV("项目", detail.Project)
	if detail.ErrorClass != "" {
		fmt.Fprintf(&out, "主要原因：%s（%s）\n", detail.ReasonLabel, detail.ErrorClass)
	} else {
		fmt.Fprintf(&out, "主要原因：%s\n", detail.ReasonLabel)
	}
	localTime := detail.LocalTime
	if localTime == "" {
		localTime = "时间未知"
	}
	if detail.Duration != "" {
		fmt.Fprintf(&out, "发生时间：%s（耗时 %s）\n", localTime, detail.Duration)
	} else {
		fmt.Fprintf(&out, "发生时间：%s\n", localTime)
	}
	writeKV("时间（UTC）", detail.EventUTC)
	writeKV("事件 ID", detail.EventKey)
	writeKV("官方服务", detail.ServiceEndpoint)
	writeKV("记忆引擎版本", detail.ServiceCommit)
	out.WriteString("\n## 官方失败记录\n")
	if len(detail.TechRecords) == 0 {
		out.WriteString("官方未返回失败详情。\n")
	}
	for _, rec := range detail.TechRecords {
		stageText := rec.StageLabel
		if rec.StageRaw != "" && rec.StageRaw != rec.StageLabel {
			stageText = fmt.Sprintf("%s（%s）", rec.StageLabel, rec.StageRaw)
		}
		fmt.Fprintf(&out, "\n操作：%s\n", stageText)
		writeKV("错误类型", rec.ErrorClass)
		if rec.IsParentWrapper {
			out.WriteString("说明：外层任务（由子阶段错误触发，未附额外错误类型）\n")
		} else {
			fmt.Fprintf(&out, "说明：%s\n", rec.ReasonLabel)
		}
		writeKV("记录 ID", rec.ID)
		writeKV("运行 ID", rec.Run)
		writeKV("父操作 ID", rec.Parent)
		writeKV("数据组", rec.Dataset)
		writeKV("来源", rec.Origin)
		writeKV("记录时间（官方 UTC）", rec.CreatedUTC)
		writeKV("开始（UTC）", rec.StartedUTC)
		writeKV("结束（UTC）", rec.EndedUTC)
		if rec.LogCandidate != "" {
			out.WriteString("\n日志候选：按错误类型及相邻时间匹配，尚未按任务 ID 精确确认；以下仅保留调用位置。\n\n```text\n" + rec.LogCandidate + "\n```\n")
		}
	}
	if detail.LogDir != "" {
		fmt.Fprintf(&out, "\n本机官方日志目录：%s\n", detail.LogDir)
	}
	fmt.Fprintf(&out, "\n## 排查边界\n\n%s\n", detail.BoundaryNote)
	return out.String()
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
