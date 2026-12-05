package setupcli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
)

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

func (s *session) showHookConflict() {
	s.Block(ExitPreflightBlocked, "third_party_cognee_conflict")
	s.addHumanSteps("在宿主配置中检查并停用冲突的第三方 Cognee 接入，然后重新运行预览。")
}

func (s *session) hostHookOptions(host agents.DetectedHost) (hooks.InstallOptions, bool) {
	root := s.storeRoot()
	if CheckPath(root) != nil || hooks.ValidateGatewayURL(s.config.Control.URL) != nil {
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
	res, err := s.InstallHostConfigFn(opts)
	return opts, res, s.hookResultOK(res, err)
}

func (s *session) hookResultOK(result hooks.InstallResult, err error) bool {
	if result.Blocked || errors.Is(err, hooks.ErrConflictBlocked) {
		s.showHookConflict()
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
	host, found := s.detectedHost(kind)
	if profile := s.get("profile"); profile != "" {
		path, err := ResolveSafePath(profile)
		if s.reject(err != nil, ExitFatal, "unsafe_local_path") {
			return
		}
		host, found = agents.DetectedHost{Kind: kind, ProfileDir: path, Detected: true}, true
	}
	if !found {
		s.unavailableConnectionTarget(kind)
		return
	}
	opts, res, ok := s.previewHostHooks(host)
	if !ok {
		return
	}
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	client := s.liveClient(owner)
	rows := s.readHookConnections(client)
	id := hookAgentID(rows, host, opts.KeyFile)
	plan, err := s.previewHookBindingChange(opts, id)
	if s.reject(err != nil, ExitNeedsReview, "hook_binding_update_failed") {
		return
	}
	sha := hookPreviewSHA(res.ReviewedFiles(), plan)
	s.Artifacts.ReviewedSHA = sha
	changed := len(res.Previews) != 0 || plan.Changed
	repairSummary := hookRepairSummary{NeedsHookRepair: changed, Repairable: true}
	if repair {
		if res.Conflicts != nil {
			repairSummary.PreservedThirdPartyGroups = res.Conflicts.UnrelatedCount
		}
		s.Artifacts.HookRepair = &repairSummary
	}
	if !s.applying() {
		if changed || client != nil && registrationNeedsRepair(rows, host, id) {
			s.hookApplyAdvice(kind, sha, repair)
		}
		return
	}
	if !s.matchReviewedSHA(sha) {
		return
	}
	if _, err := hooks.EnsureBoundAgentKey(s.storeRoot(), opts.KeyFile, ""); s.reject(err != nil, ExitFatal, "agent_key_unavailable") {
		return
	}
	editHost := func() error { return hooks.ApplyHostInstallResult(res) }
	if plan.Path != "" {
		_, err = plan.Apply(editHost)
	} else {
		err = editHost()
	}
	if s.reject(errors.Is(err, hooks.ErrHookBindingChanged), ExitPreflightBlocked, "reviewed_sha_mismatch") ||
		s.reject(err != nil, ExitNeedsReview, "hook_binding_update_failed") {
		return
	}
	repairSummary.Repaired, repairSummary.NeedsHookRepair = changed, false
	_, _ = hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: s.HomeDir})
	if registered := s.registerHookAgent(client, host, id, opts.KeyFile); changed || !registered {
		s.requireCaptureReceipt(kind)
	}
}

func (s *session) hookApplyAdvice(kind, sha string, repair bool) {
	code, args := "connection_confirmation_required", []string{"connect", "--agent", kind}
	if repair {
		code, args = "trae_hooks_repair_required", []string{"repair", "trae-hooks"}
	}
	s.Block(ExitActionRequired, code)
	if profile := s.get("profile"); profile != "" {
		if SanitizeString(profile, s.HomeDir) != profile {
			s.addHumanSteps("使用原 --profile 参数和本次 reviewed_sha 重新运行 --apply。")
			return
		}
		args = append(args, "--profile", profile)
	}
	s.action(confirmation, append(args, "--apply", "--reviewed-sha", sha)...)
}

func (s *session) previewHookBindingChange(opts hooks.InstallOptions, id string) (hooks.HookBindingPlan, error) {
	if opts.Host == agents.HostPi {
		return hooks.HookBindingPlan{}, nil
	}
	path, err := hooks.ResolveBindingFilePath(s.HomeDir, s.Environ)
	if err != nil {
		return hooks.HookBindingPlan{}, err
	}
	update := hooks.NewHookBindingUpdate(opts, id, hooks.ManagedHooksVersion)
	return hooks.PlanHookBindingUpsert(path, s.storeRoot(), opts.GatewayURL, []hooks.HookBindingUpdate{update}, false)
}

func registrationNeedsRepair(rows []controlplane.AgentConnection, host agents.DetectedHost, id string) bool {
	for _, row := range rows {
		if matchesHookProfile(host, row) || row.ID == id && row.Kind == host.Kind {
			return row.NeedsHookRepair || row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" ||
				!matchesHookProfile(host, row)
		}
	}
	return true
}

func matchesHookProfile(host agents.DetectedHost, row controlplane.AgentConnection) bool {
	_, profile := hooks.CanonicalHookProfileKey(host.ProfileDir)
	_, registeredProfile := hooks.CanonicalHookProfileKey(row.Profile)
	return row.AgentRegistered && row.Kind == host.Kind && profile != "" && registeredProfile == profile
}

func hookAgentID(rows []controlplane.AgentConnection, host agents.DetectedHost, keyFile string) string {
	for _, row := range rows {
		if matchesHookProfile(host, row) {
			return row.ID
		}
	}
	return strings.TrimSuffix(filepath.Base(keyFile), ".token")
}

