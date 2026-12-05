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
			check(t, !(clock.TryTouch()), "late progress renewed the clock")
			clock.Reset(time.Hour)
			check(t, !(clock.Err() != tc.want || clock.Remaining() != 0 || !clock.Expired()), "expired clock: %v, remaining %v", clock.Err(), clock.Remaining())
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
		check(t, !(got != "" || err != want), "result=%q error=%v, want %v", got, err, want)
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
	check(t, clock.Remaining() == 30*time.Second, "remaining = %s", clock.Remaining())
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
		check(t, !(!clock.TryTouch() || clock.Remaining() != 5*time.Second), "civil correction to %s affected live elapsed clock", civil)
	}
	elapsed.set(7 * time.Second)
	check(t, clock.Err() == ErrTurnTimeout, "hard deadline after civil corrections: %v", clock.Err())
	last := elapsedNow()
	for range 100 {
		next := elapsedNow()
		check(t, !(next < last || next < 0), "elapsed moved back: %v -> %v", last, next)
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
	must(t, err)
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
			must(t, err)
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
				check(t, err == cause, "got %v, want %v", err, cause)
			case <-time.After(2 * time.Second):
				t.Fatal("blocked prompt write failed to stop")
			}
			reapTestProcess(t, process)
			check(t, pidGone(process.PID), "process %d survived", process.PID)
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

func asyncError(run func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- run() }()
	return done
}

func bridgeTurn(ctx context.Context, opts ExecOptions, req *ParsedRequest) <-chan error {
	return asyncError(func() error {
		_, err := Execute(ctx, opts, req)
		return err
	})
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
			done := bridgeTurn(ctx, opts, makeRequest(t, false))
			pid := waitForChild(t, ready+".progress", done)
			elapsed.set(3 * time.Second)
			testFile(t, ready+".progress.go", "", 0o600)
			waitForChild(t, ready+".end", done)
			waitCondition(t, time.Second, "validated progress renewed idle", func() bool {
				clock.mu.Lock()
				defer clock.mu.Unlock()
				return clock.idleAt == 8*time.Second
			})
			elapsed.set(6 * time.Second)
			requireBridgeContract(t, awaitError(t, done, 3*time.Second), errorKind(kind)+"_timeout", 504, DispatchPhaseIssued, ErrTurnTimeout)
			check(t, pidGone(pid), "timed-out process %d survived", pid)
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
				check(t, !(out != "hello" || err != nil || retryCount != 5), "out=%q error=%v retries=%d", out, err, retryCount)
			case "fragmented-frame":
				check(t, !(out != strings.Repeat("x", 64<<10) || err != nil), "output bytes=%d error=%v", len(out), err)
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
	check(t, !(marshalErr != nil || strings.Contains(string(encoded), "cause") || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), ErrTurnTimeout.Error())), "encoded error = %s, %v", encoded, marshalErr)
	check(t, !(IsRecognizedCause(secret) || !IsRecognizedCause(err) || NewBridgeError("safe", 502, DispatchPhaseUnknown, secret).Unwrap() != nil), "cause allowlist mismatch")
	for _, issued := range []bool{false, true} {
		process := &IsolatedProcess{}
		process.reapOnce.Do(func() { process.reapErr = context.DeadlineExceeded })
		pool := newCodexWorkerPool(defaultCodexPoolConfig())
		_, _ = pool.beginSpawn()
		worker := &codexWorker{rpc: rpc{transport: &transport{process: process, kind: "codex", issued: issued}}}
		var err error = executionFailure("codex", DispatchPhaseIssued, context.Canceled)
		check(t, !(pool.destroyActive(worker, &err) || pool.idleCount() != 0), "unconfirmed process became reusable")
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
	check(t, !(err != nil || prepared.TurnTimeout != DefaultTurnTimeout), "default = %v, %v", prepared.TurnTimeout, err)
}

func TestCodexPoolElapsedExpiryAndFreshClock(t *testing.T) {
	for _, path := range []string{"checkout", "sweep"} {
		t.Run(path, func(t *testing.T) {
			var elapsed fakeElapsed
			cfg := defaultCodexPoolConfig()
			cfg.elapsed = elapsed.now
			cfg.sweepInterval = time.Hour
			f := newPoolFixture(t, "codex", "normal", newCodexWorkerPool(cfg))
			pool := f.pool
			run := func(clock *ActivityClock) {
				_, err := f.execute(WithExecutionClock(t.Context(), clock), "s", "turn", false)
				must(t, err)
			}
			firstClock := elapsed.clock(time.Minute, 5*time.Second)
			run(firstClock)
			old := f.initialized(f.pids("initialize", 1)[0])
			elapsed.set(5 * time.Second)
			run(elapsed.clock(time.Minute, 5*time.Second))
			check(t, firstClock.Err() == ErrTurnTimeout, "old request clock remained live")
			f.pids("initialize", 1)
			elapsed.set(5*time.Second + cfg.idleTimeout)
			if path == "sweep" {
				pool.mu.Lock()
				stop := pool.sweeperStop
				pool.mu.Unlock()
				check(t, !(pool.sweep(stop) || pool.idleCount() != 0), "elapsed sweep retained an expired worker")
			}
			run(elapsed.clock(time.Minute, 5*time.Second))
			waitCondition(t, 2*time.Second, "elapsed eviction", old.gone)
			f.pids("initialize", 2)
			f.idle(1)
		})
	}
}

