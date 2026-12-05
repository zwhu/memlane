package setupcli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/aiinstaller/cli"
)

var connectionStatuses = []string{
	"detected", "unprepared", "not_prepared", "not_connected", "not_configured", "not_detected", "unavailable", "component_unavailable",
	"prepared", "ready_to_activate", "requires_review", "preparation_unknown", "activation_unknown", "staging_unknown",
	"agent_creation_unconfirmed", "configured_pending_new_session", "environment_receipt_unconfirmed", "awaiting_generation_activation",
	"first_install_setup",
}

func knownBlocker(code string) string {
	switch code {
	case "revision_conflict", "host_configuration_changed", "host_configuration_requires_review",
		"reviewed_preview_required", "reviewed_prepared_connection_required", "connection_preview_changed",
		"codex_preview_changed", "unknown_host_kind", "connection_hosts_not_configured",
		"connection_operation_ambiguous_requires_review", "host_executable_changed",
		"verification_environment_not_allowed", "trae_ide_hook_changed_requires_review",
		"active_antigravity_upgrade_requires_review":
		return code
	default:
		return "connection_preflight_blocked"
	}
}

func (s *session) showConnections(dir controlplane.ConnectionsDirectory) {
	s.Connections.Revision = dir.Revision
	for _, row := range dir.Connections {
		if !isAgent(row.Kind) || !s.wantsAgent(row.Kind) {
			continue
		}
		caps := map[string]capability{}
		for _, key := range []string{"explicit_memory", "auto_capture", "auto_recall", "project_policy"} {
			if value, ok := row.Capabilities[key]; ok {
				caps[key] = capability{value.Available, value.Verified}
			}
		}
		s.Connections.Hosts = append(s.Connections.Hosts, hostSummary{
			ID: cli.SafeInstanceID(row.ID), Kind: row.Kind, Status: cli.Known(row.Status, connectionStatuses...),
			Detected: row.Detected, NeedsHookRepair: row.NeedsHookRepair,
			NeedsHookTrust:     rowNeedsHookTrust(row),
			UntrustedHookCount: row.UntrustedHookCount,
			ModifiedHookCount:  row.ModifiedHookCount,
			DisabledHookCount:  row.DisabledHookCount,
			Capabilities:       caps,
		})
	}
}

func isProcessingCLI(kind string) bool {
	return oneOf(kind, "codex", "pi", "traex", "antigravity")
}

func (s *session) addUnconfiguredProcessingCLI(kind string) {
	if isProcessingCLI(kind) && !slices.Contains(s.Generation.AvailableBridges, kind) &&
		!slices.Contains(s.Generation.DetectedUnconfiguredCLIs, kind) {
		s.Generation.DetectedUnconfiguredCLIs = append(s.Generation.DetectedUnconfiguredCLIs, kind)
	}
}

func (s *session) showLocalHosts(hosts []agents.DetectedHost, offline, populateUnconfigured bool) {
	existing := map[string]bool{}
	for _, host := range s.Connections.Hosts {
		existing[host.Kind] = true
	}
	for _, host := range hosts {
		if !isAgent(host.Kind) {
			continue
		}
		if host.Detected && host.SupportsProcessingCLI && host.Executable != "" {
			if populateUnconfigured {
				s.addUnconfiguredProcessingCLI(host.Kind)
			} else if offline && !slices.Contains(s.Generation.AvailableBridges, host.Kind) {
				s.Generation.AvailableBridges = append(s.Generation.AvailableBridges, host.Kind)
			}
		}
		if existing[host.Kind] || !s.wantsAgent(host.Kind) {
			continue
		}
		existing[host.Kind] = true
		s.Connections.Hosts = append(s.Connections.Hosts, hostSummary{Kind: host.Kind, Detected: host.Detected, Capabilities: map[string]capability{}})
	}
	if offline {
		slices.Sort(s.Generation.AvailableBridges)
	}
	slices.Sort(s.Generation.DetectedUnconfiguredCLIs)
}

