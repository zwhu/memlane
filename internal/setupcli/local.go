package setupcli

import (
	"context"
	"slices"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

func (s *session) startAdvice(reason string) {
	s.Block(ExitActionRequired, reason)
	s.action(confirmation, "start")
}

func (s *session) runtimeBusy(reason string) {
	s.Busy(reason)
	s.action(readOnly, "doctor")
}

func (s *session) inspectLocal() (bootstrap.EnvironmentOptions, string) {
	opts, err := s.localOptions()
	if err != nil {
		s.Block(ExitFatal, "unsafe_component_environment")
		return opts, ""
	}
	status, err := s.InspectLocalRuntimeFn(s.ctx, s.configPath, s.Executable, s.runtimeAssets, opts)
	if err != nil {
		s.Block(ExitFatal, "runtime_inspection_failed")
		return opts, ""
	}
	if len(status.Plan.Items) > 0 {
		s.showPlan(status.Plan)
	}
	s.Daemon.State = status.State
	switch status.State {
	case "ready", "stopped":
		s.Components.Complete = true
		if status.State == "stopped" && s.Command != "start" && !(s.Command == "verify" && s.get("stage") == "components") {
			s.startAdvice("daemon_stopped")
		}
	case "starting":
		if s.Command != "start" {
			s.runtimeBusy("daemon_starting")
		}
	default:
		s.Block(ExitNeedsReview, "runtime_unavailable")
		s.HumanSteps = append(s.HumanSteps, "Memlane 原生运行时尚未就绪。")
	}
	if status.Detail != "" {
		s.HumanSteps = append(s.HumanSteps, SanitizeString(status.Detail, s.HomeDir))
	}
	return opts, status.State
}

func (s *session) startLocal() {
	if !s.checkDisk() || !s.loadSelections() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 6*time.Minute)
	defer cancel()
	s.ctx = ctx
	opts, state := s.inspectLocal()
	switch state {
	case "stopped", "starting":
		if err := s.StartLocalRuntimeFn(ctx, s.configPath, s.Executable, s.runtimeAssets, opts); err != nil {
			s.Block(ExitNeedsReview, "runtime_start_failed")
			s.HumanSteps = append(s.HumanSteps, SanitizeString(err.Error(), s.HomeDir))
			return
		}
		// First launch publishes the config during startup.
		if !s.loadPaths() {
			return
		}
	case "ready":
	default:
		return
	}
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	if !owner.OwnerLocked || owner.State != "ready" {
		s.ownerAdvice(owner)
		if s.ExitCode == ExitOK {
			s.Block(ExitNeedsReview, "runtime_owner_unconfirmed")
		}
		return
	}
	s.Components.Complete = true
}

func ownerCurrent(owner bootstrap.OwnerRuntimeStatus, bundled string) bool {
	return owner.State == "ready" && owner.OwnerLocked && owner.OwnerPhase != "starting" &&
		!owner.StaleVersionDetected && !owner.GraphAssetsStale && bundled != "" && owner.RunningRuntimeHash == bundled
}

func (s *session) ownerAdvice(owner bootstrap.OwnerRuntimeStatus) {
	switch {
	case owner.State == "mismatch":
		s.Block(ExitNeedsReview, "owner_mismatch")
	case owner.State == "starting" || owner.OwnerPhase == "starting":
		s.runtimeBusy("daemon_starting")
	case owner.StaleVersionDetected:
		s.Artifacts.OwnerFingerprint = s.Daemon.OwnerFingerprint
		s.Block(ExitActionRequired, "stale_daemon_runtime")
		s.action(readOnly, "repair", "stale-daemon", "--dry-run")
		if fp := s.Daemon.OwnerFingerprint; fp != "" {
			s.action(confirmation, "repair", "stale-daemon", "--apply", "--owner-fingerprint", fp)
		}
	case owner.State == "stale_owner":
		s.Block(ExitActionRequired, "stale_owner_receipt")
		s.action(readOnly, "repair", "stale-owner", "--dry-run")
		s.action(confirmation, "repair", "stale-owner", "--apply")
	case owner.State == "stopped" && s.Components.Complete:
		s.startAdvice("daemon_stopped")
	}
}

func (s *session) verify() {
	stage := s.get("stage")
	if stage == "connection" {
		if s.config.Control.PluginDir == "" || s.has("agent") && s.useHostHooks(s.get("agent")) {
			s.verifyHostHooks()
		} else {
			s.verifyConnections()
		}
		return
	}
	if !s.loadSelections() {
		return
	}
	if s.Environment.StoreMode == "external_readonly" {
		s.Block(ExitActionRequired, "first_install_config_required")
		return
	}
	_, state := s.inspectLocal()
	if state != "ready" || stage == "components" || !s.has("expect-runtime-current") {
		return
	}
	owner, ok := s.inspectOwner()
	if ok && !ownerCurrent(owner, s.App.BundledRuntimeHash) {
		s.Block(ExitActionRequired, "runtime_not_current")
		s.ownerAdvice(owner)
	}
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
