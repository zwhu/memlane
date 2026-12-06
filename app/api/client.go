package api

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
	"os"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	BaseURL             string
	ManagementToken     string
	ManagementTokenFile string
	HTTPClient          *http.Client
	Timeout             time.Duration
	MaxResponseBytes    int64
}

type APIError struct {
	Status   int
	Code     string
	Phase    string
	Message  string
	Endpoint string
}

func (e *APIError) Error() string {
	if e.Endpoint == "" && e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("%s: HTTP %d (%s): %s", e.Endpoint, e.Status, e.Code, e.Message)
}

func (e *APIError) IsUnauthorized() bool { return e.Status == http.StatusUnauthorized }
func (e *APIError) IsForbidden() bool    { return e.Status == http.StatusForbidden }
func (e *APIError) IsNotFound() bool     { return e.Status == http.StatusNotFound }
func (e *APIError) IsConflict() bool     { return e.Status == http.StatusConflict }
func (e *APIError) IsUnavailable() bool  { return e.Status == http.StatusServiceUnavailable }
func (e *APIError) IsUnsupportedCapability() bool {
	return e.Status == http.StatusNotImplemented && e.Code == "unsupported_capability"
}

func IsUnsupportedCapability(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.IsUnsupportedCapability()
}

type Client struct {
	baseURL          string
	token            string
	http             *http.Client
	maxResponseBytes int64
}

var sharedLoopbackTransport = &http.Transport{
	Proxy:               nil,
	MaxIdleConns:        16,
	MaxIdleConnsPerHost: 16,
	IdleConnTimeout:     30 * time.Second,
}

func NewControlClient(baseURL, tokenFile string, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !isLoopbackOrigin(u) {
		return nil, errors.New("项目管理服务尚未配置")
	}
	token, err := readToken(tokenFile)
	if err != nil || len(token) < 32 {
		return nil, &APIError{Status: http.StatusUnauthorized, Code: "control_credential_unavailable", Message: "项目管理连接凭据不可用"}
	}
	hc := http.Client{Timeout: 125 * time.Second, Transport: sharedLoopbackTransport}
	if httpClient != nil {
		hc = *httpClient
		if hc.Timeout == 0 {
			hc.Timeout = 125 * time.Second
		}
		if hc.Transport == nil {
			hc.Transport = sharedLoopbackTransport
		}
	}
	return NewClient(Config{
		BaseURL:         u.Scheme + "://" + u.Host,
		ManagementToken: token,
		HTTPClient:      &hc,
	})
}

func NewClient(cfg Config) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || !isLoopbackOrigin(u) {
		return nil, errors.New("gateway URL must be a loopback HTTP or HTTPS origin")
	}
	if cfg.MaxResponseBytes < 0 || cfg.MaxResponseBytes == 1<<63-1 || cfg.Timeout < 0 {
		return nil, errors.New("invalid gateway client limits")
	}
	token := strings.TrimSpace(cfg.ManagementToken)
	if token == "" && cfg.ManagementTokenFile != "" {
		token, err = readToken(cfg.ManagementTokenFile)
		if err != nil {
			return nil, fmt.Errorf("read management token: %w", err)
		}
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("invalid gateway credential")
	}

	hc := http.Client{Timeout: cfg.Timeout}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else if hc.Timeout == 0 {
		hc.Timeout = 15 * time.Second
	}
	// A redirect could forward the management header to another origin or route.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	limit := cfg.MaxResponseBytes
	if limit == 0 {
		limit = 24 << 20
	}
	return &Client{u.Scheme + "://" + u.Host, token, &hc, limit}, nil
}

func isLoopbackOrigin(u *url.URL) bool {
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return false
	}
	host := u.Hostname()
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func readToken(path string) (string, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode() != 0o600 {
		return "", errors.New("management token must be a regular 0600 file")
	}
	const maxTokenBytes = 65536
	raw, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if len(raw) > maxTokenBytes || token == "" {
		return "", errors.New("invalid management token file contents")
	}
	return token, nil
}

