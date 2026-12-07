package completion

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestDefaultTraceLogsPiTokenUsageAndSanitizesUnknownFields(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	structuredBody := `{"model":"test","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"CodingDistillAndGraph","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}}}`
	privateSchemaBody := `{"model":"test","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"private-custom-schema","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}}}`

	tests := []struct {
		name      string
		rawBody   string
		event     bridge.TraceEvent
		wantParts []string
	}{
		{
			name:    "valid_cache_hit",
			rawBody: structuredBody,
			event: bridge.TraceEvent{
				RequestID:        "ignored-private-id",
				BridgeKind:       "pi",
				Event:            "pi_token_usage",
				InputTokens:      "4800",
				CacheReadTokens:  "1200",
				CacheWriteTokens: "0",
				OutputTokens:     "300",
				ReasoningTokens:  "500",
				TotalTokens:      "6300",
			},
			wantParts: []string{
				"bridge=pi event=pi_token_usage schema=CodingDistillAndGraph input_tokens=4800 cache_read_tokens=1200 cache_write_tokens=0 prompt_tokens=6000 cache_hit_pct=20.0% output_tokens=300 reasoning_tokens=500 total_tokens=6300",
				"bridge=codex model=test schema=CodingDistillAndGraph status=200 code=ok",
			},
		},
		{
			name:    "sanitizes_unknown_and_private_values",
			rawBody: privateSchemaBody,
			event: bridge.TraceEvent{
				RequestID:        "private-id",
				BridgeKind:       "pi",
				Event:            "pi_token_usage",
				InputTokens:      "private-in",
				CacheReadTokens:  "100",
				CacheWriteTokens: "0",
				OutputTokens:     "20",
				ReasoningTokens:  "unknown",
				TotalTokens:      "120",
			},
			wantParts: []string{
				"bridge=pi event=pi_token_usage schema=unknown input_tokens=unknown cache_read_tokens=100 cache_write_tokens=0 prompt_tokens=unknown cache_hit_pct=unknown output_tokens=20 reasoning_tokens=unknown total_tokens=120",
				"bridge=codex model=test schema=unknown status=200 code=ok",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			original := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(original)

			e, err := NewExecutor(ExecutorConfig{
				Gate: StaticProfileGate{profile},
				Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
					opts.OnTrace(tc.event)
					return `{"ok":true}`, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := e.Execute(t.Context(), ExecuteRequest{RawBody: []byte(tc.rawBody)})
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}
			got := logs.String()
			if strings.Contains(got, "private") {
				t.Fatalf("private field leaked into log: %s", got)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(got, "request_id="+res.RequestID+" "+part) {
					t.Fatalf("missing %q in logs:\n%s", part, got)
				}
			}
		})
	}
}