func (s *session) pendingOperations() ([]controlplane.UIOperation, bool) {
	ops, ok := s.loadOperations("pending_operation_journal_unreadable")
	if !ok {
		return nil, false
	}
	s.Connections.Pending = s.Connections.Pending[:0]
	for _, op := range ops {
		summary := operationSummary{ID: op.Operation, Kind: op.Kind, Revision: op.Revision}
		if op.IsConnection() {
			summary.InstanceID = cli.SafeInstanceID(op.Profile)
		}
		s.Connections.Pending = append(s.Connections.Pending, summary)
	}
	return ops, true
}

func receiptSummary(id string, res controlplane.ConnectionOperationReceipt) *operationSummary {
	summary := &operationSummary{
		ID: id, InstanceID: cli.SafeInstanceID(res.InstanceID), Revision: res.Revision,
		Kind:         cli.Known(res.Action, "prepare", "activate", "allow_capture", "defer_capture", "repair_trae_hooks", "repair-trae-hooks", "review"),
		Reconcilable: res.Reconcilable, Phase: cli.Known(res.Phase, "pre_mutation", "post_mutation"), Status: cli.Known(res.Status, "unknown", "complete", "unrecorded"),
		Recorded: res.Recorded, SafeToUnlock: res.SafeToUnlock, AlreadyComplete: res.AlreadyComplete, Reconciled: res.Reconciled,
	}
	if res.Result != nil && res.Result.PreservedThirdPartyGroups > 0 {
		summary.PreservedThirdPartyGroups = res.Result.PreservedThirdPartyGroups
	}
	return summary
}

func previewReconcilable(res controlplane.ConnectionOperationReceipt) bool {
	return ((res.Recorded || res.Status == "unrecorded") && res.Reconcilable && res.Phase != "post_mutation") ||
		(res.Recorded && (res.SafeToUnlock || res.AlreadyComplete))
}

func (s *session) pendingAdvice(client *controlplane.Client, op controlplane.UIOperation, dir controlplane.ConnectionsDirectory) {
	res, err := s.previewPendingConnection(client, op)
	if err != nil || !previewReconcilable(res) {
		s.Block(ExitNeedsReview, "pending_connection_operation_ambiguous")
		s.pendingReviewAdvice(op, dir)
		return
	}
	s.Block(ExitActionRequired, "pending_connection_operation")
	s.action(readOnly, "repair", "pending-ops", "--operation-id", op.Operation, "--dry-run")
	s.pendingApplyAdvice(op.Operation)
}

func (s *session) previewPendingConnection(client *controlplane.Client, op controlplane.UIOperation) (controlplane.ConnectionOperationReceipt, error) {
	return client.PreviewReconcilePendingOperationFor(s.ctx, op.Operation, op.Profile, op.ConnectionAction())
}

func (s *session) pendingApplyAdvice(id string) {
	if s.Environment.StoreMode != "external_readonly" {
		s.action(confirmation, "repair", "pending-ops", "--operation-id", id, "--apply")
	}
}

func (s *session) pendingReviewAdvice(op controlplane.UIOperation, dir controlplane.ConnectionsDirectory) {
	for _, row := range dir.Connections {
		if row.ID == op.Profile && isAgent(row.Kind) && cli.SafeInstanceID(row.ID) != "" && recoverableHostStatus(row.Status) {
			s.action(readOnly, "connect", "--agent", row.Kind, "--instance-id", row.ID, "--phase", "review", "--dry-run")
			s.reviewApplyAdvice(row)
			return
		}
	}
}

func unavailableConnection(row controlplane.AgentConnection) bool {
	return strings.HasSuffix(row.ID, "-unavailable") || oneOf(row.Status, "unavailable", "not_detected") ||
		(row.Kind == "codex" && !row.Detected && !row.AgentRegistered && unprepared(row.Status))
}

