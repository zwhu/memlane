package setupcli

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
)

func (s *session) checkDisk() bool {
	free, err := s.DiskFreeFn(s.root)
	s.Environment.DiskFreeBytes = free
	if err != nil {
		s.block(ExitFatal, "disk_space_unavailable")
		return false
	}
	if free < diskMinimum {
		s.block(ExitFatal, "insufficient_disk_space")
		return false
	}
	return true
}

func (s *session) localOptions() (bootstrap.EnvironmentOptions, error) {
	sel := s.selections
	opts := bootstrap.EnvironmentOptions{
		Root:   s.root,
		Python: sel.Python, UV: sel.UV, Source: sel.Source, Archive: sel.Archive, ModelCache: sel.ModelCache, Plugin: sel.Plugin,
		SelectedAgents: sel.SelectedAgents,
	}
	protected := s.config.Root
	if !s.firstInstall() && s.config.StoreRoot != "" {
		protected = s.config.StoreRoot
	}
	if protected != "" {
		if !filepath.IsAbs(protected) {
			protected = filepath.Join(filepath.Dir(s.configPath), protected)
		}
		opts.ProtectedStore = protected
	} else if s.configPath != "" && s.Environment.StoreMode == "uninitialized" {
		root, err := resolveSafePath(s.root)
		if err != nil {
			return opts, err
		}
		prospective, err := bootstrap.ProspectiveStoreRoot(s.configPath)
		if err != nil {
			return opts, err
		}
		store, err := resolveSafePath(prospective)
		if err != nil {
			return opts, err
		}
		within := func(parent, path string) bool {
			rel, err := filepath.Rel(parent, path)
			return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		}
		if within(root, store) || within(store, root) {
			return opts, errUnsafePath
		}
	}
	if s.has("python") {
		opts.Python = s.get("python")
	}
	return opts, nil
}

func (s *session) showPlan(plan bootstrap.Plan) {
	s.Components.Complete = plan.Complete()
	s.Components.PlanDigest = plan.Digest()
	s.Artifacts.PlanDigest = s.Components.PlanDigest
	s.Components.Items = make([]componentItem, 0, len(plan.Items))
	for _, item := range plan.Items {
		if !slices.Contains(componentIDs, item.Requirement.ID) {
			continue
		}
		status := known(string(item.Observation.Status), "available", "missing", "incompatible", "failed", "ready")
		reason := known(item.Observation.Reason, "missing", "incompatible", "digest_mismatch", "verification_failed", "policy_updated")
		if reason == "" && status != "available" && status != "ready" {
			reason = known(status, "missing", "incompatible")
			if reason == "" {
				reason = "verification_failed"
			}
		}
		downloads := item.Requirement.DownloadBytes
		if status == "available" {
			downloads = 0
		}
		s.Components.Items = append(s.Components.Items, componentItem{item.Requirement.ID, status, reason, downloads, item.Requirement.InstalledBytes})
	}
}

func (s *session) inspectOwner() (bootstrap.OwnerRuntimeStatus, bool) {
	var owner bootstrap.OwnerRuntimeStatus
	if !s.firstInstall() {
		owner.State = "stopped"
		if s.Environment.StoreMode == "uninitialized" {
			s.Daemon.State = owner.State
		}
		return owner, true
	}
	owner, err := s.InspectOwnerStatusFn(s.ctx, s.configPath, s.root, s.runtimeAssets)
	if err != nil {
		s.block(ExitFatal, "owner_status_unavailable")
		return owner, false
	}
	// Upgrade receipt errors affect verification evidence only. Keep reporting live owner state.
	s.Daemon.State = known(owner.State, "stopped", "starting", "ready", "stale_runtime", "stale_owner", "mismatch", "unknown")
	if s.Daemon.State == "" {
		s.Daemon.State = "unknown"
	}
	s.Daemon.OwnerLocked = owner.OwnerLocked
	s.Daemon.OwnerFingerprint = safeHash(owner.OwnerFingerprint, false)
	s.Daemon.RunningRuntimeHash = safeHash(owner.RunningRuntimeHash, true)
	s.Daemon.StaleVersionDetected = owner.StaleVersionDetected
	s.Daemon.GraphAssetsStale = owner.GraphAssetsStale
	s.Daemon.DeveloperCheckout = owner.DeveloperCheckout
	for name, value := range map[string]string{
		"service_url": s.config.ServiceURL, "project_control_url": s.config.Control.URL, "completion_url": s.config.CompletionURL,
	} {
		if origin, err := supervisor.ValidateLoopbackURL(value); err == nil {
			s.Daemon.Endpoints[name] = origin
		}
	}
	return owner, true
}

func (s *session) liveClient(owner bootstrap.OwnerRuntimeStatus) *controlplane.Client {
	if !owner.OwnerLocked || !oneOf(owner.State, "ready", "stale_runtime") || owner.OwnerPhase == "starting" {
		return nil
	}
	url, err := controlplane.ValidateLoopbackOrigin(s.config.Control.URL)
	if err != nil {
		return nil
	}
	if owner.Record != nil {
		boundURL, err := controlplane.ValidateLoopbackOrigin(owner.Record.ProjectControlURL)
		if err != nil || boundURL != url {
			return nil
		}
	}
	cfg := s.config.Control
	cfg.URL = url
	return s.ControlClientFn(cfg)
}

func (s *session) requireClient() *controlplane.Client {
	owner, ok := s.inspectOwner()
	if !ok {
		return nil
	}
	if client := s.liveClient(owner); client != nil {
		return client
	}
	switch {
	case owner.State == "starting" || owner.OwnerPhase == "starting":
		s.busy("daemon_starting")
	case owner.State == "mismatch":
		s.block(ExitNeedsReview, "owner_mismatch")
	case owner.OwnerLocked:
		s.block(ExitNeedsReview, "control_origin_unavailable")
	default:
		s.block(ExitActionRequired, "daemon_stopped")
		s.action(confirmation, "start")
	}
	return nil
}

func (s *session) showLogs(owner bootstrap.OwnerRuntimeStatus, client *controlplane.Client) {
	var lines []string
	var err error
	switch {
	case client != nil:
		var res controlplane.ServiceMonitorSnapshot
		res, err = client.RuntimeMonitor(s.ctx, true)
		lines = res.LogTail
	case owner.State == "stopped" && s.firstInstall():
		lines, err = s.ReadLogTailFn(filepath.Join(filepath.Dir(s.configPath), "runtime-logs", "launcher.log"), 50, 64<<10)
	}
	if err != nil {
		return
	}
	for _, line := range lines[max(0, len(lines)-50):] {
		if safe := SanitizeLogLine(line, s.HomeDir); safe != "" {
			s.Artifacts.LogTail = append(s.Artifacts.LogTail, safe)
		}
	}
}

func preMutation(err error) bool {
	var controlErr *controlplane.ControlError
	return errors.As(err, &controlErr) && controlErr.IsPreMutationRejected()
}

func (s *session) controlFailure(err error) {
	var controlErr *controlplane.ControlError
	if errors.As(err, &controlErr) {
		switch {
		case controlErr.IsCode(409, "revision_conflict"):
			s.block(ExitPreflightBlocked, "revision_conflict")
			return
		case controlErr.IsPreMutationRejected():
			s.block(ExitPreflightBlocked, "control_preflight_rejected")
			return
		case controlErr.IsAuthDenied():
			s.block(ExitFatal, "control_access_denied")
			return
		}
	}
	s.block(ExitPreflightBlocked, "control_request_failed")
}
