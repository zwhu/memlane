package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type poolHelperEvent struct {
	Event     string
	PID       int
	Workspace string
	Ephemeral bool
}

func poolCLIOptions(t *testing.T, kind, mode string) (opts ExecOptions, logPath, readyPath, workRoot string) {
	t.Helper()
	root := t.TempDir()
	opts = testOptions(t, root, kind, `{"token":"v1"}`)
	logPath, readyPath, workRoot = filepath.Join(root, "events.jsonl"), filepath.Join(root, "ready"), filepath.Join(root, "workspaces")
	must(t, os.MkdirAll(workRoot, 0o700))
	opts.WorkspaceRoot, opts.RequestID, opts.ClientName, opts.PermissionProfile = workRoot, "req-1", "pool_client", "pool_profile"
	opts.Environ = func(string) string { return "" }
	helperCLI(t, opts.Executable, "TestBridgeCLIHelper", kind, mode, readyPath, logPath)
	return opts, logPath, readyPath, workRoot
}

func readPoolEvents(t *testing.T, logPath string) []poolHelperEvent {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	must(t, err)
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

func (h cliHarness) record(ev poolHelperEvent) {
	if h.log == "" {
		return
	}
	ev.PID = os.Getpid()
	file, err := os.OpenFile(h.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	cliRequire(err == nil)
	defer file.Close()
	// Append each event in one write so concurrent workers can share the log.
	_, err = file.WriteString(encodeJSON(ev) + "\n")
	cliRequire(err == nil)
}

func (h cliHarness) poolTurn(turn cliTurn, turnIndex int, tParams, params map[string]any) {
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
	switch {
	case userContent == "FAULT_RETRY_RECOVER":
		turn.item("agentMessage", `{"text":"partial"}`)
		turn.remote(true, "disconnect")
	case userContent == "FAULT_NONRETRY":
		turn.remote(false, "disconnect")
		os.Exit(0)
	case userContent == "FAULT_TOOL":
		turn.event("item/completed", map[string]any{"item": map[string]any{"type": "commandExecution"}})
		os.Exit(0)
	case userContent == "FAULT_BAD_SCHEMA":
		turn.item("agentMessage", `{"wrong":123}`)
		turn.terminal("completed", nil)
		return
	case userContent == "FAULT_PIPE_MID_TURN":
		os.Exit(0)
	case userContent == "FAULT_TIMEOUT":
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		h.waitForInterrupt(func() { h.record(poolHelperEvent{Event: "turn/interrupt"}) })
		os.Exit(0)
	case userContent == "FAULT_CANCEL":
		h.withGrandchild(func() {
			h.waitForInterrupt(func() { h.record(poolHelperEvent{Event: "turn/interrupt"}) })
		})
	case strings.HasPrefix(userContent, "WAIT_FILE:"):
		target := strings.TrimPrefix(userContent, "WAIT_FILE:")
		_ = os.WriteFile(h.ready, []byte(strconv.Itoa(os.Getpid())), 0o600)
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
	turn.item("agentMessage", answer)
	turn.terminal("completed", nil)
	// Emit realistic trailing notification after turn/completed.
	cliNotify("thread/status/changed", map[string]any{"threadId": turn.thread, "status": "idle"})
}

type poolFixture struct {
	t                *testing.T
	opts             ExecOptions
	pool             *codexWorkerPool
	log, ready, root string
}

func newPoolFixture(t *testing.T, kind, scenario string, pool *codexWorkerPool) poolFixture {
	t.Helper()
	pool.closeAll()
	opts, log, ready, root := poolCLIOptions(t, kind, scenario)
	t.Cleanup(pool.closeAll)
	return poolFixture{t, opts, pool, log, ready, root}
}

func (f poolFixture) execute(ctx context.Context, system, prompt string, structured bool) (string, error) {
	return executeCodexWithPool(ctx, f.opts, testRequest(f.t, f.opts.Model, system, prompt, structured, true), f.pool)
}

func (f poolFixture) turn(system, prompt string) string {
	f.t.Helper()
	out, err := f.execute(f.t.Context(), system, prompt, false)
	check(f.t, err == nil && strings.HasPrefix(out, prompt+"|"+system+"|"), "%s: %q %v", prompt, out, err)
	return out
}

func (f poolFixture) background(ctx context.Context, prompt string) <-chan error {
	return asyncError(func() error {
		_, err := f.execute(ctx, "s", prompt, false)
		return err
	})
}

func (f poolFixture) burst(n int, prefix string, turns int, checkOutput bool) {
	f.t.Helper()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			for j := range turns {
				prompt := fmt.Sprintf("%s%d-%d", prefix, i, j)
				system := fmt.Sprintf("system-%d", i)
				out, err := f.execute(f.t.Context(), system, prompt, false)
				if checkOutput && (err != nil || !strings.HasPrefix(out, prompt+"|"+system+"|")) {
					f.t.Errorf("%s: %q %v", prompt, out, err)
				}
			}
		})
	}
	wg.Wait()
}

