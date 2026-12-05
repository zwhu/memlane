package gateway

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestCustomModelValidationAndHandoff(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	must(t, os.Mkdir(codexHome, 0700))
	must(t, os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte("{}"), 0600))
	// No configured default. The authenticated catalogue remains usable.
	exe := filepath.Join(home, "codex")
	must(t, os.WriteFile(exe, []byte(`#!/bin/sh
read -r init
echo '{"id":1,"result":{}}'
read -r initialized
read -r request
echo '{"id":2,"result":{"data":[{"model":"small","displayName":"Small","supportedReasoningEfforts":[{"reasoningEffort":"low"}]}],"nextCursor":"second"}}'
read -r request
echo '{"id":3,"result":{"data":[{"model":"fixed","displayName":"Fixed","supportedReasoningEfforts":[]}],"nextCursor":null}}'
`), 0700))
	token := filepath.Join(home, "bridge.token")
	must(t, os.WriteFile(token, []byte("private-test-bridge-token-0123456789"), 0600))
	s, store, _ := testServer(t, func(c *Config) {
		c.Models = c.Engine.(*fakeEngine)
		c.BridgeEndpoint = "http://127.0.0.1:18000/v1"
		c.BridgeTokenFile = token
		c.DiscoveryOptions = agents.DiscoveryOptions{Home: home, AppDirs: []string{}, Environ: func(string) string { return "" }, LookPath: func(name string) (string, error) {
			if name == "codex" {
				return exe, nil
			}
			return "", os.ErrNotExist
		}}
	})
	list := decodeResponse[struct {
		Models []bridge.ModelOption `json:"models"`
	}](t, manage(t, s, "GET", "/api/generation/agent-models?kind=codex", "", 200))
	if len(list.Models) != 2 || list.Models[0].ReasoningEfforts[0] != "low" {
		t.Fatalf("catalogue: %+v", list)
	}
	directory := decodeResponse[struct {
		Kinds    []string       `json:"agent_catalog_kinds"`
		Defaults map[string]any `json:"agent_defaults"`
	}](t, manage(t, s, "GET", "/api/generation", "", 200))
	if len(directory.Kinds) != 1 || directory.Kinds[0] != "codex" || directory.Defaults["codex"] != nil {
		t.Fatalf("catalogue without default: %+v", directory)
	}
	before, err := store.GetGenerationState(t.Context())
	must(t, err)
	save := func(effort string) generationView {
		return decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/agent-codex",
			`{"mode":"agent_bridge","bridge_kind":"codex","agent_model_mode":"custom","model":"small","reasoning_effort":"`+effort+`"}`, 200))
	}
	first := save("low")
	const target = `{"profile":{"id":"agent-codex","revision":1}}`
	manage(t, s, "POST", "/api/generation/activate", target, http.StatusConflict)
	response := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate", target, 200))
	if response["status"] != "passed" {
		t.Fatalf("probe: %+v", response)
	}
	snapshot := response["agent_defaults"].(map[string]any)
	if snapshot["model"] != "small" || snapshot["reasoning_effort"] != "low" {
		t.Fatalf("probe snapshot: %+v", snapshot)
	}
	state, err := store.GetGenerationState(t.Context())
	must(t, err)
	if state.ActiveProfileID != before.ActiveProfileID || state.ActiveRevision != before.ActiveRevision {
		t.Fatal("probe changed active")
	}
	manage(t, s, "POST", "/api/generation/activate", target, 200)
	state, err = store.GetGenerationState(t.Context())
	must(t, err)
	p, err := store.GetGenerationProfile(t.Context(), state.ActiveProfileID, state.ActiveRevision)
	must(t, err)
	if p.Digest != first.Digest || p.ReasoningEffort != "low" || p.AgentModelMode != "custom" {
		t.Fatalf("active: %+v", p)
	}
	saved := save("high")
	if saved.Digest == first.Digest {
		t.Fatal("effort-only edit reused validated digest")
	}
	const bad = `{"profile":{"id":"agent-codex","revision":2}}`
	rejected := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate", bad, 200))
	if rejected["error_code"] != "agent_model_option_unavailable" {
		t.Fatalf("unlisted level: %+v", rejected)
	}
	manage(t, s, "POST", "/api/generation/activate", bad, 409)
	state, err = store.GetGenerationState(t.Context())
	must(t, err)
	if state.ActiveRevision != first.Revision {
		t.Fatal("failed candidate replaced active")
	}
}

func TestCustomModelEffortContributesToEngineIdentity(t *testing.T) {
	s, _, _ := testServer(t, nil)
	p := domain.GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "model", AgentModelMode: "custom"}
	cfg, _, err := s.applyConfig(t.Context(), p)
	must(t, err)
	first, err := computeApplyModelDigest(cfg)
	must(t, err)
	if _, explicit := cfg["reasoning_effort"]; explicit {
		t.Fatal("model default must omit effort")
	}
	p.ReasoningEffort = "off"
	cfg, _, err = s.applyConfig(t.Context(), p)
	must(t, err)
	next, err := computeApplyModelDigest(cfg)
	must(t, err)
	if next == first {
		t.Fatal("different reasoning selections share engine handoff identity")
	}
	if d := customAgentDefaults(p); d.ThinkingLevel != "off" || d.ReasoningEffort != "" {
		t.Fatalf("pi model parameters: %+v", d)
	}
}
