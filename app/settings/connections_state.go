package settings

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	agentReceiptCheckError          = "接入状态暂时无法核对，保留上次结果。"
	hookCommandCopyFeedbackDuration = 3 * time.Second
)

var (
	reviewConnectionStatuses = []string{"requires_review", "activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed"}
	activeConnectionStatuses = append([]string{"configured_pending_new_session", "prepared"}, reviewConnectionStatuses...)
	captureStatusLabels = map[string]string{
		"needs_hook_trust": "待信任 Hooks", "needs_permission": "需要允许自动采集", "deferred": "自动采集未开启",
		"waiting_session": "等待新会话验证", "waiting_message": "等待消息采集", "healthy": "连接正常",
		"check_failed": "采集状态读取失败", "project_disabled": "项目未开启自动采集",
		"project_write_denied": "Agent 无项目写入权限", "project_pending": "项目设置待确认",
	}
	connectionStatusLabels = map[string]string{
		"registered": "已登记", "verification_environment": "需要更换配置目录", "environment_ambiguous": "请选择配置目录",
		"environment_missing": "配置目录不可用", "environment_unavailable": "配置目录不可用",
		"environment_receipt_unconfirmed": "配置目录待核对", "staging_not_complete": "上次准备未完成", "prepared": "等待确认",
	}
	hookErrorReasonLabels = map[string]string{
		"apply_patch_key_rule":  "补丁路径命中 `*.key` 规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）",
		"capture_rule_filtered": "记录因采集规则保留在本机，可在项目的采集状态中查看原因",
		"dataset_write_denied":  "当前 Agent 没有该项目的读写权限", "capture_paused": "当前 Agent 在该项目中的自动采集已暂停",
		"project_protected": "受保护项目禁止 Agent 采集", "dataset_read_denied": "当前 Agent 没有该项目的读取权限",
	}
	hookErrorCodedLabels = map[string]string{
		"installation_not_activated": "插件尚未完成激活", "native_transcript_identity_required": "会话文件路径未通过校验",
		"existing_conversation_not_captured": "当前仍是安装前的旧会话（仅记录新会话）",
		"host_workspace_required":            "未收到当前项目工作目录", "project_policy_unconfirmed": "无法确认项目权限或控制服务未响应",
	}
	reviewNoticeTemplates = map[string]string{
		"host_executable_changed":                  "检测到 {name} 应用已更新，点击右侧「核对连接」确认后即可恢复正常。",
		"antigravity_plugin_not_enabled":           "{name} 中 Memlane 插件尚未启用，请点击右侧「核对连接」检查。",
		"connection_artifact_changed":              "插件文件或绑定配置已变动，请点击右侧「核对连接」检查。",
		"connection_binding_changed":               "插件文件或绑定配置已变动，请点击右侧「核对连接」检查。",
		"antigravity_installation_binding_changed": "插件文件或绑定配置已变动，请点击右侧「核对连接」检查。",
		"antigravity_installation_requires_review": "{name} 的插件安装状态与记录不一致，请点击右侧「核对连接」检查。",
		"traex_installation_requires_review":       "{name} 的插件安装状态与记录不一致，请点击右侧「核对连接」检查。",
		"claude_installation_requires_review":      "{name} 的插件安装状态与记录不一致，请点击右侧「核对连接」检查。",
		"cursor_loader_changed_requires_review":    "{name} 的插件安装状态与记录不一致，请点击右侧「核对连接」检查。",
	}
)

type (
	AgentHookError       = controlplane.AgentHookError
	AgentCaptureState    = controlplane.AgentCaptureState
	AgentEnvironment     = controlplane.AgentEnvironment
	AgentConnection      = controlplane.AgentConnection
	ConnectionsDirectory = controlplane.ConnectionsDirectory
)

type IntegrationState struct {
	Connections                                                                                                 ConnectionsDirectory
	Generation                                                                                                  GenerationDirectory
	ItemMessages                                                                                                map[string]string
	EnvironmentOpen, CaptureHelpCollapsed                                                                       map[string]bool
	HookCommandCopiedAt                                                                                         map[string]time.Time
	ConnectionPreviews                                                                                          map[string]controlplane.ConnectionPreview
	ShowUnavailable, ReceiptCheckLoading, Loaded, Loading, Busy                                                 bool
	GenerationLoaded, ConnectionsLoaded, Editor, DeleteOpen, CredentialConfigured                               bool
	GenerationAgentApply, GenerationProviderDialog                                                              bool
	GenerationError, ConnectionsError, Error, Message, MessageScope, DeleteError                                string
	ProfileID, ProviderLabel, DraftMode, GenerationDraftMode, BridgeKind, BridgeProvider, Model, Endpoint, APIKey, CredentialVersion string
	AgentModelMode, ReasoningEffort, AgentChoiceID, ProviderChoiceID                                            string
	Temperature, MaxOutputTokens, SavedSignature, ValidationOperation                                           string
	DeleteProfile, Saved                                                                                        *GenerationRef
	MaxConcurrentRequests                                                                                       *int
	AgentModelPicker                                                                                            agentModelPicker
	Validation                                                                                                  GenerationValidation
	ValidationCancel                                                                                            context.CancelFunc
	NextReceiptCheck, ValidationStartedAt                                                                       time.Time
	Request, KeyEpoch                                                                                           uint64
}

