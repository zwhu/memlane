package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultIdleReadTimeout aborts stalled response body reads.
	DefaultIdleReadTimeout = 90 * time.Second
	// DefaultExtendedHeaderTimeout allows slow loopback/proxy hops to return headers.
	DefaultExtendedHeaderTimeout = 6 * time.Minute
)

// ErrUnavailable indicates the LLM endpoint cannot be reached or timed out while reading.
var ErrUnavailable = errors.New("llm transport unavailable")

// ErrorKind categorizes wire-level failures returned by Client.Complete.
type ErrorKind string

const (
	ErrKindUnavailable     ErrorKind = "unavailable"
	ErrKindInvalidArgument ErrorKind = "invalid_argument"
	ErrKindHTTPStatus      ErrorKind = "http_status"
	ErrKindOutputLimit     ErrorKind = "output_limit"
	ErrKindSchemaInvalid   ErrorKind = "schema_invalid"
	ErrKindInvalidResponse ErrorKind = "invalid_response"
)

// WireError carries structured transport or protocol failure details without
// embedding application-specific error taxonomy.
type WireError struct {
	Kind       ErrorKind
	StatusCode int
	Code       string
	Type       string
	Param      string
	Message    string
	Headers    http.Header
	Err        error
}

func (e *WireError) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Err != nil:
		return e.Err.Error()
	case e.StatusCode > 0 && e.Code != "":
		return fmt.Sprintf("llm HTTP %d (%s)", e.StatusCode, e.Code)
	case e.StatusCode > 0:
		return fmt.Sprintf("llm HTTP status %d", e.StatusCode)
	case e.Code != "":
		return e.Code
	case e.Message != "":
		return e.Message
	default:
		return string(e.Kind)
	}
}

func (e *WireError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Err != nil {
		return e.Err
	}
	if e.Kind == ErrKindUnavailable {
		return ErrUnavailable
	}
	return nil
}

// Message represents a single chat message in a completion request.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Usage captures token accounting reported by OpenAI-compatible responses.
type Usage struct {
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

// Request describes one OpenAI-compatible or Anthropic Messages completion call.
type Request struct {
	Endpoint           string
	Provider           string
	Mode               string
	Model              string
	APIKey             string
	Messages           []Message
	Temperature        *float64
	MaxTokens          *int
	SchemaName         string
	JSONSchema         json.RawMessage
	ExtendedTimeout    bool
	RequireLoopbackKey bool
	ReadErrorBody      bool
}

// Response holds the decoded wire result of a single completion call.
type Response struct {
	Content      string
	Model        string
	RequestID    string
	FinishReason string
	Refusal      string
	LatencyMS    int64
	Usage        *Usage
}

// Client sends OpenAI-compatible and Anthropic Messages HTTP requests.
type Client struct {
	HTTP                  *http.Client
	IdleReadTimeout       time.Duration
	ExtendedHeaderTimeout time.Duration
}

// NewClient returns a standalone LLM HTTP client using DefaultHTTPClient.
func NewClient() Client {
	return Client{HTTP: DefaultHTTPClient()}
}

var defaultHTTPClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 90 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
}()

var defaultExtendedHTTPClient = func() *http.Client {
	transport := defaultHTTPClient.Transport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = DefaultExtendedHeaderTimeout
	return &http.Client{Transport: transport}
}()

// DefaultHTTPClient returns the shared pooled HTTP client for standard completions.
func DefaultHTTPClient() *http.Client { return defaultHTTPClient }

// DefaultExtendedHTTPClient returns the shared pooled HTTP client for extended-header hops.
func DefaultExtendedHTTPClient() *http.Client { return defaultExtendedHTTPClient }

// HTTPClient returns a per-call http.Client copy with appropriate header timeout.
func (c Client) HTTPClient(extended bool) http.Client {
	client := c.HTTP
	if client == nil {
		client = defaultHTTPClient
	}
	if !extended {
		return *client
	}
	if client == defaultHTTPClient {
		client = defaultExtendedHTTPClient
	}
	copy := *client
	if transport, ok := client.Transport.(*http.Transport); ok && c.ExtendedHeaderTimeout > 0 {
		clone := transport.Clone()
		clone.ResponseHeaderTimeout = c.ExtendedHeaderTimeout
		copy.Transport = clone
	}
	return copy
}

// IsLoopbackHost reports whether host is a local loopback name or address.
func IsLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// ParseEndpointURL validates an http/https completion endpoint URL.
func ParseEndpointURL(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, ErrUnavailable
	}
	return u, nil
}

