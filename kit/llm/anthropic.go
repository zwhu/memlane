package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// IsAnthropicEndpoint reports whether provider or path targets the Anthropic Messages API.
func IsAnthropicEndpoint(provider, path string) bool {
	return provider == "anthropic" || strings.HasSuffix(strings.TrimRight(path, "/"), "/v1/messages")
}

func (c Client) completeAnthropic(ctx context.Context, req Request, u *url.URL) (Response, error) {
	if !strings.HasSuffix(u.Path, "/messages") {
		if !strings.HasSuffix(u.Path, "/v1") {
			u.Path += "/v1"
		}
		u.Path += "/messages"
	}
	if req.MaxTokens == nil || *req.MaxTokens < 0 {
		return Response{}, &WireError{Kind: ErrKindInvalidArgument, Code: "invalid_generation_config"}
	}
	var messages []Message
	var system []string
	for _, message := range req.Messages {
		switch message.Role {
		case "system":
			system = append(system, message.Content)
		case "user", "assistant":
			messages = append(messages, message)
		default:
			return Response{}, &WireError{Kind: ErrKindInvalidArgument, Message: "unsupported anthropic message role"}
		}
	}
	if len(messages) == 0 {
		return Response{}, &WireError{Kind: ErrKindInvalidArgument, Message: "anthropic messages required"}
	}
	payload := map[string]any{
		"model":      strings.TrimPrefix(req.Model, "anthropic/"),
		"messages":   messages,
		"max_tokens": *req.MaxTokens,
	}
	if len(system) != 0 {
		payload["system"] = strings.Join(system, "\n\n")
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.JSONSchema) > 0 {
		payload["output_config"] = map[string]any{
			"format": map[string]any{"type": "json_schema", "schema": req.JSONSchema},
		}
	}
	res, start, err := c.sendJSON(ctx, u, payload, req.APIKey, false, true)
	if err != nil {
		return Response{}, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		wireErr := &WireError{
			Kind:       ErrKindHTTPStatus,
			StatusCode: res.StatusCode,
			Headers:    res.Header.Clone(),
		}
		if res.StatusCode == http.StatusBadRequest {
			var rejected struct{ Type, Message string }
			if readErr := readJSONErrorEnvelope(ctx, res, c.IdleReadTimeout, &rejected); readErr != nil {
				return Response{}, readErr
			}
			wireErr.Type = rejected.Type
			wireErr.Message = rejected.Message
		}
		return Response{}, wireErr
	}

	const limit = 4 << 20
	data, err := ReadBodyWithIdleTimeout(ctx, res.Body, limit+1, c.IdleReadTimeout)
	if err != nil {
		return Response{}, err
	}
	if len(data) > limit {
		return Response{}, &WireError{Kind: ErrKindOutputLimit, Code: "completion_output_limit"}
	}

	var reply struct {
		ID, Model  string
		StopReason string `json:"stop_reason"`
		Content    []struct{ Type, Text string }
	}
	if json.Unmarshal(data, &reply) != nil {
		return Response{}, &WireError{Kind: ErrKindInvalidResponse, Code: "completion_response_invalid"}
	}
	if reply.StopReason == "max_tokens" || reply.StopReason == "model_context_window_exceeded" {
		return Response{}, &WireError{Kind: ErrKindOutputLimit, Code: "completion_output_limit"}
	}
	if reply.StopReason == "refusal" {
		return Response{}, &WireError{Kind: ErrKindSchemaInvalid, Code: "completion_schema_invalid"}
	}
	var content strings.Builder
	for _, block := range reply.Content {
		if block.Type == "text" {
			content.WriteString(block.Text)
		}
	}
	value := content.String()
	if len(req.JSONSchema) > 0 && !ValidateJSONSchema(req.JSONSchema, value) {
		return Response{}, &WireError{Kind: ErrKindSchemaInvalid, Code: "completion_schema_invalid"}
	}
	return Response{
		Content:      value,
		Model:        reply.Model,
		RequestID:    reply.ID,
		FinishReason: "stop",
		LatencyMS:    time.Since(start).Milliseconds(),
	}, nil
}

// ValidateJSONSchema checks whether raw JSON text conforms to the supported subset of schema.
func ValidateJSONSchema(rawSchema json.RawMessage, value string) bool {
	var schema outputSchema
	var output any
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()
	return json.Valid([]byte(value)) && decoder.Decode(&output) == nil &&
		json.Unmarshal(rawSchema, &schema) == nil && schema.matches(output)
}

// Covers the object, array, and scalar shapes used by structured JSON schema responses.
type outputSchema struct {
	Type                 string
	Properties           map[string]outputSchema
	Required             []string
	Items                *outputSchema
	Enum                 []string
	AdditionalProperties *bool `json:"additionalProperties"`
}

func (s outputSchema) matches(value any) bool {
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
		text, ok := value.(string)
		return ok && (len(s.Enum) == 0 || slices.Contains(s.Enum, text))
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
		if len(s.Enum) > 0 {
			text, ok := value.(string)
			return ok && slices.Contains(s.Enum, text)
		}
		return true
	}
	return false
}