func (s *IntegrationState) generationReady() bool {
	return s.GenerationLoaded && s.GenerationError == ""
}
func integrationOperation() string      { return "ui-" + rand.Text() }
func connectionName(kind string) string { return AgentLabel(kind) }
func isBetaSupportedAgentKind(kind string) bool {
	return slices.Contains([]string{"codex", "antigravity", "pi", "traex", "trae_ide"}, kind)
}
func isAgentVisibleInBeta(r AgentConnection) bool {
	return isBetaSupportedAgentKind(r.Kind) || slices.Contains(activeConnectionStatuses, r.Status)
}
func connectionUnavailable(r AgentConnection) bool {
	return !needsHookRepair(r) && !needsHookTrust(r) && !slices.Contains(activeConnectionStatuses, r.Status) &&
		(r.Status == "integration_pending" || r.Status == "component_unavailable" || !r.Detected)
}
func isTraeIDEHookRepairErrorCode(c string) bool {
	return c == "trae_ide_hook_changed_requires_review" || c == "trae_ide_unsupported_hook_events"
}
func needsHookRepair(r AgentConnection) bool {
	return r.NeedsHookRepair || isTraeIDEHookRepairErrorCode(r.ErrorCode)
}
func isPiExtensionUpdateOnly(r AgentConnection) bool {
	return r.Kind == "pi" && r.Status == "configured_pending_new_session" &&
		(r.Capture == nil || r.Capture.Reason != "hook_binding_mismatch")
}
func needsHookTrust(r AgentConnection) bool {
	return (r.Capture == nil || r.Capture.Reason != "hook_binding_mismatch") && (r.NeedsHookTrust || (r.Capture != nil && r.Capture.State == "needs_hook_trust"))
}
func needsTraeIDEHooksRepair(r AgentConnection) bool {
	return (r.Capture == nil || r.Capture.Reason != "hook_binding_mismatch") &&
		((isTraeIDEHookRepairErrorCode(r.ErrorCode) && (r.Kind == "" || r.Kind == "trae_ide")) || (r.NeedsHookRepair && r.Kind == "trae_ide"))
}
func captureConnection(r AgentConnection) bool {
	return isBetaSupportedAgentKind(r.Kind) && (r.Status == "configured_pending_new_session" || r.Status == "environment_receipt_unconfirmed")
}
func captureVerifiedHealthy(r AgentConnection) bool {
	if needsHookRepair(r) || needsHookTrust(r) {
		return false
	}
	if r.Capture != nil {
		return r.Capture.State == "healthy"
	}
	return !captureConnection(r) && r.Status == "configured_pending_new_session" && r.NewSessions > 0
}
func connectionCanConnect(r AgentConnection) bool {
	return r.Detected && slices.Contains([]string{"", "not_connected", "staging_not_complete", "prepared"}, r.Status)
}
func captureSavedTip(r AgentConnection) string {
	if r.Capture != nil && (r.Capture.LastSavedAt > 0 || r.Capture.State == "healthy") {
		return "最近采集：" + formatUnixTimeLocal(r.Capture.LastSavedAt)
	}
	return ""
}

