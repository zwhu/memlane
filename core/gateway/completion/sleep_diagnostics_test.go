package completion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestSanitizeBridgeErrorPreservesSleepInterrupted(t *testing.T) {
	profile := exitProfile(t, 0)
	for _, code := range []string{"pi_sleep_interrupted", "codex_sleep_interrupted", "antigravity_sleep_interrupted"} {
		t.Run(code, func(t *testing.T) {
			raw := fmt.Errorf("private path /Users/alice/secret: %w",
				bridge.NewBridgeError(code, 503, bridge.DispatchPhaseIssued, bridge.ErrSystemSleep))
			sanitized := SanitizeBridgeError(raw)
			requireCompletionFault(t, sanitized, code, 503, bridge.DispatchPhaseIssued, bridge.ErrSystemSleep)
			if strings.Contains(sanitized.Error(), "private") {
				t.Fatalf("private detail leaked in sanitized error: %v", sanitized)
			}
			var be *bridge.BridgeError
			if !errors.As(sanitized, &be) || be.FaultClass() != bridge.FaultUnavailable {
				t.Fatalf("sanitized FaultClass = %#v, want unavailable", sanitized)
			}
			if !bridge.IsTransientUnavailable(code) || bridge.IsWatchdogTimeout(code, sanitized) {
				t.Fatalf("fault flags mismatch for %s", code)
			}

			s, err := NewServer(Config{
				Token: testToken,
				Gate:  StaticProfileGate{profile},
				Executor: func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error) {
					return "", raw
				},
			})
			requireTestOK(t, err)
			w := request(s, t.Context(), http.MethodPost, "/v1/chat/completions", testToken, testRequest)
			failCode(t, w, 503, code)
			if phase := w.Header().Get("X-Memlane-Bridge-Phase"); phase != string(bridge.DispatchPhaseIssued) {
				t.Fatalf("phase=%q, want %q", phase, bridge.DispatchPhaseIssued)
			}
			if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), bridge.ErrSystemSleep.Error()) {
				t.Fatalf("unsafe response body: %s", w.Body.String())
			}
		})
	}
}

func TestExecutorLogsAllowlistedTimeoutKind(t *testing.T) {
	profile := exitProfile(t, 0)
	cases := []struct {
		name           string
		execErr        error
		wantSubstrings []string
		banSubstrings  []string
	}{
		{
			name:    "status_200_omits_timeout_kind",
			execErr: nil,
			wantSubstrings: []string{
				"status=200 code=ok",
			},
			banSubstrings: []string{
				"timeout_kind=",
			},
		},
		{
			name:    "sleep_interrupted_logs_timeout_kind_sleep",
			execErr: fmt.Errorf("private stderr token: %w", bridge.NewBridgeError("pi_sleep_interrupted", 503, bridge.DispatchPhaseIssued, bridge.ErrSystemSleep)),
			wantSubstrings: []string{
				"status=503 code=pi_sleep_interrupted",
				"timeout_kind=sleep",
			},
			banSubstrings: []string{
				"private",
				"stderr",
			},
		},
		{
			name:    "idle_timeout_logs_timeout_kind_idle",
			execErr: bridge.NewBridgeError("pi_timeout", 504, bridge.DispatchPhaseIssued, bridge.ErrIdleTimeout),
			wantSubstrings: []string{
				"status=504 code=pi_timeout",
				"timeout_kind=idle",
			},
		},
		{
			name:    "turn_timeout_logs_timeout_kind_turn",
			execErr: bridge.NewBridgeError("codex_timeout", 504, bridge.DispatchPhaseIssued, bridge.ErrTurnTimeout),
			wantSubstrings: []string{
				"status=504 code=codex_timeout",
				"timeout_kind=turn",
			},
		},
		{
			name:    "non_timeout_error_omits_timeout_kind",
			execErr: bridge.NewBridgeError("codex_model_failed", 502, bridge.DispatchPhaseTerminal, nil),
			wantSubstrings: []string{
				"status=502 code=codex_model_failed",
			},
			banSubstrings: []string{
				"timeout_kind=",
			},
		},
		{
			name:    "cancelled_omits_timeout_kind",
			execErr: bridge.NewBridgeError("codex_cancelled", 499, bridge.DispatchPhaseIssued, context.Canceled),
			wantSubstrings: []string{
				"status=499 code=codex_cancelled",
			},
			banSubstrings: []string{
				"timeout_kind=",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)

			e, err := NewExecutor(ExecutorConfig{
				Gate: StaticProfileGate{profile},
				Executor: func(_ context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
					if tc.execErr != nil {
						return "", tc.execErr
					}
					return "ok", nil
				},
			})
			requireTestOK(t, err)
			_, err = e.Execute(t.Context(), ExecuteRequest{RawBody: []byte(testRequest)})
			if (err != nil) != (tc.execErr != nil) {
				t.Fatalf("Execute err=%v, wantErr=%t", err, tc.execErr != nil)
			}
			got := logs.String()
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q in log:\n%s", want, got)
				}
			}
			for _, ban := range tc.banSubstrings {
				if strings.Contains(got, ban) {
					t.Fatalf("unexpected %q in log:\n%s", ban, got)
				}
			}
		})
	}
}
