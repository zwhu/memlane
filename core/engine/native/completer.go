package native

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

// HTTPCompleter sends OpenAI-compatible and Anthropic Messages requests.
type HTTPCompleter struct {
	Client                      *http.Client
	IdleReadTimeout             time.Duration
	BridgeResponseHeaderTimeout time.Duration
}

var _ Completer = HTTPCompleter{}

const (
	defaultCompletionIdleReadTimeout   = 90 * time.Second
	defaultBridgeResponseHeaderTimeout = 6 * time.Minute
)

type completionBody struct {
	io.Reader
	close func() error
}

func (b completionBody) Close() error { return b.close() }

func readBodyWithIdleTimeout(ctx context.Context, body io.ReadCloser, limit int64, idleTimeout time.Duration) ([]byte, error) {
	if idleTimeout <= 0 {
		idleTimeout = defaultCompletionIdleReadTimeout
	}
	var timedOut atomic.Bool
	read := func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		done := make(chan struct{})
		timer := time.AfterFunc(idleTimeout, func() {
			defer close(done)
			timedOut.Store(true)
			_ = body.Close()
		})
		n, err := body.Read(p)
		if !timer.Stop() {
			// Join the callback before starting another read or closing the body.
			<-done
		}
		if timedOut.Load() {
			return n, fmt.Errorf("%w: response body idle timeout", ErrCompleterUnavailable)
		}
		return n, err
	}
	return io.ReadAll(io.LimitReader(completionBodyReader(read), limit))
}

type completionBodyReader func([]byte) (int, error)

func (read completionBodyReader) Read(p []byte) (int, error) { return read(p) }

// NewHTTPCompleter returns a standalone completer with the default HTTP client.
func NewHTTPCompleter() HTTPCompleter {
	return HTTPCompleter{Client: defaultCompletionClient}
}

var defaultCompletionClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 90 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
}()

var defaultBridgeCompletionClient = func() *http.Client {
	transport := defaultCompletionClient.Transport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = defaultBridgeResponseHeaderTimeout
	return &http.Client{Transport: transport}
}()

func (h HTTPCompleter) completionClient(bridge bool) http.Client {
	client := h.Client
	if client == nil {
		client = defaultCompletionClient
	}
	if !bridge {
		return *client
	}
	if client == defaultCompletionClient {
		client = defaultBridgeCompletionClient
	}
	copy := *client
	if transport, ok := client.Transport.(*http.Transport); ok && h.BridgeResponseHeaderTimeout > 0 {
		clone := transport.Clone()
		clone.ResponseHeaderTimeout = h.BridgeResponseHeaderTimeout
		copy.Transport = clone
	}
	return copy
}

var bridgeRequestIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func isAllowedBridgeHTTPCode(code string) bool {
	if engine.IsBridgeExtractionFailure(code) || isDefiniteSessionOutputCode(code) {
		return true
	}
	switch code {
	case "bridge_busy", "bridge_inactive", "codex_model_unavailable", "codex_process_unavailable",
		"antigravity_process_unavailable", "pi_process_unavailable", "generation_not_configured", "generation_handoff_in_progress",
		"bridge_execution_failed", "codex_model_failed", "pi_model_failed", "antigravity_model_failed", "traex_model_failed", "traex_timeout",
		"codex_cancelled", "pi_cancelled", "antigravity_cancelled", "codex_cli_unavailable", "pi_cli_unavailable",
		"antigravity_cli_unavailable", "traex_cli_unavailable":
		return true
	}
	return false
}

type completionChoice struct {
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Content string `json:"content"`
		Refusal string `json:"refusal"`
	} `json:"message"`
}

type schemaError struct{ code string }

func (e *schemaError) Error() string { return e.code }

func loopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

func completionURL(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, ErrCompleterUnavailable
	}
	return u, nil
}

func localOllama(model, endpoint string) bool {
	u, err := completionURL(endpoint)
	if err != nil {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	return strings.HasPrefix(model, "ollama_chat/") && loopbackHost(u.Hostname()) &&
		u.RawQuery == "" && !u.ForceQuery && (u.EscapedPath() == "" || u.EscapedPath() == "/") && !strings.Contains(endpoint, "#")
}

func completeWireModel(provider, mode, model string) string {
	if provider != "ollama" && mode != "ollama" {
		return model
	}
	for _, prefix := range []string{"ollama_chat/", "ollama/"} {
		if rest, ok := strings.CutPrefix(model, prefix); ok {
			return rest
		}
	}
	return model
}

func probeWireModel(provider, model string) string {
	switch provider {
	case "ollama":
		return completeWireModel(provider, "", model)
	case "", "custom", "openai":
		return strings.TrimPrefix(model, "openai/")
	default:
		return strings.TrimPrefix(model, provider+"/")
	}
}

func (h HTTPCompleter) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	response, choice, err := h.complete(ctx, req)
	if err != nil {
		return response, err
	}
	if len(req.JSONSchema) > 0 && (choice.Message.Refusal != "" || choice.FinishReason == "length" || !json.Valid([]byte(response.Content))) {
		return CompletionResponse{}, &schemaError{"completion_schema_invalid"}
	}
	return response, nil
}