func (s *session) unavailableConnectionTarget(kind string) {
	s.Block(ExitActionRequired, "connection_target_unavailable")

	var steps []string
	for _, rec := range bootstrap.RecommendedProcessingCLIs() {
		if rec.Kind != kind {
			continue
		}
		s.recommendProcessingCLI(rec)
		install := "按 " + rec.DocsURL + " 的说明安装"
		if rec.InstallCommand != "" {
			install = "运行 " + rec.InstallCommand
		}
		steps = append(steps, "本机未检测到 "+rec.DisplayName+"。请"+install+"，安装完成后重新接入 Memlane 记忆采集。")
		if hint := rec.LoginHint; hint != "" {
			steps = append(steps, strings.TrimSuffix(hint, "。")+"。")
		}
		break
	}
	if len(steps) == 0 {
		steps = append(steps, "本机未检测到 "+hostDisplayName(kind)+"。请先安装，再重新接入 Memlane 记忆采集。")
	}
	if isAgent(kind) && !s.hasExplicitPaths() {
		steps = append(steps, "安装完成后运行 connect --agent "+kind+" --dry-run --json 检查接入预览。")
	}
	s.addHumanSteps(steps...)
}

func (s *session) recommendProcessingCLI(rec bootstrap.RecommendedProcessingCLI) {
	if !slices.ContainsFunc(s.Generation.RecommendedProcessingCLIs, func(existing bootstrap.RecommendedProcessingCLI) bool { return existing.Kind == rec.Kind }) {
		s.Generation.RecommendedProcessingCLIs = append(s.Generation.RecommendedProcessingCLIs, rec)
	}
}

func (s *session) target(dir controlplane.ConnectionsDirectory, kind string) (controlplane.AgentConnection, bool) {
	instance := s.get("instance-id")
	var match controlplane.AgentConnection
	var unavailable bool
	for _, row := range dir.Connections {
		if row.Kind != kind || cli.SafeInstanceID(row.ID) == "" || instance != "" && instance != row.ID {
			continue
		}
		if unavailableConnection(row) {
			unavailable = true
			continue
		}
		if match.ID != "" {
			s.Block(ExitInvalidArguments, "connection_instance_required")
			return controlplane.AgentConnection{}, false
		}
		match = row
	}
	if match.ID != "" {
		return match, true
	}
	if unavailable || instance == "" {
		s.unavailableConnectionTarget(kind)
	} else {
		s.Block(ExitInvalidArguments, "unknown_connection_target")
	}
	return controlplane.AgentConnection{}, false
}

func (s *session) connect() {
	kind, phase := s.get("agent"), s.get("phase")
	if hooks.CanonicalHost(kind) != "" && s.useHostHooks(kind) && (phase == "" || s.config.Control.PluginDir == "") {
		s.configureHostHooks(kind, false)
		return
	}
	if s.config.Control.PluginDir == "" {
		s.unavailableConnectionTarget(kind)
		return
	}
	client, dir, ok := s.requireConnectionDirectory()
	if !ok {
		return
	}
	s.showConnections(dir)

	row, ok := s.target(dir, kind)
	if !ok {
		return
	}
	if phase == "review" {
		s.reviewConnection(client, dir, row)
		return
	}
	ops, ok := s.pendingOperations()
	if !ok {
		return
	}
	for _, op := range ops {
		if op.IsConnection() && op.Profile == row.ID {
			s.operation(op.Operation)
			s.pendingAdvice(client, op, dir)
			return
		}
	}
	healthy := phase == "" && connectionVerified(row)
	if healthy && !s.has("reviewed-sha") {
		return
	}
	preview, ok := s.previewConnection(client, row.ID)
	if !ok {
		return
	}
	expected := preview.EffectiveProposedSHA()
	reviewed := s.get("reviewed-sha")
	if reviewed != "" && expected != "" && reviewed != expected {
		s.Block(ExitPreflightBlocked, "reviewed_sha_mismatch")
		return
	}
	if healthy {
		return
	}
	if !s.applying() {
		s.Block(ExitActionRequired, "connection_confirmation_required")
		if expected == "" && phase == "" && unprepared(row.Status) {
			phase = "prepare"
		}
		s.connectAdvice(row, phase, s.Artifacts.ReviewedSHA)
		return
	}
	if phase == "prepare" || phase == "" && unprepared(row.Status) {
		reviewedBaseline := preview.BaselineSHA256
		prepared, ok := s.connectionMutation(client, row.ID, "prepare", preview.Revision, "")
		if !ok {
			return
		}
		if phase == "prepare" {
			s.action(readOnly, "connect", "--agent", kind, "--instance-id", row.ID, "--phase", "activate", "--dry-run")
			return
		}
		preview, ok = s.previewConnection(client, row.ID)
		if !ok {
			return
		}
		expected := preview.EffectiveProposedSHA()
		if s.reject(preview.BaselineSHA256 != reviewedBaseline, ExitPreflightBlocked, "host_configuration_changed") ||
			s.reject(expected == "" || expected != reviewed, ExitPreflightBlocked, "reviewed_sha_mismatch") {
			s.connectAdvice(row, "activate", s.Artifacts.ReviewedSHA)
			return
		}
		s.Connections.Revision = prepared.Revision
	}
	if phase == "" {
		if !unprepared(row.Status) && !oneOf(row.Status, "prepared", "ready_to_activate", "requires_review") {
			s.connectionOutcome(row, false)
			return
		}
		phase = "activate"
	}
	result, ok := s.connectionMutation(client, row.ID, phase, preview.Revision, reviewed)
	if ok {
		s.showConnectionResult(row, result, phase == "activate")
	}
}

