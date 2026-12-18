package bridge

import (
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
	switch h.scenario {
	case "exec-stderr-model-unavailable":
		_, _ = os.Stderr.WriteString("Error: thread/start: thread/start failed: model `DeepSeek-V4.1-Flash` is unavailable because its metadata could not be resolved (code -32600)\n")
		os.Exit(1)
	case "exec-stderr-benign-crash":
		_, _ = os.Stderr.WriteString("WARN: starting isolated worker\n")
		os.Exit(1)
	}
	cliEmit(map[string]any{"type": "thread.started", "thread_id": "thread"})
	cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "error", "message": "Code Mode is unavailable because code-mode host is disabled."}})
	cliEmit(map[string]any{"type": "turn.started"})
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliEmit(map[string]any{"type": "item.updated", "item": map[string]any{"type": "reasoning", "id": "r1", "text": "thinking"}})
		h.deadlineGate("end")
	case "cancel", "exec-timeout":
		h.withGrandchild(nil)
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
	case "exec-marketplace-warning":
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "error", "message": "Failed to set up built-in plugin marketplace `traex-bd-plugins`: Git timed out after 30 seconds; keeping existing cache"}})
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": encodeJSON(outputValue(schema))}})
	case "exec-reconnect-recover":
		cliEmit(map[string]any{"type": "error", "message": "Reconnecting... 1/5 (stream disconnected before completion: EOF)"})
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": encodeJSON(outputValue(schema))}})
	case "exec-upstream-error":
		cliEmit(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "Selected model is at capacity. Please try a different model."}})
	case "exec-rate-limited":
		cliEmit(map[string]any{"type": "error", "message": "rate limit exceeded: 429 Too Many Requests"})
	default:
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "reasoning", "text": "ignored"}})
		cliEmit(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": encodeJSON(outputValue(schema))}})
	}
	cliEmit(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 12, "output_tokens": 5}})
}

func TestTraeExecCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		structured bool
	}{
		{"normal-text", "", false}, {"normal-schema", "", true}, {"bad-schema", "codex_schema_failed", true},
		{"no-final", "codex_model_failed", false}, {"tool", "codex_unexpected_tool_execution", false},
		{"error", "codex_model_failed", false}, {"context-limit", "codex_context_exceeded", false},
		{"model-switch", "codex_model_or_permissions_changed", false}, {"unknown", "codex_event_unrecognized", false},
		{"other-thread", "codex_event_identity_invalid", false}, {"timeout", "codex_timeout", false},
		{"tools-not-isolated", "traex_tools_not_isolated", false},
		{"marketplace-warning", "", false}, {"reconnect-recover", "", false},
		{"upstream-error", "codex_upstream_error", false}, {"rate-limited", "codex_rate_limited", false},
		{"stderr-model-unavailable", "codex_model_unavailable", false}, {"stderr-benign-crash", "codex_transport_closed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := cliOptions(t, "traex", "exec-"+tc.name)
			opts.WorkspaceRoot = t.TempDir()
			if tc.name == "timeout" {
				opts.IdleTimeout = 300 * time.Millisecond
			}
			var usage string
			var turnErrors []TraceEvent
			opts.OnTrace = func(ev TraceEvent) {
				if ev.Event == "codex_token_usage" {
					usage = ev.LastInputTokens
				}
				if ev.Event == "codex_turn_error" {
					turnErrors = append(turnErrors, ev)
				}
			}
			out, err := Execute(t.Context(), opts, makeRequest(t, tc.structured))
			requireCompletion(t, out, err, tc.code, tc.structured)
			check(t, tc.code != "" || usage == "12", "input token usage: %q", usage)
			if tc.name == "reconnect-recover" {
				check(t, len(turnErrors) == 1 && turnErrors[0].Code == "codex_stream_disconnected" && turnErrors[0].WillRetry,
					"expected retryable codex_turn_error trace, got %+v", turnErrors)
			}
			if tc.name == "upstream-error" {
				check(t, len(turnErrors) == 1 && turnErrors[0].Code == "codex_upstream_error" && !turnErrors[0].WillRetry,
					"expected terminal codex_turn_error trace, got %+v", turnErrors)
			}
			files, err := os.ReadDir(opts.WorkspaceRoot)
			check(t, err == nil && len(files) == 0, "temporary workspace left behind: %v %v", files, err)
		})
	}
}

func TestTraeExecFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		msg       string
		wantCode  string
		wantStat  int
		wantClass FaultClass
	}{
		{"context_window", "TRAE CLI ran out of room in the model's context window. Start a new thread or clear earlier history before retrying.", "codex_context_exceeded", 400, FaultContextExceeded},
		{"rate_limit", "We're sorry, your requests have exceeded the rate limit.", "codex_rate_limited", 429, FaultRateLimited},
		{"quota_exceeded", "Quota exceeded. Check your plan and billing details.", "codex_quota_exceeded", 429, FaultRateLimited},
		{"auth_failed", "unauthorized: RefreshTokenFailed", "codex_authentication_failed", 502, FaultAuthRequired},
		{"stream_disconnected", "stream disconnected before completion: EOF", "codex_stream_disconnected", 502, FaultUnavailable},
		{"connection_failed", "stream connection failed; waiting to retry", "codex_connection_failed", 502, FaultUnavailable},
		{"upstream_capacity", "Selected model is at capacity. Please try a different model.", "codex_upstream_error", 502, FaultUnavailable},
		{"upstream_timeout", "Model response timeout, please try again later.", "codex_upstream_error", 502, FaultUnavailable},
		{"upstream_504", "server returned 504 Gateway Timeout", "codex_upstream_error", 502, FaultUnavailable},
		{"model_not_found", "Please check the list of available models and try again.", "codex_model_unavailable", 502, FaultUnavailable},
		{"model_metadata_unresolved", "Error: thread/start: thread/start failed: model `DeepSeek-V4.1-Flash` is unavailable because its metadata could not be resolved (code -32600)", "codex_model_unavailable", 502, FaultUnavailable},
		{"output_limit", "The model's output was too long. Ask it to continue in shorter sections.", "codex_output_limit", 502, FaultModelFailed},
		{"schema_unsupported", "strict structured output failed", "codex_schema_unsupported", 400, FaultSchemaUnsupported},
		{"invalid_request", "This request was blocked due to a misalignment policy violation.", "codex_request_invalid", 400, FaultModelFailed},
		{"unknown", "some unrecognized private error text", "codex_model_failed", 502, FaultModelFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := traeExecFailure(tc.msg)
			check(t, got.Code == tc.wantCode && got.Status == tc.wantStat && got.FaultClass() == tc.wantClass,
				"traeExecFailure(%q) = (code=%q status=%d class=%q), want (%q %d %q)",
				tc.msg, got.Code, got.Status, got.FaultClass(), tc.wantCode, tc.wantStat, tc.wantClass)
		})
	}
}
