package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/hooks"
)

const (
	mcpMaxFrameBytes    = (1 << 20) + 4096
	mcpMaxResponseBytes = 8 << 20
	mcpDefaultTimeout   = 30 * time.Second
	mcpMaxConcurrency   = 8
)

type mcpBridgeConfig struct {
	GatewayURL  string
	KeyFile     string
	Host        string
	ProfileDir  string
	BindingPath string
	Dynamic     bool
	Timeout     time.Duration
	Processing  bool
	Client      *http.Client
}

func (cfg mcpBridgeConfig) credentials() (endpoint, token string, err error) {
	if !cfg.Dynamic {
		token, err = hooks.ReadPrivateKeyFile(cfg.KeyFile)
		return cfg.GatewayURL, token, err
	}
	_, entry, token, found, err := hooks.ResolveHookBinding(cfg.BindingPath, cfg.Host, cfg.ProfileDir)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errors.New("host binding entry not found")
	}
	endpoint, err = mcpEndpoint(entry.GatewayURL)
	return endpoint, token, err
}

func mcpEndpoint(gatewayURL string) (string, error) {
	addr, err := loopbackAddress(gatewayURL)
	return "http://" + addr + "/mcp", err
}

func runMCP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := commandFlags("mcp", stderr)
	gatewayURL := flags.String("gateway-url", os.Getenv("MEMLANE_GATEWAY_URL"), "loopback gateway URL")
	keyFile := flags.String("key-file", os.Getenv("MEMLANE_AGENT_KEY_FILE"), "private agent key file")
	configPath := flags.String("config", "", "runtime configuration fallback")
	host := flags.String("host", "", "host name when resolving binding or runtime config")
	profile := flags.String("profile", "", "explicit host profile directory")
	timeout := flags.Duration("timeout", mcpDefaultTimeout, "gateway request timeout")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}
	processing := os.Getenv("MEMLANE_PROCESSING_SESSION") == "1"
	cfg := mcpBridgeConfig{
		GatewayURL: strings.TrimSpace(*gatewayURL),
		KeyFile:    strings.TrimSpace(*keyFile),
		Host:       hooks.CanonicalHost(*host),
		Timeout:    *timeout,
		Processing: processing,
	}
	explicitConfig := strings.TrimSpace(*configPath)
	if !processing && (cfg.GatewayURL == "" || cfg.KeyFile == "") {
		if explicitConfig == "" && cfg.Host != "" {
			bindingPath, err := hooks.ResolveBindingFilePath("", os.Getenv)
			if err != nil {
				return reportError(stderr, err)
			}
			cfg.Dynamic, cfg.BindingPath = true, bindingPath
			cfg.ProfileDir = resolveHostProfileDir(cfg.Host, *profile)
		} else if runtimeCfg, err := readRuntimeNoCWD(explicitConfig); err == nil {
			cfg.GatewayURL = firstNonempty(cfg.GatewayURL, runtimeCfg.GatewayURL)
			if cfg.Host != "" {
				cfg.KeyFile = firstNonempty(cfg.KeyFile, runtimeCfg.agentKeyFile(cfg.Host))
			}
		}
	}
	if !processing && !cfg.Dynamic {
		if err := hooks.ValidateGatewayURL(cfg.GatewayURL); err != nil {
			return reportError(stderr, fmt.Errorf("invalid gateway URL: %w", err))
		}
		if cfg.KeyFile == "" || !filepath.IsAbs(cfg.KeyFile) {
			return reportError(stderr, errors.New("absolute --key-file path is required"))
		}
	}
	return reportError(stderr, serveMCPStdio(ctx, stdin, stdout, cfg))
}