func (s *session) reviewConnection(client *controlplane.Client, dir controlplane.ConnectionsDirectory, row controlplane.AgentConnection) {
	ops, ok := s.pendingOperations()
	if !ok {
		return
	}
	ops = slices.DeleteFunc(ops, func(op controlplane.UIOperation) bool {
		return !op.IsConnection() || op.Profile != row.ID
	})
	if !s.applying() {
		if recoverableHostStatus(row.Status) || len(ops) != 0 {
			s.Block(ExitActionRequired, "connection_review_required")
			s.reviewApplyAdvice(row)
		}
		return
	}
	id := controlplane.NewCLIOperationID()
	s.operation(id)
	result, err := client.ReviewConnection(s.ctx, row.ID, dir.Revision, id)
	if err != nil {
		detail := controlError(err)
		if preMutation(err) || revisionConflict(err) || detail != nil && detail.IsAuthDenied() {
			s.controlOK(err)
		} else {
			s.Block(ExitNeedsReview, "connection_review_unconfirmed")
		}
		return
	}
	s.showConnectionResult(row, result, false)
	for _, op := range ops {
		receipt, err := client.ConnectionOperation(s.ctx, op.Operation)
		if err != nil || !terminalReceiptMatches(receipt, op) {
			s.Block(ExitNeedsReview, "connection_operation_unconfirmed")
			continue
		}
		s.showHookRepairFromReceipt(receipt)
		s.finishPendingConnection(op.Operation, "connection_operation_unconfirmed")
	}
}

func (s *session) finishOperation(id, failure string) bool {
	return !s.reject(controlplane.FinishUIOperation(s.opsDir, id) != nil, ExitNeedsReview, failure)
}

func (s *session) loadOperations(failure string) ([]controlplane.UIOperation, bool) {
	ops, err := controlplane.LoadUIOperations(s.opsDir)
	return ops, !s.reject(err != nil, ExitNeedsReview, failure)
}

func (s *session) recordOperation(op controlplane.UIOperation, failure string) bool {
	_, err := controlplane.RecordUIOperation(s.opsDir, op)
	return !s.reject(err != nil, ExitNeedsReview, failure)
}

func (s *session) finishPendingConnection(id, failure string) {
	if !s.finishOperation(id, failure) {
		return
	}
	s.Connections.Pending = slices.DeleteFunc(s.Connections.Pending, func(summary operationSummary) bool {
		return summary.ID == id
	})
}

func terminalReceiptMatches(receipt controlplane.ConnectionOperationReceipt, op controlplane.UIOperation) bool {
	return receipt.Recorded && receipt.Status == "complete" &&
		receipt.OperationID != "" && receipt.OperationID == op.Operation &&
		receipt.InstanceID != "" && receipt.InstanceID == op.Profile &&
		receipt.Action != "" && strings.ReplaceAll(receipt.Action, "-", "_") == strings.ReplaceAll(op.ConnectionAction(), "-", "_")
}

