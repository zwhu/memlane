package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

const ReadingContract = "catalog-cursor-v1"

type OfficialHTTPError struct {
	Status int
	Body   string
}

func (e *OfficialHTTPError) Error() string { return fmt.Sprintf("official HTTP %d", e.Status) }

type ReceiptError struct{ Message string }

func (e *ReceiptError) Error() string { return e.Message }

var controlErrorIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,79}$`)

func ParseControlError(body []byte, token string) (code, phase string) {
	var payload struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
		Phase string          `json:"phase"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return "", ""
	}
	candidates := []string{payload.Code}
	if len(payload.Error) > 0 {
		var errStr string
		if json.Unmarshal(payload.Error, &errStr) == nil {
			candidates = append(candidates, errStr)
		} else {
			var nested struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(payload.Error, &nested) == nil {
				candidates = append(candidates, nested.Code)
			}
		}
	}
	for _, c := range candidates {
		if controlErrorIdentifier.MatchString(c) && (token == "" || !strings.Contains(c, token)) {
			code = c
			break
		}
	}
	if payload.Phase == "pre_mutation" || payload.Phase == "post_mutation" {
		phase = payload.Phase
	}
	return code, phase
}

var controlConflictMessages = map[string]string{
	"revision_conflict":                              "设置已被其他窗口或命令行更新，请刷新后再试",
	"reviewed_preview_required":                      "接入预览已过期，请重新预览确认后再继续",
	"host_configuration_changed":                     "宿主配置文件已变化，请刷新后核对",
	"codex_configuration_changed":                    "Codex 配置已变动，请刷新后核对",
	"trae_ide_hook_changed_requires_review":          "TRAE CN Hooks 配置与记录不一致，请使用「一键修复 TRAE Hooks」或核对连接",
	"trae_ide_unsupported_hook_events":               "TRAE CN Hooks 包含旧版不兼容事件，请点击「一键修复 TRAE Hooks」",
	"connection_operation_ambiguous_requires_review": "该次历史连接操作存在写入风险，需人工核对后处理",
	"host_executable_changed":                        "Agent 应用版本已更新，请点击「核对连接」确认",
	"project_binding_conflict":                       "该项目目录已关联到其他项目，请检查目录后重试",
	"project_workspace_conflict":                     "该项目目录已关联到其他项目，请检查目录后重试",
	"project_already_exists":                         "同名项目已存在，请更换名称后重试",
	"dataset_already_linked":                         "该记忆库已关联到其他项目，请刷新后核对",
}

func FormatControlConflictMessage(code, phase string) string {
	if !controlErrorIdentifier.MatchString(code) {
		return "设置已变化或存在冲突，请刷新核对原操作"
	}
	msg, ok := controlConflictMessages[code]
	if code == "host_configuration_changed" && phase == "post_mutation" {
		msg = "写入后检测到宿主配置文件变化，需人工核对"
	} else if !ok {
		switch phase {
		case "pre_mutation":
			msg = "操作在写入前已拦截，请刷新核对原操作"
		case "post_mutation":
			msg = "写入后状态待核对，请人工核对原操作"
		default:
			msg = "操作存在冲突，请刷新核对原操作"
		}
	}
	return msg + "（" + code + "）"
}

var controlUserErrors = map[string]string{
	"project_unconfirmed":       "项目尚未确认，无法读取内容",
	"document_path_denied":      "内容路径受限，无法读取",
	"catalog_index_rebuilding":  "索引正在构建中，请稍候刷新",
	"reading_contract_mismatch": "桌面端与本地后台的读取协议不一致，请用当前版本重启后台服务",
	"invalid_cursor":            "列表分页游标已失效，请刷新列表",
}

func ControlUserError(err error) string {
	if err == nil {
		return ""
	}
	var ce *APIError
	if errors.As(err, &ce) {
		if ce.Status == http.StatusConflict {
			return FormatControlConflictMessage(ce.Code, ce.Phase)
		}
		if msg, ok := controlUserErrors[ce.Code]; ok {
			return msg
		}
	}
	return err.Error()
}

func HTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var apiErr *APIError
	var official *OfficialHTTPError
	switch {
	case errors.As(err, &apiErr):
		return apiErr.Status, true
	case errors.As(err, &official):
		return official.Status, true
	}
	for _, code := range []int{400, 401, 403, 404, 409, 500, 503} {
		if strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", code)) {
			return code, true
		}
	}
	return 0, false
}

func IsAuthDenied(err error) bool {
	var e *APIError
	return errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

func IsErrorCode(err error, status int, code string) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == status && (code == "" || e.Code == code)
}

func ReadingAuthDenied(err error) bool {
	if err == nil {
		return false
	}
	if IsAuthDenied(err) {
		return true
	}
	if status, ok := HTTPStatusCode(err); ok && (status == 401 || status == 403) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "identity changed") || strings.Contains(s, "dataset changed") || strings.Contains(s, "credential unavailable")
}

func ReadingUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if status, ok := HTTPStatusCode(err); ok && slices.Contains([]int{401, 403, 404, 413}, status) {
		return true
	}
	return ReadingAuthDenied(err) || IsErrorCode(err, 503, "reading_contract_mismatch")
}
