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
	agy := domain.GenerationProfile{Mode: "agent_bridge", BridgeKind: agents.HostAntigravity, Model: "gemini-4-neon", AgentModelMode: "custom"}
	agyCfgDefault, _, err := s.applyConfig(t.Context(), agy)
	must(t, err)
	agyFirst, err := computeApplyModelDigest(agyCfgDefault)
	must(t, err)
	agy.ReasoningEffort = "low"
	agyCfgLow, _, err := s.applyConfig(t.Context(), agy)
	must(t, err)
	agyNext, err := computeApplyModelDigest(agyCfgLow)
	must(t, err)
	if agyNext == agyFirst {
		t.Fatal("antigravity different reasoning selections share engine handoff identity")
	}
	if d := customAgentDefaults(agy); d.Provider != "google" || d.Model != "gemini-4-neon" || d.Source != agents.ExplicitModelSource || d.ReasoningEffort != "low" {
		t.Fatalf("antigravity model parameters: %+v", d)
	}
}

func TestAntigravityModelCatalogTemporarilyDisabledFollowStillWorks(t *testing.T) {
	home := t.TempDir()
	agyConfig := filepath.Join(home, ".gemini", "config")
	agyCLI := filepath.Join(home, ".gemini", "antigravity-cli")
	must(t, os.MkdirAll(agyConfig, 0o700))
	must(t, os.MkdirAll(agyCLI, 0o700))
	must(t, os.WriteFile(filepath.Join(agyCLI, "settings.json"), []byte(`{"model":"Gemini 4 Neon (XHigh)"}`), 0o600))

	marker := filepath.Join(home, "agy-invoked")
	exe := filepath.Join(home, "agy")
	script := "#!/bin/sh\n: > '" + marker + "'\nexit 0\n"
	must(t, os.WriteFile(exe, []byte(script), 0o700))

	token := filepath.Join(home, "bridge.token")
	must(t, os.WriteFile(token, []byte("private-test-bridge-token-0123456789"), 0o600))
	s, store, _ := testServer(t, func(c *Config) {
		c.Models = c.Engine.(*fakeEngine)
		c.BridgeEndpoint = "http://127.0.0.1:18000/v1"
		c.BridgeTokenFile = token
		c.DiscoveryOptions = agents.DiscoveryOptions{
			Home:    home,
			AppDirs: []string{},
			Kinds:   []string{agents.HostAntigravity},
			Environ: func(string) string { return "" },
			LookPath: func(name string) (string, error) {
				if name == "agy" {
					return exe, nil
				}
				return "", os.ErrNotExist
			},
		}
	})

	// Model catalog query for antigravity is rejected without invoking agy.
	manage(t, s, "GET", "/api/generation/agent-models?kind=antigravity", "", http.StatusBadRequest)

	// Directory omits antigravity from agent_catalog_kinds but preserves follow-CLI defaults/bridge.
	directory := decodeResponse[struct {
		Kinds    []string                          `json:"agent_catalog_kinds"`
		Defaults map[string]agentModelDefaultsView `json:"agent_defaults"`
		Bridges  map[string]agentBridgeProfileView `json:"agent_bridges"`
	}](t, manage(t, s, "GET", "/api/generation", "", http.StatusOK))
	if len(directory.Kinds) != 0 {
		t.Fatalf("agent_catalog_kinds = %+v, want empty", directory.Kinds)
	}
	if def := directory.Defaults[agents.HostAntigravity]; def.Model != "Gemini 4 Neon (XHigh)" || def.ReasoningEffort != "xhigh" {
		t.Fatalf("antigravity defaults = %+v", def)
	}
	if br := directory.Bridges[agents.HostAntigravity]; br.Model != "Gemini 4 Neon (XHigh)" || br.BridgeKind != agents.HostAntigravity {
		t.Fatalf("antigravity bridge = %+v", br)
	}

	// Follow-CLI profile can still be saved, validated, and activated.
	saved := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/agent-antigravity",
		`{"mode":"agent_bridge","bridge_kind":"antigravity","model":"Gemini 4 Neon (XHigh)"}`, http.StatusOK))
	const followTarget = `{"profile":{"id":"agent-antigravity","revision":1}}`
	validated := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate", followTarget, http.StatusOK))
	if validated["status"] != "passed" {
		t.Fatalf("antigravity follow validate: %+v", validated)
	}
	manage(t, s, "POST", "/api/generation/activate", followTarget, http.StatusOK)
	state, err := store.GetGenerationState(t.Context())
	must(t, err)
	active, err := store.GetGenerationProfile(t.Context(), state.ActiveProfileID, state.ActiveRevision)
	must(t, err)
	if active.Digest != saved.Digest || active.BridgeKind != agents.HostAntigravity || active.AgentModelMode != "" {
		t.Fatalf("active antigravity profile: %+v", active)
	}

	// Custom antigravity profile is rejected at validation without invoking agy.
	manage(t, s, "PUT", "/api/generation/profiles/agent-antigravity",
		`{"mode":"agent_bridge","bridge_kind":"antigravity","agent_model_mode":"custom","model":"gemini-4-neon","reasoning_effort":"low"}`, http.StatusOK)
	rejected := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate", `{"profile":{"id":"agent-antigravity","revision":2}}`, http.StatusOK))
	if rejected["error_code"] != "agent_catalog_unavailable" {
		t.Fatalf("disabled antigravity custom model: %+v", rejected)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("antigravity catalog disabled, but agy executable was invoked (marker err=%v)", statErr)
	}
}
