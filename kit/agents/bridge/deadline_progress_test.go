package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeElapsed struct{ value atomic.Int64 }

func (f *fakeElapsed) now() time.Duration      { return time.Duration(f.value.Load()) }
func (f *fakeElapsed) set(value time.Duration) { f.value.Store(int64(value)) }
func (f *fakeElapsed) clock(idle, hard time.Duration) *ActivityClock {
	return newActivityClock(idle, hard, f.now, time.Millisecond)
}

func requireBridgeContract(t *testing.T, err error, code string, status int, phase DispatchPhase, cause error) {
	t.Helper()
	var fault *BridgeError
	if !errors.As(err, &fault) || fault.Error() != code || fault.HTTPStatus() != status ||
		fault.CompletionPhase() != string(phase) || fault.Unwrap() != cause || cause != nil && !errors.Is(err, cause) {
		t.Fatalf("got %#v (%v), want %s %d %s wrapping %v", err, err, code, status, phase, cause)
	}
}

func TestExecutionClockLatchesEarliestDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		idle, hard time.Duration
		want       error
	}{
		{"idle", time.Second, 2 * time.Second, ErrIdleTimeout},
		{"hard", 2 * time.Second, time.Second, ErrTurnTimeout},
		{"tie", time.Second, time.Second, ErrTurnTimeout},
		{"idle-only", time.Second, 0, ErrIdleTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var elapsed fakeElapsed
			clock := elapsed.clock(tc.idle, tc.hard)
			elapsed.set(3 * time.Second)
			if clock.TryTouch() {
				t.Fatal("late progress renewed the clock")
			}
			clock.Reset(time.Hour)
			if clock.Err() != tc.want || clock.Remaining() != 0 || !clock.Expired() {
				t.Fatalf("expired clock: %v, remaining %v", clock.Err(), clock.Remaining())
			}
		})
	}
}