func (s *session) readHookConnections(client *controlplane.Client) []controlplane.AgentConnection {
	var directory controlplane.ConnectionsDirectory
	if client == nil || client.Request(s.ctx, "GET", "/api/connections", nil, &directory) != nil {
		return nil
	}
	return directory.Connections
}

// Registration grants the Agent a principal with default access set to none.
func (s *session) registerHookAgent(client *controlplane.Client, host agents.DetectedHost, id, keyFile string) bool {
	if client == nil {
		s.addHumanSteps("启动 Memlane 服务后，重新预览并确认接入，以登记 Agent 身份。")
		return false
	}
	request := map[string]any{"id": id, "kind": host.Kind, "key_file": keyFile, "host_profile": host.ProfileDir, "reconcile": true}
	var receipt struct {
		ID string `json:"id"`
	}
	if err := client.Request(s.ctx, "POST", "/api/agents", request, &receipt); err != nil || receipt.ID != id {
		s.addHumanSteps("Memlane 尚未确认 Agent 登记，请检查服务后重新预览接入。")
		return false
	}
	return true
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
	owner, _ := s.inspectOwner()
	client := s.liveClient(owner)
	rows := s.readHookConnections(client)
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
		plan, bindingErr := s.previewHookBindingChange(opts, hookAgentID(rows, host, opts.KeyFile))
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
				s.hookTrustAdvice(kind)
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
	var directory controlplane.ConnectionsDirectory
	path := "/api/connections"
	if verify {
		path += "?force=1"
	}
	err := client.Request(s.ctx, "GET", path, nil, &directory)
	if err != nil {
		if verify {
			s.controlOK(err)
		}
		return
	}
	s.Connections.Revision = directory.Revision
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
			out.ID = SafeInstanceID(row.ID)
			out.Status = Known(row.Status, "configured_pending_new_session", "ready", "stopped", "unavailable", "needs_hook_trust", "needs_hook_repair", "prepared", "ready_to_activate", "detected", "registered")
			if row.Capture != nil && row.Capture.State == "healthy" && !row.NeedsHookRepair && !rowNeedsHookTrust(row) {
				out.Status = "connected"
			}
			break
		}
		if verify && out.Status != "connected" {
			s.requireCaptureReceipt(out.Kind)
		}
	}
}

func (s *session) hookBinaryPath(host agents.DetectedHost) string {
	path, isDev, err := hooks.ResolveStableHookBinary(s.Executable, s.HomeDir, s.Environ)
	if err == nil && !isDev && strings.Contains(filepath.ToSlash(filepath.Clean(s.Executable)), ".app/Contents/MacOS/") {
		return path
	}
	if synced := hooks.ReadSyncedHookBinary(s.storeRoot(), host.Kind, host.ProfileDir); synced != "" {
		var env []string
		if s.Environ != nil {
			env = []string{"MEMLANE_STATE_DIR=" + s.Environ("MEMLANE_STATE_DIR")}
		}
		if !hooks.IsDevHookBinary(synced, s.HomeDir, env) {
			return synced
		}
	}
	if err == nil {
		return path
	}
	return s.Executable
}

func (s *session) probeHookTrust(ctx context.Context, host agents.DetectedHost, hookPaths []string) agents.HostHookTrustReport {
	if s.ProbeHookTrustFn != nil {
		return s.ProbeHookTrustFn(ctx, host.Kind, host.Executable, host.ProfileDir, hookPaths)
	}
	return agents.ProbeHostHookTrustWithBinary(ctx, host.Kind, host.Executable, host.ProfileDir, hookPaths, s.syncedOrCurrentHookBinary(host))
}

func (s *session) syncedOrCurrentHookBinary(host agents.DetectedHost) string {
	if binary := hooks.ReadSyncedHookBinary(s.storeRoot(), host.Kind, host.ProfileDir); binary != "" {
		return binary
	}
	return s.hookBinaryPath(host)
}

func supportsHookTrust(kind string) bool {
	return kind == agents.HostCodex || kind == agents.HostTraeX
}

func (h *hostSummary) recordHookTrust(report agents.HostHookTrustReport) {
	h.NeedsHookTrust = true
	h.UntrustedHookCount = report.UntrustedCount
	h.ModifiedHookCount = report.ModifiedCount
	h.DisabledHookCount = report.DisabledCount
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
func (s *session) connect() {
	kind := s.get("agent")
	if hooks.CanonicalHost(kind) == "" {
		s.unavailableConnectionTarget(kind)
		return
	}
	s.configureHostHooks(kind, false)
}

func (s *session) unavailableConnectionTarget(kind string) {
	s.Block(ExitActionRequired, "connection_target_unavailable")
	s.addHumanSteps("本机未检测到 " + hostDisplayName(kind) + "。请先安装，再重新接入 Memlane 记忆采集。")
}

func (s *session) reloadSteps(kind string) {
	s.addHumanSteps("重启 " + hostDisplayName(kind) + "，在已确认的项目中新建会话并执行一次工具调用，等待采集回执。")
	if supportsHookTrust(kind) {
		s.addHumanSteps("如需批准 Memlane Hook，在「Hooks need review」或 /hooks 中选择 Trust all。")
	}
	if kind == agents.HostTraeIDE {
		s.addHumanSteps("在 TRAE 的「设置 → Hooks」中确认「全局开关」已开启。")
	}
	s.action(readOnly, "verify", "--stage", "connection", "--agent", kind)
}

func (s *session) hookTrustAdvice(kind string) {
	s.Block(ExitHumanRequired, "host_hooks_untrusted")
	s.reloadSteps(kind)
}
