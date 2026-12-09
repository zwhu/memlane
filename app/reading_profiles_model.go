package app

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

type userProfileDocument struct {
	Dataset string `json:"dataset_id"`
	ID      string `json:"data_id"`
}

type userProfile struct {
	ID        string `json:"instance_id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Error     string `json:"error_code"`
	Operation string `json:"operation_id"`
	Progress  struct {
		Elapsed float64 `json:"elapsed_seconds"`
		Idle    float64 `json:"idle_seconds"`
		Process string  `json:"process_state"`
	} `json:"progress"`
	ContentVersion string               `json:"content_hash"`
	FailureReason  string               `json:"failure_reason"`
	FailureDetail  string               `json:"failure_detail"`
	ErrorDetail    string               `json:"error_detail"`
	ExitCode       *int                 `json:"exit_code"`
	Method         string               `json:"method"`
	CanGenerate    bool                 `json:"can_generate"`
	SaveUnknown    bool                 `json:"save_unconfirmed"`
	Updated        float64              `json:"updated_at"`
	Document       *userProfileDocument `json:"document"`
}

type userProfilesDirectory struct {
	Profiles []userProfile `json:"profiles"`
	Prompt   string        `json:"prompt"`
}

var profileFailureReasons = map[string]string{
	"arguments_rejected": "Agent 不接受调用参数", "authentication_required": "Agent 登录失效",
	"quota_unavailable": "Agent 额度不足", "connection_failed": "无法连接 Agent 服务",
	"permission_denied": "Agent 权限受限，未返回正文", "empty_response": "Agent 未返回画像正文",
	"agent_exited": "Agent 异常退出",
}

func (p userProfile) IsSaved() bool {
	return p.Status == "saved" || p.Status == "ready"
}

func (p userProfile) IsRunning() bool {
	return p.Status == "waiting" || p.Status == "activity" || p.Status == "exited" || p.Status == "generating"
}

func (p userProfile) Working() bool {
	return p.Status == "queued" || p.IsRunning() || p.Status == "saving"
}

func (p userProfile) IsCancelled() bool {
	return p.Status == "cancelled"
}

func (p userProfile) ElapsedSec() int {
	if p.Progress.Elapsed <= 0 {
		return 0
	}
	return int(math.Round(p.Progress.Elapsed))
}

func (p userProfile) IdleSec() int {
	if p.Progress.Idle <= 0 {
		return 0
	}
	return int(math.Round(p.Progress.Idle))
}

func (p userProfile) StatusTone() string {
	switch {
	case p.Working():
		return "accent"
	case p.IsSaved():
		return "ok"
	case p.Status == "failed":
		return "danger"
	case p.Status == "unknown":
		return "warn"
	default:
		return ""
	}
}

func (p userProfile) Label() string {
	switch {
	case p.Status == "queued":
		return "等待导出"
	case p.IsRunning():
		return "正在导出"
	case p.Status == "saving":
		return "正在保存"
	case p.IsSaved():
		if p.Method == "manual" {
			return "手动导入"
		}
		return "自动生成"
	case p.Status == "unknown":
		return "结果待核对"
	case p.Status == "failed":
		return "导入未完成"
	case p.IsCancelled():
		if p.Document != nil {
			if p.Method == "manual" {
				return "手动导入"
			}
			return "自动生成"
		}
		return "已取消导入"
	default:
		if p.Document != nil {
			if p.Method == "manual" {
				return "手动导入"
			}
			return "自动生成"
		}
		if p.CanGenerate {
			return "尚未导入"
		}
		return "手动导入"
	}
}

func (p userProfile) FailureLabel() string {
	if p.Status == "unknown" {
		if p.Error != "" && p.Error != "profile_generation_interrupted" {
			return "导入结果未确认：" + p.Error
		}
		return "上次导入中途中断，请点击核对结果以同步状态"
	}
	if p.Status != "failed" {
		return ""
	}
	msg := strings.TrimSpace(p.ErrorDetail)
	if msg == "" {
		msg = strings.TrimSpace(p.FailureDetail)
	}
	if msg == "" {
		msg = profileFailureReasons[p.FailureReason]
	}
	if msg == "" && p.Error == "profile_generation_timeout" {
		msg = "Agent 导出超时，未生成完整文档，可重试或改用手动导入"
	}
	if msg == "" && p.Error == "profile_save_unconfirmed" {
		msg = "画像保存未确认，请重试或检查本地服务状态"
	}
	if msg == "" {
		msg = p.Error
	}
	if msg == "" {
		msg = "未返回错误详情"
	}
	if p.ExitCode != nil {
		msg += fmt.Sprintf("（退出码 %d）", *p.ExitCode)
	}
	return "导入失败：" + msg
}

func parseProfileFenceOpen(line string) (byte, int, string, bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, "", false
	}
	ch, n := trimmed[0], 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	lang := strings.ToLower(strings.TrimSpace(trimmed[n:]))
	if ch == '`' && strings.ContainsRune(lang, '`') {
		return 0, 0, "", false
	}
	return ch, n, lang, true
}

func isProfileFenceClose(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}

func findProfileEnvelopeClose(lines []string, openIdx int, outerCh byte, outerLen int) int {
	var innerCh byte
	innerLen := 0
	for i := openIdx + 1; i < len(lines); i++ {
		if innerLen > 0 {
			if isProfileFenceClose(lines[i], innerCh, innerLen) {
				innerCh, innerLen = 0, 0
			}
			continue
		}
		if isProfileFenceClose(lines[i], outerCh, outerLen) {
			return i
		}
		if ch, n, lang, ok := parseProfileFenceOpen(lines[i]); ok && (ch != outerCh || lang != "") {
			innerCh, innerLen = ch, n
		}
	}
	return -1
}

// profileReadingMarkdown unwraps an export envelope, never saved content or inner code.
func profileReadingMarkdown(body string) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) < 3 {
		return body
	}
	openIdx := -1
	var outerCh byte
	var outerLen int
	var lang string
	if ch, n, l, ok := parseProfileFenceOpen(lines[0]); ok {
		if l == "" || l == "text" || l == "plaintext" || l == "markdown" || l == "md" {
			openIdx, outerCh, outerLen, lang = 0, ch, n, l
		}
	} else {
		// Allow a short assistant intro (<=3 non-empty lines, no headings/fences) before a ```markdown/md envelope.
		nonEmpty, prefixBytes := 0, 0
		for i := 0; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if ch, n, l, ok := parseProfileFenceOpen(lines[i]); ok {
				if (l == "markdown" || l == "md") && nonEmpty <= 3 && prefixBytes <= 400 {
					openIdx, outerCh, outerLen, lang = i, ch, n, l
				}
				break
			}
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "## ") {
				break
			}
			nonEmpty++
			prefixBytes += len(trimmed)
			if nonEmpty > 3 || prefixBytes > 400 {
				break
			}
		}
	}
	if openIdx < 0 {
		return body
	}
	end := findProfileEnvelopeClose(lines, openIdx, outerCh, outerLen)
	if end < 0 {
		return body
	}
	inner := strings.TrimSpace(strings.Join(lines[openIdx+1:end], "\n"))
	if inner == "" {
		return body
	}
	isExplicitMarkdown := lang == "markdown" || lang == "md"
	if !isExplicitMarkdown && !strings.HasPrefix(inner, "# ") && !strings.HasPrefix(inner, "## ") {
		return body
	}
	parts := make([]string, 0, 3)
	if openIdx > 0 {
		if prefix := strings.TrimSpace(strings.Join(lines[:openIdx], "\n")); prefix != "" {
			parts = append(parts, prefix)
		}
	}
	parts = append(parts, inner)
	if tail := strings.TrimSpace(strings.Join(lines[end+1:], "\n")); tail != "" {
		parts = append(parts, tail)
	}
	return strings.Join(parts, "\n\n")
}

