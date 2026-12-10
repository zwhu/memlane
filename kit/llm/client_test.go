package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestClientOpenAIAndOllamaNormalization(t *testing.T) {
	var gotPath, gotAuth string
	var gotPayload map[string]any
	c := Client{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		return jsonResponse(http.StatusOK, `{"id":"req-1","model":"qwen2.5","choices":[{"finish_reason":"stop","message":{"content":"{\"ok\":true}"}}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`), nil
	})}}

	res, err := c.Complete(context.Background(), Request{
		Endpoint:   "http://127.0.0.1:11434",
		Provider:   "ollama",
		Model:      "ollama_chat/qwen2.5",
		APIKey:     "secret-key",
		Messages:   []Message{{Role: "user", Content: "hi"}},
		SchemaName: "Check",
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer secret-key" || gotPayload["model"] != "qwen2.5" {
		t.Fatalf("unexpected request: path=%q auth=%q model=%v", gotPath, gotAuth, gotPayload["model"])
	}
	if res.Content != `{"ok":true}` || res.FinishReason != "stop" || res.Usage == nil || *res.Usage.TotalTokens != 14 {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestClientAnthropicAndSchemaValidation(t *testing.T) {
	var gotVersion, gotKey, gotPath string
	c := Client{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotVersion = r.Header.Get("anthropic-version")
		gotKey = r.Header.Get("x-api-key")
		return jsonResponse(http.StatusOK, `{"id":"msg_1","model":"claude-sonnet-4","stop_reason":"end_turn","content":[{"type":"text","text":"{\"ok\":true,\"count\":2}"}]}`), nil
	})}}
	maxTokens := 128
	res, err := c.Complete(context.Background(), Request{
		Endpoint:   "https://api.anthropic.com",
		Provider:   "anthropic",
		Model:      "anthropic/claude-sonnet-4",
		APIKey:     "ant-key",
		MaxTokens:  &maxTokens,
		Messages:   []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}},
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"},"count":{"type":"integer"}},"required":["ok","count"],"additionalProperties":false}`),
	})
	if err != nil {
		t.Fatalf("Anthropic Complete failed: %v", err)
	}
	if gotPath != "/v1/messages" || gotVersion != "2023-06-01" || gotKey != "ant-key" || res.FinishReason != "stop" {
		t.Fatalf("unexpected anthropic wire: path=%q version=%q key=%q res=%+v", gotPath, gotVersion, gotKey, res)
	}

	// Non-integer value should fail schema validation.
	cBad := Client{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"msg_2","model":"claude-sonnet-4","stop_reason":"end_turn","content":[{"type":"text","text":"{\"ok\":true,\"count\":2.5}"}]}`), nil
	})}}
	_, err = cBad.Complete(context.Background(), Request{
		Endpoint:   "https://api.anthropic.com",
		Provider:   "anthropic",
		Model:      "claude-sonnet-4",
		MaxTokens:  &maxTokens,
		Messages:   []Message{{Role: "user", Content: "hi"}},
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"},"count":{"type":"integer"}},"required":["ok","count"]}`),
	})
	var wireErr *WireError
	if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindSchemaInvalid {
		t.Fatalf("expected ErrKindSchemaInvalid, got %v", err)
	}
}

func TestClientRejectsRedirectAndTimesOutStalledBody(t *testing.T) {
	cRedirect := Client{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://evil.example/steal"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})}}
	_, err := cRedirect.Complete(context.Background(), Request{
		Endpoint: "https://api.openai.com/v1",
		Model:    "gpt-4o-mini",
		APIKey:   "sk-test",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	var wireErr *WireError
	if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindHTTPStatus || wireErr.StatusCode != http.StatusFound {
		t.Fatalf("expected HTTP 302 WireError, got %v", err)
	}

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	cStall := Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}, nil
		})},
		IdleReadTimeout: 40 * time.Millisecond,
	}
	_, err = cStall.Complete(context.Background(), Request{
		Endpoint: "http://127.0.0.1:8080/v1",
		Model:    "test",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on stalled body, got %v", err)
	}
}

