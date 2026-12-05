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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

type poolHelperEvent struct {
	Event       string `json:"event"`
	PID         int    `json:"pid"`
	Workspace   string `json:"workspace,omitempty"`
	ThreadID    string `json:"thread_id,omitempty"`
	TurnIndex   int    `json:"turn_index,omitempty"`
	Ephemeral   bool   `json:"ephemeral,omitempty"`
	BaseInstr   string `json:"base_instructions,omitempty"`
	DevInstr    string `json:"developer_instructions,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Model       string `json:"model,omitempty"`
	Provider    string `json:"provider,omitempty"`
	ClientName  string `json:"client_name,omitempty"`
	HTTPSProxy  string `json:"https_proxy,omitempty"`
	ServiceTier string `json:"service_tier,omitempty"`
}

func poolCLIOptions(t *testing.T, kind, mode string) (opts ExecOptions, logPath, readyPath, workRoot string) {
	t.Helper()
	root := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(root, "pool-agent")
	authHome := filepath.Join(root, "auth")
	logPath = filepath.Join(root, "events.jsonl")
	readyPath = filepath.Join(root, "ready")
	workRoot = filepath.Join(root, "workspaces")
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	defaults := &agents.ModelDefaults{
		Model:           "model-1",
		Provider:        "openai",
		ReasoningEffort: "high",
		ServiceTier:     "fast",
	}
	if kind == "traex" {
		defaults.Provider = "trae"
		testFile(t, filepath.Join(authHome, "cli", "auth.json"), `{"token":"v1"}`, 0o600)
	} else {
		testFile(t, filepath.Join(authHome, "auth.json"), `{"token":"v1"}`, 0o600)
	}
	script := "#!/bin/sh\nexport GORACE=atexit_sleep_ms=0\nexec " + shellQuote(binary) +
		" -test.run='^TestCodexPoolCLIHelper$' -- " +
		shellQuote(kind) + " " + shellQuote(mode) + " " + shellQuote(logPath) + " " + shellQuote(readyPath) + " \"$@\"\n"
	testFile(t, exe, script, 0o700)
	opts = ExecOptions{
		BridgeKind:        kind,
		Executable:        exe,
		AuthHome:          authHome,
		Defaults:          defaults,
		Model:             "model-1",
		IdleTimeout:       DefaultIdleTimeout,
		RequestID:         "req-1",
		WorkspaceRoot:     workRoot,
		ClientName:        "pool_client",
		PermissionProfile: "pool_profile",
		SchemaEventPrefix: "test_schema",
		SchemaName:        "test_output",
		Environ:           func(string) string { return "" },
	}
	return opts, logPath, readyPath, workRoot
}

func makeTaggedRequest(t *testing.T, model, system, prompt string, structured bool) *ParsedRequest {
	t.Helper()
	msgs := []map[string]any{}
	if system != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": system})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": prompt})
	payload := map[string]any{"model": model, "messages": msgs}
	if structured {
		payload["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"ok": map[string]any{"type": "boolean"}, "tag": map[string]any{"type": "string"}},
					"required":   []string{"ok", "tag"},
				},
			},
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := ParseChatRequest(raw, model, 0)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func readPoolEvents(t *testing.T, logPath string) []poolHelperEvent {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var events []poolHelperEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var ev poolHelperEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("parse event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func countEvents(events []poolHelperEvent, name string) int {
	n := 0
	for _, ev := range events {
		if ev.Event == name {
			n++
		}
	}
	return n
}

func distinctPIDs(events []poolHelperEvent, name string) []int {
	seen := map[int]bool{}
	var out []int
	for _, ev := range events {
		if ev.Event == name && !seen[ev.PID] {
			seen[ev.PID] = true
			out = append(out, ev.PID)
		}
	}
	return out
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func pidGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func pathGone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func TestCodexPoolCLIHelper(t *testing.T) {
	if len(os.Args) < 8 || os.Args[2] != "--" {
		return
	}
	kind, mode, logPath, readyPath := os.Args[3], os.Args[4], os.Args[5], os.Args[6]
	args := os.Args[7:]
	if len(args) > 0 && args[0] == "features" {
		fmt.Println("shell_tool stable true")
		fmt.Println("plugins stable false")
		os.Exit(0)
	}
	if strings.Join(args, " ") != "app-server --strict-config --stdio" {
		os.Exit(91)
	}
	appendEvent := func(ev poolHelperEvent) {
		ev.PID = os.Getpid()
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			os.Exit(94)
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			os.Exit(94)
		}
		_, _ = f.Write(append(raw, '\n'))
		_ = f.Close()
	}

	privateDir := os.Getenv("CODEX_HOME")
	configPath := filepath.Join(privateDir, "config.toml")
	provider := "openai"
	if kind == "traex" {
		privateDir = os.Getenv("TRAE_HOME")
		configPath = filepath.Join(privateDir, "traecli.toml")
		provider = "trae"
	}
	workspaceRoot := filepath.Dir(privateDir)
	rawCfg, err := os.ReadFile(configPath)
	if err != nil {
		os.Exit(95)
	}
	cfgText := string(rawCfg)
	if mode == "unknown-feature" && strings.Contains(cfgText, "plugins = false") {
		fmt.Fprintln(os.Stderr, `unknown field "features.plugins"`)
		os.Exit(2)
	}
	extractTOMLString := func(key string) string {
		prefix := key + " = "
		for _, line := range strings.Split(cfgText, "\n") {
			if strings.HasPrefix(line, prefix) {
				var v string
				if json.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &v) == nil {
					return v
				}
			}
		}
		return ""
	}
	cfgModel := extractTOMLString("model")
	cfgPerm := extractTOMLString("default_permissions")
	cfgTier := extractTOMLString("service_tier")

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	readMsg := func() (map[string]any, bool) {
		if !scanner.Scan() {
			return nil, false
		}
		var row map[string]any
		if decode(scanner.Bytes(), &row) != nil {
			os.Exit(96)
		}
		return row, true
	}

	initReq, ok := readMsg()
	if !ok || initReq["method"] != "initialize" {
		os.Exit(97)
	}
	clientName := text(object(object(initReq["params"])["clientInfo"])["name"])
	appendEvent(poolHelperEvent{
		Event:       "initialize",
		Workspace:   workspaceRoot,
		Model:       cfgModel,
		Provider:    provider,
		ClientName:  clientName,
		HTTPSProxy:  os.Getenv("HTTPS_PROXY"),
		ServiceTier: cfgTier,
	})
	if mode == "hard-stale-recovery" && !pathGone(readyPath+".stale") {
		(cliHarness{ready: readyPath}).deadlineGate("fresh-init")
	}
	cliReply(initReq, map[string]any{})

	inited, ok := readMsg()
	if !ok || inited["method"] != "initialized" {
		os.Exit(98)
	}
	appendEvent(poolHelperEvent{Event: "initialized", Workspace: workspaceRoot})

	turnIndex := 0
	for {
		threadReq, ok := readMsg()
		if !ok {
			os.Exit(0)
		}
		if threadReq["method"] != "thread/start" {
			os.Exit(99)
		}
		turnIndex++
		if (mode == "die-on-second-thread-start" || mode == "hard-stale-recovery") && turnIndex == 2 {
			if mode == "hard-stale-recovery" {
				(cliHarness{ready: readyPath}).deadlineGate("stale")
			}
			appendEvent(poolHelperEvent{Event: "die_before_turn", TurnIndex: turnIndex, Workspace: workspaceRoot})
			os.Exit(0)
		}
		tParams := object(threadReq["params"])
		threadID := fmt.Sprintf("thread-%d-%d", os.Getpid(), turnIndex)
		ephemeral, _ := tParams["ephemeral"].(bool)
		appendEvent(poolHelperEvent{
			Event:     "thread/start",
			Workspace: workspaceRoot,
			ThreadID:  threadID,
			TurnIndex: turnIndex,
			Ephemeral: ephemeral,
			BaseInstr: text(tParams["baseInstructions"]),
			DevInstr:  text(tParams["developerInstructions"]),
		})
		// Emit realistic out-of-band notifications between turns like real codex app-server.
		cliNotify("thread/started", map[string]any{"thread": map[string]any{"id": threadID}})
		cliReply(threadReq, map[string]any{
			"thread":                  map[string]any{"id": threadID},
			"model":                   cfgModel,
			"modelProvider":           provider,
			"runtimeWorkspaceRoots":   []any{},
			"activePermissionProfile": map[string]any{"id": cfgPerm},
		})

		turnReq, ok := readMsg()
		if !ok || turnReq["method"] != "turn/start" {
			os.Exit(100)
		}
		params := object(turnReq["params"])
		inputList := array(params["input"])
		promptText := ""
		if len(inputList) > 0 {
			promptText = text(object(inputList[0])["text"])
		}
		var msgs []Message
		userContent := promptText
		if json.Unmarshal([]byte(promptText), &msgs) == nil && len(msgs) > 0 {
			userContent = msgs[0].Content
		}
		turnID := fmt.Sprintf("turn-%d-%d", os.Getpid(), turnIndex)
		appendEvent(poolHelperEvent{
			Event:     "turn/start",
			Workspace: workspaceRoot,
			ThreadID:  threadID,
			TurnIndex: turnIndex,
			Prompt:    userContent,
		})

		cliReply(turnReq, map[string]any{"turn": map[string]any{"id": turnID}})
		cliNotify("turn/started", map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}})

		switch {
		case userContent == "FAULT_RETRY_RECOVER":
			cliNotify("item/completed", map[string]any{
				"threadId": threadID, "turnId": turnID,
				"item": map[string]any{"type": "agentMessage", "phase": "final_answer", "text": `{"text":"partial"}`},
			})
			cliNotify("error", map[string]any{
				"threadId": threadID, "turnId": turnID, "willRetry": true,
				"error": map[string]any{"codexErrorInfo": map[string]any{"responseStreamDisconnected": map[string]any{}}, "message": "disconnect"},
			})
		case userContent == "FAULT_NONRETRY":
			cliNotify("error", map[string]any{
				"threadId": threadID, "turnId": turnID, "willRetry": false,
				"error": map[string]any{"codexErrorInfo": map[string]any{"responseStreamDisconnected": map[string]any{}}, "message": "disconnect"},
			})
			os.Exit(0)
		case userContent == "FAULT_TOOL":
			cliNotify("item/completed", map[string]any{
				"threadId": threadID, "turnId": turnID,
				"item": map[string]any{"type": "commandExecution"},
			})
			os.Exit(0)
		case userContent == "FAULT_BAD_SCHEMA":
			cliNotify("item/completed", map[string]any{
				"threadId": threadID, "turnId": turnID,
				"item": map[string]any{"type": "agentMessage", "phase": "final_answer", "text": `{"wrong":123}`},
			})
			cliNotify("turn/completed", map[string]any{
				"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed", "error": nil},
			})
			continue
		case userContent == "FAULT_PIPE_MID_TURN":
			os.Exit(0)
		case userContent == "FAULT_TIMEOUT":
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
			intr, ok := readMsg()
			if ok && intr["method"] == "turn/interrupt" {
				appendEvent(poolHelperEvent{Event: "turn/interrupt", ThreadID: threadID, TurnIndex: turnIndex})
			}
			os.Exit(0)
		case userContent == "FAULT_CANCEL":
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
			child := exec.Command("/bin/sleep", "300")
			if err := child.Start(); err != nil {
				os.Exit(101)
			}
			_ = os.WriteFile(readyPath, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			intr, ok := readMsg()
			if ok && intr["method"] == "turn/interrupt" {
				appendEvent(poolHelperEvent{Event: "turn/interrupt", ThreadID: threadID, TurnIndex: turnIndex})
			}
			<-sig
			_ = child.Process.Kill()
			_ = child.Wait()
			os.Exit(0)
		case strings.HasPrefix(userContent, "WAIT_FILE:"):
			target := strings.TrimPrefix(userContent, "WAIT_FILE:")
			_ = os.WriteFile(readyPath, []byte(strconv.Itoa(os.Getpid())), 0o600)
			for i := 0; i < 400; i++ {
				if _, err := os.Stat(target); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		case strings.HasPrefix(userContent, "SLOW:"):
			time.Sleep(120 * time.Millisecond)
		}

		schema := object(params["outputSchema"])
		props := object(schema["properties"])
		var answer string
		if _, ok := props["ok"]; ok {
			answer = encodeJSON(map[string]any{"ok": true, "tag": userContent + ":" + text(tParams["baseInstructions"])})
		} else {
			answer = encodeJSON(map[string]any{"text": fmt.Sprintf("%s|%s|pid=%d|turn=%d", userContent, text(tParams["baseInstructions"]), os.Getpid(), turnIndex)})
		}
		cliNotify("item/completed", map[string]any{
			"threadId": threadID, "turnId": turnID,
			"item": map[string]any{"type": "agentMessage", "phase": "final_answer", "text": answer},
		})
		cliNotify("turn/completed", map[string]any{
			"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed", "error": nil},
		})
		// Emit realistic trailing notification after turn/completed.
		cliNotify("thread/status/changed", map[string]any{"threadId": threadID, "status": "idle"})
	}
}

func TestCodexPoolReuseSingleInitializeAndMultiTurn(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, kind := range []string{"codex", "traex"} {
		t.Run(kind, func(t *testing.T) {
			CloseAllPools()
			opts, logPath, _, workRoot := poolCLIOptions(t, kind, "normal")

			var traces []TraceEvent
			for i := 1; i <= 5; i++ {
				callOpts := opts
				callOpts.RequestID = fmt.Sprintf("req-%d", i)
				callOpts.OnTrace = func(ev TraceEvent) { traces = append(traces, ev) }

				prompt := fmt.Sprintf("prompt-%d", i)
				structured := i%2 == 0
				if i == 3 {
					prompt = "FAULT_RETRY_RECOVER"
					structured = false
				}
				req := makeTaggedRequest(t, "model-1", fmt.Sprintf("sys-%d", i), prompt, structured)
				out, err := executeCodexWithPool(context.Background(), callOpts, req, defaultCodexPool)
				if err != nil {
					t.Fatalf("turn %d failed: %v", i, err)
				}
				if structured {
					want := encodeJSON(map[string]any{"ok": true, "tag": fmt.Sprintf("%s:sys-%d", prompt, i)})
					if out != want {
						t.Fatalf("turn %d out=%q, want %q", i, out, want)
					}
				} else if !strings.HasPrefix(out, fmt.Sprintf("%s|sys-%d|", prompt, i)) || !strings.HasSuffix(out, fmt.Sprintf("|turn=%d", i)) {
					t.Fatalf("turn %d unexpected out=%q", i, out)
				}
			}

			if len(traces) != 1 || traces[0] != (TraceEvent{RequestID: "req-3", BridgeKind: kind, Event: "codex_turn_error", Code: "codex_stream_disconnected", WillRetry: true}) {
				t.Fatalf("unexpected traces: %+v", traces)
			}

			events := readPoolEvents(t, logPath)
			if got := countEvents(events, "initialize"); got != 1 {
				t.Fatalf("initialize count = %d, want 1", got)
			}
			if got := countEvents(events, "initialized"); got != 1 {
				t.Fatalf("initialized count = %d, want 1", got)
			}
			if got := countEvents(events, "thread/start"); got != 5 {
				t.Fatalf("thread/start count = %d, want 5", got)
			}
			if got := countEvents(events, "turn/start"); got != 5 {
				t.Fatalf("turn/start count = %d, want 5", got)
			}
			pids := distinctPIDs(events, "turn/start")
			if len(pids) != 1 {
				t.Fatalf("turn/start PIDs = %v, want single reused PID", pids)
			}
			var wsDir string
			for _, ev := range events {
				if ev.Event == "initialize" {
					wsDir = ev.Workspace
				}
				if ev.Event == "thread/start" && !ev.Ephemeral {
					t.Fatalf("thread/start not ephemeral: %+v", ev)
				}
			}
			if wsDir == "" || !strings.HasPrefix(wsDir, workRoot) {
				t.Fatalf("unexpected workspace %q (root %q)", wsDir, workRoot)
			}

			CloseAllPools()
			if !pidGone(pids[0]) {
				t.Fatalf("worker PID %d still alive after CloseAllPools", pids[0])
			}
			if !pathGone(wsDir) {
				t.Fatalf("workspace %q still exists after CloseAllPools", wsDir)
			}
		})
	}
}

func TestCodexPoolConcurrentIsolationNoCrossTalk(t *testing.T) {
	t.Cleanup(CloseAllPools)
	CloseAllPools()
	opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")

	const n = 4
	runWave := func(prefix string) {
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				callOpts := opts
				callOpts.RequestID = fmt.Sprintf("%s-%d", prefix, idx)
				prompt := fmt.Sprintf("SLOW:%s-item-%d", prefix, idx)
				sys := fmt.Sprintf("sys-%s-%d", prefix, idx)
				out, err := Execute(context.Background(), callOpts, makeTaggedRequest(t, "model-1", sys, prompt, false))
				if err != nil {
					errs <- fmt.Errorf("%s-%d: %w", prefix, idx, err)
					return
				}
				wantPrefix := fmt.Sprintf("%s|%s|", prompt, sys)
				if !strings.HasPrefix(out, wantPrefix) {
					errs <- fmt.Errorf("%s-%d: cross-talk out=%q want prefix %q", prefix, idx, out, wantPrefix)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}

	runWave("wave1")
	eventsWave1 := readPoolEvents(t, logPath)
	wave1PIDs := distinctPIDs(eventsWave1, "initialize")
	if len(wave1PIDs) != n {
		t.Fatalf("wave1 spawned %d workers, want %d", len(wave1PIDs), n)
	}
	if defaultCodexPool.idleCount() != n {
		t.Fatalf("idleCount after wave1 = %d, want %d", defaultCodexPool.idleCount(), n)
	}

	runWave("wave2")
	eventsWave2 := readPoolEvents(t, logPath)
	if got := countEvents(eventsWave2, "initialize"); got != n {
		t.Fatalf("initialize count after wave2 = %d, want %d (full reuse)", got, n)
	}
	if got := countEvents(eventsWave2, "turn/start"); got != 2*n {
		t.Fatalf("turn/start count = %d, want %d", got, 2*n)
	}

	CloseAllPools()
	for _, pid := range wave1PIDs {
		if !pidGone(pid) {
			t.Fatalf("worker PID %d still alive after CloseAllPools", pid)
		}
	}
}

func TestCodexPoolFaultZeroPollution(t *testing.T) {
	t.Cleanup(CloseAllPools)
	cases := []struct {
		name      string
		prompt    string
		wantCode  string
		wantIntr  bool
		shortIdle bool
		doCancel  bool
	}{
		{"remote_error", "FAULT_NONRETRY", "codex_stream_disconnected", false, false, false},
		{"unexpected_tool", "FAULT_TOOL", "codex_unexpected_tool_execution", false, false, false},
		{"schema_failed", "FAULT_BAD_SCHEMA", "codex_schema_failed", false, false, false},
		{"pipe_broken_mid_turn", "FAULT_PIPE_MID_TURN", "codex_transport_closed", false, false, false},
		{"idle_timeout", "FAULT_TIMEOUT", "codex_timeout", true, true, false},
		{"context_cancelled", "FAULT_CANCEL", "codex_cancelled", true, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			CloseAllPools()
			opts, logPath, readyPath, _ := poolCLIOptions(t, "codex", "normal")

			// Turn 1: warm the worker and verify it enters the pool.
			out1, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s1", "warm", false))
			if err != nil || !strings.HasPrefix(out1, "warm|s1|") {
				t.Fatalf("warm turn failed: %q %v", out1, err)
			}
			events1 := readPoolEvents(t, logPath)
			pid1 := distinctPIDs(events1, "initialize")[0]
			ws1 := events1[0].Workspace

			// Turn 2: trigger the fault on the pooled worker.
			faultOpts := opts
			if tc.shortIdle {
				faultOpts.IdleTimeout = 250 * time.Millisecond
			}
			ctx := context.Background()
			var cancel context.CancelFunc
			var grandchildPID int
			if tc.doCancel {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				done := make(chan error, 1)
				req := makeTaggedRequest(t, "model-1", "s2", tc.prompt, false)
				go func() {
					_, e := Execute(ctx, faultOpts, req)
					done <- e
				}()
				grandchildPID = waitForChild(t, readyPath, done)
				cancel()
				select {
				case err = <-done:
				case <-time.After(8 * time.Second):
					t.Fatal("cancelled turn did not return")
				}
			} else {
				_, err = Execute(ctx, faultOpts, makeTaggedRequest(t, "model-1", "s2", tc.prompt, false))
			}
			requireBridgeError(t, err, tc.wantCode)

			// Broken worker MUST be immediately dead, its workspace deleted, and NOT returned to pool.
			if !pidGone(pid1) {
				t.Fatalf("faulted worker PID %d still alive", pid1)
			}
			if grandchildPID > 0 && !pidGone(grandchildPID) {
				t.Fatalf("grandchild PID %d still alive after cancel", grandchildPID)
			}
			if !pathGone(ws1) {
				t.Fatalf("faulted worker workspace %q still exists", ws1)
			}
			if defaultCodexPool.idleCount() != 0 {
				t.Fatalf("idleCount = %d after fault, want 0", defaultCodexPool.idleCount())
			}
			events2 := readPoolEvents(t, logPath)
			if tc.wantIntr && countEvents(events2, "turn/interrupt") != 1 {
				t.Fatalf("expected turn/interrupt event, got events=%+v", events2)
			}

			// Turn 3: must spawn a brand-new clean worker and succeed.
			out3, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s3", "after-fault", false))
			if err != nil || !strings.HasPrefix(out3, "after-fault|s3|") {
				t.Fatalf("turn 3 failed: %q %v", out3, err)
			}
			events3 := readPoolEvents(t, logPath)
			pids := distinctPIDs(events3, "initialize")
			if len(pids) != 2 || pids[0] == pids[1] {
				t.Fatalf("expected 2 distinct worker PIDs across fault, got %v", pids)
			}
			CloseAllPools()
		})
	}
}

func TestCodexPoolStaleIdleCrashTransparentRecovery(t *testing.T) {
	t.Cleanup(CloseAllPools)

	t.Run("killed_while_idle", func(t *testing.T) {
		CloseAllPools()
		opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")
		if _, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s1", "turn1", false)); err != nil {
			t.Fatal(err)
		}
		events1 := readPoolEvents(t, logPath)
		pid1 := events1[0].PID
		ws1 := events1[0].Workspace

		// Kill the idle worker externally; exit-watcher should evict and clean up its workspace automatically.
		_ = syscall.Kill(-pid1, syscall.SIGKILL)
		waitCondition(t, 3*time.Second, "dead idle worker cleanup", func() bool {
			return defaultCodexPool.idleCount() == 0 && pidGone(pid1) && pathGone(ws1)
		})

		out2, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s2", "turn2", false))
		if err != nil || !strings.HasPrefix(out2, "turn2|s2|") {
			t.Fatalf("turn2 failed: %q %v", out2, err)
		}
		pids := distinctPIDs(readPoolEvents(t, logPath), "initialize")
		if len(pids) != 2 || pids[0] == pids[1] {
			t.Fatalf("expected fresh worker after idle crash, got %v", pids)
		}
		CloseAllPools()
	})

	t.Run("dies_on_second_thread_start", func(t *testing.T) {
		CloseAllPools()
		opts, logPath, _, _ := poolCLIOptions(t, "codex", "die-on-second-thread-start")
		if _, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s1", "turn1", false)); err != nil {
			t.Fatal(err)
		}
		events1 := readPoolEvents(t, logPath)
		pid1 := events1[0].PID
		ws1 := events1[0].Workspace

		// On turn 2, the reused worker exits right on thread/start before turn/start;
		// pool must destroy it and transparently retry once with a fresh worker.
		out2, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s2", "turn2", false))
		if err != nil || !strings.HasPrefix(out2, "turn2|s2|") {
			t.Fatalf("turn2 failed: %q %v", out2, err)
		}
		if !pidGone(pid1) || !pathGone(ws1) {
			t.Fatalf("stale worker pid1=%d ws1=%q not cleaned up", pid1, ws1)
		}
		events2 := readPoolEvents(t, logPath)
		if got := countEvents(events2, "die_before_turn"); got != 1 {
			t.Fatalf("die_before_turn count = %d, want 1", got)
		}
		pids := distinctPIDs(events2, "initialize")
		if len(pids) != 2 || pids[0] == pids[1] {
			t.Fatalf("expected 2 worker PIDs, got %v", pids)
		}
		CloseAllPools()
	})
}

func TestCodexPoolFingerprintInvalidationAndEviction(t *testing.T) {
	t.Cleanup(CloseAllPools)
	mutations := []struct {
		name   string
		kind   string
		mutate func(t *testing.T, opts *ExecOptions)
	}{
		{
			name: "codex_auth_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				testFile(t, filepath.Join(opts.AuthHome, "auth.json"), `{"token":"v2-rotated"}`, 0o600)
			},
		},
		{
			name: "traex_auth_changed",
			kind: "traex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				testFile(t, filepath.Join(opts.AuthHome, "cli", "auth.json"), `{"token":"v2-rotated"}`, 0o600)
			},
		},
		{
			name: "model_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				d := *opts.Defaults
				d.Model = "model-2"
				opts.Defaults = &d
				opts.Model = "model-2"
			},
		},
		{
			name: "reasoning_effort_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				d := *opts.Defaults
				d.ReasoningEffort = "medium"
				opts.Defaults = &d
			},
		},
		{
			name: "service_tier_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				d := *opts.Defaults
				d.ServiceTier = "flex"
				opts.Defaults = &d
			},
		},
		{
			name: "permission_profile_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				opts.PermissionProfile = "other_profile"
			},
		},
		{
			name: "client_name_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				opts.ClientName = "other_client"
			},
		},
		{
			name: "executable_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				raw, err := os.ReadFile(opts.Executable)
				if err != nil {
					t.Fatal(err)
				}
				// Append harmless shell comment to alter size and mtime.
				if err := os.WriteFile(opts.Executable, append(raw, []byte("# bumped\n")...), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "proxy_env_changed",
			kind: "codex",
			mutate: func(t *testing.T, opts *ExecOptions) {
				opts.Environ = func(key string) string {
					if key == "HTTPS_PROXY" {
						return "http://127.0.0.1:8888"
					}
					return ""
				}
			},
		},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			CloseAllPools()
			opts, logPath, _, _ := poolCLIOptions(t, tc.kind, "normal")

			if _, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, opts.Model, "s1", "before", false), defaultCodexPool); err != nil {
				t.Fatalf("before mutation failed: %v", err)
			}
			events1 := readPoolEvents(t, logPath)
			pid1 := events1[0].PID
			ws1 := events1[0].Workspace

			tc.mutate(t, &opts)

			if _, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, opts.Model, "s2", "after", false), defaultCodexPool); err != nil {
				t.Fatalf("after mutation failed: %v", err)
			}
			events2 := readPoolEvents(t, logPath)
			pids := distinctPIDs(events2, "initialize")
			if len(pids) != 2 || pids[0] == pids[1] {
				t.Fatalf("expected old worker invalidated and new worker spawned, pids=%v", pids)
			}
			// Stale worker from superseded config must be evicted and cleaned up immediately.
			waitCondition(t, 3*time.Second, "stale worker eviction", func() bool {
				return pidGone(pid1) && pathGone(ws1) && defaultCodexPool.idleCount() == 1
			})
			CloseAllPools()
		})
	}
}

func TestCodexPoolMaxUsesAndMaxIdleLimits(t *testing.T) {
	t.Run("max_uses_per_worker", func(t *testing.T) {
		pool := newCodexWorkerPool(codexPoolConfig{
			maxUsesPerWorker: 3,
			idleTimeout:      30 * time.Second,
			maxIdlePerKey:    4,
			sweepInterval:    5 * time.Second,
		})
		defer pool.closeAll()

		opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")
		for i := 1; i <= 4; i++ {
			out, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", fmt.Sprintf("u%d", i), false), pool)
			if err != nil || !strings.HasPrefix(out, fmt.Sprintf("u%d|s|", i)) {
				t.Fatalf("turn %d failed: %q %v", i, out, err)
			}
		}
		events := readPoolEvents(t, logPath)
		pids := distinctPIDs(events, "initialize")
		if len(pids) != 2 || pids[0] == pids[1] {
			t.Fatalf("expected worker rotation after 3 uses, got init PIDs %v", pids)
		}
		var turnPIDs []int
		for _, ev := range events {
			if ev.Event == "turn/start" {
				turnPIDs = append(turnPIDs, ev.PID)
			}
		}
		if len(turnPIDs) != 4 || turnPIDs[0] != pids[0] || turnPIDs[1] != pids[0] || turnPIDs[2] != pids[0] || turnPIDs[3] != pids[1] {
			t.Fatalf("unexpected turn PIDs %v (init PIDs %v)", turnPIDs, pids)
		}
		ws1 := events[0].Workspace
		waitCondition(t, 3*time.Second, "retired worker cleanup", func() bool {
			return pidGone(pids[0]) && pathGone(ws1)
		})
	})

	t.Run("max_idle_per_key", func(t *testing.T) {
		pool := newCodexWorkerPool(codexPoolConfig{
			maxUsesPerWorker: 10,
			idleTimeout:      30 * time.Second,
			maxIdlePerKey:    2,
			sweepInterval:    5 * time.Second,
		})
		defer pool.closeAll()

		opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")
		const burst = 4
		var wg sync.WaitGroup
		errs := make(chan error, burst)
		for i := 0; i < burst; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", fmt.Sprintf("SLOW:b%d", idx), false), pool)
				if err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := pool.idleCount(); got != 2 {
			t.Fatalf("idleCount = %d, want capped at 2", got)
		}
		events := readPoolEvents(t, logPath)
		pids := distinctPIDs(events, "initialize")
		if len(pids) != burst {
			t.Fatalf("burst spawned %d workers, want %d", len(pids), burst)
		}
		waitCondition(t, 3*time.Second, "excess idle workers reaped", func() bool {
			dead := 0
			for _, pid := range pids {
				if pidGone(pid) {
					dead++
				}
			}
			return dead == burst-2
		})
	})
}

func TestCodexPoolIdleTimeoutReaper(t *testing.T) {
	pool := newCodexWorkerPool(codexPoolConfig{
		maxUsesPerWorker: 10,
		idleTimeout:      120 * time.Millisecond,
		maxIdlePerKey:    4,
		sweepInterval:    30 * time.Millisecond,
	})
	defer pool.closeAll()

	opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")
	if _, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", "first", false), pool); err != nil {
		t.Fatal(err)
	}
	events1 := readPoolEvents(t, logPath)
	pid1 := events1[0].PID
	ws1 := events1[0].Workspace
	if pool.idleCount() != 1 {
		t.Fatalf("idleCount = %d, want 1", pool.idleCount())
	}

	waitCondition(t, 3*time.Second, "idle timeout eviction", func() bool {
		return pool.idleCount() == 0 && pidGone(pid1) && pathGone(ws1)
	})

	if _, err := executeCodexWithPool(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", "second", false), pool); err != nil {
		t.Fatal(err)
	}
	pids := distinctPIDs(readPoolEvents(t, logPath), "initialize")
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected fresh worker after idle timeout, got %v", pids)
	}
}

func TestCodexPoolCloseIdleVsCloseAll(t *testing.T) {
	t.Cleanup(CloseAllPools)

	t.Run("close_all_invalidates_inflight_and_reaps_idle", func(t *testing.T) {
		CloseAllPools()
		opts, logPath, readyPath, _ := poolCLIOptions(t, "codex", "normal")
		gateFile := filepath.Join(t.TempDir(), "release-turn")

		// Warm 2 workers concurrently so 2 are idle.
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, _ = Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", fmt.Sprintf("SLOW:w%d", idx), false))
			}(i)
		}
		wg.Wait()
		if defaultCodexPool.idleCount() != 2 {
			t.Fatalf("expected 2 idle workers, got %d", defaultCodexPool.idleCount())
		}

		// Borrow 1 worker into an in-flight turn blocked on gateFile; 1 worker stays idle.
		done := make(chan error, 1)
		go func() {
			_, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", "WAIT_FILE:"+gateFile, false))
			done <- err
		}()
		inflightPID := waitForChild(t, readyPath, done)

		// Find the other (idle) PID + workspace.
		events := readPoolEvents(t, logPath)
		var idlePID int
		var idleWS, inflightWS string
		for _, ev := range events {
			if ev.Event == "initialize" {
				if ev.PID == inflightPID {
					inflightWS = ev.Workspace
				} else {
					idlePID = ev.PID
					idleWS = ev.Workspace
				}
			}
		}

		closeDone := make(chan struct{})
		go func() {
			CloseAllPools()
			close(closeDone)
		}()
		waitCondition(t, 3*time.Second, "CloseAllPools idle worker reap", func() bool {
			return pidGone(idlePID) && pathGone(idleWS)
		})
		// CloseAllPools MUST still be waiting for the active in-flight worker to finish tearing down.
		select {
		case <-closeDone:
			t.Fatal("CloseAllPools returned before in-flight worker finished teardown")
		default:
		}

		// Unblock in-flight turn; it must complete cleanly and self-destruct before CloseAllPools returns.
		testFile(t, gateFile, "go", 0o600)
		if err := <-done; err != nil {
			t.Fatalf("in-flight turn failed: %v", err)
		}
		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatal("CloseAllPools did not return after in-flight worker finished")
		}
		if defaultCodexPool.idleCount() != 0 || !pidGone(inflightPID) || !pathGone(inflightWS) {
			t.Fatalf("CloseAllPools returned before in-flight worker cleaned up: idle=%d pidGone=%v pathGone=%v",
				defaultCodexPool.idleCount(), pidGone(inflightPID), pathGone(inflightWS))
		}
	})

	t.Run("close_idle_preserves_inflight_repooling", func(t *testing.T) {
		CloseAllPools()
		opts, logPath, readyPath, _ := poolCLIOptions(t, "codex", "normal")
		gateFile := filepath.Join(t.TempDir(), "release-turn")

		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, _ = Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", fmt.Sprintf("SLOW:w%d", idx), false))
			}(i)
		}
		wg.Wait()

		done := make(chan error, 1)
		go func() {
			_, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", "WAIT_FILE:"+gateFile, false))
			done <- err
		}()
		inflightPID := waitForChild(t, readyPath, done)

		var idlePID int
		for _, ev := range readPoolEvents(t, logPath) {
			if ev.Event == "initialize" && ev.PID != inflightPID {
				idlePID = ev.PID
			}
		}

		CloseIdlePools()
		if !pidGone(idlePID) {
			t.Fatalf("CloseIdlePools did not reap idle worker %d", idlePID)
		}

		testFile(t, gateFile, "go", 0o600)
		if err := <-done; err != nil {
			t.Fatalf("in-flight turn failed: %v", err)
		}
		if defaultCodexPool.idleCount() != 1 {
			t.Fatalf("expected in-flight worker to return to pool after CloseIdlePools, idleCount=%d", defaultCodexPool.idleCount())
		}

		// Subsequent turn should reuse inflightPID!
		out, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s", "reuse-after-close-idle", false))
		if err != nil || !strings.Contains(out, fmt.Sprintf("pid=%d", inflightPID)) {
			t.Fatalf("expected reuse of pid=%d, got out=%q err=%v", inflightPID, out, err)
		}
		CloseAllPools()
	})
}

func TestCodexPoolUnknownFeatureFallbackAndReuse(t *testing.T) {
	t.Cleanup(CloseAllPools)
	CloseAllPools()
	opts, logPath, _, _ := poolCLIOptions(t, "codex", "unknown-feature")

	out1, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s1", "first", false))
	if err != nil || !strings.HasPrefix(out1, "first|s1|") {
		t.Fatalf("first turn failed: %q %v", out1, err)
	}
	out2, err := Execute(context.Background(), opts, makeTaggedRequest(t, "model-1", "s2", "second", false))
	if err != nil || !strings.HasPrefix(out2, "second|s2|") {
		t.Fatalf("second turn failed: %q %v", out2, err)
	}
	events := readPoolEvents(t, logPath)
	if got := countEvents(events, "initialize"); got != 1 {
		t.Fatalf("initialize count = %d, want 1 (unknown-feature attempt exited before initialize, turn 2 reused worker)", got)
	}
	if got := countEvents(events, "turn/start"); got != 2 {
		t.Fatalf("turn/start count = %d, want 2", got)
	}
	pids := distinctPIDs(events, "turn/start")
	if len(pids) != 1 {
		t.Fatalf("expected single reused worker PID after feature exclusion, got %v", pids)
	}
}

func TestCodexPoolCloseAllWaitsForActiveErrorDestroyAndConcurrentReapStress(t *testing.T) {
	t.Cleanup(CloseAllPools)
	CloseAllPools()

	// 1. Active worker failing via codex.go error-destroy path (context cancel during turn):
	// CloseAllPools MUST wait until the errored worker's subprocess & workspace are 100% gone.
	opts, logPath, readyPath, _ := poolCLIOptions(t, "codex", "normal")
	gateFile := filepath.Join(t.TempDir(), "never-released")
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	done := make(chan error, 1)
	go func() {
		_, err := Execute(turnCtx, opts, makeTaggedRequest(t, "model-1", "s", "WAIT_FILE:"+gateFile, false))
		done <- err
	}()
	activePID := waitForChild(t, readyPath, done)
	var activeWS string
	for _, ev := range readPoolEvents(t, logPath) {
		if ev.Event == "initialize" && ev.PID == activePID {
			activeWS = ev.Workspace
		}
	}

	closeDone := make(chan struct{})
	go func() {
		CloseAllPools()
		close(closeDone)
	}()
	time.Sleep(40 * time.Millisecond)
	select {
	case <-closeDone:
		t.Fatal("CloseAllPools returned while active worker was still running")
	default:
	}

	// Cancel in-flight turn -> enters codex.go destroyActive error path -> CloseAllPools waits for full reap.
	cancelTurn()
	if err := <-done; err == nil {
		t.Fatal("expected cancelled turn error")
	}
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseAllPools hung waiting for cancelled active worker")
	}
	if !pidGone(activePID) || !pathGone(activeWS) {
		t.Fatalf("errored active worker leaked after CloseAllPools returned: pidGone=%v pathGone=%v",
			pidGone(activePID), pathGone(activeWS))
	}

	// 2. Concurrent release / max-uses eviction / CloseIdlePools / CloseAllPools stress under -race
	// (no WaitGroup Add/Wait panic, zero leaks).
	stressPool := newCodexWorkerPool(codexPoolConfig{
		maxUsesPerWorker: 1, // force every release into async reaping path
		idleTimeout:      time.Minute,
		maxIdlePerKey:    4,
		sweepInterval:    50 * time.Millisecond,
	})
	optsStress, _, _, _ := poolCLIOptions(t, "codex", "normal")
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 2; j++ {
				_, _ = executeCodexWithPool(context.Background(), optsStress, makeTaggedRequest(t, "model-1", "s", fmt.Sprintf("stress-%d-%d", idx, j), false), stressPool)
			}
		}(i)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 5 {
			stressPool.closeIdle()
			time.Sleep(10 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(25 * time.Millisecond)
		stressPool.closeAll()
	}()
	wg.Wait()
	stressPool.closeAll()
	if stressPool.idleCount() != 0 {
		t.Fatalf("stressPool leaked idle workers: %d", stressPool.idleCount())
	}
}