func TestExecutionClockRejectsExpiredReadyResult(t *testing.T) {
	for _, callerCanceled := range []bool{false, true} {
		var elapsed fakeElapsed
		clock := newActivityClock(time.Minute, 2*time.Second, elapsed.now, time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		want := ErrTurnTimeout
		if callerCanceled {
			want = context.Canceled
		}
		got, err := withIdle(ctx, clock, func() (string, error) {
			if callerCanceled {
				cancel()
			}
			elapsed.set(2 * time.Second)
			return "late answer", nil
		})
		cancel()
		if got != "" || err != want {
			t.Fatalf("result=%q error=%v, want %v", got, err, want)
		}
		if !callerCanceled {
			_, err = withIdle(t.Context(), clock, func() (string, error) {
				panic("expired clock launched operation")
			})
			if err != ErrTurnTimeout {
				t.Fatal(err)
			}
		}
	}
}

func TestExecutionClockBoundedWaitAfterElapsedJump(t *testing.T) {
	var elapsed fakeElapsed
	start := NewExecutionClock(time.Minute, time.Hour)
	if step, err := start.nextWait(); step != 10*time.Second || err != nil {
		t.Fatalf("default wait step = %s, %v", step, err)
	}
	clock := elapsed.clock(time.Minute, time.Hour)
	started, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, err := withIdle(t.Context(), clock, func() (struct{}, error) {
			defer close(exited)
			close(started)
			<-release
			return struct{}{}, nil
		})
		done <- err
	}()
	<-started
	elapsed.set(30 * time.Second)
	if clock.Remaining() != 30*time.Second {
		t.Fatalf("remaining = %s", clock.Remaining())
	}
	elapsed.set(2 * time.Hour)
	select {
	case err := <-done:
		if err != ErrIdleTimeout {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("elapsed expiry waited for pipe activity")
	}
	select {
	case <-exited:
		t.Fatal("operation returned before its release")
	default:
	}
}

func TestActivityClockElapsedIndependence(t *testing.T) {
	var elapsed fakeElapsed
	civil := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	clock := elapsed.clock(5*time.Second, 7*time.Second)
	for _, jump := range []time.Duration{24 * time.Hour, -48 * time.Hour} {
		civil = civil.Add(jump)
		elapsed.set(elapsed.now() + time.Second)
		if !clock.TryTouch() || clock.Remaining() != 5*time.Second {
			t.Fatalf("civil correction to %s affected live elapsed clock", civil)
		}
	}
	elapsed.set(7 * time.Second)
	if clock.Err() != ErrTurnTimeout {
		t.Fatalf("hard deadline after civil corrections: %v", clock.Err())
	}
	last := elapsedNow()
	for range 100 {
		next := elapsedNow()
		if next < last || next < 0 {
			t.Fatalf("elapsed moved back: %v -> %v", last, next)
		}
		last = next
	}
}

func TestStderrIsDrainedWithoutIdleCredit(t *testing.T) {
	var elapsed fakeElapsed
	clock := elapsed.clock(5*time.Second, 0)
	ready := filepath.Join(t.TempDir(), "stderr-drained")
	start := ready + ".start"
	cmd := exec.Command("/bin/sh", "-c", `while [ ! -f "$2" ]; do /bin/sleep 0.01; done; /bin/dd if=/dev/zero bs=4096 count=32 >&2; : > "$1"; exec /bin/sleep 30`, "bridge-test", ready, start)
	process, err := StartIsolatedProcess(t.Context(), cmd, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer reapTestProcess(t, process)
	// Advance while stderr is being drained, then require the child to finish
	// writing more than the capacity of the pipe before testing the deadline.
	elapsed.set(3 * time.Second)
	testFile(t, start, "", 0o600)
	waitCondition(t, 2*time.Second, "stderr writer passed the retained cap", func() bool { return !pathGone(ready) })
	elapsed.set(5 * time.Second)
	if _, err := ReadLineWithIdle(t.Context(), process.Stdout, clock, 64); err != ErrIdleTimeout {
		t.Fatal(err)
	}
	reapTestProcess(t, process)
	if got := len(process.diagnostics()); got != 16384 {
		t.Fatalf("retained stderr = %d", got)
	}
}

func reapTestProcess(t *testing.T, p *IsolatedProcess) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.Reap(ctx, time.Second, time.Second); err != nil {
		t.Error(err)
	}
}

type observedPipeWriter struct {
	*os.File
	started  chan struct{}
	observed bool
}

func (w *observedPipeWriter) Write(data []byte) (int, error) {
	if !w.observed {
		w.observed = true
		close(w.started)
	}
	return w.File.Write(data)
}

func TestBlockedPromptWriteHonorsBudgetAndCaller(t *testing.T) {
	for _, cause := range []error{ErrTurnTimeout, ErrIdleTimeout, context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var elapsed fakeElapsed
			idle, hard := 5*time.Second, 6*time.Second
			if cause == ErrTurnTimeout {
				idle, hard = hard, idle
			}
			clock := elapsed.clock(idle, hard)
			process, err := StartIsolatedProcess(ctx, exec.Command("/bin/sleep", "30"), clock)
			if err != nil {
				t.Fatal(err)
			}
			defer reapTestProcess(t, process)
			w := &observedPipeWriter{File: process.Stdin, started: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- WriteAllWithIdle(ctx, w, make([]byte, 4<<20), clock) }()
			<-w.started
			if cause == context.Canceled {
				cancel()
			} else {
				elapsed.set(5 * time.Second)
			}
			select {
			case err := <-done:
				if err != cause {
					t.Fatalf("got %v, want %v", err, cause)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("blocked prompt write failed to stop")
			}
			reapTestProcess(t, process)
			if !pidGone(process.PID) {
				t.Fatalf("process %d survived", process.PID)
			}
		})
	}
}