func (h HTTPCompleter) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, completionChoice, error) {
	var out CompletionResponse
	var choice completionChoice
	cfg := req.GenerationConfig
	endpoint, model, key := field(cfg, "endpoint"), field(cfg, "model"), field(cfg, "api_key")
	u, err := completionURL(endpoint)
	if err != nil || model == "" {
		return out, choice, ErrCompleterUnavailable
	}
	bridge := field(cfg, "mode") == "agent_bridge"
	if bridge && (!loopbackHost(u.Hostname()) || key == "") {
		return out, choice, ErrCompleterUnavailable
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	if !bridge && anthropicEndpoint(field(cfg, "provider"), u.Path) {
		return h.completeAnthropic(ctx, req, u, model, key)
	}
	if (field(cfg, "provider") == "ollama" || field(cfg, "mode") == "ollama") && u.Path == "" {
		u.Path = "/v1"
	}
	if !strings.HasSuffix(u.Path, "/chat/completions") {
		u.Path += "/chat/completions"
	}

	payload := map[string]any{"model": completeWireModel(field(cfg, "provider"), field(cfg, "mode"), model), "messages": req.Messages}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		payload["max_tokens"] = *req.MaxTokens
	}
	sessionSchema := usesSessionSchema(req)
	if len(req.JSONSchema) > 0 {
		schema := req.JSONSchema
		if !bridge && sessionSchema {
			schema = strictSessionSchema(schema)
		}
		payload["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": req.SchemaName, "strict": true, "schema": schema}}
	}
	res, start, err := h.sendCompletion(ctx, u, payload, key, bridge, false)
	if err != nil {
		return out, choice, err
	}
	body := res.Body
	defer body.Close()
	if res.StatusCode != http.StatusOK {
		var providerCode string
		if bridge || len(req.JSONSchema) > 0 {
			var rejected struct {
				Error struct{ Code, Param string }
			}
			data, readErr := readBodyWithIdleTimeout(ctx, body, 16384, h.IdleReadTimeout)
			if readErr != nil {
				return out, choice, readErr
			}
			if json.Unmarshal(data, &rejected) == nil {
				code := rejected.Error.Code
				providerCode = code
				if bridge {
					if len(req.JSONSchema) > 0 && isDefiniteSessionOutputCode(code) {
						path := res.Header.Get("X-Memlane-Output-Schema-Location")
						return out, choice, bridgeOutputError(code, path)
					}
					switch code {
					case "codex_schema_unsupported", "codex_response_format_unsupported", "pi_provider_schema_unsupported":
						return out, choice, &schemaError{"completion_schema_unsupported"}
					}
					if isAllowedBridgeHTTPCode(code) {
						var message string
						id := res.Header.Get("X-Memlane-Bridge-Request-Id")
						if engine.IsBridgeExtractionFailure(code) && bridgeRequestIDPattern.MatchString(id) {
							message = "bridge_request_id=" + id
						}
						return out, choice, &engine.EngineError{StatusCode: res.StatusCode, Code: code, Message: message}
					}
				}
				if len(req.JSONSchema) > 0 && (res.StatusCode == 400 || res.StatusCode == 422) {
					switch code {
					case "invalid_json_schema", "json_schema_unsupported", "response_format_unsupported":
						return out, choice, &schemaError{"completion_schema_unsupported"}
					case "unsupported_value", "unsupported_parameter":
						if rejected.Error.Param == "response_format" {
							return out, choice, &schemaError{"completion_schema_unsupported"}
						}
					}
				}
			}
		}
		if code, _ := engine.ExtractionCompletionClass(providerCode, res.StatusCode); sessionSchema && code != "" {
			return out, choice, &engine.EngineError{StatusCode: res.StatusCode, Code: code}
		}
		return out, choice, fmt.Errorf("completion HTTP status %d", res.StatusCode)
	}
	var reply struct {
		ID      string
		Model   string
		Choices []completionChoice
	}
	data, err := readBodyWithIdleTimeout(ctx, body, 4<<20, h.IdleReadTimeout)
	if err != nil {
		return out, choice, err
	}
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 {
		return out, choice, &schemaError{"completion_response_invalid"}
	}
	choice = reply.Choices[0]
	return CompletionResponse{Content: choice.Message.Content, Model: reply.Model, RequestID: reply.ID, LatencyMS: time.Since(start).Milliseconds()}, choice, nil
}

