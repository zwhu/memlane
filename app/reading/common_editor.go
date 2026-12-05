package reading

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
)

type CommonDraft struct {
	Title, Body, Applicability, Source, Category string
}

func (d CommonDraft) FormatDocument() (string, error) {
	if d.Category != "preference" && d.Category != "experience" {
		return "", fmt.Errorf("请选择个人偏好或通用经验")
	}
	if strings.TrimSpace(d.Title) == "" || strings.ContainsAny(d.Title, "\r\n") || len([]rune(d.Title)) > 120 || strings.TrimSpace(d.Body) == "" {
		return "", fmt.Errorf("请填写单行标题和正文")
	}
	body := "# " + strings.TrimSpace(d.Title) + "\n\n" + strings.TrimSpace(d.Body)
	if strings.TrimSpace(d.Applicability) != "" {
		body += "\n\n## 适用条件\n\n" + strings.TrimSpace(d.Applicability)
	}
	if strings.TrimSpace(d.Source) != "" {
		body += "\n\n## 来源\n\n" + strings.TrimSpace(d.Source)
	}
	if len(body) > 256*1024 {
		return "", fmt.Errorf("通用记忆超过单条大小限制")
	}
	return body + "\n", nil
}

func CommonCategory(metadata map[string]any) string {
	kind, _ := metadata["memlane_kind"].(string)
	category, _ := metadata["category"].(string)
	if kind == "common_knowledge" && (category == "preference" || category == "experience") {
		return category
	}
	return ""
}

func ParseDocument(title, body, category, source string) CommonDraft {
	draft := CommonDraft{Category: category, Source: source}
	body = strings.TrimSpace(body)
	if first, rest, ok := strings.Cut(body, "\n"); ok && strings.HasPrefix(first, "# ") {
		draft.Title = strings.TrimPrefix(first, "# ")
		body = strings.TrimSpace(rest)
	} else {
		draft.Title = title
	}
	if suffix := "\n\n## 来源\n\n" + draft.Source; draft.Source != "" && strings.HasSuffix(body, suffix) {
		body = strings.TrimSuffix(body, suffix)
	}
	if at := strings.LastIndex(body, "\n\n## 适用条件\n\n"); at >= 0 {
		draft.Applicability = body[at+len("\n\n## 适用条件\n\n"):]
		body = body[:at]
	}
	draft.Body = body
	return draft
}

func CommonCategoryLabel(category string) string {
	if category == "preference" {
		return "个人偏好"
	}
	if category == "experience" {
		return "通用经验"
	}
	return "通用记忆"
}
func HasDraft(draft CommonDraft, open, existing bool) bool {
	return open || existing || strings.TrimSpace(draft.Title+draft.Body+draft.Applicability+draft.Source) != ""
}
func FormatDocument(draft CommonDraft) (string, error) { return draft.FormatDocument() }
func BaselineSHA256(body string) [32]byte              { return sha256.Sum256([]byte(body)) }

type CommonWriteReceipt struct {
	Gateway          bool     `json:"-"`
	Status           string   `json:"status"`
	DatasetID        string   `json:"dataset_id"`
	DataID           string   `json:"data_id"`
	PipelineRunID    string   `json:"pipeline_run_id"`
	ContentHash      string   `json:"content_hash"`
	HTTPStatus       int      `json:"-"`
	OutcomeUnknown   bool     `json:"-"`
	ExpectedSHA256   [32]byte `json:"-"`
	HasExpectedSHA   bool     `json:"-"`
	ExpectedCategory string   `json:"-"`
}

type CommonEditorState struct {
	Generation   uint64
	DeleteTarget shell.ProjectRef
	Draft        CommonDraft
	Existing     *api.Document
	Open, Busy   bool
	Message      string
	Receipt      CommonWriteReceipt
	Target       shell.ProjectRef
	Category     string
	Delete       *api.Document
	Baseline     [32]byte
}

func (e CommonEditorState) HasDraft() bool {
	return HasDraft(e.Draft, e.Open, e.Existing != nil)
}

func (e CommonEditorState) CanDiscard() bool { return !e.Busy }

func (e *CommonEditorState) StartSave() bool {
	if !e.CanDiscard() {
		return false
	}
	if _, err := e.Draft.FormatDocument(); err != nil {
		e.Message = err.Error()
		return false
	}
	e.Busy = true
	e.Message = "正在保存…"
	return true
}