func (h cliHarness) deadlineGate(label string) {
	path := h.ready + "." + label
	cliRequire(os.WriteFile(path, []byte(fmt.Sprint(os.Getpid())), 0o600) == nil)
	for {
		if _, err := os.Stat(path + ".go"); err == nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func awaitDeadlineGate(t *testing.T, path string, done <-chan error) int {
	t.Helper()
	return waitForChild(t, path, done)
}

func TestHardDeadlineBoundsLiveProgressAcrossProviders(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, kind := range []string{"codex", "traex", "pi", "antigravity"} {
		t.Run(kind, func(t *testing.T) {
			opts, ready := cliOptions(t, kind, "hard-progress")
			var elapsed fakeElapsed
			clock := elapsed.clock(5*time.Second, 6*time.Second)
			ctx, cancel := context.WithCancel(WithExecutionClock(t.Context(), clock))
			defer cancel()
			req := makeRequest(t, false)
			done := make(chan error, 1)
			go func() { _, err := Execute(ctx, opts, req); done <- err }()
			pid := awaitDeadlineGate(t, ready+".progress", done)
			elapsed.set(3 * time.Second)
			testFile(t, ready+".progress.go", "", 0o600)
			awaitDeadlineGate(t, ready+".end", done)
			waitCondition(t, time.Second, "validated progress renewed idle", func() bool {
				clock.mu.Lock()
				defer clock.mu.Unlock()
				return clock.idleAt == 8*time.Second
			})
			elapsed.set(6 * time.Second)
			provider := kind
			if provider == "traex" {
				provider = "codex"
			}
			select {
			case err := <-done:
				requireBridgeContract(t, err, provider+"_timeout", 504, DispatchPhaseIssued, ErrTurnTimeout)
			case <-time.After(3 * time.Second):
				t.Fatal("hard deadline did not stop provider")
			}
			if !pidGone(pid) {
				t.Fatalf("timed-out process %d survived", pid)
			}
		})
	}
}

func TestCodexChatterAndLargeFrame(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, scenario := range []string{"retry-chatter", "ignored-chatter", "duplicate-chatter", "foreign-telemetry", "five-retries", "fragmented-frame"} {
		t.Run(scenario, func(t *testing.T) {
			opts, _ := cliOptions(t, "codex", scenario)
			var elapsed fakeElapsed
			clock := elapsed.clock(5*time.Second, time.Minute)
			retryCount := 0
			opts.OnTrace = func(event TraceEvent) {
				switch event.Event {
				case "codex_turn_error":
					retryCount++
				case "codex_token_usage":
					// The active telemetry marker follows the first chatter batch.
					elapsed.set(elapsed.now() + 3*time.Second)
				}
			}
			ctx, cancel := context.WithTimeout(WithExecutionClock(t.Context(), clock), 5*time.Second)
			defer cancel()
			out, err := Execute(ctx, opts, makeRequest(t, false))
			switch scenario {
			case "five-retries":
				if out != "hello" || err != nil || retryCount != 5 {
					t.Fatalf("out=%q error=%v retries=%d", out, err, retryCount)
				}
			case "fragmented-frame":
				if out != strings.Repeat("x", 64<<10) || err != nil {
					t.Fatalf("output bytes=%d error=%v", len(out), err)
				}
			default:
				requireBridgeContract(t, err, "codex_timeout", 504, DispatchPhaseIssued, ErrIdleTimeout)
			}
		})
	}
}

func TestBridgeCausePhaseAndCleanupPrecedence(t *testing.T) {
	secret := errors.New("private subprocess output")
	var err error = NewBridgeError("codex_timeout", 504, DispatchPhaseIssued, fmt.Errorf("%s: %w", secret, ErrTurnTimeout))
	requireBridgeContract(t, err, "codex_timeout", 504, DispatchPhaseIssued, ErrTurnTimeout)
	encoded, marshalErr := json.Marshal(err)
	if marshalErr != nil || strings.Contains(string(encoded), "cause") || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), ErrTurnTimeout.Error()) {
		t.Fatalf("encoded error = %s, %v", encoded, marshalErr)
	}
	if IsRecognizedCause(secret) || !IsRecognizedCause(err) || NewBridgeError("safe", 502, DispatchPhaseUnknown, secret).Unwrap() != nil {
		t.Fatal("cause allowlist mismatch")
	}
	for _, issued := range []bool{false, true} {
		process := &IsolatedProcess{}
		process.reapOnce.Do(func() { process.reapErr = context.DeadlineExceeded })
		pool := newCodexWorkerPool(defaultCodexPoolConfig())
		_, _ = pool.beginSpawn()
		worker := &codexWorker{rpc: rpc{transport: &transport{process: process, kind: "codex", issued: issued}}}
		var err error = executionFailure("codex", DispatchPhaseIssued, context.Canceled)
		if pool.destroyActive(worker, &err) || pool.idleCount() != 0 {
			t.Fatal("unconfirmed process became reusable")
		}
		phase := DispatchPhaseUnknown
		if issued {
			phase = DispatchPhaseIssued
		}
		requireBridgeContract(t, err, "codex_process_cleanup_unknown", 503, phase, ErrCleanupUnknown)
	}
	for _, kind := range []string{"codex", "antigravity"} {
		scenario := "compaction-interrupted"
		if kind == "antigravity" {
			scenario = "remote-interrupted"
		}
		opts, _ := cliOptions(t, kind, scenario)
		_, err := Execute(t.Context(), opts, makeRequest(t, false))
		requireBridgeContract(t, err, kind+"_cancelled", 499, DispatchPhaseTerminal, ErrRemoteInterrupted)
	}
	opts, _ := cliOptions(t, "codex", "normal")
	pool := newCodexWorkerPool(defaultCodexPoolConfig())
	pool.closing = 1
	_, err = executeCodexWithPool(t.Context(), opts, makeRequest(t, false), pool)
	requireBridgeContract(t, err, "codex_cancelled", 499, DispatchPhasePreDispatch, ErrPoolClosing)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = Execute(ctx, opts, makeRequest(t, false))
	requireBridgeContract(t, err, "codex_cancelled", 499, DispatchPhasePreDispatch, context.DeadlineExceeded)
}

