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
	"syscall"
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

func (cfg mcpBridgeConfig) credentials() (string, string, error) {
	if !cfg.Dynamic {
		token, err := hooks.ReadPrivateKeyFile(cfg.KeyFile)
		return cfg.GatewayURL, token, err
	}
	_, entry, token, found, err := hooks.ResolveHookBinding(cfg.BindingPath, cfg.Host, cfg.ProfileDir)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errors.New("host binding entry not found")
	}
	endpoint, err := mcpEndpoint(entry.GatewayURL)
	return endpoint, token, err
}

func mcpEndpoint(gatewayURL string) (string, error) {
	addr, err := loopbackAddress(gatewayURL)
	return "http://" + addr + "/mcp", err
}

func runMCP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := commandFlags("mcp", stderr)
	var cfg mcpBridgeConfig
	gatewayFlags(flags, &cfg.GatewayURL, &cfg.KeyFile)
	configPath := flags.String("config", "", "runtime configuration fallback")
	host := flags.String("host", "", "host name when resolving binding or runtime config")
	profile := flags.String("profile", "", "explicit host profile directory")
	flags.DurationVar(&cfg.Timeout, "timeout", mcpDefaultTimeout, "gateway request timeout")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}
	cfg.Processing = os.Getenv("MEMLANE_PROCESSING_SESSION") == "1"
	cfg.Host = hooks.CanonicalHost(*host)
	cfg.GatewayURL, cfg.KeyFile = strings.TrimSpace(cfg.GatewayURL), strings.TrimSpace(cfg.KeyFile)
	explicitConfig := strings.TrimSpace(*configPath)
	if !cfg.Processing && (cfg.GatewayURL == "" || cfg.KeyFile == "") {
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
	if !cfg.Processing && !cfg.Dynamic {
		if err := hooks.ValidateGatewayURL(cfg.GatewayURL); err != nil {
			return reportError(stderr, fmt.Errorf("invalid gateway URL: %w", err))
		}
		if !filepath.IsAbs(cfg.KeyFile) {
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
		transport := &http.Transport{MaxIdleConnsPerHost: mcpMaxConcurrency, IdleConnTimeout: 30 * time.Second}
		defer transport.CloseIdleConnections()
		client = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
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
	defer wg.Wait()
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

	for eof := false; !eof && ctx.Err() == nil; {
		line, tooLong, atEOF, err := readBoundedLine(reader, mcpMaxFrameBytes)
		if err != nil {
			return err
		}
		eof = atEOF
		if tooLong {
			writeLine(mcpErrorJSON(nil, -32600, "Request too large"))
			continue
		}
		raw := bytes.TrimSpace(line)
		if len(raw) == 0 {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		wg.Go(func() {
			defer func() { <-sem }()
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
	}
	wg.Wait()
	return writeErr
}

func readBoundedLine(r *bufio.Reader, limit int) (line []byte, tooLong, eof bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			tooLong = len(line)+len(chunk) > limit
			if tooLong {
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == nil:
			return line, tooLong, false, nil
		case errors.Is(err, io.EOF):
			return line, tooLong, true, nil
		default:
			return nil, false, false, err
		}
	}
}

var mcpConnRefusedBackoffs = []time.Duration{
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	800 * time.Millisecond,
	1000 * time.Millisecond,
	1500 * time.Millisecond,
	2000 * time.Millisecond,
}

func forwardMCPFrame(ctx context.Context, client *http.Client, endpoint, token string, timeout time.Duration, raw []byte) []byte {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		resp *http.Response
		err  error
	)
	for attempt := 0; ; attempt++ {
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if reqErr != nil {
			return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Api-Key", token)

		resp, err = client.Do(req)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, syscall.ECONNREFUSED) || attempt >= len(mcpConnRefusedBackoffs) {
			return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
		}
		timer := time.NewTimer(mcpConnRefusedBackoffs[attempt])
		select {
		case <-reqCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return nil
			}
			return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
		case <-timer.C:
		}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusNoContent:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return mcpErrorForFrame(raw, -32001, "Memlane MCP authentication failed")
	case http.StatusRequestEntityTooLarge:
		return mcpErrorForFrame(raw, -32600, "Request too large")
	}
	if resp.StatusCode != http.StatusOK {
		return mcpErrorForFrame(raw, -32603, "Memlane gateway unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
	var compacted bytes.Buffer
	if err != nil || len(body) > mcpMaxResponseBytes {
		return mcpErrorForFrame(raw, -32603, "Memlane gateway response invalid")
	}
	if body = bytes.TrimSpace(body); len(body) != 0 && json.Compact(&compacted, body) != nil {
		return mcpErrorForFrame(raw, -32603, "Memlane gateway response invalid")
	}
	return compacted.Bytes()
}

func handleProcessingMCP(raw []byte) []byte {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return mcpErrorJSON(nil, -32700, "Parse error")
	}
	return mcpFrameReply(raw, handleProcessingRequest)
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

func mcpReply(raw []byte, respond func(mcpRequest) []byte) []byte {
	var req mcpRequest
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &req) != nil ||
		req.JSONRPC != "2.0" || req.Method == "" || !validMCPID(req.ID) {
		return mcpErrorJSON(nil, -32600, "Invalid Request")
	}
	if req.ID == nil {
		return nil
	}
	return respond(req)
}

func handleProcessingRequest(req mcpRequest) []byte {
	switch req.Method {
	case "initialize":
		version := "2025-03-26"
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) == nil && params.ProtocolVersion == "2024-11-05" {
			version = params.ProtocolVersion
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
	return mcpFrameReply(raw, func(req mcpRequest) []byte {
		return mcpErrorJSON(req.ID, code, message)
	})
}

func mcpFrameReply(raw []byte, reply func(mcpRequest) []byte) []byte {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] != '[' {
		return mcpReply(raw, reply)
	}
	var batch []json.RawMessage
	if json.Unmarshal(raw, &batch) != nil || len(batch) == 0 {
		return mcpErrorJSON(nil, -32600, "Invalid Request")
	}
	replies := make([]json.RawMessage, 0, len(batch))
	for _, item := range batch {
		if response := mcpReply(bytes.TrimSpace(item), reply); response != nil {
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
