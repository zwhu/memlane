package bridge

import (
	"context"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/zwhu/memlane/kit/agents"
)

// ModelOption contains only user-visible fields from the host's model catalogue.
type ModelOption struct {
	Model                  string   `json:"model"`
	Provider               string   `json:"provider,omitempty"`
	DisplayName            string   `json:"display_name"`
	ReasoningEfforts       []string `json:"reasoning_efforts"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
}

// ListModelOptions uses only catalogue RPCs in a private workspace. Pi's set_model
// switches the private RPC session so the host can enumerate that model's levels.
func ListModelOptions(ctx context.Context, kind, executable, home string) (options []ModelOption, err error) {
	if kind != agents.HostCodex && kind != agents.HostTraeX && kind != agents.HostPi {
		return nil, fault("unsupported_generation_bridge", 400)
	}
	runtime, err := agents.CheckBridgeRuntime(kind, executable, home, agents.ModelDefaultsOptions{})
	if err != nil {
		return nil, err
	}
	opts := ExecOptions{BridgeKind: kind, Executable: runtime.Executable, LauncherDir: runtime.LauncherDir, AuthHome: runtime.Home,
		TempPrefix: "agent-catalog", ProcessingEnvKey: "AGENT_BRIDGE_PROCESSING_SESSION", Environ: os.Getenv, IdleTimeout: 10 * time.Second}
	w, err := createWorkspace(opts, "agent")
	if err != nil {
		return nil, fault("catalog_workspace_unavailable", 503)
	}
	remove := true
	defer func() {
		if remove {
			_ = os.RemoveAll(w.root)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var args, env []string
	if kind == agents.HostPi {
		if err = stagePiIdentity(opts, w); err != nil {
			return nil, err
		}
		args = []string{"--mode", "rpc", "--no-session", "--offline", "--no-extensions", "--no-context-files", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-builtin-tools", "--no-tools"}
		env = w.environment(opts, "PI_CODING_AGENT_DIR="+w.private, "PI_OFFLINE=1", "PI_TELEMETRY=0")
	} else {
		auth, _, e := readCodexAuth(opts)
		if e != nil {
			return nil, fault("catalog_auth_unavailable", 409)
		}
		if err = stageCodexAuth(opts, w, auth); err != nil {
			return nil, fault("catalog_auth_unavailable", 409)
		}
		args = []string{"app-server", "--stdio"}
		env = codexEnvironment(w, opts)
	}
	t, err := startTransport(ctx, NewActivityClock(opts.IdleTimeout), true, opts, w, kind, args, env, 8<<20, 32<<20)
	if err != nil {
		return nil, err
	}
	defer func() { remove = t.cleanup(&err) }()
	if kind == agents.HostPi {
		return listPiModels(ctx, &piRPC{transport: t})
	}
	return listAppServerModels(ctx, &rpc{transport: t})
}

func catalogText(v any) string {
	s := text(v)
	if s == "" || len(s) > 256 || strings.TrimSpace(s) != s || strings.ContainsFunc(s, unicode.IsControl) || ScrubSecrets(s) != s {
		return ""
	}
	return s
}

func listAppServerModels(ctx context.Context, r *rpc) ([]ModelOption, error) {
	if _, err := r.call(ctx, r.process.Clock, "initialize", map[string]any{"clientInfo": map[string]string{"name": "agent_model_catalog", "version": "1"}}); err != nil {
		return nil, err
	}
	if err := r.notify(ctx, r.process.Clock, "initialized", map[string]any{}); err != nil {
		return nil, err
	}
	params := map[string]any{"limit": 100}
	options := []ModelOption{}
	seen := map[string]bool{}
	for {
		page, err := r.call(ctx, r.process.Clock, "model/list", params)
		if err != nil {
			return nil, err
		}
		rows, ok := page["data"].([]any)
		if !ok {
			return nil, fault("catalog_invalid_response")
		}
		for _, row := range rows {
			m := object(row)
			if m["hidden"] == true {
				continue
			}
			option := ModelOption{Model: catalogText(m["model"]), DisplayName: catalogText(m["displayName"]), DefaultReasoningEffort: catalogText(m["defaultReasoningEffort"]), ReasoningEfforts: []string{}}
			if option.Model == "" {
				continue
			}
			if option.DisplayName == "" {
				option.DisplayName = option.Model
			}
			efforts, _ := m["supportedReasoningEfforts"].([]any)
			for _, item := range efforts {
				if effort := catalogText(object(item)["reasoningEffort"]); optionIdentifier.MatchString(effort) {
					option.ReasoningEfforts = append(option.ReasoningEfforts, effort)
				}
			}
			options = append(options, option)
		}
		cursor := text(page["nextCursor"])
		if cursor == "" {
			return options, nil
		}
		if seen[cursor] {
			return nil, fault("catalog_invalid_response")
		}
		seen[cursor] = true
		params["cursor"] = cursor
	}
}

func listPiModels(ctx context.Context, p *piRPC) ([]ModelOption, error) {
	page, err := p.call(ctx, "get_available_models", nil)
	if err != nil {
		return nil, err
	}
	rows, ok := page["models"].([]any)
	if !ok {
		return nil, fault("catalog_invalid_response")
	}
	options := []ModelOption{}
	for _, row := range rows {
		m := object(row)
		provider, model := catalogText(m["provider"]), catalogText(m["id"])
		if (provider != "deepseek" && provider != "ollama") || model == "" || m["api"] != "openai-completions" {
			continue
		}
		option := ModelOption{Provider: provider, Model: model, DisplayName: catalogText(m["name"]), ReasoningEfforts: []string{}}
		if option.DisplayName == "" {
			option.DisplayName = model
		}
		if _, err = p.call(ctx, "set_model", map[string]any{"provider": provider, "modelId": model}); err != nil {
			return nil, err
		}
		reply, err := p.call(ctx, "get_available_thinking_levels", nil)
		if err != nil {
			return nil, err
		}
		levels, ok := reply["levels"].([]any)
		if !ok {
			return nil, fault("catalog_invalid_response")
		}
		for _, raw := range levels {
			if level := catalogText(raw); optionIdentifier.MatchString(level) {
				option.ReasoningEfforts = append(option.ReasoningEfforts, level)
			}
		}
		options = append(options, option)
	}
	return options, nil
}
