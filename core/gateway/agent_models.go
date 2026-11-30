package gateway

import (
	"context"
	"net/http"
	"slices"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func agentCLI(opts agents.DiscoveryOptions, kind string) (executable, home string) {
	opts.Kinds = []string{kind}
	if hosts := agents.DetectHosts(opts); len(hosts) > 0 {
		executable, home = hosts[0].Executable, hosts[0].ProfileDir
	}
	if home == "" {
		home = agents.DefaultProfileDir(kind, opts)
	}
	return executable, home
}

// AgentCompletionProfile builds the same selected model for the probe and daemon.
// Follows host changes only at runtime and only for legacy/follow selections.
func AgentCompletionProfile(p domain.GenerationProfile, discovery agents.DiscoveryOptions, running bool) *completion.ActiveProfile {
	executable, home := agentCLI(discovery, p.BridgeKind)
	profile := &completion.ActiveProfile{Mode: p.Mode, BridgeKind: p.BridgeKind, BridgeProvider: p.BridgeProvider,
		Model: p.Model, RouteModel: p.Model, Executable: executable, AuthHome: home, SelectionDigest: p.Digest,
		FollowAgentDefaults: running && p.AgentModelMode == ""}
	if p.MaxConcurrentRequests != nil {
		profile.MaxConcurrency = *p.MaxConcurrentRequests
	}
	if p.AgentModelMode == "custom" {
		profile.Defaults = customAgentDefaults(p)
	}
	return profile
}

func customAgentDefaults(p domain.GenerationProfile) *agents.ModelDefaults {
	defaults := &agents.ModelDefaults{Model: p.Model, Source: agents.ExplicitModelSource}
	switch p.BridgeKind {
	case agents.HostCodex:
		defaults.Provider = "openai"
	case agents.HostTraeX:
		defaults.Provider = "trae"
	case agents.HostPi:
		defaults.Provider = p.BridgeProvider
		defaults.ThinkingLevel = p.ReasoningEffort
		return defaults
	}
	defaults.ReasoningEffort = p.ReasoningEffort
	return defaults
}

func (s *Server) agentModelOptions(ctx context.Context, kind string) ([]bridge.ModelOption, error) {
	if kind != agents.HostCodex && kind != agents.HostTraeX && kind != agents.HostPi {
		return nil, domain.ErrInvalidArgument
	}
	executable, home := agentCLI(s.cfg.DiscoveryOptions, kind)
	return bridge.ListModelOptions(ctx, kind, executable, home)
}

func (s *Server) agentModels(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	models, err := s.agentModelOptions(r.Context(), kind)
	if err == domain.ErrInvalidArgument {
		writeDomainError(w, err)
		return
	}
	if err != nil {
		writeError(w, 503, "agent_catalog_unavailable", "无法读取 CLI 模型列表")
		return
	}
	writeJSON(w, 200, map[string]any{"models": models})
}

func hasModelOption(options []bridge.ModelOption, p domain.GenerationProfile) bool {
	for _, option := range options {
		if option.Model == p.Model && option.Provider == p.BridgeProvider &&
			(p.ReasoningEffort == "" || slices.Contains(option.ReasoningEfforts, p.ReasoningEffort)) {
			return true
		}
	}
	return false
}
