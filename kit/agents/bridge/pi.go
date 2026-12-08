package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

const piExtension = `
import { openAIResponsesApi } from "@earendil-works/pi-ai";
const schema = __SCHEMA__;
const digest = __DIGEST__;
const provider = __PROVIDER__;
const prefix = __PREFIX__;
const name = __NAME__;
const cacheKey = __CACHE_KEY__;
const stripDynamicCwd = (items) => {
  if (!Array.isArray(items) || items.length === 0) return items;
  const first = items[0];
  if (!first || typeof first !== "object" || (first.role !== "system" && first.role !== "developer") || typeof first.content !== "string") {
    return items;
  }
  const cleaned = first.content.replace(/\nCurrent working directory: [^\n]*$/, "");
  if (cleaned === first.content) return items;
  return [{...first, content: cleaned}, ...items.slice(1)];
};

export default function (pi) {
  if (provider === "deepseek") {
    const responses = openAIResponsesApi();
    pi.registerProvider(provider, {
      api: "openai-completions",
      streamSimple(model, context, options) {
        return responses.streamSimple({...model, api: "openai-responses"}, context, options);
      }
    });
  }
  const evidence = (event, fields = {}) => {
    process.stderr.write(JSON.stringify({type: prefix + event, schema_sha256: digest, ...fields}) + "\n");
  };
  pi.on("before_provider_request", (event, ctx) => {
    if (ctx.model?.provider !== provider || ctx.model?.api !== "openai-completions") {
      throw new Error("Unexpected provider or schema transport");
    }
    const payload = event.payload;
    if (!payload || typeof payload !== "object" || Array.isArray(payload) ||
        (Array.isArray(payload.tools) && payload.tools.length !== 0)) {
      throw new Error("Unexpected tools or provider payload");
    }
    if (provider === "deepseek") {
      if (!Array.isArray(payload.input) || "messages" in payload) {
        throw new Error("Unexpected Responses payload");
      }
      evidence("_bound");
      return {
        ...payload,
        input: stripDynamicCwd(payload.input),
        prompt_cache_key: cacheKey,
        text: {format: {type: "json_schema", name, strict: true, schema}}
      };
    }
    evidence("_bound");
    return {
      ...payload,
      messages: stripDynamicCwd(payload.messages),
      response_format: {type: "json_schema", json_schema: {name, strict: true, schema}}
    };
  });
  pi.on("after_provider_response", (event) => evidence("_response", {status: event.status}));
};
`

// PiExtensionSource identifies the trusted adapter template for runtime validation.
func PiExtensionSource() []byte { return []byte(piExtension) }

func piSystemPrompt(req *ParsedRequest) string {
	return req.System + "\nReturn only JSON matching:\n" + encodeJSON(req.TransportSchema)
}

func piPromptCacheKey(provider, model, systemPrompt string) string {
	sum := sha256.Sum256([]byte(provider + "\x00" + model + "\x00" + systemPrompt))
	return "memlane:" + hex.EncodeToString(sum[:8])
}

func renderPiExtension(opts ExecOptions, schema map[string]any, cacheKey string) ([]byte, string, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	script := strings.NewReplacer("__SCHEMA__", string(raw), "__DIGEST__", encodeJSON(digest),
		"__PROVIDER__", encodeJSON(opts.BridgeProvider), "__PREFIX__", encodeJSON(opts.SchemaEventPrefix),
		"__NAME__", encodeJSON(opts.SchemaName), "__CACHE_KEY__", encodeJSON(cacheKey)).Replace(piExtension)
	return []byte(script), digest, nil
}

func (p *rpc) checkPiState(ctx context.Context, opts ExecOptions) error {
	row, err := p.call(ctx, p.process.Clock, "get_state", nil)
	if err != nil {
		return err
	}
	model := object(row["model"])
	if opts.Defaults.Source == agents.ExplicitModelSource && opts.Defaults.ThinkingLevel != "" && row["thinkingLevel"] != opts.Defaults.ThinkingLevel {
		return fault("pi_thinking_level_changed")
	}
	if row["autoCompactionEnabled"] != false || row["isCompacting"] == true {
		return fault("pi_auto_compaction_unexpected")
	}
	pending, exists := row["pendingMessageCount"]
	if model["provider"] != opts.BridgeProvider || model["id"] != opts.Model ||
		row["isStreaming"] != false || row["isCompacting"] != false || exists && !equalJSON(pending, 0) {
		return fault("pi_model_or_state_changed")
	}
	return nil
}

