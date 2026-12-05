package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	agentReceiptCheckError          = "接入状态暂时无法核对，保留上次结果。"
	ambiguousConnectionOperation    = "connection_operation_ambiguous_requires_review"
	hookCommandCopyFeedbackDuration = 3 * time.Second
)

var (
	loadAgentVersionsFn = loadAgentVersions
	agentVersionPattern = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?\b`)
)

type (
	ConnectionCapability = controlplane.ConnectionCapability
	AgentHookError       = controlplane.AgentHookError
	AgentCaptureState    = controlplane.AgentCaptureState
	AgentEnvironment     = controlplane.AgentEnvironment
	AgentConnection      = controlplane.AgentConnection
	ConnectionsDirectory = controlplane.ConnectionsDirectory
)

type IntegrationState struct {
	HostVersions                                                                                                map[string]string
	HandoffOpen, HandoffLoading, HandoffReady                                                                   bool
	HandoffRef                                                                                                  *GenerationRef
	HandoffOperation                                                                                            string
	HandoffRequest                                                                                              uint64
	Handoff                                                                                                     GenerationHandoffDirectory
	PendingOperations                                                                                           []generationUIOperation
	Connections                                                                                                 ConnectionsDirectory
	Generation                                                                                                  GenerationDirectory
	ShowUnavailable, ConnectionBulk                                                                             bool
	EnvironmentOpen, CaptureHelpCollapsed                                                                       map[string]bool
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
	Editor, DeleteOpen                                                                                          bool
	DeleteProfile                                                                                               *GenerationRef
	DeleteError                                                                                                 string
	ProfileID, ProviderLabel, DraftMode, BridgeKind, BridgeProvider, Model, Endpoint, APIKey, CredentialVersion string
	GenerationDrafts                                                                                            map[string]generationEditorDraft
	GenerationModeSelection                                                                                     map[string]string
	GenerationDraftMode, AgentModelMode, ReasoningEffort                                                        string
	AgentChoiceID, ProviderChoiceID                                                                             string
	AgentModelPicker                                                                                            agentModelPicker
	GenerationAgentApply, GenerationProviderDialog                                                              bool
	MaxConcurrentRequests                                                                                       *int
	Temperature, MaxOutputTokens                                                                                string
	CredentialConfigured                                                                                        bool
	Saved                                                                                                       *GenerationRef
	SavedSignature, SaveOperation, ValidationOperation, NextOperation                                           string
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

func (s *IntegrationState) clearPendingReconcile(op string) {
	delete(s.PendingReconcile, op)
	delete(s.PendingReconcileHasRevision, op)
}

func (s *IntegrationState) clearTraeRepairPreview(id string) {
	delete(s.TraeRepairPreview, id)
	delete(s.TraeRepairHasRevision, id)
}

func integrationOperation() string { return controlplane.NewUIOperationID() }
func connectionOperationPath(op string) string {
	return "/api/connections/operations/" + url.PathEscape(op)
}
func connectionActionPath(id, a string) string {
	return "/api/connections/" + url.PathEscape(id) + "/" + a
}

var connectionDisplayNames = map[string]string{
	"antigravity": "Gemini App", "codex": "Codex", "pi": "pi", "traex": "TRAE CLI",
	"trae_ide": "TRAE CN", "trae-ide": "TRAE CN", "claude_code": "Claude Code", "cursor": "Cursor", "opencode": "OpenCode",
}

func connectionName(kind string) string { return firstNonEmptyText(connectionDisplayNames[kind], kind) }

func isBetaSupportedAgentKind(kind string) bool {
	return slices.Contains([]string{"codex", "antigravity", "pi", "traex", "trae_ide"}, kind)
}

var reviewConnectionStatuses = []string{"requires_review", "activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed"}
var activeConnectionStatuses = append([]string{"configured_pending_new_session", "prepared"}, reviewConnectionStatuses...)

func connectionNeedsReview(row AgentConnection) bool {
	return slices.Contains(reviewConnectionStatuses, row.Status)
}

func isAgentVisibleInBeta(row AgentConnection, pending *generationUIOperation) bool {
	return isBetaSupportedAgentKind(row.Kind) || pending != nil || slices.Contains(activeConnectionStatuses, row.Status)
}

func connectionUnavailable(row AgentConnection) bool {
	if needsHookRepair(row) || needsHookTrust(row) || slices.Contains(activeConnectionStatuses, row.Status) {
		return false
	}
	return row.Status == "integration_pending" || row.Status == "component_unavailable" || !row.Detected
}

var captureStatusLabels = map[string]string{
	"needs_hook_trust": "待信任 Hooks", "needs_permission": "需要允许自动采集", "deferred": "自动采集未开启",
	"waiting_session": "等待新会话验证", "waiting_message": "等待消息采集", "healthy": "自动采集正常",
	"check_failed": "采集状态读取失败", "project_disabled": "项目未开启自动采集",
	"project_write_denied": "Agent 无项目写入权限", "project_pending": "项目设置待确认",
}

var connectionStatusLabels = map[string]string{
	"registered": "已登记", "verification_environment": "需要更换配置目录", "environment_ambiguous": "请选择配置目录",
	"environment_missing": "配置目录不可用", "environment_unavailable": "配置目录不可用",
	"environment_receipt_unconfirmed": "配置目录待核对", "staging_not_complete": "上次准备未完成", "prepared": "等待确认",
}

func connectionStatus(row AgentConnection) string {
	switch {
	case needsHookTrust(row):
		return "待信任 Hooks"
	case needsHookRepair(row):
		return "Hooks 需修复"
	case row.Capture != nil && row.Capture.State == "awaiting_generation_activation":
		return "等待启用提炼后验证保存"
	case captureConnection(row):
		if row.Capture == nil {
			return "等待采集验证"
		}
		return firstNonEmptyText(captureStatusLabels[row.Capture.State], "正在检查自动采集…")
	}
	if label, ok := connectionStatusLabels[row.Status]; ok {
		return label
	}
	switch row.Status {
	case "component_unavailable":
		return ternary(row.Detected, "暂时无法连接", "未安装")
	case "integration_pending":
		return ternary(row.Detected, "暂不支持连接", "未安装 · 暂不支持连接")
	case "configured_pending_new_session":
		if row.NewSessions > 0 {
			return "已连接"
		}
		return ternary(row.ReceiptOverdue, "尚未确认连接", "等待新会话")
	}
	if connectionNeedsReview(row) {
		return ternary(row.Status == "requires_review" && row.ErrorCode == "host_executable_changed", "应用已更新，待核对", "连接结果待确认")
	}
	return ternary(row.Detected, "未连接", "未安装")
}

func isTraeIDEHookRepairErrorCode(code string) bool {
	return code == "trae_ide_hook_changed_requires_review" || code == "trae_ide_unsupported_hook_events"
}

func needsHookRepair(row AgentConnection) bool {
	return row.NeedsHookRepair || isTraeIDEHookRepairErrorCode(row.ErrorCode)
}

func needsHookTrust(row AgentConnection) bool {
	return (row.Capture == nil || row.Capture.Reason != "hook_binding_mismatch") &&
		(row.NeedsHookTrust || (row.Capture != nil && row.Capture.State == "needs_hook_trust"))
}

func hookTrustSummary(row AgentConnection) string {
	name := firstNonEmptyText(connectionName(row.Kind), "宿主 CLI")
	total := row.UntrustedHookCount + row.ModifiedHookCount + row.DisabledHookCount
	if total <= 0 {
		return name + " 中有 Memlane Hook 待信任，当前不会触发采集"
	}
	var parts []string
	for _, item := range []struct {
		n     int
		label string
	}{{row.UntrustedHookCount, "新增"}, {row.ModifiedHookCount, "已变更"}, {row.DisabledHookCount, "已禁用"}} {
		if item.n > 0 {
			parts = append(parts, fmt.Sprintf("%d 条%s", item.n, item.label))
		}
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
	switch {
	case row.RepairSummary != "":
		return row.RepairSummary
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
		return ternary(row.Status != "requires_review", "上一次连接操作结果尚未确认，请点击右侧「核对连接」。", "")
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
	if row.Capture != nil && slices.Contains([]string{
		"waiting_session", "waiting_message", "awaiting_generation_activation", "needs_permission",
		"needs_hook_trust", "check_failed", "project_disabled", "project_write_denied", "project_pending", "needs_hook_repair",
	}, row.Capture.State) {
		return true
	}
	if needsTraeIDEHooksRepair(row) || connectionNeedsReview(row) || row.Status == "environment_receipt_unconfirmed" || row.Status == "check_failed" {
		return true
	}
	return row.Status == "configured_pending_new_session" && (captureConnection(row) || row.NewSessions == 0)
}

var hookErrorReasonLabels = map[string]string{
	"dataset_write_denied": "当前 Agent 没有该项目的读写权限", "capture_paused": "当前 Agent 在该项目中的自动采集已暂停",
	"project_protected": "受保护项目禁止 Agent 采集", "dataset_read_denied": "当前 Agent 没有该项目的读取权限",
}

var hookErrorCodedLabels = map[string]string{
	"installation_not_activated": "插件尚未完成激活", "native_transcript_identity_required": "会话文件路径未通过校验",
	"existing_conversation_not_captured": "当前仍是安装前的旧会话（仅记录新会话）",
	"host_workspace_required":            "未收到当前项目工作目录", "project_policy_unconfirmed": "无法确认项目权限或控制服务未响应",
}

func hookErrorSummary(e *AgentHookError) string {
	if e == nil {
		return ""
	}
	switch {
	case e.Reason == "apply_patch_key_rule" || e.ErrorType == "apply_patch_key_rule":
		return "补丁路径命中 `*.key` 规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）"
	case e.Reason == "capture_rule_filtered" || e.ErrorType == "capture_rule_filtered":
		return "记录因采集规则保留在本机，可在项目的采集状态中查看原因"
	}
	if label, ok := hookErrorReasonLabels[e.Reason]; ok {
		return label
	}
	if label, ok := hookErrorCodedLabels[e.Reason]; ok {
		return label + "（" + e.Reason + "）"
	}
	return firstNonEmptyText(e.Reason, e.ErrorType)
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

func (a *Controller) RefreshIntegrations() { a.refreshIntegrations(true) }
func (a *Controller) RefreshConnections()  { a.refreshIntegrations(false) }

func (a *Controller) refreshIntegrations(includeGeneration bool) {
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
	a.goTimeout(25*time.Second, func(ctx context.Context) func() {
		pending, err := loadGenerationOperationsFromDir(opsDir)
		if err != nil {
			return func() {
				if request == s.Request {
					s.Loading, s.Error = false, "无法读取待核对操作，已停止发送新配置请求"
				}
			}
		}
		var connections ConnectionsDirectory
		var generation GenerationDirectory
		var connErr, genErr error
		var wg sync.WaitGroup
		if !config.GenerationSetupOnly {
			wg.Add(1)
			go func() {
				defer wg.Done()
				connErr = client.request(ctx, "GET", "/api/connections?force=1", nil, &connections)
			}()
		}
		if includeGeneration {
			wg.Add(1)
			go func() {
				defer wg.Done()
				genErr = client.request(ctx, "GET", "/api/generation", nil, &generation)
			}()
		}
		wg.Wait()
		connectionsLoaded := !config.GenerationSetupOnly && connErr == nil
		if connectionsLoaded {
			loadAgentVersionsFn(ctx, config, connections.Connections)
		}
		return func() {
			if request != s.Request {
				return
			}
			s.Loading = false
			if s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config ||
				a.config.GenerationSetupOnly != config.GenerationSetupOnly {
				return
			}
			s.PendingOperations, s.ConnectionsError = pending, ControlUserError(connErr)
			if includeGeneration {
				s.GenerationError = ControlUserError(genErr)
				s.Error = firstNonEmptyText(s.GenerationError, s.ConnectionsError)
				if genErr == nil {
					s.Generation, s.GenerationLoaded, s.Loaded = generation, true, true
					for _, op := range append([]generationUIOperation(nil), s.PendingOperations...) {
						if op.Kind == "validations" {
							if v, ok := generation.Validations[op.Operation]; ok && generationValidationCanFinish(v) {
								a.finishGenerationOperation(op.Operation)
							}
						}
					}
				}
			} else {
				s.Error = s.ConnectionsError
			}
			if connErr != nil {
				a.captureReadFailed()
			}
			if connectionsLoaded {
				a.acceptConnectionsDirectory(connections)
				s.ConnectionsLoaded, s.Loaded = true, true
				s.syncHostVersions(connections.Connections)
			}
			if (includeGeneration && genErr == nil) || connectionsLoaded {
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
		}
	})
}

func (s *IntegrationState) hasPendingAgentReceipts() bool {
	if !s.Loaded || s.Loading || s.Busy || s.ReceiptCheckLoading {
		return false
	}
	return slices.ContainsFunc(s.Connections.Connections, func(row AgentConnection) bool {
		return (captureConnection(row) && !captureVerifiedHealthy(row)) ||
			(row.Status == "configured_pending_new_session" && row.NewSessions == 0) ||
			row.Status == "environment_receipt_unconfirmed"
	})
}

func (a *Controller) refreshAgentReceiptsIfDue(now time.Time) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || a.windowIsHidden() || a.windowIsInactive() || !s.hasPendingAgentReceipts() || now.Before(s.NextReceiptCheck) || !a.canDispatch() {
		return
	}
	s.NextReceiptCheck, s.ReceiptCheckLoading = now.Add(10*time.Second), true
	request := s.Request
	a.goTimeout(15*time.Second, func(ctx context.Context) func() {
		result, err := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
		return func() {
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
		}
	})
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
	a.goTimeout(25*time.Second, func(ctx context.Context) func() {
		result, err := controlDo[ConnectionsDirectory](ctx, client, "POST", "/api/connections/environment", map[string]any{
			"expected_revision": revision, "kind": row.Kind, "profile": profile,
		})
		return func() {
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
		}
	})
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
		const bundle = "Applications/Gemini.app/Contents/Helpers/agy"
		for _, p := range []string{filepath.Join(home, bundle), "/" + bundle} {
			if home != "" && isExec(p) || p[0] == '/' && isExec(p) {
				return p
			}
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
		exe := config.AgentHosts[rows[n].Kind].Executable
		if rows[n].Kind == "trae_ide" {
			workers.Add(1)
			go func(n int, exe string) {
				defer workers.Done()
				if ctx.Err() == nil {
					if v := readTraeBundleVersion(exe); v != "" {
						rows[n].HostVersion = v
					}
				}
			}(n, exe)
			continue
		}
		if exe == "" && rows[n].Kind == "codex" {
			exe = config.CodexExecutable
		}
		if exe == "" {
			exe = resolveAgentExecutable(rows[n].Kind, agentExecutableNames(rows[n].Kind)...)
		}
		if exe == "" {
			continue
		}
		workers.Add(1)
		go func(n int, exe string) {
			defer workers.Done()
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(probe, exe, "--version")
			cmd.WaitDelay = 250 * time.Millisecond
			if output, err := cmd.Output(); err == nil && len(output) <= 4096 {
				if v := agentVersionPattern.FindString(strings.TrimSpace(string(output))); v != "" {
					rows[n].HostVersion = v
				}
			}
		}(n, exe)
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
	s.Busy, s.Error, s.Message, s.MessageScope = true, "", "", ""
	stop := &atomic.Bool{}
	s.BatchStop = stop
	if s.ItemMessages == nil {
		s.ItemMessages = map[string]string{}
	}
	opsDir := a.generationOperationsDir()
	go func() {
		for _, id := range eligible {
			if stop.Load() {
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			current, err := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
			var target *AgentConnection
			if idx := slices.IndexFunc(current.Connections, func(r AgentConnection) bool { return r.ID == id }); idx >= 0 {
				v := current.Connections[idx]
				target = &v
			}
			if err == nil && target == nil {
				err = fmt.Errorf("Agent 接入配置已变化，请重新读取")
			}
			isCapture := action == "allow_capture" || action == "defer_capture"
			if err == nil && !connectionActionAllowed(*target, action) {
				if isCapture {
					err = fmt.Errorf("自动采集状态已变化，请重新检测")
				} else {
					cancel()
					continue
				}
			}
			if err == nil && isCapture && (target.Capture == nil || target.Capture.ReviewSHA != reviewedSHA) {
				err = fmt.Errorf("接入配置已变化，请重新检测后再操作")
			}
			o, rejected := generationUIOperation{}, false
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
				if isCapture {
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
			directory, readErr := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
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
					if isCapture {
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
	var ids []string
	for _, row := range s.Connections.Connections {
		if row.ID == "" || !slices.Contains(s.PinnedAgentKinds, row.Kind) {
			continue
		}
		version := pinnedPreviewVersion{status: row.Status, revision: s.Connections.Revision}
		if previous, ok := wizard.pinnedPreviewRequested[row.ID]; !ok || previous != version {
			setMap(&wizard.pinnedPreviewRequested, row.ID, version)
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
	ids = slices.Clone(ids)
	s.Busy, s.Error, s.Message = true, "", ""
	for _, id := range ids {
		delete(s.ConnectionPreviews, id)
	}
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		previews := make(map[string]controlplane.ConnectionPreview, len(ids))
		var firstErr error
		for _, id := range ids {
			preview, err := controlDo[controlplane.ConnectionPreview](ctx, client, http.MethodGet, connectionActionPath(id, "preview"), nil)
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
		return func() {
			s.Busy = false
			for id, preview := range previews {
				setMap(&s.ConnectionPreviews, id, preview)
			}
			s.Error = ControlUserError(firstErr)
		}
	})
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
			if controlplane.FinishUIOperation(root, o.Operation) != nil {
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
		if prepared, err = run("prepare", preview.Revision, ""); err == nil {
			switch {
			case previewSHA == "" || preview.Kind == "opencode":
				nextPreviewID = id
			case prepared.Connection.Status != "prepared" || prepared.Connection.Preview == nil || prepared.Connection.Preview.ProposedSHA != previewSHA ||
				prepared.Connection.Preview.BaselineSHA256 != preview.BaselineSHA256:
				if refreshed, readErr := client.previewConnection(ctx, id); readErr == nil && refreshed.InstanceID == id {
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
	var directory ConnectionsDirectory
	readErr := client.requestWithTimeout(20*time.Second, http.MethodGet, "/api/connections", nil, &directory)
	a.dispatch(func() {
		s := &a.integrations
		s.Busy, a.onboardingConnection.Writing, s.Message = false, "", message
		if refreshedPreview != nil {
			setMap(&s.ConnectionPreviews, refreshedPreview.InstanceID, *refreshedPreview)
		}
		s.ConnectionsError = ControlUserError(readErr)
		if readErr == nil {
			a.acceptConnectionsDirectory(directory)
		}
		if journalErr == nil {
			s.PendingOperations, s.Error = pending, firstNonEmptyText(ControlUserError(mutationErr), ControlUserError(readErr))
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
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		raw, err := controlDo[json.RawMessage](ctx, client, http.MethodPost, connectionActionPath(id, "repair-trae-hooks"), map[string]bool{"dry_run": true})
		var preview controlplane.TraeHooksRepairResult
		var fields struct {
			Revision *int64 `json:"revision"`
		}
		if err == nil && (json.Unmarshal(raw, &preview) != nil || json.Unmarshal(raw, &fields) != nil) {
			err = fmt.Errorf("TRAE Hooks 修复预览未确认，请重新检查")
		}
		return func() {
			s.Busy = false
			if err != nil {
				s.Error = ControlUserError(err)
				return
			}
			hasRevision := fields.Revision != nil
			if !hasRevision {
				preview.Revision = revision
			}
			setMap(&s.TraeRepairPreview, id, preview)
			setMap(&s.TraeRepairHasRevision, id, hasRevision)
		}
	})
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
			payload := map[string]any{"expected_revision": preview.Revision, "operation_id": o.Operation, "reviewed_sha": preview.ReviewedSHA}
			result, reqErr := controlDo[controlplane.TraeHooksRepairResult](ctx, client, http.MethodPost, connectionActionPath(id, "repair-trae-hooks"), payload)
			err = reqErr
			repaired := err == nil && result.Repaired && result.OperationID == o.Operation && (result.Connection == nil || result.Connection.ID == id)
			if repaired || client.confirmedConnectionRejection(ctx, o, err) {
				if controlplane.FinishUIOperation(root, o.Operation) != nil {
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
	return ternary(action == "repair_trae_hooks", "repair-trae-hooks", action)
}

func connectionReceiptMatches(o generationUIOperation, receipt controlplane.ConnectionOperationReceipt) bool {
	wantAction, action := normalizeConnectionAction(controlplane.UIOperation(o).ConnectionAction()), normalizeConnectionAction(receipt.Action)
	if receipt.Recorded {
		return receipt.OperationID == o.Operation && receipt.OperationID != "" &&
			receipt.InstanceID == o.Profile && receipt.InstanceID != "" && (wantAction == "" || action == wantAction)
	}
	return (receipt.OperationID == "" || receipt.OperationID == o.Operation) &&
		(receipt.InstanceID == "" || receipt.InstanceID == o.Profile) && (receipt.Action == "" || action == wantAction)
}

func (c ProjectControlClient) previewConnection(ctx context.Context, id string) (controlplane.ConnectionPreview, error) {
	return controlDo[controlplane.ConnectionPreview](ctx, c, http.MethodGet, connectionActionPath(id, "preview"), nil)
}

func (c ProjectControlClient) connectionOperation(ctx context.Context, op string) (controlplane.ConnectionOperationReceipt, error) {
	return controlDo[controlplane.ConnectionOperationReceipt](ctx, c, http.MethodGet, connectionOperationPath(op), nil)
}

func (c ProjectControlClient) reviewConnection(ctx context.Context, id string, expectedRevision int64, operationID string) (ConnectionsDirectory, error) {
	return controlDo[ConnectionsDirectory](ctx, c, http.MethodPost, connectionActionPath(id, "review"), map[string]any{
		"expected_revision": expectedRevision, "operation_id": operationID,
	})
}

func (c ProjectControlClient) reconcilePendingOperationFor(ctx context.Context, operationID string, expectedRevision int64, instanceID, action string) (controlplane.ConnectionOperationReceipt, error) {
	if expectedRevision < 0 {
		return controlplane.ConnectionOperationReceipt{}, errors.New("expected_revision must be non-negative")
	}
	input := map[string]any{"expected_revision": expectedRevision}
	if instanceID != "" {
		input["instance_id"] = instanceID
	}
	if action != "" {
		input["action"] = action
	}
	return controlDo[controlplane.ConnectionOperationReceipt](ctx, c, http.MethodPost, connectionOperationPath(operationID)+"/reconcile", input)
}

func previewPendingConnection(ctx context.Context, client ProjectControlClient, o generationUIOperation) (controlplane.ConnectionOperationReceipt, bool, error) {
	input := map[string]any{"dry_run": true}
	if o.Profile != "" {
		input["instance_id"] = o.Profile
	}
	if action := controlplane.UIOperation(o).ConnectionAction(); action != "" {
		input["action"] = action
	}
	var raw json.RawMessage
	if err := client.request(ctx, http.MethodPost, connectionOperationPath(o.Operation)+"/reconcile", input, &raw); err != nil {
		return controlplane.ConnectionOperationReceipt{}, false, err
	}
	var preview controlplane.ConnectionOperationReceipt
	if err := json.Unmarshal(raw, &preview); err != nil {
		return controlplane.ConnectionOperationReceipt{}, false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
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
	receipt, reqErr := controlDo[controlplane.ConnectionOperationReceipt](ctx, c, http.MethodGet, connectionOperationPath(o.Operation), nil)
	return reqErr == nil && connectionReceiptMatches(o, receipt) && receipt.Recorded && receipt.Status == "complete" && receipt.Outcome == "rejected"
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
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		receipt, err := client.connectionOperation(ctx, o.Operation)
		var preview controlplane.ConnectionOperationReceipt
		complete := err == nil && receipt.Recorded && receipt.Status == "complete" && connectionReceiptMatches(o, receipt) &&
			(receipt.Outcome == "rejected" || receipt.Result == nil || receipt.Result.Connection.ID == "" || receipt.Result.Connection.ID == o.Profile)
		var previewErr error
		var hasRevision bool
		if err == nil && !complete && (!receipt.Recorded || receipt.Status != "complete") && connectionReceiptMatches(o, receipt) {
			preview, hasRevision, previewErr = previewPendingConnection(ctx, client, o)
		}
		if !connectionReceiptMatches(o, receipt) || !connectionReceiptMatches(o, preview) || previewErr != nil || preview.Status == "" && !preview.Recorded {
			preview, hasRevision = controlplane.ConnectionOperationReceipt{}, false
			if receipt.Recorded && connectionReceiptMatches(o, receipt) {
				preview, preview.Reconcilable = receipt, false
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
		return func() {
			s.Busy = false
			if err != nil {
				s.Error = "无法读取 Agent 原操作回执，请重新核对。"
				return
			}
			if complete {
				msg := ternary(receipt.Outcome == "rejected", "原接入操作已确认拒绝。"+formatControlConflictMessage(receipt.ErrorCode, receipt.Phase), "Agent 原操作回执已核对。")
				a.finishPendingConnection(o.Operation, msg)
				return
			}
			setMap(&s.PendingReconcile, o.Operation, preview)
			setMap(&s.PendingReconcileHasRevision, o.Operation, hasRevision)
			if canSafelyUnlockPreview(preview) {
				s.Message = "已核对该待确认操作：服务端确认未写入宿主文件，可点击「安全解锁」解除锁定。"
			} else {
				s.Message = "该操作存在写入歧义或状态未确认，已保留原记录，请人工核对或交给 Agent 排障。"
				if previewErr != nil {
					s.Error = ControlUserError(previewErr)
				}
			}
		}
	})
}

func (a *Controller) reconcilePendingConnectionOperation(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	preview, pending := s.PendingReconcile[o.Operation], s.pendingConnection(o.Profile)
	if !ok || s.Busy || s.Loading || !a.canDispatch() || pending == nil || *pending != o || !o.Valid() || !canSafelyUnlockPreview(preview) {
		return
	}
	s.Busy, s.Error, s.Message = true, "", ""
	revision := ternary(s.PendingReconcileHasRevision[o.Operation], preview.Revision, s.Connections.Revision)
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		receipt, err := client.reconcilePendingOperationFor(ctx, o.Operation, revision, o.Profile, controlplane.UIOperation(o).ConnectionAction())
		return func() {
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
		}
	})
}

func (a *Controller) reviewHostStateForPendingOperation(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.Loading || !a.canDispatch() || !o.IsConnection() || !o.Valid() {
		return
	}
	s.Busy, s.Error, s.Message = true, "", ""
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		directory, reviewErr := controlDo[ConnectionsDirectory](ctx, client, http.MethodGet, "/api/connections", nil)
		if reviewErr == nil {
			_, reviewErr = client.reviewConnection(ctx, o.Profile, directory.Revision, integrationOperation())
		}
		var receipt controlplane.ConnectionOperationReceipt
		receiptRead := false
		if reviewErr == nil {
			var err error
			receipt, err = client.connectionOperation(ctx, o.Operation)
			receiptRead = err == nil && connectionReceiptMatches(o, receipt)
		}
		terminal := receiptRead && receipt.Recorded && (receipt.Status == "complete" || receipt.Reconciled || receipt.AlreadyComplete || receipt.SafeToUnlock)
		var refreshErr error
		if !terminal {
			directory, refreshErr = controlDo[ConnectionsDirectory](ctx, client, http.MethodGet, "/api/connections", nil)
		}
		return func() {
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
				receipt.Reconcilable = false
				setMap(&s.PendingReconcile, o.Operation, receipt)
				delete(s.PendingReconcileHasRevision, o.Operation)
			}
			if reviewErr != nil {
				s.Error = "无法核对连接状态，原操作仍待确认。" + ControlUserError(reviewErr)
			} else {
				s.Message = "已核对连接状态，原操作回执仍待确认，请重新核对。"
			}
		}
	})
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
	hostName = firstNonEmptyText(hostName, "当前 Agent")
	return "我正在使用 " + hostName + "。可以帮我检查本机是否已有 Codex CLI 或 TRAE CLI 吗？Memlane 需要一个可用的 CLI，把会话整理成记忆。如果需要安装，请先提供官方安装来源和预计改动，等我确认后再执行。请勿读取或输出密钥。安装后告诉我如何在 Memlane 中重新检测并完成提炼设置。"
}

func takeoverAgentName(kind string) string {
	if slices.Contains([]string{"trae_ide", "codex", "pi", "antigravity", "traex", "claude_code", "cursor", "opencode"}, kind) {
		return connectionName(kind)
	}
	return ""
}
