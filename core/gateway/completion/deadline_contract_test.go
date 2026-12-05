package completion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func requireCompletionFault(t *testing.T, err error, code string, status int, phase bridge.DispatchPhase, cause error) {
	t.Helper()
	var fault *bridge.BridgeError
	if !errors.As(err, &fault) || fault.Error() != code || fault.HTTPStatus() != status || fault.Phase != phase || fault.Unwrap() != cause {
		t.Fatalf("got %#v (%v), want %s %d %s wrapping %v", err, err, code, status, phase, cause)
	}
}

func TestCompletionTurnTimeoutValidation(t *testing.T) {
	for _, invalid := range []time.Duration{-time.Nanosecond, bridge.MaxTurnTimeout + time.Nanosecond} {
		_, err := NewExecutor(ExecutorConfig{TurnTimeout: invalid})
		requireCompletionFault(t, err, "bridge_turn_timeout_invalid", 400, bridge.DispatchPhasePreDispatch, nil)
		_, err = NewServer(Config{Token: testToken, TurnTimeout: invalid})
		requireCompletionFault(t, err, "bridge_turn_timeout_invalid", 400, bridge.DispatchPhasePreDispatch, nil)
	}
	s, err := NewServer(Config{Token: testToken})
	if err != nil || s.exec.cfg.TurnTimeout != bridge.DefaultTurnTimeout {
		t.Fatalf("server %v, error %v", s, err)
	}
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	for _, tc := range []struct {
		idle, turn time.Duration
		code       string
	}{
		{idle: -time.Nanosecond, code: "bridge_idle_timeout_invalid"},
		{turn: -time.Nanosecond, code: "bridge_turn_timeout_invalid"},
		{turn: bridge.MaxTurnTimeout + time.Nanosecond, code: "bridge_turn_timeout_invalid"},
		{},
	} {
		called := false
		e, err := NewExecutor(ExecutorConfig{
			Gate: StaticProfileGate{profile}, IdleTimeout: time.Second, TurnTimeout: time.Second,
			BridgeOptionsCustomizer: func(opts *bridge.ExecOptions) { opts.IdleTimeout, opts.TurnTimeout = tc.idle, tc.turn },
			Executor: func(ctx context.Context, opts bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
				called = true
				if opts.IdleTimeout != bridge.DefaultIdleTimeout || opts.TurnTimeout != bridge.DefaultTurnTimeout {
					t.Fatalf("defaults = %v %v", opts.IdleTimeout, opts.TurnTimeout)
				}
				if _, ok := ctx.Deadline(); ok {
					t.Fatal("service deadline appeared on caller context")
				}
				return "ok", nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.Execute(context.Background(), ExecuteRequest{RawBody: []byte(testRequest)})
		if tc.code != "" {
			requireCompletionFault(t, err, tc.code, 400, bridge.DispatchPhasePreDispatch, nil)
			if called {
				t.Fatal("invalid options reached provider")
			}
		} else if err != nil || !called {
			t.Fatalf("defaulted execution: %v, called=%v", err, called)
		}
	}
}

func TestCompletionAdmissionCauseAndHTTPPhase(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	e, err := NewExecutor(ExecutorConfig{MaxConcurrency: 1, MaxInflight: 2, Gate: StaticProfileGate{profile}})
	if err != nil {
		t.Fatal(err)
	}
	e.admitted.Store(2)
	_, err = e.Execute(t.Context(), ExecuteRequest{})
	requireCompletionFault(t, err, "bridge_busy", 429, bridge.DispatchPhasePreDispatch, nil)
	e.admitted.Store(0)

	e.slotMu.Lock()
	e.executing = 1
	e.slotMu.Unlock()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	queued := make(chan error, 1)
	go func() { _, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)}); queued <- err }()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for e.admitted.Load() != 1 {
		select {
		case <-deadline.C:
			t.Fatal("request did not enter admission")
		case <-tick.C:
		}
	}
	secret := errors.New("private cancellation reason")
	cancel(secret)
	err = <-queued
	requireCompletionFault(t, err, "bridge_busy", 429, bridge.DispatchPhasePreDispatch, context.Canceled)
	if errors.Is(err, secret) {
		t.Fatal("caller context cause escaped")
	}
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	_, err = e.ExecuteWithProfile(expired, profile, ExecuteRequest{})
	requireCompletionFault(t, err, "bridge_busy", 429, bridge.DispatchPhasePreDispatch, context.DeadlineExceeded)

	for _, tc := range []struct {
		code   string
		status int
		phase  bridge.DispatchPhase
		cause  error
	}{
		{"codex_cancelled", 499, bridge.DispatchPhaseIssued, context.Canceled},
		{"codex_cancelled", 499, bridge.DispatchPhasePreDispatch, context.DeadlineExceeded},
		{"codex_cancelled", 499, bridge.DispatchPhaseTerminal, bridge.ErrRemoteInterrupted},
		{"codex_cancelled", 499, bridge.DispatchPhasePreDispatch, bridge.ErrPoolClosing},
		{"codex_timeout", 504, bridge.DispatchPhaseIssued, bridge.ErrIdleTimeout},
		{"codex_timeout", 504, bridge.DispatchPhasePreDispatch, bridge.ErrTurnTimeout},
		{"codex_process_cleanup_unknown", 503, bridge.DispatchPhaseUnknown, bridge.ErrCleanupUnknown},
	} {
		s, err := NewServer(Config{Token: testToken, Gate: StaticProfileGate{profile}, Executor: func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error) {
			return "", fmt.Errorf("private wrapper: %w", bridge.NewBridgeError(tc.code, tc.status, tc.phase, tc.cause))
		}})
		if err != nil {
			t.Fatal(err)
		}
		w := request(s, t.Context(), http.MethodPost, "/v1/chat/completions", testToken, testRequest)
		failCode(t, w, tc.status, tc.code)
		if phase := w.Header().Get("X-Memlane-Bridge-Phase"); phase != string(tc.phase) {
			t.Fatalf("phase=%q, want %q", phase, tc.phase)
		}
		if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), tc.cause.Error()) {
			t.Fatal(w.Body.String())
		}
	}
}

