package setupcli

import (
	"cmp"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller/cli"
)

func (s *session) checkDisk() bool {
	free, err := s.DiskFreeFn(s.root)
	s.Environment.DiskFreeBytes = free
	return !s.reject(err != nil, ExitFatal, "disk_space_unavailable") && !s.reject(free < diskMinimum, ExitFatal, "insufficient_disk_space")
}

func (s *session) localOptions() (bootstrap.EnvironmentOptions, error) {
	opts := bootstrap.EnvironmentOptions{Root: s.root, ProtectedStore: s.storeRoot()}
	if opts.ProtectedStore == "" && s.Environment.StoreMode == "uninitialized" {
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
		if within(s.root, store) || within(store, s.root) {
			return opts, errUnsafePath
		}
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
		status := cli.Known(string(item.Observation.Status), "available", "missing", "incompatible", "failed", "ready")
		reason := cli.Known(item.Observation.Reason, "missing", "incompatible", "digest_mismatch", "verification_failed", "policy_updated")
		if reason == "" && status != "available" && status != "ready" {
			reason = cmp.Or(cli.Known(status, "missing", "incompatible"), "verification_failed")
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
		s.Block(ExitFatal, "owner_status_unavailable")
		return owner, false
	}
	// Upgrade receipt errors affect verification evidence only. Keep reporting live owner state.
	s.Daemon.State = cmp.Or(cli.Known(owner.State, "stopped", "starting", "ready", "stale_runtime", "stale_owner", "mismatch", "unknown"), "unknown")
	s.Daemon.OwnerLocked = owner.OwnerLocked
	s.Daemon.OwnerFingerprint = cli.SafeHash(owner.OwnerFingerprint, false)
	s.Daemon.RunningRuntimeHash = cli.SafeHash(owner.RunningRuntimeHash, true)
	s.Daemon.StaleVersionDetected = owner.StaleVersionDetected
	s.Daemon.GraphAssetsStale = owner.GraphAssetsStale
	s.Daemon.DeveloperCheckout = owner.DeveloperCheckout
	for name, value := range map[string]string{
		"gateway_url": cmp.Or(s.config.GatewayURL, s.config.Control.URL), "project_control_url": s.config.Control.URL, "completion_url": s.config.CompletionURL,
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
		s.Busy("daemon_starting")
	case owner.State == "mismatch":
		s.Block(ExitNeedsReview, "owner_mismatch")
	case owner.OwnerLocked:
		s.Block(ExitNeedsReview, "control_origin_unavailable")
	default:
		s.startAdvice("daemon_stopped")
	}
	return nil
}

func (s *session) requireConnectionDirectory() (*controlplane.Client, controlplane.ConnectionsDirectory, bool) {
	client := s.requireClient()
	if client == nil {
		return nil, controlplane.ConnectionsDirectory{}, false
	}
	directory, ok := s.readConnectionDirectory(client, false)
	return client, directory, ok
}

func (s *session) readConnectionDirectory(client *controlplane.Client, force bool) (controlplane.ConnectionsDirectory, bool) {
	dir, err := client.Connections(s.ctx, force)
	return dir, s.controlOK(err)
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

func controlError(err error) *controlplane.ControlError {
	var detail *controlplane.ControlError
	errors.As(err, &detail)
	return detail
}

func preMutation(err error) bool {
	detail := controlError(err)
	return detail != nil && detail.IsPreMutationRejected()
}

func revisionConflict(err error) bool {
	return controlCode(err, 409, "revision_conflict")
}

func controlCode(err error, status int, code string) bool {
	detail := controlError(err)
	return detail != nil && detail.IsCode(status, code)
}

func (s *session) controlOK(err error) bool {
	detail := controlError(err)
	switch {
	case err == nil:
		return true
	case revisionConflict(err):
		s.Block(ExitPreflightBlocked, "revision_conflict")
	case detail != nil && detail.IsPreMutationRejected():
		s.Block(ExitPreflightBlocked, "control_preflight_rejected")
	case detail != nil && detail.IsAuthDenied():
		s.Block(ExitFatal, "control_access_denied")
	default:
		s.Block(ExitPreflightBlocked, "control_request_failed")
	}
	return false
}
