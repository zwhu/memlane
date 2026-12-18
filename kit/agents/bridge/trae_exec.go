package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

// traeExecRequiredFlags must all be advertised by `traecli exec --help` before
// running isolated extraction turns, so version upgrades keep working while
// binaries that drop isolation switches fail closed.
var traeExecRequiredFlags = []string{
	"--strict-config",
	"--ephemeral",
	"--skip-git-repo-check",
	"--ignore-rules",
	"--json",
	"--output-schema",
	"--disallowed-tool",
}

func executeTraeCompletion(ctx context.Context, opts ExecOptions, req *ParsedRequest) (out string, err error) {
	opts, reqClock, err := prepareExecution(ctx, opts, req, "codex")
	if err != nil {
		return "", err
	}
	if opts.Defaults.Provider != "" && opts.Defaults.Provider != "trae" {
		return "", fault("bridge_profile_mismatch", 409)
	}
	if _, ok := defaultCodexPool.beginSpawn(); !ok {
		return "", codexPoolClosing(ctx, reqClock)
	}
	defer defaultCodexPool.finishActive()

	key, supported, err := discoverFeatures(ctx, opts, reqClock)
	if err != nil {
		return "", err
	}
	features := selectedFeatures(key, supported, map[string]bool{})
	for _, name := range traeExecDisabledFeatures {
		if supported == nil || supported[name] {
			features = append(features, name)
		}
	}

	w, err := traeExecDriver.workspace(opts)
	if err != nil {
		return "", err
	}
	defer w.finish(&out, &err)
	if err := checkTraeExecIsolation(ctx, opts, key, &w, reqClock); err != nil {
		return "", err
	}
	auth, err := agents.SafeReadFile(codexAuthPath(opts), 1<<20)
	if err != nil {
		return "", fault("codex_authentication_required", 409)
	}
	cli := filepath.Join(w.private, "cli")
	if err := os.Mkdir(cli, 0o700); err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	if err := os.WriteFile(filepath.Join(cli, "auth.json"), auth, 0o600); err != nil {
		return "", fault("codex_authentication_required", 409)
	}

	schema := filepath.Join(w.root, "output.schema.json")
	instructions := filepath.Join(w.root, "instructions.txt")
	config := "minimal_mode = true\nharness_mode = \"codex\"\napproval_policy = \"never\"\nmodel_instructions_file = " + encodeJSON(instructions) + "\n"
	system := "Complete only this isolated model request. Return only the JSON object constrained by the output schema, without Markdown. For a text envelope put the answer in its text field. Required output schema: " + encodeJSON(req.TransportSchema) + "\n\n" + req.System
	if err := writeWorkspaceFiles(map[string][]byte{
		filepath.Join(w.private, "traecli.toml"): append([]byte(config), codexConfig(opts, "trae", w.task, features)...),
		schema:                                   []byte(encodeJSON(req.TransportSchema)),
		instructions:                             []byte(system),
	}); err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	t, err := w.start(ctx, opts, reqClock, "--output-schema", schema, "-")
	if err != nil {
		return "", err
	}
	if err := t.write(ctx, reqClock, []byte(req.Prompt+"\n"), true); err != nil {
		return "", err
	}
	// The native exec entry reads its sole user prompt to EOF.
	if err := t.process.Stdin.Close(); err != nil {
		return "", t.failure(err)
	}
	var turn traeExecTurn
	err = t.readTurn(ctx, reqClock, func(row map[string]any) (bool, bool, error) {
		progress, err := turn.consume(row, opts)
		return false, progress, err // Native exec must close stdout after the completed turn.
	})
	if !isCodexTransportClosed(err) {
		return "", err
	}
	if err := waitForDone(ctx, reqClock, t.process.done); err != nil {
		return "", t.failure(err)
	}
	if !turn.finished {
		if failure := traeExecStderrFailure(ctx, t); failure != nil {
			opts.trace(TraceEvent{Event: "codex_turn_error", Code: failure.Code, WillRetry: false})
			return "", failure
		}
		opts.trace(TraceEvent{Event: "codex_turn_error", Code: "codex_transport_closed", WillRetry: false})
		return "", t.fault("codex_transport_closed")
	}
	if t.process.waitErr != nil || !turn.hasFinal {
		opts.trace(TraceEvent{Event: "codex_turn_error", Code: "codex_model_failed", WillRetry: false})
		return "", terminalFault("codex_model_failed")
	}
	return t.validateOutput(ctx, reqClock, turn.final, req)
}