func (s *session) reviewApplyAdvice(row controlplane.AgentConnection) {
	if s.Environment.StoreMode != "external_readonly" {
		s.action(confirmation, "connect", "--agent", row.Kind, "--instance-id", row.ID, "--phase", "review", "--apply")
	}
}

func (s *session) showConnectionResult(row controlplane.AgentConnection, result controlplane.ConnectionActionResult, reportOutcome bool) {
	s.Connections.Hosts = s.Connections.Hosts[:0]
	result.Connection.Kind = cmp.Or(result.Connection.Kind, row.Kind)
	result.Connection.ID = cmp.Or(result.Connection.ID, row.ID)
	s.showConnections(controlplane.ConnectionsDirectory{Revision: result.Revision, Connections: []controlplane.AgentConnection{result.Connection}})
	if reportOutcome {
		s.connectionOutcome(result.Connection, true)
	}
}

func (s *session) previewConnection(client *controlplane.Client, id string) (controlplane.ConnectionPreview, bool) {
	preview, err := client.PreviewConnection(s.ctx, id)
	if !s.controlOK(err) {
		return preview, false
	}
	s.Artifacts.ReviewedSHA = cli.SafeHash(preview.EffectiveProposedSHA(), false)
	if preview.NeedsHookRepair {
		s.hookAdvice(id)
		return preview, false
	}
	blocked := map[string]bool{}
	for _, item := range preview.BlockerDetails {
		blocked[knownBlocker(item.Code)] = true
	}
	for _, code := range preview.Blockers {
		blocked[knownBlocker(code)] = true
	}
	for _, code := range slices.Sorted(maps.Keys(blocked)) {
		s.Block(ExitPreflightBlocked, code)
	}
	return preview, len(blocked) == 0
}

func (s *session) connectAdvice(row controlplane.AgentConnection, phase, value string) {
	args := []string{"connect", "--agent", row.Kind, "--apply"}
	if row.ID != "" {
		args = append(args, "--instance-id", row.ID)
	}
	if phase != "" {
		args = append(args, "--phase", phase)
	}
	switch {
	case value != "":
		args = append(args, "--reviewed-sha", value)
	case phase != "prepare":
		return
	}
	s.action(confirmation, args...)
}

func (s *session) connectionMutation(client *controlplane.Client, id, phase string, rev int64, sha string) (controlplane.ConnectionActionResult, bool) {
	var res controlplane.ConnectionActionResult
	if !oneOf(phase, "prepare", "activate") {
		s.Block(ExitInvalidArguments, "invalid_arguments")
		return res, false
	}
	ok := s.recordMutation(client, id, "connection_"+phase, rev, func(opID string) error {
		var err error
		if phase == "prepare" {
			res, err = client.PrepareConnection(s.ctx, id, rev, opID)
		} else {
			res, err = client.ActivateConnection(s.ctx, id, rev, opID, sha)
		}
		return err
	})
	return res, ok
}

func (s *session) recordMutation(client *controlplane.Client, id, kind string, rev int64, call func(string) error) bool {
	opID := controlplane.NewCLIOperationID()
	op := controlplane.UIOperation{Operation: opID, Kind: kind, Profile: id, Revision: rev}
	s.operation(opID)
	if s.reject(s.opsDir == "" || cli.CheckPath(s.opsDir) != nil, ExitNeedsReview, "pending_operation_journal_unavailable") {
		return false
	}
	if !s.recordOperation(op, "connection_operation_record_failed") {
		return false
	}
	err := call(opID)
	confirmedRejection := false
	if preMutation(err) {
		receipt, queryErr := client.ConnectionOperation(s.ctx, opID)
		confirmedRejection = queryErr == nil && terminalReceiptMatches(receipt, op) && receipt.Outcome == "rejected"
	}
	if (err == nil || confirmedRejection) && !s.finishOperation(opID, "connection_operation_cleanup_failed") {
		return false
	}
	switch {
	case err == nil:
		return true
	case confirmedRejection:
		s.controlOK(err)
	default:
		s.Block(ExitNeedsReview, "connection_operation_unconfirmed")
		s.action(readOnly, "repair", "pending-ops", "--operation-id", opID, "--dry-run")
	}
	return false
}

