package native

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func anthropicEndpoint(provider, path string) bool {
	return provider == "anthropic" || strings.HasSuffix(strings.TrimRight(path, "/"), "/v1/messages")
}

func (h HTTPCompleter) completeAnthropic(ctx context.Context, req CompletionRequest, u *url.URL, model, key string) (out CompletionResponse, choice completionChoice, err error) {
	// Messages requires an explicit output budget. Preserve an explicit zero.
	if req.MaxTokens == nil || *req.MaxTokens < 0 {
		return out, choice, &engine.EngineError{Code: "invalid_generation_config"}
	}
	if !strings.HasSuffix(u.Path, "/messages") {
		if !strings.HasSuffix(u.Path, "/v1") {
			u.Path += "/v1"
		}
		u.Path += "/messages"
	}
	var messages []CompletionMessage
	var system []string
	for _, message := range req.Messages {
		switch message.Role {
		case "system":
			system = append(system, message.Content)
		case "user", "assistant":
			messages = append(messages, message)
		default:
			return out, choice, engine.ErrInvalidArgument
		}
	}
	if len(messages) == 0 {
		return out, choice, engine.ErrInvalidArgument
	}
	payload := map[string]any{"model": strings.TrimPrefix(model, "anthropic/"), "messages": messages, "max_tokens": *req.MaxTokens}
	if len(system) != 0 {
		payload["system"] = strings.Join(system, "\n\n")
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	wireSchema := req.JSONSchema
	if len(wireSchema) > 0 {
		if req.SchemaName == "CodingDistillAndGraph" || req.SchemaName == "CodingDistillOnly" || bytes.Equal(wireSchema, sessionGraphSchema) {
			wireSchema = strictSessionSchema(wireSchema)
		}
		payload["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": wireSchema}}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return out, choice, err
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	call, err := http.NewRequestWithContext(callCtx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return out, choice, ErrCompleterUnavailable
	}
	call.Header.Set("Content-Type", "application/json")
	call.Header.Set("anthropic-version", "2023-06-01")
	if key != "" {
		call.Header.Set("x-api-key", key)
	}
	client := h.completionClient(false)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	res, err := client.Do(call)
	if err != nil {
		if ctx.Err() != nil {
			return out, choice, ctx.Err()
		}
		return out, choice, ErrCompleterUnavailable
	}
	body := completionBody{Reader: res.Body, close: sync.OnceValue(func() error {
		cancel()
		return res.Body.Close()
	})}
	defer body.Close()
	if res.StatusCode != http.StatusOK {
		code, _ := engine.ExtractionCompletionClass("", res.StatusCode)
		if code == "" {
			switch res.StatusCode {
			case http.StatusBadRequest:
				code = "invalid_request"
				var rejected struct {
					Error struct{ Type, Message string }
				}
				data, readErr := readBodyWithIdleTimeout(ctx, body, 16384, h.IdleReadTimeout)
				if readErr != nil {
					return out, choice, readErr
				}
				if json.Unmarshal(data, &rejected) == nil {
					message := strings.ToLower(rejected.Error.Message)
					if rejected.Error.Type == "context_length_exceeded" || strings.Contains(message, "prompt is too long") ||
						strings.Contains(message, "context window") {
						code = "completion_input_limit"
					}
				}
			case http.StatusRequestEntityTooLarge:
				code = "completion_input_limit"
			case 529:
				code = "503"
			default:
				code = "completion_http_error"
			}
		}
		return out, choice, &engine.EngineError{StatusCode: res.StatusCode, Code: code}
	}
	const limit = 4 << 20
	data, err := readBodyWithIdleTimeout(ctx, body, limit+1, h.IdleReadTimeout)
	if err != nil {
		return out, choice, err
	}
	if len(data) > limit {
		return out, choice, &schemaError{"completion_output_limit"}
	}
	var reply struct {
		ID, Model  string
		StopReason string `json:"stop_reason"`
		Content    []struct{ Type, Text string }
	}
	if json.Unmarshal(data, &reply) != nil {
		return out, choice, &schemaError{"completion_response_invalid"}
	}
	if reply.StopReason == "max_tokens" || reply.StopReason == "model_context_window_exceeded" {
		return out, choice, &schemaError{"completion_output_limit"}
	}
	if reply.StopReason == "refusal" {
		return out, choice, &schemaError{"completion_schema_invalid"}
	}
	var content strings.Builder
	for _, block := range reply.Content {
		if block.Type == "text" {
			content.WriteString(block.Text)
		}
	}
	value := content.String()
	if len(wireSchema) > 0 {
		var schema anthropicOutputSchema
		var output any
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.UseNumber()
		if !json.Valid([]byte(value)) || decoder.Decode(&output) != nil ||
			json.Unmarshal(wireSchema, &schema) != nil || !schema.matches(output) {
			return out, choice, &schemaError{"completion_schema_invalid"}
		}
	}
	choice.FinishReason, choice.Message.Content = "stop", value
	return CompletionResponse{Content: value, Model: reply.Model, RequestID: reply.ID, LatencyMS: time.Since(start).Milliseconds()}, choice, nil
}

// Covers the object, array, and scalar shapes used by native prompts.
type anthropicOutputSchema struct {
	Type                 string
	Properties           map[string]anthropicOutputSchema
	Required             []string
	Items                *anthropicOutputSchema
	AdditionalProperties *bool `json:"additionalProperties"`
}

func (s anthropicOutputSchema) matches(value any) bool {
	switch s.Type {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, name := range s.Required {
			if _, ok := fields[name]; !ok {
				return false
			}
		}
		for name, field := range fields {
			if schema, known := s.Properties[name]; known {
				if !schema.matches(field) {
					return false
				}
			} else if s.AdditionalProperties != nil && !*s.AdditionalProperties {
				return false
			}
		}
		return true
	case "array":
		items, ok := value.([]any)
		if !ok {
			return false
		}
		if s.Items != nil {
			for _, item := range items {
				if !s.Items.matches(item) {
					return false
				}
			}
		}
		return true
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "integer":
		number, ok := value.(json.Number)
		return ok && !strings.ContainsAny(number.String(), ".eE")
	case "null":
		return value == nil
	case "":
		return true
	}
	return false
}
