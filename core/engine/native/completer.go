package native

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/llm"
)

// HTTPCompleter adapts kit/llm.Client to the native engine Completer contract.
type HTTPCompleter struct {
	Client                      *http.Client
	IdleReadTimeout             time.Duration
	BridgeResponseHeaderTimeout time.Duration
}

var _ Completer = HTTPCompleter{}

// NewHTTPCompleter returns a standalone completer with the default HTTP client.
func NewHTTPCompleter() HTTPCompleter {
	return HTTPCompleter{Client: llm.DefaultHTTPClient()}
}

func (h HTTPCompleter) llmClient() llm.Client {
	return llm.Client{
		HTTP:                  h.Client,
		IdleReadTimeout:       h.IdleReadTimeout,
		ExtendedHeaderTimeout: h.BridgeResponseHeaderTimeout,
	}
}

var bridgeRequestIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

type completionChoice struct {
	FinishReason string
	Refusal      string
}

type schemaError struct{ code string }

func (e *schemaError) Error() string          { return e.code }
func (e *schemaError) DiagnosticCode() string { return e.code }
func (e *schemaError) FaultClass() engine.FaultClass {
	return engine.ClassifyCompletionFault(e.code, 0, nil)
}

func probeWireModel(provider, model string) string {
	switch provider {
	case "ollama":
		return llm.NormalizeWireModel(provider, "", model)
	case "", "custom", "openai":
		return strings.TrimPrefix(model, "openai/")
	default:
		return strings.TrimPrefix(model, provider+"/")
	}
}

func toLLMMessages(messages []CompletionMessage) []llm.Message {
	out := make([]llm.Message, len(messages))
	for i, m := range messages {
		out[i] = llm.Message{Role: m.Role, Content: m.Content}
	}
	return out
}

func (h HTTPCompleter) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	return h.provider(req.GenerationConfig).Complete(ctx, req)
}

func (p httpCompletionProvider) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	response, choice, err := p.complete(ctx, req)
	if err != nil {
		return response, err
	}
	if len(req.JSONSchema) > 0 && (choice.Refusal != "" || choice.FinishReason == "length" || !json.Valid([]byte(response.Content))) {
		if choice.Refusal == "" && choice.FinishReason != "length" && !json.Valid([]byte(response.Content)) {
			return CompletionResponse{}, bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
		}
		return CompletionResponse{}, &schemaError{"completion_schema_invalid"}
	}
	return response, nil
}

// OpenAIPayload builds the wire request shared by HTTP and in-process bridges.
func (req CompletionRequest) OpenAIPayload(model string, schema json.RawMessage) map[string]any {
	return llm.OpenAIPayload(model, toLLMMessages(req.Messages), req.Temperature, req.MaxTokens, req.SchemaName, schema)
}

func (p httpCompletionProvider) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, completionChoice, error) {
	var out CompletionResponse
	var choice completionChoice
	cfg := req.GenerationConfig
	endpoint, model, key := field(cfg, "endpoint"), field(cfg, "model"), field(cfg, "api_key")
	provider, mode := field(cfg, "provider"), field(cfg, "mode")
	if _, err := llm.ParseEndpointURL(endpoint); err != nil || model == "" {
		return out, choice, ErrCompleterUnavailable
	}
	if caps := p.Capabilities(); caps.RequiresMaxTokens && (req.MaxTokens == nil || *req.MaxTokens < 0) {
		return out, choice, &engine.EngineError{Code: "invalid_generation_config"}
	}
	schema := req.JSONSchema
	sessionSchema := usesSessionSchema(req)
	if p.Capabilities().StrictSessionSchema && sessionSchema && len(schema) > 0 {
		schema = strictSessionSchema(schema)
	}
	res, err := p.http.llmClient().Complete(ctx, llm.Request{
		Endpoint:           endpoint,
		Provider:           provider,
		Mode:               mode,
		Model:              model,
		APIKey:             key,
		Messages:           toLLMMessages(req.Messages),
		Temperature:        req.Temperature,
		MaxTokens:          req.MaxTokens,
		SchemaName:         req.SchemaName,
		JSONSchema:         schema,
		ExtendedTimeout:    p.bridge,
		RequireLoopbackKey: p.bridge,
		ReadErrorBody:      p.bridge,
	})
	if err != nil {
		return out, choice, p.mapWireError(err, len(req.JSONSchema) > 0, sessionSchema)
	}
	if !p.bridge && res.Usage != nil {
		logHTTPCompletionUsage(llm.NormalizeWireModel(provider, mode, model), req.SchemaName, res.LatencyMS, res.Usage)
	}
	choice = completionChoice{FinishReason: res.FinishReason, Refusal: res.Refusal}
	return CompletionResponse{
		Content:   res.Content,
		Model:     res.Model,
		RequestID: res.RequestID,
		LatencyMS: res.LatencyMS,
	}, choice, nil
}

