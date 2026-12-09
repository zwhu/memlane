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
	"log"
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

type completionChoice struct {
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Content string `json:"content"`
		Refusal string `json:"refusal"`
	} `json:"message"`
}

type schemaError struct{ code string }

func (e *schemaError) Error() string { return e.code }
func (e *schemaError) FaultClass() engine.FaultClass {
	return engine.ClassifyCompletionFault(e.code, 0, nil)
}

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
	return h.provider(req.GenerationConfig).Complete(ctx, req)
}

func (p httpCompletionProvider) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	response, choice, err := p.complete(ctx, req)
	if err != nil {
		return response, err
	}
	if len(req.JSONSchema) > 0 && (choice.Message.Refusal != "" || choice.FinishReason == "length" || !json.Valid([]byte(response.Content))) {
		if choice.Message.Refusal == "" && choice.FinishReason != "length" && !json.Valid([]byte(response.Content)) {
			return CompletionResponse{}, bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
		}
		return CompletionResponse{}, &schemaError{"completion_schema_invalid"}
	}
	return response, nil
}

// OpenAIPayload builds the wire request shared by HTTP and in-process bridges.
func (req CompletionRequest) OpenAIPayload(model string, schema json.RawMessage) map[string]any {
	payload := map[string]any{"model": model, "messages": req.Messages}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		payload["max_tokens"] = *req.MaxTokens
	}
	if len(schema) > 0 {
		payload["response_format"] = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": req.SchemaName, "strict": true, "schema": schema},
		}
	}
	return payload
}