func (f poolFixture) events() []poolHelperEvent { return readPoolEvents(f.t, f.log) }

func (f poolFixture) counts(want map[string]int) {
	f.t.Helper()
	events := f.events()
	for event, count := range want {
		check(f.t, countEvents(events, event) == count, "%s count, want %d: %+v", event, count, events)
	}
}

func (f poolFixture) pids(event string, want int) []int {
	f.t.Helper()
	pids := distinctPIDs(f.events(), event)
	check(f.t, len(pids) == want, "%s PIDs = %v, want %d", event, pids, want)
	return pids
}

func (f poolFixture) initialized(pid int) poolHelperEvent {
	f.t.Helper()
	for _, ev := range f.events() {
		if ev.Event == "initialize" && ev.PID == pid {
			return ev
		}
	}
	f.t.Fatalf("missing initialize event for PID %d", pid)
	return poolHelperEvent{}
}

func (ev poolHelperEvent) gone() bool { return pidGone(ev.PID) && pathGone(ev.Workspace) }

func (f poolFixture) idle(want int) {
	f.t.Helper()
	check(f.t, f.pool.idleCount() == want, "idle workers = %d, want %d", f.pool.idleCount(), want)
}

func TestCodexPoolReuse(t *testing.T) {
	for _, tc := range []struct{ kind, mode string }{
		{"codex", "normal"}, {"traex", "normal"}, {"codex", "unknown-feature"},
	} {
		t.Run(tc.kind+"/"+tc.mode, func(t *testing.T) {
			f := newPoolFixture(t, tc.kind, tc.mode, defaultCodexPool)
			var traces []TraceEvent
			f.opts.OnTrace = func(ev TraceEvent) { traces = append(traces, ev) }
			for i := 1; i <= 5; i++ {
				system, prompt := fmt.Sprintf("sys-%d", i), fmt.Sprintf("prompt-%d", i)
				f.opts.RequestID = fmt.Sprintf("req-%d", i)
				if i == 3 {
					prompt = "FAULT_RETRY_RECOVER"
				}
				if i%2 == 0 {
					out, err := f.execute(t.Context(), system, prompt, true)
					want := encodeJSON(map[string]any{"ok": true, "tag": prompt + ":" + system})
					check(t, err == nil && out == want, "turn %d = %q %v, want %q", i, out, err, want)
				} else {
					out := f.turn(system, prompt)
					check(t, strings.HasSuffix(out, fmt.Sprintf("|turn=%d", i)), "turn %d = %q", i, out)
				}
			}
			want := TraceEvent{RequestID: "req-3", BridgeKind: tc.kind, Event: "codex_turn_error", Code: "codex_stream_disconnected", WillRetry: true}
			check(t, len(traces) == 1 && traces[0] == want, "traces: %+v", traces)
			f.counts(map[string]int{"initialize": 1, "initialized": 1, "thread/start": 5, "turn/start": 5})
			ev := f.initialized(f.pids("turn/start", 1)[0])
			check(t, ev.Workspace != "" && strings.HasPrefix(ev.Workspace, f.root), "workspace = %q, root = %q", ev.Workspace, f.root)
			for _, event := range f.events() {
				check(t, event.Event != "thread/start" || event.Ephemeral, "non-ephemeral thread: %+v", event)
			}
			CloseAllPools()
			check(t, ev.gone(), "worker survived close: %+v", ev)
		})
	}
}

func TestCodexPoolConcurrentIsolation(t *testing.T) {
	f := newPoolFixture(t, "codex", "normal", defaultCodexPool)
	f.burst(4, "SLOW:wave1-", 1, true)
	pids := f.pids("initialize", 4)
	f.idle(4)
	f.burst(4, "SLOW:wave2-", 1, true)
	f.counts(map[string]int{"initialize": 4, "turn/start": 8})
	CloseAllPools()
	for _, pid := range pids {
		check(t, pidGone(pid), "worker %d survived close", pid)
	}
}

