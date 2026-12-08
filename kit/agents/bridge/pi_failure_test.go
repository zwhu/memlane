package bridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func TestClassifyPiMessageFailure(t *testing.T) {
	cases := []struct {
		name       string
		stopReason string
		errMsg     string
		wantCode   string
		wantStatus int
		wantClass  FaultClass
		retryable  bool
	}{
		{
			name:       "fetch failed network drop",
			stopReason: "error",
			errMsg:     "TypeError: fetch failed",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "dns lookup failure",
			stopReason: "error",
			errMsg:     "getaddrinfo ENOTFOUND api.deepseek.com",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "connection refused",
			stopReason: "error",
			errMsg:     "connect ECONNREFUSED 127.0.0.1:443",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "connection reset",
			stopReason: "error",
			errMsg:     "read ECONNRESET",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "undici connect timeout",
			stopReason: "error",
			errMsg:     "ConnectTimeoutError: Connect Timeout Error (code: UND_ERR_CONNECT_TIMEOUT)",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "undici headers timeout",
			stopReason: "error",
			errMsg:     "HeadersTimeoutError: Headers Timeout Error (code: UND_ERR_HEADERS_TIMEOUT)",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "undici socket error",
			stopReason: "error",
			errMsg:     "SocketError: UND_ERR_SOCKET",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "undici body timeout",
			stopReason: "error",
			errMsg:     "BodyTimeoutError: UND_ERR_BODY_TIMEOUT",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "broken pipe epipe",
			stopReason: "error",
			errMsg:     "write EPIPE",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "connection aborted econnaborted",
			stopReason: "error",
			errMsg:     "read ECONNABORTED",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "tls handshake disconnect on vpn switch",
			stopReason: "error",
			errMsg:     "Client network socket disconnected before secure TLS connection was established",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "ssl routines wrong version",
			stopReason: "error",
			errMsg:     "write EPROTO: SSL routines:ssl3_get_record:wrong version number",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "certificate verification failure on captive portal or proxy",
			stopReason: "error",
			errMsg:     "unable to verify the first certificate (UNABLE_TO_VERIFY_LEAF_SIGNATURE)",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "socket closed mid-turn",
			stopReason: "error",
			errMsg:     "The socket closed before the response was received",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "request aborted message",
			stopReason: "error",
			errMsg:     "AbortError: Request was aborted",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "http 408 request timeout",
			stopReason: "error",
			errMsg:     "408 status code (no body)",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "premature stream termination",
			stopReason: "error",
			errMsg:     "terminated: other side closed",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "responses stream ended early",
			stopReason: "error",
			errMsg:     "Stream ended before a terminal response event",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "aborted without message",
			stopReason: "aborted",
			errMsg:     "",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "http 429 rate limited",
			stopReason: "error",
			errMsg:     "429 Too Many Requests: rate limit exceeded",
			wantCode:   "pi_rate_limited",
			wantStatus: 429,
			wantClass:  FaultRateLimited,
			retryable:  true,
		},
		{
			name:       "http 502 bad gateway",
			stopReason: "error",
			errMsg:     "502 Bad Gateway",
			wantCode:   "pi_upstream_error",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "upstream overloaded 529",
			stopReason: "error",
			errMsg:     "529 Overloaded",
			wantCode:   "pi_upstream_error",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "provider retry delay cap",
			stopReason: "error",
			errMsg:     "Server requested 120s retry delay (max: 60s).",
			wantCode:   "pi_upstream_error",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "http 401 unauthorized",
			stopReason: "error",
			errMsg:     "401 Incorrect API key provided",
			wantCode:   "pi_authentication_required",
			wantStatus: 409,
			wantClass:  FaultAuthRequired,
			retryable:  false,
		},
		{
			name:       "missing api key",
			stopReason: "error",
			errMsg:     "No API key for provider: deepseek",
			wantCode:   "pi_authentication_required",
			wantStatus: 409,
			wantClass:  FaultAuthRequired,
			retryable:  false,
		},
		{
			name:       "context length exceeded",
			stopReason: "error",
			errMsg:     "This model's maximum context length is 128000 tokens",
			wantCode:   "pi_context_exceeded",
			wantStatus: 400,
			wantClass:  FaultContextExceeded,
			retryable:  false,
		},
		{
			name:       "output truncated length",
			stopReason: "length",
			errMsg:     "",
			wantCode:   "pi_output_limit",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
		{
			name:       "tool use rejected",
			stopReason: "toolUse",
			errMsg:     "",
			wantCode:   "pi_tool_rejected",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
		{
			name:       "quota exhaustion",
			stopReason: "error",
			errMsg:     "429 You exceeded your current quota (insufficient_quota)",
			wantCode:   "pi_quota_exceeded",
			wantStatus: 429,
			wantClass:  FaultRateLimited,
			retryable:  true,
		},
		{
			name:       "numeric id does not false-match 429 or 500",
			stopReason: "error",
			errMsg:     "model error trace_id=150042900",
			wantCode:   "pi_model_failed",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
		{
			name:       "substring lossless does not false-match ssl",
			stopReason: "error",
			errMsg:     "lossless audio codec rejected",
			wantCode:   "pi_model_failed",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPiMessageFailure(tc.stopReason, tc.errMsg)
			if got.Code != tc.wantCode || got.Status != tc.wantStatus || got.FaultClass() != tc.wantClass {
				t.Fatalf("got (code=%s status=%d class=%s), want (code=%s status=%d class=%s)",
					got.Code, got.Status, got.FaultClass(), tc.wantCode, tc.wantStatus, tc.wantClass)
			}
			if got.Phase != DispatchPhaseTerminal {
				t.Fatalf("phase = %s, want terminal", got.Phase)
			}
			gotRetryable := IsTransientUnavailable(got.Code) || IsProviderRateLimit(got.Code)
			if gotRetryable != tc.retryable {
				t.Fatalf("retryable(%s) = %t, want %t", got.Code, gotRetryable, tc.retryable)
			}
			if !IsHTTPDiagnosticCode(got.Code) {
				t.Fatalf("code %s must be allowlisted in IsHTTPDiagnosticCode", got.Code)
			}
		})
	}
}

func TestPiTransportClassificationAndDeferPreservation(t *testing.T) {
	for _, tc := range []struct {
		code          string
		wantClass     FaultClass
		wantTransient bool
	}{
		{"pi_transport_closed", FaultUnavailable, true},
		{"pi_transport_closed_or_limit", FaultUnavailable, true},
		{"codex_transport_closed", FaultUnavailable, true},
		{"pi_terminal_incomplete", FaultModelFailed, false},
	} {
		t.Run("fault/"+tc.code, func(t *testing.T) {
			if got := ClassifyFault(tc.code, 502, nil); got != tc.wantClass {
				t.Fatalf("ClassifyFault(%s) = %s, want %s", tc.code, got, tc.wantClass)
			}
			if got := IsTransientUnavailable(tc.code); got != tc.wantTransient {
				t.Fatalf("IsTransientUnavailable(%s) = %t, want %t", tc.code, got, tc.wantTransient)
			}
			if !IsHTTPDiagnosticCode(tc.code) {
				t.Fatalf("IsHTTPDiagnosticCode(%s) = false, want true", tc.code)
			}
		})
	}

	// Verify ExecutePi NEVER overwrites a classified transient/transport error with
	// pi_native_schema_unconfirmed when stderr has no schema evidence.
	for _, tc := range []struct {
		name        string
		scriptAfter string
		wantCode    string
		wantTrace   string
	}{
		{
			name:        "transient_message_error_without_schema_evidence",
			scriptAfter: `printf '%s\n' '{"type":"response","id":"bridge-4","command":"prompt","success":true}' '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"TypeError: fetch failed (UND_ERR_SOCKET)"}}'`,
			wantCode:    "pi_stream_disconnected",
			wantTrace:   "pi_stream_disconnected",
		},
		{
			name:        "mid_turn_process_exit_stdout_eof",
			scriptAfter: `printf '%s\n' '{"type":"response","id":"bridge-4","command":"prompt","success":true}'; exit 1`,
			wantCode:    "pi_transport_closed_or_limit",
		},
		{
			name:        "prompt_rejected_missing_api_key",
			scriptAfter: `printf '%s\n' '{"type":"response","id":"bridge-4","command":"prompt","success":false,"error":"No API key found for deepseek"}'`,
			wantCode:    "pi_authentication_required",
			wantTrace:   "pi_authentication_required",
		},
		{
			name:        "prompt_rejected_network_error",
			scriptAfter: `printf '%s\n' '{"type":"response","id":"bridge-4","command":"prompt","success":false,"error":"TypeError: fetch failed"}'`,
			wantCode:    "pi_connection_failed",
			wantTrace:   "pi_connection_failed",
		},
		{
			name:        "prompt_rejected_generic",
			scriptAfter: `printf '%s\n' '{"type":"response","id":"bridge-4","command":"prompt","success":false,"error":"Agent is already processing"}'`,
			wantCode:    "pi_prompt_rejected",
		},
	} {
		t.Run("execute/"+tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			binPath := filepath.Join(binDir, "pi")
			script := `#!/bin/sh
read -r _
printf '%s\n' '{"type":"response","id":"bridge-1","command":"set_auto_retry","success":true}'
read -r _
printf '%s\n' '{"type":"response","id":"bridge-2","command":"set_auto_compaction","success":true}'
read -r _
printf '%s\n' '{"type":"response","id":"bridge-3","command":"get_state","success":true,"data":{"model":{"provider":"deepseek","id":"deepseek-flash"},"isStreaming":false,"isCompacting":false,"pendingMessageCount":0,"autoCompactionEnabled":false}}'
read -r _
` + tc.scriptAfter + "\n"
			if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			authHome := t.TempDir()
			if err := os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var traces []TraceEvent
			opts := ExecOptions{
				RequestID:         "test-req",
				BridgeKind:        "pi",
				Executable:        binPath,
				AuthHome:          authHome,
				Model:             "deepseek-flash",
				BridgeProvider:    "deepseek",
				Defaults:          &agents.ModelDefaults{Model: "deepseek-flash", Provider: "deepseek", Source: agents.ExplicitModelSource},
				WorkspaceRoot:     t.TempDir(),
				SchemaEventPrefix: "test_schema",
				SchemaName:        "TestSchema",
				IdleTimeout:       5 * time.Second,
				TurnTimeout:       10 * time.Second,
				OnTrace:           func(ev TraceEvent) { traces = append(traces, ev) },
			}
			req := &ParsedRequest{
				System:          "Return JSON only.",
				Prompt:          "hello",
				TransportSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []any{"text"}, "additionalProperties": false},
			}
			_, err := ExecutePi(t.Context(), opts, req)
			var be *BridgeError
			if !errors.As(err, &be) || be.Code != tc.wantCode {
				t.Fatalf("ExecutePi() err = %v, want BridgeError code %q", err, tc.wantCode)
			}
			if tc.wantTrace != "" {
				if len(traces) != 1 || traces[0].Event != "pi_turn_error" || traces[0].Code != tc.wantTrace {
					t.Fatalf("traces = %+v, want 1 pi_turn_error(%s)", traces, tc.wantTrace)
				}
			}
		})
	}
}