func TestCodexStartupHonorsRequestBudget(t *testing.T) {
	t.Cleanup(CloseAllPools)
	for _, tc := range []struct {
		scenario, gate, next string
		hard                 time.Duration
		fallback             bool
	}{
		{"features-gated", "features", "", 4 * time.Second, false},
		{"features-gated", "features", "", 12 * time.Second, true},
		{"hard-feature-fallback", "first-spawn", "second-spawn", 6 * time.Second, false},
		{"hard-stale-recovery", "stale", "fresh-init", 6 * time.Second, false},
	} {
		t.Run(tc.scenario+"/"+tc.hard.String(), func(t *testing.T) {
			pool := newCodexWorkerPool(defaultCodexPoolConfig())
			t.Cleanup(pool.closeAll)
			req := makeRequest(t, false)
			var opts ExecOptions
			var ready string
			if tc.scenario == "hard-stale-recovery" {
				opts, _, ready, _ = poolCLIOptions(t, "codex", tc.scenario)
				_, err := executeCodexWithPool(t.Context(), opts, req, pool)
				must(t, err)
			} else {
				opts, ready = cliOptions(t, "codex", tc.scenario)
			}
			var elapsed fakeElapsed
			ctx, cancel := context.WithTimeout(WithExecutionClock(t.Context(), elapsed.clock(time.Minute, tc.hard)), 20*time.Second)
			defer cancel()
			done := asyncError(func() error {
				_, err := executeCodexWithPool(ctx, opts, req, pool)
				return err
			})
			first := waitForChild(t, ready+"."+tc.gate, done)
			if tc.next != "" {
				elapsed.set(3 * time.Second)
				testFile(t, ready+"."+tc.gate+".go", "", 0o600)
				second := waitForChild(t, ready+"."+tc.next, done)
				elapsed.set(tc.hard)
				requireBridgeContract(t, awaitError(t, done, 20*time.Second), "codex_timeout", 504, DispatchPhasePreDispatch, ErrTurnTimeout)
				check(t, second != first && pidGone(second) && pool.idleCount() == 0, "retry cleanup: first=%d second=%d idle=%d", first, second, pool.idleCount())
			} else {
				elapsed.set(min(tc.hard, 5*time.Second))
				err := awaitError(t, done, 20*time.Second)
				if tc.fallback {
					must(t, err)
				} else {
					requireBridgeContract(t, err, "codex_timeout", 504, DispatchPhasePreDispatch, ErrTurnTimeout)
				}
			}
			check(t, pidGone(first), "first process %d survived", first)
		})
	}
}

func TestCodexWaitForInflightFeatureProbeHonorsDeadline(t *testing.T) {
	opts, _ := cliOptions(t, "codex", "normal")
	key, err := featureIdentity(opts)
	must(t, err)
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
	done := asyncError(func() error {
		_, err := getFeatures(ctx, opts, key, clock)
		return err
	})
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
	consume := func(method string, params map[string]any, want bool, code string) {
		t.Helper()
		if params == nil {
			params = map[string]any{}
		}
		params["threadId"], params["turnId"] = turn.thread, turn.id
		finished, credit, err := turn.consume(map[string]any{"method": method, "params": params}, 1, ExecOptions{})
		check(t, !finished && credit == want, "%s finished=%v credit=%v, want credit=%v", method, finished, credit, want)
		if code == "" {
			must(t, err)
		} else {
			requireBridgeContract(t, err, code, 502, DispatchPhasePreDispatch, nil)
		}
	}
	consume("item/agentMessage/delta", map[string]any{"delta": ""}, false, "")
	consume("item/reasoning/textDelta", map[string]any{"text": "thinking"}, true, "")
	for _, step := range []struct {
		index  json.Number
		credit bool
	}{{"0", true}, {"0", false}, {"1", true}} {
		consume("item/reasoning/summaryPartAdded", map[string]any{"itemId": "r1", "summaryIndex": step.index}, step.credit, "")
	}
	for _, step := range []struct{ method, kind, id, phase string }{
		{"thread/compacted", "", "", ""},
		{"item/started", "contextCompaction", "", ""}, {"item/completed", "contextCompaction", "", ""},
		{"item/completed", "userMessage", "user1", ""},
		{"item/started", "reasoning", "r1", ""}, {"item/completed", "reasoning", "r1", ""},
		{"item/started", "agentMessage", "c1", "commentary"}, {"item/completed", "agentMessage", "c1", "commentary"},
	} {
		params := map[string]any{"item": map[string]any{"type": step.kind, "id": step.id, "phase": step.phase}}
		consume(step.method, params, true, "")
		consume(step.method, params, false, "")
	}
	for i, id := range []string{"answer", "answer", ""} {
		item := map[string]any{"type": "agentMessage", "id": id, "text": "answer"}
		params := map[string]any{"item": item}
		consume("item/completed", params, true, "")
		consume("item/completed", params, false, "codex_multiple_final_answers")
		if i == 0 {
			item["text"] = "replacement"
			consume("item/completed", params, false, "codex_multiple_final_answers")
		}
		if i == 1 {
			delete(item, "id")
			consume("item/completed", params, false, "codex_multiple_final_answers")
		}
		consume("error", map[string]any{"willRetry": true}, false, "")
		check(t, !turn.hasFinal && turn.final == "", "retry retained stale final")
	}
}

func TestTraeCreditsOnlyValidatedNewProgress(t *testing.T) {
	var turn traeExecTurn
	consume := func(event map[string]any, want bool) {
		t.Helper()
		progress, err := turn.consume(event, ExecOptions{})
		check(t, !(progress != want || err != nil), "%v: progress=%v error=%v, want progress=%v", event, progress, err, want)
	}
	reject := func(event map[string]any, code string) {
		t.Helper()
		progress, err := turn.consume(event, ExecOptions{})
		check(t, !progress, "%v: rejected event earned progress", event)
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