func TestCodexPoolFaultZeroPollution(t *testing.T) {
	for _, tc := range []struct{ prompt, code string }{
		{"FAULT_NONRETRY", "codex_stream_disconnected"}, {"FAULT_TOOL", "codex_unexpected_tool_execution"},
		{"FAULT_BAD_SCHEMA", "codex_schema_failed"}, {"FAULT_PIPE_MID_TURN", "codex_transport_closed"},
		{"FAULT_TIMEOUT", "codex_timeout"}, {"FAULT_CANCEL", "codex_cancelled"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			f := newPoolFixture(t, "codex", "normal", defaultCodexPool)
			f.turn("s1", "warm")
			old := f.initialized(f.pids("initialize", 1)[0])
			faulted := f
			if tc.prompt == "FAULT_TIMEOUT" {
				faulted.opts.IdleTimeout = 250 * time.Millisecond
			}
			var err error
			if tc.prompt == "FAULT_CANCEL" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := faulted.background(ctx, tc.prompt)
				child := waitForChild(t, f.ready, done)
				cancel()
				err = awaitError(t, done, 8*time.Second)
				check(t, pidGone(child), "grandchild %d survived cancellation", child)
			} else {
				_, err = faulted.execute(t.Context(), "s2", tc.prompt, false)
			}
			requireBridgeError(t, err, tc.code)
			check(t, old.gone(), "faulted worker survived: %+v", old)
			f.idle(0)
			if tc.prompt == "FAULT_TIMEOUT" || tc.prompt == "FAULT_CANCEL" {
				f.counts(map[string]int{"turn/interrupt": 1})
			}
			f.turn("s3", "after-fault")
			f.pids("initialize", 2)
		})
	}
}

func TestCodexPoolEvictionAndRecovery(t *testing.T) {
	for _, cause := range []string{"idle-crash", "die-on-second-thread-start", "idle-timeout", "max-uses"} {
		t.Run(cause, func(t *testing.T) {
			cfg := defaultCodexPoolConfig()
			if cause == "idle-timeout" {
				cfg.idleTimeout, cfg.sweepInterval = 120*time.Millisecond, 30*time.Millisecond
			}
			if cause == "max-uses" {
				cfg.maxUsesPerWorker = 3
			}
			f := newPoolFixture(t, "codex", cause, newCodexWorkerPool(cfg))
			f.turn("s", "first")
			old := f.initialized(f.pids("initialize", 1)[0])
			f.idle(1)
			switch cause {
			case "idle-crash":
				must(t, syscall.Kill(-old.PID, syscall.SIGKILL))
			case "max-uses":
				f.turn("s", "second")
				f.turn("s", "third")
			}
			if cause != "die-on-second-thread-start" {
				waitCondition(t, 3*time.Second, cause, func() bool { return old.gone() && f.pool.idleCount() == 0 })
			}
			f.turn("s", "fresh")
			check(t, old.gone(), "evicted worker survived: %+v", old)
			pids := f.pids("initialize", 2)
			switch cause {
			case "die-on-second-thread-start":
				f.counts(map[string]int{"die_before_turn": 1})
			case "max-uses":
				var turns []int
				for _, event := range f.events() {
					if event.Event == "turn/start" {
						turns = append(turns, event.PID)
					}
				}
				check(t, slices.Equal(turns, []int{old.PID, old.PID, old.PID, pids[1]}), "turn PIDs: %v", turns)
			}
		})
	}
}