func configuredCompletion(s modelSnapshot, messages []CompletionMessage, name string, schema json.RawMessage) (CompletionRequest, error) {
	req := CompletionRequest{Messages: messages, SchemaName: name, JSONSchema: schema, GenerationConfig: s.config, ExpectedModelDigest: s.ModelDigest, OutputLanguage: s.OutputLanguage}
	if n, ok := s.config["temperature"]; ok && n != nil {
		v, err := strconv.ParseFloat(fmt.Sprint(n), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return req, engine.ErrInvalidArgument
		}
		req.Temperature = &v
	}
	for _, key := range []string{"max_output_tokens", "max_tokens", "max_completion_tokens"} {
		if n, ok := s.config[key]; ok && n != nil {
			v, err := strconv.Atoi(fmt.Sprint(n))
			if err != nil {
				return req, engine.ErrInvalidArgument
			}
			req.MaxTokens = &v
			break
		}
	}
	return req, nil
}

func (e *Engine) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	mode := field(req.GenerationConfig, "mode")
	if e.completer != nil && (mode == "agent_bridge" || mode == "") {
		return e.completer.Complete(ctx, req)
	}
	return e.httpCompleter.Complete(ctx, req)
}

func isInProcessEndpoint(endpoint string) bool {
	ep := strings.TrimSpace(endpoint)
	return ep == "" || strings.HasPrefix(ep, "inprocess://")
}

func (e *Engine) ProbeModel(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
	if req.GenerationMode == "agent_bridge" && isInProcessEndpoint(req.Environment["LLM_ENDPOINT"]) && e.completer != nil {
		return e.completer.Probe(ctx, req)
	}
	return e.httpCompleter.Probe(ctx, req)
}

func (h HTTPCompleter) Probe(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	env := req.Environment
	envModel, endpoint, provider := env["LLM_MODEL"], env["LLM_ENDPOINT"], env["LLM_PROVIDER"]
	wire := strings.TrimSpace(req.Model)
	if wire == "" {
		wire = probeWireModel(provider, envModel)
	}
	cfg := map[string]any{"mode": req.GenerationMode, "model": wire, "endpoint": endpoint, "api_key": env["LLM_API_KEY"], "provider": provider}
	for _, pair := range [][2]string{{"LLM_TEMPERATURE", "temperature"}, {"LLM_MAX_COMPLETION_TOKENS", "max_tokens"}} {
		if v := env[pair[0]]; v != "" {
			cfg[pair[1]] = v
		}
	}
	out := engine.ProbeResult{Status: "failed"}
	if _, ok := cfg["max_tokens"]; !ok && env["LLM_ARGS"] != "" {
		var args struct {
			MaxTokens *int `json:"max_tokens"`
		}
		if json.Unmarshal([]byte(env["LLM_ARGS"]), &args) != nil {
			out.ErrorCode = "invalid_generation_config"
			return out, nil
		}
		if args.MaxTokens != nil {
			cfg["max_tokens"] = *args.MaxTokens
		}
	}
	language := field(req.Runtime, "output_language")
	call, err := configuredCompletion(modelSnapshot{config: cfg, ModelRuntimeSnapshot: ModelRuntimeSnapshot{OutputLanguage: language}}, nil, "", nil)
	if err != nil {
		out.ErrorCode = "invalid_generation_config"
		return out, nil
	}
	if endpointURL, err := completionURL(endpoint); err == nil && req.GenerationMode != "agent_bridge" &&
		anthropicEndpoint(provider, endpointURL.Path) && (call.MaxTokens == nil || *call.MaxTokens < 0) {
		out.ErrorCode = "invalid_generation_config"
		return out, nil
	}
	if provider == "ollama" && !localOllama(envModel, endpoint) {
		out.ErrorCode = "ollama_native_schema_unconfirmed"
		return out, nil
	}
	run := func(prompt, name string, schema json.RawMessage) (CompletionResponse, completionChoice, error) {
		call.Messages = []CompletionMessage{{Role: "user", Content: prompt}}
		call.SchemaName, call.JSONSchema = name, schema
		out.AdapterCalls++
		return h.complete(ctx, call)
	}
	failed := func(code string, err error) (engine.ProbeResult, error) {
		out.ErrorCode = code
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return out, err
		}
		return out, nil
	}
	plain, choice, err := run("Reply with OK.", "", nil)
	if err != nil || strings.TrimSpace(plain.Content) == "" || choice.Message.Refusal != "" {
		return failed("probe_plain_failed", err)
	}
	out.PlainPassed = true

	if provider == "ollama" {
		var challenge [16]byte
		if _, err := rand.Read(challenge[:]); err != nil {
			return failed("ollama_native_schema_unconfirmed", err)
		}
		nonce := hex.EncodeToString(challenge[:])
		schema := fmt.Appendf(nil, `{"type":"object","properties":{"proof":{"type":"string","enum":[%q]},"absent":{"type":"null"}},"required":["proof","absent"],"additionalProperties":false}`, nonce)
		reply, choice, err := run("Return exactly the plain text MEMLANE-SCHEMA-CHECK.", "MemlaneNativeSchemaCheck", schema)
		var proof map[string]any
		if err != nil || choice.FinishReason != "stop" || choice.Message.Refusal != "" || json.Unmarshal([]byte(reply.Content), &proof) != nil || len(proof) != 2 || proof["proof"] != nonce || !hasNull(proof, "absent") {
			return failed("ollama_native_schema_unconfirmed", err)
		}
		out.Details = map[string]any{"native_schema_evidence": map[string]any{"contract": "ollama-native-nonce-v1", "status": "verified", "model": envModel, "endpoint_sha256": contentHash(endpoint)}}
	} else {
		reply, choice, err := run("Return ok=true and a short summary confirming the schema check.", "MemlaneSchemaCheck", probeSchema)
		if err != nil || choice.Message.Refusal != "" || !validProbeSummary(reply.Content) {
			return failed("probe_schema_failed", err)
		}
	}
	out.SchemaPassed = true
	out.StructuredMode = "native_json_schema"
	prompt := "Extract the durable decision as a short summary. Set ok=true. User: Which port is reserved? Assistant: Use port 8743 for the local catalog."
	if language != "" {
		prompt += " Write the summary in " + language + "."
	}
	reply, choice, err := run(prompt, "MemlaneQualityCheck", probeSchema)
	if err != nil || choice.Message.Refusal != "" || !validProbeSummary(reply.Content) || !validProbeQuality(reply.Content, language) {
		return failed("probe_quality_failed", err)
	}
	out.QualityPassed = true
	out.Status = "passed"
	return out, nil
}