func connectionStatus(row AgentConnection) string {
	switch {
	case needsHookTrust(row):
		return "待信任 Hooks"
	case needsHookRepair(row):
		if row.Kind == "pi" {
			return ternary(isPiExtensionUpdateOnly(row), "扩展需更新", "扩展需修复")
		}
		return "Hooks 需修复"
	case row.Capture != nil && row.Capture.State == "awaiting_generation_activation":
		return "等待启用提炼后验证保存"
	case captureConnection(row):
		if row.Capture == nil {
			return "等待采集验证"
		}
		return firstNonEmptyText(captureStatusLabels[row.Capture.State], "正在检查自动采集…")
	case connectionStatusLabels[row.Status] != "":
		return connectionStatusLabels[row.Status]
	case row.Status == "component_unavailable":
		return ternary(row.Detected, "暂时无法连接", "未安装")
	case row.Status == "integration_pending":
		return ternary(row.Detected, "暂不支持连接", "未安装 · 暂不支持连接")
	case row.Status == "configured_pending_new_session":
		return ternary(row.NewSessions > 0, "已连接", ternary(row.ReceiptOverdue, "尚未确认连接", "等待新会话"))
	case slices.Contains(reviewConnectionStatuses, row.Status):
		return ternary(row.Status == "requires_review" && row.ErrorCode == "host_executable_changed", "应用已更新，待核对", "连接结果待确认")
	default:
		return ternary(row.Detected, "未连接", "未安装")
	}
}

func hookTrustSummary(row AgentConnection) string {
	name, total := firstNonEmptyText(connectionName(row.Kind), "宿主 CLI"), row.UntrustedHookCount+row.ModifiedHookCount+row.DisabledHookCount
	if total <= 0 {
		return name + " 中有 Memlane Hook 待信任，当前不会触发采集"
	}
	var parts []string
	for _, it := range []struct {
		n int
		l string
	}{{row.UntrustedHookCount, "新增"}, {row.ModifiedHookCount, "已变更"}, {row.DisabledHookCount, "已禁用"}} {
		if it.n > 0 {
			parts = append(parts, fmt.Sprintf("%d 条%s", it.n, it.l))
		}
	}
	return fmt.Sprintf("%s 中有 %d 条 Memlane Hook 待信任（%s），当前不会触发采集", name, total, strings.Join(parts, "、"))
}

func hookRepairNotice(row AgentConnection) string {
	switch {
	case row.RepairSummary != "":
		return row.RepairSummary
	case row.Kind == "pi":
		switch {
		case row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch":
			return "当前记忆库的 pi 扩展绑定（host-binding.json）与当前服务不一致，请点击「修复连接」更新绑定。"
		case isPiExtensionUpdateOnly(row):
			return "检测到旧版 Memlane pi 扩展文件，请点击「修复连接」升级到当前版本。"
		default:
			return "检测到 pi 扩展配置异常或文件不完整，请点击「修复连接」同步更新扩展与绑定文件。"
		}
	case row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch":
		return "当前记忆库的 Hook 动态绑定与宿主配置不一致（或绑定文件缺失），请运行修复/同步命令更新绑定；更新后切换记忆库不会再触发宿主重新信任。"
	case row.Kind == "traex":
		return "检测到旧版 TRAE CLI Hooks 配置，请复制下方排障指令交给 Agent，或运行 connect --agent traex 将 Hook 迁移到 ~/.trae/cli/hooks.json。"
	case !needsTraeIDEHooksRepair(row):
		return "检测到旧版 Hook 配置（命令内嵌网关与密钥路径），建议执行一次迁移升级；升级后切换记忆库或重新构建将不再触发宿主重新信任。"
	default:
		return ""
	}
}

func connectionReviewNotice(name string, row AgentConnection) string {
	if isTraeIDEHookRepairErrorCode(row.ErrorCode) {
		return formatControlConflictMessage(row.ErrorCode, "")
	}
	if !slices.Contains(reviewConnectionStatuses, row.Status) {
		return ""
	}
	if tmpl, ok := reviewNoticeTemplates[row.ErrorCode]; ok {
		return strings.ReplaceAll(tmpl, "{name}", name)
	}
	return ternary(row.ErrorCode == "", ternary(row.Status != "requires_review", "上一次连接操作结果尚未确认，请点击右侧「核对连接」。", ""), "连接状态需要核对（"+row.ErrorCode+"），请点击右侧「核对连接」。")
}

func shouldExpandChecklist(row AgentConnection) bool {
	if needsHookTrust(row) {
		return true
	}
	if (needsHookRepair(row) && !needsTraeIDEHooksRepair(row)) || captureVerifiedHealthy(row) {
		return false
	}
	if row.Capture != nil && slices.Contains([]string{
		"waiting_session", "waiting_message", "awaiting_generation_activation", "needs_permission",
		"needs_hook_trust", "check_failed", "project_disabled", "project_write_denied", "project_pending", "needs_hook_repair",
	}, row.Capture.State) {
		return true
	}
	return needsTraeIDEHooksRepair(row) || slices.Contains(reviewConnectionStatuses, row.Status) || row.Status == "environment_receipt_unconfirmed" || row.Status == "check_failed" ||
		(row.Status == "configured_pending_new_session" && (captureConnection(row) || row.NewSessions == 0))
}

