package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

type bridgeCompleter struct {
	executor interface {
		Execute(context.Context, completion.ExecuteRequest) (completion.ExecuteResult, error)
		ExecuteWithProfile(context.Context, *completion.ActiveProfile, completion.ExecuteRequest) (completion.ExecuteResult, error)
	}
	discovery agents.DiscoveryOptions
}

var _ native.Completer = bridgeCompleter{}

func bridgeCompletionRequest(model string, req native.CompletionRequest) (completion.ExecuteRequest, error) {
	raw, err := json.Marshal(req.OpenAIPayload(model, req.JSONSchema))
	if err != nil {
		return completion.ExecuteRequest{}, bridge.NewBridgeError("invalid_request", 400, bridge.DispatchPhasePreDispatch, nil)
	}
	return completion.ExecuteRequest{RawBody: raw}, nil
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
		return native.CompletionResponse{}, completion.SanitizeBridgeError(err)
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
	// Gateway labels the bridge wire protocol openai; the executor checks the host provider against agent defaults.
	provider := strings.TrimSpace(req.BridgeProvider)
	if provider == "" && wireProvider != "openai" {
		provider = wireProvider
	}
	candidate := gateway.AgentCompletionProfile(domain.GenerationProfile{
		Mode: req.GenerationMode, BridgeKind: req.BackendKind, BridgeProvider: provider,
		Model: model, AgentModelMode: req.AgentModelMode, ReasoningEffort: req.ReasoningEffort,
		Digest: req.SelectionDigest, MaxConcurrentRequests: &req.MaxConcurrentRequests,
	}, b.discovery, false)
	temp, maxTokens, err := native.ParseProbeParams(env)
	if err != nil {
		return engine.ProbeResult{Status: "failed", ErrorCode: "invalid_generation_config"}, nil
	}
	call := native.CompletionRequest{Temperature: temp, MaxTokens: maxTokens}
	return native.RunThreeStageProbe(ctx, req, "", env["LLM_MODEL"], endpoint,
		func(prompt, schemaName string, schema json.RawMessage) (native.ProbeCallOutput, error) {
			call.Messages = []native.CompletionMessage{{Role: "user", Content: prompt}}
			call.SchemaName, call.JSONSchema = schemaName, schema
			input, err := bridgeCompletionRequest(model, call)
			if err != nil {
				return native.ProbeCallOutput{}, err
			}
			res, err := b.executor.ExecuteWithProfile(ctx, candidate, input)
			if err == nil {
				err = ctx.Err()
			}
			return native.ProbeCallOutput{Content: res.Content}, err
		}, probeStageFailure)
}

func probeStageFailure(ctx context.Context, out engine.ProbeResult, err error) (engine.ProbeResult, error) {
	if err != nil {
		var be *bridge.BridgeError
		hasBridgeErr := errors.As(err, &be) && be != nil
		if errors.Is(err, bridge.ErrCleanupUnknown) ||
			hasBridgeErr && strings.HasSuffix(be.Code, "_process_cleanup_unknown") ||
			strings.Contains(err.Error(), "_process_cleanup_unknown") {
			return out, err
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return out, err
		}
		if hasBridgeErr && be.Code != "" {
			out.ErrorCode = be.Code
			if out.Details == nil {
				out.Details = map[string]any{}
			}
			out.Details["bridge_error_code"] = be.Code
			if be.Status >= 100 && be.Status <= 599 {
				out.Details["http_status"] = be.Status
			}
		}
	}
	return out, ctx.Err()
}