func checkTraeExecIsolation(ctx context.Context, opts ExecOptions, key featureKey, w *workspace, clock *ActivityClock) (err error) {
	defer preserveProbeBudget(ctx, clock, &err)
	if err := preflightFailure(ctx, clock, "codex"); err != nil {
		return err
	}
	featureCache.Lock()
	checked, isolated := false, false
	if elem := featureCache.entries[key]; elem != nil {
		entry := elem.Value.(*featureEntry)
		checked, isolated = entry.traeExecChecked, entry.traeExecIsolated
	}
	featureCache.Unlock()
	if !checked {
		found := make(map[string]bool, len(traeExecRequiredFlags))
		failed := w.probe(ctx, opts, clock, []string{"exec", "--help"}, 4096, 128*1024, func(line string, _ int) bool {
			for _, token := range strings.Fields(line) {
				token = strings.TrimRight(token, ",;:")
				if flag, _, ok := strings.Cut(token, "="); ok {
					token = flag
				}
				for _, required := range traeExecRequiredFlags {
					if token == required {
						found[required] = true
					}
				}
			}
			return true
		}, &err)
		if err != nil {
			return err
		}
		isolated = !failed && len(found) == len(traeExecRequiredFlags)
		featureCache.Lock()
		if elem := featureCache.entries[key]; elem != nil {
			entry := elem.Value.(*featureEntry)
			entry.traeExecChecked, entry.traeExecIsolated = true, isolated
		}
		featureCache.Unlock()
	}
	if !isolated {
		return fault("traex_tools_not_isolated", 409)
	}
	return nil
}

type traeExecTurn struct {
	thread, final               string
	started, finished, hasFinal bool
	seenItems                   progressSet
}

// Unlike the shared app-server protocol, exec emits one thread ID followed by
// unscoped turn entries; an isolated process can only run the single stdin turn.
func (t *traeExecTurn) consume(row map[string]any, opts ExecOptions) (bool, error) {
	kind := text(row["type"])
	if thread, present := row["thread_id"]; t.finished ||
		kind != "thread.started" && (t.thread == "" || present && thread != t.thread) {
		return false, fault("codex_event_identity_invalid")
	}
	switch kind {
	case "thread.started":
		if t.thread != "" || text(row["thread_id"]) == "" {
			return false, fault("codex_event_identity_invalid")
		}
		t.thread = text(row["thread_id"])
	case "turn.started":
		if t.started {
			return false, fault("codex_event_identity_invalid")
		}
		t.started = true
	case "turn.completed":
		if !t.started {
			return false, fault("codex_event_identity_invalid")
		}
		t.finished = true
		if opts.OnTrace != nil {
			usage := object(row["usage"])
			inputTokens := traceTokenCount(usage["input_tokens"])
			if inputTokens != "unknown" {
				opts.trace(TraceEvent{
					Event:                 "codex_token_usage",
					LastInputTokens:       inputTokens,
					ModelContextWindow:    "unknown",
					AutoCompactTokenLimit: "unknown",
					CacheReadTokens:       optionalTraceTokenCount(usage, "cached_input_tokens", "cachedInputTokens"),
					OutputTokens:          optionalTraceTokenCount(usage, "output_tokens", "outputTokens"),
					ReasoningTokens:       optionalTraceTokenCount(usage, "reasoning_tokens", "reasoning_output_tokens", "reasoningOutputTokens"),
					TotalTokens:           optionalTraceTokenCount(usage, "total_tokens", "totalTokens"),
				})
			}
		}
	case "turn.failed", "error":
		msg := text(object(row["error"])["message"])
		if msg == "" {
			msg = text(row["message"])
		}
		if kind == "error" && isTraeBenignStartupError(msg) {
			return false, nil
		}
		failure := traeExecFailure(msg)
		if kind == "error" && isTraeTransientNotice(msg) {
			opts.trace(TraceEvent{Event: "codex_turn_error", Code: failure.Code, WillRetry: true})
			t.final, t.hasFinal = "", false
			return false, nil
		}
		opts.trace(TraceEvent{Event: "codex_turn_error", Code: failure.Code, WillRetry: false})
		return false, failure
	case "item.started", "item.updated", "item.completed":
		item := object(row["item"])
		itemKind := text(item["type"])
		switch itemKind {
		case "model_reroute":
			return false, fault("codex_model_or_permissions_changed")
		case "command_execution", "file_change", "mcp_tool_call", "web_search", "tool_call", "dynamic_tool_call",
			"collab_tool_call", "collab_agent_tool_call", "todo_list", "image_view", "image_generation", "request_user_input":
			return false, traceRejectedItem(opts, kind, itemKind, fault("codex_unexpected_tool_execution"))
		}
		if failure := t.consumeItem(kind, item, opts); failure != nil {
			return false, traceRejectedItem(opts, kind, "unknown", failure)
		}
		if itemKind == "agent_message" && kind == "item.completed" {
			return true, nil
		}
		if itemKind != "reasoning" && itemKind != "agent_message" {
			return false, nil
		}
		key := progressKey{method: kind, kind: itemKind, id: text(item["id"])}
		if kind == "item.updated" {
			key.detail = text(item["text"])
		}
		if key.id == "" && kind != "item.completed" && text(item["text"]) == "" {
			return false, nil
		}
		return t.seenItems.credit(key), nil
	default:
		return false, fault("codex_event_unrecognized")
	}
	return true, nil
}

