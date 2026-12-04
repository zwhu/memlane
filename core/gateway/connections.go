package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

type codexConnectionPreviewView struct {
	BaselineSHA string `json:"baseline_sha256"`
	ProposedSHA string `json:"proposed_sha256"`
}

type connectionPreview struct {
	codexConnectionPreviewView
	Revision        int      `json:"revision"`
	OK              bool     `json:"ok"`
	ID              string   `json:"instance_id"`
	Kind            string   `json:"kind"`
	Status          string   `json:"status"`
	Target          string   `json:"target,omitempty"`
	BackupPlan      string   `json:"backup_plan"`
	RequiresReload  bool     `json:"requires_reload"`
	RequiresTrust   bool     `json:"requires_host_trust"`
	PreserveOthers  bool     `json:"preserve_other_plugins"`
	NeedsRepair     bool     `json:"needs_hook_repair,omitempty"`
	Blockers        []string `json:"blockers,omitempty"`
	DisabledPlugins []string `json:"disabled_plugins,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	DiffSummary     string   `json:"diff_summary,omitempty"`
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
	a, err := s.cfg.Store.GetAgent(ctx, id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return connectionPlan{}, err
	}
	p := connectionPlan{view: connectionPreview{
		ID: id, Revision: revision, Status: "not_connected", BackupPlan: connectionBackupPlan,
		RequiresReload: true, PreserveOthers: true,
	}}
	if a.Archived || a.RetiredAt != "" {
		p.view.Blockers = []string{"connection_target_unavailable"}
		return p, nil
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
	kind := a.Kind
	if a.ID == "" {
		kind = id
	}
	host := agents.DetectedHost{Kind: kind, ProfileDir: a.HostProfile}
	for _, detected := range agents.DetectHosts(discovery) {
		if detected.Kind == kind {
			host = detected
			if a.HostProfile != "" {
				host.ProfileDir = a.HostProfile
			}
			break
		}
	}
	p.view.Kind = kind
	if hooks.CanonicalHost(kind) == "" || host.ProfileDir == "" {
		p.view.Blockers = []string{"connection_target_unavailable"}
		return p, nil
	}
	if a.ID == "" {
		a, err = s.findConnectionAgent(ctx, domain.Agent{Kind: kind, HostProfile: host.ProfileDir})
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return p, err
		}
	}
	if !host.Detected {
		if _, err := os.Stat(host.ProfileDir); a.ID == "" || errors.Is(err, os.ErrNotExist) {
			p.view.Blockers = []string{"connection_target_unavailable"}
			return p, nil
		}
	}
	storeRoot := filepath.Dir(s.cfg.Store.Path())
	keyFile, legacyKey := hooks.BoundAgentKeyPath(storeRoot, kind, host.ProfileDir, a.KeyFile)
	p.legacyKey = legacyKey
	registered := a.ID != ""
	p.row = connectionView{ID: id, Kind: kind, Detected: host.Detected, Version: host.Version,
		Registered: registered, Profile: host.ProfileDir}
	if !registered {
		a = domain.Agent{ID: id, Kind: kind, Name: kind, DefaultAccess: domain.AccessNone}
	}
	a.KeyFile, a.HostProfile = keyFile, host.ProfileDir
	p.agent = a
	p.view.RequiresTrust = kind == agents.HostCodex || kind == agents.HostTraeX
	binary := s.hookBinaryPath(kind, host.ProfileDir)
	if kind != agents.HostPi && binary == "" {
		p.view.Blockers = []string{"binary_unavailable"}
		return p, nil
	}
	p.opts = hooks.InstallOptions{Host: kind, ProfileDir: host.ProfileDir, HomeDir: discovery.Home,
		BinaryPath: binary, GatewayURL: s.cfg.GatewayURL, KeyFile: keyFile,
		MCPConfigPath: hooks.DefaultHostMCPConfigPath(kind, discovery.Home)}
	policy := hooks.DefaultConflictPolicy(hooks.ReadSyncedHookBinary(storeRoot, kind, host.ProfileDir))
	p.opts.ConflictPolicy = &policy
	p.edit, err = hooks.InstallHostConfig(p.opts)
	switch {
	case errors.Is(err, hooks.ErrConflictBlocked):
		p.view.Blockers = []string{"third_party_conflict"}
		var details []string
		for _, conflict := range p.edit.Conflicts.ThirdPartyConflicts {
			details = append(details, fmt.Sprintf("%s（%s）", conflict.EntryName, conflict.ConfigPath))
		}
		p.view.Summary = strings.Join(details, "、")
		return p, nil
	case err != nil:
		p.view.Blockers = []string{"connection_config_unreadable"}
		return p, nil
	}
	bindingPath := ""
	if kind != agents.HostPi {
		bindingPath, err = hooks.ResolveBindingFilePath(discovery.Home, discovery.Environ)
		if err == nil {
			update := hooks.NewHookBindingUpdate(p.opts, a.ID, hooks.ManagedHooksVersion)
			p.binding, err = hooks.PlanHookBindingUpsert(bindingPath, storeRoot, p.opts.GatewayURL, []hooks.HookBindingUpdate{update}, false)
		}
		if err != nil {
			p.view.Blockers = []string{"hook_binding_update_failed"}
			return p, nil
		}
		p.view.Target = filepath.Join(host.ProfileDir, "hooks.json")
		if kind == agents.HostTraeX {
			p.view.Target = filepath.Join(host.ProfileDir, "cli", "hooks.json")
		}
	}
	status := inspectManagedHookStatus(kind, host.ProfileDir, binary, s.cfg.GatewayURL, keyFile, bindingPath)
	if kind == agents.HostPi {
		p.view.Target = status.configPath
	}
	if len(p.edit.Previews) > 0 {
		p.view.Target = p.edit.Previews[0].Path
	}
	p.view.DisabledPlugins = hooks.DisabledLegacyPlugins(p.edit)
	if len(p.view.DisabledPlugins) > 0 {
		p.view.Summary = "停用旧插件 " + strings.Join(p.view.DisabledPlugins, "、")
	}
	baseline, replaced := p.binding.ReviewedBinding(false, kind, host.ProfileDir)
	if baseline.StoreRoot != "" {
		if len(replaced) == 0 {
			replaced = []string{"记忆库绑定"}
		}
		p.view.DiffSummary = fmt.Sprintf("从 %s 切换记忆库并备份绑定，原库宿主将断开（%s）",
			p.binding.Baseline.StoreRoot, strings.Join(replaced, "、"))
		p.view.DisabledPlugins = append(p.view.DisabledPlugins, replaced...)
	}
	p.row.Status = hookConnectionStatus(registered, status.installed || status.bindingMismatch)
	p.row.NeedsHookRepair = status.needsRepair || status.bindingMismatch
	p.view.NeedsRepair = kind == agents.HostTraeIDE && p.row.NeedsHookRepair
	p.view.OK = true
	p.view.BaselineSHA = p.digest(false)
	p.view.ProposedSHA = p.digest(true)
	if prepared := s.preparedConnections[p.agent.ID]; prepared != nil && prepared.ProposedSHA == p.view.ProposedSHA {
		p.row.Status, p.row.Preview = "prepared", prepared
	} else {
		delete(s.preparedConnections, p.agent.ID)
	}
	p.view.Status = p.row.Status
	return p, nil
}

// Both digests cover file paths, their reviewed contents, and the binding target.
// Target identity also makes a registration-only plan reviewable.
func (p connectionPlan) digest(proposed bool) string {
	type fileDigest struct{ Path, SHA string }
	files := make([]fileDigest, 0, len(p.edit.Previews))
	for _, edit := range p.edit.ReviewedFiles() {
		sha := edit.BeforeSHA256
		if proposed {
			sha = edit.AfterSHA256
		}
		files = append(files, fileDigest{edit.Path, sha})
	}
	binding, replaced := p.binding.ReviewedBinding(proposed, p.opts.Host, p.opts.ProfileDir)
	data, _ := json.Marshal([]any{p.agent.ID, p.opts.Host, p.opts.ProfileDir, p.opts.BinaryPath, p.opts.KeyFile,
		p.legacyKey, p.opts.GatewayURL, p.row.Registered, files, p.binding.Path, binding, replaced})
	// Bind the proposed digest to the exact baseline, even if different edits
	// to the original files would produce the same proposed bytes.
	if proposed {
		data = append(data, p.view.BaselineSHA...)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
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

func (s *Server) showPreparedConnection(row *connectionView) {
	if preview := s.preparedConnections[row.ID]; preview != nil {
		row.Status, row.Preview = "prepared", preview
	}
}

func (s *Server) previewConnection(w http.ResponseWriter, r *http.Request) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	defaults, err := s.cfg.Store.GetRegistryDefaults(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	plan, err := s.planConnection(r.Context(), r.PathValue("id"), defaults.Revision)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan.view)
}

func (s *Server) prepareConnection(w http.ResponseWriter, r *http.Request) {
	s.mutateConnection(w, r, "prepare")
}

func (s *Server) activateConnection(w http.ResponseWriter, r *http.Request) {
	s.mutateConnection(w, r, "activate")
}

func (s *Server) repairTraeHooks(w http.ResponseWriter, r *http.Request) {
	s.mutateConnection(w, r, "repair-trae-hooks")
}

func (s *Server) reviewConnection(w http.ResponseWriter, r *http.Request) {
	var in connectionRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	if in.DryRun || len(in.OperationID) == 0 || len(in.OperationID) > connectionOperationIDLimit {
		writeError(w, http.StatusBadRequest, "invalid_argument", "review requires operation_id and expected_revision")
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	rows, revision, err := s.connectionRows(r.Context(), false)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if in.Revision == nil || *in.Revision != revision {
		writeConnectionConflict(w, "revision_conflict", "pre_mutation")
		return
	}
	targetID := r.PathValue("id")
	for _, row := range rows {
		if row.ID == targetID || row.Kind == targetID {
			writeJSON(w, http.StatusOK, map[string]any{"revision": revision, "operation_id": in.OperationID, "connection": row})
			return
		}
	}
	writeDomainError(w, domain.ErrNotFound)
}

type connectionRequest struct {
	Revision    *int   `json:"expected_revision"`
	OperationID string `json:"operation_id"`
	ProposedSHA string `json:"proposed_sha256"`
	ReviewedSHA string `json:"reviewed_sha"`
	DryRun      bool   `json:"dry_run"`
}

func (s *Server) mutateConnection(w http.ResponseWriter, r *http.Request, action string) {
	var in connectionRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	id := r.PathValue("id")
	repair := action == "repair-trae-hooks"
	if in.DryRun && !repair {
		writeError(w, http.StatusBadRequest, "invalid_argument", "dry_run is only supported for repair and reconcile")
		return
	}
	if !in.DryRun && in.OperationID == "" {
		writeError(w, http.StatusBadRequest, "operation_id_required", "operation_id is required")
		return
	}
	if len(in.OperationID) > connectionOperationIDLimit {
		writeError(w, http.StatusBadRequest, "invalid_argument", "operation_id exceeds 128 bytes")
		return
	}
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	defaults, err := s.cfg.Store.GetRegistryDefaults(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	op := storedConnectionOperation{connectionOperation: connectionOperation{Recorded: true, OperationID: in.OperationID,
		InstanceID: id, Action: action, Revision: defaults.Revision, Status: "in_progress", Phase: "pre_mutation"}}
	request, _ := json.Marshal(in)
	op.RequestSHA = fmt.Sprintf("%x", sha256.Sum256(request))
	if !in.DryRun {
		previous, _, err := s.connectionReceipt(in.OperationID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if previous.Recorded {
			if previous.InstanceID != id || previous.Action != action || previous.RequestSHA != op.RequestSHA {
				writeConnectionConflict(w, "operation_id_conflict", "pre_mutation")
			} else if len(previous.Reply) == 0 {
				writeConnectionConflict(w, "connection_operation_ambiguous_requires_review", previous.Phase)
			} else {
				if action == "prepare" && previous.Outcome == "applied" {
					var reply struct{ Connection connectionView }
					if json.Unmarshal(previous.Reply, &reply) == nil && reply.Connection.Preview != nil {
						key := reply.Connection.ID
						if plan, planErr := s.planConnection(ctx, id, defaults.Revision); planErr == nil && plan.agent.ID != "" {
							key = plan.agent.ID
						}
						s.preparedConnections[key] = reply.Connection.Preview
					}
				}
				writeJSON(w, previous.HTTPStatus, previous.Reply)
			}
			return
		}
	}
	finish := func(status int, body any) {
		op.HTTPStatus = status
		op.Reply, _ = json.Marshal(body)
		if err := s.saveConnectionOperation(op); err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, status, body)
	}
	reject := func(code string) {
		op.Status, op.Outcome, op.ErrorCode = "complete", "rejected", code
		finish(http.StatusConflict, connectionConflict(code, op.Phase))
	}
	if !in.DryRun && (in.Revision == nil || *in.Revision != defaults.Revision) {
		reject("revision_conflict")
		return
	}
	plan, err := s.planConnection(ctx, id, defaults.Revision)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if repair && plan.view.Kind != agents.HostTraeIDE {
		plan.view.OK = false
		plan.view.Blockers = []string{"connection_target_unavailable"}
	}
	if in.DryRun {
		writeJSON(w, http.StatusOK, plan.repairView())
		return
	}
	if !plan.view.OK {
		reject(plan.view.Blockers[0])
		return
	}
	if action == "prepare" {
		s.preparedConnections[plan.agent.ID] = &plan.view.codexConnectionPreviewView
		plan.row.Status, plan.row.Preview = "prepared", s.preparedConnections[plan.agent.ID]
	} else {
		reviewed := in.ProposedSHA
		if repair {
			reviewed = in.ReviewedSHA
		}
		prepared := s.preparedConnections[plan.agent.ID]
		if reviewed != plan.view.ProposedSHA || !repair && (prepared == nil || reviewed != prepared.ProposedSHA) {
			reject("reviewed_preview_required")
			return
		}
		storeRoot := filepath.Dir(s.cfg.Store.Path())
		if err := hooks.ValidateAgentKeyProvision(storeRoot, plan.opts.KeyFile, plan.legacyKey); err != nil {
			reject("agent_key_unavailable")
			return
		}
		if err := plan.binding.Validate(filepath.Clean(plan.opts.KeyFile)); plan.binding.Path != "" && err != nil {
			reject("hook_binding_update_failed")
			return
		}
		// A restart during the write cannot prove that activation had no effects.
		op.Phase = "mutation_unconfirmed"
		if err := s.saveConnectionOperation(op); err != nil {
			writeDomainError(w, err)
			return
		}
		if err := s.applyConnection(ctx, plan, &op); err != nil {
			log.Printf("apply agent connection: %s", sanitizeError(err))
			op.Status, op.Outcome, op.ErrorCode = "unknown", "unknown", "connection_apply_failed"
			finish(http.StatusInternalServerError, connectionConflict(op.ErrorCode, op.Phase))
			return
		}
		op.Phase = "post_mutation"
		delete(s.preparedConnections, plan.agent.ID)
		s.clearHookErrorForAgent(plan.agent.ID)
		op.Revision++
		plan.row.Preview = nil
		plan.row.Status, plan.row.Registered = "configured_pending_new_session", true
		plan.row.Capture = &connectionCaptureState{State: "waiting_session", Permission: "observed"}
		status := inspectManagedHookStatus(plan.view.Kind, plan.opts.ProfileDir, plan.opts.BinaryPath,
			plan.opts.GatewayURL, plan.opts.KeyFile, plan.binding.Path)
		plan.row.NeedsHookRepair = status.needsRepair || status.bindingMismatch || repair && !status.installed
		plan.view.NeedsRepair = plan.row.NeedsHookRepair
	}
	op.Status, op.Outcome = "complete", "applied"
	result := map[string]any{"revision": op.Revision, "operation_id": op.OperationID, "outcome": op.Outcome, "connection": plan.row}
	op.Result = result
	if op.BackupPath != "" {
		result["backup_path"] = op.BackupPath
	}
	if repair {
		repaired := !plan.view.NeedsRepair
		result["repaired"] = repaired
		reply := plan.repairView()
		reply["revision"], reply["repaired"], reply["needs_hook_repair"] = op.Revision, repaired, plan.view.NeedsRepair
		reply["operation_id"], reply["connection"], reply["backup_path"] = op.OperationID, plan.row, op.BackupPath
		finish(http.StatusOK, reply)
		return
	}
	finish(http.StatusOK, result)
}

func (p connectionPlan) repairView() map[string]any {
	blockers := make([]map[string]string, 0, len(p.view.Blockers))
	for _, blocker := range p.view.Blockers {
		blockers = append(blockers, map[string]string{"code": blocker, "phase": "pre_mutation"})
	}
	preserved := 0
	if p.edit.Conflicts != nil {
		preserved = p.edit.Conflicts.UnrelatedCount
	}
	return map[string]any{
		"revision": p.view.Revision, "repaired": false, "repairable": p.view.OK, "blockers": blockers,
		"needs_hook_repair": p.view.NeedsRepair || len(p.edit.Previews) > 0 || p.binding.Changed,
		"reviewed_sha":      p.view.ProposedSHA, "baseline_sha256": p.view.BaselineSHA, "proposed_sha256": p.view.ProposedSHA,
		"backup_plan": p.view.BackupPlan, "preserved_third_party_groups": preserved,
		"summary": p.view.Summary, "diff_summary": p.view.DiffSummary,
	}
}

func (s *Server) applyConnection(ctx context.Context, p connectionPlan, op *storedConnectionOperation) error {
	storeRoot := filepath.Dir(s.cfg.Store.Path())
	created, err := hooks.EnsureBoundAgentKey(storeRoot, p.opts.KeyFile, p.legacyKey)
	if created {
		op.Phase = "post_mutation"
	}
	if err != nil {
		return err
	}
	edit := func(binding []byte) error {
		previews := p.edit.Previews
		if binding != nil {
			previews = append(previews, agents.EditPreview{Path: p.binding.Path, Before: binding})
		}
		backup, err := backupConnectionFiles(storeRoot, previews)
		if backup != "" {
			op.BackupPath, op.Phase = backup, "post_mutation"
			err = errors.Join(err, s.saveConnectionOperation(*op))
		}
		if err != nil {
			return err
		}
		if err := hooks.ApplyHostInstallResult(p.edit); err != nil {
			return err
		}
		if len(p.edit.Previews) > 0 {
			op.Phase = "post_mutation"
		}
		return nil
	}
	if p.binding.Path == "" {
		if err := edit(nil); err != nil {
			return err
		}
	} else if _, err := p.binding.ApplyMerged(hooks.NewHookBindingUpdate(p.opts, p.agent.ID, hooks.ManagedHooksVersion), edit); err != nil {
		return err
	}
	if _, err := hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: p.opts.HomeDir}); err != nil {
		log.Printf("install memlane-recall skill: %s", sanitizeError(err))
	}
	return s.cfg.Store.SaveConnectionAgent(ctx, p.agent, p.row.Registered, op.Revision)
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
