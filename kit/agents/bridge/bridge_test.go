package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func requireBridgeError(t *testing.T, err error, code string) {
	t.Helper()
	var result *BridgeError
	if !errors.As(err, &result) || result.Code != code || err.Error() != code {
		t.Fatalf("error %v, want %s", err, code)
	}
}

func testFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func cliOptions(t *testing.T, kind, scenario string) (ExecOptions, string) {
	t.Helper()
	root := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(root, "agent")
	actualHome := filepath.Join(root, "auth")
	ready := filepath.Join(root, "ready")
	defaults := &agents.ModelDefaults{Model: "model-1", Provider: "openai", ReasoningEffort: "high", ServiceTier: "fast"}
	switch kind {
	case "traex":
		defaults.Provider = "trae"
		testFile(t, filepath.Join(actualHome, "cli", "auth.json"), "{}", 0o600)
	case "pi":
		defaults.Provider = "ollama"
		defaults.ThinkingLevel = "high"
		testFile(t, filepath.Join(actualHome, "auth.json"), "{}", 0o600)
	case "antigravity":
		defaults.Provider = "google"
		actualHome = filepath.Join(root, ".gemini", "config")
		if err := os.MkdirAll(actualHome, 0o700); err != nil {
			t.Fatal(err)
		}
		testFile(t, filepath.Join(filepath.Dir(actualHome), "antigravity-cli", "settings.json"), `{"model":"model-1"}`, 0o600)
	default:
		testFile(t, filepath.Join(actualHome, "auth.json"), "{}", 0o600)
	}
	script := "#!/bin/sh\nexport GORACE=atexit_sleep_ms=0\nexec " + shellQuote(binary) + " -test.run='^TestBridgeCLIHelper$' -- " +
		shellQuote(kind) + " " + shellQuote(scenario) + " " + shellQuote(ready) + " \"$@\"\n"
	testFile(t, exe, script, 0o700)
	return ExecOptions{BridgeKind: kind, Executable: exe, AuthHome: actualHome, Defaults: defaults, Model: "model-1",
		IdleTimeout: 8 * time.Second, RequestID: "test-id", PermissionProfile: "test_profile", SchemaEventPrefix: "test_schema", SchemaName: "test_output"}, ready
}

