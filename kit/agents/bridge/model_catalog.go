package bridge

import (
	"cmp"
	"context"
	"os"
	"slices"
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
	driver := catalogDriver
	driver.kind = kind
	driver.combinedFrameError = kind != agents.HostCodex
	if kind == agents.HostPi {
		driver.args, driver.rpcProtocol = piRPCArgs, piRPCProtocol
	}
	w, err := driver.workspace(opts)
	if err != nil {
		return nil, err
	}
	defer w.close(&err)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if kind == agents.HostPi {
		if err = stagePiIdentity(opts, w); err != nil {
			return nil, err
		}
	} else {
		auth, e := agents.SafeReadFile(codexAuthPath(opts), 1<<20)
		if e != nil || stageCodexAuth(opts, w, auth) != nil {
			return nil, fault("catalog_auth_unavailable", 409)
		}
	}
	t, err := w.start(ctx, opts, NewActivityClock(opts.IdleTimeout))
	if err != nil {
		return nil, err
	}
	r := &rpc{transport: t}
	if kind == agents.HostPi {
		return listPiModels(ctx, r)
	}
	return listAppServerModels(ctx, r)
}

func catalogText(v any) string {
	s := text(v)
	if s == "" || len(s) > 256 || strings.TrimSpace(s) != s || strings.ContainsFunc(s, unicode.IsControl) || ScrubSecrets(s) != s {
		return ""
	}
	return s
}

func listAppServerModels(ctx context.Context, r *rpc) ([]ModelOption, error) {
	if _, err := r.initialize(ctx, r.process.Clock, "agent_model_catalog", false); err != nil {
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
			model := catalogText(m["model"])
			if model == "" {
				continue
			}
			option := ModelOption{Model: model, DisplayName: cmp.Or(catalogText(m["displayName"]), model),
				DefaultReasoningEffort: catalogText(m["defaultReasoningEffort"]), ReasoningEfforts: []string{}}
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

func listPiModels(ctx context.Context, p *rpc) ([]ModelOption, error) {
	page, err := p.call(ctx, p.process.Clock, "get_available_models", nil)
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
		option := ModelOption{Provider: provider, Model: model, DisplayName: cmp.Or(catalogText(m["name"]), model), ReasoningEfforts: []string{}}
		if _, err = p.call(ctx, p.process.Clock, "set_model", map[string]any{"provider": provider, "modelId": model}); err != nil {
			return nil, err
		}
		reply, err := p.call(ctx, p.process.Clock, "get_available_thinking_levels", nil)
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
		if len(option.ReasoningEfforts) > 0 {
			if state, stateErr := p.call(ctx, p.process.Clock, "get_state", nil); stateErr == nil {
				if def := catalogText(state["thinkingLevel"]); optionIdentifier.MatchString(def) && slices.Contains(option.ReasoningEfforts, def) {
					option.DefaultReasoningEffort = def
				}
			}
		}
		options = append(options, option)
	}
	return options, nil
}
