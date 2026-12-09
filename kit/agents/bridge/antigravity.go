package bridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func stageAntigravity(opts ExecOptions, w workspace, req *ParsedRequest, schema string) error {
	agentsDir := filepath.Join(w.task, ".agents", "agents")
	config := filepath.Join(w.home, ".gemini", "config")
	for _, dir := range []string{agentsDir, config} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	agent := "---\nname: " + opts.AgentName + "\ndescription: Isolated model request\nmainAgent: true\nsubagent: false\nmodel: inherit\n" +
		"tools: []\nmcpServers: []\nskills: []\nplugins: []\n---\n" + req.System + "\nReturn only the object required by the native JSON Schema.\n"
	raw, err := json.Marshal(req.TransportSchema)
	if err != nil {
		return err
	}
	return writeWorkspaceFiles(map[string][]byte{
		filepath.Join(agentsDir, opts.AgentName+".md"): []byte(agent),
		filepath.Join(config, "config.json"):           []byte(`{"plugins":{}}`),
		filepath.Join(config, "hooks.json"):            []byte(`{}`),
		filepath.Join(config, "mcp_config.json"):       []byte(`{"mcpServers":{}}`),
		schema:                                         raw,
	})
}

func ExecuteAntigravity(ctx context.Context, opts ExecOptions, req *ParsedRequest) (out string, err error) {
	opts, reqClock, err := prepareExecution(ctx, opts, req, "antigravity")
	if err != nil {
		return "", err
	}
	if filepath.Base(opts.AuthHome) != "config" || filepath.Base(filepath.Dir(opts.AuthHome)) != ".gemini" {
		return "", fault("antigravity_auth_home_layout_unsupported", 409)
	}
	// The native client searches ancestors for project instructions.
	opts.WorkspaceRoot = os.TempDir()
	if !outsideGitWorkspace(opts.WorkspaceRoot) {
		return "", fault("antigravity_process_unavailable", 503)
	}
	w, err := antigravityDriver.workspace(opts)
	if err != nil {
		return "", err
	}
	defer w.finish(&out, &err)
	schema := filepath.Join(w.root, "response-schema.json")
	if err := stageAntigravity(opts, w, req, schema); err != nil {
		return "", fault("antigravity_process_unavailable", 503)
	}
	args := []string{"--model", opts.Model}
	if opts.Defaults != nil && opts.Defaults.Source == agents.ExplicitModelSource {
		if effort := strings.TrimSpace(opts.Defaults.ReasoningEffort); effort != "" {
			args = append(args, "--effort", effort)
		}
	}
	args = append(args, "--agent", opts.AgentName, "--json-schema", schema, "--disable-slash-commands")
	t, err := w.start(ctx, opts, reqClock, args...)
	if err != nil {
		return "", err
	}
	first, err := t.read(ctx, reqClock)
	if err != nil {
		return "", err
	}
	id, err := agyInitialized(first, opts, w.task, req.TransportSchema)
	if err != nil {
		return "", err
	}
	if err = t.send(ctx, reqClock, map[string]any{"event": "user", "message": map[string]any{"content": req.Prompt}}, true); err != nil {
		return "", err
	}
	for {
		row, e := t.read(ctx, reqClock)
		if e != nil {
			return "", e
		}
		event := text(row["event"])
		switch event {
		case "init":
			return "", terminalFault("antigravity_duplicate_initialization")
		case "step_update", "result":
		default:
			return "", t.fault("antigravity_transport_invalid")
		}
		eventData := object(row[event])
		if eventData == nil {
			return "", t.fault("antigravity_transport_invalid")
		}
		switch text(eventData["conversation_id"]) {
		case "":
			return "", terminalFault("antigravity_conversation_unconfirmed")
		case id:
		default:
			return "", terminalFault("antigravity_conversation_changed")
		}
		if event == "step_update" {
			step := strings.ToUpper(text(eventData["step_type"]))
			if truth(eventData["tool_name"]) || truth(eventData["tool_info"]) || truth(eventData["subagent_info"]) ||
				strings.Contains(step, "TOOL") || strings.Contains(step, "SUBAGENT") {
				return "", NewBridgeError("antigravity_tool_rejected", 409, DispatchPhaseTerminal, nil)
			}
			continue
		}
		output, ok := eventData["structured_output"]
		switch {
		case eventData["status"] != "SUCCESS" || truth(eventData["error"]):
			err = withPhase(agyFailure(eventData), DispatchPhaseTerminal)
		case !ok:
			err = terminalFault("antigravity_structured_output_missing")
		default:
			raw, ok := output.(string)
			if !ok {
				raw = encodeJSON(output)
			}
			out, err = t.validateOutput(ctx, reqClock, raw, req)
		}
		if err != nil {
			if budgetErr := t.check(ctx, reqClock); budgetErr != nil {
				return "", budgetErr
			}
			return "", err
		}
		if e := t.process.Stdin.Close(); e != nil {
			return "", t.fault("antigravity_process_failed")
		}
		if err := waitForDone(ctx, reqClock, t.process.done); err != nil {
			return "", t.failure(err)
		}
		if t.process.waitErr != nil {
			return "", t.fault("antigravity_process_failed")
		}
		if err := t.check(ctx, reqClock); err != nil {
			return "", err
		}
		return out, nil
	}
}