func makeRequest(t *testing.T, structured bool) *ParsedRequest {
	t.Helper()
	body := `{"model":"model-1","messages":[{"role":"user","content":"sample"}]`
	if structured {
		body += `,"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}}}`
	}
	req, err := ParseChatRequest([]byte(body+"}"), "model-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestCodexMissingModelCodes(t *testing.T) {
	for _, tc := range []struct{ tag, message, want string }{
		{"modelNotFound", "", "codex_model_unavailable"},
		{"other", `{"status":404,"error":{"code":"model_not_found","message":"private detail"}}`, "codex_model_unavailable"},
		{"other", `{"status":404,"error":{"code":"unknown_endpoint","message":"model_not_found"}}`, "codex_model_failed"},
	} {
		err := remoteError(map[string]any{"codexErrorInfo": tc.tag, "message": tc.message})
		if err.Code != tc.want {
			t.Errorf("got %s, want %s", err.Code, tc.want)
		}
	}
}

func TestCodexAndTraeProtocol(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, test := range []struct {
		kind, scenario, code string
		structured, retry    bool
	}{
		{"codex", "retry-after-reply", "", false, true}, {"codex", "retry-before-reply", "", true, true},
		{"codex", "nonretry", "codex_stream_disconnected", false, false}, {"codex", "wrong-turn", "codex_event_identity_invalid", false, false},
		{"codex", "nonretry-before-start", "codex_stream_disconnected", false, false},
		{"codex", "retry-silence", "codex_timeout", false, true}, {"codex", "tool", "codex_unexpected_tool_execution", false, false},
		{"codex", "unknown-feature", "", false, false}, {"traex", "normal", "", true, false}, {"traex", "retry-before-reply", "", false, true},
		{"traex", "tool", "codex_unexpected_tool_execution", false, false},
		{"traex", "unrecognized-item", "codex_event_unrecognized", false, false},
		{"codex", "unrecognized-notification", "codex_event_unrecognized", false, false},
		{"codex", "compaction", "", true, false}, {"traex", "compaction", "", true, false},
		{"codex", "compaction-failed", "codex_stream_disconnected", true, false},
		{"codex", "compaction-interrupted", "codex_cancelled", true, false},
		{"codex", "compaction-timeout", "codex_timeout", true, false},
		{"traex", "compaction-wrong-turn", "codex_event_identity_invalid", true, false},
		{"traex", "compaction-wrong-thread", "codex_event_identity_invalid", true, false},
		{"traex", "compaction-invalid-answer", "codex_schema_failed", true, false},
		{"traex", "tool-request", "codex_unexpected_tool_execution", true, false},
	} {
		t.Run(test.kind+"/"+test.scenario, func(t *testing.T) {
			opts, _ := cliOptions(t, test.kind, test.scenario)
			ctx := context.Background()
			var elapsed fakeElapsed
			timeoutScenario := test.scenario == "retry-silence" || test.scenario == "compaction-timeout"
			if timeoutScenario {
				ctx = WithExecutionClock(ctx, elapsed.clock(opts.IdleTimeout, DefaultTurnTimeout))
			}
			var traces []TraceEvent
			opts.OnTrace = func(event TraceEvent) {
				traces = append(traces, event)
				if timeoutScenario {
					elapsed.set(opts.IdleTimeout)
				}
			}
			value, err := executeCodexWithPool(ctx, opts, makeRequest(t, test.structured), defaultCodexPool)
			if test.code != "" {
				requireBridgeError(t, err, test.code)
			} else {
				expected := "hello"
				if test.structured {
					expected = `{"ok":true}`
				}
				if err != nil || value != expected {
					t.Fatalf("%q %v", value, err)
				}
			}
			if strings.HasPrefix(test.scenario, "compaction") {
				var methods []string
				switch test.scenario {
				case "compaction", "compaction-invalid-answer":
					methods = []string{"item/started", "thread/compacted", "item/completed"}
				case "compaction-failed", "compaction-interrupted", "compaction-timeout":
					methods = []string{"item/started"}
				}
				if len(traces) != len(methods) {
					t.Fatalf("trace: %+v", traces)
				}
				for i, method := range methods {
					expected := TraceEvent{RequestID: "test-id", BridgeKind: test.kind, Event: "codex_context_compaction", Method: method}
					if traces[i] != expected {
						t.Fatalf("trace: %+v", traces)
					}
				}
			} else if test.retry || strings.HasPrefix(test.scenario, "nonretry") {
				if len(traces) != 1 || traces[0] != (TraceEvent{RequestID: "test-id", BridgeKind: test.kind, Event: "codex_turn_error", Code: "codex_stream_disconnected", WillRetry: test.retry}) {
					t.Fatalf("trace: %+v", traces)
				}
			} else if test.code == "codex_unexpected_tool_execution" || test.code == "codex_event_unrecognized" {
				expected := TraceEvent{RequestID: "test-id", BridgeKind: test.kind, Event: "codex_item_rejected", Code: test.code, Method: "item/completed", ItemType: "commandExecution"}
				switch test.scenario {
				case "unrecognized-item":
					expected.ItemType = "unknown"
				case "unrecognized-notification":
					expected.Method, expected.ItemType = "unknown", "none"
				case "tool-request":
					expected.Method, expected.ItemType = "item/tool/call", "none"
				}
				if len(traces) != 1 || traces[0] != expected {
					t.Fatalf("trace: %+v", traces)
				}
			} else if len(traces) != 0 {
				t.Fatalf("trace: %+v", traces)
			}
		})
	}
}

func TestPiAndAntigravityProtocol(t *testing.T) {
	for _, test := range []struct {
		kind, scenario, code string
		structured           bool
	}{
		{"pi", "normal", "", true}, {"pi", "normal", "", false}, {"pi", "bad-binding", "pi_native_schema_unconfirmed", false},
		{"pi", "tool", "pi_tool_or_retry_rejected", false}, {"pi", "credential", "pi_command_credential_unsupported", false},
		{"pi", "compaction_start", "pi_auto_compaction_unexpected", false},
		{"pi", "compaction_end", "pi_auto_compaction_unexpected", false},
		{"pi", "compaction-config-rejected", "pi_rpc_rejected", false},
		{"pi", "compaction-still-enabled", "pi_auto_compaction_unexpected", false},
		{"antigravity", "normal", "", true}, {"antigravity", "normal", "", false},
		{"antigravity", "tools-init", "antigravity_tools_not_isolated", false}, {"antigravity", "model-init", "antigravity_model_or_context_changed", false},
		{"antigravity", "schema-init", "antigravity_schema_not_bound", false}, {"antigravity", "tool", "antigravity_tool_rejected", false},
		{"antigravity", "tool-step-metadata", "antigravity_tool_rejected", false},
		{"antigravity", "progress-wrong-conversation", "antigravity_conversation_changed", false},
		{"antigravity", "unrecognized-event", "antigravity_transport_invalid", false},
		{"antigravity", "location", "antigravity_account_location_unavailable", false}, {"antigravity", "auth", "antigravity_authentication_required", false},
	} {
		t.Run(test.kind+"/"+test.scenario, func(t *testing.T) {
			opts, _ := cliOptions(t, test.kind, test.scenario)
			if test.scenario == "credential" {
				testFile(t, filepath.Join(opts.AuthHome, "models.json"), `{"providers":{"p":{"apiKey":"!danger"}}}`, 0o600)
			}
			result, err := Execute(context.Background(), opts, makeRequest(t, test.structured))
			if test.code != "" {
				requireBridgeError(t, err, test.code)
				return
			}
			expected := "hello"
			if test.structured {
				expected = `{"ok":true}`
			}
			if result != expected || err != nil {
				t.Fatalf("%q %v", result, err)
			}
		})
	}
}

func TestCancellationReapsProcessGroup(t *testing.T) {
	for _, kind := range []string{"codex", "traex", "pi", "antigravity"} {
		t.Run(kind, func(t *testing.T) {
			opts, ready := cliOptions(t, kind, "cancel")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			req := makeRequest(t, false)
			go func() { _, err := Execute(ctx, opts, req); done <- err }()
			pid := waitForChild(t, ready, done)
			cancel()
			select {
			case err := <-done:
				expected := kind
				if kind == "traex" {
					expected = "codex"
				}
				requireBridgeContract(t, err, expected+"_cancelled", 499, DispatchPhaseIssued, context.Canceled)
			case <-time.After(9 * time.Second):
				t.Fatal("bridge did not return after cancellation")
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("grandchild %d still exists: %v", pid, err)
			}
		})
	}
}

func waitForChild(t *testing.T, ready string, done <-chan error) int {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("bridge stopped before ready: %v", err)
		case <-timeout.C:
			t.Fatal("grandchild did not start")
		case <-tick.C:
			data, err := os.ReadFile(ready)
			if err == nil {
				pid, err := strconv.Atoi(string(data))
				if err == nil && pid > 1 {
					return pid
				}
			}
		}
	}
}