func (p httpCompletionProvider) mapWireError(err error, structured, session bool) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var wireErr *llm.WireError
	if !errors.As(err, &wireErr) || wireErr == nil {
		if errors.Is(err, llm.ErrUnavailable) {
			return fmt.Errorf("%w: %v", ErrCompleterUnavailable, err)
		}
		return err
	}
	switch wireErr.Kind {
	case llm.ErrKindUnavailable:
		if strings.Contains(wireErr.Error(), "idle timeout") {
			return fmt.Errorf("%w: response body idle timeout", ErrCompleterUnavailable)
		}
		return ErrCompleterUnavailable
	case llm.ErrKindInvalidArgument:
		if wireErr.Code == "invalid_generation_config" {
			return &engine.EngineError{Code: wireErr.Code}
		}
		return engine.ErrInvalidArgument
	case llm.ErrKindOutputLimit, llm.ErrKindSchemaInvalid, llm.ErrKindInvalidResponse:
		return &schemaError{wireErr.Code}
	case llm.ErrKindHTTPStatus:
		if p.anthropic {
			return mapAnthropicHTTPError(wireErr)
		}
		return mapOpenAIHTTPError(wireErr, p.bridge, structured, session)
	default:
		return err
	}
}

func mapAnthropicHTTPError(wireErr *llm.WireError) error {
	status := wireErr.StatusCode
	code, _ := engine.ExtractionCompletionClass("", status)
	if code == "" {
		switch status {
		case http.StatusBadRequest:
			code = "invalid_request"
			message := strings.ToLower(wireErr.Message)
			if wireErr.Type == "context_length_exceeded" || strings.Contains(message, "prompt is too long") ||
				strings.Contains(message, "context window") {
				code = "completion_input_limit"
			}
		case http.StatusRequestEntityTooLarge:
			code = "completion_input_limit"
		case 529:
			code = "503"
		default:
			code = "completion_http_error"
		}
	}
	return &engine.EngineError{StatusCode: status, Code: code}
}

func mapOpenAIHTTPError(wireErr *llm.WireError, viaBridge, structured, session bool) error {
	status, code := wireErr.StatusCode, wireErr.Code
	if viaBridge && engine.IsBridgeHTTPDiagnosticCode(code) {
		switch {
		case structured && isDefiniteSessionOutputCode(code):
			return bridgeOutputDetailError(
				code,
				wireErr.Headers.Get("X-Memlane-Output-Schema-Location"),
				wireErr.Headers.Get("X-Memlane-Output-Schema-Reason"),
				wireErr.Headers.Get("X-Memlane-Output-Schema-Expected"),
			)
		case engine.ClassifyCompletionFault(code, status, nil) == engine.FaultSchemaUnsupported:
			return &schemaError{"completion_schema_unsupported"}
		default:
			failure := &engine.EngineError{StatusCode: status, Code: code}
			if id := wireErr.Headers.Get("X-Memlane-Bridge-Request-Id"); engine.IsBridgeExtractionFailure(code) && bridgeRequestIDPattern.MatchString(id) {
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
			if wireErr.Param == "response_format" {
				return &schemaError{"completion_schema_unsupported"}
			}
		}
	}
	if class, _ := engine.ExtractionCompletionClass(code, status); session && class != "" {
		return &engine.EngineError{StatusCode: status, Code: class}
	}
	return completionHTTPStatusError{status: status}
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

func logHTTPCompletionUsage(model, schemaName string, latencyMS int64, u *llm.Usage) {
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
	if provider == "ollama" && !llm.IsLocalOllama(envModel, endpoint) {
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
			return ProbeCallOutput{Content: res.Content, FinishReason: choice.FinishReason, Refusal: choice.Refusal}, err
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