func (p httpCompletionProvider) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, completionChoice, error) {
	var out CompletionResponse
	var choice completionChoice
	cfg := req.GenerationConfig
	endpoint, model, key := field(cfg, "endpoint"), field(cfg, "model"), field(cfg, "api_key")
	u, err := completionURL(endpoint)
	if err != nil || model == "" {
		return out, choice, ErrCompleterUnavailable
	}
	viaBridge := p.bridge
	if viaBridge && (!loopbackHost(u.Hostname()) || key == "") {
		return out, choice, ErrCompleterUnavailable
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	if caps := p.Capabilities(); caps.RequiresMaxTokens && (req.MaxTokens == nil || *req.MaxTokens < 0) {
		return out, choice, &engine.EngineError{Code: "invalid_generation_config"}
	}
	if p.anthropic {
		return p.http.completeAnthropic(ctx, req, u, model, key)
	}
	if (field(cfg, "provider") == "ollama" || field(cfg, "mode") == "ollama") && u.Path == "" {
		u.Path = "/v1"
	}
	if !strings.HasSuffix(u.Path, "/chat/completions") {
		u.Path += "/chat/completions"
	}

	schema := req.JSONSchema
	sessionSchema := usesSessionSchema(req)
	if p.Capabilities().StrictSessionSchema && sessionSchema && len(schema) > 0 {
		schema = strictSessionSchema(schema)
	}
	payload := req.OpenAIPayload(completeWireModel(field(cfg, "provider"), field(cfg, "mode"), model), schema)
	res, start, err := p.http.sendCompletion(ctx, u, payload, key, viaBridge, false)
	if err != nil {
		return out, choice, err
	}
	body := res.Body
	defer body.Close()
	if res.StatusCode != http.StatusOK {
		return out, choice, p.http.openAIError(ctx, res, viaBridge, len(req.JSONSchema) > 0, sessionSchema)
	}
	var reply struct {
		ID      string
		Model   string
		Choices []completionChoice
		Usage   *httpCompletionUsage `json:"usage"`
	}
	data, err := readBodyWithIdleTimeout(ctx, body, 4<<20, p.http.IdleReadTimeout)
	if err != nil {
		return out, choice, err
	}
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 {
		return out, choice, &schemaError{"completion_response_invalid"}
	}
	latencyMS := time.Since(start).Milliseconds()
	if !viaBridge && reply.Usage != nil {
		logHTTPCompletionUsage(completeWireModel(field(cfg, "provider"), field(cfg, "mode"), model), req.SchemaName, latencyMS, reply.Usage)
	}
	choice = reply.Choices[0]
	return CompletionResponse{Content: choice.Message.Content, Model: reply.Model, RequestID: reply.ID, LatencyMS: latencyMS}, choice, nil
}

type httpCompletionUsage struct {
	PromptTokens          *int64 `json:"prompt_tokens"`
	CompletionTokens      *int64 `json:"completion_tokens"`
	TotalTokens           *int64 `json:"total_tokens"`
	PromptCacheHitTokens  *int64 `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens *int64 `json:"prompt_cache_miss_tokens"`
	PromptTokensDetails   *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func safeHTTPUsageCount(v *int64) (int64, string, bool) {
	if v == nil || *v < 0 {
		return 0, "unknown", false
	}
	return *v, strconv.FormatInt(*v, 10), true
}

func safeHTTPSchemaLabel(name string) string {
	switch name {
	case "":
		return "text"
	case "CodingDistill", "DocumentDistill", "LessonAdjudication",
		"MemlaneSchemaCheck", "MemlaneNativeSchemaCheck", "MemlaneQualityCheck":
		return name
	default:
		return "unknown"
	}
}

func logHTTPCompletionUsage(model, schemaName string, latencyMS int64, u *httpCompletionUsage) {
	promptVal, promptStr, hasPrompt := safeHTTPUsageCount(u.PromptTokens)
	cachePtr := u.PromptCacheHitTokens
	if cachePtr == nil && u.PromptTokensDetails != nil {
		cachePtr = u.PromptTokensDetails.CachedTokens
	}
	cacheVal, cacheStr, hasCache := safeHTTPUsageCount(cachePtr)
	_, outputStr, _ := safeHTTPUsageCount(u.CompletionTokens)
	_, totalStr, _ := safeHTTPUsageCount(u.TotalTokens)
	var reasoningPtr *int64
	if u.CompletionTokensDetails != nil {
		reasoningPtr = u.CompletionTokensDetails.ReasoningTokens
	}
	_, reasoningStr, _ := safeHTTPUsageCount(reasoningPtr)

	inputStr := "unknown"
	if _, missStr, hasMiss := safeHTTPUsageCount(u.PromptCacheMissTokens); hasMiss {
		inputStr = missStr
	} else if hasPrompt && hasCache && promptVal >= cacheVal {
		inputStr = strconv.FormatInt(promptVal-cacheVal, 10)
	}
	hitPct := "unknown"
	if hasPrompt && hasCache {
		if promptVal == 0 {
			hitPct = "0.0%"
		} else {
			hitPct = fmt.Sprintf("%.1f%%", float64(cacheVal)*100/float64(promptVal))
		}
	}
	log.Printf("completion http model=%s schema=%s latency_ms=%d input_tokens=%s cache_read_tokens=%s prompt_tokens=%s cache_hit_pct=%s output_tokens=%s reasoning_tokens=%s total_tokens=%s",
		model, safeHTTPSchemaLabel(schemaName), latencyMS, inputStr, cacheStr, promptStr, hitPct, outputStr, reasoningStr, totalStr)
}

func (h HTTPCompleter) openAIError(ctx context.Context, res *http.Response, viaBridge, structured, session bool) error {
	status := res.StatusCode
	var rejected struct{ Code, Param string }
	if viaBridge || structured {
		if err := readCompletionError(ctx, res, h.IdleReadTimeout, &rejected); err != nil {
			return err
		}
	}
	code := rejected.Code
	if viaBridge && engine.IsBridgeHTTPDiagnosticCode(code) {
		switch {
		case structured && isDefiniteSessionOutputCode(code):
			return bridgeOutputDetailError(
				code,
				res.Header.Get("X-Memlane-Output-Schema-Location"),
				res.Header.Get("X-Memlane-Output-Schema-Reason"),
				res.Header.Get("X-Memlane-Output-Schema-Expected"),
			)
		case engine.ClassifyCompletionFault(code, status, nil) == engine.FaultSchemaUnsupported:
			return &schemaError{"completion_schema_unsupported"}
		default:
			failure := &engine.EngineError{StatusCode: status, Code: code}
			if id := res.Header.Get("X-Memlane-Bridge-Request-Id"); engine.IsBridgeExtractionFailure(code) && bridgeRequestIDPattern.MatchString(id) {
				failure.Message = "bridge_request_id=" + id
			}
			return failure
		}
	}
	if structured && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
		switch code {
		case "invalid_json_schema", "json_schema_unsupported", "response_format_unsupported":
			return &schemaError{"completion_schema_unsupported"}
		case "unsupported_value", "unsupported_parameter":
			if rejected.Param == "response_format" {
				return &schemaError{"completion_schema_unsupported"}
			}
		}
	}
	if class, _ := engine.ExtractionCompletionClass(code, status); session && class != "" {
		return &engine.EngineError{StatusCode: status, Code: class}
	}
	return completionHTTPStatusError{status: status}
}

type completionHTTPStatusError struct{ status int }

func (e completionHTTPStatusError) Error() string {
	return fmt.Sprintf("completion HTTP status %d", e.status)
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

func (e *Engine) completionProvider(cfg map[string]any) CompletionProvider {
	mode := field(cfg, "mode")
	if e.completer != nil && (mode == "agent_bridge" || mode == "") {
		if provider, ok := e.completer.(CompletionProvider); ok {
			return provider
		}
		return bridgeCompletionProvider{e.completer}
	}
	return e.httpCompleter.provider(cfg)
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

// ProbeCallOutput holds one step response for RunThreeStageProbe.
type ProbeCallOutput struct {
	Content      string
	FinishReason string
	Refusal      string
}

// ParseProbeParams parses optional temperature and max_tokens from probe env.
func ParseProbeParams(env map[string]string) (*float64, *int, error) {
	var temp *float64
	if raw := env["LLM_TEMPERATURE"]; raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, nil, engine.ErrInvalidArgument
		}
		temp = &v
	}
	var maxTokens *int
	if raw := env["LLM_MAX_COMPLETION_TOKENS"]; raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return nil, nil, engine.ErrInvalidArgument
		}
		maxTokens = &v
	} else if raw := env["LLM_ARGS"]; raw != "" {
		var args struct {
			MaxTokens *int `json:"max_tokens"`
		}
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return nil, nil, engine.ErrInvalidArgument
		}
		maxTokens = args.MaxTokens
	}
	return temp, maxTokens, nil
}

// RunThreeStageProbe executes the shared Plain -> Schema -> Quality model probe
// across both HTTP and in-process agent bridge transports.
func RunThreeStageProbe(
	ctx context.Context,
	req engine.ProbeRequest,
	provider, envModel, endpoint string,
	call func(prompt, schemaName string, schema json.RawMessage) (ProbeCallOutput, error),
	onFailure func(context.Context, engine.ProbeResult, error) (engine.ProbeResult, error),
) (engine.ProbeResult, error) {
	out := engine.ProbeResult{Status: "failed"}
	fail := func(phase, code string, err error) (engine.ProbeResult, error) {
		out.ErrorCode = code
		if phase != "" {
			if out.Details == nil {
				out.Details = map[string]any{}
			}
			out.Details["failed_phase"] = phase
		}
		if onFailure != nil {
			return onFailure(ctx, out, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return out, err
		}
		return out, nil
	}
	invoke := func(prompt, name string, schema json.RawMessage) (ProbeCallOutput, error) {
		out.AdapterCalls++
		return call(prompt, name, schema)
	}

	plain, err := invoke("Reply with OK.", "", nil)
	if err != nil || strings.TrimSpace(plain.Content) == "" || plain.Refusal != "" {
		return fail("plain", "probe_plain_failed", err)
	}
	out.PlainPassed = true

	if provider == "ollama" {
		var challenge [16]byte
		if _, err := rand.Read(challenge[:]); err != nil {
			return fail("schema", "ollama_native_schema_unconfirmed", err)
		}
		nonce := hex.EncodeToString(challenge[:])
		schema := fmt.Appendf(nil, `{"type":"object","properties":{"proof":{"type":"string","enum":[%q]},"absent":{"type":"null"}},"required":["proof","absent"],"additionalProperties":false}`, nonce)
		reply, err := invoke("Return exactly the plain text MEMLANE-SCHEMA-CHECK.", "MemlaneNativeSchemaCheck", schema)
		var proof map[string]any
		if err != nil || reply.FinishReason != "stop" || reply.Refusal != "" || json.Unmarshal([]byte(reply.Content), &proof) != nil || len(proof) != 2 || proof["proof"] != nonce || !hasNull(proof, "absent") {
			return fail("schema", "ollama_native_schema_unconfirmed", err)
		}
		out.Details = map[string]any{"native_schema_evidence": map[string]any{"contract": "ollama-native-nonce-v1", "status": "verified", "model": envModel, "endpoint_sha256": contentHash(endpoint)}}
	} else {
		reply, err := invoke("Return ok=true and a short summary confirming the schema check.", "MemlaneSchemaCheck", probeSchema)
		if err != nil || reply.Refusal != "" || !validProbeSummary(reply.Content) {
			return fail("schema", "probe_schema_failed", err)
		}
	}
	out.SchemaPassed = true
	out.StructuredMode = "native_json_schema"

	language := field(req.Runtime, "output_language")
	reply, err := invoke(ProbeQualityPrompt(language), "MemlaneQualityCheck", probeSchema)
	if err != nil || reply.Refusal != "" || !validProbeSummary(reply.Content) || !validProbeQuality(reply.Content, language) {
		return fail("quality", "probe_quality_failed", err)
	}
	out.QualityPassed = true
	out.Status = "passed"
	return out, nil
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
	temp, maxTokens, err := ParseProbeParams(env)
	if err != nil {
		return engine.ProbeResult{Status: "failed", ErrorCode: "invalid_generation_config"}, nil
	}
	cfg := map[string]any{"mode": req.GenerationMode, "model": wire, "endpoint": endpoint, "api_key": env["LLM_API_KEY"], "provider": provider}
	completion := h.provider(cfg)
	if completion.Capabilities().RequiresMaxTokens && (maxTokens == nil || *maxTokens < 0) {
		return engine.ProbeResult{Status: "failed", ErrorCode: "invalid_generation_config"}, nil
	}
	if provider == "ollama" && !localOllama(envModel, endpoint) {
		return engine.ProbeResult{Status: "failed", ErrorCode: "ollama_native_schema_unconfirmed"}, nil
	}
	call := CompletionRequest{
		GenerationConfig: cfg,
		Temperature:      temp,
		MaxTokens:        maxTokens,
		OutputLanguage:   field(req.Runtime, "output_language"),
	}
	return RunThreeStageProbe(ctx, req, provider, envModel, endpoint,
		func(prompt, name string, schema json.RawMessage) (ProbeCallOutput, error) {
			call.Messages = []CompletionMessage{{Role: "user", Content: prompt}}
			call.SchemaName, call.JSONSchema = name, schema
			res, choice, err := completion.complete(ctx, call)
			return ProbeCallOutput{Content: res.Content, FinishReason: choice.FinishReason, Refusal: choice.Message.Refusal}, err
		}, httpProbeFailure)
}

func httpProbeFailure(ctx context.Context, out engine.ProbeResult, err error) (engine.ProbeResult, error) {
	if err == nil {
		return out, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return out, err
	}
	ensureDetails := func() map[string]any {
		if out.Details == nil {
			out.Details = map[string]any{}
		}
		return out.Details
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		if engErr.StatusCode >= 100 && engErr.StatusCode <= 599 {
			ensureDetails()["http_status"] = engErr.StatusCode
		}
		switch {
		case engine.IsBridgeHTTPDiagnosticCode(engErr.Code):
			out.ErrorCode = engErr.Code
			ensureDetails()["bridge_error_code"] = engErr.Code
		case engErr.Code == "invalid_generation_config":
			out.ErrorCode = engErr.Code
		case engErr.StatusCode >= 400:
			if mapped := probeHTTPStatusCode(engErr.StatusCode); mapped != "" {
				out.ErrorCode = mapped
			}
		}
		return out, ctx.Err()
	}
	var statusErr completionHTTPStatusError
	if errors.As(err, &statusErr) {
		if statusErr.status >= 100 && statusErr.status <= 599 {
			ensureDetails()["http_status"] = statusErr.status
		}
		if mapped := probeHTTPStatusCode(statusErr.status); mapped != "" {
			out.ErrorCode = mapped
		}
		return out, ctx.Err()
	}
	var schErr *schemaError
	if errors.As(err, &schErr) && schErr != nil {
		switch schErr.code {
		case "completion_schema_unsupported":
			out.ErrorCode = "structured_output_unsupported"
		case "completion_output_limit":
			out.ErrorCode = "completion_truncated"
		default:
			out.ErrorCode = "schema_validation_failed"
		}
		return out, ctx.Err()
	}
	if errors.Is(err, ErrCompleterUnavailable) {
		out.ErrorCode = "provider_connection_unconfirmed"
	}
	return out, ctx.Err()
}

func probeHTTPStatusCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_failed"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusPaymentRequired:
		return "payment_required"
	case http.StatusNotFound:
		return "provider_endpoint_or_model_not_found"
	case http.StatusTooManyRequests:
		return "rate_or_quota_limit"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "provider_bad_request"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "provider_timeout"
	case http.StatusBadGateway, http.StatusServiceUnavailable, 529:
		return "provider_unavailable"
	default:
		if status >= 300 && status < 400 {
			return "provider_redirect_rejected"
		}
		return ""
	}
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
	return ProbeQuality(result.Summary, language)
}

// ProbeQuality checks the durable decision in the shared model probe.
func ProbeQuality(summary, language string) bool {
	summary = strings.ToLower(summary)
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

// ProbeQualityPrompt supplies the same evidence to both completion transports.
func ProbeQualityPrompt(language string) string {
	prompt := "Extract the durable decision as a short summary. Set ok=true. User: Which port is reserved? Assistant: Use port 8743 for the local catalog."
	if language != "" {
		prompt += " Write the summary in " + language + "."
	}
	return prompt
}

func usesSessionSchema(req CompletionRequest) bool {
	return req.SchemaName == "CodingDistill" ||
		req.SchemaName == "DocumentDistill" ||
		req.SchemaName == "LessonAdjudication"
}

func readCompletionError[T any](ctx context.Context, res *http.Response, idle time.Duration, target *T) error {
	data, err := readBodyWithIdleTimeout(ctx, res.Body, 16<<10, idle)
	if err != nil {
		return err
	}
	var response struct{ Error T }
	if json.Unmarshal(data, &response) == nil {
		*target = response.Error
	}
	return nil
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
