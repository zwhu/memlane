package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func nativeEmbedding(cfg *runtimeEmbeddingConfig) (native.EmbeddingConfig, error) {
	if cfg == nil {
		return native.EmbeddingConfig{}, nil
	}
	if cfg.APIKeyFile != "" {
		if _, err := hooks.ReadPrivateKey(cfg.APIKeyFile); err != nil {
			return native.EmbeddingConfig{}, fmt.Errorf("embedding.api_key_file: %w", err)
		}
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return native.EmbeddingConfig{}, nil
	}
	return native.EmbeddingConfig{
		Provider: cfg.Provider, BaseURL: cfg.BaseURL, Model: cfg.Model,
		APIKeyFile: cfg.APIKeyFile, Dims: cfg.Dims, MRLSupported: cfg.MRLSupported,
		Timeout: time.Duration(cfg.TimeoutMS) * time.Millisecond,
	}, nil
}

type bridgeCompleter struct {
	executor interface {
		Execute(context.Context, completion.ExecuteRequest) (completion.ExecuteResult, error)
		ExecuteWithProfile(context.Context, *completion.ActiveProfile, completion.ExecuteRequest) (completion.ExecuteResult, error)
	}
	discovery agents.DiscoveryOptions
}

var _ native.Completer = bridgeCompleter{}

func bridgeCompletionRequest(model string, req native.CompletionRequest) (completion.ExecuteRequest, error) {
	payload := map[string]any{"model": model, "messages": req.Messages}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		payload["max_tokens"] = *req.MaxTokens
	}
	if len(req.JSONSchema) > 0 {
		payload["response_format"] = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": req.SchemaName, "strict": true, "schema": req.JSONSchema},
		}
	}
	raw, err := json.Marshal(payload)
	return completion.ExecuteRequest{RawBody: raw}, err
}

func (b bridgeCompleter) Complete(ctx context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	mode, _ := req.GenerationConfig["mode"].(string)
	endpoint, _ := req.GenerationConfig["endpoint"].(string)
	if mode != "" && mode != "agent_bridge" || mode == "agent_bridge" && isBridgeHTTPEndpoint(endpoint) {
		return native.NewHTTPCompleter().Complete(ctx, req)
	}
	model, _ := req.GenerationConfig["model"].(string)
	call, err := bridgeCompletionRequest(model, req)
	if err != nil {
		return native.CompletionResponse{}, err
	}
	res, err := b.executor.Execute(ctx, call)
	if err != nil {
		return native.CompletionResponse{}, err
	}
	return native.CompletionResponse{
		Content: res.Content, Model: res.Model, RequestID: res.RequestID,
		ModelDigest: req.ExpectedModelDigest, LatencyMS: res.TotalDur.Milliseconds(),
	}, nil
}

func isBridgeHTTPEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func (b bridgeCompleter) Probe(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
	endpoint := strings.TrimSpace(req.Environment["LLM_ENDPOINT"])
	if req.GenerationMode != "agent_bridge" || isBridgeHTTPEndpoint(endpoint) {
		return native.NewHTTPCompleter().Probe(ctx, req)
	}
	if endpoint != "" && !strings.HasPrefix(endpoint, "inprocess://") {
		return engine.ProbeResult{Status: "failed", ErrorCode: "probe_plain_failed"}, nil
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	env := req.Environment
	wireProvider := env["LLM_PROVIDER"]
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimPrefix(env["LLM_MODEL"], wireProvider+"/")
		if wireProvider == "ollama" {
			model = strings.TrimPrefix(model, "ollama_chat/")
		}
	}
	// Gateway labels the bridge wire protocol openai. The executor checks
	// the host provider against the agent's defaults.
	provider := strings.TrimSpace(req.BridgeProvider)
	if provider == "" && wireProvider != "openai" {
		provider = wireProvider
	}
	candidate := gateway.AgentCompletionProfile(domain.GenerationProfile{
		Mode: req.GenerationMode, BridgeKind: req.BackendKind, BridgeProvider: provider,
		Model: model, AgentModelMode: req.AgentModelMode, ReasoningEffort: req.ReasoningEffort,
		Digest: req.SelectionDigest, MaxConcurrentRequests: &req.MaxConcurrentRequests,
	}, b.discovery, false)

	out := engine.ProbeResult{Status: "failed", ErrorCode: "invalid_generation_config"}
	var call native.CompletionRequest
	if raw := env["LLM_TEMPERATURE"]; raw != "" {
		temp, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return out, nil
		}
		call.Temperature = &temp
	}
	if raw := env["LLM_MAX_COMPLETION_TOKENS"]; raw != "" {
		tokens, err := strconv.Atoi(raw)
		if err != nil {
			return out, nil
		}
		call.MaxTokens = &tokens
	} else if raw := env["LLM_ARGS"]; raw != "" {
		var args struct {
			MaxTokens *int `json:"max_tokens"`
		}
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return out, nil
		}
		call.MaxTokens = args.MaxTokens
	}
	run := func(prompt, schema string) (string, error) {
		call.Messages = []native.CompletionMessage{{Role: "user", Content: prompt}}
		call.SchemaName = schema
		if schema != "" {
			call.JSONSchema = json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"},"summary":{"type":"string"}},"required":["ok","summary"],"additionalProperties":false}`)
		}
		input, err := bridgeCompletionRequest(model, call)
		if err != nil {
			return "", err
		}
		out.AdapterCalls++
		res, err := b.executor.ExecuteWithProfile(ctx, candidate, input)
		return res.Content, err
	}

	out.ErrorCode = "probe_plain_failed"
	plain, err := run("Reply with OK.", "")
	if err != nil || strings.TrimSpace(plain) == "" {
		return probeStageFailure(ctx, out, err)
	}
	out.PlainPassed = true

	out.ErrorCode = "probe_schema_failed"
	schema, err := run("Return ok=true and a short summary confirming the schema check.", "MemlaneSchemaCheck")
	if err != nil || bridgeProbeSummary(schema) == "" {
		return probeStageFailure(ctx, out, err)
	}
	out.SchemaPassed = true
	out.StructuredMode = "native_json_schema"

	language, _ := req.Runtime["output_language"].(string)
	prompt := "Extract the durable decision as a short summary. Set ok=true. User: Which port is reserved? Assistant: Use port 8743 for the local catalog."
	if language != "" {
		prompt += " Write the summary in " + language + "."
	}
	out.ErrorCode = "probe_quality_failed"
	quality, err := run(prompt, "MemlaneQualityCheck")
	if err != nil || !bridgeProbeQuality(bridgeProbeSummary(quality), language) {
		return probeStageFailure(ctx, out, err)
	}
	out.QualityPassed = true
	out.Status, out.ErrorCode = "passed", ""
	return out, nil
}

func probeStageFailure(ctx context.Context, out engine.ProbeResult, err error) (engine.ProbeResult, error) {
	if err != nil {
		var be *bridge.BridgeError
		if errors.As(err, &be) && strings.HasSuffix(be.Code, "_process_cleanup_unknown") ||
			strings.Contains(err.Error(), "_process_cleanup_unknown") {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return out, errors.Join(err, ctxErr)
			}
			return out, err
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return out, err
		}
	}
	return out, ctx.Err()
}

func bridgeProbeSummary(raw string) string {
	var response struct {
		OK      bool
		Summary string
	}
	if json.Unmarshal([]byte(raw), &response) != nil || !response.OK {
		return ""
	}
	return strings.TrimSpace(response.Summary)
}

func bridgeProbeQuality(summary, language string) bool {
	summary = strings.ToLower(summary)
	if !strings.Contains(summary, "8743") || strings.Contains(summary, "set ok=true") ||
		strings.Contains(summary, "extract the durable decision") {
		return false
	}
	hasHan := strings.ContainsFunc(summary, func(r rune) bool { return unicode.Is(unicode.Han, r) })
	switch language = strings.ToLower(strings.TrimSpace(language)); {
	case strings.HasPrefix(language, "zh"), strings.Contains(language, "中文"), language == "chinese":
		return hasHan
	case language == "en", strings.HasPrefix(language, "en-"), language == "english":
		return !hasHan && strings.Contains(summary, "port") && strings.Contains(summary, "catalog")
	default:
		return true
	}
}
