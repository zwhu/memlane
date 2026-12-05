package setupcli

import (
	"slices"

	"github.com/zwhu/memlane/internal/controlplane"
)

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
		s.block(ExitActionRequired, "first_install_config_required")
		return
	}
	_, state := s.inspectLocal()
	if state != "ready" || stage == "components" || !s.has("expect-runtime-current") {
		return
	}
	owner, ok := s.inspectOwner()
	if ok && !ownerCurrent(owner, s.App.BundledRuntimeHash) {
		s.block(ExitActionRequired, "runtime_not_current")
		s.ownerAdvice(owner)
	}
}

func (s *session) verifyConnections() {
	client := s.requireClient()
	if client == nil || !s.loadSelections() {
		return
	}
	dir, err := client.Connections(s.ctx, true)
	if err != nil {
		s.controlFailure(err)
		return
	}
	targets := controlplane.ConnectionsDirectory{Revision: dir.Revision}
	missing := slices.Clone(s.Environment.SelectedAgents)
	if s.has("agent") {
		missing = []string{s.get("agent")}
	}
	for _, row := range dir.Connections {
		if !isAgent(row.Kind) || s.has("agent") && row.Kind != s.get("agent") {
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
		s.block(ExitActionRequired, "connection_target_unavailable")
	}
}
