package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

const connectionBackupPlan = "写入前自动备份原配置文件"

type connectionPreview struct {
	Revision        int      `json:"revision"`
	OK              bool     `json:"ok"`
	ID              string   `json:"instance_id"`
	Kind            string   `json:"kind"`
	Status          string   `json:"status"`
	Target          string   `json:"target,omitempty"`
	Files           []string `json:"files,omitempty"`
	SkillPath       string   `json:"skill_path,omitempty"`
	BackupPlan      string   `json:"backup_plan"`
	RequiresReload  bool     `json:"requires_reload"`
	RequiresTrust   bool     `json:"requires_host_trust"`
	PreserveOthers  bool     `json:"preserve_other_plugins"`
	NeedsRepair     bool     `json:"needs_hook_repair,omitempty"`
	Blockers        []string `json:"blockers,omitempty"`
	DisabledPlugins []string `json:"disabled_plugins,omitempty"`
	DiffSummary     string   `json:"diff_summary,omitempty"`
}

type connectionApplyRequest struct {
	Action   string `json:"action"`
	Revision *int   `json:"expected_revision,omitempty"`
}

type connectionPlan struct {
	view      connectionPreview
	row       connectionView
	opts      hooks.InstallOptions
	edit      hooks.InstallResult
	binding   hooks.HookBindingPlan
	agent     domain.Agent
	legacyKey string
}

func (s *Server) planConnection(ctx context.Context, id string, revision int) (connectionPlan, error) {
	a, err := s.store.GetAgent(ctx, id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return connectionPlan{}, err
	}
	p := connectionPlan{view: connectionPreview{
		ID: id, Revision: revision, Status: "not_connected", BackupPlan: connectionBackupPlan,
		RequiresReload: true, PreserveOthers: true,
	}}
	if a.Archived || a.RetiredAt != "" {
		return p.blocked("connection_target_unavailable"), nil
	}
	discovery := s.cfg.DiscoveryOptions
	if discovery.Home == "" {
		discovery.Home, err = os.UserHomeDir()
		if err != nil {
			return p, err
		}
	}
	if discovery.Environ == nil {
		discovery.Environ = os.Getenv
	}
	kind := cmp.Or(a.Kind, id)
	host := agents.DetectedHost{Kind: kind, ProfileDir: a.HostProfile}
	for _, detected := range agents.DetectHosts(discovery) {
		if detected.Kind == kind {
			host = detected
			host.ProfileDir = cmp.Or(a.HostProfile, detected.ProfileDir)
			break
		}
	}
	p.view.Kind = kind
	if hooks.CanonicalHost(kind) == "" || host.ProfileDir == "" {
		return p.blocked("connection_target_unavailable"), nil
	}
	if a.ID == "" {
		a, err = s.findConnectionAgent(ctx, domain.Agent{Kind: kind, HostProfile: host.ProfileDir})
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return p, err
		}
	}
	if !host.Detected {
		if _, err := os.Stat(host.ProfileDir); a.ID == "" || errors.Is(err, os.ErrNotExist) {
			return p.blocked("connection_target_unavailable"), nil
		}
	}
	storeRoot := filepath.Dir(s.store.Path())
	keyFile, legacyKey := hooks.BoundAgentKeyPath(storeRoot, kind, host.ProfileDir, a.KeyFile)
	p.legacyKey = legacyKey
	registered := a.ID != ""
	p.row = newConnectionRow(id, kind, host.ProfileDir, host, registered)
	if !registered {
		a = domain.Agent{ID: id, Kind: kind, Name: kind, DefaultAccess: domain.AccessNone}
	}
	a.KeyFile, a.HostProfile = keyFile, host.ProfileDir
	p.agent = a
	p.view.RequiresTrust = agents.SupportsHookTrust(kind)
	binary := s.hookBinaryPath(kind, host.ProfileDir)
	if kind != agents.HostPi && binary == "" {
		return p.blocked("binary_unavailable"), nil
	}
	p.opts = hooks.InstallOptions{
		Host: kind, ProfileDir: host.ProfileDir, HomeDir: discovery.Home,
		BinaryPath: binary, GatewayURL: s.cfg.GatewayURL, KeyFile: keyFile,
		MCPConfigPath: hooks.DefaultHostMCPConfigPath(kind, discovery.Home),
	}
	p.edit, err = hooks.InstallHostConfig(p.opts)
	if err != nil {
		return p.blocked("connection_config_unreadable"), nil
	}
	bindingPath := ""
	if kind != agents.HostPi {
		bindingPath, err = hooks.ResolveBindingFilePath(discovery.Home, discovery.Environ)
		if err == nil {
			update := hooks.NewHookBindingUpdate(p.opts, a.ID, hooks.ManagedHooksVersion)
			p.binding, err = hooks.PlanHookBindingUpsert(bindingPath, storeRoot, p.opts.GatewayURL, []hooks.HookBindingUpdate{update}, false)
		}
		if err != nil {
			return p.blocked("hook_binding_update_failed"), nil
		}
		p.view.Target = hooks.ManagedHooksPath(kind, host.ProfileDir)
	}
	status := hooks.InspectManagedHooks(kind, host.ProfileDir, binary, s.cfg.GatewayURL, keyFile, bindingPath)
	if kind == agents.HostPi {
		p.view.Target = status.ConfigPath
	}
	if len(p.edit.Previews) > 0 {
		p.view.Target = p.edit.Previews[0].Path
		seen := make(map[string]bool, len(p.edit.Previews))
		for _, prev := range p.edit.Previews {
			if prev.Path != "" && !seen[prev.Path] {
				seen[prev.Path] = true
				p.view.Files = append(p.view.Files, prev.Path)
			}
		}
	}
	if skillPath, err := hooks.MemlaneRecallSkillPath(discovery.Home); err == nil && skillPath != "" {
		p.view.SkillPath = skillPath
	}
	if replaced := p.binding.StoreSwitchHosts(); len(replaced) > 0 || (p.binding.Baseline.StoreRoot != "" && p.binding.Baseline.StoreRoot != p.binding.Target.StoreRoot) {
		if len(replaced) == 0 {
			replaced = []string{"记忆库绑定"}
		}
		p.view.DiffSummary = fmt.Sprintf("从 %s 切换记忆库并备份绑定，原库宿主将断开（%s）",
			p.binding.Baseline.StoreRoot, strings.Join(replaced, "、"))
		p.view.DisabledPlugins = replaced
	}
	p.row.Status = hookConnectionStatus(registered, status.Installed || status.BindingMismatch)
	p.row.NeedsHookRepair = status.NeedsRepair || status.BindingMismatch
	p.view.NeedsRepair = p.row.NeedsHookRepair
	p.view.Status = p.row.Status
	p.view.OK = true
	return p, nil
}