func TestDirectTurnTimeoutValidation(t *testing.T) {
	opts, _ := cliOptions(t, "pi", "normal")
	req := makeRequest(t, false)
	for _, invalid := range []time.Duration{-time.Nanosecond, MaxTurnTimeout + time.Nanosecond} {
		opts.TurnTimeout = invalid
		_, err := Execute(t.Context(), opts, req)
		requireBridgeContract(t, err, "bridge_turn_timeout_invalid", 400, DispatchPhasePreDispatch, nil)
	}
	opts.TurnTimeout = 0
	prepared, err := prepareOptions(opts, req)
	if err != nil || prepared.TurnTimeout != DefaultTurnTimeout {
		t.Fatalf("default = %v, %v", prepared.TurnTimeout, err)
	}
}

func TestCodexPoolElapsedExpiryAndFreshClock(t *testing.T) {
	for _, path := range []string{"checkout", "sweep"} {
		t.Run(path, func(t *testing.T) {
			var elapsed fakeElapsed
			cfg := defaultCodexPoolConfig()
			cfg.elapsed = elapsed.now
			cfg.sweepInterval = time.Hour
			pool := newCodexWorkerPool(cfg)
			defer pool.closeAll()
			opts, logPath, _, _ := poolCLIOptions(t, "codex", "normal")
			run := func(clock *ActivityClock) {
				t.Helper()
				_, err := executeCodexWithPool(WithExecutionClock(t.Context(), clock), opts, makeTaggedRequest(t, "model-1", "s", "turn", false), pool)
				if err != nil {
					t.Fatal(err)
				}
			}
			firstClock := elapsed.clock(time.Minute, 5*time.Second)
			run(firstClock)
			old := readPoolEvents(t, logPath)[0]
			elapsed.set(5 * time.Second)
			run(elapsed.clock(time.Minute, 5*time.Second))
			if firstClock.Err() != ErrTurnTimeout || len(distinctPIDs(readPoolEvents(t, logPath), "initialize")) != 1 {
				t.Fatal("a pooled turn reused the expired request clock or spawned unnecessarily")
			}
			elapsed.set(5*time.Second + cfg.idleTimeout)
			if path == "sweep" {
				pool.mu.Lock()
				stop := pool.sweeperStop
				pool.mu.Unlock()
				if pool.sweep(stop) || pool.idleCount() != 0 {
					t.Fatal("elapsed sweep retained an expired worker")
				}
			}
			run(elapsed.clock(time.Minute, 5*time.Second))
			waitCondition(t, 2*time.Second, "elapsed eviction reaped old worker and removed workspace", func() bool {
				return pidGone(old.PID) && pathGone(old.Workspace)
			})
			pids := distinctPIDs(readPoolEvents(t, logPath), "initialize")
			if len(pids) != 2 || pids[0] == pids[1] || pool.idleCount() != 1 {
				t.Fatalf("worker PIDs %v, idle=%d", pids, pool.idleCount())
			}
		})
	}
}

