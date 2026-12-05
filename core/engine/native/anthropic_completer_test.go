package native

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

const anthropicTestEndpoint = "http://anthropic.test"

func anthropicTestCompleter(handler http.HandlerFunc) HTTPCompleter {
	return HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response.Result(), nil
	})}}
}

func TestAnthropicMessagesWire(t *testing.T) {
	const shape = `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`
	const body = `{"max_tokens":64,"messages":[{"role":"user","content":"question"}],"model":"test-model","output_config":{"format":{"schema":` + shape + `,"type":"json_schema"}},"system":"instructions"`
	for _, tc := range []struct {
		name, provider, path, want string
		temperature                *float64
		budget                     *int
	}{
		{"unset temperature", "anthropic", "/v1", body + "}", nil, new(64)},
		{"explicit zeros", "custom", "/v1/messages", `{"max_tokens":0` + body[len(`{"max_tokens":64`):] + `,"temperature":0}`, new(0.0), new(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completer := anthropicTestCompleter(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "test-key" ||
					r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
					t.Error("unexpected Messages endpoint or credentials")
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil || string(raw) != tc.want {
					t.Errorf("request body = %s, want %s (read error %v)", raw, tc.want, err)
				}
				io.WriteString(w, `{"id":"id","model":"test-model","content":[{"type":"thinking"},{"type":"text","text":"{\"ok\":true}"}],"stop_reason":"end_turn"}`)
			})
			request := CompletionRequest{Messages: []CompletionMessage{{Role: "system", Content: "instructions"}, {Role: "user", Content: "question"}},
				JSONSchema: json.RawMessage(shape), MaxTokens: tc.budget, Temperature: tc.temperature,
				GenerationConfig: map[string]any{"mode": "provider", "provider": tc.provider, "endpoint": anthropicTestEndpoint + tc.path, "model": "test-model", "api_key": "test-key"}}
			got, err := completer.Complete(t.Context(), request)
			if err != nil || got.Content != `{"ok":true}` {
				t.Fatalf("completion = %+v, %v", got, err)
			}
		})
	}
}

func TestAnthropicMessagesErrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		result, code string
	}{
		{"rate limited", 429, `{"error":{"type":"rate_limit_error"}}`, "429"},
		{"bad request", 400, `{"error":{"type":"invalid_request_error"}}`, "invalid_request"},
		{"context limit", 400, `{"error":{"type":"invalid_request_error","message":"prompt is too long"}}`, "completion_input_limit"},
		{"input limit", 413, "{}", "completion_input_limit"},
		{"output limit", 200, `{"content":[{"type":"text","text":"{}"}],"stop_reason":"max_tokens"}`, "completion_output_limit"},
		{"wrong schema", 200, `{"content":[{"type":"text","text":"{}"}],"stop_reason":"end_turn"}`, "completion_schema_invalid"},
		{"required budget", 0, "", "invalid_generation_config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completer := anthropicTestCompleter(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 0 {
					t.Error("request sent without required output budget")
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.result)
			})
			req := CompletionRequest{MaxTokens: new(64), Messages: []CompletionMessage{{Role: "user", Content: "question"}},
				JSONSchema:       json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
				GenerationConfig: map[string]any{"provider": "anthropic", "endpoint": anthropicTestEndpoint, "model": "test-model"}}
			if tc.status == 0 {
				req.MaxTokens = nil
			}
			_, err := completer.Complete(t.Context(), req)
			var remote *engine.EngineError
			var invalid *schemaError
			var code string
			switch {
			case errors.As(err, &remote):
				code = remote.Code
				if remote.StatusCode != tc.status {
					t.Errorf("status = %d, want %d", remote.StatusCode, tc.status)
				}
			case errors.As(err, &invalid):
				code = invalid.code
			}
			if code != tc.code {
				t.Fatalf("error = %v, want %s", err, tc.code)
			}
		})
	}
}