func (p connectionPlan) blocked(code string) connectionPlan {
	p.view.OK, p.view.Blockers = false, []string{code}
	return p
}

func hookConnectionStatus(registered, configured bool) string {
	switch {
	case !registered:
		return "not_connected"
	case configured:
		return "configured_pending_new_session"
	default:
		return "staging_not_complete"
	}
}

func writeConnectionConflict(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusConflict, map[string]string{"code": code, "error": code})
}

func (s *Server) previewConnection(w http.ResponseWriter, r *http.Request) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	defaults, err := s.store.GetRegistryDefaults(r.Context())
	if writeDomainError(w, err) {
		return
	}
	plan, err := s.planConnection(r.Context(), r.PathValue("id"), defaults.Revision)
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, plan.view)
}

func (s *Server) applyConnectionHandler(w http.ResponseWriter, r *http.Request) {
	var in connectionApplyRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	action := cmp.Or(strings.TrimSpace(in.Action), "connect")
	if action != "connect" && action != "repair" && action != "disconnect" {
		writeError(w, http.StatusBadRequest, "invalid_argument", "action must be connect, repair, or disconnect")
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	defaults, err := s.store.GetRegistryDefaults(ctx)
	if writeDomainError(w, err) {
		return
	}
	if in.Revision != nil && *in.Revision != defaults.Revision {
		writeConnectionConflict(w, "revision_conflict")
		return
	}
	plan, err := s.planConnection(ctx, id, defaults.Revision)
	if writeDomainError(w, err) {
		return
	}
	if !plan.view.OK {
		writeConnectionConflict(w, plan.view.Blockers[0])
		return
	}
	if action == "disconnect" {
		backupPath, err := s.disconnectConnection(ctx, plan)
		if err != nil {
			log.Printf("disconnect agent connection: %s", sanitizeError(err))
			writeError(w, http.StatusInternalServerError, "connection_apply_failed", "disconnect failed")
			return
		}
		s.clearHookErrorForAgent(plan.agent.ID)
		plan.row.Status = "not_connected"
		plan.row.NeedsHookRepair = false
		plan.row.Capture = nil
		writeJSON(w, http.StatusOK, map[string]any{
			"revision":    defaults.Revision,
			"action":      action,
			"applied":     true,
			"backup_path": backupPath,
			"connection":  plan.row,
		})
		return
	}

	storeRoot := filepath.Dir(s.store.Path())
	if err := hooks.ValidateAgentKeyProvision(storeRoot, plan.opts.KeyFile, plan.legacyKey); err != nil {
		writeConnectionConflict(w, "agent_key_unavailable")
		return
	}
	if err := plan.binding.Validate(filepath.Clean(plan.opts.KeyFile)); plan.binding.Path != "" && err != nil {
		writeConnectionConflict(w, "hook_binding_update_failed")
		return
	}
	backupPath, err := s.applyConnection(ctx, plan, defaults.Revision)
	if err != nil {
		log.Printf("apply agent connection: %s", sanitizeError(err))
		writeError(w, http.StatusInternalServerError, "connection_apply_failed", "connection apply failed")
		return
	}
	s.clearHookErrorForAgent(plan.agent.ID)
	plan.row.Status, plan.row.Registered = "configured_pending_new_session", true
	plan.row.Capture = &connectionCaptureState{State: "waiting_session", Permission: "observed"}
	status := hooks.InspectManagedHooks(plan.view.Kind, plan.opts.ProfileDir, plan.opts.BinaryPath,
		plan.opts.GatewayURL, plan.opts.KeyFile, plan.binding.Path)
	plan.row.NeedsHookRepair = status.NeedsRepair || status.BindingMismatch || (action == "repair" && !status.Installed)
	res := map[string]any{
		"revision":          defaults.Revision + 1,
		"action":            action,
		"applied":           true,
		"needs_hook_repair": plan.row.NeedsHookRepair,
		"connection":        plan.row,
	}
	if action == "repair" {
		res["repaired"] = !plan.row.NeedsHookRepair
	}
	if backupPath != "" {
		res["backup_path"] = backupPath
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) applyConnection(ctx context.Context, p connectionPlan, revision int) (string, error) {
	storeRoot := filepath.Dir(s.store.Path())
	if _, err := hooks.EnsureBoundAgentKey(storeRoot, p.opts.KeyFile, p.legacyKey); err != nil {
		return "", err
	}
	var backupPath string
	edit := func(binding []byte) error {
		previews := p.edit.Previews
		if binding != nil {
			previews = append(previews, agents.EditPreview{Path: p.binding.Path, Before: binding})
		}
		var err error
		backupPath, err = backupConnectionFiles(storeRoot, previews)
		if err != nil {
			return err
		}
		return hooks.ApplyHostInstallResult(p.edit)
	}
	var err error
	if p.binding.Path == "" {
		err = edit(nil)
	} else {
		_, err = hooks.UpsertHookBindingAtomic(p.binding.Path, storeRoot, p.opts.GatewayURL,
			hooks.NewHookBindingUpdate(p.opts, p.agent.ID, hooks.ManagedHooksVersion), edit)
	}
	if err != nil {
		return backupPath, err
	}
	if _, err := hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: p.opts.HomeDir}); err != nil {
		log.Printf("install memlane-recall skill: %s", sanitizeError(err))
	}
	return backupPath, s.store.SaveConnectionAgent(ctx, p.agent, p.row.Registered, revision)
}

func (s *Server) disconnectConnection(_ context.Context, p connectionPlan) (string, error) {
	uninstall, err := hooks.UninstallHostConfig(p.opts)
	if err != nil {
		return "", err
	}
	backupPath, err := backupConnectionFiles(filepath.Dir(s.store.Path()), uninstall.Previews)
	if err != nil {
		return backupPath, err
	}
	if err := hooks.ApplyHostInstallResult(uninstall); err != nil {
		return backupPath, err
	}
	if p.binding.Path != "" {
		if _, err := hooks.RemoveHookBinding(p.binding.Path, p.opts.Host, p.opts.ProfileDir); err != nil {
			return backupPath, err
		}
	}
	return backupPath, nil
}

func backupConnectionFiles(storeRoot string, previews []agents.EditPreview) (string, error) {
	var dir string
	for i, edit := range previews {
		if edit.Before == nil {
			continue
		}
		if dir == "" {
			var err error
			dir, err = os.MkdirTemp(storeRoot, "connection-backup-")
			if err != nil {
				return "", err
			}
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%s", i, filepath.Base(edit.Path)))
		if err := os.WriteFile(path, edit.Before, 0o600); err != nil {
			return dir, err
		}
	}
	return dir, nil
}
