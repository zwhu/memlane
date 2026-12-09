package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"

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
		return "", t.fault("codex_model_failed")
	}
	if t.process.waitErr != nil || !turn.hasFinal {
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
		return false, traeExecFailure(text(object(row["error"])["message"]))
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
		if failure := t.consumeItem(kind, item); failure != nil {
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

func (t *traeExecTurn) consumeItem(event string, item map[string]any) *BridgeError {
	kind := text(item["type"])
	if !t.started {
		// In 0.217.0 exec reports this startup warning as a completed item.
		if event == "item.completed" && kind == "error" && strings.HasPrefix(text(item["message"]), "Code Mode is unavailable because code-mode host is disabled.") {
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
		return traeExecFailure(text(item["message"]))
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

func traeExecFailure(message string) *BridgeError {
	if message == "TRAE CLI ran out of room in the model's context window. Start a new thread or clear earlier history before retrying." {
		return fault("codex_context_exceeded", 400)
	}
	return fault("codex_model_failed")
}
