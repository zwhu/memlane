package bridge

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func TestParseAntigravityModels(t *testing.T) {
	raw := []byte(`{
		"conversation_id": "",
		"status": "SUCCESS",
		"duration_seconds": 0,
		"num_turns": 0,
		"usage": {"total_tokens": 0},
		"command": {
			"name": "models",
			"data": {
				"models": [
					{"id": "gemini-4-neon-high", "label": "Gemini 4 Neon (High)"},
					{"id": "gemini-4-neon-xhigh", "label": "Gemini 4 Neon (XHigh)"},
					{"id": "gemini-4-neon-medium", "label": "Gemini 4 Neon (Medium)"},
					{"id": "gemini-4-neon-low", "label": "Gemini 4 Neon (Low)"},
					{"id": "gemini-4-carbon-medium", "label": "Gemini 4 Carbon (Medium)"},
					{"id": "gemini-4-carbon-high", "label": "Gemini 4 Carbon (High)"},
					{"id": "gemini-4-carbon-low", "label": "Gemini 4 Carbon (Low)"},
					{"id": "gemini-pro-orchestrator-neon", "label": "Orchestrator (Neon)"},
					{"id": "claude-opus-5-5-low", "label": "Claude Opus 5.5 (Low)"},
					{"id": "claude-opus-5-5-medium", "label": "Claude Opus 5.5 (Medium)"},
					{"id": "claude-opus-5-5-high", "label": "Claude Opus 5.5 (High)"},
					{"id": "qwen-max", "label": "Qwen Max"},
					{"id": "tier-test-max", "label": "Tier Test (Max)"},
					{"id": "tier-test-none", "label": "Tier Test (None)"},
					{"id": "tier-test-minimal", "label": "Tier Test (Minimal)"},
					{"id": "tier-test-xhigh", "label": "Tier Test (XHigh)"},
					{"id": "tier-test-low", "label": "Tier Test (Low)"},
					{"id": "tier-test-medium", "label": "Tier Test (Medium)"},
					{"id": "tier-test-high", "label": "Tier Test (High)"}
				]
			}
		}
	}`)
	got, err := parseAntigravityModels(raw)
	must(t, err)
	want := []ModelOption{
		{
			Model:                  "gemini-4-neon",
			DisplayName:            "Gemini 4 Neon",
			ReasoningEfforts:       []string{"low", "medium", "high", "xhigh"},
			DefaultReasoningEffort: "high",
		},
		{
			Model:                  "gemini-4-carbon",
			DisplayName:            "Gemini 4 Carbon",
			ReasoningEfforts:       []string{"low", "medium", "high"},
			DefaultReasoningEffort: "medium",
		},
		{
			Model:            "gemini-pro-orchestrator-neon",
			DisplayName:      "Orchestrator (Neon)",
			ReasoningEfforts: []string{},
		},
		{
			Model:                  "claude-opus-5-5",
			DisplayName:            "Claude Opus 5.5",
			ReasoningEfforts:       []string{"low", "medium", "high"},
			DefaultReasoningEffort: "low",
		},
		{
			Model:            "qwen-max",
			DisplayName:      "Qwen Max",
			ReasoningEfforts: []string{},
		},
		{
			Model:                  "tier-test",
			DisplayName:            "Tier Test",
			ReasoningEfforts:       []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"},
			DefaultReasoningEffort: "max",
		},
	}
	check(t, len(got) == len(want), "len(got) = %d, want %d (%+v)", len(got), len(want), got)
	for i := range want {
		if got[i].Model != want[i].Model || got[i].Provider != want[i].Provider ||
			got[i].DisplayName != want[i].DisplayName ||
			got[i].DefaultReasoningEffort != want[i].DefaultReasoningEffort ||
			!slices.Equal(got[i].ReasoningEfforts, want[i].ReasoningEfforts) {
			t.Errorf("option[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestParseAntigravityModelsRejectsInvalidJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"malformed", "{not-json"},
		{"error status", `{"status":"ERROR","command":{"name":"models","data":{"models":[]}}}`},
		{"missing models", `{"status":"SUCCESS","command":{"name":"models","data":{}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseAntigravityModels([]byte(tc.raw))
			requireBridgeError(t, err, "catalog_invalid_response")
		})
	}
}

func TestListAntigravityModelOptions(t *testing.T) {
	root := t.TempDir()
	realHome, err := filepath.EvalSymlinks(root)
	must(t, err)
	agyConfig := filepath.Join(root, ".gemini", "config")
	must(t, os.MkdirAll(agyConfig, 0o700))
	testFile(t, filepath.Join(root, ".gemini", "antigravity-cli", "settings.json"), `{"model":"Gemini 4 Neon (XHigh)"}`, 0o600)

	exe := filepath.Join(root, "agy")
	script := `#!/bin/sh
set -eu
if [ "$1" != "--output-format" ] || [ "$2" != "json" ] || [ "$3" != "models" ]; then
  echo "bad args: $*" >&2
  exit 11
fi
if [ "$HOME" != ` + shellQuote(realHome) + ` ]; then
  echo "bad home: $HOME" >&2
  exit 12
fi
if [ "$MEMLANE_PROCESSING_SESSION" != "1" ]; then
  echo "missing MEMLANE_PROCESSING_SESSION" >&2
  exit 13
fi
cwd=$(pwd -P)
if [ "$cwd" = ` + shellQuote(realHome) + ` ]; then
  echo "cwd not isolated: $cwd" >&2
  exit 14
fi
echo "Loading models..." >&2
printf '%s\n' '{"conversation_id":"","status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-4-neon-high","label":"Gemini 4 Neon (High)"},{"id":"gemini-4-neon-low","label":"Gemini 4 Neon (Low)"},{"id":"gemini-pro-orchestrator-neon","label":"Orchestrator (Neon)"}]}}}'
`
	testFile(t, exe, script, 0o700)

	options, err := ListModelOptions(t.Context(), agents.HostAntigravity, exe, agyConfig)
	must(t, err)
	check(t, len(options) == 2, "options = %+v", options)
	check(t, options[0].Model == "gemini-4-neon" && options[0].Provider == "" &&
		options[0].DisplayName == "Gemini 4 Neon" &&
		options[0].DefaultReasoningEffort == "high" &&
		slices.Equal(options[0].ReasoningEfforts, []string{"low", "high"}),
		"options[0] = %+v", options[0])
	check(t, options[1].Model == "gemini-pro-orchestrator-neon" &&
		options[1].DisplayName == "Orchestrator (Neon)" &&
		len(options[1].ReasoningEfforts) == 0,
		"options[1] = %+v", options[1])

	// Process failure surfaces as antigravity_process_failed.
	failExe := filepath.Join(root, "agy-fail")
	testFile(t, failExe, "#!/bin/sh\necho 'Please sign in' >&2\nexit 1\n", 0o700)
	_, err = ListModelOptions(t.Context(), agents.HostAntigravity, failExe, agyConfig)
	requireBridgeError(t, err, "antigravity_process_failed")
	if strings.Contains(err.Error(), "sign in") {
		t.Fatalf("raw stderr leaked into error: %v", err)
	}
}