func TestClientTimeoutsAndExtendedIsolation(t *testing.T) {
	c := NewClient()
	if c.HTTP != DefaultHTTPClient() {
		t.Fatal("NewClient should use DefaultHTTPClient")
	}
	if got := c.HTTPClient(false).Transport.(*http.Transport).ResponseHeaderTimeout; got != 90*time.Second {
		t.Fatalf("standard ResponseHeaderTimeout = %v, want 90s", got)
	}
	if got := c.HTTPClient(true).Transport.(*http.Transport).ResponseHeaderTimeout; got != DefaultExtendedHeaderTimeout {
		t.Fatalf("extended ResponseHeaderTimeout = %v, want %v", got, DefaultExtendedHeaderTimeout)
	}
	c.ExtendedHeaderTimeout = 15 * time.Second
	if got := c.HTTPClient(true).Transport.(*http.Transport).ResponseHeaderTimeout; got != 15*time.Second {
		t.Fatalf("custom extended ResponseHeaderTimeout = %v, want 15s", got)
	}
	if got := DefaultExtendedHTTPClient().Transport.(*http.Transport).ResponseHeaderTimeout; got != DefaultExtendedHeaderTimeout {
		t.Fatalf("DefaultExtendedHTTPClient mutated: %v", got)
	}

	custom := &http.Transport{ResponseHeaderTimeout: time.Second}
	c.HTTP = &http.Client{Transport: custom}
	if got := c.HTTPClient(true).Transport.(*http.Transport); got == custom || got.ResponseHeaderTimeout != 15*time.Second || custom.ResponseHeaderTimeout != time.Second {
		t.Fatal("custom transport should be cloned without mutating original")
	}
	opaque := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unused") })
	c.HTTP.Transport = opaque
	if c.HTTPClient(true).Transport == nil {
		t.Fatal("custom RoundTripper lost")
	}
}

func TestEndpointAndModelHelpers(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "LOCALHOST", "::1"} {
		if !IsLoopbackHost(host) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", host)
		}
	}
	if IsLoopbackHost("api.openai.com") {
		t.Error("IsLoopbackHost(api.openai.com) = true, want false")
	}

	for _, bad := range []string{"", "ftp://127.0.0.1", "http://user:pass@127.0.0.1", "http://127.0.0.1#frag", "http:///path"} {
		if _, err := ParseEndpointURL(bad); !errors.Is(err, ErrUnavailable) {
			t.Errorf("ParseEndpointURL(%q) err = %v, want ErrUnavailable", bad, err)
		}
	}

	if !IsLocalOllama("ollama_chat/qwen2.5", "http://127.0.0.1:11434") {
		t.Error("expected valid local ollama")
	}
	for _, tc := range [][2]string{
		{"qwen2.5", "http://127.0.0.1:11434"},
		{"ollama_chat/qwen2.5", "http://example.com:11434"},
		{"ollama_chat/qwen2.5", "http://127.0.0.1:11434/v1"},
		{"ollama_chat/qwen2.5", "http://127.0.0.1:11434?x=1"},
	} {
		if IsLocalOllama(tc[0], tc[1]) {
			t.Errorf("IsLocalOllama(%q, %q) = true, want false", tc[0], tc[1])
		}
	}

	if got := NormalizeWireModel("ollama", "", "ollama_chat/llama3"); got != "llama3" {
		t.Errorf("NormalizeWireModel ollama_chat = %q", got)
	}
	if got := NormalizeWireModel("", "ollama", "ollama/llama3"); got != "llama3" {
		t.Errorf("NormalizeWireModel ollama = %q", got)
	}
	if got := NormalizeWireModel("openai", "", "openai/gpt-4o"); got != "openai/gpt-4o" {
		t.Errorf("NormalizeWireModel non-ollama = %q", got)
	}
	if !IsAnthropicEndpoint("anthropic", "/v1") || !IsAnthropicEndpoint("custom", "/v1/messages/") || IsAnthropicEndpoint("openai", "/v1/chat/completions") {
		t.Error("unexpected IsAnthropicEndpoint result")
	}
}

