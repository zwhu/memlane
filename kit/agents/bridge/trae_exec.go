package bridge

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// This release's native execute path respects the exec and wait deny list.
// The same switches do not remove tools from later releases by contract.
const verifiedTraeExecVersion = "traecli 0.217.0"

func executeTraeCompletion(ctx context.Context, opts ExecOptions, req *ParsedRequest) (out string, err error) {
	opts, err = prepareOptions(opts, req)
	if err != nil {
		return "", err
	}
	if opts.Defaults.Provider != "" && opts.Defaults.Provider != "trae" {
		return "", fault("bridge_profile_mismatch", 409)
	}
	if _, ok := defaultCodexPool.beginSpawn(); !ok {
		return "", fault("codex_cancelled", 499)
	}
	defer defaultCodexPool.finishActive()

	key, err := featureIdentity(opts)
	if err != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	supported, err := getFeatures(ctx, opts, key)
	if ctx.Err() != nil {
		return "", fault("codex_cancelled", 499)
	}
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
	remove, err = checkTraeExecVersion(ctx, opts, key, w)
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
	t, err := startTransport(ctx, opts, w, "codex", []string{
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
	if err := WriteAllWithIdle(ctx, t.process.Stdin, []byte(req.Prompt+"\n"), t.process.Clock); err != nil {
		return "", t.ioError(err)
	}
	// The native exec entry reads its sole user prompt to EOF.
	if err := t.process.Stdin.Close(); err != nil {
		return "", t.ioError(err)
	}
	var turn traeExecTurn
	for {
		row, err := t.read(ctx)
		if err != nil {
			if isCodexTransportClosed(err) {
				break
			}
			return "", err
		}
		if err := turn.consume(row, opts); err != nil {
			return "", err
		}
	}
	_, err = withIdle(ctx, t.process.Clock, func() (struct{}, error) {
		<-t.process.done
		return struct{}{}, t.process.waitErr
	})
	if err != nil {
		if errors.Is(err, ErrIdleTimeout) || ctx.Err() != nil {
			return "", t.ioError(err)
		}
		return "", fault("codex_model_failed")
	}
	if !turn.finished || !turn.hasFinal {
		return "", fault("codex_model_failed")
	}
	out, err = ValidateOutput(turn.final, req.OriginalSchema, req.TransportSchema, MaxBodyBytes)
	if err != nil {
		return "", fault("codex_schema_failed")
	}
	return out, nil
}

func checkTraeExecVersion(ctx context.Context, opts ExecOptions, key featureKey, w workspace) (clean bool, err error) {
	featureCache.Lock()
	version := ""
	if elem := featureCache.entries[key]; elem != nil {
		version = elem.Value.(*featureEntry).traeExecVersion
	}
	featureCache.Unlock()
	if version != "" {
		return true, requireTraeExecVersion(version)
	}

	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.Command(opts.Executable, "--version")
	cmd.Dir, cmd.Env = w.task, codexEnvironment(w, opts)
	p, e := StartIsolatedProcess(probe, cmd, NewActivityClock(5*time.Second))
	if e != nil {
		return true, traeVersionProbeError(ctx)
	}
	defer func() {
		t := transport{kind: "codex", process: p}
		clean = t.cleanup(&err)
	}()
	for i := 0; i < 8; i++ {
		line, e := ReadLineWithIdle(probe, p.Stdout, p.Clock, 256)
		if e == io.EOF {
			break
		}
		if e != nil || i == 7 {
			return false, traeVersionProbeError(ctx)
		}
		if i == 0 {
			version = strings.TrimSpace(string(line))
		}
	}
	select {
	case <-probe.Done():
		return false, traeVersionProbeError(ctx)
	case <-p.done:
		if p.waitErr != nil || ctx.Err() != nil {
			return false, traeVersionProbeError(ctx)
		}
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

func traeVersionProbeError(ctx context.Context) error {
	if ctx.Err() != nil {
		return fault("codex_cancelled", 499)
	}
	return fault("traex_tools_not_isolated", 409)
}

type traeExecTurn struct {
	thread, final               string
	started, finished, hasFinal bool
}

// Unlike the shared app-server protocol, exec emits one thread ID followed by
// unscoped turn entries; an isolated process can only run the single stdin turn.
func (t *traeExecTurn) consume(row map[string]any, opts ExecOptions) error {
	kind := text(row["type"])
	if t.finished || kind != "thread.started" && t.thread == "" {
		return fault("codex_event_identity_invalid")
	}
	if value, present := row["thread_id"]; present && kind != "thread.started" && value != t.thread {
		return fault("codex_event_identity_invalid")
	}
	switch kind {
	case "thread.started":
		if t.thread != "" || text(row["thread_id"]) == "" {
			return fault("codex_event_identity_invalid")
		}
		t.thread = text(row["thread_id"])
	case "turn.started":
		if t.started {
			return fault("codex_event_identity_invalid")
		}
		t.started = true
	case "turn.completed":
		if !t.started {
			return fault("codex_event_identity_invalid")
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
		return traeExecFailure(text(object(row["error"])["message"]))
	case "item.started", "item.updated", "item.completed":
		item := object(row["item"])
		itemKind := text(item["type"])
		tool := traeExecTool(itemKind)
		if tool || itemKind == "model_reroute" {
			if itemKind == "model_reroute" {
				return fault("codex_model_or_permissions_changed")
			}
			return traceRejectedTraeExecItem(opts, kind, itemKind, fault("codex_unexpected_tool_execution"))
		}
		if failure := t.consumeItem(kind, item); failure != nil {
			return traceRejectedTraeExecItem(opts, kind, "unknown", failure)
		}
	default:
		return fault("codex_event_unrecognized")
	}
	return nil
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