func TestCodexProbeClockUsesParentBudgetAndLocalFallback(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, hard := range []time.Duration{4 * time.Second, 12 * time.Second} {
		t.Run(hard.String(), func(t *testing.T) {
			opts, ready := cliOptions(t, "codex", "features-gated")
			var elapsed fakeElapsed
			clock := elapsed.clock(time.Minute, hard)
			ctx, cancel := context.WithTimeout(WithExecutionClock(t.Context(), clock), 20*time.Second)
			defer cancel()
			req := makeRequest(t, false)
			done := make(chan error, 1)
			go func() { _, err := Execute(ctx, opts, req); done <- err }()
			pid := awaitDeadlineGate(t, ready+".features", done)
			elapsed.set(min(hard, 5*time.Second))
			err := <-done
			if hard < 5*time.Second {
				requireBridgeContract(t, err, "codex_timeout", 504, DispatchPhasePreDispatch, ErrTurnTimeout)
			} else if err != nil {
				t.Fatalf("local probe timeout blocked feature fallback: %#v, caller=%v, request clock=%v", err, ctx.Err(), clock.Err())
			}
			if !pidGone(pid) {
				t.Fatalf("feature probe %d survived", pid)
			}
		})
	}
}

func TestCodexRetriesShareHardDeadline(t *testing.T) {
	for _, mode := range []string{"feature-fallback", "stale-recovery"} {
		t.Run(mode, func(t *testing.T) {
			var elapsed fakeElapsed
			pool := newCodexWorkerPool(defaultCodexPoolConfig())
			defer pool.closeAll()
			var opts ExecOptions
			var ready, first, second string
			if mode == "feature-fallback" {
				opts, ready = cliOptions(t, "codex", "hard-feature-fallback")
				first, second = "first-spawn", "second-spawn"
			} else {
				opts, _, ready, _ = poolCLIOptions(t, "codex", "hard-stale-recovery")
				first, second = "stale", "fresh-init"
				if _, err := executeCodexWithPool(t.Context(), opts, makeRequest(t, false), pool); err != nil {
					t.Fatal(err)
				}
			}
			clock := elapsed.clock(20*time.Second, 6*time.Second)
			ctx, cancel := context.WithTimeout(WithExecutionClock(t.Context(), clock), 5*time.Second)
			defer cancel()
			req := makeRequest(t, false)
			done := make(chan error, 1)
			go func() { _, err := executeCodexWithPool(ctx, opts, req, pool); done <- err }()
			oldPID := awaitDeadlineGate(t, ready+"."+first, done)
			elapsed.set(3 * time.Second)
			testFile(t, ready+"."+first+".go", "", 0o600)
			newPID := awaitDeadlineGate(t, ready+"."+second, done)
			elapsed.set(6 * time.Second)
			requireBridgeContract(t, <-done, "codex_timeout", 504, DispatchPhasePreDispatch, ErrTurnTimeout)
			if oldPID == newPID || !pidGone(oldPID) || !pidGone(newPID) || pool.idleCount() != 0 {
				t.Fatalf("cleanup old=%d new=%d idle=%d", oldPID, newPID, pool.idleCount())
			}
		})
	}
}

func TestCodexWaitForInflightFeatureProbeHonorsDeadline(t *testing.T) {
	opts, _ := cliOptions(t, "codex", "normal")
	key, err := featureIdentity(opts)
	if err != nil {
		t.Fatal(err)
	}
	pending := make(chan struct{})
	featureCache.Lock()
	featureCache.probes[key] = pending
	featureCache.Unlock()
	defer func() {
		featureCache.Lock()
		delete(featureCache.probes, key)
		close(pending)
		featureCache.Unlock()
	}()
	var elapsed fakeElapsed
	entered := make(chan struct{})
	var reads atomic.Int32
	clock := newActivityClock(time.Minute, time.Second, func() time.Duration {
		// Construction and preflight check precede the in-flight probe wait.
		if reads.Add(1) == 3 {
			close(entered)
		}
		return elapsed.now()
	}, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := getFeatures(ctx, opts, key, clock)
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("request did not reach the in-flight probe")
	}
	elapsed.set(time.Second)
	requireBridgeContract(t, <-done, "codex_timeout", 504, DispatchPhasePreDispatch, ErrTurnTimeout)
}