func hookErrorSummary(e *AgentHookError) string {
	if e == nil {
		return ""
	}
	if label := firstNonEmptyText(hookErrorReasonLabels[e.Reason], hookErrorReasonLabels[e.ErrorType]); label != "" {
		return label
	}
	if label, ok := hookErrorCodedLabels[e.Reason]; ok {
		return label + "（" + e.Reason + "）"
	}
	return firstNonEmptyText(e.Reason, e.ErrorType)
}

func (a *Controller) captureReadFailed() {
	for i, row := range a.integrations.Connections.Connections {
		if captureConnection(row) {
			c := AgentCaptureState{State: "check_failed", Permission: "unknown"}
			if row.Capture != nil {
				c.LastSavedAt = row.Capture.LastSavedAt
			}
			a.integrations.Connections.Connections[i].Capture = &c
		}
	}
}

func (a *Controller) RefreshIntegrations() { a.refreshIntegrations(true) }
func (a *Controller) RefreshConnections()  { a.refreshIntegrations(false) }

func (a *Controller) refreshIntegrations(includeGeneration bool) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Loading || s.Busy || !a.canDispatch() {
		return
	}
	s.Loading, s.NextReceiptCheck = true, time.Now().Add(10*time.Second)
	s.Request++
	req, setupOnly, fetchConnections := s.Request, a.config.GenerationSetupOnly, !a.config.GenerationSetupOnly || a.initialSetup
	var conns ConnectionsDirectory
	var gen GenerationDirectory
	var connErr, genErr error
	a.runControl(25*time.Second, client, func(ctx context.Context, apiCl *api.Client) error {
		var wg sync.WaitGroup
		run := func(on bool, dst *error, fn func() error) {
			if on {
				wg.Add(1)
				go func() { defer wg.Done(); *dst = fn() }()
			}
		}
		run(fetchConnections, &connErr, func() error { return apiCl.ControlConnections(ctx, true, &conns) })
		run(includeGeneration, &genErr, func() error { return apiCl.ControlGeneration(ctx, &gen) })
		wg.Wait()
		return nil
	}, func(clientErr error) {
		if req != s.Request {
			return
		}
		s.Loading = false
		if s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config || a.config.GenerationSetupOnly != setupOnly {
			return
		}
		if clientErr != nil {
			if fetchConnections {
				connErr = clientErr
			}
			if includeGeneration {
				genErr = clientErr
			}
		}
		s.ConnectionsError = ControlUserError(connErr)
		if includeGeneration {
			s.GenerationError = ControlUserError(genErr)
			s.Error = firstNonEmptyText(s.GenerationError, s.ConnectionsError)
			if genErr == nil {
				s.Generation, s.GenerationLoaded, s.Loaded = gen, true, true
			}
		} else {
			s.Error = s.ConnectionsError
		}
		if connErr != nil {
			a.captureReadFailed()
		} else if fetchConnections {
			s.Connections, s.ConnectionsLoaded, s.Loaded = conns, true, true
		}
	})
}

func (s *IntegrationState) hasPendingAgentReceipts() bool {
	return s.Loaded && !s.Loading && !s.Busy && !s.ReceiptCheckLoading &&
		slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool {
			return (captureConnection(r) && !captureVerifiedHealthy(r)) || (r.Status == "configured_pending_new_session" && r.NewSessions == 0) || r.Status == "environment_receipt_unconfirmed"
		})
}

func (a *Controller) refreshAgentReceiptsIfDue(now time.Time) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || a.windowIsHidden() || a.windowIsInactive() || !s.hasPendingAgentReceipts() || !a.canDispatch() {
		return
	}
	if s.NextReceiptCheck.IsZero() || now.Before(s.NextReceiptCheck) {
		if s.NextReceiptCheck.IsZero() {
			s.NextReceiptCheck = now.Add(10 * time.Second)
		}
		return
	}
	s.NextReceiptCheck, s.ReceiptCheckLoading = now.Add(10*time.Second), true
	req, result := s.Request, ConnectionsDirectory{}
	a.runControl(15*time.Second, client, func(ctx context.Context, apiCl *api.Client) error {
		return apiCl.ControlConnections(ctx, false, &result)
	}, func(err error) {
		s.ReceiptCheckLoading = false
		if req != s.Request || s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config {
			return
		}
		if err != nil {
			s.Error = agentReceiptCheckError
			a.captureReadFailed()
			return
		}
		if s.Error == agentReceiptCheckError {
			s.Error = ""
		}
		s.Connections = result
	})
}