func TestPiExtensionDeepSeekStrictJSONSchema(t *testing.T) {
	opts := ExecOptions{
		BridgeProvider:    "deepseek",
		SchemaEventPrefix: "memlane_schema",
		SchemaName:        "memlane_organization",
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []any{"ok"},
		"additionalProperties": false,
	}
	rendered, digest, err := renderPiExtension(opts, schema, "memlane:testkey")
	if err != nil {
		t.Fatalf("renderPiExtension: %v", err)
	}
	if digest == "" {
		t.Fatal("renderPiExtension returned empty digest")
	}
	script := string(rendered)
	wantDeepSeek := `text: {format: {type: "json_schema", name, strict: true, schema}}`
	if !strings.Contains(script, wantDeepSeek) || !strings.Contains(script, "prompt_cache_key: cacheKey") || !strings.Contains(script, "input: stripDynamicCwd(payload.input)") {
		t.Fatalf("DeepSeek Responses payload missing strict schema or cache prefix handling in rendered extension:\n%s", script)
	}
	wantOllama := `response_format: {type: "json_schema", json_schema: {name, strict: true, schema}}`
	if !strings.Contains(script, wantOllama) || !strings.Contains(script, "messages: stripDynamicCwd(payload.messages)") {
		t.Fatalf("Ollama payload missing strict schema or cache prefix handling in rendered extension:\n%s", script)
	}
	if !strings.Contains(string(PiExtensionSource()), wantDeepSeek) {
		t.Fatal("PiExtensionSource() missing DeepSeek strict: true")
	}
}
