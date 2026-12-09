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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func helperCLI(t *testing.T, out, test string, args ...string) {
	t.Helper()
	binary, err := os.Executable()
	must(t, err)
	quoted := []string{shellQuote(binary), "-test.run=" + shellQuote("^"+test+"$"), "--"}
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	testFile(t, out, "#!/bin/sh\nexport GORACE=atexit_sleep_ms=0\nexec "+strings.Join(quoted, " ")+" \"$@\"\n", 0o700)
}

func requireBridgeError(t *testing.T, err error, code string) {
	t.Helper()
	var result *BridgeError
	check(t, !(!errors.As(err, &result) || result.Code != code || err.Error() != code), "error %v, want %s", err, code)
}

func testFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(body), mode))
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func cliOptions(t *testing.T, kind, scenario string) (ExecOptions, string) {
	t.Helper()
	root := t.TempDir()
	opts := testOptions(t, root, kind, "{}")
	opts.IdleTimeout, opts.RequestID, opts.PermissionProfile = 8*time.Second, "test-id", "test_profile"
	ready := filepath.Join(root, "ready")
	helperCLI(t, opts.Executable, "TestBridgeCLIHelper", kind, scenario, ready, "")
	return opts, ready
}

func testOptions(t *testing.T, root, kind, auth string) ExecOptions {
	t.Helper()
	opts := ExecOptions{BridgeKind: kind, Executable: filepath.Join(root, "agent"), AuthHome: filepath.Join(root, "auth"),
		Model: "model-1", SchemaEventPrefix: "test_schema", SchemaName: "test_output",
		Defaults: &agents.ModelDefaults{Model: "model-1", Provider: "openai", ReasoningEffort: "high", ServiceTier: "fast"}}
	path := filepath.Join(opts.AuthHome, "auth.json")
	switch kind {
	case "traex":
		opts.Defaults.Provider = "trae"
		path = filepath.Join(opts.AuthHome, "cli", "auth.json")
	case "pi":
		opts.Defaults.Provider, opts.Defaults.ThinkingLevel = "ollama", "high"
	case "antigravity":
		opts.Defaults.Provider = "google"
		opts.AuthHome = filepath.Join(root, ".gemini", "config")
		must(t, os.MkdirAll(opts.AuthHome, 0o700))
		path, auth = filepath.Join(root, ".gemini", "antigravity-cli", "settings.json"), `{"model":"model-1"}`
	}
	testFile(t, path, auth, 0o600)
	return opts
}

func makeRequest(t *testing.T, structured bool) *ParsedRequest {
	t.Helper()
	return testRequest(t, "model-1", "", "sample", structured, false)
}

func testRequest(t *testing.T, model, system, prompt string, structured, tagged bool) *ParsedRequest {
	t.Helper()
	messages := []Message{{"user", prompt}}
	if system != "" {
		messages = []Message{{"system", system}, {"user", prompt}}
	}
	body := map[string]any{"model": model, "messages": messages}
	if structured {
		props := map[string]any{"ok": map[string]any{"type": "boolean"}}
		required := []string{"ok"}
		if tagged {
			props["tag"] = map[string]any{"type": "string"}
			required = append(required, "tag")
		}
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"schema": map[string]any{"type": "object", "properties": props, "required": required},
		}}
	}
	req, err := ParseChatRequest([]byte(encodeJSON(body)), model, 0)
	must(t, err)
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
			ctx := t.Context()
			var elapsed fakeElapsed
			timeout := test.scenario == "retry-silence" || test.scenario == "compaction-timeout"
			if timeout {
				ctx = WithExecutionClock(ctx, elapsed.clock(opts.IdleTimeout, DefaultTurnTimeout))
			}
			var traces []TraceEvent
			opts.OnTrace = func(event TraceEvent) {
				traces = append(traces, event)
				if timeout {
					elapsed.set(opts.IdleTimeout)
				}
			}
			value, err := executeCodexWithPool(ctx, opts, makeRequest(t, test.structured), defaultCodexPool)
			requireCompletion(t, value, err, test.code, test.structured)
			expected := TraceEvent{RequestID: opts.RequestID, BridgeKind: test.kind}
			var want []TraceEvent
			switch {
			case strings.HasPrefix(test.scenario, "compaction"):
				expected.Event = "codex_context_compaction"
				for _, method := range compactionTraceMethods[test.scenario] {
					expected.Method = method
					want = append(want, expected)
				}
			case test.retry || strings.HasPrefix(test.scenario, "nonretry"):
				expected.Event, expected.Code, expected.WillRetry = "codex_turn_error", "codex_stream_disconnected", test.retry
				want = append(want, expected)
			case test.code == "codex_unexpected_tool_execution" || test.code == "codex_event_unrecognized":
				expected.Event, expected.Code = "codex_item_rejected", test.code
				expected.Method, expected.ItemType = "item/completed", "commandExecution"
				switch test.scenario {
				case "unrecognized-item":
					expected.ItemType = "unknown"
				case "unrecognized-notification":
					expected.Method, expected.ItemType = "unknown", "none"
				case "tool-request":
					expected.Method, expected.ItemType = "item/tool/call", "none"
				}
				want = append(want, expected)
			}
			check(t, slices.Equal(traces, want), "trace: %+v, want %+v", traces, want)
		})
	}
}