func serveMCPStdio(ctx context.Context, stdin io.Reader, stdout io.Writer, cfg mcpBridgeConfig) error {
	if cfg.Timeout <= 0 {
		cfg.Timeout = mcpDefaultTimeout
	}
	client := cfg.Client
	if client == nil {
		tr := &http.Transport{
			Proxy:               nil,
			MaxIdleConnsPerHost: mcpMaxConcurrency,
			IdleConnTimeout:     30 * time.Second,
		}
		defer tr.CloseIdleConnections()
		client = &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if !cfg.Processing && !cfg.Dynamic {
		var err error
		cfg.GatewayURL, err = mcpEndpoint(cfg.GatewayURL)
		if err != nil {
			return err
		}
	}

	reader := bufio.NewReaderSize(stdin, 64*1024)
	var (
		writeMu  sync.Mutex
		writeErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, mcpMaxConcurrency)
	)
	writeLine := func(line []byte) {
		if len(line) == 0 {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if writeErr != nil {
			return
		}
		if _, err := stdout.Write(line); err != nil {
			writeErr = err
			return
		}
		if line[len(line)-1] != '\n' {
			if _, err := stdout.Write([]byte{'\n'}); err != nil {
				writeErr = err
			}
		}
	}

	for {
		if ctx.Err() != nil {
			break
		}
		line, tooLong, eof, err := readBoundedLine(reader, mcpMaxFrameBytes)
		if err != nil {
			wg.Wait()
			return err
		}
		trimmed := bytes.TrimSpace(line)
		if tooLong {
			writeLine(mcpErrorJSON(nil, -32600, "Request too large"))
			if eof {
				break
			}
			continue
		}
		if len(trimmed) == 0 {
			if eof {
				break
			}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return nil
		}
		wg.Go(func() {
			defer func() { <-sem }()
			raw := trimmed
			if cfg.Processing {
				writeLine(handleProcessingMCP(raw))
				return
			}
			if !utf8.Valid(raw) || !json.Valid(raw) {
				writeLine(mcpErrorJSON(nil, -32700, "Parse error"))
				return
			}
			endpoint, token, err := cfg.credentials()
			if err != nil {
				message := "Memlane MCP key unavailable"
				if cfg.Dynamic {
					message = "Memlane MCP binding unavailable"
				}
				writeLine(mcpErrorForFrame(raw, -32001, message))
				return
			}
			writeLine(forwardMCPFrame(ctx, client, endpoint, token, cfg.Timeout, raw))
		})
		if eof {
			break
		}
	}
	wg.Wait()
	return writeErr
}

func readBoundedLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, eof bool, err error) {
	var buf bytes.Buffer
	for {
		chunk, sliceErr := r.ReadSlice('\n')
		if !tooLong {
			if buf.Len()+len(chunk) > limit {
				tooLong = true
				buf.Reset()
			} else {
				buf.Write(chunk)
			}
		}
		if sliceErr == nil {
			return buf.Bytes(), tooLong, false, nil
		}
		if errors.Is(sliceErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(sliceErr, io.EOF) {
			return buf.Bytes(), tooLong, true, nil
		}
		return nil, false, false, sliceErr
	}
}

func forwardMCPFrame(ctx context.Context, client *http.Client, endpoint, token string, timeout time.Duration, raw []byte) []byte {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", token)

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusNoContent:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return mcpErrorForFrame(raw, -32001, "Memlane MCP authentication failed")
	case http.StatusRequestEntityTooLarge:
		return mcpErrorForFrame(raw, -32600, "Request too large")
	case http.StatusOK:
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
		if readErr != nil || len(body) > mcpMaxResponseBytes {
			return mcpErrorForFrame(raw, -32603, "Memlane gateway response invalid")
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			return nil
		}
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmed); err != nil {
			return mcpErrorForFrame(raw, -32603, "Memlane gateway response invalid")
		}
		return compacted.Bytes()
	default:
		return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
	}
}

func handleProcessingMCP(raw []byte) []byte {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return mcpErrorJSON(nil, -32700, "Parse error")
	}
	return mcpFrameReply(raw, handleProcessingSingle)
}

func validMCPID(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	first := raw[0]
	return first == '"' || first == '-' || (first >= '0' && first <= '9')
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func parseMCPRequest(raw []byte) (req mcpRequest, ok bool) {
	invalid := len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &req) != nil || req.JSONRPC != "2.0" || req.Method == "" || !validMCPID(req.ID)
	return req, !invalid
}

func handleProcessingSingle(raw []byte) []byte {
	req, ok := parseMCPRequest(raw)
	if !ok {
		return mcpErrorJSON(nil, -32600, "Invalid Request")
	}
	if req.ID == nil {
		return nil
	}
	switch req.Method {
	case "initialize":
		version := "2025-03-26"
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) == nil {
			if params.ProtocolVersion == "2024-11-05" || params.ProtocolVersion == "2025-03-26" {
				version = params.ProtocolVersion
			}
		}
		return mcpResultJSON(req.ID, map[string]any{
			"protocolVersion": version,
			"serverInfo":      map[string]string{"name": "memlane", "version": "1.0.0"},
			"capabilities":    map[string]any{"tools": map[string]bool{"listChanged": false}},
		})
	case "ping", "notifications/initialized":
		return mcpResultJSON(req.ID, struct{}{})
	case "tools/list":
		return mcpResultJSON(req.ID, map[string]any{"tools": []any{}})
	case "tools/call":
		return mcpResultJSON(req.ID, map[string]any{
			"isError": true,
			"content": []map[string]string{{"type": "text", "text": "Memlane tools are disabled during processing sessions"}},
		})
	default:
		return mcpErrorJSON(req.ID, -32601, "Method not found")
	}
}

func mcpErrorForFrame(raw []byte, code int, message string) []byte {
	return mcpFrameReply(raw, func(item []byte) []byte {
		req, ok := parseMCPRequest(item)
		if !ok {
			return mcpErrorJSON(nil, -32600, "Invalid Request")
		}
		if req.ID == nil {
			return nil
		}
		return mcpErrorJSON(req.ID, code, message)
	})
}

func mcpFrameReply(raw []byte, reply func([]byte) []byte) []byte {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] != '[' {
		return reply(raw)
	}
	var batch []json.RawMessage
	if json.Unmarshal(raw, &batch) != nil || len(batch) == 0 {
		return mcpErrorJSON(nil, -32600, "Invalid Request")
	}
	replies := make([]json.RawMessage, 0, len(batch))
	for _, item := range batch {
		if response := reply(bytes.TrimSpace(item)); len(response) > 0 {
			replies = append(replies, response)
		}
	}
	if len(replies) == 0 {
		return nil
	}
	out, _ := json.Marshal(replies)
	return out
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

func mcpResultJSON(id json.RawMessage, result any) []byte {
	out, _ := json.Marshal(mcpResponse{JSONRPC: "2.0", ID: id, Result: result})
	return out
}

func mcpErrorJSON(id json.RawMessage, code int, message string) []byte {
	out, _ := json.Marshal(mcpResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: code, Message: message}})
	return out
}
