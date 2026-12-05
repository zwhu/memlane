package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
	"github.com/zwhu/memlane/kit/daemon"
)

type agentModelDefaultsView struct {
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	Source              string `json:"source,omitempty"`
	ConfigurationSource string `json:"configuration_source,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
}

type agentBridgeProfileView struct {
	Mode           string `json:"mode"`
	BridgeKind     string `json:"bridge_kind"`
	BridgeProvider string `json:"bridge_provider,omitempty"`
	Model          string `json:"model"`
}

func sanitizeAgentDefaults(in agentModelDefaultsView, secrets []string) (agentModelDefaultsView, bool) {
	if strings.TrimSpace(in.Model) == "" {
		return agentModelDefaultsView{}, false
	}
	for _, value := range []string{
		in.Model, in.Provider, in.Source, in.ConfigurationSource,
		in.ReasoningEffort, in.ThinkingLevel, in.ServiceTier,
	} {
		if value == "" {
			continue
		}
		if containsCredential(value, secrets) || daemon.RedactLogLine(value) != value {
			return agentModelDefaultsView{}, false
		}
	}
	return in, true
}

func readHostModelDefaults(host agents.DetectedHost, opts agents.DiscoveryOptions, modelOpts agents.ModelDefaultsOptions, credentials []string) (agentModelDefaultsView, bool) {
	profileDir := host.ProfileDir
	if profileDir == "" {
		profileDir = agents.DefaultProfileDir(host.Kind, opts)
	}
	var defaults agents.ModelDefaults
	var err error
	if host.Kind == agents.HostAntigravity {
		if !filepath.IsAbs(host.Executable) || !filepath.IsAbs(profileDir) {
			return agentModelDefaultsView{}, false
		}
		if _, err = filepath.EvalSymlinks(host.Executable); err != nil {
			return agentModelDefaultsView{}, false
		}
		resolvedHome, resolveErr := filepath.EvalSymlinks(profileDir)
		if resolveErr != nil {
			return agentModelDefaultsView{}, false
		}
		st, statErr := os.Stat(resolvedHome)
		if statErr != nil || !st.IsDir() {
			return agentModelDefaultsView{}, false
		}
		defaults, err = agents.ReadModelDefaults(host.Kind, resolvedHome, modelOpts)
	} else {
		runtime, runtimeErr := agents.CheckBridgeRuntime(host.Kind, host.Executable, profileDir, modelOpts)
		if runtimeErr != nil {
			return agentModelDefaultsView{}, false
		}
		defaults, err = agents.ReadModelDefaults(host.Kind, runtime.Home, modelOpts)
	}
	if err != nil || defaults.Model == "" {
		return agentModelDefaultsView{}, false
	}
	return publicAgentDefaults(defaults, credentials)
}

func publicAgentDefaults(defaults agents.ModelDefaults, credentials []string) (agentModelDefaultsView, bool) {
	return sanitizeAgentDefaults(agentModelDefaultsView{
		Model:               defaults.Model,
		Provider:            defaults.Provider,
		Source:              defaults.Source,
		ConfigurationSource: defaults.ConfigurationSource,
		ReasoningEffort:     defaults.ReasoningEffort,
		ThinkingLevel:       defaults.ThinkingLevel,
		ServiceTier:         defaults.ServiceTier,
	}, credentials)
}

func detectGenerationBridges(opts agents.DiscoveryOptions, credentials []string) ([]string, map[string]agentModelDefaultsView, map[string]agentBridgeProfileView, []string) {
	processing := []string{}
	catalogKinds := []string{}
	agentDefaults := map[string]agentModelDefaultsView{}
	agentBridges := map[string]agentBridgeProfileView{}
	// Always isolate session environment variables so GET /api/generation reads
	// stable CLI defaults without copying session state_*.sqlite databases.
	modelOpts := agents.ModelDefaultsOptions{Environ: func(string) string { return "" }}
	for _, host := range agents.DetectHosts(opts) {
		if !host.Detected || !host.SupportsProcessingCLI || host.Executable == "" {
			continue
		}
		processing = append(processing, host.Kind)
		defaults, ok := readHostModelDefaults(host, opts, modelOpts, credentials)
		if host.Kind == agents.HostCodex || host.Kind == agents.HostTraeX || host.Kind == agents.HostPi {
			// A usable login can enumerate its catalogue even without a usable default model.
			authenticated := ok
			if !authenticated {
				_, err := agents.CheckBridgeRuntime(host.Kind, host.Executable, host.ProfileDir, modelOpts)
				authenticated = err == nil
			}
			if authenticated {
				catalogKinds = append(catalogKinds, host.Kind)
			}
		}
		if !ok {
			continue
		}
		agentDefaults[host.Kind] = defaults
		bridge := agentBridgeProfileView{
			Mode:       "agent_bridge",
			BridgeKind: host.Kind,
			Model:      defaults.Model,
		}
		// domain.ValidateGenerationProfile requires bridge_provider only for pi
		// and rejects non-empty bridge_provider for fixed-provider CLIs.
		if host.Kind == agents.HostPi {
			bridge.BridgeProvider = defaults.Provider
		}
		agentBridges[host.Kind] = bridge
	}
	return processing, agentDefaults, agentBridges, catalogKinds
}

func detectBridgeDefaultsForKind(opts agents.DiscoveryOptions, kind string, credentials []string) (agentModelDefaultsView, bool) {
	if kind == "" {
		return agentModelDefaultsView{}, false
	}
	scoped := opts
	scoped.Kinds = []string{kind}
	_, defaults, _, _ := detectGenerationBridges(scoped, credentials)
	val, ok := defaults[kind]
	return val, ok
}

func (s *Server) startEphemeralProbeBridge(p domain.GenerationProfile) (*completion.Server, string, string, *atomic.Bool, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, "", "", nil, err
	}
	probeToken := hex.EncodeToString(secret[:])
	candidate := AgentCompletionProfile(p, s.cfg.DiscoveryOptions, false)
	baseExecutor := s.probeBridgeExecutor
	if baseExecutor == nil {
		baseExecutor = bridge.Execute
	}
	var cleanupUnknown atomic.Bool
	probeSrv, srvErr := completion.NewServer(completion.Config{
		Token: probeToken,
		Gate:  completion.StaticProfileGate{Profile: candidate},
		Executor: func(ctx context.Context, opts bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			out, err := baseExecutor(ctx, opts, req)
			if isCleanupUnknownError(err) {
				cleanupUnknown.Store(true)
			}
			return out, err
		},
	})
	if srvErr != nil {
		return nil, "", "", nil, srvErr
	}
	addr, listenErr := probeSrv.StartLoopback("127.0.0.1:0")
	if listenErr != nil {
		return nil, "", "", nil, listenErr
	}
	return probeSrv, probeToken, addr, &cleanupUnknown, nil
}

func stopProbeBridge(server *completion.Server) error {
	if server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ephemeralBridgeStopTimeout)
	defer cancel()
	return server.Shutdown(ctx)
}

func isSubprocessGroupCleanupFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return isCleanupUnknownError(err) ||
		strings.Contains(msg, "_process_cleanup_unknown") ||
		strings.Contains(msg, "did not exit") || strings.Contains(msg, "signal Cognee subprocess group")
}
