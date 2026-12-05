package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	agentReceiptCheckError         = "接入状态暂时无法核对，保留上次结果。"
	ambiguousConnectionOperation   = "connection_operation_ambiguous_requires_review"
	hookCommandCopyFeedbackDuration = 3 * time.Second
)

var (
	loadAgentVersionsFn = loadAgentVersions
	agentVersionPattern = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?\b`)
)

type ConnectionCapability struct {
	Available bool   `json:"available"`
	Verified  bool   `json:"verified"`
	Condition string `json:"condition"`
}

type AgentHookError = api.AgentHookError
type AgentCaptureState = api.AgentCaptureStatus

type AgentConnection struct {
	NeedsHookRepair            bool                            `json:"needs_hook_repair"`
	NeedsHookTrust             bool                            `json:"needs_hook_trust,omitempty"`
	UntrustedHookCount         int                             `json:"untrusted_hook_count,omitempty"`
	ModifiedHookCount          int                             `json:"modified_hook_count,omitempty"`
	DisabledHookCount          int                             `json:"disabled_hook_count,omitempty"`
	UntrustedHookEvents        []string                        `json:"untrusted_hook_events,omitempty"`
	RepairReason               string                          `json:"repair_reason"`
	RepairSummary              string                          `json:"repair_summary"`
	HostVersion                string                          `json:"host_version,omitempty"`
	Capture                    *AgentCaptureState              `json:"capture,omitempty"`
	LastHookError              *AgentHookError                 `json:"last_hook_error,omitempty"`
	ID                         string                          `json:"instance_id"`
	Kind                       string                          `json:"kind"`
	Status                     string                          `json:"status"`
	Detected                   bool                            `json:"detected"`
	AgentRegistered            bool                            `json:"agent_registered"`
	NewSessions                int                             `json:"new_sessions"`
	ErrorCode                  string                          `json:"error_code"`
	Preview                    *CodexConnectionPreview         `json:"preview"`
	Capabilities               map[string]ConnectionCapability `json:"capabilities"`
	Profile                    string                          `json:"profile"`
	EnvironmentIssue           string                          `json:"environment_issue"`
	Environments               []AgentEnvironment              `json:"environments"`
	ReceiptOverdue             bool                            `json:"receipt_overdue"`
	LastReceiptAt              float64                         `json:"last_receipt_at"`
	PluginVersion              string                          `json:"plugin_version"`
	EnvironmentVerified        bool                            `json:"environment_verified"`
	AwaitingPostUpgradeReceipt bool                            `json:"awaiting_post_upgrade_receipt,omitempty"`
}

type AgentEnvironment struct {
	Profile      string `json:"profile"`
	Source       string `json:"source"`
	Exists       bool   `json:"exists"`
	Verification bool   `json:"verification"`
}

type ConnectionsDirectory struct {
	Revision    int64             `json:"revision"`
	Connections []AgentConnection `json:"connections"`
}

type IntegrationState struct {
	HostVersions                                                                                                map[string]string
	HandoffOpen, HandoffLoading                                                                                 bool
	HandoffRef                                                                                                  *GenerationRef
	HandoffOperation                                                                                            string
	HandoffReady                                                                                                bool
	HandoffRequest                                                                                              uint64
	Handoff                                                                                                     GenerationHandoffDirectory
	PendingOperations                                                                                           []generationUIOperation
	Connections                                                                                                 ConnectionsDirectory
	Generation                                                                                                  GenerationDirectory
	ShowUnavailable                                                                                             bool
	ConnectionBulk                                                                                              bool
	EnvironmentOpen                                                                                             map[string]bool
	CaptureHelpCollapsed                                                                                        map[string]bool
	HookCommandCopiedAt                                                                                         map[string]time.Time
	PendingReconcile                                                                                            map[string]controlplane.ConnectionOperationReceipt
	PendingReconcileHasRevision                                                                                 map[string]bool
	TraeRepairPreview                                                                                           map[string]controlplane.TraeHooksRepairResult
	TraeRepairHasRevision                                                                                       map[string]bool
	ConnectionPreviews                                                                                          map[string]controlplane.ConnectionPreview
	PinnedAgentKinds                                                                                            []string
	CaptureReview                                                                                               map[string]string
	ReceiptCheckLoading                                                                                         bool
	NextReceiptCheck, NextHandoffCheck                                                                          time.Time
	Loaded, Loading, Busy                                                                                       bool
	Request                                                                                                     uint64
	GenerationLoaded, ConnectionsLoaded                                                                         bool
	GenerationError, ConnectionsError                                                                           string
	Error, Message, MessageScope                                                                                string
	Selected                                                                                                    map[string]bool
	ItemMessages                                                                                                map[string]string
	BatchStop                                                                                                   *atomic.Bool
	Editor                                                                                                      bool
	DeleteProfile                                                                                               *GenerationRef
	DeleteOpen                                                                                                  bool
	DeleteError                                                                                                 string
	ProfileID, ProviderLabel, DraftMode, BridgeKind, BridgeProvider, Model, Endpoint, APIKey, CredentialVersion string
	GenerationDrafts                                                                                            map[string]generationEditorDraft
	GenerationModeSelection                                                                                     map[string]string
	GenerationDraftMode                                                                                         string
	AgentModelMode, ReasoningEffort                                                                             string
	AgentChoiceID, ProviderChoiceID                                                                             string
	AgentModelPicker                                                                                            agentModelPicker
	GenerationAgentApply                                                                                        bool
	GenerationProviderDialog                                                                                    bool
	MaxConcurrentRequests                                                                                       *int
	Temperature, MaxOutputTokens                                                                                string
	CredentialConfigured                                                                                        bool
	Saved                                                                                                       *GenerationRef
	SavedSignature                                                                                              string
	SaveOperation, ValidationOperation                                                                          string
	NextOperation                                                                                               string
	ValidationStartedAt                                                                                         time.Time
	Validation                                                                                                  GenerationValidation
	ValidationCancel                                                                                            context.CancelFunc
	KeyEpoch                                                                                                    uint64
}

type pinnedPreviewVersion struct {
	status   string
	revision int64
}

func (s *IntegrationState) generationReady() bool {
	return s.GenerationLoaded && s.GenerationError == ""
}

func (s *IntegrationState) syncHostVersions(rows []AgentConnection) {
	if s.HostVersions == nil {
		s.HostVersions = map[string]string{}
	}
	activeKinds := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.HostVersion != "" {
			s.HostVersions[row.Kind] = row.HostVersion
			activeKinds[row.Kind] = true
		} else if row.Detected {
			activeKinds[row.Kind] = true
		}
	}
	for _, row := range rows {
		if !row.Detected && row.HostVersion == "" && !activeKinds[row.Kind] {
			delete(s.HostVersions, row.Kind)
		}
	}
}

func (s *IntegrationState) clearPendingReconcile(operation string) {
	delete(s.PendingReconcile, operation)
	delete(s.PendingReconcileHasRevision, operation)
}

func (s *IntegrationState) clearTraeRepairPreview(id string) {
	delete(s.TraeRepairPreview, id)
	delete(s.TraeRepairHasRevision, id)
}

func integrationOperation() string              { return controlplane.NewUIOperationID() }
func connectionOperationPath(op string) string  { return "/v1/connections/operations/" + url.PathEscape(op) }
func connectionActionPath(id, a string) string  { return "/v1/connections/" + url.PathEscape(id) + "/" + a }

var connectionDisplayNames = map[string]string{
	"antigravity": "Gemini App",
	"codex":       "Codex",
	"pi":          "pi",
	"traex":       "TRAE CLI",
	"trae_ide":    "TRAE CN",
	"trae-ide":    "TRAE CN",
	"claude_code": "Claude Code",
	"cursor":      "Cursor",
	"opencode":    "OpenCode",
}

func connectionName(kind string) string {
	if name, ok := connectionDisplayNames[kind]; ok {
		return name
	}
	return kind
}

func isBetaSupportedAgentKind(kind string) bool {
	switch kind {
	case "codex", "antigravity", "pi", "traex", "trae_ide":
		return true
	}
	return false
}

func isAgentVisibleInBeta(row AgentConnection, pending *generationUIOperation) bool {
	if isBetaSupportedAgentKind(row.Kind) || pending != nil {
		return true
	}
	switch row.Status {
	case "configured_pending_new_session", "prepared", "requires_review",
		"activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed":
		return true
	}
	return false
}

func connectionUnavailable(row AgentConnection) bool {
	if needsHookRepair(row) || needsHookTrust(row) {
		return false
	}
	switch row.Status {
	case "configured_pending_new_session", "prepared", "requires_review",
		"activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed":
		return false
	case "integration_pending", "component_unavailable":
		return true
	}
	return !row.Detected
}

var captureStatusLabels = map[string]string{
	"needs_hook_trust":     "待信任 Hooks",
	"needs_permission":     "需要允许自动采集",
	"deferred":             "自动采集未开启",
	"waiting_session":      "等待新会话验证",
	"waiting_message":      "等待消息采集",
	"healthy":              "自动采集正常",
	"check_failed":         "采集状态读取失败",
	"project_disabled":     "项目未开启自动采集",
	"project_write_denied": "Agent 无项目写入权限",
	"project_pending":      "项目设置待确认",
}

func connectionStatus(row AgentConnection) string {
	if needsHookTrust(row) {
		return "待信任 Hooks"
	}
	if needsHookRepair(row) {
		return "Hooks 需修复"
	}
	if row.Capture != nil && row.Capture.State == "awaiting_generation_activation" {
		return "等待启用提炼后验证保存"
	}
	if captureConnection(row) {
		if row.Capture == nil {
			return "等待采集验证"
		}
		if label, ok := captureStatusLabels[row.Capture.State]; ok {
			return label
		}
		return "正在检查自动采集…"
	}
	switch row.Status {
	case "registered":
		return "已登记"
	case "verification_environment":
		return "需要更换配置目录"
	case "environment_ambiguous":
		return "请选择配置目录"
	case "environment_missing", "environment_unavailable":
		return "配置目录不可用"
	case "environment_receipt_unconfirmed":
		return "配置目录待核对"
	case "component_unavailable":
		if !row.Detected {
			return "未安装"
		}
		return "暂时无法连接"
	case "integration_pending":
		if row.Detected {
			return "暂不支持连接"
		}
		return "未安装 · 暂不支持连接"
	case "staging_not_complete":
		return "上次准备未完成"
	case "prepared":
		return "等待确认"
	case "configured_pending_new_session":
		if row.NewSessions > 0 {
			return "已连接"
		}
		if row.ReceiptOverdue {
			return "尚未确认连接"
		}
		return "等待新会话"
	case "requires_review", "activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed":
		if row.Status == "requires_review" && row.ErrorCode == "host_executable_changed" {
			return "应用已更新，待核对"
		}
		return "连接结果待确认"
	}
	if !row.Detected {
		return "未安装"
	}
	return "未连接"
}

func connectionNeedsReview(row AgentConnection) bool {
	switch row.Status {
	case "requires_review", "activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed":
		return true
	}
	return false
}

func isTraeIDEHookRepairErrorCode(code string) bool {
	return code == "trae_ide_hook_changed_requires_review" || code == "trae_ide_unsupported_hook_events"
}

func needsHookRepair(row AgentConnection) bool {
	return row.NeedsHookRepair || isTraeIDEHookRepairErrorCode(row.ErrorCode)
}

func needsHookTrust(row AgentConnection) bool {
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		return false
	}
	return row.NeedsHookTrust || (row.Capture != nil && row.Capture.State == "needs_hook_trust")
}

func hookTrustSummary(row AgentConnection) string {
	name := connectionName(row.Kind)
	if name == "" {
		name = "宿主 CLI"
	}
	total := row.UntrustedHookCount + row.ModifiedHookCount + row.DisabledHookCount
	if total <= 0 {
		return name + " 中有 Memlane Hook 待信任，当前不会触发采集"
	}
	var parts []string
	if row.UntrustedHookCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 条新增", row.UntrustedHookCount))
	}
	if row.ModifiedHookCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 条已变更", row.ModifiedHookCount))
	}
	if row.DisabledHookCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 条已禁用", row.DisabledHookCount))
	}
	return fmt.Sprintf("%s 中有 %d 条 Memlane Hook 待信任（%s），当前不会触发采集", name, total, strings.Join(parts, "、"))
}

func needsTraeIDEHooksRepair(row AgentConnection) bool {
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		return false
	}
	if isTraeIDEHookRepairErrorCode(row.ErrorCode) {
		return row.Kind == "" || row.Kind == "trae_ide"
	}
	return row.NeedsHookRepair && row.Kind == "trae_ide"
}

func hookRepairNotice(row AgentConnection) string {
	if row.RepairSummary != "" {
		return row.RepairSummary
	}
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		return "当前记忆库的 Hook 动态绑定与宿主配置不一致（或绑定文件缺失），请运行修复/同步命令更新绑定；更新后切换记忆库不会再触发宿主重新信任。"
	}
	if row.Kind == "traex" {
		return "检测到旧版 TRAE CLI Hooks 配置，请复制下方排障指令交给 Agent，或运行 connect --agent traex 将 Hook 迁移到 ~/.trae/cli/hooks.json。"
	}
	if !needsTraeIDEHooksRepair(row) {
		return "检测到旧版 Hook 配置（命令内嵌网关与密钥路径），建议执行一次迁移升级；升级后切换记忆库或重新构建将不再触发宿主重新信任。"
	}
	return ""
}

func connectionReviewNotice(name string, row AgentConnection) string {
	if isTraeIDEHookRepairErrorCode(row.ErrorCode) {
		return formatControlConflictMessage(row.ErrorCode, "")
	}
	if !connectionNeedsReview(row) {
		return ""
	}
	switch row.ErrorCode {
	case "host_executable_changed":
		return "检测到 " + name + " 应用已更新，点击右侧「核对连接」确认后即可恢复正常。"
	case "antigravity_plugin_not_enabled":
		return name + " 中 Memlane 插件尚未启用，请点击右侧「核对连接」检查。"
	case "connection_artifact_changed", "connection_binding_changed", "antigravity_installation_binding_changed":
		return "插件文件或绑定配置已变动，请点击右侧「核对连接」检查。"
	case "antigravity_installation_requires_review", "traex_installation_requires_review", "claude_installation_requires_review", "cursor_loader_changed_requires_review":
		return name + " 的插件安装状态与记录不一致，请点击右侧「核对连接」检查。"
	case "":
		if row.Status != "requires_review" {
			return "上一次连接操作结果尚未确认，请点击右侧「核对连接」。"
		}
		return ""
	default:
		return "连接状态需要核对（" + row.ErrorCode + "），请点击右侧「核对连接」。"
	}
}

func captureConnection(row AgentConnection) bool {
	return isBetaSupportedAgentKind(row.Kind) &&
		(row.Status == "configured_pending_new_session" || row.Status == "environment_receipt_unconfirmed")
}

func captureVerifiedHealthy(row AgentConnection) bool {
	if needsHookRepair(row) || needsHookTrust(row) {
		return false
	}
	if row.Capture != nil {
		return row.Capture.State == "healthy"
	}
	return !captureConnection(row) && row.Status == "configured_pending_new_session" && row.NewSessions > 0
}

func shouldExpandChecklist(row AgentConnection) bool {
	if needsHookTrust(row) {
		return true
	}
	if (needsHookRepair(row) && !needsTraeIDEHooksRepair(row)) || captureVerifiedHealthy(row) {
		return false
	}
	if row.Capture != nil {
		switch row.Capture.State {
		case "waiting_session", "waiting_message", "awaiting_generation_activation", "needs_permission",
			"needs_hook_trust", "check_failed", "project_disabled", "project_write_denied", "project_pending", "needs_hook_repair":
			return true
		}
	}
	if needsTraeIDEHooksRepair(row) {
		return true
	}
	switch row.Status {
	case "configured_pending_new_session":
		return captureConnection(row) || row.NewSessions == 0
	case "environment_receipt_unconfirmed", "requires_review", "activation_unknown",
		"preparation_unknown", "staging_unknown", "agent_creation_unconfirmed", "check_failed":
		return true
	}
	return false
}

var hookErrorReasonLabels = map[string]string{
	"dataset_write_denied": "当前 Agent 没有该项目的读写权限",
	"capture_paused":       "当前 Agent 在该项目中的自动采集已暂停",
	"project_protected":    "受保护项目禁止 Agent 采集",
	"dataset_read_denied":  "当前 Agent 没有该项目的读取权限",
}

var hookErrorCodedLabels = map[string]string{
	"installation_not_activated":          "插件尚未完成激活",
	"native_transcript_identity_required": "会话文件路径未通过校验",
	"existing_conversation_not_captured":  "当前仍是安装前的旧会话（仅记录新会话）",
	"host_workspace_required":             "未收到当前项目工作目录",
	"project_policy_unconfirmed":          "无法确认项目权限或控制服务未响应",
}

func hookErrorSummary(e *AgentHookError) string {
	if e == nil {
		return ""
	}
	if e.Reason == "apply_patch_key_rule" || e.ErrorType == "apply_patch_key_rule" {
		return "补丁路径命中 `*.key` 规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）"
	}
	if e.Reason == "capture_rule_filtered" || e.ErrorType == "capture_rule_filtered" {
		return "记录因采集规则保留在本机，可在项目的采集状态中查看原因"
	}
	if label, ok := hookErrorReasonLabels[e.Reason]; ok {
		return label
	}
	if label, ok := hookErrorCodedLabels[e.Reason]; ok {
		return label + "（" + e.Reason + "）"
	}
	if e.Reason != "" {
		return e.Reason
	}
	return e.ErrorType
}

func captureSavedTip(row AgentConnection) string {
	if row.Capture != nil && (row.Capture.LastSavedAt > 0 || row.Capture.State == "healthy") {
		return "最近采集：" + formatUnixTimeLocal(row.Capture.LastSavedAt)
	}
	return ""
}

func (a *Controller) captureReadFailed() {
	for i, row := range a.integrations.Connections.Connections {
		if captureConnection(row) {
			capture := AgentCaptureState{State: "check_failed", Permission: "unknown"}
			if row.Capture != nil {
				capture.LastSavedAt = row.Capture.LastSavedAt
			}
			a.integrations.Connections.Connections[i].Capture = &capture
		}
	}
}

func connectionActionAllowed(row AgentConnection, action string) bool {
	if action == "allow_capture" || action == "defer_capture" {
		return row.Kind == "codex" && captureConnection(row) && row.Capture != nil && row.Capture.ReviewSHA != "" &&
			(row.Capture.State == "needs_permission" || row.Capture.State == "deferred")
	}
	if action == "review" {
		return row.ID != ""
	}
	if !row.Detected {
		return false
	}
	if action == "prepare" {
		return row.Status == "" || row.Status == "not_connected" || row.Status == "staging_not_complete" || (row.Kind == "opencode" && row.Status == "prepared")
	}
	return action == "activate" && row.Status == "prepared" && row.Preview != nil && row.Preview.ProposedSHA != ""
}

// --- Refresh & Environment Selection ---

func (a *Controller) RefreshIntegrations() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Loading || s.Busy || !a.canDispatch() {
		return
	}
	opsDir := a.generationOperationsDir()
	s.Loading = true
	s.Request++
	s.NextReceiptCheck = time.Now().Add(10 * time.Second)
	request, config := s.Request, a.config
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		pending, err := loadGenerationOperationsFromDir(opsDir)
		if err != nil {
			a.dispatch(func() {
				if request == s.Request {
					s.Loading = false
					s.Error = "无法读取待核对操作，已停止发送新配置请求"
				}
			})
			return
		}
		var connections ConnectionsDirectory
		var generation GenerationDirectory
		var connErr, genErr error
		var wg sync.WaitGroup
		if !config.GenerationSetupOnly {
			wg.Add(1)
			go func() {
				defer wg.Done()
				connErr = client.request(ctx, "GET", "/v1/connections?force=1", nil, &connections)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			genErr = client.request(ctx, "GET", "/v1/generation", nil, &generation)
		}()
		wg.Wait()
		connectionsLoaded := !config.GenerationSetupOnly && connErr == nil
		if connectionsLoaded {
			loadAgentVersionsFn(ctx, config, connections.Connections)
		}
		a.dispatch(func() {
			if request != s.Request {
				return
			}
			s.Loading = false
			if s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config ||
				a.config.GenerationSetupOnly != config.GenerationSetupOnly {
				return
			}
			s.PendingOperations = pending
			s.ConnectionsError = ControlUserError(connErr)
			s.GenerationError = ControlUserError(genErr)
			s.Error = s.GenerationError
			if s.Error == "" {
				s.Error = s.ConnectionsError
			}
			if genErr == nil {
				s.Generation = generation
				s.GenerationLoaded, s.Loaded = true, true
				for _, op := range append([]generationUIOperation(nil), s.PendingOperations...) {
					if op.Kind == "validations" {
						if v, ok := generation.Validations[op.Operation]; ok && generationValidationCanFinish(v) {
							a.finishGenerationOperation(op.Operation)
						}
					}
				}
			}
			if connErr != nil {
				a.captureReadFailed()
			}
			if connectionsLoaded {
				a.acceptConnectionsDirectory(connections)
				s.ConnectionsLoaded, s.Loaded = true, true
				s.syncHostVersions(connections.Connections)
			}
			if genErr == nil || connectionsLoaded {
				if s.Selected == nil {
					s.Selected = map[string]bool{}
				}
				if s.ItemMessages == nil {
					s.ItemMessages = map[string]string{}
				}
			}
			if connectionsLoaded {
				a.preloadPinnedConnectionPreviews()
			}
		})
	}()
}

func (a *Controller) RefreshConnections() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Loading || s.Busy || !a.canDispatch() {
		return
	}
	pending, err := a.loadGenerationOperations()
	if err != nil {
		s.Error = "无法读取待核对操作，已停止发送新配置请求"
		return
	}
	s.PendingOperations = pending
	s.Loading = true
	s.Request++
	s.NextReceiptCheck = time.Now().Add(10 * time.Second)
	request, config := s.Request, a.config
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		var connections ConnectionsDirectory
		var err error
		if !config.GenerationSetupOnly {
			err = client.request(ctx, "GET", "/v1/connections?force=1", nil, &connections)
		}
		if err == nil {
			loadAgentVersionsFn(ctx, config, connections.Connections)
		}
		a.dispatch(func() {
			if request != s.Request {
				return
			}
			s.Loading = false
			if err != nil {
				s.ConnectionsError = ControlUserError(err)
				s.Error = s.ConnectionsError
				a.captureReadFailed()
				return
			}
			s.ConnectionsError, s.Error = "", ""
			s.Loaded, s.ConnectionsLoaded = true, true
			a.acceptConnectionsDirectory(connections)
			s.syncHostVersions(connections.Connections)
			if s.Selected == nil {
				s.Selected = map[string]bool{}
			}
			if s.ItemMessages == nil {
				s.ItemMessages = map[string]string{}
			}
			a.preloadPinnedConnectionPreviews()
		})
	}()
}

func (s *IntegrationState) hasPendingAgentReceipts() bool {
	if !s.Loaded || s.Loading || s.Busy || s.ReceiptCheckLoading {
		return false
	}
	for _, row := range s.Connections.Connections {
		if (captureConnection(row) && !captureVerifiedHealthy(row)) ||
			(row.Status == "configured_pending_new_session" && row.NewSessions == 0) ||
			row.Status == "environment_receipt_unconfirmed" {
			return true
		}
	}
	return false
}

func (a *Controller) refreshAgentReceiptsIfDue(now time.Time) {
	s := &a.integrations
	if a.windowIsHidden() || a.windowIsInactive() || !s.hasPendingAgentReceipts() || now.Before(s.NextReceiptCheck) || !a.canDispatch() {
		return
	}
	client, ok := a.accessClient()
	if !ok {
		return
	}
	s.NextReceiptCheck = now.Add(10 * time.Second)
	s.ReceiptCheckLoading = true
	request := s.Request
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var result ConnectionsDirectory
		err := client.request(ctx, "GET", "/v1/connections", nil, &result)
		a.dispatch(func() {
			s.ReceiptCheckLoading = false
			if request != s.Request || s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config {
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
			a.acceptConnectionsDirectory(result)
		})
	}()
}

func (a *Controller) selectAgentEnvironment(row AgentConnection, profile string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || profile == "" || !a.canDispatch() {
		return
	}
	s.Busy, s.Error = true, ""
	s.Request++
	request, revision := s.Request, s.Connections.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		var result ConnectionsDirectory
		err := client.request(ctx, "POST", "/v1/connections/environment", map[string]any{
			"expected_revision": revision, "kind": row.Kind, "profile": profile,
		}, &result)
		a.dispatch(func() {
			if s.Request != request {
				return
			}
			s.Busy = false
			if err != nil {
				s.Error = "环境选择结果未确认，请重新检测核对；不会重复提交。"
				return
			}
			a.acceptConnectionsDirectory(result)
			s.Selected, s.EnvironmentOpen = map[string]bool{}, map[string]bool{}
			s.Message, s.MessageScope = "已选择连接环境，请连接该环境并在 Agent 中新建会话。", "connections"
			if a.initialSetup {
				a.environment.pinnedPreviewRequested = nil
				a.preloadPinnedConnectionPreviews()
			}
		})
	}()
}

// --- Agent Version Detection ---

func agentExecutableNames(kind string) []string {
	switch kind {
	case "traex":
		return []string{"traecli", "traex", "trae-cli"}
	case "claude_code":
		return []string{"claude"}
	case "antigravity":
		return []string{"agy"}
	case "codex", "pi", "opencode", "cursor":
		return []string{kind}
	}
	return nil
}

func resolveAgentExecutable(kind string, names ...string) string {
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	var dirs []string
	home, _ := os.UserHomeDir()
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local/bin"), filepath.Join(home, ".bun/bin"))
		if kind == "opencode" {
			dirs = append(dirs, filepath.Join(home, ".opencode/bin"))
		}
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	isExec := func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0
	}
	for _, dir := range dirs {
		for _, name := range names {
			if candidate := filepath.Join(dir, name); isExec(candidate) {
				return candidate
			}
		}
	}
	if kind == "antigravity" {
		const bundleExecutable = "Applications/Gemini.app/Contents/Helpers/agy"
		if home != "" {
			if candidate := filepath.Join(home, bundleExecutable); isExec(candidate) {
				return candidate
			}
		}
		if candidate := "/" + bundleExecutable; isExec(candidate) {
			return candidate
		}
	}
	return ""
}

func loadAgentVersions(ctx context.Context, config Config, rows []AgentConnection) {
	var workers sync.WaitGroup
	for n := range rows {
		if !rows[n].Detected || strings.TrimSpace(rows[n].HostVersion) != "" {
			continue
		}
		executable := config.AgentHosts[rows[n].Kind].Executable
		if rows[n].Kind == "trae_ide" {
			workers.Add(1)
			go func(n int, executable string) {
				defer workers.Done()
				if ctx.Err() == nil {
					if v := readTraeBundleVersion(executable); v != "" {
						rows[n].HostVersion = v
					}
				}
			}(n, executable)
			continue
		}
		if executable == "" && rows[n].Kind == "codex" {
			executable = config.CodexExecutable
		}
		if executable == "" {
			executable = resolveAgentExecutable(rows[n].Kind, agentExecutableNames(rows[n].Kind)...)
		}
		if executable == "" {
			continue
		}
		workers.Add(1)
		go func(n int, executable string) {
			defer workers.Done()
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			command := exec.CommandContext(probe, executable, "--version")
			command.WaitDelay = 250 * time.Millisecond
			if output, err := command.Output(); err == nil && len(output) <= 4096 {
				if v := agentVersionPattern.FindString(strings.TrimSpace(string(output))); v != "" {
					rows[n].HostVersion = v
				}
			}
		}(n, executable)
	}
	workers.Wait()
}

func readTraeBundleVersion(executable string) string {
	var candidates []string
	for path := filepath.Clean(executable); filepath.IsAbs(path) && path != filepath.Dir(path); path = filepath.Dir(path) {
		if strings.EqualFold(filepath.Ext(path), ".app") {
			candidates = append(candidates, path)
			break
		}
	}
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	for _, dir := range dirs {
		candidates = append(candidates, filepath.Join(dir, "Trae CN.app"), filepath.Join(dir, "TRAE CN.app"))
	}
	for _, path := range candidates {
		if version := bootstrap.ReadBundleVersion(path); version != "" {
			return version
		}
	}
	return ""
}

// --- Connection Actions, Previews, Operations & Reconcile ---

func (a *Controller) connectAgents(action string, identifiers []string) {
	a.connectAgentsReviewed(action, identifiers, "")
}

func (a *Controller) connectAgentsReviewed(action string, identifiers []string, reviewedSHA string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || len(identifiers) == 0 || !a.canDispatch() {
		return
	}
	pending, err := a.loadGenerationOperations()
	if err != nil {
		s.Error = "无法读取待核对操作，已停止发送新接入请求"
		return
	}
	s.PendingOperations = pending
	var eligible []string
	for _, id := range identifiers {
		if action == "review" || s.pendingConnection(id) == nil {
			eligible = append(eligible, id)
		}
	}
	if len(eligible) == 0 {
		s.Message, s.MessageScope = "请先核对 Agent 原操作；未重新提交", "connections"
		return
	}
	identifiers = eligible
	s.Busy = true
	s.Error, s.Message, s.MessageScope = "", "", ""
	stop := &atomic.Bool{}
	s.BatchStop = stop
	if s.ItemMessages == nil {
		s.ItemMessages = map[string]string{}
	}
	opsDir := a.generationOperationsDir()
	go func() {
		for _, id := range identifiers {
			if stop.Load() {
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			var current ConnectionsDirectory
			err := client.request(ctx, "GET", "/v1/connections", nil, &current)
			var target *AgentConnection
			if idx := slices.IndexFunc(current.Connections, func(r AgentConnection) bool { return r.ID == id }); idx >= 0 {
				v := current.Connections[idx]
				target = &v
			}
			if err == nil && target == nil {
				err = fmt.Errorf("Agent 接入配置已变化，请重新读取")
			}
			if err == nil && !connectionActionAllowed(*target, action) {
				if action == "allow_capture" || action == "defer_capture" {
					err = fmt.Errorf("自动采集状态已变化，请重新检测")
				} else {
					cancel()
					continue
				}
			}
			if err == nil && (action == "allow_capture" || action == "defer_capture") &&
				(target.Capture == nil || target.Capture.ReviewSHA != reviewedSHA) {
				err = fmt.Errorf("接入配置已变化，请重新检测后再操作")
			}
			o := generationUIOperation{}
			rejected := false
			if err == nil {
				o = generationUIOperation{Operation: integrationOperation(), Kind: "connection_" + action, Profile: id}
				payload := map[string]any{"expected_revision": current.Revision, "operation_id": o.Operation}
				if action == "activate" {
					if target.Preview == nil || target.Status != "prepared" {
						cancel()
						continue
					}
					if reviewedSHA != "" && target.Preview.ProposedSHA != reviewedSHA {
						cancel()
						a.dispatch(func() { s.ItemMessages[id] = formatControlConflictMessage("reviewed_preview_required", "pre_mutation") })
						continue
					}
					payload["proposed_sha256"] = target.Preview.ProposedSHA
				}
				if action == "allow_capture" || action == "defer_capture" {
					payload["proposed_sha256"] = reviewedSHA
				}
				if action != "review" {
					var updatedPending []generationUIOperation
					updatedPending, err = recordGenerationOperationAt(opsDir, o)
					if err == nil {
						a.dispatch(func() { s.PendingOperations = updatedPending })
					}
				}
				var result struct {
					Revision   int64           `json:"revision"`
					Connection AgentConnection `json:"connection"`
				}
				if err == nil {
					err = client.request(ctx, "POST", connectionActionPath(id, action), payload, &result)
					if action != "review" {
						rejected = client.confirmedConnectionRejection(ctx, o, err)
					}
					if err == nil && result.Connection.ID != id {
						err = fmt.Errorf("Agent 原操作回执未确认，请核对")
					}
				}
			}
			var directory ConnectionsDirectory
			readErr := client.request(ctx, "GET", "/v1/connections", nil, &directory)
			cancel()
			a.dispatch(func() {
				if readErr == nil {
					a.acceptConnectionsDirectory(directory)
				}
				if err != nil {
					if rejected {
						a.finishGenerationOperation(o.Operation)
					}
					s.ItemMessages[id] = ControlUserError(err)
				} else {
					if action != "review" {
						a.finishGenerationOperation(o.Operation)
					}
					s.ItemMessages[id] = ""
					if action == "activate" {
						delete(s.Selected, id)
					}
					if action == "allow_capture" || action == "defer_capture" {
						delete(s.CaptureReview, id)
					}
				}
			})
		}
		a.dispatch(func() {
			s.Busy, s.BatchStop = false, nil
			a.RefreshProjectDirectory()
			a.preloadPinnedConnectionPreviews()
		})
	}()
}

func (a *Controller) preloadPinnedConnectionPreviews() {
	s, wizard := &a.integrations, &a.environment
	if !a.initialSetup || wizard.InitialStep != 3 || !wizard.RuntimeStarted || wizard.staleRuntimeOwner() ||
		!s.Loaded || s.Loading || s.Busy || !a.canDispatch() || len(s.PinnedAgentKinds) == 0 {
		return
	}
	if _, ok := a.accessClient(); !ok {
		return
	}
	if wizard.pinnedPreviewRequested == nil {
		wizard.pinnedPreviewRequested = make(map[string]pinnedPreviewVersion)
	}
	var ids []string
	for _, row := range s.Connections.Connections {
		if row.ID == "" || !slices.Contains(s.PinnedAgentKinds, row.Kind) {
			continue
		}
		version := pinnedPreviewVersion{status: row.Status, revision: s.Connections.Revision}
		if previous, ok := wizard.pinnedPreviewRequested[row.ID]; !ok || previous != version {
			wizard.pinnedPreviewRequested[row.ID] = version
			ids = append(ids, row.ID)
		}
	}
	a.preloadConnectionPreviews(ids)
}

func (a *Controller) preloadConnectionPreviews(ids []string) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() || len(ids) == 0 {
		return
	}
	ids = append([]string(nil), ids...)
	s.Busy, s.Error, s.Message = true, "", ""
	for _, id := range ids {
		delete(s.ConnectionPreviews, id)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		previews := make(map[string]controlplane.ConnectionPreview, len(ids))
		var firstErr error
		for _, id := range ids {
			var preview controlplane.ConnectionPreview
			err := client.request(ctx, http.MethodGet, connectionActionPath(id, "preview"), nil, &preview)
			if err == nil && preview.InstanceID != id {
				err = fmt.Errorf("接入预览未确认，请重新预览")
			}
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			previews[id] = preview
		}
		a.dispatch(func() {
			s.Busy = false
			if s.ConnectionPreviews == nil {
				s.ConnectionPreviews = make(map[string]controlplane.ConnectionPreview)
			}
			for id, preview := range previews {
				s.ConnectionPreviews[id] = preview
			}
			s.Error = ControlUserError(firstErr)
		})
	}()
}

func previewEligibleForConfirm(preview controlplane.ConnectionPreview) bool {
	return preview.Status == "not_connected" || preview.Status == "prepared" || preview.Status == "staging_not_complete"
}

func (a *Controller) confirmPrepareAndActivateConnection(id, previewSHA string) {
	s := &a.integrations
	preview, present := s.ConnectionPreviews[id]
	if !present || !previewEligibleForConfirm(preview) || !preview.OK || preview.NeedsHookRepair ||
		preview.InstanceID != id || preview.EffectiveProposedSHA() != previewSHA || s.pendingConnection(id) != nil {
		return
	}
	a.startReviewedConnectionMutation(preview, false)
}

func (a *Controller) startReviewedConnectionMutation(preview controlplane.ConnectionPreview, refresh bool) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	if refresh {
		a.onboardingConnection.Writing = preview.InstanceID
	} else {
		delete(s.ConnectionPreviews, preview.InstanceID)
	}
	s.Busy, s.Error, s.Message = true, "", ""
	root := a.generationOperationsDir()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		var checked *controlplane.ConnectionPreview
		if refresh {
			current, err := refreshReviewedOnboardingPreview(ctx, client, preview)
			if current.InstanceID == preview.InstanceID {
				checked = &current
			}
			if err != nil {
				a.updateConnectionMutation(client, root, "", "", checked, err)
				return
			}
			preview = current
		}
		nextPreviewID, latest, err := applyReviewedConnection(ctx, client, root, preview)
		if latest == nil {
			latest = checked
		}
		a.updateConnectionMutation(client, root, "", nextPreviewID, latest, err)
	}()
}

func applyReviewedConnection(ctx context.Context, client ProjectControlClient, root string, preview controlplane.ConnectionPreview) (string, *controlplane.ConnectionPreview, error) {
	id, previewSHA := preview.InstanceID, preview.EffectiveProposedSHA()
	type actionResult struct {
		Revision   int64           `json:"revision"`
		Connection AgentConnection `json:"connection"`
	}
	run := func(action string, revision int64, sha string) (actionResult, error) {
		o := generationUIOperation{Operation: integrationOperation(), Kind: "connection_" + action, Profile: id, Revision: revision}
		var result actionResult
		if _, err := recordGenerationOperationAt(root, o); err != nil {
			return result, err
		}
		payload := map[string]any{"operation_id": o.Operation, "expected_revision": revision}
		if action == "activate" {
			payload["proposed_sha256"] = sha
		}
		err := client.request(ctx, http.MethodPost, connectionActionPath(id, action), payload, &result)
		complete := err == nil && result.Connection.ID == id
		if complete || client.confirmedConnectionRejection(ctx, o, err) {
			if finishErr := controlplane.FinishUIOperation(root, o.Operation); finishErr != nil {
				return result, fmt.Errorf("原回执已确认，但操作记录尚未清理，请重新核对")
			}
		} else if err == nil {
			err = fmt.Errorf("Agent 原操作回执未确认，请核对")
		}
		return result, err
	}
	var err error
	var nextPreviewID string
	var refreshedPreview *controlplane.ConnectionPreview
	if preview.Status == "prepared" {
		if previewSHA == "" {
			err = fmt.Errorf("接入预览缺少确认信息，请重新预览")
		} else {
			_, err = run("activate", preview.Revision, previewSHA)
		}
	} else {
		var prepared actionResult
		prepared, err = run("prepare", preview.Revision, "")
		if err == nil {
			switch {
			case previewSHA == "" || preview.Kind == "opencode":
				nextPreviewID = id
			case prepared.Connection.Status != "prepared" || prepared.Connection.Preview == nil || prepared.Connection.Preview.ProposedSHA != previewSHA ||
				prepared.Connection.Preview.BaselineSHA256 != preview.BaselineSHA256:
				if refreshed, readErr := client.controlPlaneClient().PreviewConnection(ctx, id); readErr == nil && refreshed.InstanceID == id {
					refreshedPreview = &refreshed
				}
				err = fmt.Errorf("准备后的接入配置或宿主文件已变化，请重新确认连接")
			default:
				_, err = run("activate", prepared.Revision, previewSHA)
			}
		}
	}
	return nextPreviewID, refreshedPreview, err
}

func (a *Controller) updateConnectionMutation(client ProjectControlClient, root, message, nextPreviewID string, refreshedPreview *controlplane.ConnectionPreview, mutationErr error) {
	pending, journalErr := loadGenerationOperationsFromDir(root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var directory ConnectionsDirectory
	readErr := client.request(ctx, http.MethodGet, "/v1/connections", nil, &directory)
	a.dispatch(func() {
		s := &a.integrations
		s.Busy, a.onboardingConnection.Writing, s.Message = false, "", message
		if refreshedPreview != nil {
			if s.ConnectionPreviews == nil {
				s.ConnectionPreviews = make(map[string]controlplane.ConnectionPreview)
			}
			s.ConnectionPreviews[refreshedPreview.InstanceID] = *refreshedPreview
		}
		s.ConnectionsError = ControlUserError(readErr)
		if readErr == nil {
			a.acceptConnectionsDirectory(directory)
		}
		if journalErr == nil {
			s.PendingOperations = pending
			s.Error = ControlUserError(mutationErr)
			if s.Error == "" {
				s.Error = ControlUserError(readErr)
			}
		} else {
			s.Error = "无法读取待核对操作，请重新检测连接"
		}
		a.RefreshProjectDirectory()
		if mutationErr == nil && readErr == nil && journalErr == nil {
			if nextPreviewID != "" {
				a.preloadConnectionPreviews([]string{nextPreviewID})
			} else {
				a.preloadPinnedConnectionPreviews()
			}
		}
	})
}

func (a *Controller) previewTraeHooksRepair(id string) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() || s.pendingConnection(id) != nil {
		return
	}
	if i := slices.IndexFunc(s.Connections.Connections, func(row AgentConnection) bool { return row.ID == id }); i >= 0 {
		if kind := s.Connections.Connections[i].Kind; kind != "" && kind != "trae_ide" {
			return
		}
	}
	s.clearTraeRepairPreview(id)
	s.Busy, s.Error, s.Message = true, "", ""
	revision := s.Connections.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var raw json.RawMessage
		var preview controlplane.TraeHooksRepairResult
		var fields struct {
			Revision *int64 `json:"revision"`
		}
		err := client.request(ctx, http.MethodPost, connectionActionPath(id, "repair-trae-hooks"), map[string]bool{"dry_run": true}, &raw)
		if err == nil && (json.Unmarshal(raw, &preview) != nil || json.Unmarshal(raw, &fields) != nil) {
			err = fmt.Errorf("TRAE Hooks 修复预览未确认，请重新检查")
		}
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				s.Error = ControlUserError(err)
				return
			}
			if s.TraeRepairPreview == nil {
				s.TraeRepairPreview = make(map[string]controlplane.TraeHooksRepairResult)
			}
			if s.TraeRepairHasRevision == nil {
				s.TraeRepairHasRevision = make(map[string]bool)
			}
			hasRevision := fields.Revision != nil
			if !hasRevision {
				preview.Revision = revision
			}
			s.TraeRepairPreview[id] = preview
			s.TraeRepairHasRevision[id] = hasRevision
		})
	}()
}

func (a *Controller) applyTraeHooksRepair(id string) {
	s := &a.integrations
	client, ok := a.accessClient()
	preview, present := s.TraeRepairPreview[id]
	if !ok || !present || !preview.Repairable || len(preview.Blockers) != 0 || preview.ReviewedSHA == "" ||
		s.Busy || s.Loading || !a.canDispatch() || s.pendingConnection(id) != nil {
		return
	}
	if !s.TraeRepairHasRevision[id] {
		preview.Revision = s.Connections.Revision
	}
	s.clearTraeRepairPreview(id)
	s.Busy, s.Error, s.Message = true, "", ""
	root := a.generationOperationsDir()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		o := generationUIOperation{Operation: integrationOperation(), Kind: "connection_repair_trae_hooks", Profile: id, Revision: preview.Revision}
		_, err := recordGenerationOperationAt(root, o)
		message := ""
		if err == nil {
			var result controlplane.TraeHooksRepairResult
			payload := map[string]any{"expected_revision": preview.Revision, "operation_id": o.Operation, "reviewed_sha": preview.ReviewedSHA}
			err = client.request(ctx, http.MethodPost, connectionActionPath(id, "repair-trae-hooks"), payload, &result)
			repaired := err == nil && result.Repaired && result.OperationID == o.Operation &&
				(result.Connection == nil || result.Connection.ID == id)
			if repaired || client.confirmedConnectionRejection(ctx, o, err) {
				if finishErr := controlplane.FinishUIOperation(root, o.Operation); finishErr != nil {
					err = fmt.Errorf("修复回执已确认，但操作记录尚未清理，请重新核对")
				}
			} else if err == nil {
				err = fmt.Errorf("TRAE Hooks 修复回执未确认，请核对原操作")
			}
			if repaired && err == nil {
				message = "TRAE Hooks 已修复，原配置已备份。"
			}
		}
		a.updateConnectionMutation(client, root, message, "", nil, err)
	}()
}

func normalizeConnectionAction(action string) string {
	action = strings.TrimSpace(action)
	if action == "repair_trae_hooks" {
		return "repair-trae-hooks"
	}
	return action
}

func connectionReceiptMatches(o generationUIOperation, receipt controlplane.ConnectionOperationReceipt) bool {
	wantAction := normalizeConnectionAction(controlplane.UIOperation(o).ConnectionAction())
	action := normalizeConnectionAction(receipt.Action)
	if receipt.Recorded {
		return receipt.OperationID != "" && receipt.OperationID == o.Operation &&
			receipt.InstanceID != "" && receipt.InstanceID == o.Profile &&
			(wantAction == "" || action == wantAction)
	}
	return (receipt.OperationID == "" || receipt.OperationID == o.Operation) &&
		(receipt.InstanceID == "" || receipt.InstanceID == o.Profile) &&
		(receipt.Action == "" || action == wantAction)
}

type reconcilePreviewTransport struct {
	http.RoundTripper
	body bytes.Buffer
}

func (t *reconcilePreviewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && resp.Body != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, &t.body), resp.Body}
	}
	return resp, err
}

func previewPendingConnection(ctx context.Context, cp *controlplane.Client, o generationUIOperation) (controlplane.ConnectionOperationReceipt, bool, error) {
	client := controlplane.NewLoopbackHTTPClient(cp.HTTP, cp.Config.Timeout)
	capture := &reconcilePreviewTransport{RoundTripper: client.Transport}
	client.Transport = capture
	previewClient := *cp
	previewClient.HTTP = client
	preview, err := previewClient.PreviewReconcilePendingOperationFor(ctx, o.Operation, o.Profile, controlplane.UIOperation(o).ConnectionAction())
	if err != nil {
		return preview, false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(capture.body.Bytes(), &fields); err != nil {
		return preview, false, err
	}
	_, hasRevision := fields["revision"]
	return preview, hasRevision, nil
}

func (c ProjectControlClient) confirmedConnectionRejection(ctx context.Context, o generationUIOperation, err error) bool {
	var response *ControlResponseError
	if !errors.As(err, &response) || response.Status != http.StatusConflict || response.Phase != "pre_mutation" {
		return false
	}
	var receipt controlplane.ConnectionOperationReceipt
	return c.request(ctx, http.MethodGet, connectionOperationPath(o.Operation), nil, &receipt) == nil &&
		connectionReceiptMatches(o, receipt) && receipt.Recorded && receipt.Status == "complete" && receipt.Outcome == "rejected"
}

func canSafelyUnlockPreview(p controlplane.ConnectionOperationReceipt) bool {
	return (p.Recorded || p.Status == "unrecorded") && p.Reconcilable && p.Phase != "post_mutation"
}

func (a *Controller) reviewConnectionOperation(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() || !o.IsConnection() || !o.Valid() {
		return
	}
	s.Busy, s.Error, s.Message = true, "", ""
	s.clearPendingReconcile(o.Operation)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cp := client.controlPlaneClient()
		receipt, err := cp.ConnectionOperation(ctx, o.Operation)
		var preview controlplane.ConnectionOperationReceipt
		complete := err == nil && receipt.Recorded && receipt.Status == "complete" &&
			connectionReceiptMatches(o, receipt) &&
			(receipt.Outcome == "rejected" || receipt.Result == nil || receipt.Result.Connection.ID == "" || receipt.Result.Connection.ID == o.Profile)
		var previewErr error
		var hasRevision bool
		if err == nil && !complete && (!receipt.Recorded || receipt.Status != "complete") && connectionReceiptMatches(o, receipt) {
			preview, hasRevision, previewErr = previewPendingConnection(ctx, cp, o)
		}
		if !connectionReceiptMatches(o, receipt) || !connectionReceiptMatches(o, preview) || previewErr != nil || preview.Status == "" && !preview.Recorded {
			preview, hasRevision = controlplane.ConnectionOperationReceipt{}, false
			if receipt.Recorded && connectionReceiptMatches(o, receipt) {
				preview = receipt
				preview.Reconcilable = false
			}
		}
		if receipt.Recorded && connectionReceiptMatches(o, receipt) {
			preview.Recorded = true
			if receipt.Phase == "post_mutation" {
				preview.Phase = receipt.Phase
			}
			if receipt.Status == "unknown" {
				preview.Status = receipt.Status
			}
		}
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				s.Error = "无法读取 Agent 原操作回执，请重新核对。"
				return
			}
			if complete {
				message := "Agent 原操作回执已核对。"
				if receipt.Outcome == "rejected" {
					message = "原接入操作已确认拒绝。" + formatControlConflictMessage(receipt.ErrorCode, receipt.Phase)
				}
				a.finishPendingConnection(o.Operation, message)
				return
			}
			if s.PendingReconcile == nil {
				s.PendingReconcile = make(map[string]controlplane.ConnectionOperationReceipt)
			}
			if s.PendingReconcileHasRevision == nil {
				s.PendingReconcileHasRevision = make(map[string]bool)
			}
			s.PendingReconcile[o.Operation] = preview
			s.PendingReconcileHasRevision[o.Operation] = hasRevision
			if canSafelyUnlockPreview(preview) {
				s.Message = "已核对该待确认操作：服务端确认未写入宿主文件，可点击「安全解锁」解除锁定。"
			} else {
				s.Message = "该操作存在写入歧义或状态未确认，已保留原记录，请人工核对或交给 Agent 排障。"
				if previewErr != nil {
					s.Error = ControlUserError(previewErr)
				}
			}
		})
	}()
}

func (a *Controller) reconcilePendingConnectionOperation(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	preview, pending := s.PendingReconcile[o.Operation], s.pendingConnection(o.Profile)
	if !ok || s.Busy || s.Loading || !a.canDispatch() || pending == nil || *pending != o ||
		!o.Valid() || !canSafelyUnlockPreview(preview) {
		return
	}
	s.Busy, s.Error, s.Message = true, "", ""
	revision := preview.Revision
	if !s.PendingReconcileHasRevision[o.Operation] {
		revision = s.Connections.Revision
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		receipt, err := client.controlPlaneClient().ReconcilePendingOperationFor(ctx, o.Operation, revision, o.Profile, controlplane.UIOperation(o).ConnectionAction())
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				s.clearPendingReconcile(o.Operation)
				if IsControlErrorCode(err, http.StatusConflict, ambiguousConnectionOperation) {
					s.PendingReconcile[o.Operation] = controlplane.ConnectionOperationReceipt{}
				}
				s.Error = ControlUserError(err)
				return
			}
			if !connectionReceiptMatches(o, receipt) || !receipt.Recorded || !(receipt.Reconciled || receipt.SafeToUnlock || receipt.AlreadyComplete ||
				(receipt.Status == "complete" && receipt.Outcome == "rejected")) {
				s.PendingReconcile[o.Operation] = controlplane.ConnectionOperationReceipt{}
				delete(s.PendingReconcileHasRevision, o.Operation)
				s.Error = "解锁回执尚未确认，已保留原记录，请重新核对。"
				return
			}
			a.finishPendingConnection(o.Operation, "已安全解锁该连接操作。")
		})
	}()
}

func (a *Controller) reviewHostStateForPendingOperation(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() || !o.IsConnection() || !o.Valid() {
		return
	}
	s.Busy, s.Error, s.Message = true, "", ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cp := client.controlPlaneClient()
		var directory ConnectionsDirectory
		reviewErr := client.request(ctx, http.MethodGet, "/v1/connections", nil, &directory)
		if reviewErr == nil {
			_, reviewErr = cp.ReviewConnection(ctx, o.Profile, directory.Revision, integrationOperation())
		}
		var receipt controlplane.ConnectionOperationReceipt
		receiptRead := false
		if reviewErr == nil {
			var err error
			receipt, err = cp.ConnectionOperation(ctx, o.Operation)
			receiptRead = err == nil && connectionReceiptMatches(o, receipt)
		}
		terminal := receiptRead && receipt.Recorded &&
			(receipt.Status == "complete" || receipt.Reconciled || receipt.AlreadyComplete || receipt.SafeToUnlock)
		var refreshErr error
		if !terminal {
			refreshErr = client.request(ctx, http.MethodGet, "/v1/connections", nil, &directory)
		}
		a.dispatch(func() {
			s.Busy = false
			if terminal {
				a.finishPendingConnection(o.Operation, "已核对连接状态并确认原操作回执。")
				return
			}
			if refreshErr == nil {
				a.acceptConnectionsDirectory(directory)
				s.ConnectionsLoaded = true
			}
			s.ConnectionsError = ControlUserError(refreshErr)
			if receiptRead {
				if s.PendingReconcile == nil {
					s.PendingReconcile = make(map[string]controlplane.ConnectionOperationReceipt)
				}
				receipt.Reconcilable = false
				s.PendingReconcile[o.Operation] = receipt
				delete(s.PendingReconcileHasRevision, o.Operation)
			}
			if reviewErr != nil {
				s.Error = "无法核对连接状态，原操作仍待确认。" + ControlUserError(reviewErr)
			} else {
				s.Message = "已核对连接状态，原操作回执仍待确认，请重新核对。"
			}
		})
	}()
}

func (a *Controller) finishPendingConnection(operation, message string) {
	if a.finishGenerationOperation(operation) {
		s := &a.integrations
		s.clearPendingReconcile(operation)
		s.Message = message
		a.RefreshIntegrations()
	}
}

// --- Agent Takeover Prompts ---

const agentSetupPrompt = `请帮我在这台 Mac 上配好 Memlane，让我能用已有的记忆库，记录我选中的 Agent 的对话，并按我的选择开启记忆提炼。请在这次会话里直接操作，先检查现状，已完成的步骤直接复用。

先找到本机的 Memlane.app，运行它的 doctor --json。默认命令是 "/Applications/Memlane.app/Contents/MacOS/Memlane" doctor --json。

环境与服务。 先看本地服务是否健康。网关和原生记忆引擎都已就绪，就直接检查 Agent 连接。服务正在启动就等待，已停止就运行 Memlane 的 start --json，再检查网关和引擎。Memlane 已内置 Go 原生记忆引擎，无需安装 Python 或 uv；若诊断报告随包运行资源缺失或进程锁异常，请先检查 /Applications/Memlane.app 安装包是否完整并按 doctor 的 next_actions 处理。

连接 Agent 和配置提炼。 用 Memlane 发现本机支持的 Agent、现有连接和可用模型。用 generation --json 查看提炼模型。沿用我已选的配置。需要选择时，把「记录哪些 Agent 的对话」和「是否启用提炼、用哪个模型」放在一起问。说明各模型使用已有账号额度、按 API 计费，还是消耗本机算力。我可以稍后配置提炼。

只接入我选中的 Agent。已有正确的 Hook 或扩展就跳过写入。缺少时，通过 Memlane 的 connect 预览并应用改动，保留已有配置和第三方 Hook。遇到冲突或需要手工修改时，先告诉我具体会改哪一项，等我确认。新选的提炼模型先用无敏感内容的样例验证，通过后启用。验证失败时保留当前模型。

验收。 已有有效采集回执的宿主直接标为“已连接”。新接入的宿主如果支持独立新会话，就发一条无敏感测试消息并核对回执。如果需要我信任 Hook、重启宿主或新开会话，就标为“已配置，待验证”，告诉我去哪个应用里做什么。

最后简短列出环境检查结果、服务是否就绪、每个所选 Agent 的连接状态，以及当前启用的提炼模型。某一步卡住时，继续完成其他独立步骤，再报告具体错误和我需要做的下一步。全程保留已有记忆库。使用 Memlane 提供的诊断和认证能力，不读取或展示密钥、令牌和真实对话正文。`

func agentTakeoverBeta2RescuePrompt() string {
	return `帮我安全升级或恢复本机 Memlane（保留原记忆库，零手工删文件）：
【本次要更新/安装】：仅使用已替换的新版 /Applications/Memlane.app、刷新内嵌运行资源 runtime-<新hash> 与方案 C 宿主 Hook。
【本次要安全清理】：仅通过内置命令清理已停用旧版 runtime-*，以及旧版 Memlane 宿主条目。
【严禁清理或修改】：个人记忆库（library-native/、library/、official-store/、memlane.sqlite3、memory.sqlite3）、migration-backup-* 备份、模型凭据与各宿主原有第三方插件/Hooks/MCP。
执行步骤：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --json
2. 严格按 blockers 与 next_actions 顺序，先运行对应 repair（如 repair upgrade / repair stale-daemon / repair trae-hooks）与 connect 的 --dry-run --json 给我确认（保留原记忆库、已下载组件和未知回执，严禁手工 rm、不手工改文件、不读凭据）；经我确认后带对应 reviewed-sha / owner-fingerprint 执行 --apply。
3. 完成后运行 /Applications/Memlane.app/Contents/MacOS/Memlane verify --stage setup --expect-runtime-current --json 复验；若返回退出码 11 或 40（需人工核对）或重试 3 次失败，立刻停止并把 human_steps 交给我处理。`
}

func agentTakeoverConnectionTroubleshootPrompt(kind string) string {
	if takeoverAgentName(kind) == "" {
		kind = "<kind>"
	}
	return `帮我排查 Memlane 与本机 Coding Agent 的连接或自动采集问题：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --include-logs --json
2. 仅通过 next_actions 中的 connect / repair 命令先预览、经我确认再 --apply，不手工编辑宿主配置文件或读取凭据。
3. 完成后运行 verify --stage connection --agent ` + kind + ` --json 核验，若返回退出码 11 请把重启宿主/开启全局 Hooks/新会话验证步骤交给我。`
}

func agentTakeoverInstallCLIPrompt(hostName string) string {
	hostName = strings.TrimSpace(hostName)
	if hostName == "" {
		hostName = "当前 Agent"
	}
	return "我正在使用 " + hostName + "。可以帮我检查本机是否已有 Codex CLI 或 TRAE CLI 吗？Memlane 需要一个可用的 CLI，把会话整理成记忆。如果需要安装，请先提供官方安装来源和预计改动，等我确认后再执行。请勿读取或输出密钥。安装后告诉我如何在 Memlane 中重新检测并完成提炼设置。"
}

func takeoverAgentName(kind string) string {
	switch kind {
	case "trae_ide", "codex", "pi", "antigravity", "traex", "claude_code", "cursor", "opencode":
		return connectionName(kind)
	}
	return ""
}