type userProfilesState struct {
	Directory                                     userProfilesDirectory
	Selected, Body, BodyKey, BodyVersion, Message string
	Loading, Loaded, Reading, Busy, Open          bool
	Gateway, DeleteOpen, PromptExpanded           bool
	Next, ReadAt, CopyUntil                       time.Time
	ReadGeneration, DocumentEnter                 uint64
	RefreshCancel, ReadCancel                     context.CancelFunc
	Scroll                                        ui.ScrollState
	ReaderList                                    ui.ListState
	Markdown                                      ProfileMarkdown
	Drafts                                        map[string]string
	Draft, DraftSource, DocumentKey, Copied       string
	LastIndicatorY                                float32
}

func (s *userProfilesState) SelectedProfile() (userProfile, bool) {
	for _, p := range s.Directory.Profiles {
		if p.ID == s.Selected {
			return p, true
		}
	}
	return userProfile{}, false
}

func (s *userProfilesState) ClearBody() {
	s.Body, s.BodyKey, s.BodyVersion, s.ReadAt, s.Reading = "", "", "", time.Time{}, false
	s.Markdown.Clear()
	s.ReadGeneration++
}

func (s *userProfilesState) Select(id string) bool {
	if s.Selected == id {
		return false
	}
	s.Selected, s.DeleteOpen, s.Message = id, false, ""
	s.ClearBody()
	s.Scroll, s.ReaderList = ui.ScrollState{}, ui.ListState{}
	return true
}

func (s *userProfilesState) Invalidate(dataset string) {
	_, bodyKey, _ := strings.Cut(s.BodyKey, "/")
	bodyDataset, _, hasBodyKey := strings.Cut(bodyKey, "/")
	matched := dataset == "" || (hasBodyKey && api.SameDataset(bodyDataset, dataset))
	for i := 0; !matched && i < len(s.Directory.Profiles); i++ {
		p := s.Directory.Profiles[i]
		matched = p.Document != nil && api.SameDataset(p.Document.Dataset, dataset)
	}
	if !matched {
		return
	}
	for _, fn := range []*context.CancelFunc{&s.RefreshCancel, &s.ReadCancel} {
		if *fn != nil {
			(*fn)()
			*fn = nil
		}
	}
	s.Loading, s.DeleteOpen, s.Open, s.Loaded = false, false, false, false
	s.Draft, s.DraftSource, s.Drafts, s.Message, s.Next = "", "", nil, "", time.Time{}
	s.ClearBody()
	if dataset == "" {
		s.Directory, s.Selected = userProfilesDirectory{}, ""
		return
	}
	s.Directory.Prompt = ""
	for i := range s.Directory.Profiles {
		if p := &s.Directory.Profiles[i]; p.Document != nil && p.Document.Dataset == dataset {
			if s.Selected == p.ID {
				s.Selected = ""
			}
			p.Document, p.ContentVersion, p.Updated, p.Status = nil, "", 0, ""
			p.FailureReason, p.ErrorDetail, p.Error, p.Operation, p.SaveUnknown = "", "", "", "", false
		}
	}
}