func interruptAntigravity(t *transport) {
	if syscall.Kill(-t.process.PID, syscall.SIGINT) != nil {
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.process.done:
	}
}

func outsideGitWorkspace(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(resolved, ".git")); !os.IsNotExist(err) {
			return false
		}
		parent := filepath.Dir(resolved)
		if parent == resolved {
			return true
		}
		resolved = parent
	}
}

func agyInitialized(row map[string]any, opts ExecOptions, work string, transport map[string]any) (string, error) {
	if row["event"] == "result" {
		failure := agyFailure(object(row["result"]))
		return "", NewBridgeError(failure.Code, failure.Status, DispatchPhasePreDispatch, nil)
	}
	init := object(row["init"])
	if row["event"] != "init" || init == nil {
		return "", fault("antigravity_initialization_unconfirmed")
	}
	tools, ok := init["tools"].([]any)
	if !ok || len(tools) != 0 {
		return "", fault("antigravity_tools_not_isolated", 409)
	}
	cwd, err := filepath.EvalSymlinks(text(init["cwd"]))
	resolved, e := filepath.EvalSymlinks(work)
	if err != nil || e != nil || cwd != resolved || !agyModelMatches(init, opts) || init["agent"] != opts.AgentName {
		return "", fault("antigravity_model_or_context_changed", 409)
	}
	schema := init["json_schema"]
	if encoded, ok := schema.(string); ok {
		if decode([]byte(encoded), &schema) != nil {
			return "", fault("antigravity_schema_not_bound")
		}
	}
	var expected any
	if decode([]byte(encodeJSON(transport)), &expected) != nil || !equalJSON(schema, expected) {
		return "", fault("antigravity_schema_not_bound")
	}
	id := text(row["conversation_id"])
	if id == "" {
		return "", fault("antigravity_conversation_unconfirmed")
	}
	return id, nil
}

func agyModelMatches(init map[string]any, opts ExecOptions) bool {
	actualModel := text(init["model"])
	if actualModel == "" || opts.Model == "" {
		return false
	}
	expectedEffort := ""
	if opts.Defaults != nil && opts.Defaults.Source == agents.ExplicitModelSource {
		expectedEffort = strings.ToLower(strings.TrimSpace(opts.Defaults.ReasoningEffort))
	}
	if initEffort := strings.ToLower(strings.TrimSpace(text(init["effort"]))); expectedEffort != "" && initEffort != "" && initEffort != expectedEffort {
		return false
	}
	if actualModel == opts.Model {
		return true
	}
	if _, reqEffort := agents.SplitAntigravityModelEffort(opts.Model); reqEffort != "" {
		return false
	}
	actualBase, actualEffort := agents.SplitAntigravityModelEffort(actualModel)
	if actualBase != opts.Model || actualEffort == "" {
		return false
	}
	if expectedEffort != "" {
		return actualEffort == expectedEffort
	}
	return true
}

func agyFailure(result map[string]any) *BridgeError {
	if result == nil {
		return fault("antigravity_terminal_invalid")
	}
	if result["status"] == "CANCELED" || result["status"] == "INTERRUPTED" {
		return NewBridgeError("antigravity_cancelled", 499, DispatchPhaseTerminal, ErrRemoteInterrupted)
	}
	reason := strings.ToLower(text(result["error"]))
	if strings.Contains(reason, "not currently available in your location") {
		return fault("antigravity_account_location_unavailable", 403)
	}
	if strings.Contains(reason, "authentication required") || strings.Contains(reason, "authentication failed") {
		return fault("antigravity_authentication_required", 409)
	}
	return fault("antigravity_model_failed")
}