type cliHarness struct {
	kind, scenario, ready string
	args                  []string
	input                 *bufio.Scanner
}

func TestBridgeCLIHelper(t *testing.T) {
	if len(os.Args) < 7 || os.Args[2] != "--" {
		return
	}
	h := cliHarness{os.Args[3], os.Args[4], os.Args[5], os.Args[6:], bufio.NewScanner(os.Stdin)}
	h.input.Buffer(make([]byte, 4096), 8<<20)
	switch h.kind {
	case "traex":
		switch h.args[0] {
		case "--version":
			if h.scenario == "exec-unknown-version" {
				fmt.Println("traecli 0.218.0")
			} else {
				fmt.Println("traecli 0.217.0")
			}
		case "exec":
			h.traeExec()
		default:
			h.codex()
		}
	case "codex":
		h.codex()
	case "pi":
		h.pi()
	case "antigravity":
		h.agy()
	default:
		os.Exit(91)
	}
	os.Exit(0)
}

func cliRequire(ok bool) {
	if !ok {
		os.Exit(92)
	}
}

func (h cliHarness) read() map[string]any {
	if !h.input.Scan() {
		os.Exit(93)
	}
	var row map[string]any
	cliRequire(decode(h.input.Bytes(), &row) == nil)
	return row
}

func (h cliHarness) hasArg(name string) string {
	for i, argument := range h.args {
		if argument == name && i+1 < len(h.args) {
			return h.args[i+1]
		}
	}
	return ""
}

func cliEmit(row any) { cliRequire(json.NewEncoder(os.Stdout).Encode(row) == nil) }

func cliNotify(method string, params map[string]any) {
	cliEmit(map[string]any{"method": method, "params": params})
}

func cliReply(request, result map[string]any) {
	cliEmit(map[string]any{"id": request["id"], "result": result})
}

func outputValue(rawSchema any) map[string]any {
	if _, ok := object(object(rawSchema)["properties"])["ok"]; ok {
		return map[string]any{"ok": true}
	}
	return map[string]any{"text": "hello"}
}

func (h cliHarness) spawnGrandchild() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	child := exec.Command("/bin/sleep", "300")
	cliRequire(child.Start() == nil)
	cliRequire(os.WriteFile(h.ready, []byte(strconv.Itoa(child.Process.Pid)), 0o600) == nil)
	// Group signals reach the child directly. The session leader waits for it.
	<-sig
	_ = child.Process.Kill()
	_ = child.Wait()
	os.Exit(0)
}