// IsLocalOllama reports whether model and endpoint target a local Ollama server.
func IsLocalOllama(model, endpoint string) bool {
	u, err := ParseEndpointURL(endpoint)
	if err != nil {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	return strings.HasPrefix(model, "ollama_chat/") && IsLoopbackHost(u.Hostname()) &&
		u.RawQuery == "" && !u.ForceQuery && (u.EscapedPath() == "" || u.EscapedPath() == "/") && !strings.Contains(endpoint, "#")
}

// NormalizeWireModel strips Ollama routing prefixes when sending to an Ollama endpoint.
func NormalizeWireModel(provider, mode, model string) string {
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

// OpenAIPayload builds a wire-ready OpenAI-compatible /chat/completions JSON object.
func OpenAIPayload(model string, messages []Message, temp *float64, maxTokens *int, schemaName string, schema json.RawMessage) map[string]any {
	payload := map[string]any{"model": model, "messages": messages}
	if temp != nil {
		payload["temperature"] = *temp
	}
	if maxTokens != nil {
		payload["max_tokens"] = *maxTokens
	}
	if len(schema) > 0 {
		payload["response_format"] = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": schemaName, "strict": true, "schema": schema},
		}
	}
	return payload
}

// Complete sends one completion request to either Anthropic Messages or an
// OpenAI-compatible /chat/completions endpoint.
func (c Client) Complete(ctx context.Context, req Request) (Response, error) {
	u, err := ParseEndpointURL(req.Endpoint)
	if err != nil || req.Model == "" {
		return Response{}, &WireError{Kind: ErrKindUnavailable, Err: ErrUnavailable}
	}
	if req.RequireLoopbackKey && (!IsLoopbackHost(u.Hostname()) || req.APIKey == "") {
		return Response{}, &WireError{Kind: ErrKindUnavailable, Err: ErrUnavailable}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""

	if !req.ExtendedTimeout && IsAnthropicEndpoint(req.Provider, u.Path) {
		return c.completeAnthropic(ctx, req, u)
	}
	return c.completeOpenAI(ctx, req, u)
}

type openAIChoice struct {
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Content string `json:"content"`
		Refusal string `json:"refusal"`
	} `json:"message"`
}

func (c Client) completeOpenAI(ctx context.Context, req Request, u *url.URL) (Response, error) {
	if (req.Provider == "ollama" || req.Mode == "ollama") && u.Path == "" {
		u.Path = "/v1"
	}
	if !strings.HasSuffix(u.Path, "/chat/completions") {
		u.Path += "/chat/completions"
	}
	payload := OpenAIPayload(NormalizeWireModel(req.Provider, req.Mode, req.Model), req.Messages, req.Temperature, req.MaxTokens, req.SchemaName, req.JSONSchema)
	res, start, err := c.sendJSON(ctx, u, payload, req.APIKey, req.ExtendedTimeout, false)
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
		if req.ReadErrorBody || len(req.JSONSchema) > 0 {
			var rejected struct{ Code, Type, Param, Message string }
			if readErr := readJSONErrorEnvelope(ctx, res, c.IdleReadTimeout, &rejected); readErr != nil {
				return Response{}, readErr
			}
			wireErr.Code = rejected.Code
			wireErr.Type = rejected.Type
			wireErr.Param = rejected.Param
			wireErr.Message = rejected.Message
		}
		return Response{}, wireErr
	}

	var reply struct {
		ID      string
		Model   string
		Choices []openAIChoice
		Usage   *Usage `json:"usage"`
	}
	data, err := ReadBodyWithIdleTimeout(ctx, res.Body, 4<<20, c.IdleReadTimeout)
	if err != nil {
		return Response{}, err
	}
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 {
		return Response{}, &WireError{Kind: ErrKindInvalidResponse, Code: "completion_response_invalid"}
	}
	choice := reply.Choices[0]
	return Response{
		Content:      choice.Message.Content,
		Model:        reply.Model,
		RequestID:    reply.ID,
		FinishReason: choice.FinishReason,
		Refusal:      choice.Message.Refusal,
		LatencyMS:    time.Since(start).Milliseconds(),
		Usage:        reply.Usage,
	}, nil
}

type bodyWrapper struct {
	io.Reader
	close func() error
}

func (b bodyWrapper) Close() error { return b.close() }

type bodyReaderFunc func([]byte) (int, error)

func (fn bodyReaderFunc) Read(p []byte) (int, error) { return fn(p) }

// ReadBodyWithIdleTimeout reads up to limit bytes while aborting if any Read stalls beyond idleTimeout.
func ReadBodyWithIdleTimeout(ctx context.Context, body io.ReadCloser, limit int64, idleTimeout time.Duration) ([]byte, error) {
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleReadTimeout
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
			return n, &WireError{
				Kind: ErrKindUnavailable,
				Err:  fmt.Errorf("%w: response body idle timeout", ErrUnavailable),
			}
		}
		return n, err
	}
	return io.ReadAll(io.LimitReader(bodyReaderFunc(read), limit))
}

func readJSONErrorEnvelope[T any](ctx context.Context, res *http.Response, idle time.Duration, target *T) error {
	data, err := ReadBodyWithIdleTimeout(ctx, res.Body, 16<<10, idle)
	if err != nil {
		return err
	}
	var response struct{ Error T }
	if json.Unmarshal(data, &response) == nil {
		*target = response.Error
	}
	return nil
}

func (c Client) sendJSON(ctx context.Context, u *url.URL, payload map[string]any, key string, extended, anthropic bool) (*http.Response, time.Time, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, time.Time{}, err
	}
	callCtx, cancel := context.WithCancel(ctx)
	call, err := http.NewRequestWithContext(callCtx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		cancel()
		return nil, time.Time{}, &WireError{Kind: ErrKindUnavailable, Err: ErrUnavailable}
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
	client := c.HTTPClient(extended)
	// Keep the verified destination and its credentials bound to this request.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	res, err := client.Do(call)
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, start, ctx.Err()
		}
		return nil, start, &WireError{Kind: ErrKindUnavailable, Err: ErrUnavailable}
	}
	body := res.Body
	res.Body = bodyWrapper{Reader: body, close: sync.OnceValue(func() error {
		// Cancel before Close, which can wait for an in-flight read.
		cancel()
		return body.Close()
	})}
	return res, start, nil
}
