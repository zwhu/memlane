package bridge

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

	w, err := createWorkspace(opts, "codex")
	if err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	remove := true
	defer func() {
		if remove {
			_ = os.RemoveAll(w.root)
		}
	}()
	remove, err = checkTraeExecVersion(ctx, opts, key, w, reqClock)
	if err != nil {
		return "", err
	}
	auth, _, err := readCodexAuth(opts)
	if err != nil {
		return "", fault("codex_authentication_required", 409)
	}
	cli := filepath.Join(w.private, "cli")
	if err := os.Mkdir(cli, 0o700); err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	if err := writePrivate(filepath.Join(cli, "auth.json"), auth, 0o600); err != nil {
		return "", fault("codex_authentication_required", 409)
	}

	schema := filepath.Join(w.root, "output.schema.json")
	instructions := filepath.Join(w.root, "instructions.txt")
	config := "minimal_mode = true\nharness_mode = \"codex\"\napproval_policy = \"never\"\nmodel_instructions_file = " + encodeJSON(instructions) + "\n"
	system := "Complete only this isolated model request. Return only the JSON object constrained by the output schema, without Markdown. For a text envelope put the answer in its text field. Required output schema: " + encodeJSON(req.TransportSchema) + "\n\n" + req.System
	for path, body := range map[string][]byte{
		filepath.Join(w.private, "traecli.toml"): append([]byte(config), codexConfig(opts, "trae", w.task, features)...),
		schema:                                   []byte(encodeJSON(req.TransportSchema)),
		instructions:                             []byte(system),
	} {
		if err := writePrivate(path, body, 0o600); err != nil {
			return "", fault("codex_process_unavailable", 503)
		}
	}
	t, err := startTransport(ctx, reqClock, false, opts, w, "codex", []string{
		"exec", "--strict-config", "--ephemeral", "--skip-git-repo-check", "--ignore-rules", "--json",
		"--disallowed-tool", "exec", "--disallowed-tool", "wait",
		"--output-schema", schema, "-",
	}, codexEnvironment(w, opts), 8<<20, 64<<20)
	if err != nil {
		return "", err
	}
	defer func() {
		if !t.cleanup(&err) {
			remove = false
			out = ""
		}
	}()
	if err := t.write(ctx, reqClock, []byte(req.Prompt+"\n"), true); err != nil {
		return "", err
	}
	// The native exec entry reads its sole user prompt to EOF.
	if err := t.process.Stdin.Close(); err != nil {
		return "", t.ioError(err)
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
	if err := waitForDone(ctx, reqClock, t.process.done); err != nil {
		return "", t.ioError(err)
	}
	if !turn.finished {
		return "", t.fault("codex_model_failed")
	}
	if t.process.waitErr != nil || !turn.hasFinal {
		return "", NewBridgeError("codex_model_failed", 502, DispatchPhaseTerminal, nil)
	}
	out, err = ValidateOutput(turn.final, req.OriginalSchema, req.TransportSchema, MaxBodyBytes)
	if budgetErr := t.check(ctx, reqClock); budgetErr != nil {
		return "", budgetErr
	}
	if err != nil {
		return "", outputSchemaFault("codex_schema_failed", err)
	}
	return out, nil
}

func checkTraeExecVersion(ctx context.Context, opts ExecOptions, key featureKey, w workspace, clock *ActivityClock) (clean bool, err error) {
	defer func() {
		if !errors.Is(err, ErrCleanupUnknown) {
			if budgetErr := preflightFailure(ctx, clock, "codex"); budgetErr != nil {
				err = budgetErr
			}
		}
	}()
	if err := preflightFailure(ctx, clock, "codex"); err != nil {
		return true, err
	}
	featureCache.Lock()
	version := ""
	if elem := featureCache.entries[key]; elem != nil {
		version = elem.Value.(*featureEntry).traeExecVersion
	}
	featureCache.Unlock()
	if version != "" {
		return true, requireTraeExecVersion(version)
	}

	probe := clock.probeClock()
	cmd := exec.Command(opts.Executable, "--version")
	cmd.Dir, cmd.Env = w.task, codexEnvironment(w, opts)
	p, e := startIsolatedProcess(ctx, cmd, probe, false)
	if e != nil {
		return true, fault("traex_tools_not_isolated", 409)
	}
	defer func() {
		t := transport{kind: "codex", process: p}
		clean = t.cleanup(&err)
	}()
	for i := 0; i < 8; i++ {
		line, e := readLineWithClock(ctx, p.Stdout, probe, 256, false)
		if e == io.EOF {
			break
		}
		if e != nil || i == 7 {
			return false, fault("traex_tools_not_isolated", 409)
		}
		if i == 0 {
			version = strings.TrimSpace(string(line))
		}
	}
	if waitForDone(ctx, probe, p.done) != nil || p.waitErr != nil {
		return false, fault("traex_tools_not_isolated", 409)
	}
	featureCache.Lock()
	if elem := featureCache.entries[key]; elem != nil {
		elem.Value.(*featureEntry).traeExecVersion = version
	}
	featureCache.Unlock()
	return false, requireTraeExecVersion(version)
}