var compactionTraceMethods = map[string][]string{
	"compaction":                {"item/started", "thread/compacted", "item/completed"},
	"compaction-invalid-answer": {"item/started", "thread/compacted", "item/completed"},
	"compaction-failed":         {"item/started"}, "compaction-interrupted": {"item/started"}, "compaction-timeout": {"item/started"},
}

func requireCompletion(t *testing.T, out string, err error, code string, structured bool) {
	t.Helper()
	if code != "" {
		requireBridgeError(t, err, code)
		return
	}
	want := "hello"
	if structured {
		want = `{"ok":true}`
	}
	check(t, err == nil && out == want, "completion = %q %v, want %q", out, err, want)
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
			result, err := Execute(t.Context(), opts, makeRequest(t, test.structured))
			requireCompletion(t, result, err, test.code, test.structured)
		})
	}
}

func TestAntigravityEffortFlagsAndInitValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scenario string
		model    string
		source   string
		effort   string
		wantCode string
	}{
		{
			name:     "custom with explicit effort matches resolved variant",
			scenario: "custom-effort-resolved",
			model:    "gemini-4-neon",
			source:   agents.ExplicitModelSource,
			effort:   "low",
		},
		{
			name:     "custom with default effort omits --effort and matches default variant",
			scenario: "custom-default-effort-resolved",
			model:    "gemini-4-neon",
			source:   agents.ExplicitModelSource,
			effort:   "",
		},
		{
			name:     "follow mode omits --effort even when ReasoningEffort is parsed from display name",
			scenario: "require-no-effort",
			model:    "Gemini 4 Neon (XHigh)",
			source:   "agent_config",
			effort:   "xhigh",
		},
		{
			name:     "custom rejects wrong effort variant",
			scenario: "custom-wrong-effort",
			model:    "gemini-4-neon",
			source:   agents.ExplicitModelSource,
			effort:   "low",
			wantCode: "antigravity_model_or_context_changed",
		},
		{
			name:     "custom rejects cross-family switch",
			scenario: "custom-wrong-family",
			model:    "gemini-4-neon",
			source:   agents.ExplicitModelSource,
			effort:   "low",
			wantCode: "antigravity_model_or_context_changed",
		},
		{
			name:     "custom rejects non-effort suffix variant",
			scenario: "custom-invalid-suffix",
			model:    "gemini-4-neon",
			source:   agents.ExplicitModelSource,
			effort:   "",
			wantCode: "antigravity_model_or_context_changed",
		},
		{
			name:     "follow mode rejects silent effort change on variant model id",
			scenario: "follow-variant-switched",
			model:    "gemini-4-neon-xhigh",
			source:   "agent_config",
			effort:   "xhigh",
			wantCode: "antigravity_model_or_context_changed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := cliOptions(t, "antigravity", tc.scenario)
			opts.Model = tc.model
			opts.Defaults = &agents.ModelDefaults{
				Model:           tc.model,
				Provider:        "google",
				Source:          tc.source,
				ReasoningEffort: tc.effort,
			}
			result, err := Execute(t.Context(), opts, testRequest(t, tc.model, "", "sample", true, false))
			requireCompletion(t, result, err, tc.wantCode, true)
		})
	}
}