func stagePiIdentity(opts ExecOptions, w workspace) error {
	models, err := agents.ReadPiModels(opts.AuthHome)
	if err != nil {
		return err
	}
	if models != nil {
		if err := os.WriteFile(filepath.Join(w.private, "models.json"), models, 0o400); err != nil {
			return err
		}
	}
	return os.Symlink(filepath.Join(opts.AuthHome, "auth.json"), filepath.Join(w.private, "auth.json"))
}

func stagePi(opts ExecOptions, w workspace, req *ParsedRequest, systemPrompt string) (string, string, error) {
	if err := stagePiIdentity(opts, w); err != nil {
		return "", "", err
	}
	settings := map[string]any{"retry": map[string]any{"enabled": false}, "compaction": map[string]any{"enabled": false}}
	if value := opts.Defaults.ThinkingLevel; value != "" {
		settings["defaultThinkingLevel"] = value
	}
	if err := os.WriteFile(filepath.Join(w.private, "settings.json"), []byte(encodeJSON(settings)), 0o600); err != nil {
		return "", "", err
	}
	cacheKey := piPromptCacheKey(opts.BridgeProvider, opts.Model, systemPrompt)
	extension, digest, err := renderPiExtension(opts, req.TransportSchema, cacheKey)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(w.root, "schema-extension.ts")
	return path, digest, os.WriteFile(path, extension, 0o400)
}

var piRPCArgs = []string{"--mode", "rpc", "--no-session", "--offline", "--no-extensions", "--no-context-files",
	"--no-skills", "--no-prompt-templates", "--no-themes", "--no-builtin-tools", "--no-tools"}

func ExecutePi(ctx context.Context, opts ExecOptions, req *ParsedRequest) (out string, err error) {
	opts, reqClock, err := prepareExecution(ctx, opts, req, "pi")
	if err != nil {
		return "", err
	}
	if opts.BridgeProvider != "deepseek" && opts.BridgeProvider != "ollama" {
		return "", fault("pi_provider_schema_unsupported", 409)
	}
	w, err := piDriver.workspace(opts)
	if err != nil {
		return "", err
	}
	var digest string
	defer func() {
		w.finish(&out, &err)
		if err == nil && (w.transport == nil || !piSchemaEvidence(w.transport.process.diagnostics(), opts.SchemaEventPrefix, digest)) {
			out, err = "", terminalFault("pi_native_schema_unconfirmed")
		}
	}()
	systemPrompt := piSystemPrompt(req)
	extension, digest, e := stagePi(opts, w, req, systemPrompt)
	if e != nil {
		if agentErr, ok := e.(*agents.AgentError); ok {
			return "", fault(agentErr.Code, agentErr.Status)
		}
		return "", fault("pi_process_unavailable", 503)
	}
	t, err := w.start(ctx, opts, reqClock, "--provider", opts.BridgeProvider, "--model", opts.Model,
		"--system-prompt", systemPrompt, "--extension", extension)
	if err != nil {
		return "", err
	}
	p := rpc{transport: t}
	for _, command := range []string{"set_auto_retry", "set_auto_compaction"} {
		if _, err = p.call(ctx, reqClock, command, map[string]any{"enabled": false}); err != nil {
			return "", err
		}
	}
	if err = p.checkPiState(ctx, opts); err != nil {
		return "", err
	}
	id, err := p.request(ctx, reqClock, "prompt", map[string]any{"message": req.Prompt})
	if err != nil {
		return "", err
	}
	final, err := p.finishPiTurn(ctx, piID(id), opts)
	if err != nil {
		return "", err
	}
	if err = p.checkPiState(ctx, opts); err != nil {
		var failure *BridgeError
		if errors.As(err, &failure) && failure.Phase == DispatchPhasePreDispatch {
			err = withPhase(err, DispatchPhaseTerminal)
		}
		return "", err
	}
	return p.validateOutput(ctx, reqClock, final, req)
}

func interruptPi(t *transport) {
	t.interrupt(map[string]any{"id": "bridge-abort", "type": "abort"})
}