func unprepared(status string) bool {
	return oneOf(status, "", "detected", "unprepared", "not_prepared", "not_connected", "not_configured")
}

func unknownConnection(status string) bool {
	return recoverableHostStatus(status) || oneOf(status, "staging_unknown", "agent_creation_unconfirmed")
}

func recoverableHostStatus(status string) bool {
	return oneOf(status, "activation_unknown", "preparation_unknown", "requires_review")
}

func captureMonitoredHost(kind string) bool {
	return oneOf(kind, "codex", "pi", "traex", "trae_ide", "antigravity")
}

func rowNeedsHookTrust(row controlplane.AgentConnection) bool {
	return !row.NeedsHookRepair && (row.NeedsHookTrust || row.Capture != nil && row.Capture.State == "needs_hook_trust")
}

func hostDisplayName(kind string) string {
	if spec, ok := agents.HostSpecification(kind); ok {
		return spec.DisplayName
	}
	return kind
}

func activationPending(row controlplane.AgentConnection) bool {
	if connectionVerified(row) {
		return false
	}
	return rowNeedsHookTrust(row) || oneOf(row.Status, "configured_pending_new_session", "environment_receipt_unconfirmed",
		"first_install_setup", "awaiting_generation_activation") ||
		row.Capture != nil && oneOf(row.Capture.State, "awaiting_generation_activation", "waiting_session",
			"waiting_for_first_session", "awaiting_first_session", "permission_pending", "check_failed", "needs_hook_trust")
}

func connectionVerified(row controlplane.AgentConnection) bool {
	if row.NeedsHookRepair || rowNeedsHookTrust(row) || row.Status != "configured_pending_new_session" {
		return false
	}
	if captureMonitoredHost(row.Kind) {
		return row.Capture != nil && row.Capture.State == "healthy"
	}
	return row.NewSessions > 0 && (row.Kind == "opencode" || row.EnvironmentVerified)
}

func (s *session) connectionOutcome(row controlplane.AgentConnection, applied bool) {
	switch {
	case row.NeedsHookRepair && oneOf(row.Kind, agents.HostTraeIDE, ""):
		s.hookAdvice(row.ID)
	case row.NeedsHookRepair:
		s.connectionPreviewAdvice(row.Kind, "hook_repair_required")
	case rowNeedsHookTrust(row):
		s.hookTrustAdvice(row.Kind, row.UntrustedHookCount, row.ModifiedHookCount, row.DisabledHookCount)
	case unknownConnection(row.Status):
		s.Block(ExitNeedsReview, "connection_state_unknown")
	case unavailableConnection(row):
		s.unavailableConnectionTarget(row.Kind)
	case connectionVerified(row):
	case applied || activationPending(row):
		s.requireCaptureReceipt(row.Kind)
	default:
		s.connectionPreviewAdvice(row.Kind, "connection_not_activated")
	}
}

func (s *session) requireCaptureReceipt(kind string) {
	s.Block(ExitHumanRequired, "connection_receipt_required")
	s.reloadSteps(kind)
}

func (s *session) connectionPreviewAdvice(kind, reason string) {
	s.Block(ExitActionRequired, reason)
	if isAgent(kind) {
		s.action(readOnly, "connect", "--agent", kind, "--dry-run")
	}
}

func (s *session) hookTrustAdvice(kind string, untrusted, modified, disabled int) {
	s.Block(ExitHumanRequired, "host_hooks_untrusted")
	name := hostDisplayName(kind)
	var steps []string
	total := untrusted + modified + disabled
	if total > 0 {
		var parts []string
		counts := []struct {
			count int
			label string
		}{{untrusted, "新增"}, {modified, "已变更"}, {disabled, "已禁用"}}
		for _, item := range counts {
			if item.count > 0 {
				parts = append(parts, fmt.Sprintf("%d 条%s", item.count, item.label))
			}
		}
		steps = append(steps, fmt.Sprintf("%s 中有 %d 条 Memlane Hook 待信任（%s），当前不会触发采集。", name, total, strings.Join(parts, "、")))
	}
	steps = append(steps,
		"新开或重启 "+name+"；如弹出「Hooks need review」，选择「Trust all and continue」。",
		"若未自动弹窗（或此前选过跳过），在 "+name+" 中输入 /hooks，选择 Trust all（trust all）批准带 Memlane 的条目。",
		"在已添加的项目目录发送一条新消息，确认采集恢复正常。",
	)
	s.addHumanSteps(steps...)
	s.connectionVerifyAdvice(kind, "检查 Hook 信任状态与采集回执。")
}