func TestSanitizeBridgeErrorContract(t *testing.T) {
	unsafe := errors.New("subprocess said private key")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(unsafe)
	for _, tc := range []struct {
		err    error
		code   string
		status int
		phase  bridge.DispatchPhase
		cause  error
	}{
		{unsafe, "bridge_execution_failed", 502, bridge.DispatchPhaseUnknown, nil},
		{context.Cause(ctx), "bridge_execution_failed", 502, bridge.DispatchPhaseUnknown, nil},
		{fmt.Errorf("private: %w", ctx.Err()), "bridge_execution_failed", 502, bridge.DispatchPhaseUnknown, context.Canceled},
		{bridge.NewBridgeError("private", 499, bridge.DispatchPhaseIssued, context.DeadlineExceeded), "bridge_execution_failed", 502, bridge.DispatchPhaseUnknown, context.DeadlineExceeded},
		{bridge.NewBridgeError("bridge_busy", 429, bridge.DispatchPhasePreDispatch, context.Canceled), "bridge_busy", 429, bridge.DispatchPhasePreDispatch, context.Canceled},
		{&agents.AgentError{Code: "agent_default_model_unavailable", Status: 409}, "agent_default_model_unavailable", 409, bridge.DispatchPhasePreDispatch, nil},
	} {
		err := SanitizeBridgeError(tc.err)
		requireCompletionFault(t, err, tc.code, tc.status, tc.phase, tc.cause)
		if errors.Is(err, unsafe) {
			t.Fatalf("unexpected arbitrary cause in %v", err)
		}
	}
	safe := SanitizeBridgeError(bridge.NewBridgeErrorWithSchema("codex_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "items[0].name"))
	var be *bridge.BridgeError
	if !errors.As(safe, &be) || be.OutputSchemaLocation() != "items[0].name" || !SafeCode(be.Code) || !SafeCode("bridge_turn_timeout_invalid") {
		t.Fatalf("schema fault = %#v", safe)
	}
	unsafePhase := SanitizeBridgeError(bridge.NewBridgeErrorWithSchema("codex_schema_failed", 502, "private phase", nil, "private\npath"))
	if !errors.As(unsafePhase, &be) || be.Phase != bridge.DispatchPhaseUnknown || be.SchemaLocation != "" {
		t.Fatalf("schema fault = %#v", unsafePhase)
	}
}

func TestDefaultTraceSummarizesRetryErrorsWithoutRemoteFields(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	for _, fails := range []bool{false, true} {
		var logs bytes.Buffer
		original := log.Writer()
		log.SetOutput(&logs)
		e, err := NewExecutor(ExecutorConfig{Gate: StaticProfileGate{profile}, Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			emit := func(code, kind string, retry bool) {
				opts.OnTrace(bridge.TraceEvent{RequestID: "private-id", BridgeKind: kind, Event: "codex_turn_error", Code: code, WillRetry: retry, Method: "private-method", ItemType: "private-item"})
			}
			emit("codex_stream_disconnected", "codex", true)
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() { emit("private-code", "private-bridge", true) })
			}
			wg.Wait()
			opts.OnTrace(bridge.TraceEvent{RequestID: "private-id", BridgeKind: "codex", Event: "codex_item_rejected", Code: "private-code", Method: "private-method", ItemType: "private-item"})
			opts.OnTrace(bridge.TraceEvent{RequestID: "private-id", BridgeKind: "codex", Event: "codex_context_compaction", Method: "thread/compacted"})
			opts.OnTrace(bridge.TraceEvent{RequestID: "private-id", BridgeKind: "codex", Event: "codex_token_usage", LastInputTokens: "42", AutoCompactTokenLimit: "private-tokens"})
			emit("codex_upstream_error", "codex", false)
			if fails {
				return "", errors.New("private subprocess message")
			}
			return "ok", nil
		}})
		if err != nil {
			log.SetOutput(original)
			t.Fatal(err)
		}
		result, err := e.Execute(t.Context(), ExecuteRequest{RawBody: []byte(testRequest)})
		log.SetOutput(original)
		if (err != nil) != fails {
			t.Fatalf("execution error=%v", err)
		}
		got := logs.String()
		for _, line := range []string{
			"request_id=" + result.RequestID + " bridge=codex event=codex_turn_error code=codex_stream_disconnected will_retry=true count=1",
			"request_id=" + result.RequestID + " bridge=codex event=codex_turn_error_summary code=codex_upstream_error will_retry=false count=6",
			"event=codex_context_compaction method=thread/compacted",
			"event=codex_token_usage last_input_tokens=42",
			"event=codex_item_rejected code=unknown method=unknown item_type=unknown",
		} {
			if !strings.Contains(got, line) {
				t.Fatalf("missing %q in %s", line, got)
			}
		}
		if strings.Count(got, "event=codex_turn_error ") != 1 || strings.Count(got, "event=codex_turn_error_summary ") != 1 || strings.Contains(got, "private") {
			t.Fatalf("unsafe or duplicate log: %s", got)
		}
	}
}

func TestExecutorPassesItsHardBudgetToBridge(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	e, err := NewExecutor(ExecutorConfig{
		Gate:        StaticProfileGate{profile},
		TurnTimeout: time.Nanosecond,
		Executor: func(ctx context.Context, opts bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			if ctx.Err() != nil {
				t.Fatalf("caller context was canceled: %v", ctx.Err())
			}
			opts.TurnTimeout = bridge.MaxTurnTimeout
			return bridge.Execute(ctx, opts, req)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Execute(t.Context(), ExecuteRequest{RawBody: []byte(testRequest)})
	requireCompletionFault(t, err, "codex_timeout", 504, bridge.DispatchPhasePreDispatch, bridge.ErrTurnTimeout)
}