func (h cliHarness) codex() {
	if h.args[0] == "features" {
		if h.scenario == "features-gated" {
			h.deadlineGate("features")
		}
		fmt.Println("shell_tool stable true")
		fmt.Println("plugins stable false")
		return
	}
	cliRequire(strings.Join(h.args, " ") == "app-server --strict-config --stdio")
	config := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	provider := "openai"
	if h.kind == "traex" {
		config = filepath.Join(os.Getenv("TRAE_HOME"), "traecli.toml")
		provider = "trae"
	}
	raw, err := os.ReadFile(config)
	cliRequire(err == nil && strings.Contains(string(raw), `service_tier = "fast"`) && strings.Contains(string(raw), `model_reasoning_effort = "high"`))
	if (h.scenario == "unknown-feature" || h.scenario == "hard-feature-fallback") && strings.Contains(string(raw), "plugins = false") {
		if h.scenario == "hard-feature-fallback" {
			h.deadlineGate("first-spawn")
		}
		fmt.Fprintln(os.Stderr, `unknown field "features.plugins"`)
		os.Exit(2)
	}
	init := h.read()
	cliRequire(init["method"] == "initialize")
	if h.scenario == "hard-feature-fallback" {
		h.deadlineGate("second-spawn")
	}
	cliReply(init, map[string]any{})
	cliRequire(h.read()["method"] == "initialized")
	thread := h.read()
	cliRequire(thread["method"] == "thread/start")
	cliReply(thread, map[string]any{"thread": map[string]any{"id": "thread"}, "model": "model-1", "modelProvider": provider,
		"runtimeWorkspaceRoots": []any{}, "activePermissionProfile": map[string]any{"id": "test_profile"}})
	request := h.read()
	cliRequire(request["method"] == "turn/start")
	params := object(request["params"])
	reply := func() { cliReply(request, map[string]any{"turn": map[string]any{"id": "turn"}}) }
	announce := func() {
		cliNotify("turn/started", map[string]any{"threadId": "thread", "turn": map[string]any{"id": "turn"}})
	}
	item := func(kind, output string) {
		cliNotify("item/completed", map[string]any{"threadId": "thread", "turnId": "turn", "item": map[string]any{"type": kind, "phase": "final_answer", "text": output}})
	}
	turnError := func(id string, retry bool) {
		cliNotify("error", map[string]any{"threadId": "thread", "turnId": id, "willRetry": retry,
			"error": map[string]any{"codexErrorInfo": map[string]any{"responseStreamDisconnected": map[string]any{}}, "message": "Bearer raw-provider-secret"}})
	}
	if h.scenario == "nonretry-before-start" {
		turnError("turn", false)
		return
	}
	before := h.scenario == "retry-before-reply"
	if !before {
		reply()
	}
	announce()
	terminal := func(status string, failure any) {
		cliNotify("turn/completed", map[string]any{"threadId": "thread", "turn": map[string]any{"id": "turn", "status": status, "error": failure}})
	}
	if strings.HasPrefix(h.scenario, "compaction") {
		thread, turn := "thread", "turn"
		if h.scenario == "compaction-wrong-turn" {
			turn = "other"
		}
		if h.scenario == "compaction-wrong-thread" {
			thread = "other"
		}
		cliNotify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "compact", "type": "contextCompaction"}})
		switch h.scenario {
		case "compaction-wrong-turn", "compaction-wrong-thread":
			return
		case "compaction-failed":
			terminal("failed", map[string]any{"codexErrorInfo": map[string]any{"responseStreamDisconnected": map[string]any{}}, "message": "Bearer raw-provider-secret"})
			return
		case "compaction-interrupted":
			terminal("interrupted", nil)
			return
		case "compaction-timeout":
			cliRequire(h.read()["method"] == "turn/interrupt")
			return
		}
		cliNotify("thread/compacted", map[string]any{"threadId": "thread", "turnId": "turn"})
		cliNotify("item/completed", map[string]any{"threadId": "thread", "turnId": "turn", "item": map[string]any{"id": "compact", "type": "contextCompaction"}})
	}
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliNotify("item/reasoning/textDelta", map[string]any{"threadId": "thread", "turnId": "turn", "delta": "thinking"})
		h.deadlineGate("end")
	case "five-retries":
		for range 5 {
			turnError("turn", true)
		}
	case "retry-chatter", "ignored-chatter", "duplicate-chatter", "foreign-telemetry":
		for range 3 {
			for range 32 {
				switch h.scenario {
				case "retry-chatter":
					turnError("turn", true)
				case "ignored-chatter":
					cliNotify("thread/status/changed", map[string]any{"threadId": "thread", "status": "active"})
				case "duplicate-chatter":
					announce()
				case "foreign-telemetry":
					cliNotify("thread/tokenUsage/updated", map[string]any{"threadId": "other", "turnId": "other"})
				}
			}
			cliNotify("thread/tokenUsage/updated", map[string]any{"threadId": "thread", "turnId": "turn"})
		}
		cliRequire(h.read()["method"] == "turn/interrupt")
		return
	case "fragmented-frame":
		frame := encodeJSON(map[string]any{"method": "item/completed", "params": map[string]any{
			"threadId": "thread", "turnId": "turn", "item": map[string]any{"type": "agentMessage", "text": encodeJSON(map[string]any{"text": strings.Repeat("x", 64<<10)})},
		}})
		for offset := 0; offset < len(frame); offset += 1024 {
			_, err := fmt.Fprint(os.Stdout, frame[offset:min(offset+1024, len(frame))])
			cliRequire(err == nil)
		}
		fmt.Fprintln(os.Stdout)
		terminal("completed", nil)
		return
	case "cancel":
		h.spawnGrandchild()
	case "tool":
		item("commandExecution", "Bearer raw-provider-secret")
		return
	case "unrecognized-item":
		item("privateProtocolMarker", "Bearer raw-provider-secret")
		return
	case "unrecognized-notification":
		cliNotify("item/reasoning/privateProtocolMarker", map[string]any{"threadId": "thread", "turnId": "turn"})
		return
	case "tool-request":
		cliEmit(map[string]any{"id": 99, "method": "item/tool/call", "params": map[string]any{"threadId": "thread", "turnId": "turn", "arguments": "Bearer raw-provider-secret"}})
		return
	case "compaction-invalid-answer":
		item("agentMessage", `{"ok":"wrong"}`)
		terminal("completed", nil)
		return
	case "retry-before-reply", "retry-after-reply", "wrong-turn", "nonretry", "retry-silence":
		item("agentMessage", `{"text":"partial"}`)
		id := "turn"
		if h.scenario == "wrong-turn" {
			id = "other"
		}
		turnError(id, h.scenario != "nonretry")
		if h.scenario == "retry-silence" {
			cliRequire(h.read()["method"] == "turn/interrupt")
			return
		}
	}
	if before {
		reply()
	}
	item("agentMessage", encodeJSON(outputValue(params["outputSchema"])))
	terminal("completed", nil)
}