var probeSchema = json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"},"summary":{"type":"string"}},"required":["ok","summary"],"additionalProperties":false}`)

func hasNull(m map[string]any, key string) bool {
	v, ok := m[key]
	return ok && v == nil
}

func validProbeSummary(raw string) bool {
	var result map[string]any
	if json.Unmarshal([]byte(raw), &result) != nil || len(result) != 2 || result["ok"] != true {
		return false
	}
	summary, _ := result["summary"].(string)
	return strings.TrimSpace(summary) != ""
}

func validProbeQuality(raw, language string) bool {
	var result struct{ Summary string }
	if json.Unmarshal([]byte(raw), &result) != nil {
		return false
	}
	summary := strings.ToLower(result.Summary)
	if !strings.Contains(summary, "8743") || strings.Contains(summary, "set ok=true") ||
		strings.Contains(summary, "extract the durable decision") {
		return false
	}
	switch language := strings.ToLower(strings.TrimSpace(language)); {
	case strings.HasPrefix(language, "zh"), strings.Contains(language, "中文"), language == "chinese":
		return hasHan(summary)
	case language == "en", strings.HasPrefix(language, "en-"), language == "english":
		return !hasHan(summary) && strings.Contains(summary, "port") && strings.Contains(summary, "catalog")
	}
	return true
}

func usesSessionSchema(req CompletionRequest) bool {
	return req.SchemaName == "CodingDistillAndGraph" || req.SchemaName == "CodingDistillOnly" || bytes.Equal(req.JSONSchema, sessionGraphSchema)
}

func (h HTTPCompleter) sendCompletion(ctx context.Context, u *url.URL, payload map[string]any, key string, bridge, anthropic bool) (*http.Response, time.Time, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, time.Time{}, err
	}
	callCtx, cancel := context.WithCancel(ctx)
	call, err := http.NewRequestWithContext(callCtx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		cancel()
		return nil, time.Time{}, ErrCompleterUnavailable
	}
	call.Header.Set("Content-Type", "application/json")
	if anthropic {
		call.Header.Set("anthropic-version", "2023-06-01")
		if key != "" {
			call.Header.Set("x-api-key", key)
		}
	} else if key != "" {
		call.Header.Set("Authorization", "Bearer "+key)
	}
	client := h.completionClient(bridge)
	// Keep the verified destination and its credentials bound to this request.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	res, err := client.Do(call)
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, start, ctx.Err()
		}
		return nil, start, ErrCompleterUnavailable
	}
	body := res.Body
	res.Body = completionBody{Reader: body, close: sync.OnceValue(func() error {
		// Cancel before Close, which can wait for an in-flight read.
		cancel()
		return body.Close()
	})}
	return res, start, nil
}
