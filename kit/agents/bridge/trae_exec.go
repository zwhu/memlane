package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

// This release's native execute path respects the exec and wait deny list.
// The same switches do not remove tools from later releases by contract.
const verifiedTraeExecVersion = "traecli 0.217.0"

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

	key, err := featureIdentity(opts)
	if err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	supported, err := getFeatures(ctx, opts, key, reqClock)
	if err != nil {
		return "", err
	}
	features := selectedFeatures(key, supported, map[string]bool{})
	for _, name := range traeExecDisabledFeatures {
		if supported == nil || supported[name] {
			features = append(features, name)
		}
	}

	w, err := createWorkspace(opts, "codex", "codex_process_unavailable")
	if err != nil {
		return "", err
	}
	defer func() {
		if !w.close(&err) {
			out = ""
		}
	}()
	if err := checkTraeExecVersion(ctx, opts, key, &w, reqClock); err != nil {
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
	t, err := w.start(ctx, reqClock, false, opts, "codex", []string{
		"exec", "--strict-config", "--ephemeral", "--skip-git-repo-check", "--ignore-rules", "--json",
		"--disallowed-tool", "exec", "--disallowed-tool", "wait",
		"--output-schema", schema, "-",
	}, 8<<20, 64<<20)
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
	for {
		row, err := t.read(ctx, reqClock)
		if err != nil {
			if isCodexTransportClosed(err) {
				break
			}
			return "", err
		}
		progressed, err := turn.consume(row, opts)
		if err != nil {
			return "", withPhase(err, DispatchPhaseTerminal)
		}
		if progressed {
			reqClock.Touch()
		}
	}
	if err := t.process.wait(ctx, reqClock); err != nil {
		return "", t.failure(err)
	}
	if !turn.finished {
		return "", t.fault("codex_model_failed")
	}
	if t.process.waitErr != nil || !turn.hasFinal {
		return "", NewBridgeError("codex_model_failed", 502, DispatchPhaseTerminal, nil)
	}
	return t.validateOutput(ctx, reqClock, turn.final, req)
}

func checkTraeExecVersion(ctx context.Context, opts ExecOptions, key featureKey, w *workspace, clock *ActivityClock) (err error) {
	defer preserveProbeBudget(ctx, clock, &err)
	if err := preflightFailure(ctx, clock, "codex"); err != nil {
		return err
	}
	featureCache.Lock()
	version := ""
	if elem := featureCache.entries[key]; elem != nil {
		version = elem.Value.(*featureEntry).traeExecVersion
	}
	featureCache.Unlock()
	if version == "" {
		failed := w.probe(ctx, opts, clock, []string{"--version"}, 256, 7*256, func(line string, index int) bool {
			if index == 0 {
				version = strings.TrimSpace(line)
			}
			return index < 7
		}, &err)
		if err != nil {
			return err
		}
		if failed {
			return fault("traex_tools_not_isolated", 409)
		}
		featureCache.Lock()
		if elem := featureCache.entries[key]; elem != nil {
			elem.Value.(*featureEntry).traeExecVersion = version
		}
		featureCache.Unlock()
	}
	if version != verifiedTraeExecVersion {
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
			inputTokens := traceTokenCount(object(row["usage"])["input_tokens"])
			if inputTokens != "unknown" {
				opts.trace(TraceEvent{Event: "codex_token_usage",
					LastInputTokens: inputTokens, ModelContextWindow: "unknown", AutoCompactTokenLimit: "unknown"})
			}
		}
	case "turn.failed", "error":
		return false, traeExecFailure(text(object(row["error"])["message"]))
	case "item.started", "item.updated", "item.completed":
		item := object(row["item"])
		itemKind := text(item["type"])
		if itemKind == "model_reroute" {
			return false, fault("codex_model_or_permissions_changed")
		}
		if traeExecTool(itemKind) {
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

func traeExecTool(kind string) bool {
	switch kind {
	case "command_execution", "file_change", "mcp_tool_call", "web_search", "tool_call", "dynamic_tool_call",
		"collab_tool_call", "collab_agent_tool_call", "todo_list", "image_view", "image_generation", "request_user_input":
		return true
	}
	return false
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