func TestCodexPoolFingerprintInvalidationAndEviction(t *testing.T) {
	for _, name := range []string{"codex-auth", "traex-auth", "model", "reasoning-effort", "service-tier", "permission-profile", "client-name", "executable", "proxy-env"} {
		t.Run(name, func(t *testing.T) {
			kind := "codex"
			if name == "traex-auth" {
				kind = "traex"
			}
			f := newPoolFixture(t, kind, "normal", defaultCodexPool)
			f.turn("s1", "before")
			old := f.initialized(f.pids("initialize", 1)[0])
			opts := &f.opts
			switch name {
			case "codex-auth":
				testFile(t, filepath.Join(opts.AuthHome, "auth.json"), `{"token":"v2-rotated"}`, 0o600)
			case "traex-auth":
				testFile(t, filepath.Join(opts.AuthHome, "cli", "auth.json"), `{"token":"v2-rotated"}`, 0o600)
			case "model":
				opts.Model, opts.Defaults.Model = "model-2", "model-2"
			case "reasoning-effort":
				opts.Defaults.ReasoningEffort = "medium"
			case "service-tier":
				opts.Defaults.ServiceTier = "flex"
			case "permission-profile":
				opts.PermissionProfile = "other_profile"
			case "client-name":
				opts.ClientName = "other_client"
			case "executable":
				raw, err := os.ReadFile(opts.Executable)
				must(t, err)
				testFile(t, opts.Executable, string(raw)+"# bumped\n", 0o700)
			case "proxy-env":
				opts.Environ = func(key string) string { return map[string]string{"HTTPS_PROXY": "http://127.0.0.1:8888"}[key] }
			}
			f.turn("s2", "after")
			f.pids("initialize", 2)
			waitCondition(t, 3*time.Second, "fingerprint eviction", func() bool { return old.gone() && f.pool.idleCount() == 1 })
		})
	}
}

func TestCodexPoolIdleCapacity(t *testing.T) {
	cfg := defaultCodexPoolConfig()
	cfg.maxIdlePerKey = 2
	f := newPoolFixture(t, "codex", "normal", newCodexWorkerPool(cfg))
	f.burst(4, "SLOW:burst-", 1, true)
	f.idle(2)
	pids := f.pids("initialize", 4)
	waitCondition(t, 3*time.Second, "excess idle workers reaped", func() bool {
		dead := 0
		for _, pid := range pids {
			if pidGone(pid) {
				dead++
			}
		}
		return dead == 2
	})
}

func awaitError(t *testing.T, done <-chan error, limit time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatal("turn did not return")
		return nil
	}
}

func TestCodexPoolClose(t *testing.T) {
	for _, mode := range []string{"idle", "all", "all-with-cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newPoolFixture(t, "codex", "normal", defaultCodexPool)
			f.burst(2, "SLOW:warm-", 1, true)
			f.idle(2)
			gate := filepath.Join(f.root, "release-turn")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			turn := f.background(ctx, "WAIT_FILE:"+gate)
			active := f.initialized(waitForChild(t, f.ready, turn))
			pids := f.pids("initialize", 2)
			idlePID := pids[0]
			if active.PID == idlePID {
				idlePID = pids[1]
			}
			idle := f.initialized(idlePID)
			closed := make(chan error, 1)
			go func() {
				if mode == "idle" {
					CloseIdlePools()
				} else {
					CloseAllPools()
				}
				closed <- nil
			}()
			waitCondition(t, 3*time.Second, "idle worker cleanup", idle.gone)
			if mode == "idle" {
				must(t, awaitError(t, closed, 3*time.Second))
			} else {
				select {
				case <-closed:
					t.Fatal("CloseAllPools returned while turn was active")
				default:
				}
			}
			if mode == "all-with-cancel" {
				cancel()
				requireBridgeError(t, awaitError(t, turn, 9*time.Second), "codex_cancelled")
			} else {
				testFile(t, gate, "go", 0o600)
				must(t, awaitError(t, turn, 9*time.Second))
			}
			if mode == "idle" {
				f.idle(1)
				out := f.turn("s", "reuse-after-close-idle")
				check(t, strings.Contains(out, fmt.Sprintf("pid=%d", active.PID)), "worker was not reused: %s", out)
			} else {
				must(t, awaitError(t, closed, 3*time.Second))
				f.idle(0)
				check(t, active.gone(), "active worker survived CloseAllPools: %+v", active)
			}
		})
	}
}

func TestCodexPoolConcurrentReaping(t *testing.T) {
	cfg := defaultCodexPoolConfig()
	cfg.maxUsesPerWorker, cfg.sweepInterval = 1, 50*time.Millisecond
	f := newPoolFixture(t, "codex", "normal", newCodexWorkerPool(cfg))
	var wg sync.WaitGroup
	wg.Go(func() { f.burst(6, "stress-", 2, false) })
	wg.Go(func() {
		for range 5 {
			f.pool.closeIdle()
			time.Sleep(10 * time.Millisecond)
		}
	})
	wg.Go(func() {
		time.Sleep(25 * time.Millisecond)
		f.pool.closeAll()
	})
	wg.Wait()
	f.pool.closeAll()
	f.idle(0)
}