var extensionValue = regexp.MustCompile(`(?m)^const (digest|prefix) = "([^"]+)";$`)

func (h cliHarness) pi() {
	cliRequire(h.hasArg("--provider") == "ollama" && h.hasArg("--mode") == "rpc")
	ext, err := os.ReadFile(h.hasArg("--extension"))
	cliRequire(err == nil)
	exports := map[string]string{}
	for _, match := range extensionValue.FindAllStringSubmatch(string(ext), -1) {
		exports[match[1]] = match[2]
	}
	cliRequire(exports["prefix"] == "test_schema" && exports["digest"] != "")
	step := func(command string, data map[string]any) {
		row := h.read()
		cliRequire(row["type"] == command)
		if command != "get_state" {
			cliRequire(row["enabled"] == false)
		}
		cliEmit(map[string]any{"type": "response", "command": command, "success": true, "id": row["id"], "data": data})
	}
	state := map[string]any{"model": map[string]any{"provider": "ollama", "id": "model-1"}, "isStreaming": false, "isCompacting": false, "pendingMessageCount": 0, "autoCompactionEnabled": h.scenario == "compaction-still-enabled"}
	step("set_auto_retry", nil)
	if h.scenario == "compaction-config-rejected" {
		row := h.read()
		cliRequire(row["type"] == "set_auto_compaction" && row["enabled"] == false)
		cliEmit(map[string]any{"type": "response", "command": "set_auto_compaction", "success": false, "id": row["id"]})
		return
	}
	step("set_auto_compaction", nil)
	step("get_state", state)
	if h.scenario == "compaction-still-enabled" {
		return
	}
	prompt := h.read()
	cliRequire(prompt["type"] == "prompt")
	cliEmit(map[string]any{"type": "response", "command": "prompt", "id": prompt["id"], "success": true})
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliEmit(map[string]any{"type": "message_update"})
		h.deadlineGate("end")
	case "cancel":
		h.spawnGrandchild()
	case "tool":
		cliEmit(map[string]any{"type": "tool_execution_start"})
		return
	case "compaction_start", "compaction_end":
		cliEmit(map[string]any{"type": h.scenario})
		return
	}
	message := text(prompt["message"])
	_, schemaRaw, ok := strings.Cut(message, "Return only JSON matching:\n")
	var schema map[string]any
	cliRequire(ok && decode([]byte(schemaRaw), &schema) == nil)
	digest := exports["digest"]
	cliRequire(json.NewEncoder(os.Stderr).Encode(map[string]any{"type": "test_schema_bound", "schema_sha256": digest}) == nil)
	if h.scenario != "bad-binding" {
		cliRequire(json.NewEncoder(os.Stderr).Encode(map[string]any{"type": "test_schema_response", "schema_sha256": digest, "status": 200}) == nil)
	}
	cliEmit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "stop",
		"content": []any{map[string]any{"type": "text", "text": encodeJSON(outputValue(schema))}}}})
	cliEmit(map[string]any{"type": "agent_end", "willRetry": false})
	cliEmit(map[string]any{"type": "agent_settled"})
	step("get_state", state)
}