func requireTraeExecVersion(version string) error {
	if version != verifiedTraeExecVersion {
		return fault("traex_tools_not_isolated", 409)
	}
	return nil
}

type traeExecTurn struct {
	thread, final               string
	started, finished, hasFinal bool
	seenItems                   map[traeProgressKey]struct{}
}

type traeProgressKey struct {
	event, kind, id, text string
}

// Unlike the shared app-server protocol, exec emits one thread ID followed by
// unscoped turn entries; an isolated process can only run the single stdin turn.
func (t *traeExecTurn) consume(row map[string]any, opts ExecOptions) (bool, error) {
	kind := text(row["type"])
	if kind != "thread.started" && t.thread == "" {
		return false, fault("codex_event_identity_invalid")
	}
	if value, present := row["thread_id"]; present && kind != "thread.started" && value != t.thread {
		return false, fault("codex_event_identity_invalid")
	}
	if t.finished {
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
				opts.OnTrace(TraceEvent{RequestID: opts.RequestID, BridgeKind: opts.BridgeKind, Event: "codex_token_usage",
					LastInputTokens: inputTokens, ModelContextWindow: "unknown", AutoCompactTokenLimit: "unknown"})
			}
		}
	case "turn.failed", "error":
		return false, traeExecFailure(text(object(row["error"])["message"]))
	case "item.started", "item.updated", "item.completed":
		item := object(row["item"])
		itemKind := text(item["type"])
		tool := traeExecTool(itemKind)
		if tool || itemKind == "model_reroute" {
			if itemKind == "model_reroute" {
				return false, fault("codex_model_or_permissions_changed")
			}
			return false, traceRejectedTraeExecItem(opts, kind, itemKind, fault("codex_unexpected_tool_execution"))
		}
		if failure := t.consumeItem(kind, item); failure != nil {
			return false, traceRejectedTraeExecItem(opts, kind, "unknown", failure)
		}
		if itemKind == "agent_message" && kind == "item.completed" {
			return true, nil
		}
		if itemKind != "reasoning" && itemKind != "agent_message" {
			return false, nil
		}
		key := traeProgressKey{event: kind, kind: itemKind, id: text(item["id"])}
		if kind == "item.updated" {
			key.text = text(item["text"])
		}
		if key.id == "" && kind != "item.completed" && text(item["text"]) == "" {
			return false, nil
		}
		if _, duplicate := t.seenItems[key]; duplicate {
			return false, nil
		}
		if t.seenItems == nil {
			t.seenItems = make(map[traeProgressKey]struct{})
		}
		t.seenItems[key] = struct{}{}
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

func traceRejectedTraeExecItem(opts ExecOptions, method, kind string, failure *BridgeError) *BridgeError {
	if opts.OnTrace != nil && (failure.Code == "codex_unexpected_tool_execution" || failure.Code == "codex_event_unrecognized") {
		opts.OnTrace(TraceEvent{RequestID: opts.RequestID, BridgeKind: opts.BridgeKind, Event: "codex_item_rejected",
			Code: failure.Code, Method: method, ItemType: kind})
	}
	return failure
}

func traeExecFailure(message string) *BridgeError {
	if message == "TRAE CLI ran out of room in the model's context window. Start a new thread or clear earlier history before retrying." {
		return fault("codex_context_exceeded", 400)
	}
	return fault("codex_model_failed")
}