func (p *rpc) finishPiTurn(ctx context.Context, id string, opts ExecOptions) (string, error) {
	accepted, ended, hasFinal := false, false, false
	var final string
	for {
		row, err := p.read(ctx, p.process.Clock)
		if err != nil {
			return "", err
		}
		kind := text(row["type"])
		switch kind {
		case "response":
			if !accepted && row["id"] == id && row["command"] == "prompt" && row["success"] == false {
				if errMsg := text(row["error"]); errMsg != "" {
					if failure := classifyPiMessageFailure("error", errMsg); failure.Code != "pi_model_failed" {
						return "", emitPiTurnError(opts, "prompt_rejected", failure)
					}
				}
			}
			if accepted || !piAccepted(row, id, "prompt") {
				return "", terminalFault("pi_prompt_rejected")
			}
			accepted = true
		case "message_end":
			msg := object(row["message"])
			if msg["role"] != "assistant" {
				continue
			}
			if hasFinal || ended {
				return "", terminalFault("pi_model_failed")
			}
			emitPiTokenUsage(opts, object(msg["usage"]))
			if stopReason := text(msg["stopReason"]); stopReason != "stop" {
				failure := classifyPiMessageFailure(stopReason, text(msg["errorMessage"]))
				return "", emitPiTurnError(opts, stopReason, failure)
			}
			var body strings.Builder
			for _, item := range array(msg["content"]) {
				part := object(item)
				switch part["type"] {
				case "text":
					value, ok := part["text"].(string)
					if !ok {
						return "", terminalFault("pi_model_failed")
					}
					body.WriteString(value)
				case "thinking":
				default:
					return "", terminalFault("pi_tool_rejected")
				}
			}
			final, hasFinal = body.String(), true
		case "agent_end":
			if ended || row["willRetry"] != false {
				return "", terminalFault("pi_retry_or_terminal_invalid")
			}
			ended = true
		case "agent_settled":
			if !accepted || !ended || final == "" {
				return "", terminalFault("pi_terminal_incomplete")
			}
			return final, nil
		case "agent_start", "turn_start", "turn_end", "message_start", "message_update":
		case "compaction_start", "compaction_end":
			return "", terminalFault("pi_auto_compaction_unexpected")
		default:
			if kind == "extension_ui_request" || kind == "error" || strings.HasPrefix(kind, "tool_") ||
				strings.HasPrefix(kind, "auto_") || strings.HasPrefix(kind, "summarization_") {
				return "", terminalFault("pi_tool_or_retry_rejected")
			}
			return "", terminalFault("pi_event_unrecognized")
		}
	}
}

func emitPiTokenUsage(opts ExecOptions, usage map[string]any) {
	if opts.OnTrace == nil || len(usage) == 0 {
		return
	}
	opts.trace(TraceEvent{
		Event:            "pi_token_usage",
		InputTokens:      traceTokenCount(usage["input"]),
		CacheReadTokens:  traceTokenCount(usage["cacheRead"]),
		CacheWriteTokens: traceTokenCount(usage["cacheWrite"]),
		OutputTokens:     traceTokenCount(usage["output"]),
		ReasoningTokens:  traceTokenCount(usage["reasoning"]),
		TotalTokens:      traceTokenCount(usage["totalTokens"]),
	})
}

func emitPiTurnError(opts ExecOptions, stopReason string, failure *BridgeError) *BridgeError {
	if opts.OnTrace != nil {
		opts.OnTrace(TraceEvent{
			RequestID:  opts.RequestID,
			BridgeKind: "pi",
			Event:      "pi_turn_error",
			Code:       failure.Code,
			ItemType:   stopReason,
		})
	}
	return failure
}

