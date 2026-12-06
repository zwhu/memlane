package settings

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	agentReceiptCheckError          = "接入状态暂时无法核对，保留上次结果。"
	hookCommandCopyFeedbackDuration = 3 * time.Second
)

var (
	loadAgentVersionsFn      = loadAgentVersions
	agentVersionPattern      = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?\b`)
	reviewConnectionStatuses = []string{"requires_review", "activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed"}
	activeConnectionStatuses = append([]string{"configured_pending_new_session", "prepared"}, reviewConnectionStatuses...)
	connectionDisplayNames   = map[string]string{
		"antigravity": "Gemini App", "codex": "Codex", "pi": "pi", "traex": "TRAE CLI",
		"trae_ide": "TRAE CN", "trae-ide": "TRAE CN", "claude_code": "Claude Code", "cursor": "Cursor", "opencode": "OpenCode",
	}
	captureStatusLabels = map[string]string{
		"needs_hook_trust": "待信任 Hooks", "needs_permission": "需要允许自动采集", "deferred": "自动采集未开启",
		"waiting_session": "等待新会话验证", "waiting_message": "等待消息采集", "healthy": "自动采集正常",
		"check_failed": "采集状态读取失败", "project_disabled": "项目未开启自动采集",
		"project_write_denied": "Agent 无项目写入权限", "project_pending": "项目设置待确认",
	}
	connectionStatusLabels = map[string]string{
		"registered": "已登记", "verification_environment": "需要更换配置目录", "environment_ambiguous": "请选择配置目录",
		"environment_missing": "配置目录不可用", "environment_unavailable": "配置目录不可用",
		"environment_receipt_unconfirmed": "配置目录待核对", "staging_not_complete": "上次准备未完成", "prepared": "等待确认",
	}
	hookErrorReasonLabels = map[string]string{
		"dataset_write_denied": "当前 Agent 没有该项目的读写权限", "capture_paused": "当前 Agent 在该项目中的自动采集已暂停",
		"project_protected": "受保护项目禁止 Agent 采集", "dataset_read_denied": "当前 Agent 没有该项目的读取权限",
	}
	hookErrorCodedLabels = map[string]string{
		"installation_not_activated": "插件尚未完成激活", "native_transcript_identity_required": "会话文件路径未通过校验",
		"existing_conversation_not_captured": "当前仍是安装前的旧会话（仅记录新会话）",
		"host_workspace_required":            "未收到当前项目工作目录", "project_policy_unconfirmed": "无法确认项目权限或控制服务未响应",
	}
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
	ShowUnavailable                                                                                             bool
	EnvironmentOpen, CaptureHelpCollapsed                                                                       map[string]bool
	HookCommandCopiedAt                                                                                         map[string]time.Time
	ConnectionPreviews                                                                                          map[string]controlplane.ConnectionPreview
	ReceiptCheckLoading                                                                                         bool
	NextReceiptCheck                                                                                            time.Time
	Loaded, Loading, Busy                                                                                       bool
	Request                                                                                                     uint64
	GenerationLoaded, ConnectionsLoaded                                                                         bool
	GenerationError, ConnectionsError                                                                           string
	Error, Message, MessageScope                                                                                string
	Selected                                                                                                    map[string]bool
	ItemMessages                                                                                                map[string]string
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

func integrationOperation() string              { return "ui-" + rand.Text() }
func connectionName(kind string) string         { return firstNonEmptyText(connectionDisplayNames[kind], kind) }
func isBetaSupportedAgentKind(kind string) bool { return slices.Contains([]string{"codex", "antigravity", "pi", "traex", "trae_ide"}, kind) }
func connectionNeedsReview(row AgentConnection) bool {
	return slices.Contains(reviewConnectionStatuses, row.Status)
}
func isAgentVisibleInBeta(row AgentConnection) bool {
	return isBetaSupportedAgentKind(row.Kind) || slices.Contains(activeConnectionStatuses, row.Status)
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
func connectionUnavailable(row AgentConnection) bool {
	if needsHookRepair(row) || needsHookTrust(row) || slices.Contains(activeConnectionStatuses, row.Status) {
		return false
	}
	return row.Status == "integration_pending" || row.Status == "component_unavailable" || !row.Detected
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
	return needsTraeIDEHooksRepair(row) || connectionNeedsReview(row) || row.Status == "environment_receipt_unconfirmed" || row.Status == "check_failed" ||
		(row.Status == "configured_pending_new_session" && (captureConnection(row) || row.NewSessions == 0))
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

func connectionCanConnect(row AgentConnection) bool {
	return row.Detected && (row.Status == "" || row.Status == "not_connected" || row.Status == "staging_not_complete" || row.Status == "prepared")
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
	s.Loading, s.NextReceiptCheck = true, time.Now().Add(10*time.Second)
	s.Request++
	request, config := s.Request, a.config
	a.goTimeout(25*time.Second, func(ctx context.Context) func() {
		var connections ConnectionsDirectory
		var generation GenerationDirectory
		var connErr, genErr error
		apiCl, clientErr := client.apiClient()
		var wg sync.WaitGroup
		fetch := func(enabled bool, dst *error, call func() error) {
			if !enabled {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if clientErr != nil {
					*dst = clientErr
					return
				}
				*dst = call()
			}()
		}
		fetch(!config.GenerationSetupOnly, &connErr, func() error { return apiCl.ControlConnections(ctx, true, &connections) })
		fetch(includeGeneration, &genErr, func() error { return apiCl.ControlGeneration(ctx, &generation) })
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
			if s.Busy || a.config.ProjectControl == nil || *a.config.ProjectControl != client.Config || a.config.GenerationSetupOnly != config.GenerationSetupOnly {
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
		var result ConnectionsDirectory
		apiCl, err := client.apiClient()
		if err == nil {
			err = apiCl.ControlConnections(ctx, false, &result)
		}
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
		var result ConnectionsDirectory
		apiCl, err := client.apiClient()
		if err == nil {
			err = apiCl.ControlUpdateConnectionEnvironment(ctx, map[string]any{"expected_revision": revision, "kind": row.Kind, "profile": profile}, &result)
		}
		return func() {
			if s.Request != request {
				return
			}
			s.Busy = false
			if err != nil {
				s.Error = "环境选择结果未确认，请重新检测核对；不会重复提交。"
				return
			}
			s.Connections, s.Selected, s.EnvironmentOpen = result, map[string]bool{}, map[string]bool{}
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
			if (home != "" || p[0] == '/') && isExec(p) {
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

// --- 2-Step Connection Preview & Apply ---

func (a *Controller) previewConnection(id string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	s.Busy, s.Error = true, ""
	a.goTimeout(30*time.Second, func(ctx context.Context) func() {
		var preview controlplane.ConnectionPreview
		apiCl, err := client.apiClient()
		if err == nil {
			err = apiCl.ControlConnectionAction(ctx, http.MethodGet, id, "preview", nil, &preview)
		}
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

func (a *Controller) applyConnection(id, action string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.Loading || !a.canDispatch() {
		return
	}
	if action == "" {
		action = "connect"
	}
	revision := s.Connections.Revision
	if preview, ok := s.ConnectionPreviews[id]; ok && preview.Revision > 0 {
		revision = preview.Revision
	}
	s.Busy, s.Error, s.Message, s.MessageScope = true, "", "", ""
	a.goTimeout(60*time.Second, func(ctx context.Context) func() {
		payload := map[string]any{"action": action}
		if revision > 0 {
			payload["expected_revision"] = revision
		}
		var out controlplane.ConnectionActionResult
		var directory ConnectionsDirectory
		apiCl, err := client.apiClient()
		readErr := err
		if err == nil {
			err = apiCl.ControlConnectionAction(ctx, http.MethodPost, id, "apply", payload, &out)
			readErr = apiCl.ControlConnections(ctx, false, &directory)
		}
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
			if action == "repair" {
				s.Message, s.MessageScope = "Hooks 已修复，原配置已备份。", "connections"
			}
			a.RefreshProjectDirectory()
		}
	})
}

// --- Agent Takeover Prompts ---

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
	return "我正在使用 " + firstNonEmptyText(hostName, "当前 Agent") + "。可以帮我检查本机是否已有 Codex CLI 或 TRAE CLI 吗？Memlane 需要一个可用的 CLI，把会话整理成记忆。如果需要安装，请先提供官方安装来源和预计改动，等我确认后再执行。请勿读取或输出密钥。安装后告诉我如何在 Memlane 中重新检测并完成提炼设置。"
}

func takeoverAgentName(kind string) string {
	if slices.Contains([]string{"trae_ide", "codex", "pi", "antigravity", "traex", "claude_code", "cursor", "opencode"}, kind) {
		return connectionName(kind)
	}
	return ""
}