func (t *traeExecTurn) consumeItem(event string, item map[string]any, opts ExecOptions) *BridgeError {
	kind := text(item["type"])
	if !t.started {
		// In 0.217.0+ exec reports benign startup warnings as completed error items.
		if event == "item.completed" && kind == "error" && isTraeBenignStartupError(text(item["message"])) {
			return nil
		}
		return fault("codex_event_identity_invalid")
	}
	switch kind {
	case "reasoning":
		return nil
	case "agent_message":
		if event != "item.completed" {
			return nil
		}
		if t.hasFinal {
			return fault("codex_multiple_final_answers")
		}
		t.hasFinal = true
		t.final = text(item["text"])
	case "error":
		msg := text(item["message"])
		if isTraeBenignStartupError(msg) {
			return nil
		}
		failure := traeExecFailure(msg)
		opts.trace(TraceEvent{Event: "codex_turn_error", Code: failure.Code, WillRetry: false})
		return failure
	default:
		return fault("codex_event_unrecognized")
	}
	return nil
}

func traceRejectedItem(opts ExecOptions, method, kind string, failure *BridgeError) *BridgeError {
	if failure.Code == "codex_unexpected_tool_execution" || failure.Code == "codex_event_unrecognized" {
		opts.trace(TraceEvent{Event: "codex_item_rejected", Code: failure.Code, Method: method, ItemType: kind})
	}
	return failure
}

func isTraeBenignStartupError(message string) bool {
	return strings.HasPrefix(message, "Code Mode is unavailable because code-mode host is disabled.") ||
		strings.HasPrefix(message, "Failed to set up built-in plugin marketplace ")
}

func isTraeTransientNotice(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	for _, prefix := range []string{
		"reconnecting...",
		"falling back from websockets to https transport",
		"stream disconnected - retrying",
		"stream connection failed; waiting to retry",
		"rate limit exceeded; sleeping",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func traeExecFailure(message string) *BridgeError {
	lower := strings.ToLower(strings.TrimSpace(message))
	switch {
	case containsAny(lower,
		"ran out of room in the model's context window",
		"context window exceeded",
		"context_length_exceeded",
		"request body budget exceeded",
		"maximum context length",
	):
		return fault("codex_context_exceeded", 400)
	case containsAny(lower,
		"quota exceeded",
		"usage limit",
		"free account limit",
		"on-demand usage billing",
		"upper limit, please come back tomorrow",
		"session budget",
	):
		return fault("codex_quota_exceeded", 429)
	case containsAny(lower,
		"rate limit",
		"rate_limit",
		"rate limited",
		"429",
		"too many requests",
		"maximum number of devices simultaneously",
		"session turns has exceeded",
	):
		return fault("codex_rate_limited", 429)
	case containsAny(lower,
		"unauthorized",
		"401",
		"authentication",
		"refresh token",
		"refreshtokenfailed",
		"token expired",
		"invalid api key",
		"invite-only access",
		"upgrade your account plan",
		"restricted in the current workspace",
	):
		return fault("codex_authentication_failed", 502)
	case containsAny(lower,
		"stream disconnected",
		"stream closed before response.completed",
		"event stream disconnected",
		"reconnecting...",
		"incomplete response returned",
	):
		return fault("codex_stream_disconnected", 502)
	case containsAny(lower,
		"connection failed",
		"connection reset",
		"connection refused",
		"broken pipe",
		"waiting for network",
		"retry limit reached",
		"too many failed attempts",
	):
		return fault("codex_connection_failed", 502)
	case containsAny(lower,
		"internal server error",
		"server overloaded",
		"at capacity",
		"high demand",
		"temporarily unavailable",
		"service unavailable",
		"502",
		"503",
		"504",
		"529",
		"gateway timeout",
		"server timeout",
		"request has timed out",
		"model response timeout",
		"request timed out",
		"please try again later",
		"retryable error",
		"agent loop died unexpectedly",
	):
		return fault("codex_upstream_error", 502)
	case containsAny(lower,
		"model_not_found",
		"model not found",
		"list of available models",
		"model endpoint unavailable",
		"model metadata unavailable",
		"metadata could not be resolved",
	) || (strings.Contains(lower, "model ") && strings.Contains(lower, " is unavailable")):
		return fault("codex_model_unavailable", 502)
	case containsAny(lower,
		"output was too long",
		"output limit",
		"outputlimitexceeded",
	):
		return fault("codex_output_limit", 502)
	case containsAny(lower,
		"invalid_json_schema",
		"strict structured output failed",
		"codex_output_schema",
	):
		return fault("codex_schema_unsupported", 400)
	case containsAny(lower,
		"invalid request",
		"invalid_request_error",
		"cybersecurity risk",
		"policy violation",
	):
		return fault("codex_request_invalid", 400)
	default:
		return fault("codex_model_failed")
	}
}

func traeExecStderrFailure(ctx context.Context, t *transport) *BridgeError {
	if t == nil || t.process == nil {
		return nil
	}
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-t.process.drained:
	case <-timer.C:
	case <-ctx.Done():
	}
	msg := strings.TrimSpace(string(t.process.diagnostics()))
	if msg == "" {
		return nil
	}
	failure := traeExecFailure(msg)
	// Preserve codex_transport_closed for unrecognized stderr output (e.g.
	// benign warnings before a genuine crash) so retryable transport faults
	// are not misclassified as permanent model failures.
	if failure == nil || failure.Code == "codex_model_failed" {
		return nil
	}
	return failure
}

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
