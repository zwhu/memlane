package setupcli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/aiinstaller/cli"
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

func (s *session) useHostHooks(kind string) bool {
	if s.config.Control.PluginDir == "" || s.has("profile") {
		return true
	}
	_, ok := s.detectedHost(kind)
	return ok
}

func (s *session) showHookConflict(host agents.DetectedHost, report *agents.ConflictReport) {
	s.Block(ExitPreflightBlocked, "third_party_cognee_conflict")
	if report == nil {
		return
	}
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
		s.showHookConflict(host, &report)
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
		s.showHookConflict(host, result.Conflicts)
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
	var host agents.DetectedHost
	if profile := s.get("profile"); profile != "" {
		resolved, err := resolveSafePath(profile)
		if err != nil {
			s.Block(ExitFatal, "unsafe_local_path")
			return
		}
		host = agents.DetectedHost{Kind: kind, ProfileDir: resolved, Detected: true}
	} else {
		var found bool
		host, found = s.detectedHost(kind)
		if !found {
			s.unavailableConnectionTarget(kind)
			return
		}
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
		if !needsEdit && !s.hookRegistrationNeedsReconcile(host, opts.KeyFile) {
			return
		}
		code, args := "connection_confirmation_required", []string{"connect", "--agent", kind}
		if repair && needsEdit {
			code, args = "trae_hooks_repair_required", []string{"repair", "trae-hooks"}
		}
		s.Block(ExitActionRequired, code)
		if profile := s.get("profile"); profile != "" {
			if SanitizeString(profile, "") != profile {
				s.addHumanSteps("使用原 --profile 参数和本次 reviewed_sha 重新运行 --apply。")
				return
			}
			args = append(args, "--profile", profile)
		}
		s.action(confirmation, append(args, "--apply", "--reviewed-sha", sha)...)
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
	if registered := s.registerHookAgent(host, opts.KeyFile); needsEdit || !registered {
		s.requireCaptureReceipt(kind)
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
	id := hookAgentID(s.hookConnections(), host, opts.KeyFile)
	update := hooks.NewHookBindingUpdate(opts, id, hooks.ManagedHooksVersion)
	return hooks.PlanHookBindingUpsert(bindingPath, s.storeRoot(), opts.GatewayURL, []hooks.HookBindingUpdate{update}, false)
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

func hookAgentID(rows []controlplane.AgentConnection, host agents.DetectedHost, keyFile string) string {
	for _, row := range rows {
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
	owner, ok := s.inspectOwner()
	if !ok {
		return nil
	}
	return s.readHookConnections(s.liveClient(owner))
}

func (s *session) readHookConnections(client *controlplane.Client) []controlplane.AgentConnection {
	var directory controlplane.ConnectionsDirectory
	if client == nil || client.Request(s.ctx, "GET", "/api/connections", nil, &directory) != nil {
		return nil
	}
	return directory.Connections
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
	id := hookAgentID(s.readHookConnections(client), host, keyFile)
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