func (h cliHarness) agy() {
	cliRequire(h.hasArg("--input-format") == "stream-json" && h.hasArg("--output-format") == "stream-json")
	raw, err := os.ReadFile(h.hasArg("--json-schema"))
	var schema map[string]any
	cliRequire(err == nil && decode(raw, &schema) == nil)
	cwd, err := os.Getwd()
	cliRequire(err == nil)
	init := map[string]any{"tools": []any{}, "model": "model-1", "agent": h.hasArg("--agent"), "cwd": cwd, "json_schema": schema}
	switch h.scenario {
	case "tools-init":
		init["tools"] = []string{"shell"}
	case "model-init":
		init["model"] = "wrong"
	case "schema-init":
		init["json_schema"] = map[string]any{}
	case "auth", "location":
		reason := "authentication failed: Bearer secret"
		if h.scenario == "location" {
			reason = "not currently available in your location: Bearer secret"
		}
		cliEmit(map[string]any{"event": "result", "result": map[string]any{"status": "ERROR", "error": reason}})
		return
	}
	cliEmit(map[string]any{"event": "init", "conversation_id": "conversation", "init": init})
	if strings.HasSuffix(h.scenario, "-init") {
		return
	}
	cliRequire(h.read()["event"] == "user")
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliEmit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "conversation"}})
		h.deadlineGate("end")
	case "remote-interrupted":
		cliEmit(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "conversation", "status": "INTERRUPTED"}})
		return
	case "cancel":
		h.spawnGrandchild()
	case "tool":
		cliEmit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "conversation", "step_type": "SUBAGENT"}})
		return
	case "tool-step-metadata":
		cliEmit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "conversation", "tool_info": map[string]any{"private": "Bearer raw-provider-secret"}}})
		return
	case "progress-wrong-conversation":
		cliEmit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "other"}})
		return
	case "unrecognized-event":
		cliEmit(map[string]any{"event": "privateProtocolMarker"})
		return
	}
	cliEmit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "conversation"}})
	cliEmit(map[string]any{"event": "result", "result": map[string]any{"status": "SUCCESS", "conversation_id": "conversation", "structured_output": outputValue(schema)}})
}