func (a *Controller) runConnectionBusy(timeout time.Duration, call func(context.Context, *api.Client) error, apply func(error)) bool {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return false
	}
	s.Busy, s.Error = true, ""
	a.runControl(timeout, client, call, func(err error) { s.Busy = false; apply(err) })
	return true
}

func (a *Controller) selectAgentEnvironment(row AgentConnection, profile string) {
	s, rev, req, result := &a.integrations, a.integrations.Connections.Revision, uint64(0), ConnectionsDirectory{}
	if profile == "" || !a.runConnectionBusy(25*time.Second, func(ctx context.Context, apiCl *api.Client) error {
		return apiCl.ControlUpdateConnectionEnvironment(ctx, map[string]any{"expected_revision": rev, "kind": row.Kind, "profile": profile}, &result)
	}, func(err error) {
		if s.Request != req {
			return
		}
		if err != nil {
			s.Error = "环境选择结果未确认，请重新检测核对；不会重复提交。"
			return
		}
		s.Connections, s.EnvironmentOpen = result, nil
		s.Message, s.MessageScope = "已选择连接环境，请连接该环境并在 Agent 中新建会话。", "connections"
	}) {
		return
	}
	s.Request++
	req = s.Request
}

func (a *Controller) previewConnection(id string) {
	s, preview := &a.integrations, controlplane.ConnectionPreview{}
	a.runConnectionBusy(30*time.Second, func(ctx context.Context, apiCl *api.Client) error {
		return apiCl.ControlConnectionAction(ctx, http.MethodGet, id, "preview", nil, &preview)
	}, func(err error) {
		if err != nil {
			setMap(&s.ItemMessages, id, ControlUserError(err))
			return
		}
		setMap(&s.ConnectionPreviews, id, preview)
	})
}

func (a *Controller) applyConnection(id, action string) {
	s, action := &a.integrations, firstNonEmptyText(action, "connect")
	rev := s.Connections.Revision
	if preview, ok := s.ConnectionPreviews[id]; ok && preview.Revision > 0 {
		rev = preview.Revision
	}
	payload := map[string]any{"action": action}
	if rev > 0 {
		payload["expected_revision"] = rev
	}
	var out controlplane.ConnectionActionResult
	var dir ConnectionsDirectory
	var readErr error
	if a.runConnectionBusy(60*time.Second, func(ctx context.Context, apiCl *api.Client) error {
		err := apiCl.ControlConnectionAction(ctx, http.MethodPost, id, "apply", payload, &out)
		readErr = apiCl.ControlConnections(ctx, false, &dir)
		return err
	}, func(err error) {
		if readErr == nil {
			s.Connections = dir
		}
		if err != nil {
			setMap(&s.ItemMessages, id, ControlUserError(err))
			return
		}
		delete(s.ConnectionPreviews, id)
		setMap(&s.ItemMessages, id, "")
		if action == "repair" {
			s.Message, s.MessageScope = ternary(out.Connection.Kind == "pi", "pi 扩展已更新。", "Hooks 已修复，原配置已备份。"), "connections"
		}
		a.RefreshProjectDirectory()
	}) {
		s.Message, s.MessageScope = "", ""
	}
}

func agentTakeoverConnectionTroubleshootPrompt(kind string) string {
	return "帮我排查 Memlane 与本机 Coding Agent 的连接或自动采集问题：\n" +
		"1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --include-logs --json\n" +
		"2. 仅通过 next_actions 中的 connect / repair 命令先预览、经我确认再 --apply，不手工编辑宿主配置文件或读取凭据。\n" +
		"3. 完成后运行 verify --stage connection --agent " + ternary(takeoverAgentName(kind) != "", kind, "<kind>") + " --json 核验，若返回退出码 11 请把重启宿主/开启全局 Hooks/新会话验证步骤交给我。"
}
func agentTakeoverInstallCLIPrompt(hostName string) string {
	return "我正在使用 " + firstNonEmptyText(hostName, "当前 Agent") + "。可以帮我检查本机是否已有 Codex CLI 或 TRAE CLI 吗？Memlane 需要一个可用的 CLI，把会话整理成记忆。如果需要安装，请先说明安装来源和预计改动，等我确认后再执行。安装后告诉我如何在 Memlane 中重新检测并完成提炼设置。"
}
func takeoverAgentName(kind string) string {
	return ternary(slices.Contains([]string{"trae_ide", "codex", "pi", "antigravity", "traex", "claude_code", "cursor", "opencode"}, kind), connectionName(kind), "")
}