func (c *Client) newRequest(ctx context.Context, method, target string, headers map[string]string, input any, alwaysJSON bool) (*http.Request, error) {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("X-Memlane-Management", c.token)
	}
	if body != nil || alwaysJSON {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if k != "" && v != "" {
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

func (c *Client) request(ctx context.Context, method, endpoint string, query url.Values, input, output any) error {
	target := c.baseURL + endpoint
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := c.newRequest(ctx, method, target, nil, input, false)
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", endpoint, err)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, c.maxResponseBytes+1))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		apiErr := &APIError{Status: res.StatusCode, Message: http.StatusText(res.StatusCode), Endpoint: endpoint}
		if int64(len(raw)) <= c.maxResponseBytes {
			var envelope struct {
				Error     string `json:"error"`
				ErrorCode string `json:"error_code"`
				Message   string `json:"message"`
			}
			if json.Unmarshal(raw, &envelope) == nil {
				apiErr.Code = envelope.Error
				if apiErr.Code == "" {
					apiErr.Code = envelope.ErrorCode
				}
				if envelope.Message != "" {
					apiErr.Message = envelope.Message
				}
			}
		}
		return apiErr
	}
	if int64(len(raw)) > c.maxResponseBytes {
		return fmt.Errorf("%s: response exceeds %d bytes", endpoint, c.maxResponseBytes)
	}
	if output != nil && res.StatusCode != http.StatusNoContent {
		if err := json.Unmarshal(raw, output); err != nil {
			return fmt.Errorf("%s: decode response: %w", endpoint, err)
		}
	}
	return nil
}

func requestValue[T any](ctx context.Context, c *Client, method, path string, query url.Values, input any) (T, error) {
	var out T
	err := c.request(ctx, method, path, query, input, &out)
	return out, err
}

// RequestWithHeaders executes a control-plane JSON request with optional extra headers and response size cap.
func (c *Client) RequestWithHeaders(ctx context.Context, method, path string, headers map[string]string, input, output any, maxBytes int64) error {
	req, err := c.newRequest(ctx, method, c.baseURL+path, headers, input, true)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if method != http.MethodGet {
			return fmt.Errorf("设置结果未确认，请刷新核对原操作；不会自动重复提交")
		}
		return fmt.Errorf("项目目录暂时不可用，保留已载入项目")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		code, phase := ParseControlError(snippet, c.token)
		msg := fmt.Sprintf("项目管理请求未确认（HTTP %d），请核对原操作", res.StatusCode)
		if res.StatusCode == http.StatusConflict {
			msg = FormatControlConflictMessage(code, phase)
		}
		return &APIError{Status: res.StatusCode, Code: code, Phase: phase, Message: msg}
	}
	if output == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return &ReceiptError{Message: "项目管理回执未确认，请刷新核对"}
	}
	if json.Unmarshal(data, output) != nil {
		return &ReceiptError{Message: "项目管理回执未确认，请刷新核对"}
	}
	return nil
}

func Do[T any](ctx context.Context, c *Client, method, path string, input any) (T, error) {
	var out T
	return out, c.RequestWithHeaders(ctx, method, path, nil, input, &out, 0)
}

func DoWithLimit[T any](ctx context.Context, c *Client, method, path string, input any, maxBytes int64) (T, error) {
	var out T
	return out, c.RequestWithHeaders(ctx, method, path, nil, input, &out, maxBytes)
}

func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	return requestValue[HealthResponse](ctx, c, http.MethodGet, "/api/health", nil, nil)
}

func (c *Client) Capabilities(ctx context.Context) (CapabilitiesResponse, error) {
	return requestValue[CapabilitiesResponse](ctx, c, http.MethodGet, "/api/capabilities", nil, nil)
}

func (c *Client) RuntimeMonitor(ctx context.Context) (RuntimeMonitorResponse, error) {
	return requestValue[RuntimeMonitorResponse](ctx, c, http.MethodGet, "/api/runtime/monitor", nil, nil)
}