func TestClientOpenAIErrorEnvelopeLoopbackAndExplicitZero(t *testing.T) {
	c := NewClient()
	// RequireLoopbackKey rejects remote host or empty key before sending HTTP.
	for _, req := range []Request{
		{Endpoint: "https://api.openai.com/v1", Model: "m", APIKey: "k", RequireLoopbackKey: true},
		{Endpoint: "http://127.0.0.1:8080/v1", Model: "m", APIKey: "", RequireLoopbackKey: true},
	} {
		_, err := c.Complete(context.Background(), req)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("RequireLoopbackKey req=%+v err=%v, want ErrUnavailable", req, err)
		}
	}

	var gotPayload map[string]any
	cErr := Client{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		res := jsonResponse(http.StatusBadRequest, `{"error":{"code":"invalid_json_schema","param":"response_format","message":"bad schema"}}`)
		res.Header.Set("X-Test-Header", "trace-1")
		return res, nil
	})}}
	zeroTemp := 0.0
	zeroMax := 0
	_, err := cErr.Complete(context.Background(), Request{
		Endpoint:      "http://127.0.0.1:8080/v1",
		Model:         "gpt-4o",
		Temperature:   &zeroTemp,
		MaxTokens:     &zeroMax,
		ReadErrorBody: true,
		Messages:      []Message{{Role: "user", Content: "hi"}},
	})
	var wireErr *WireError
	if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindHTTPStatus || wireErr.StatusCode != 400 ||
		wireErr.Code != "invalid_json_schema" || wireErr.Param != "response_format" || wireErr.Headers.Get("X-Test-Header") != "trace-1" {
		t.Fatalf("unexpected OpenAI WireError: %+v (%v)", wireErr, err)
	}
	if gotPayload["temperature"] != float64(0) || gotPayload["max_tokens"] != float64(0) {
		t.Fatalf("explicit zero parameters were dropped: %+v", gotPayload)
	}

	cEmpty := Client{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"id":"1","choices":[]}`), nil
	})}}
	_, err = cEmpty.Complete(context.Background(), Request{Endpoint: "http://127.0.0.1:8080", Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}})
	if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindInvalidResponse {
		t.Fatalf("expected ErrKindInvalidResponse on empty choices, got %v", err)
	}
}

func TestClientAnthropicEdgeCasesAndSchemaMatcher(t *testing.T) {
	c := NewClient()
	// Missing max_tokens is rejected locally.
	_, err := c.Complete(context.Background(), Request{
		Endpoint: "https://api.anthropic.com",
		Provider: "anthropic",
		Model:    "claude-sonnet-4",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	var wireErr *WireError
	if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindInvalidArgument || wireErr.Code != "invalid_generation_config" {
		t.Fatalf("missing max_tokens err = %v", err)
	}

	// Unsupported role / system-only messages rejected locally.
	maxTok := 64
	for _, msgs := range [][]Message{
		{{Role: "tool", Content: "x"}},
		{{Role: "system", Content: "only sys"}},
	} {
		_, err := c.Complete(context.Background(), Request{
			Endpoint:  "https://api.anthropic.com",
			Provider:  "anthropic",
			Model:     "claude-sonnet-4",
			MaxTokens: &maxTok,
			Messages:  msgs,
		})
		if !errors.As(err, &wireErr) || wireErr.Kind != ErrKindInvalidArgument {
			t.Fatalf("invalid anthropic messages %+v err = %v", msgs, err)
		}
	}

	// Stop reasons & 400 error body.
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		wantKind ErrorKind
		wantType string
	}{
		{"400 context error", 400, `{"error":{"type":"context_length_exceeded","message":"prompt is too long"}}`, ErrKindHTTPStatus, "context_length_exceeded"},
		{"max_tokens stop", 200, `{"id":"1","stop_reason":"max_tokens","content":[{"type":"text","text":"{}"}]}`, ErrKindOutputLimit, ""},
		{"refusal stop", 200, `{"id":"2","stop_reason":"refusal","content":[{"type":"text","text":"no"}]}`, ErrKindSchemaInvalid, ""},
		{"invalid json body", 200, `not-json`, ErrKindInvalidResponse, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := Client{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(tc.status, tc.body), nil
			})}}
			_, err := cl.Complete(context.Background(), Request{
				Endpoint:  "https://api.anthropic.com",
				Provider:  "anthropic",
				Model:     "claude-sonnet-4",
				MaxTokens: &maxTok,
				Messages:  []Message{{Role: "user", Content: "hi"}},
			})
			var we *WireError
			if !errors.As(err, &we) || we.Kind != tc.wantKind || (tc.wantType != "" && we.Type != tc.wantType) {
				t.Fatalf("got err=%+v, want kind=%s type=%s", we, tc.wantKind, tc.wantType)
			}
		})
	}

	// ValidateJSONSchema across scalar, enum, array, null, and additionalProperties:false.
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"status":{"type":"string","enum":["ok","skip"]},
			"items":{"type":"array","items":{"type":"number"}},
			"empty":{"type":"null"}
		},
		"required":["status","items","empty"],
		"additionalProperties":false
	}`)
	if !ValidateJSONSchema(schema, `{"status":"ok","items":[1,2.5],"empty":null}`) {
		t.Fatal("ValidateJSONSchema rejected valid payload")
	}
	for _, bad := range []string{
		`{"status":"bad","items":[1],"empty":null}`,
		`{"status":"ok","items":[1],"empty":null,"extra":1}`,
		`{"status":"ok","items":["x"],"empty":null}`,
		`{"status":"ok","items":[1],"empty":false}`,
	} {
		if ValidateJSONSchema(schema, bad) {
			t.Errorf("ValidateJSONSchema accepted invalid payload %s", bad)
		}
	}
}
