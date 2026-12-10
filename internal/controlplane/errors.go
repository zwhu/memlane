package controlplane

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

type ControlError struct {
	Status      int    `json:"status"`
	Code        string `json:"code,omitempty"`
	Phase       string `json:"phase,omitempty"`
	SafeMessage string `json:"safe_message"`
}

func (e *ControlError) Error() string { return e.SafeMessage }

func (e *ControlError) IsConflict() bool { return e.Status == http.StatusConflict }

func (e *ControlError) IsPreMutationRejected() bool {
	return e.IsConflict() && e.Phase == "pre_mutation"
}

func (e *ControlError) IsAuthDenied() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

func (e *ControlError) IsCode(status int, code string) bool {
	return e.Status == status && e.Code == code
}

type ReceiptError struct{ Message string }

func (e *ReceiptError) Error() string { return e.Message }

var errorIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,79}$`)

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
		if errorIdentifier.MatchString(c) && (token == "" || !strings.Contains(c, token)) {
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
	"connection_config_unreadable":                   "宿主配置文件无法读取，或存在非 Memlane 托管的同名配置/旧版扩展，请打开「配置目录」核对",
	"connection_operation_ambiguous_requires_review": "该次历史连接操作存在写入风险，需人工核对后处理",
	"host_executable_changed":                        "Agent 应用版本已更新，请点击「核对连接」确认",
	"project_binding_conflict":                       "该项目目录已关联到其他项目，请检查目录后重试",
	"project_workspace_conflict":                     "该项目目录已关联到其他项目，请检查目录后重试",
	"project_already_exists":                         "同名项目已存在，请更换名称后重试",
	"dataset_already_linked":                         "该记忆库已关联到其他项目，请刷新后核对",
}

func FormatControlConflictMessage(code, phase string) string {
	if !errorIdentifier.MatchString(code) {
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

func LookupControlUserError(code string) (string, bool) {
	msg, ok := controlUserErrors[code]
	return msg, ok
}

func decodeControlError(status int, body io.Reader, token string) *ControlError {
	data, err := io.ReadAll(io.LimitReader(body, 4<<10))
	if err != nil {
		return newControlError(status, "", "")
	}
	code, phase := ParseControlError(data, token)
	return newControlError(status, code, phase)
}

func newControlError(status int, code, phase string) *ControlError {
	e := &ControlError{Status: status, Code: code, Phase: phase}
	switch code {
	case "control_credential_unavailable":
		e.SafeMessage = "项目管理连接凭据不可用"
	case "project_unconfirmed":
		e.SafeMessage = "项目尚未确认，无法读取内容"
	case "document_path_denied":
		e.SafeMessage = "内容路径受限，无法读取"
	case "catalog_index_rebuilding":
		e.SafeMessage = "索引正在构建中，请稍候刷新"
	case "reading_contract_mismatch":
		e.SafeMessage = "当前版本与本地后台的读取协议不一致，请重启后台服务"
	case "invalid_cursor":
		e.SafeMessage = "列表分页游标已失效，请刷新列表"
	case "revision_conflict", "reviewed_preview_required":
		e.SafeMessage = "接入配置已变化或需要重新确认，请刷新后核对"
	default:
		switch {
		case e.IsPreMutationRejected():
			e.SafeMessage = "操作在写入前被拒绝，请刷新后核对"
		case e.IsConflict():
			e.SafeMessage = "设置已变化或存在冲突，请刷新核对原操作"
		case e.IsAuthDenied():
			e.SafeMessage = "项目管理服务拒绝访问，请核对连接凭据和权限"
		case status == http.StatusBadRequest:
			e.SafeMessage = "项目管理服务拒绝了无效请求"
		case status == http.StatusNotFound:
			e.SafeMessage = "项目管理服务未找到所请求的资源"
		case status == http.StatusServiceUnavailable:
			e.SafeMessage = "项目管理服务暂时不可用，请核对原操作"
		default:
			e.SafeMessage = fmt.Sprintf("项目管理请求未确认（HTTP %d），请核对原操作", status)
		}
	}
	return e
}