func (s *session) reloadSteps(kind string) {
	steps := []string{"完全退出宿主应用（⌘Q）并重新打开。终端宿主请退出后重新启动。"}
	if kind == "trae_ide" {
		steps = append(steps, "在 TRAE 的「设置 → Hooks」中确认「全局开关」已开启。")
	}
	if supportsHookTrust(kind) {
		name := hostDisplayName(kind)
		steps = append(steps, "新开或重启 "+name+"；如弹出「Hooks need review」选择「Trust all and continue」，或在 CLI 中输入 /hooks 并选择 Trust all（trust all）确认信任 Memlane Hook。")
	}
	steps = append(steps, "在已确认的项目中新建会话，执行一次工具调用，等待记忆采集回执。")
	s.addHumanSteps(steps...)
	s.connectionVerifyAdvice(kind, "检查记忆采集回执。")
}

func (s *session) connectionVerifyAdvice(kind, description string) {
	if isAgent(kind) {
		s.action(readOnly, "verify", "--stage", "connection", "--agent", kind)
		if !s.hasExplicitPaths() {
			s.addHumanSteps("运行 verify --stage connection --agent " + kind + " --json " + description)
		}
	}
}

func (s *session) hookAdvice(id string) {
	s.Block(ExitActionRequired, "trae_hooks_repair_required")
	if id := cli.SafeInstanceID(id); id != "" {
		s.action(readOnly, "repair", "trae-hooks", "--instance-id", id, "--dry-run")
	}
}

func (s *session) generation(client *controlplane.Client) bool {
	dir, err := client.GenerationState(s.ctx)
	if !s.controlOK(err) {
		return false
	}
	if dir.Active != nil {
		s.Generation.Active = &generationReference{Revision: dir.Active.Revision}
	}
	for key, profile := range dir.AgentBridges {
		kind := profile.BridgeKind
		if kind == "" {
			kind = key
		}
		if isAgent(kind) && !slices.Contains(s.Generation.AvailableBridges, kind) {
			s.Generation.AvailableBridges = append(s.Generation.AvailableBridges, kind)
		}
	}
	slices.Sort(s.Generation.AvailableBridges)
	for _, kind := range dir.DetectedProcessingCLIs {
		s.addUnconfiguredProcessingCLI(kind)
	}
	return true
}

func (s *session) verifyConnections() {
	client := s.requireClient()
	if client == nil || !s.loadSelections() {
		return
	}
	dir, ok := s.readConnectionDirectory(client, true)
	if !ok {
		return
	}
	targets := controlplane.ConnectionsDirectory{Revision: dir.Revision}
	missing := slices.Clone(s.Environment.SelectedAgents)
	if s.has("agent") {
		missing = []string{s.get("agent")}
	}
	for _, row := range dir.Connections {
		if !isAgent(row.Kind) || !s.wantsAgent(row.Kind) {
			continue
		}
		if s.has("agent") || row.Detected || row.AgentRegistered || !unprepared(row.Status) && row.Status != "not_detected" && row.Status != "component_unavailable" ||
			slices.Contains(s.Environment.SelectedAgents, row.Kind) {
			targets.Connections = append(targets.Connections, row)
			missing = slices.DeleteFunc(missing, func(kind string) bool { return kind == row.Kind })
			s.connectionOutcome(row, false)
		}
	}
	s.showConnections(targets)
	if len(targets.Connections) == 0 || len(missing) > 0 {
		s.Block(ExitActionRequired, "connection_target_unavailable")
	}
}
