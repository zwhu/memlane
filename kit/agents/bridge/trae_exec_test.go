package bridge

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func (h cliHarness) traeExec() {
	private := os.Getenv("TRAE_HOME")
	raw, err := os.ReadFile(filepath.Join(private, "traecli.toml"))
	cliRequire(err == nil)
	for _, value := range []string{
		"minimal_mode = true", "harness_mode = \"codex\"", "approval_policy = \"never\"",
		"model = \"model-1\"", "model_provider = \"trae\"", "model_reasoning_effort = \"high\"", "service_tier = \"fast\"",
		"[permissions.test_profile.filesystem]", "\"/\" = \"deny\"", "[permissions.test_profile.network]", "enabled = false",
	} {
		cliRequire(strings.Contains(string(raw), value))
	}
	instructions, err := os.ReadFile(filepath.Join(filepath.Dir(private), "instructions.txt"))
	cliRequire(err == nil && strings.Contains(string(instructions), "Required output schema: "))
	cliRequire(slices.Equal(h.args[:len(h.args)-2], []string{
		"exec", "--strict-config", "--ephemeral", "--skip-git-repo-check", "--ignore-rules", "--json",
		"--disallowed-tool", "exec", "--disallowed-tool", "wait", "--output-schema",
	}) && h.args[len(h.args)-1] == "-")
	auth, err := os.Lstat(filepath.Join(os.Getenv("TRAECLI_HOME"), "auth.json"))
	cliRequire(err == nil && auth.Mode().IsRegular() && auth.Mode().Perm() == 0o600)
	var schema map[string]any
	content, err := os.ReadFile(h.args[len(h.args)-2])
	cliRequire(err == nil && decode(content, &schema) == nil)
	cliRequire(h.input.Scan() && h.input.Text() == encodeJSON([]Message{{"user", "sample"}}) && !h.input.Scan() && h.input.Err() == nil)
	cliEmit(map[string]any{"type": "thread.started", "thread_id": "thread"})
	cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "error", "message": "Code Mode is unavailable because code-mode host is disabled."}})
	cliEmit(map[string]any{"type": "turn.started"})
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliEmit(map[string]any{"type": "item.updated", "item": map[string]any{"type": "reasoning", "id": "r1", "text": "thinking"}})
		h.deadlineGate("end")
	case "cancel", "exec-timeout":
		h.spawnGrandchild()
	case "exec-other-thread":
		cliEmit(map[string]any{"type": "item.completed", "thread_id": "other", "item": map[string]any{"type": "agent_message"}})
	case "exec-tool":
		cliEmit(map[string]any{"type": "item.started", "item": map[string]any{"type": "command_execution"}})
	case "exec-error":
		cliEmit(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "private text"}})
	case "exec-context-limit":
		cliEmit(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "TRAE CLI ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."}})
	case "exec-model-switch":
		cliEmit(map[string]any{"type": "item.started", "item": map[string]any{"type": "model_reroute"}})
	case "exec-unknown":
		cliEmit(map[string]any{"type": "item.updated", "item": map[string]any{"type": "new_protocol_entry"}})
	case "exec-bad-schema":
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": "bad schema"}})
	case "exec-no-final":
	default:
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "reasoning", "text": "ignored"}})
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": encodeJSON(outputValue(schema))}})
	}
	cliEmit(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 12, "output_tokens": 5}})
}

func TestTraeExecCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, want, code string
		structured       bool
	}{
		{name: "exec-normal-text", want: "hello"},
		{name: "exec-normal-schema", want: "{\"ok\":true}", structured: true},
		{name: "exec-bad-schema", code: "codex_schema_failed", structured: true},
		{name: "exec-no-final", code: "codex_model_failed"},
		{name: "exec-tool", code: "codex_unexpected_tool_execution"},
		{name: "exec-error", code: "codex_model_failed"},
		{name: "exec-context-limit", code: "codex_context_exceeded"},
		{name: "exec-model-switch", code: "codex_model_or_permissions_changed"},
		{name: "exec-unknown", code: "codex_event_unrecognized"},
		{name: "exec-other-thread", code: "codex_event_identity_invalid"},
		{name: "exec-timeout", code: "codex_timeout"},
		{name: "exec-unknown-version", code: "traex_tools_not_isolated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := cliOptions(t, "traex", tc.name)
			opts.WorkspaceRoot = t.TempDir()
			if tc.name == "exec-timeout" {
				opts.IdleTimeout = 300 * time.Millisecond
			}
			var usage string
			opts.OnTrace = func(ev TraceEvent) {
				if ev.Event == "codex_token_usage" {
					usage = ev.LastInputTokens
				}
			}
			out, err := Execute(context.Background(), opts, makeRequest(t, tc.structured))
			if tc.code != "" {
				requireBridgeError(t, err, tc.code)
			} else if err != nil || out != tc.want || usage != "12" {
				t.Fatalf("value %q usage %q error %v", out, usage, err)
			}
			files, err := os.ReadDir(opts.WorkspaceRoot)
			if err != nil || len(files) != 0 {
				t.Fatalf("temporary workspace left behind: %v %v", files, err)
			}
		})
	}
}
