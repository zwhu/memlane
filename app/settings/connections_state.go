package settings

import (
	"context"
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
	Connections                                                                                                 ConnectionsDirectory
	Generation                                                                                                  GenerationDirectory
	ShowUnavailable, ConnectionBulk                                                                             bool
	EnvironmentOpen, CaptureHelpCollapsed                                                                       map[string]bool
	HookCommandCopiedAt                                                                                         map[string]time.Time
	TraeRepairPreview                                                                                           map[string]controlplane.TraeHooksRepairResult
	TraeRepairHasRevision                                                                                       map[string]bool
	ConnectionPreviews                                                                                          map[string]controlplane.ConnectionPreview
	CaptureReview                                                                                               map[string]string
	ReceiptCheckLoading                                                                                         bool
	NextReceiptCheck                                                                                            time.Time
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
	SavedSignature, ValidationOperation                                                                         string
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

func isAgentVisibleInBeta(row AgentConnection) bool {
	return isBetaSupportedAgentKind(row.Kind) || slices.Contains(activeConnectionStatuses, row.Status)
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
	s.Loading = true
	s.Request++
	s.NextReceiptCheck = time.Now().Add(10 * time.Second)
	request, config := s.Request, a.config
	a.goTimeout(25*time.Second, func(ctx context.Context) func() {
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
			s.ConnectionsError = ControlUserError(connErr)
			if includeGeneration {
				s.GenerationError = ControlUserError(genErr)
				s.Error = firstNonEmptyText(s.GenerationError, s.ConnectionsError)
				if genErr == nil {
					s.Generation, s.GenerationLoaded, s.Loaded = generation, true, true
				}
			} else {
				s.Error = s.ConnectionsError
			}
			if connErr != nil {
				a.captureReadFailed()
			}
			if connectionsLoaded {
				s.Connections, s.ConnectionsLoaded, s.Loaded = connections, true, true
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
	if !ok || a.windowIsHidden() || a.windowIsInactive() || !s.hasPendingAgentReceipts() || !a.canDispatch() {
		return
	}
	if s.NextReceiptCheck.IsZero() {
		s.NextReceiptCheck = now.Add(10 * time.Second)
		return
	}
	if now.Before(s.NextReceiptCheck) {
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
			s.Connections = result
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
			s.Connections = result
			s.Selected, s.EnvironmentOpen = map[string]bool{}, map[string]bool{}
			s.Message, s.MessageScope = "已选择连接环境，请连接该环境并在 Agent 中新建会话。", "connections"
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

// --- Connection Actions & Trae Hooks Repair ---

func (a *Controller) connectAgents(action string, identifiers []string) {
	a.connectAgentsReviewed(action, identifiers, "")
}

func (a *Controller) connectAgentsReviewed(action string, identifiers []string, reviewedSHA string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || len(identifiers) == 0 || !a.canDispatch() {
		return
	}
	s.Busy, s.Error, s.Message, s.MessageScope = true, "", "", ""
	stop := &atomic.Bool{}
	s.BatchStop = stop
	if s.ItemMessages == nil {
		s.ItemMessages = map[string]string{}
	}
	go func() {
		for _, id := range identifiers {
			if stop.Load() {
				break
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
			if err == nil {
				payload := map[string]any{"expected_revision": current.Revision, "operation_id": integrationOperation()}
				if action == "activate" && target.Preview != nil {
					payload["proposed_sha256"] = firstNonEmptyText(reviewedSHA, target.Preview.ProposedSHA)
				}
				if isCapture {
					payload["proposed_sha256"] = reviewedSHA
				}
				var result struct {
					Revision   int64           `json:"revision"`
					Connection AgentConnection `json:"connection"`
				}
				err = client.request(ctx, "POST", connectionActionPath(id, action), payload, &result)
			}
			directory, readErr := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
			cancel()
			a.dispatch(func() {
				if readErr == nil {
					s.Connections = directory
				}
				if err != nil {
					s.ItemMessages[id] = ControlUserError(err)
				} else {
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
		})
	}()
}

func (a *Controller) previewConnection(id string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Busy, s.Error = true, ""
	a.goTimeout(30*time.Second, func(ctx context.Context) func() {
		preview, err := controlDo[controlplane.ConnectionPreview](ctx, client, "GET", connectionActionPath(id, "preview"), nil)
		return func() {
			s.Busy = false
			if err != nil {
				setMap(&s.ItemMessages, id, ControlUserError(err))
				return
			}
			setMap(&s.ConnectionPreviews, id, preview)
		}
	})
}

func (a *Controller) confirmPrepareAndActivateConnection(id, previewSHA string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Busy, s.Error, s.Message, s.MessageScope = true, "", "", ""
	a.goTimeout(60*time.Second, func(ctx context.Context) func() {
		current, err := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
		var out struct {
			Revision   int64           `json:"revision"`
			Connection AgentConnection `json:"connection"`
		}
		if err == nil {
			err = client.request(ctx, "POST", connectionActionPath(id, "prepare"), map[string]any{
				"expected_revision": current.Revision, "operation_id": integrationOperation(),
			}, &out)
		}
		if err == nil {
			sha := firstNonEmptyText(previewSHA, func() string {
				if out.Connection.Preview != nil {
					return out.Connection.Preview.ProposedSHA
				}
				return ""
			}())
			err = client.request(ctx, "POST", connectionActionPath(id, "activate"), map[string]any{
				"expected_revision": out.Revision, "operation_id": integrationOperation(), "proposed_sha256": sha,
			}, &out)
		}
		directory, readErr := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Connections = directory
			}
			if err != nil {
				setMap(&s.ItemMessages, id, ControlUserError(err))
				return
			}
			delete(s.ConnectionPreviews, id)
			setMap(&s.ItemMessages, id, "")
			a.RefreshProjectDirectory()
		}
	})
}

func (a *Controller) previewTraeHooksRepair(id string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Busy, s.Error = true, ""
	a.goTimeout(30*time.Second, func(ctx context.Context) func() {
		preview, err := controlDo[controlplane.TraeHooksRepairResult](ctx, client, "GET", connectionActionPath(id, "repair-trae-hooks"), nil)
		return func() {
			s.Busy = false
			if err != nil {
				setMap(&s.ItemMessages, id, ControlUserError(err))
				return
			}
			setMap(&s.TraeRepairPreview, id, preview)
		}
	})
}

func (a *Controller) applyTraeHooksRepair(id string) {
	s := &a.integrations
	client, ok := a.accessClient()
	preview, present := s.TraeRepairPreview[id]
	if !ok || !present || !preview.Repairable || len(preview.Blockers) != 0 || preview.ReviewedSHA == "" ||
		s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	rev := preview.Revision
	if rev == 0 {
		rev = s.Connections.Revision
	}
	s.clearTraeRepairPreview(id)
	s.Busy, s.Error, s.Message = true, "", ""
	a.goTimeout(60*time.Second, func(ctx context.Context) func() {
		payload := map[string]any{"expected_revision": rev, "operation_id": integrationOperation(), "reviewed_sha": preview.ReviewedSHA}
		_, err := controlDo[controlplane.TraeHooksRepairResult](ctx, client, http.MethodPost, connectionActionPath(id, "repair-trae-hooks"), payload)
		directory, readErr := controlDo[ConnectionsDirectory](ctx, client, "GET", "/api/connections", nil)
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Connections = directory
			}
			if err != nil {
				setMap(&s.ItemMessages, id, ControlUserError(err))
				return
			}
			s.Message, s.MessageScope = "TRAE Hooks 已修复，原配置已备份。", "connections"
			a.RefreshProjectDirectory()
		}
	})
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