func classifyPiMessageFailure(stopReason, errMsg string) *BridgeError {
	switch stopReason {
	case "length":
		return NewBridgeError("pi_output_limit", 502, DispatchPhaseTerminal, nil)
	case "toolUse":
		return terminalFault("pi_tool_rejected")
	}
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	if stopReason == "aborted" && lower == "" {
		return NewBridgeError("pi_stream_disconnected", 502, DispatchPhaseTerminal, nil)
	}
	switch {
	case containsHTTPStatus(lower, "401", "403") || containsAnyTerm(lower,
		"unauthorized", "invalid_api_key", "invalid api key", "incorrect api key", "no api key",
		"authentication failed", "authentication required", "permission denied", "access denied"):
		return NewBridgeError("pi_authentication_required", 409, DispatchPhaseTerminal, nil)
	case containsAnyTerm(lower,
		"context_length_exceeded", "context length exceeded", "maximum context length", "context window",
		"prompt is too long", "prompt too long", "exceeds the available context", "exceeds the maximum allowed input",
		"greater than the context length", "exceeded model token limit", "token limit exceeded",
		"range of input length", "too large for model", "input is too long", "request_too_large"):
		return NewBridgeError("pi_context_exceeded", 400, DispatchPhaseTerminal, nil)
	case containsAnyTerm(lower,
		"insufficient_quota", "quota exceeded", "out of budget", "monthly usage limit",
		"available balance", "gousagelimiterror", "freeusagelimiterror", "billing"):
		return NewBridgeError("pi_quota_exceeded", 429, DispatchPhaseTerminal, nil)
	case containsHTTPStatus(lower, "429") || containsAnyTerm(lower,
		"rate limit", "rate_limit", "too many requests", "resourceexhausted", "throttl"):
		return NewBridgeError("pi_rate_limited", 429, DispatchPhaseTerminal, nil)
	case containsAnyTerm(lower,
		"stream ended", "ended without", "other side closed", "terminated",
		"premature close", "unexpected eof", "websocket closed", "websocket error",
		"connection lost", "socket closed", "closed the socket",
		"und_err_socket", "und_err_body_timeout", "und_err_closed", "und_err_destroyed", "und_err_aborted") ||
		containsASCIIWord(lower, "aborted"):
		return NewBridgeError("pi_stream_disconnected", 502, DispatchPhaseTerminal, nil)
	case containsHTTPStatus(lower, "408") || containsAnyTerm(lower,
		"fetch failed", "network error", "network_error", "connection error", "connection_error",
		"connection refused", "connection_refused", "connection reset", "connection closed",
		"econnrefused", "econnreset", "econnaborted", "etimedout", "enotfound", "eai_again",
		"ehostunreach", "enetunreach", "enetdown", "ehostdown", "eaddrnotavail", "broken pipe",
		"getaddrinfo", "socket hang up", "socket connection was closed", "socket disconnected",
		"reset before headers", "upstream connect", "timed out", "timeout",
		"und_err_connect_timeout", "und_err_headers_timeout",
		"http2 request did not get a response",
		"certificate", "self_signed_cert", "cert_has_expired", "cert_not_yet_valid",
		"unable_to_verify_leaf_signature", "depth_zero_self_signed_cert",
		"tlsv1", "openssl") ||
		containsASCIIWord(lower, "epipe", "eproto", "tls", "ssl"):
		return NewBridgeError("pi_connection_failed", 502, DispatchPhaseTerminal, nil)
	case containsHTTPStatus(lower, "500", "502", "503", "504", "524", "529") || containsAnyTerm(lower,
		"overloaded", "service unavailable", "service_unavailable", "server error", "server_error",
		"internal error", "internal_error", "bad gateway", "gateway timeout",
		"provider returned error", "retry delay", "you can retry your request", "try your request again",
		"please retry your request"):
		return NewBridgeError("pi_upstream_error", 502, DispatchPhaseTerminal, nil)
	default:
		return terminalFault("pi_model_failed")
	}
}

func containsAnyTerm(s string, terms ...string) bool {
	for _, term := range terms {
		if strings.Contains(s, term) {
			return true
		}
	}
	return false
}

func containsASCIIWord(s string, words ...string) bool {
	isAlpha := func(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
	for _, word := range words {
		for offset := 0; offset < len(s); {
			idx := strings.Index(s[offset:], word)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(word)
			leftOK := start == 0 || !isAlpha(s[start-1])
			rightOK := end == len(s) || !isAlpha(s[end])
			if leftOK && rightOK {
				return true
			}
			offset = start + 1
		}
	}
	return false
}

func containsHTTPStatus(s string, codes ...string) bool {
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	for _, code := range codes {
		for offset := 0; offset < len(s); {
			idx := strings.Index(s[offset:], code)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(code)
			leftOK := start == 0 || !isDigit(s[start-1])
			rightOK := end == len(s) || !isDigit(s[end])
			if leftOK && rightOK {
				return true
			}
			offset = start + 1
		}
	}
	return false
}

func piSchemaEvidence(stderr []byte, prefix, digest string) bool {
	bound, responses := 0, 0
	for _, line := range strings.Split(string(stderr), "\n") {
		var entry map[string]any
		if decode([]byte(line), &entry) != nil {
			continue
		}
		switch entry["type"] {
		case prefix + "_bound":
			if entry["schema_sha256"] != digest {
				return false
			}
			bound++
		case prefix + "_response":
			n := number(entry["status"])
			if entry["schema_sha256"] != digest || n == nil || !n.IsInt() || n.Cmp(number(200)) < 0 || n.Cmp(number(300)) >= 0 {
				return false
			}
			responses++
		}
	}
	return bound == 1 && responses == 1
}
