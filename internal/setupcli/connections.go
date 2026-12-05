package setupcli

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"regexp"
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
			NeedsHookTrust:             rowNeedsHookTrust(row),
			UntrustedHookCount:         row.UntrustedHookCount,
			ModifiedHookCount:          row.ModifiedHookCount,
			DisabledHookCount:          row.DisabledHookCount,
			AwaitingPostUpgradeReceipt: row.AwaitingPostUpgradeReceipt, Capabilities: caps,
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
	res, err := client.PreviewReconcilePendingOperationFor(s.ctx, op.Operation, op.Profile, op.ConnectionAction())
	if err != nil || !previewReconcilable(res) {
		s.Block(ExitNeedsReview, "pending_connection_operation_ambiguous")
		s.pendingReviewAdvice(op, dir)
		return
	}
	s.Block(ExitActionRequired, "pending_connection_operation")
	s.action(readOnly, "repair", "pending-ops", "--operation-id", op.Operation, "--dry-run")
	s.pendingApplyAdvice(op.Operation)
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
	recommendations := bootstrap.RecommendedProcessingCLIs()
	if i := slices.IndexFunc(recommendations, func(rec bootstrap.RecommendedProcessingCLI) bool { return rec.Kind == kind }); i >= 0 && kind != "" {
		recommendation := recommendations[i]
		s.recommendProcessingCLI(recommendation)
		install := "运行 " + recommendation.InstallCommand
		if recommendation.InstallCommand == "" {
			install = "按 " + recommendation.DocsURL + " 的说明安装"
		}
		steps = append(steps, "本机未检测到 "+recommendation.DisplayName+"。请"+install+"，安装完成后重新接入 Memlane 记忆采集。")
		if hint := recommendation.LoginHint; hint != "" {
			steps = append(steps, strings.TrimSuffix(hint, "。")+"。")
		}
	} else {
		name := hostDisplayName(kind)
		steps = append(steps, "本机未检测到 "+name+"。请先安装，再重新接入 Memlane 记忆采集。")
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
	var matches []controlplane.AgentConnection
	unavailable := false
	for _, row := range dir.Connections {
		if row.Kind == kind && cli.SafeInstanceID(row.ID) != "" && (!s.has("instance-id") || s.get("instance-id") == row.ID) {
			if unavailableConnection(row) {
				unavailable = true
			} else {
				matches = append(matches, row)
			}
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], true
	case 0:
		if unavailable || !s.has("instance-id") {
			s.unavailableConnectionTarget(kind)
		} else {
			s.Block(ExitInvalidArguments, "unknown_connection_target")
		}
	default:
		s.Block(ExitInvalidArguments, "connection_instance_required")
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
	healthy := phase == "" && s.connectionVerified(row)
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
	kind := "connection_" + strings.ReplaceAll(phase, "-", "_")
	ok := s.recordMutation(client, id, kind, rev, func(opID string) error {
		var err error
		switch phase {
		case "prepare":
			res, err = client.PrepareConnection(s.ctx, id, rev, opID)
		case "activate":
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

func (s *session) activationPending(row controlplane.AgentConnection) bool {
	if s.connectionVerified(row) {
		return false
	}
	return rowNeedsHookTrust(row) || row.AwaitingPostUpgradeReceipt || oneOf(row.Status, "configured_pending_new_session", "environment_receipt_unconfirmed",
		"first_install_setup", "awaiting_generation_activation") ||
		row.Capture != nil && oneOf(row.Capture.State, "awaiting_generation_activation", "waiting_session",
			"waiting_for_first_session", "awaiting_first_session", "permission_pending", "check_failed", "needs_hook_trust")
}

func (s *session) connectionVerified(row controlplane.AgentConnection) bool {
	if row.NeedsHookRepair || rowNeedsHookTrust(row) || row.AwaitingPostUpgradeReceipt || row.Status != "configured_pending_new_session" {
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
	case s.connectionVerified(row):
	case applied || s.activationPending(row):
		s.Block(ExitHumanRequired, "connection_receipt_required")
		s.reloadSteps(row.Kind)
	default:
		s.connectionPreviewAdvice(row.Kind, "connection_not_activated")
	}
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
	if kind == agents.HostCodex || kind == agents.HostTraeX {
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

func (s *session) hookConflictPolicyFor(host agents.DetectedHost) agents.ConflictPolicy {
	return hooks.DefaultConflictPolicy(s.syncedOrCurrentHookBinary(host))
}

func (s *session) localHosts() []agents.DetectedHost {
	return s.DetectAgentsFn(agents.DiscoveryOptions{Home: s.HomeDir, Environ: s.Environ})
}

func (s *session) detectedHost(kind string) (agents.DetectedHost, bool) {
	return findHost(s.localHosts(), func(host agents.DetectedHost) bool {
		return host.Kind == kind && host.Detected && filepath.IsAbs(host.ProfileDir)
	})
}

func findHost(hosts []agents.DetectedHost, match func(agents.DetectedHost) bool) (agents.DetectedHost, bool) {
	if i := slices.IndexFunc(hosts, match); i >= 0 {
		return hosts[i], true
	}
	return agents.DetectedHost{}, false
}

func (s *session) useHostHooks(kind string) bool {
	if s.config.Control.PluginDir == "" || s.has("profile") {
		return true
	}
	_, ok := s.detectedHost(kind)
	return ok
}

func (s *session) showHookConflict(host agents.DetectedHost, report agents.ConflictReport) {
	s.Block(ExitPreflightBlocked, "third_party_cognee_conflict")
	for _, item := range report.ThirdPartyConflicts {
		surface := cli.Known(item.Surface, "hook", "plugin", "mcp_server", "extension", "package")
		name := "名称已隐藏"
		if conflictEntryName.MatchString(item.EntryName) &&
			strings.Contains(strings.ToLower(item.EntryName), "cognee") && SanitizeString(item.EntryName, "") == item.EntryName {
			name = item.EntryName
		}
		s.HumanSteps = append(s.HumanSteps, fmt.Sprintf("%s 的 %s 项 %s 与 Memlane 接入冲突。", host.Kind, surface, name))
	}
	s.HumanSteps = append(s.HumanSteps, "在宿主配置中检查并停用第三方 Cognee 接入，然后重新运行预览。")
}

var conflictEntryName = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,48}$`)

func (s *session) hostHookOptions(host agents.DetectedHost) (hooks.InstallOptions, bool) {
	root := s.storeRoot()
	if !filepath.IsAbs(root) || cli.CheckPath(root) != nil || hooks.ValidateGatewayURL(s.config.Control.URL) != nil {
		return hooks.InstallOptions{}, false
	}
	policy := s.hookConflictPolicyFor(host)
	return hooks.InstallOptions{
		Host: host.Kind, ProfileDir: host.ProfileDir, HomeDir: s.HomeDir, BinaryPath: s.hookBinaryPath(host),
		GatewayURL: s.config.Control.URL, KeyFile: hooks.AgentKeyPath(root, host.Kind, host.ProfileDir),
		MCPConfigPath:  hooks.DefaultHostMCPConfigPath(host.Kind, s.HomeDir),
		ConflictPolicy: &policy,
	}, true
}

func (s *session) previewHostHooks(host agents.DetectedHost) (hooks.InstallOptions, hooks.InstallResult, bool) {
	opts, ok := s.hostHookOptions(host)
	if !ok {
		s.startAdvice("runtime_config_required")
		return opts, hooks.InstallResult{}, false
	}
	report, err := s.ScanConflictsFn(host, *opts.ConflictPolicy)
	if err != nil {
		s.Block(ExitNeedsReview, "connection_config_unreadable")
		return opts, hooks.InstallResult{}, false
	}
	if report.Blocked {
		s.showHookConflict(host, report)
		return opts, hooks.InstallResult{}, false
	}
	res, err := s.InstallHostConfigFn(opts)
	if !s.hookResultOK(host, res, err) {
		return opts, res, false
	}
	res.Conflicts = &report
	return opts, res, true
}

func (s *session) hookResultOK(host agents.DetectedHost, result hooks.InstallResult, err error) bool {
	if result.Blocked || errors.Is(err, hooks.ErrConflictBlocked) {
		var report agents.ConflictReport
		if result.Conflicts != nil {
			report = *result.Conflicts
		}
		s.showHookConflict(host, report)
		return false
	}
	return !s.reject(err != nil, ExitNeedsReview, "connection_config_unreadable")
}

func hookPreviewSHA(previews []agents.EditPreview, binding ...hooks.HookBindingPlan) string {
	type digest struct{ Path, Before, After string }
	rows := make([]digest, 0, len(previews))
	for _, p := range previews {
		rows = append(rows, digest{p.Path, p.BeforeSHA256, p.AfterSHA256})
	}
	slices.SortFunc(rows, func(a, b digest) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Before, b.Before), strings.Compare(a.After, b.After))
	})
	data, _ := json.Marshal(rows)
	if len(binding) > 0 && binding[0].Changed {
		bindingData, _ := json.Marshal(binding[0])
		data = append(data, bindingData...)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *session) configureHostHooks(kind string, repair bool) {
	host, ok := s.detectedHost(kind)
	if profile := s.get("profile"); profile != "" {
		resolved, err := resolveSafePath(profile)
		if err != nil {
			s.Block(ExitFatal, "unsafe_local_path")
			return
		}
		host, ok = agents.DetectedHost{Kind: kind, ProfileDir: resolved, Detected: true}, true
	}
	if !ok {
		s.unavailableConnectionTarget(kind)
		return
	}
	opts, res, ok := s.previewHostHooks(host)
	if !ok {
		return
	}
	plan, err := s.previewHookBindingChange(host, opts)
	if err != nil {
		s.Block(ExitNeedsReview, "hook_binding_update_failed")
		return
	}
	sha := hookPreviewSHA(res.ReviewedFiles(), plan)
	s.Artifacts.ReviewedSHA = sha
	needsEdit := len(res.Previews) != 0 || plan.Changed
	if repair {
		s.Artifacts.HookRepair = &hookRepairSummary{
			NeedsHookRepair: needsEdit, Repairable: true, PreservedThirdPartyGroups: res.Conflicts.UnrelatedCount,
		}
	}
	if s.applying() && !s.matchReviewedSHA(sha) {
		return
	}
	if !s.applying() {
		needsReconcile := !needsEdit && s.hookRegistrationNeedsReconcile(host, opts.KeyFile)
		if needsEdit || needsReconcile {
			code, args := "connection_confirmation_required", []string{"connect", "--agent", kind}
			if repair && needsEdit {
				code, args = "trae_hooks_repair_required", []string{"repair", "trae-hooks"}
			}
			s.Block(ExitActionRequired, code)
			if s.has("profile") {
				if SanitizeString(s.get("profile"), "") != s.get("profile") {
					s.HumanSteps = append(s.HumanSteps, "使用原 --profile 参数和本次 reviewed_sha 重新运行 --apply。")
					return
				}
				args = append(args, "--profile", s.get("profile"))
			}
			s.action(confirmation, append(args, "--apply", "--reviewed-sha", sha)...)
		}
		return
	}
	if _, err := hooks.EnsureBoundAgentKey(s.storeRoot(), opts.KeyFile, ""); err != nil {
		s.Block(ExitFatal, "agent_key_unavailable")
		return
	}
	hostEditFailed := false
	editHost := func() error {
		if err := hooks.ApplyHostInstallResult(res); !s.hookResultOK(host, res, err) {
			hostEditFailed = true
			return errors.New("host configuration edit failed")
		}
		return nil
	}
	if plan.Path == "" {
		if _, err := hooks.ValidateBoundKeyFile(s.storeRoot(), opts.KeyFile); err != nil {
			s.Block(ExitFatal, "agent_key_unavailable")
			return
		}
		if editHost() != nil {
			return
		}
	} else if _, err := plan.Apply(editHost); err != nil {
		if errors.Is(err, hooks.ErrHookBindingChanged) {
			s.Block(ExitPreflightBlocked, "reviewed_sha_mismatch")
		} else if !hostEditFailed {
			s.Block(ExitNeedsReview, "hook_binding_update_failed")
		}
		return
	}
	if repair {
		s.Artifacts.HookRepair.Repaired = needsEdit
		s.Artifacts.HookRepair.NeedsHookRepair = false
	}
	// Best-effort install managed memlane-recall SKILL.md without blocking hook/MCP setup.
	if _, skillErr := hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: s.HomeDir}); skillErr != nil {
		log.Printf("memlane-recall skill install skipped: %v", skillErr)
	}
	registered := s.registerHookAgent(host, opts.KeyFile)
	if needsEdit || !registered {
		s.Block(ExitHumanRequired, "connection_receipt_required")
		s.reloadSteps(kind)
	}
}

func (s *session) previewHookBindingChange(host agents.DetectedHost, opts hooks.InstallOptions) (hooks.HookBindingPlan, error) {
	if host.Kind == agents.HostPi {
		return hooks.HookBindingPlan{}, nil
	}
	bindingPath, err := hooks.ResolveBindingFilePath(s.HomeDir, s.Environ)
	if err != nil {
		return hooks.HookBindingPlan{}, err
	}
	return hooks.PlanHookBindingUpsert(bindingPath, s.storeRoot(), opts.GatewayURL, []hooks.HookBindingUpdate{hooks.NewHookBindingUpdate(opts, s.hookAgentID(host, opts.KeyFile), hooks.ManagedHooksVersion)}, false)
}

func (s *session) hookRegistrationNeedsReconcile(host agents.DetectedHost, keyFile string) bool {
	id := hookIDFromKeyFile(keyFile)
	for _, row := range s.hookConnections() {
		matchesProfile := matchesHookProfile(host, row)
		if matchesProfile || row.ID == id && row.Kind == host.Kind {
			return row.NeedsHookRepair || (row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch") ||
				(strings.TrimSpace(host.ProfileDir) != "" && strings.TrimSpace(row.Profile) != "" &&
					!matchesProfile)
		}
	}
	return false
}

func matchesHookProfile(host agents.DetectedHost, row controlplane.AgentConnection) bool {
	_, profile := hooks.CanonicalHookProfileKey(host.ProfileDir)
	_, registeredProfile := hooks.CanonicalHookProfileKey(row.Profile)
	return row.AgentRegistered && row.Kind == host.Kind && profile != "" && registeredProfile == profile
}

func (s *session) hookAgentID(host agents.DetectedHost, keyFile string) string {
	for _, row := range s.hookConnections() {
		if matchesHookProfile(host, row) {
			return row.ID
		}
	}
	return hookIDFromKeyFile(keyFile)
}

func hookIDFromKeyFile(keyFile string) string {
	return strings.TrimSuffix(filepath.Base(keyFile), ".token")
}

func (s *session) hookConnections() []controlplane.AgentConnection {
	if owner, ok := s.inspectOwner(); ok {
		if client := s.liveClient(owner); client != nil {
			var directory controlplane.ConnectionsDirectory
			if err := client.Request(s.ctx, "GET", "/api/connections", nil, &directory); err == nil {
				return directory.Connections
			}
		}
	}
	return nil
}

// Registration grants the Agent a principal with default access set to none.
func (s *session) registerHookAgent(host agents.DetectedHost, keyFile string) bool {
	owner, ok := s.inspectOwner()
	if !ok {
		return false
	}
	client := s.liveClient(owner)
	if client == nil {
		s.HumanSteps = append(s.HumanSteps, "启动 Memlane 服务后，重新预览并确认接入，以登记 Agent 身份。")
		return false
	}
	id := s.hookAgentID(host, keyFile)
	var directory struct {
		Agents []struct {
			ID        string `json:"id"`
			Kind      string `json:"kind"`
			Archived  bool   `json:"archived"`
			RetiredAt string `json:"retired_at"`
		} `json:"registered_agents"`
	}
	if err := client.Request(s.ctx, "GET", "/api/agents", nil, &directory); err != nil {
		return false
	}
	request := map[string]any{"id": id, "kind": host.Kind, "key_file": keyFile, "host_profile": host.ProfileDir, "reconcile": true}
	reconcile := false
	for _, row := range directory.Agents {
		if row.ID == id {
			if row.Kind != host.Kind || row.Archived || row.RetiredAt != "" {
				return false
			}
			reconcile = true
			break
		}
	}
	if err := client.Request(s.ctx, "POST", "/api/agents", request, nil); err != nil {
		s.HumanSteps = append(s.HumanSteps, "Memlane 尚未确认 Agent 登记，请检查服务后重新预览接入。")
		return false
	}
	return reconcile
}

func (s *session) verifyHostHooks() {
	if !s.loadSelections() {
		return
	}
	targets := s.Environment.SelectedAgents
	if kind := s.get("agent"); kind != "" {
		targets = []string{kind}
	} else if len(targets) == 0 {
		for _, host := range s.localHosts() {
			if host.Detected && hooks.CanonicalHost(host.Kind) != "" {
				targets = append(targets, host.Kind)
			}
		}
	}
	if len(targets) == 0 {
		s.Block(ExitActionRequired, "connection_target_unavailable")
	}
	var verifiedHosts []agents.DetectedHost
	for _, kind := range targets {
		host, ok := s.detectedHost(kind)
		if !ok || hooks.CanonicalHost(kind) == "" {
			s.unavailableConnectionTarget(kind)
			continue
		}
		opts, result, ok := s.previewHostHooks(host)
		if !ok {
			continue
		}
		plan, bindingErr := s.previewHookBindingChange(host, opts)
		needsRepair := len(result.Previews) != 0 || bindingErr != nil || plan.Changed
		summary := hostSummary{
			Kind: kind, Detected: true, NeedsHookRepair: needsRepair,
		}
		if needsRepair {
			s.Connections.Hosts = append(s.Connections.Hosts, summary)
			s.connectionPreviewAdvice(kind, "connection_confirmation_required")
			continue
		}
		if supportsHookTrust(kind) {
			hookPaths, _ := agents.HookTrustConfigFiles(kind, host.ProfileDir)
			report := s.probeHookTrust(s.ctx, host, hookPaths)
			if report.NeedsTrust() {
				summary.recordHookTrust(report)
				s.hookTrustAdvice(kind, report.UntrustedCount, report.ModifiedCount, report.DisabledCount)
			}
		}
		verifiedHosts = append(verifiedHosts, host)
		s.Connections.Hosts = append(s.Connections.Hosts, summary)
	}
	if len(verifiedHosts) > 0 {
		if client := s.requireClient(); client != nil {
			s.attachHookReceipts(client, verifiedHosts, true)
		}
	}
}

// attachHookReceipts joins the local Hook configuration with evidence from the
// same registered Agent. Another profile of the same kind may also be active.
func (s *session) attachHookReceipts(client *controlplane.Client, hosts []agents.DetectedHost, verify bool) {
	if len(s.Connections.Hosts) == 0 {
		return
	}
	directory, err := client.Connections(s.ctx, verify)
	if err != nil {
		if verify {
			s.controlOK(err)
		}
		return
	}
	for i := range s.Connections.Hosts {
		out := &s.Connections.Hosts[i]
		if !out.Detected || out.NeedsHookRepair || out.NeedsHookTrust {
			continue
		}
		host, _ := findHost(hosts, func(h agents.DetectedHost) bool { return h.Kind == out.Kind })
		for _, row := range directory.Connections {
			if !matchesHookProfile(host, row) {
				continue
			}
			out.ID = cli.SafeInstanceID(row.ID)
			out.Status = cli.Known(row.Status, connectionStatuses...)
			if row.Capture != nil && row.Capture.State == "healthy" && !row.NeedsHookRepair && !rowNeedsHookTrust(row) && !row.AwaitingPostUpgradeReceipt {
				out.Status = "connected"
			}
			break
		}
		if verify && out.Status != "connected" {
			s.Block(ExitHumanRequired, "connection_receipt_required")
			s.reloadSteps(out.Kind)
		}
	}
}