func TestStrictifyAndValidate(t *testing.T) {
	schema := map[string]any{
		"type": "object", "required": []string{"choice"}, "properties": map[string]any{
			"z": map[string]any{"type": "string", "default": "x"},
			"choice": map[string]any{
				"discriminator": map[string]any{"propertyName": "tag"},
				"oneOf":         []any{map[string]any{"$ref": "#/$defs/positive"}, map[string]any{"const": "other"}},
			},
			"a": map[string]any{"type": "array", "prefixItems": []any{map[string]any{"const": "first"}},
				"items": map[string]any{"type": "integer"}, "minItems": int64(2), "maxItems": int64(3)},
		},
		"$defs": map[string]any{"positive": map[string]any{"allOf": []any{map[string]any{"type": "integer", "minimum": 1},
			map[string]any{"exclusiveMaximum": 5}, "notSchemaPlaceholder"}}},
	}
	def := object(object(schema["$defs"])["positive"])
	def["allOf"].([]any)[2] = map[string]any{"not": map[string]any{"enum": []int{3, 4}}}
	strict, err := StrictifySchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	if strict["additionalProperties"] != false || encodeJSON(strict["required"]) != `["choice","a","z"]` {
		t.Fatalf("%+v", strict)
	}
	properties := object(strict["properties"])
	if object(properties["z"])["default"] != nil || object(properties["choice"])["oneOf"] != nil ||
		object(object(schema["properties"])["z"])["default"] != "x" {
		t.Fatal("strictification mutated the source or retained unsupported keywords")
	}
	for _, test := range []struct {
		raw  string
		pass bool
	}{
		{`{"a":["first",2],"choice":2,"z":"keep"}`, true},
		{`{"a":["first",2],"choice":"other","z":"keep"}`, true},
		{`{"a":["first",2],"choice":3,"z":"keep"}`, false},
		{`{"a":["first",2],"choice":5,"z":"keep"}`, false},
		{`{"a":["first",2],"choice":2,"z":"keep","extra":0}`, false},
		{`{"a":["first",2.5],"choice":2,"z":"keep"}`, false},
		{`{"a":["first",2],"choice":2}`, false},
	} {
		out, err := ValidateOutput(test.raw, schema, strict, 0)
		if (err == nil) != test.pass || err == nil && out != test.raw {
			t.Errorf("%s: %q %v", test.raw, out, err)
		}
	}
	for _, bad := range []map[string]any{
		{"$ref": "https://example.test/a"}, {"oneOf": []any{map[string]any{"const": "x"}}},
		{"type": "object", "additionalProperties": true}, {"type": "invalid"},
	} {
		if _, err := StrictifySchema(bad); err == nil {
			t.Errorf("accepted invalid schema: %v", bad)
		}
	}
	if err := ValidateJSON(map[string]any{"type": "string", "minLength": 2, "maxLength": 2, "pattern": "^é"}, "éx"); err != nil {
		t.Fatal(err)
	}
}

func TestRequestSamplingAndText(t *testing.T) {
	raw := `{"model":"m","messages":[{"role":"system","content":"system"},{"role":"developer","content":"dev"},{"role":"user","content":[{"type":"text","text":"content"}]},{"role":"assistant","content":"reply"}]`
	for _, suffix := range []string{`}`, `,"temperature":0,"top_p":0,"max_output_tokens":0}`} {
		req, err := ParseChatRequest([]byte(raw+suffix), "m", 0)
		if err != nil {
			t.Fatal(err)
		}
		if req.System != "system\n\ndev" || req.Prompt != `[{"role":"user","content":"content"},{"role":"assistant","content":"reply"}]` {
			t.Fatalf("%+v", req)
		}
		sample := req.Sampling
		if suffix == "}" {
			if sample.Temperature != nil || sample.TopP != nil || sample.MaxOutputTokens != nil {
				t.Fatal("sampling supplied by default")
			}
		} else {
			if sample.Temperature == nil || sample.TopP == nil || sample.MaxOutputTokens == nil || *sample.Temperature != 0 || *sample.TopP != 0 || *sample.MaxOutputTokens != 0 {
				t.Fatalf("explicit zero omitted: %+v", sample)
			}
			_, err := Execute(context.Background(), ExecOptions{BridgeKind: "codex"}, req)
			requireBridgeError(t, err, "bridge_sampling_unsupported")
		}
		out, err := ValidateOutput(`{"text":"hi"}`, req.OriginalSchema, req.TransportSchema, 0)
		if err != nil || out != "hi" {
			t.Fatalf("%q %v", out, err)
		}
	}
	for _, suffix := range []string{`,"stream":true}`, `,"tools":[{}]}`, `,"functions":[{}]}`, `,"max_tokens":3,"max_output_tokens":0}`} {
		if _, err := ParseChatRequest([]byte(raw+suffix), "m", 0); err == nil {
			t.Errorf("accepted %s", suffix)
		}
	}
	var exact any
	if err := decode([]byte("9007199254740993"), &exact); err != nil {
		t.Fatal(err)
	}
	if ValidateJSON(map[string]any{"enum": []any{json.Number("9007199254740992")}}, exact) == nil {
		t.Fatal("lost numeric precision")
	}
}

func TestActivityAcrossStdoutAndStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clock := NewActivityClock(300 * time.Millisecond)
	cmd := exec.Command("/bin/sh", "-c", `printf 'part'; for n in 1 2 3 4 5 6; do
   /bin/sleep 0.08
   if [ $((n % 2)) = 0 ]; then printf x; else printf activity >&2; fi
 done
 printf '\n'
 /bin/sleep 3`)
	start := time.Now()
	process, err := StartIsolatedProcess(ctx, cmd, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := process.Reap(ctx, time.Second, time.Second); err != nil {
			t.Error(err)
		}
	}()
	line, err := ReadLineWithIdle(ctx, process.Stdout, clock, 64)
	if err != nil || string(line) != "partxxx\n" || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("line: %q %v", line, err)
	}
	if _, err = ReadLineWithIdle(ctx, process.Stdout, clock, 64); !errors.Is(err, ErrIdleTimeout) {
		t.Fatalf("silence returned %v", err)
	}
	if !clock.Expired() {
		t.Fatal("deadline not expired")
	}
	if scrubbed := ScrubSecrets(`Authorization: Bearer hidden, "api_key": "sk-mytoken", plain Bearer pretend`); strings.Contains(scrubbed, "hidden") || strings.Contains(scrubbed, "mytoken") || strings.Contains(scrubbed, "pretend") {
		t.Fatal(scrubbed)
	}
}

func TestChildPathPreservesSymlinkLauncherDirAndShebangInterpreter(t *testing.T) {
	root := t.TempDir()
	nvmBin := filepath.Join(root, "nvm", "bin")
	pkgBin := filepath.Join(root, "nvm", "lib", "node_modules", "pkg", "bin")
	authHome := filepath.Join(root, "codex-home")
	for _, dir := range []string{nvmBin, pkgBin, authHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"tokens":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeNode := filepath.Join(nvmBin, "fake_node_interp")
	if err := os.WriteFile(fakeNode, []byte("#!/bin/sh\necho fake-node-ok\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	scriptTarget := filepath.Join(pkgBin, "cli.js")
	if err := os.WriteFile(scriptTarget, []byte("#!/usr/bin/env fake_node_interp\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkLauncher := filepath.Join(nvmBin, "codex")
	if err := os.Symlink(filepath.Join("..", "lib", "node_modules", "pkg", "bin", "cli.js"), symlinkLauncher); err != nil {
		t.Fatal(err)
	}

	rt, err := agents.CheckBridgeRuntime(agents.HostCodex, symlinkLauncher, authHome, agents.ModelDefaultsOptions{})
	if err != nil {
		t.Fatalf("CheckBridgeRuntime: %v", err)
	}
	resolvedNvmBin, _ := filepath.EvalSymlinks(nvmBin)
	if rt.LauncherDir != resolvedNvmBin {
		t.Fatalf("LauncherDir = %q, want %q", rt.LauncherDir, resolvedNvmBin)
	}
	childPath := buildChildPath(ExecOptions{Executable: rt.Executable, LauncherDir: rt.LauncherDir})
	if !strings.Contains(childPath, resolvedNvmBin) {
		t.Fatalf("buildChildPath %q missing symlink launcher dir %q", childPath, resolvedNvmBin)
	}
	cmd := exec.Command(rt.Executable)
	cmd.Env = []string{"PATH=" + childPath}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "fake-node-ok" {
		t.Fatalf("executing symlinked env-shebang CLI failed: out=%q err=%v", out, err)
	}

	// Case 2: interpreter sits in a separate directory (e.g. Homebrew bin) discovered strictly from host PATH.
	brewBin := filepath.Join(root, "brew", "bin")
	unrelatedBin := filepath.Join(root, "unrelated", "bin")
	for _, dir := range []string{brewBin, unrelatedBin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(brewBin, "custom_env_interp"), []byte("#!/bin/sh\necho brew-ok\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	standaloneScript := filepath.Join(pkgBin, "standalone.js")
	if err := os.WriteFile(standaloneScript, []byte("#!/usr/bin/env custom_env_interp\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolvedBrewBin, _ := filepath.EvalSymlinks(brewBin)
	resolvedUnrelated, _ := filepath.EvalSymlinks(unrelatedBin)
	pathWithFallback := buildChildPath(ExecOptions{
		Executable: standaloneScript,
		Environ: func(key string) string {
			if key == "PATH" {
				return unrelatedBin + string(os.PathListSeparator) + brewBin
			}
			return ""
		},
	})
	if !strings.Contains(pathWithFallback, resolvedBrewBin) {
		t.Fatalf("buildChildPath %q missing shebang interpreter dir %q", pathWithFallback, resolvedBrewBin)
	}
	if strings.Contains(pathWithFallback, resolvedUnrelated) {
		t.Fatalf("buildChildPath %q leaked unrelated host PATH dir %q", pathWithFallback, resolvedUnrelated)
	}
}