func TestCancellationReapsProcessGroup(t *testing.T) {
	for _, kind := range []string{"codex", "traex", "pi", "antigravity"} {
		t.Run(kind, func(t *testing.T) {
			opts, ready := cliOptions(t, kind, "cancel")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := bridgeTurn(ctx, opts, makeRequest(t, false))
			pid := waitForChild(t, ready, done)
			cancel()
			requireBridgeContract(t, awaitError(t, done, 9*time.Second), errorKind(kind)+"_cancelled", 499, DispatchPhaseIssued, context.Canceled)
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("grandchild %d still exists: %v", pid, err)
			}
		})
	}
}

func waitForChild(t *testing.T, ready string, done <-chan error) int {
	t.Helper()
	var pid int
	waitCondition(t, 5*time.Second, "bridge ready marker "+ready, func() bool {
		select {
		case err := <-done:
			t.Fatalf("bridge stopped before ready: %v", err)
		default:
		}
		data, _ := os.ReadFile(ready)
		pid, _ = strconv.Atoi(string(data))
		return pid > 1
	})
	return pid
}

type cliHarness struct {
	kind, scenario, ready, log string
	args                       []string
	input                      *bufio.Scanner
}

func TestBridgeCLIHelper(t *testing.T) {
	if len(os.Args) < 8 || os.Args[2] != "--" {
		return
	}
	h := cliHarness{os.Args[3], os.Args[4], os.Args[5], os.Args[6], os.Args[7:], bufio.NewScanner(os.Stdin)}
	h.input.Buffer(make([]byte, 4096), 8<<20)
	switch h.kind {
	case "traex":
		switch {
		case len(h.args) >= 2 && h.args[0] == "exec" && h.args[1] == "--help":
			if h.scenario == "exec-tools-not-isolated" {
				fmt.Println("Usage: traecli exec --strict-config --ephemeral --skip-git-repo-check --ignore-rules --json --output-schema <FILE>")
			} else {
				fmt.Println("Usage: traecli exec --strict-config --ephemeral --skip-git-repo-check --ignore-rules --json --output-schema <FILE> --disallowed-tool <TOOL>")
			}
		case h.args[0] == "exec":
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
	row := h.tryRead()
	cliRequire(row != nil)
	return row
}

func (h cliHarness) tryRead() map[string]any {
	if !h.input.Scan() {
		return nil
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

func (h cliHarness) withGrandchild(beforeSignal func()) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	child := exec.Command("/bin/sleep", "300")
	cliRequire(child.Start() == nil)
	cliRequire(os.WriteFile(h.ready, []byte(strconv.Itoa(child.Process.Pid)), 0o600) == nil)
	if beforeSignal != nil {
		beforeSignal()
	}
	<-sig
	_ = child.Process.Kill()
	_ = child.Wait()
	os.Exit(0)
}

func (h cliHarness) waitForInterrupt(record func()) {
	if h.tryRead()["method"] == "turn/interrupt" {
		record()
	}
}

func (h cliHarness) features() bool {
	if h.args[0] != "features" {
		return false
	}
	if h.scenario == "features-gated" {
		h.deadlineGate("features")
	}
	fmt.Println("shell_tool stable true")
	fmt.Println("plugins stable false")
	return true
}

func (h cliHarness) codexPaths() (string, string, string) {
	if h.kind == "traex" {
		home := os.Getenv("TRAE_HOME")
		return home, filepath.Join(home, "traecli.toml"), "trae"
	}
	home := os.Getenv("CODEX_HOME")
	return home, filepath.Join(home, "config.toml"), "openai"
}

func cliThreadReply(request map[string]any, thread, model, provider, permissions string) {
	cliReply(request, map[string]any{"thread": map[string]any{"id": thread}, "model": model, "modelProvider": provider,
		"runtimeWorkspaceRoots": []any{}, "activePermissionProfile": map[string]any{"id": permissions}})
}

type cliTurn struct{ thread, id string }

func (v cliTurn) event(method string, params map[string]any) {
	params["threadId"], params["turnId"] = v.thread, v.id
	cliNotify(method, params)
}

func (v cliTurn) item(kind, answer string) {
	v.event("item/completed", map[string]any{"item": map[string]any{"type": kind, "phase": "final_answer", "text": answer}})
}

func (v cliTurn) terminal(status string, failure any) {
	cliNotify("turn/completed", map[string]any{"threadId": v.thread, "turn": map[string]any{"id": v.id, "status": status, "error": failure}})
}

func (v cliTurn) remote(retry bool, message string) {
	v.event("error", map[string]any{"willRetry": retry, "error": streamDisconnected(message)})
}

func streamDisconnected(message string) map[string]any {
	return map[string]any{"codexErrorInfo": map[string]any{"responseStreamDisconnected": map[string]any{}}, "message": message}
}

func (h cliHarness) codex() {
	if h.features() {
		return
	}
	cliRequire(strings.Join(h.args, " ") == "app-server --strict-config --stdio")
	private, path, provider := h.codexPaths()
	raw, err := os.ReadFile(path)
	cliRequire(err == nil)
	cfg := string(raw)
	if h.log == "" {
		cliRequire(strings.Contains(cfg, `service_tier = "fast"`) && strings.Contains(cfg, `model_reasoning_effort = "high"`))
	}
	if (h.scenario == "unknown-feature" || h.scenario == "hard-feature-fallback") && strings.Contains(cfg, "plugins = false") {
		if h.scenario == "hard-feature-fallback" {
			h.deadlineGate("first-spawn")
		}
		fmt.Fprintln(os.Stderr, `unknown field "features.plugins"`)
		os.Exit(2)
	}
	init := h.expect("method", "initialize")
	h.record(poolHelperEvent{Event: "initialize", Workspace: filepath.Dir(private)})
	switch {
	case h.scenario == "hard-feature-fallback":
		h.deadlineGate("second-spawn")
	case h.scenario == "hard-stale-recovery" && !pathGone(h.ready+".stale"):
		h.deadlineGate("fresh-init")
	}
	cliReply(init, map[string]any{})
	h.expect("method", "initialized")
	h.record(poolHelperEvent{Event: "initialized"})
	model, permissions := "model-1", "test_profile"
	if h.log != "" {
		model, permissions = cliConfigValue(cfg, "model"), cliConfigValue(cfg, "default_permissions")
	}
	for i := 1; ; i++ {
		threadReq := h.tryRead()
		if threadReq == nil {
			return
		}
		cliRequire(threadReq["method"] == "thread/start")
		turn := cliTurn{"thread", "turn"}
		params := object(threadReq["params"])
		if h.log != "" {
			if i == 2 && (h.scenario == "die-on-second-thread-start" || h.scenario == "hard-stale-recovery") {
				if h.scenario == "hard-stale-recovery" {
					h.deadlineGate("stale")
				}
				h.record(poolHelperEvent{Event: "die_before_turn"})
				return
			}
			turn = cliTurn{fmt.Sprintf("thread-%d-%d", os.Getpid(), i), fmt.Sprintf("turn-%d-%d", os.Getpid(), i)}
			h.record(poolHelperEvent{Event: "thread/start", Ephemeral: params["ephemeral"] == true})
			cliNotify("thread/started", map[string]any{"thread": map[string]any{"id": turn.thread}})
		}
		cliThreadReply(threadReq, turn.thread, model, provider, permissions)
		request := h.expect("method", "turn/start")
		if h.log == "" {
			h.protocolTurn(turn, request)
			return
		}
		h.record(poolHelperEvent{Event: "turn/start"})
		turn.reply(request)
		turn.announce()
		h.poolTurn(turn, i, params, object(request["params"]))
	}
}

func cliConfigValue(config, key string) string {
	for _, line := range strings.Split(config, "\n") {
		if value, ok := strings.CutPrefix(line, key+" = "); ok {
			var decoded string
			if json.Unmarshal([]byte(value), &decoded) == nil {
				return decoded
			}
		}
	}
	return ""
}

func (h cliHarness) expect(field, value string) map[string]any {
	row := h.read()
	cliRequire(row[field] == value)
	return row
}

func (v cliTurn) reply(request map[string]any) {
	cliReply(request, map[string]any{"turn": map[string]any{"id": v.id}})
}

func (v cliTurn) announce() {
	cliNotify("turn/started", map[string]any{"threadId": v.thread, "turn": map[string]any{"id": v.id}})
}

func (h cliHarness) protocolTurn(turn cliTurn, request map[string]any) {
	params := object(request["params"])
	turnError := func(id string, retry bool) { (cliTurn{turn.thread, id}).remote(retry, "Bearer raw-provider-secret") }
	if h.scenario == "nonretry-before-start" {
		turnError("turn", false)
		return
	}
	before := h.scenario == "retry-before-reply"
	if !before {
		turn.reply(request)
	}
	turn.announce()
	if strings.HasPrefix(h.scenario, "compaction") {
		thread, turnID := "thread", "turn"
		if h.scenario == "compaction-wrong-turn" {
			turnID = "other"
		}
		if h.scenario == "compaction-wrong-thread" {
			thread = "other"
		}
		cliNotify("item/started", map[string]any{"threadId": thread, "turnId": turnID, "item": map[string]any{"id": "compact", "type": "contextCompaction"}})
		switch h.scenario {
		case "compaction-wrong-turn", "compaction-wrong-thread":
			return
		case "compaction-failed":
			turn.terminal("failed", streamDisconnected("Bearer raw-provider-secret"))
			return
		case "compaction-interrupted":
			turn.terminal("interrupted", nil)
			return
		case "compaction-timeout":
			h.expect("method", "turn/interrupt")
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
					turn.announce()
				case "foreign-telemetry":
					cliNotify("thread/tokenUsage/updated", map[string]any{"threadId": "other", "turnId": "other"})
				}
			}
			cliNotify("thread/tokenUsage/updated", map[string]any{"threadId": "thread", "turnId": "turn"})
		}
		h.expect("method", "turn/interrupt")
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
		turn.terminal("completed", nil)
		return
	case "cancel":
		h.withGrandchild(nil)
	case "tool":
		turn.item("commandExecution", "Bearer raw-provider-secret")
		return
	case "unrecognized-item":
		turn.item("privateProtocolMarker", "Bearer raw-provider-secret")
		return
	case "unrecognized-notification":
		cliNotify("item/reasoning/privateProtocolMarker", map[string]any{"threadId": "thread", "turnId": "turn"})
		return
	case "tool-request":
		cliEmit(map[string]any{"id": 99, "method": "item/tool/call", "params": map[string]any{"threadId": "thread", "turnId": "turn", "arguments": "Bearer raw-provider-secret"}})
		return
	case "compaction-invalid-answer":
		turn.item("agentMessage", `{"ok":"wrong"}`)
		turn.terminal("completed", nil)
		return
	case "retry-before-reply", "retry-after-reply", "wrong-turn", "nonretry", "retry-silence":
		turn.item("agentMessage", `{"text":"partial"}`)
		id := "turn"
		if h.scenario == "wrong-turn" {
			id = "other"
		}
		turnError(id, h.scenario != "nonretry")
		if h.scenario == "retry-silence" {
			h.expect("method", "turn/interrupt")
			return
		}
	}
	if before {
		turn.reply(request)
	}
	turn.item("agentMessage", encodeJSON(outputValue(params["outputSchema"])))
	turn.terminal("completed", nil)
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
		row := h.expect("type", command)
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
	prompt := h.expect("type", "prompt")
	cliEmit(map[string]any{"type": "response", "command": "prompt", "id": prompt["id"], "success": true})
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		cliEmit(map[string]any{"type": "message_update"})
		h.deadlineGate("end")
	case "cancel":
		h.withGrandchild(nil)
	case "tool":
		cliEmit(map[string]any{"type": "tool_execution_start"})
		return
	case "compaction_start", "compaction_end":
		cliEmit(map[string]any{"type": h.scenario})
		return
	}
	message := text(prompt["message"])
	cliRequire(!strings.Contains(message, "Return only JSON matching:\n"))
	_, schemaRaw, ok := strings.Cut(h.hasArg("--system-prompt"), "Return only JSON matching:\n")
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
	reqModel := h.hasArg("--model")
	reqEffort := h.hasArg("--effort")
	initModel := reqModel
	if initModel == "" {
		initModel = "model-1"
	}
	switch h.scenario {
	case "require-no-effort":
		cliRequire(reqEffort == "")
	case "custom-effort-resolved":
		cliRequire(reqModel == "gemini-4-neon" && reqEffort == "low")
		initModel = "gemini-4-neon-low"
	case "custom-default-effort-resolved":
		cliRequire(reqModel == "gemini-4-neon" && reqEffort == "")
		initModel = "gemini-4-neon-high"
	case "custom-wrong-effort":
		cliRequire(reqModel == "gemini-4-neon" && reqEffort == "low")
		initModel = "gemini-4-neon-high"
	case "custom-wrong-family":
		cliRequire(reqModel == "gemini-4-neon" && reqEffort == "low")
		initModel = "gemini-4-carbon-low"
	case "custom-invalid-suffix":
		cliRequire(reqModel == "gemini-4-neon" && reqEffort == "")
		initModel = "gemini-4-neon-unknown"
	case "follow-variant-switched":
		cliRequire(reqEffort == "")
		initModel = "gemini-4-neon-low"
	}
	init := map[string]any{"tools": []any{}, "model": initModel, "agent": h.hasArg("--agent"), "cwd": cwd, "json_schema": schema}
	if reason := map[string]string{"auth": "authentication failed", "location": "not currently available in your location"}[h.scenario]; reason != "" {
		cliEmit(map[string]any{"event": "result", "result": map[string]any{"status": "ERROR", "error": reason + ": Bearer secret"}})
		return
	}
	if bad, exists := map[string]struct {
		field string
		value any
	}{
		"tools-init": {"tools", []string{"shell"}}, "model-init": {"model", "wrong"}, "schema-init": {"json_schema", map[string]any{}},
	}[h.scenario]; exists {
		init[bad.field] = bad.value
	}
	cliEmit(map[string]any{"event": "init", "conversation_id": "conversation", "init": init})
	if strings.HasSuffix(h.scenario, "-init") || h.scenario == "custom-wrong-effort" || h.scenario == "custom-wrong-family" || h.scenario == "custom-invalid-suffix" || h.scenario == "follow-variant-switched" {
		return
	}
	h.expect("event", "user")
	emit := func(kind string, fields map[string]any) {
		if fields["conversation_id"] == nil {
			fields["conversation_id"] = "conversation"
		}
		cliEmit(map[string]any{"event": kind, kind: fields})
	}
	if fields := map[string]map[string]any{
		"tool":                        {"step_type": "SUBAGENT"},
		"tool-step-metadata":          {"tool_info": map[string]any{"private": "Bearer raw-provider-secret"}},
		"progress-wrong-conversation": {"conversation_id": "other"},
	}[h.scenario]; fields != nil {
		emit("step_update", fields)
		return
	}
	switch h.scenario {
	case "hard-progress":
		h.deadlineGate("progress")
		emit("step_update", map[string]any{})
		h.deadlineGate("end")
	case "remote-interrupted":
		emit("result", map[string]any{"status": "INTERRUPTED"})
		return
	case "cancel":
		h.withGrandchild(nil)
	case "unrecognized-event":
		cliEmit(map[string]any{"event": "privateProtocolMarker"})
		return
	}
	emit("step_update", map[string]any{})
	emit("result", map[string]any{"status": "SUCCESS", "structured_output": outputValue(schema)})
}

