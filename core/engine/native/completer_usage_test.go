package native

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPCompleterLogsUsageAndCacheHitRate(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		schemaName  string
		usageJSON   string
		wantContain string
		wantEmpty   bool
	}{
		{
			name:        "deepseek_prompt_cache_hit_tokens",
			mode:        "provider",
			schemaName:  "CodingDistillAndGraph",
			usageJSON:   `{"prompt_tokens":6000,"completion_tokens":300,"total_tokens":6300,"prompt_cache_hit_tokens":1500,"prompt_cache_miss_tokens":4500,"completion_tokens_details":{"reasoning_tokens":200}}`,
			wantContain: `completion http model=deepseek-chat schema=CodingDistillAndGraph `,
		},
		{
			name:        "openai_cached_tokens_details",
			mode:        "provider",
			schemaName:  "LessonAdjudication",
			usageJSON:   `{"prompt_tokens":2000,"completion_tokens":100,"total_tokens":2100,"prompt_tokens_details":{"cached_tokens":1000}}`,
			wantContain: `input_tokens=1000 cache_read_tokens=1000 prompt_tokens=2000 cache_hit_pct=50.0% output_tokens=100 reasoning_tokens=unknown total_tokens=2100`,
		},
		{
			name:        "missing_cache_field_stays_unknown",
			mode:        "provider",
			schemaName:  "private-schema-name",
			usageJSON:   `{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050}`,
			wantContain: `schema=unknown `,
		},
		{
			name:      "via_bridge_skips_duplicate_http_usage_log",
			mode:      "agent_bridge",
			schemaName: "CodingDistillAndGraph",
			usageJSON: `{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_cache_hit_tokens":500}`,
			wantEmpty: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"cmpl-1","model":"deepseek-chat","choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":` + tc.usageJSON + `}`))
			}))
			defer server.Close()

			var logs bytes.Buffer
			original := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(original)

			c := HTTPCompleter{Client: server.Client()}
			_, err := c.Complete(context.Background(), CompletionRequest{
				Messages:   []CompletionMessage{{Role: "user", Content: "hi"}},
				SchemaName: tc.schemaName,
				GenerationConfig: map[string]any{
					"mode":     tc.mode,
					"provider": "deepseek",
					"model":    "deepseek-chat",
					"endpoint": server.URL,
					"api_key":  "test-key",
				},
			})
			if err != nil {
				t.Fatalf("Complete failed: %v", err)
			}
			got := logs.String()
			if strings.Contains(got, "private") {
				t.Fatalf("private schema name leaked into log: %s", got)
			}
			if tc.wantEmpty {
				if strings.Contains(got, "completion http ") {
					t.Fatalf("expected no duplicate completion http log for bridge mode, got: %s", got)
				}
				return
			}
			if !strings.Contains(got, tc.wantContain) {
				t.Fatalf("missing %q in log:\n%s", tc.wantContain, got)
			}
			if tc.name == "deepseek_prompt_cache_hit_tokens" {
				wantMetrics := "input_tokens=4500 cache_read_tokens=1500 prompt_tokens=6000 cache_hit_pct=25.0% output_tokens=300 reasoning_tokens=200 total_tokens=6300"
				if !strings.Contains(got, wantMetrics) {
					t.Fatalf("missing %q in log:\n%s", wantMetrics, got)
				}
			}
			if tc.name == "missing_cache_field_stays_unknown" {
				wantMetrics := "input_tokens=unknown cache_read_tokens=unknown prompt_tokens=1000 cache_hit_pct=unknown output_tokens=50 reasoning_tokens=unknown total_tokens=1050"
				if !strings.Contains(got, wantMetrics) {
					t.Fatalf("missing %q in log:\n%s", wantMetrics, got)
				}
			}
		})
	}
}