func TestCodexCreditsOnlyValidatedNewProgress(t *testing.T) {
	turn := codexTurn{thread: "thread", id: "turn"}
	consume := func(method string, params map[string]any) (bool, bool, error) {
		if params == nil {
			params = map[string]any{}
		}
		params["threadId"], params["turnId"] = "thread", "turn"
		return turn.consume(map[string]any{"method": method, "params": params}, 1, ExecOptions{})
	}
	notify := func(method string, params map[string]any, want bool) {
		t.Helper()
		finished, progressed, err := consume(method, params)
		if finished || progressed != want || err != nil {
			t.Fatalf("%s: finished=%v progress=%v error=%v, want progress=%v", method, finished, progressed, err, want)
		}
	}
	notify("item/agentMessage/delta", map[string]any{"delta": ""}, false)
	notify("item/reasoning/textDelta", map[string]any{"text": "thinking"}, true)
	notify("item/reasoning/summaryPartAdded", map[string]any{"itemId": "r1", "summaryIndex": json.Number("0")}, true)
	notify("item/reasoning/summaryPartAdded", map[string]any{"itemId": "r1", "summaryIndex": json.Number("0")}, false)
	notify("item/reasoning/summaryPartAdded", map[string]any{"itemId": "r1", "summaryIndex": json.Number("1")}, true)
	notify("thread/compacted", nil, true)
	notify("thread/compacted", nil, false)
	compact := map[string]any{"item": map[string]any{"type": "contextCompaction"}}
	notify("item/started", compact, true)
	notify("item/started", compact, false)
	notify("item/completed", compact, true)
	notify("item/completed", compact, false)
	user := map[string]any{"item": map[string]any{"type": "userMessage", "id": "user1"}}
	notify("item/completed", user, true)
	notify("item/completed", user, false)
	reasoning := map[string]any{"item": map[string]any{"type": "reasoning", "id": "r1"}}
	commentary := map[string]any{"item": map[string]any{"type": "agentMessage", "id": "c1", "phase": "commentary"}}
	for _, item := range []map[string]any{reasoning, commentary} {
		for _, method := range []string{"item/started", "item/completed"} {
			notify(method, item, true)
			notify(method, item, false)
		}
	}
	rejectFinal := func(params map[string]any) {
		t.Helper()
		finished, progressed, err := consume("item/completed", params)
		if finished || progressed {
			t.Fatalf("duplicate final: finished=%v progress=%v", finished, progressed)
		}
		requireBridgeContract(t, err, "codex_multiple_final_answers", 502, DispatchPhasePreDispatch, nil)
	}
	item := map[string]any{"type": "agentMessage", "id": "answer", "text": "answer"}
	final := map[string]any{"item": item}
	notify("item/completed", final, true)
	rejectFinal(final)
	item["text"] = "replacement"
	rejectFinal(final)
	notify("error", map[string]any{"willRetry": true}, false)
	if turn.hasFinal || turn.final != "" {
		t.Fatal("retry retained stale final")
	}
	notify("item/completed", final, true)
	delete(item, "id")
	rejectFinal(final)
	notify("error", map[string]any{"willRetry": true}, false)
	notify("item/completed", final, true)
	rejectFinal(final)
}

func TestTraeCreditsOnlyValidatedNewProgress(t *testing.T) {
	var turn traeExecTurn
	consume := func(event map[string]any, want bool) {
		t.Helper()
		progress, err := turn.consume(event, ExecOptions{})
		if progress != want || err != nil {
			t.Fatalf("%v: progress=%v error=%v, want progress=%v", event, progress, err, want)
		}
	}
	reject := func(event map[string]any, code string) {
		t.Helper()
		progress, err := turn.consume(event, ExecOptions{})
		if progress {
			t.Fatalf("%v: rejected event earned progress", event)
		}
		requireBridgeContract(t, err, code, 502, DispatchPhasePreDispatch, nil)
	}
	thread := map[string]any{"type": "thread.started", "thread_id": "thread"}
	consume(thread, true)
	reject(thread, "codex_event_identity_invalid")
	consume(map[string]any{"type": "item.completed", "item": map[string]any{"type": "error", "message": "Code Mode is unavailable because code-mode host is disabled."}}, false)
	started := map[string]any{"type": "turn.started"}
	consume(started, true)
	reject(started, "codex_event_identity_invalid")
	item := map[string]any{"type": "reasoning", "id": "r1", "text": "first"}
	update := map[string]any{"type": "item.updated", "item": item}
	consume(update, true)
	consume(update, false)
	item["text"] = "more thinking"
	consume(update, true)
	consume(update, false)
	final := map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "answer", "text": "answer"}}
	consume(final, true)
	reject(final, "codex_multiple_final_answers")
	completed := map[string]any{"type": "turn.completed"}
	consume(completed, true)
	reject(completed, "codex_event_identity_invalid")
	reject(update, "codex_event_identity_invalid")
}