func TestStrictifyAndValidate(t *testing.T) {
	var schema map[string]any
	must(t, decode([]byte(`{
		"type":"object", "required":["choice"],
		"properties": {
			"z":{"type":"string","default":"x"},
			"choice":{"discriminator":{"propertyName":"tag"},"oneOf":[{"$ref":"#/$defs/positive"},{"const":"other"}]},
			"a":{"type":"array","prefixItems":[{"const":"first"}],"items":{"type":"integer"},"minItems":2,"maxItems":3}
		},
		"$defs":{"positive":{"allOf":[{"type":"integer","minimum":1},{"exclusiveMaximum":5},{"not":{"enum":[3,4]}}]}}
	}`), &schema))
	strict, err := StrictifySchema(schema)
	must(t, err)
	check(t, !(strict["additionalProperties"] != false || encodeJSON(strict["required"]) != `["choice","a","z"]`), "%+v", strict)
	properties := object(strict["properties"])
	if object(properties["z"])["default"] != nil || object(properties["choice"])["oneOf"] != nil ||
		object(object(schema["properties"])["z"])["default"] != "x" {
		t.Fatal("strictification mutated the source or retained unsupported keywords")
	}
	for _, test := range []struct {
		raw        string
		strictPass bool
		outputPass bool
	}{
		{`{"a":["first",2],"choice":2,"z":"keep"}`, true, true},
		{`{"a":["first",2],"choice":"other","z":"keep"}`, true, true},
		{`{"a":["first",2],"choice":3,"z":"keep"}`, false, false},
		{`{"a":["first",2],"choice":5,"z":"keep"}`, false, false},
		{`{"a":["first",2],"choice":2,"z":"keep","extra":0}`, false, true},
		{`{"a":["first",2.5],"choice":2,"z":"keep"}`, false, false},
		{`{"a":["first",2],"choice":2}`, false, true},
		{`{"a":["first",2],"z":"keep"}`, false, false},
	} {
		var decoded any
		must(t, decode([]byte(test.raw), &decoded))
		if (ValidateJSON(strict, decoded) == nil) != test.strictPass {
			t.Errorf("strict %s: want pass=%t", test.raw, test.strictPass)
		}
		out, err := ValidateOutput(test.raw, schema, strict, 0)
		if (err == nil) != test.outputPass || err == nil && out != test.raw {
			t.Errorf("output %s: %q %v (want pass=%t)", test.raw, out, err, test.outputPass)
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
	must(t, ValidateJSON(map[string]any{"type": "string", "minLength": 2, "maxLength": 2, "pattern": "^é"}, "éx"))
}

func TestRequestSamplingAndText(t *testing.T) {
	raw := `{"model":"m","messages":[{"role":"system","content":"system"},{"role":"developer","content":"dev"},{"role":"user","content":[{"type":"text","text":"content"}]},{"role":"assistant","content":"reply"}]`
	for _, suffix := range []string{`}`, `,"temperature":0,"top_p":0,"max_output_tokens":0}`} {
		req, err := ParseChatRequest([]byte(raw+suffix), "m", 0)
		must(t, err)
		if req.System != "system\n\ndev" || req.Prompt != `[{"role":"user","content":"content"},{"role":"assistant","content":"reply"}]` {
			t.Fatalf("%+v", req)
		}
		sample := req.Sampling
		if suffix == "}" {
			check(t, !(sample.Temperature != nil || sample.TopP != nil || sample.MaxOutputTokens != nil), "sampling supplied by default")
		} else {
			check(t, !(sample.Temperature == nil || sample.TopP == nil || sample.MaxOutputTokens == nil || *sample.Temperature != 0 || *sample.TopP != 0 || *sample.MaxOutputTokens != 0), "explicit zero omitted: %+v", sample)
			_, err := Execute(context.Background(), ExecOptions{BridgeKind: "codex"}, req)
			requireBridgeError(t, err, "bridge_sampling_unsupported")
		}
		out, err := ValidateOutput(`{"text":"hi"}`, req.OriginalSchema, req.TransportSchema, 0)
		check(t, !(err != nil || out != "hi"), "%q %v", out, err)
	}
	for _, suffix := range []string{`,"stream":true}`, `,"tools":[{}]}`, `,"functions":[{}]}`, `,"max_tokens":3,"max_output_tokens":0}`} {
		if _, err := ParseChatRequest([]byte(raw+suffix), "m", 0); err == nil {
			t.Errorf("accepted %s", suffix)
		}
	}
	var exact any
	must(t, decode([]byte("9007199254740993"), &exact))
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
	must(t, err)
	defer reapTestProcess(t, process)
	line, err := ReadLineWithIdle(ctx, process.Stdout, clock, 64)
	check(t, !(err != nil || string(line) != "partxxx\n" || time.Since(start) < 300*time.Millisecond), "line: %q %v", line, err)
	if _, err = ReadLineWithIdle(ctx, process.Stdout, clock, 64); !errors.Is(err, ErrIdleTimeout) {
		t.Fatalf("silence returned %v", err)
	}
	check(t, clock.Expired(), "deadline not expired")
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
		must(t, os.MkdirAll(dir, 0o700))
	}
	must(t, os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"tokens":{}}`), 0o600))
	fakeNode := filepath.Join(nvmBin, "fake_node_interp")
	must(t, os.WriteFile(fakeNode, []byte("#!/bin/sh\necho fake-node-ok\n"), 0o700))
	scriptTarget := filepath.Join(pkgBin, "cli.js")
	must(t, os.WriteFile(scriptTarget, []byte("#!/usr/bin/env fake_node_interp\n"), 0o700))
	symlinkLauncher := filepath.Join(nvmBin, "codex")
	must(t, os.Symlink(filepath.Join("..", "lib", "node_modules", "pkg", "bin", "cli.js"), symlinkLauncher))

	rt, err := agents.CheckBridgeRuntime(agents.HostCodex, symlinkLauncher, authHome, agents.ModelDefaultsOptions{})
	check(t, err == nil, "CheckBridgeRuntime: %v", err)
	resolvedNvmBin, _ := filepath.EvalSymlinks(nvmBin)
	check(t, rt.LauncherDir == resolvedNvmBin, "LauncherDir = %q, want %q", rt.LauncherDir, resolvedNvmBin)
	childPath := buildChildPath(ExecOptions{Executable: rt.Executable, LauncherDir: rt.LauncherDir})
	check(t, strings.Contains(childPath, resolvedNvmBin), "buildChildPath %q missing symlink launcher dir %q", childPath, resolvedNvmBin)
	cmd := exec.Command(rt.Executable)
	cmd.Env = []string{"PATH=" + childPath}
	out, err := cmd.CombinedOutput()
	check(t, !(err != nil || strings.TrimSpace(string(out)) != "fake-node-ok"), "executing symlinked env-shebang CLI failed: out=%q err=%v", out, err)

	// Case 2: interpreter sits in a separate directory (e.g. Homebrew bin) discovered strictly from host PATH.
	brewBin := filepath.Join(root, "brew", "bin")
	unrelatedBin := filepath.Join(root, "unrelated", "bin")
	for _, dir := range []string{brewBin, unrelatedBin} {
		must(t, os.MkdirAll(dir, 0o700))
	}
	must(t, os.WriteFile(filepath.Join(brewBin, "custom_env_interp"), []byte("#!/bin/sh\necho brew-ok\n"), 0o700))
	standaloneScript := filepath.Join(pkgBin, "standalone.js")
	must(t, os.WriteFile(standaloneScript, []byte("#!/usr/bin/env custom_env_interp\n"), 0o700))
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
	check(t, strings.Contains(pathWithFallback, resolvedBrewBin), "buildChildPath %q missing shebang interpreter dir %q", pathWithFallback, resolvedBrewBin)
	check(t, !(strings.Contains(pathWithFallback, resolvedUnrelated)), "buildChildPath %q leaked unrelated host PATH dir %q", pathWithFallback, resolvedUnrelated)
}
