package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

const nativeTestManagement = "native-management-token-for-tests"

func writeNativeRuntime(t *testing.T, path string, fields map[string]any) string {
	t.Helper()
	require(t, os.MkdirAll(filepath.Dir(path), 0o700))
	raw, err := json.Marshal(fields)
	require(t, err)
	require(t, os.WriteFile(path, raw, 0o600))
	return path
}

func TestResolveNativeRuntime(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Chdir(base)
	library := filepath.Join(base, "home", ".memlane", "library")
	require(t, os.MkdirAll(library, 0o700))
	link := filepath.Join(base, "alias")
	require(t, os.Symlink(library, link))
	daily := filepath.Join(base, ".local", "daily")
	config := filepath.Join(base, ".local", "daily-native", "runtime.json")
	writeNativeRuntime(t, filepath.Join(daily, "runtime.json"), map[string]any{"official_data": "custom-store"})
	const url = "http://127.0.0.1:18890"

	for _, tc := range []struct {
		name, store, official, gateway, wantError string
	}{
		{"missing store", "", library, url, "explicit absolute store_root"},
		{"relative store", "native-store", "", url, "explicit absolute store_root"},
		{"missing gateway", filepath.Join(base, "native-store"), "", "", "explicit gateway_url"},
		{"remote gateway", filepath.Join(base, "native-store"), "", "http://example.com:18890", "gateway"},
		{"library", library, "", url, "overlaps with Cognee library"},
		{"symlink", link, "", url, "overlaps with Cognee library"},
		{"symlink with missing tail", filepath.Join(link, "a", "b"), "", url, "overlaps with Cognee library"},
		{"ancestor", filepath.Dir(library), "", url, "overlaps with Cognee library"},
		{"child", filepath.Join(library, "child"), "", url, "overlaps with Cognee library"},
		{"daily", filepath.Join(daily, "official-store", "child"), "", url, "overlaps with Cognee library"},
		{"configured daily", filepath.Join(daily, "custom-store"), "", url, "overlaps with Cognee library"},
		{"conflicting official data", filepath.Join(base, "native-store"), library, url, "separate official_data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeNativeRuntime(t, config, map[string]any{
				"engine": "native", "store_root": tc.store, "official_data": tc.official, "gateway_url": tc.gateway,
			})
			cfg, err := readRuntime(path)
			require(t, err)
			if _, err = resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("resolveRuntime error = %v, want %q", err, tc.wantError)
			}
		})
	}

	root := filepath.Join(base, "native-store")
	path := writeNativeRuntime(t, config, map[string]any{
		"engine": "native", "store_root": root, "official_data": root, "gateway_url": url,
		"embedding": map[string]any{"api_key_file": "embedding.token"},
	})
	cfg, err := readRuntime(path)
	require(t, err)
	if len(cfg.Embedding) == 0 {
		t.Fatalf("expected legacy embedding raw JSON to be preserved for deprecation logging")
	}
	got, err := resolveRuntime(cfg)
	require(t, err)
	canonicalBase, err := filepath.EvalSymlinks(base)
	require(t, err)
	canonicalRoot := filepath.Join(canonicalBase, "native-store")
	want := resolvedRuntime{Engine: "native", CanonicalStoreRoot: canonicalRoot, OwnerLockDir: canonicalRoot,
		GatewayURL: url, NativeDBPath: filepath.Join(canonicalRoot, "memory.sqlite3"),
		GovernanceDBPath: filepath.Join(canonicalRoot, "memlane.sqlite3")}
	if got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}

	for _, flag := range [][]string{{"--engine-url", "http://127.0.0.1:18789"}, {"--no-engine-spawn"}} {
		var stderr bytes.Buffer
		code := runDaemon(t.Context(), append([]string{"--config", path}, flag...), io.Discard, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "native engine does not support --engine-url or --no-engine-spawn attach mode") {
			t.Fatalf("%v returned %d: %s", flag, code, stderr.String())
		}
	}
	overridePath := writeNativeRuntime(t, config, map[string]any{"engine": "native"})
	var stderr bytes.Buffer
	code := runDaemon(t.Context(), []string{"--config", overridePath, "--listen", "127.0.0.1:18890",
		"--store-root", root, "--no-engine-spawn"}, io.Discard, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "attach mode") {
		t.Fatalf("native CLI overrides returned %d: %s", code, stderr.String())
	}

	invalid := writeNativeRuntime(t, config, map[string]any{"engine": "native", "store_root": library, "gateway_url": url})
	for _, command := range []string{"start", "status", "open", "stop", "recover"} {
		stderr.Reset()
		if code := runDev(t.Context(), []string{command, "--config", invalid}, io.Discard, &stderr); code != 1 ||
			!strings.Contains(stderr.String(), "overlaps with Cognee library") {
			t.Fatalf("dev %s returned %d: %s", command, code, stderr.String())
		}
	}

	defaultPath := writeNativeRuntime(t, config, map[string]any{
		"python": 42, "engine_url": false, "service_url": []string{"ignored"},
		"engine_config": map[string]any{"ignored": true},
	})
	defaultCfg, err := readRuntime(defaultPath)
	require(t, err)
	defaultRuntime, err := resolveRuntime(defaultCfg)
	require(t, err)
	if defaultRuntime.Engine != "native" ||
		defaultRuntime.CanonicalStoreRoot != filepath.Join(canonicalBase, "home", ".memlane", "library-native") ||
		defaultRuntime.GatewayURL != "http://127.0.0.1:18790" {
		t.Fatalf("default runtime = %+v", defaultRuntime)
	}
	legacyPath := writeNativeRuntime(t, config, map[string]any{"official_data": "legacy"})
	legacyCfg, err := readRuntime(legacyPath)
	require(t, err)
	if _, err := resolveRuntime(legacyCfg); err == nil || !strings.Contains(err.Error(), "legacy Cognee store") {
		t.Fatalf("official_data-only runtime error = %v", err)
	}
}

func TestNativeAppRuntimeConfig(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	dir := filepath.Join(base, "isolated")
	require(t, os.Mkdir(dir, 0o700))
	link := filepath.Join(base, "alias")
	require(t, os.Symlink(dir, link))
	url := "http://127.0.0.1:18890"
	path := writeNativeRuntime(t, filepath.Join(base, "config", "runtime.json"), map[string]any{
		"engine": "native", "store_root": link, "gateway_url": url, "management_token_file": "management.token",
	})
	for _, explicit := range []bool{true, false} {
		t.Run(map[bool]string{true: "explicit", false: "environment"}[explicit], func(t *testing.T) {
			flagPath := path
			if !explicit {
				flagPath = ""
				t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", path)
			}
			configuration := appRuntimePath(flagPath)
			cfg, resolved, configErr, err := loadAppRuntimeConfig(configuration, configuration == "")
			require(t, err)
			require(t, configErr)
			canonical, err := filepath.EvalSymlinks(dir)
			require(t, err)
			if cfg.ServiceURL != "" || cfg.ProjectControl == nil || cfg.ProjectControl.URL != url ||
				cfg.ProjectControl.ManagementTokenFile != filepath.Join(filepath.Dir(path), "management.token") ||
				resolved.CanonicalStoreRoot != canonical {
				t.Fatalf("desktop runtime config = %+v, resolved = %+v", cfg, resolved)
			}
			lock, acquired, err := acquireAppInstanceLock(configuration, resolved.CanonicalStoreRoot)
			require(t, err)
			if !acquired {
				t.Fatal("native app instance lock unavailable")
			}
			t.Cleanup(func() { require(t, lock.Release()) })
			_, err = os.Stat(filepath.Join(dir, appInstanceLockFilename))
			require(t, err)
			if _, err := os.Stat(filepath.Join(base, ".memlane")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("app touched default library: %v", err)
			}
		})
	}
}

func TestNativeGatewayStack(t *testing.T) {
	t.Setenv("MEMLANE_RUNTIME_RESOURCES", "")
	root := t.TempDir()
	dbPath := filepath.Join(root, "memory.sqlite3")
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	stack, err := MountGatewayStack(StackConfig{Store: store, ManagementToken: nativeTestManagement,
		Native: &native.Config{DBPath: dbPath, StorePath: root}})
	require(t, err)
	eng, ok := stack.EngineCloser.(*native.Engine)
	if !ok {
		t.Fatalf("closer type = %T", stack.EngineCloser)
	}
	t.Cleanup(func() { require(t, eng.Close()) })
	ctx := t.Context()
	stack.Gateway.SetManagedEngineGate(false)
	var settled atomic.Bool
	runNativeStartup(ctx, stack.Gateway, &settled, time.Second)
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require(t, stack.Gateway.Shutdown(stop))
		require(t, stack.Profiles.Close(stop))
	})
	handler := stack.Gateway.Handler()
	assertNativeSetupHealth(t, nativeHandlerRequest(t, handler, "GET", "/api/health", "", 200))
	caps := asObject(t, nativeHandlerRequest(t, handler, "GET", "/api/capabilities", "", 200)["capabilities"])
	if codeSearch, ok := caps["code_search"].(bool); ok && codeSearch {
		t.Fatalf("capabilities.code_search = %#v (present=%v), want false", caps["code_search"], ok)
	}
	if caps["tool_graph"] != true || caps["file_sync"] != true ||
		!reflect.DeepEqual(caps["search_modes"], []any{"chunks", "hybrid", "graph"}) {
		t.Fatalf("capabilities = %v", caps)
	}
	monitor := nativeHandlerRequest(t, handler, "GET", "/v1/runtime/monitor", "", 200)
	if mode := monitor["vector_mode"]; (mode != nil && mode != "") || asObject(t, monitor["inbox"])["extraction_paused"] != true ||
		asObject(t, monitor["engine"])["mode"] != "setup_ready" {
		t.Fatalf("initial monitor = %v", monitor)
	}

	require(t, store.UpsertProject(ctx, domain.Project{ID: "native-project", Name: "Native", DatasetID: "native-dataset"}))
	const legacyPayload = `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
	legacy, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "native-project", DatasetID: "native-dataset", MessageID: "legacy", AgentID: "agent", SessionID: "legacy-session",
		Kind: "capture_trace", PayloadJSON: legacyPayload,
	})
	require(t, err)
	worked, err := stack.Gateway.Inbox().ProcessOnce(ctx)
	require(t, err)
	item, err := store.GetInboxItem(ctx, legacy.ID)
	require(t, err)
	if worked || item.Status != "pending" || item.LastError != "" || item.PayloadJSON != legacyPayload {
		t.Fatalf("legacy tool graph with no active model: worked=%v item=%+v", worked, item)
	}

	codeIndex := nativeHandlerRequest(t, handler, "POST", "/api/projects/native-project/code-index", "{}", 501)
	if codeIndex["error"] != "unsupported_capability" {
		t.Fatalf("code-index = %v", codeIndex)
	}
	preview := nativeHandlerRequest(t, handler, "GET", "/api/projects/native-project/tool-graph/preview", "", 200)
	if preview["supported"] != true {
		t.Fatalf("preview = %v", preview)
	}
	out := nativeHandlerRequest(t, handler, "POST", "/api/projects/native-project/tool-graph", "{}", 400)
	if out["error"] != "invalid_tool_graph_request" {
		t.Fatalf("tool graph = %v", out)
	}

	applied, err := eng.ApplyModel(ctx, engine.ApplyModelRequest{OperationID: "native-test-apply",
		GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "test-model"}})
	require(t, err)
	state, err := eng.Health(ctx)
	require(t, err)
	if !applied.Applied || state.Mode != "ready" || state.ModelDigest == "" || state.ModelDigest != applied.ModelDigest {
		t.Fatalf("apply = %+v, health = %+v", applied, state)
	}
	info, err := os.Stat(dbPath)
	require(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("memory DB permissions = %o", info.Mode().Perm())
	}
	stop, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require(t, stack.Gateway.Shutdown(stop))
	require(t, stack.Profiles.Close(stop))
	require(t, eng.Close())
	if _, err := eng.Health(ctx); !errors.Is(err, native.ErrEngineClosed) {
		t.Fatalf("health after close = %v", err)
	}
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL remains after clean close: %v", err)
	}
	reopened, err := native.Open(ctx, native.Config{DBPath: dbPath})
	require(t, err)
	defer func() { require(t, reopened.Close()) }()
	status, err := reopened.ModelStatus(ctx)
	require(t, err)
	if status.ModelDigest != applied.ModelDigest {
		t.Fatalf("model digest after reopening = %q", status.ModelDigest)
	}
}

func nativeHandlerRequest(t *testing.T, h http.Handler, method, path, body string, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+nativeTestManagement)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
	}
	var result map[string]any
	require(t, json.Unmarshal(rec.Body.Bytes(), &result))
	return result
}

func assertNativeSetupHealth(t *testing.T, health map[string]any) {
	t.Helper()
	if health["status"] != "ready" || health["engine_ok"] != true || health["setup_required"] != true {
		t.Fatalf("native setup health = %v", health)
	}
}

func TestNativeDaemonLoopback(t *testing.T) {
	t.Setenv("MEMLANE_RUNTIME_RESOURCES", "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("loopback bind denied: %v", err)
		}
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String()
	require(t, listener.Close())
	dir := t.TempDir()
	token := filepath.Join(dir, "management.token")
	require(t, os.WriteFile(token, []byte(nativeTestManagement), 0o600))
	root := filepath.Join(dir, "store")
	path := writeNativeRuntime(t, filepath.Join(dir, "runtime.json"), map[string]any{
		"engine": "native", "store_root": root, "gateway_url": url, "management_token_file": token,
		"engine_config": "nonexistent-python-runtime.json",
	})
	cfg, err := readRuntime(path)
	require(t, err)
	resolved, err := resolveRuntime(cfg)
	require(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveResolvedDaemon(ctx, cfg, resolved, false, io.Discard) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require(t, err)
		case <-time.After(6 * time.Second):
			t.Error("native daemon did not stop")
		}
		if _, err := os.Stat(resolved.NativeDBPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("native daemon left behind a WAL: %v", err)
		}
	})
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, "GET", url+"/api/health", nil)
		require(t, err)
		req.Header.Set("Authorization", "Bearer "+nativeTestManagement)
		res, err := client.Do(req)
		if err == nil {
			var health map[string]any
			decodeErr := json.NewDecoder(res.Body).Decode(&health)
			require(t, res.Body.Close())
			if decodeErr == nil && res.StatusCode == 200 && health["setup_required"] == true {
				assertNativeSetupHealth(t, health)
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("native daemon did not reach setup-ready health")
}

func TestNativeBridgeSharesCompletionSlots(t *testing.T) {
	root := t.TempDir()
	traeHome := filepath.Join(root, ".trae")
	require(t, os.MkdirAll(filepath.Join(traeHome, "cli"), 0o700))
	require(t, os.WriteFile(filepath.Join(traeHome, "cli", "auth.json"), []byte(`{"token":"fake"}`), 0o600))
	require(t, os.WriteFile(filepath.Join(traeHome, "traecli.toml"), []byte("model = \"test-model\"\nmodel_provider = \"trae\"\n"), 0o600))
	executable := filepath.Join(root, "traecli")
	require(t, os.WriteFile(executable, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	discovery := agents.DiscoveryOptions{
		Home: root, AppDirs: []string{}, Environ: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "traecli" {
				return executable, nil
			}
			return "", os.ErrNotExist
		},
	}
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	require(t, err)
	defer func() { require(t, store.Close()) }()
	started := make(chan *bridge.ParsedRequest, 1)
	release := make(chan struct{})
	var probeCalls atomic.Int32
	exec, err := completion.NewExecutor(completion.ExecutorConfig{
		MaxConcurrency: 1,
		Gate:           activeProfileGate{store: store, discovery: discovery},
		Executor: func(ctx context.Context, _ bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			switch {
			case strings.Contains(req.Prompt, "Hold this slot"):
				started <- req
				select {
				case <-release:
					return `{"ok":true}`, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			case strings.Contains(req.Prompt, "8743"):
				probeCalls.Add(1)
				return `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`, nil
			case req.OriginalSchema != nil:
				probeCalls.Add(1)
				return `{"ok":true,"summary":"Schema check passed."}`, nil
			default:
				probeCalls.Add(1)
				return "OK", nil
			}
		},
	})
	require(t, err)
	completer := bridgeCompleter{executor: exec, discovery: discovery}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	eng, err := native.Open(ctx, native.Config{DBPath: filepath.Join(root, "memory.sqlite3"), Completer: completer})
	require(t, err)
	defer func() { require(t, eng.Close()) }()
	gw, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Models: eng, ManagementToken: nativeTestManagement,
		InProcessBridge: true, DiscoveryOptions: discovery,
		ProbeRuntime: map[string]any{"output_language": "en"},
	})
	require(t, err)
	defer func() { require(t, gw.Shutdown(context.Background())) }()
	_, err = store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "candidate", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX,
		Model: "test-model",
	}, "")
	require(t, err)

	handler := gw.Handler()
	const candidate = `{"profile_id":"candidate","revision":1}`
	accepted := nativeHandlerRequest(t, handler, "POST", "/v1/generation/validations", candidate, http.StatusAccepted)
	op, _ := accepted["operation_id"].(string)
	if op == "" {
		t.Fatalf("missing validation operation: %v", accepted)
	}
	for {
		result := nativeHandlerRequest(t, handler, "GET", "/v1/generation/validations/"+op, "", http.StatusOK)
		if result["status"] != "running" {
			if result["status"] != "passed" || result["plain_passed"] != true ||
				result["schema_passed"] != true || result["quality_passed"] != true || probeCalls.Load() != 3 {
				t.Fatalf("in-process candidate validation = %v, executor calls = %d", result, probeCalls.Load())
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("candidate validation did not finish: %v", result)
		case <-time.After(10 * time.Millisecond):
		}
	}
	nativeHandlerRequest(t, handler, "POST", "/v1/generation/handoffs", candidate, http.StatusOK)
	state, err := store.GetGenerationConfiguration(ctx)
	require(t, err)
	if state.ActiveProfileID != "candidate" || state.ActiveRevision != 1 {
		t.Fatalf("candidate was not activated: %+v", state)
	}
	server, err := completion.NewServer(completion.Config{Token: nativeTestManagement, SharedExecutor: exec})
	require(t, err)

	temp, tokens := 0.0, 0
	call := native.CompletionRequest{
		GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "test-model", "endpoint": gateway.InProcessBridgeEndpoint},
		Messages:         []native.CompletionMessage{{Role: "system", Content: "System message"}, {Role: "user", Content: "Hold this slot"}},
		SchemaName:       "NativeTest", JSONSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
		Temperature: &temp, MaxTokens: &tokens,
	}
	wire, err := bridgeCompletionRequest("test-model", call)
	require(t, err)
	var payload map[string]any
	require(t, json.Unmarshal(wire.RawBody, &payload))
	if payload["temperature"] != float64(0) || payload["max_tokens"] != float64(0) ||
		asObject(t, asObject(t, payload["response_format"])["json_schema"])["name"] != "NativeTest" {
		t.Fatalf("native completion payload = %s", wire.RawBody)
	}
	withoutTuning := call
	withoutTuning.Temperature, withoutTuning.MaxTokens = nil, nil
	wire, err = bridgeCompletionRequest("test-model", withoutTuning)
	require(t, err)
	if bytes.Contains(wire.RawBody, []byte(`"temperature"`)) || bytes.Contains(wire.RawBody, []byte(`"max_tokens"`)) {
		t.Fatalf("unexpected defaults in completion payload = %s", wire.RawBody)
	}
	type outcome struct {
		result native.CompletionResponse
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := completer.Complete(ctx, call)
		done <- outcome{res, err}
	}()
	select {
	case parsed := <-started:
		if parsed.System != "System message" || parsed.OriginalSchema == nil ||
			parsed.Sampling.Temperature == nil || *parsed.Sampling.Temperature != 0 ||
			parsed.Sampling.MaxOutputTokens == nil || *parsed.Sampling.MaxOutputTokens != 0 {
			t.Fatalf("parsed completion = %+v", parsed)
		}
	case got := <-done:
		t.Fatalf("direct completion returned before acquiring a slot: %+v", got)
	case <-ctx.Done():
		t.Fatal("direct completion did not enter the executor")
	}

	const body = `{"model":"test-model","messages":[{"role":"user","content":"Hello"}]}`
	reqCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	req := httptest.NewRequestWithContext(reqCtx, "POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+nativeTestManagement)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "bridge_busy") {
		t.Fatalf("HTTP took an already occupied slot: %d %s", rec.Code, rec.Body.String())
	}
	close(release)
	select {
	case got := <-done:
		require(t, got.err)
		if got.result.Content != `{"ok":true}` || got.result.RequestID == "" {
			t.Fatalf("direct completion = %+v", got.result)
		}
	case <-ctx.Done():
		t.Fatal("direct completion did not finish")
	}
	nativeHandlerRequest(t, server.Handler(), "POST", "/v1/chat/completions", body, 200)
}

func TestNativeStoreRejectsMissingCaseVariant(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS path comparison")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, path := range []string{".memlane/Library", ".MEMLANE/LiBrArY/child"} {
		root := filepath.Join(home, path)
		cfg := runtimeConfig{Engine: "native", ExplicitStore: root,
			ExplicitGateway: "http://127.0.0.1:18890", GatewayURL: "http://127.0.0.1:18890"}
		if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
			t.Fatalf("resolve %q: %v", root, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(home, ".memlane")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolution created a directory: %v", err)
	}
}

func TestNativeDaemonRejectsStoreSymlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, ".memlane", "library")
	require(t, os.MkdirAll(library, 0o700))
	target := filepath.Join(library, "memlane.sqlite3")
	oldStore, err := domain.OpenStore(target)
	require(t, err)
	require(t, oldStore.Close())
	require(t, os.Chmod(target, 0o644))
	before, err := os.ReadFile(target)
	require(t, err)
	for _, name := range []string{"memlane.sqlite3", "memlane.sqlite3-wal", "memlane.sqlite3-shm",
		"memory.sqlite3", "memory.sqlite3-wal", "memory.sqlite3-shm", ".service-owner", appInstanceLockFilename} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			require(t, os.Mkdir(dir, 0o700))
			cfg := runtimeConfig{Engine: "native", ExplicitStore: dir, ManagementTokenFile: filepath.Join(dir, "token"),
				ExplicitGateway: "http://127.0.0.1:18890", GatewayURL: "http://127.0.0.1:18890"}
			require(t, os.WriteFile(cfg.ManagementTokenFile, []byte(nativeTestManagement), 0o600))
			resolved, err := resolveRuntime(cfg)
			require(t, err)
			require(t, os.Symlink(target, filepath.Join(dir, name)))
			if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("resolve runtime: %v", err)
			}
			if err := serveResolvedDaemon(t.Context(), cfg, resolved, false, io.Discard); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("serve daemon with link added after resolution: %v", err)
			}
			info, err := os.Stat(target)
			require(t, err)
			data, err := os.ReadFile(target)
			require(t, err)
			if info.Mode().Perm() != 0o644 || !bytes.Equal(data, before) {
				t.Fatalf("Cognee target changed: mode=%o identical=%v", info.Mode().Perm(), bytes.Equal(data, before))
			}
		})
	}
}

func TestNativeDaemonRejectsCogneeStoreHardLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, ".memlane", "library")
	require(t, os.MkdirAll(library, 0o700))
	oldCogneeDB := filepath.Join(library, "memlane.sqlite3")
	oldStore, err := domain.OpenStore(oldCogneeDB)
	require(t, err)
	require(t, oldStore.Close())
	require(t, os.Chmod(oldCogneeDB, 0o644))
	before, err := os.ReadFile(oldCogneeDB)
	require(t, err)

	nativeStoreRoot := filepath.Join(t.TempDir(), "store")
	require(t, os.Mkdir(nativeStoreRoot, 0o700))
	cfg := runtimeConfig{Engine: "native", ExplicitStore: nativeStoreRoot,
		ManagementTokenFile: filepath.Join(nativeStoreRoot, "token"),
		ExplicitGateway:     "http://127.0.0.1:18890", GatewayURL: "http://127.0.0.1:18890"}
	require(t, os.WriteFile(cfg.ManagementTokenFile, []byte(nativeTestManagement), 0o600))
	resolved, err := resolveRuntime(cfg)
	require(t, err)
	require(t, os.Link(oldCogneeDB, filepath.Join(nativeStoreRoot, "memlane.sqlite3")))
	if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("resolve runtime: %v", err)
	}
	if err := serveResolvedDaemon(t.Context(), cfg, resolved, false, io.Discard); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("serve daemon with hard link added after resolution: %v", err)
	}
	info, err := os.Stat(oldCogneeDB)
	require(t, err)
	after, err := os.ReadFile(oldCogneeDB)
	require(t, err)
	if info.Mode().Perm() != 0o644 || !bytes.Equal(after, before) {
		t.Fatalf("Cognee target changed: mode=%o identical=%v", info.Mode().Perm(), bytes.Equal(after, before))
	}
}

func TestDaemonIgnoresLegacyEmbeddingConfigGracefully(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "native-store")
	config := filepath.Join(dir, "runtime.json")
	path := writeNativeRuntime(t, config, map[string]any{
		"engine":        "native",
		"store_root":    root,
		"official_data": root,
		"gateway_url":   "http://127.0.0.1:18790",
		"embedding": map[string]any{
			"provider":     "openai",
			"base_url":     "http://127.0.0.1:11434/v1",
			"model":        "text-embedding-3-small",
			"api_key_file": "/nonexistent/legacy-embedding.token",
		},
	})
	cfg, err := readRuntime(path)
	require(t, err)
	got, err := resolveRuntime(cfg)
	require(t, err)
	if got.Engine != "native" {
		t.Fatalf("resolved engine = %q, want native", got.Engine)
	}
}

type retryNativeEngine struct {
	*native.Engine
	reachable atomic.Bool
	projected atomic.Bool
}

func (e *retryNativeEngine) Health(ctx context.Context) (engine.HealthStatus, error) {
	if !e.reachable.Load() {
		return engine.HealthStatus{}, errors.New("transient storage failure")
	}
	return e.Engine.Health(ctx)
}

func (e *retryNativeEngine) SnapshotCatalog(ctx context.Context, targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
	snapshot, err := e.Engine.SnapshotCatalog(ctx, targets, opts)
	e.projected.Store(err == nil)
	return snapshot, err
}

func TestNativeStartupRetriesPreparation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	defer store.Close()
	opened, err := native.Open(ctx, native.Config{DBPath: filepath.Join(dir, "memory.sqlite3")})
	require(t, err)
	defer opened.Close()
	eng := &retryNativeEngine{Engine: opened}
	require(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: "agent", Name: "Test Agent", Kind: "pi"}))
	maintain := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain}))
	row, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", MessageID: "legacy", AgentID: "agent", SessionID: "legacy-session", Kind: "capture_trace",
		PayloadJSON: `{"content":{"origin_function":"Read"},"source_meta":{"session_id":"legacy-session"}}`,
	})
	require(t, err)

	var settled atomic.Bool
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, Projector: eng,
		InProcessBridge: true,
		ManagementToken: nativeTestManagement, DaemonStatus: func(context.Context) map[string]any {
			if !settled.Load() {
				return map[string]any{"state": "starting"}
			}
			return map[string]any{"state": "ready"}
		}})
	require(t, err)
	defer func() { require(t, server.Shutdown(context.Background())) }()
	server.SetManagedEngineGate(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runNativeStartup(ctx, server, &settled, 10*time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	handler := server.Handler()
	for {
		health := nativeHandlerRequest(t, handler, "GET", "/api/health", "", 200)
		if health["status"] == "degraded" && health["engine_error"] == "native engine is unreachable" {
			break
		}
		if health["status"] == "ready" || ctx.Err() != nil {
			t.Fatalf("health before engine recovery: %v", health)
		}
		time.Sleep(5 * time.Millisecond)
	}
	worked, err := server.Inbox().ProcessOnce(ctx)
	require(t, err)
	if worked || eng.projected.Load() || settled.Load() {
		t.Fatal("startup consumed work or prepared catalog before the engine recovered")
	}
	eng.reachable.Store(true)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("startup did not recover")
	}
	assertNativeSetupHealth(t, nativeHandlerRequest(t, handler, "GET", "/api/health", "", 200))
	worked, err = server.Inbox().ProcessOnce(ctx)
	require(t, err)
	item, err := store.GetInboxItem(ctx, row.ID)
	require(t, err)
	if !eng.projected.Load() || !worked || item.Status != "succeeded" {
		t.Fatalf("catalog prepared=%v consumed=%v inbox=%+v", eng.projected.Load(), worked, item)
	}
}

func TestNativeDaemonAgentBridgeRestartReconcilesHandoff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := runtimeConfig{Engine: "native", ExplicitStore: filepath.Join(dir, "store"),
		ManagementTokenFile: filepath.Join(dir, "management.token"), Path: filepath.Join(dir, "runtime.json")}
	require(t, os.WriteFile(cfg.ManagementTokenFile, []byte(nativeTestManagement), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Reserve distinct endpoints before starting either daemon.
	var endpoints []string
	var listeners []net.Listener
	var localHandler http.Handler
	for range 2 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if errors.Is(err, os.ErrPermission) {
			t.Logf("loopback bind denied, testing restart through mounted daemon stacks: %v", err)
			endpoints = []string{"http://127.0.0.1:18890", "http://127.0.0.1:18891"}
			break
		}
		require(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		listeners = append(listeners, listener)
		endpoints = append(endpoints, "http://"+listener.Addr().String())
	}

	client := &http.Client{Timeout: time.Second}
	request := func(method, path, body string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, cfg.GatewayURL+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+nativeTestManagement)
		req.Header.Set("Content-Type", "application/json")
		if localHandler != nil {
			rec := httptest.NewRecorder()
			localHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}
		return client.Do(req)
	}
	start := func(index int) (resolvedRuntime, func(), string) {
		t.Helper()
		cfg.GatewayURL, cfg.ExplicitGateway = endpoints[index], endpoints[index]
		resolved, err := resolveRuntime(cfg)
		require(t, err)
		if len(listeners) < 2 {
			var secret [32]byte
			_, err := rand.Read(secret[:])
			require(t, err)
			token := fmt.Sprintf("%x", secret)
			tokenFile := filepath.Join(dir, fmt.Sprintf("completion-%d.token", index))
			require(t, os.WriteFile(tokenFile, []byte(token), 0o600))
			governance, err := domain.OpenStore(resolved.GovernanceDBPath)
			require(t, err)
			stack, err := MountGatewayStack(StackConfig{Store: governance, ManagementToken: nativeTestManagement,
				CompletionToken: token, BridgeTokenFile: tokenFile, BridgeEndpoint: cfg.GatewayURL + "/v1",
				Native: &native.Config{DBPath: resolved.NativeDBPath, StorePath: resolved.CanonicalStoreRoot}})
			require(t, err)
			var settled atomic.Bool
			runNativeStartup(ctx, stack.Gateway, &settled, time.Second)
			localHandler = stack.Gateway.Handler()
			shutdown := sync.OnceFunc(func() {
				require(t, stack.Gateway.Shutdown(context.Background()))
				require(t, stack.Profiles.Close(context.Background()))
				require(t, stack.EngineCloser.Close())
				require(t, governance.Close())
			})
			t.Cleanup(shutdown)
			return resolved, shutdown, token
		}
		require(t, listeners[index].Close())
		bootConfig := cfg
		bootCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- serveResolvedDaemon(bootCtx, bootConfig, resolved, false, io.Discard) }()
		shutdown := func() {
			stop()
			if done != nil {
				select {
				case err := <-done:
					done = nil
					require(t, err)
				case <-time.After(6 * time.Second):
					t.Error("native daemon did not stop")
				}
			}
		}
		t.Cleanup(shutdown)
		for ctx.Err() == nil {
			res, err := request("GET", "/api/health", "")
			if err == nil {
				var health map[string]any
				decodeErr := json.NewDecoder(res.Body).Decode(&health)
				require(t, res.Body.Close())
				if decodeErr == nil && res.StatusCode == 200 && health["status"] == "ready" {
					files, err := filepath.Glob(filepath.Join(resolved.CanonicalStoreRoot, "cache", "daemon-run", "memlane-completion-*", "completion.token"))
					require(t, err)
					if len(files) != 1 {
						t.Fatalf("completion token files = %v", files)
					}
					token, err := os.ReadFile(files[0])
					require(t, err)
					return resolved, shutdown, string(token)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("native daemon did not reach ready")
		return resolvedRuntime{}, nil, ""
	}

	resolved, stopFirst, firstToken := start(0)
	store, err := domain.OpenStore(resolved.GovernanceDBPath)
	require(t, err)
	defer store.Close()
	for _, id := range []string{"old", "target"} {
		_, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID: id, Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: id + "-model",
		}, "")
		require(t, err)
	}
	require(t, store.SetActiveGeneration(ctx, "old", 1))
	_, err = store.DB().ExecContext(ctx, `CREATE TRIGGER interrupt_active_commit BEFORE UPDATE OF active_profile_id ON registry
		WHEN NEW.active_profile_id='target' BEGIN SELECT RAISE(ABORT,'simulated interrupted active commit'); END`)
	require(t, err)
	const operationID = "restart-native-bridge"
	const activation = `{"profile_id":"target","revision":1,"operation_id":"` + operationID + `"}`
	res, err := request("POST", "/v1/generation/handoffs", activation)
	require(t, err)
	body, err := io.ReadAll(res.Body)
	require(t, err)
	require(t, res.Body.Close())
	if res.StatusCode != 500 {
		t.Fatalf("interrupted activation = %d %s", res.StatusCode, body)
	}
	before, err := store.GetGenerationHandoff(ctx, operationID)
	require(t, err)
	state, err := store.GetGenerationConfiguration(ctx)
	require(t, err)
	if before.Status != "result_unknown" || before.ActiveCommitted || state.ActiveProfileID != "old" {
		t.Fatalf("interrupted handoff = %+v, active = %q", before, state.ActiveProfileID)
	}
	readDigests := func(query string, args ...any) [2]string {
		t.Helper()
		db, err := sql.Open("sqlite", resolved.NativeDBPath)
		require(t, err)
		defer db.Close()
		var digests [2]string
		require(t, db.QueryRowContext(ctx, query, args...).Scan(&digests[0], &digests[1]))
		return digests
	}
	const operationDigests = "SELECT model_digest,config_digest FROM model_handoffs WHERE operation_id=? AND status='applied'"
	want := readDigests(operationDigests, operationID)
	if want[0] == "" || want[1] == "" {
		t.Fatal("engine did not persist both digests")
	}
	stopFirst()
	_, err = store.DB().ExecContext(ctx, "DROP TRIGGER interrupt_active_commit")
	require(t, err)

	_, _, secondToken := start(1)
	if len(firstToken) != 64 || len(secondToken) != 64 || firstToken == secondToken {
		t.Fatal("daemon boots must generate distinct HTTP completion tokens")
	}
	after, err := store.GetGenerationHandoff(ctx, operationID)
	require(t, err)
	state, err = store.GetGenerationConfiguration(ctx)
	require(t, err)
	if after.Status != "applied" || !after.ActiveCommitted || state.ActiveProfileID != "target" {
		t.Fatalf("reconciled handoff = %+v, active = %q", after, state.ActiveProfileID)
	}
	if got := readDigests("SELECT model_digest,config_digest FROM model_handoffs WHERE is_current=1"); got != want {
		t.Fatalf("restart changed engine digests from %v to %v", want, got)
	}
	res, err = request("POST", "/v1/generation/handoffs", activation)
	require(t, err)
	body, err = io.ReadAll(res.Body)
	require(t, err)
	require(t, res.Body.Close())
	if res.StatusCode != 200 || !bytes.Contains(body, []byte(fmt.Sprintf(`"operation_id":%q`, operationID))) {
		t.Fatalf("handoff replay = %d %s", res.StatusCode, body)
	}
}

func TestNativeTimeline2ReconcileOutsideStartupHydratesModelConfig(t *testing.T) {
	for _, language := range []string{"zh-CN", "en"} {
		t.Run(language, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
			require(t, err)
			t.Cleanup(func() { require(t, store.Close()) })
			profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
				ProfileID: "target", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "target-model",
			}, "")
			require(t, err)
			require(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
				OperationID: "op1", ProfileID: profile.ProfileID, ProfileRevision: profile.Revision,
				Digest: profile.Digest, Status: "result_unknown",
			}))
			state, err := store.GetGenerationConfiguration(ctx)
			require(t, err)
			if state.ActiveProfileID != "" {
				t.Fatalf("active profile before reconciliation = %q", state.ActiveProfileID)
			}

			cfg := native.Config{
				DBPath: filepath.Join(root, "memory.sqlite3"), StorePath: root, Completer: nativeTimeline2Completer{},
			}
			initial, err := native.Open(ctx, cfg)
			require(t, err)
			t.Cleanup(func() { require(t, initial.Close()) })
			applied, err := initial.ApplyModel(ctx, engine.ApplyModelRequest{
				OperationID: "op1", OutputLanguage: "zh-CN",
				GenerationConfig: map[string]any{
					"mode": "agent_bridge", "model": "target-model", "bridge_kind": agents.HostTraeX, "endpoint": gateway.InProcessBridgeEndpoint,
				},
			})
			require(t, err)
			if !applied.OK || !applied.Applied {
				t.Fatalf("initial apply = %+v", applied)
			}
			require(t, initial.Close())

			eng, err := native.Open(ctx, cfg)
			require(t, err)
			t.Cleanup(func() { require(t, eng.Close()) })
			srv, err := gateway.NewServer(gateway.Config{
				Store: store, Engine: eng, ManagementToken: nativeTestManagement, InProcessBridge: true, OutputLanguage: language,
			})
			require(t, err)
			t.Cleanup(func() { require(t, srv.Shutdown(context.Background())) })
			nativeHandlerRequest(t, srv.Handler(), "GET", "/api/generation", "", 200)
			row, err := store.GetGenerationHandoff(ctx, "op1")
			require(t, err)
			state, err = store.GetGenerationConfiguration(ctx)
			require(t, err)
			if row.Status != "applied" || !row.ActiveCommitted || state.ActiveProfileID != "target" {
				t.Fatalf("reconciled handoff = %+v, active = %q", row, state.ActiveProfileID)
			}

			scope := engine.Scope{DatasetID: "ds"}
			entry, err := eng.Ingest(ctx, engine.IngestRequest{
				Scope: scope, Kind: engine.IngestKindCaptureQA,
				Content:    map[string]any{"qa_id": "qa", "question": "What is the store?", "answer": "SQLite."},
				SourceMeta: engine.SourceMeta{SessionID: "timeline-2", ContextDate: "2026-11-01"},
			})
			require(t, err)
			out, err := eng.Extract(ctx, engine.ExtractRequest{
				Scope: scope, Mode: engine.ExtractModeSessions, ExpectedEntryIDs: []string{entry.EntryID},
			})
			require(t, err)
			if !out.OK {
				t.Fatalf("extraction after reconciliation = %+v", out)
			}
		})
	}
}

type nativeTimeline2Completer struct{}

func (nativeTimeline2Completer) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.GenerationConfig["model"] != "target-model" {
		return native.CompletionResponse{}, errors.New("target model configuration was not hydrated")
	}
	return native.CompletionResponse{
		Content:     `{"lessons":[],"entities":[],"edges":[]}`,
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (nativeTimeline2Completer) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe")
}

type nativeFileTestCompleter struct{}

func (nativeFileTestCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName != "GraphExtraction" {
		return native.CompletionResponse{}, fmt.Errorf("unexpected completion schema: %s", req.SchemaName)
	}
	return native.CompletionResponse{
		Content:     `{"entities":[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}],"edges":[{"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]}`,
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (nativeFileTestCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe")
}

func TestNativeProjectFilesExtractAndReattach(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(base, "gateway.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.Open(ctx, native.Config{DBPath: filepath.Join(base, "memory.sqlite3"), Completer: nativeFileTestCompleter{}})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })
	const agentID, agentToken = "file-test-agent", "native-file-test-agent-token"
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: agentID, Name: agentID, Kind: "pi"}))
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "file-test", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "test-model",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Models: eng, ManagementToken: nativeTestManagement,
		AgentTokens: map[string]string{agentID: agentToken},
	})
	require(t, err)
	t.Cleanup(func() { require(t, server.Shutdown(context.Background())) })
	require(t, server.ApplyActiveGeneration(ctx))
	h := server.Handler()
	root := t.TempDir()
	project := nativeHandlerRequest(t, h, "POST", "/api/projects",
		fmt.Sprintf(`{"id":"files","name":"Files","aliases":[%q]}`, root), 201)
	ds, ok := project["dataset_id"].(string)
	if !ok || ds == "" {
		t.Fatal(project)
	}
	access := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "files", AgentID: agentID, Access: &access}))

	ingest := func(body string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/ingest", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("ingest = %d %s", rec.Code, rec.Body)
		}
		var accepted struct {
			CaptureKey string `json:"capture_key"`
		}
		require(t, json.Unmarshal(rec.Body.Bytes(), &accepted))
		worked, err := server.Inbox().ProcessOnce(ctx)
		require(t, err)
		if !worked {
			t.Fatalf("ingest not processed: %s", rec.Body)
		}
		receipt, err := store.GetCaptureReceipt(ctx, accepted.CaptureKey)
		require(t, err)
		if receipt.EntryID == "" {
			t.Fatalf("ingest has no entry ID: %+v", receipt)
		}
		return receipt.EntryID
	}
	qa := native.RawQADocPrefix + ingest(`{"project_id":"files","kind":"capture_qa","mode":"manual","session_id":"s","content":{"question":"What stores the index?","answer":"SQLite."}}`)
	ingest(`{"project_id":"files","kind":"document","mode":"manual","content":"Direct source for the test."}`)
	scope := engine.Scope{DatasetID: ds}
	items, err := eng.ListItems(ctx, engine.ListRequest{Scope: scope})
	require(t, err)
	if len(items.Items) != 1 || items.Items[0].Metadata["native_kind"] != "direct" {
		t.Fatal(items)
	}
	for kind, id := range map[string]string{"qa": qa, "direct": items.Items[0].ID} {
		item, err := eng.GetItem(ctx, scope, id)
		require(t, err)
		if item.Metadata["native_kind"] != kind || item.ContentHash == "" {
			t.Fatal(item)
		}
		result := nativeHandlerRequest(t, h, "POST", "/api/projects/files/files/"+id+"/extract",
			fmt.Sprintf(`{"expected_content_hash":%q}`, item.ContentHash), 404)
		if result["error"] != "not_found" {
			t.Fatal(result)
		}
	}
	canonical, err := filepath.EvalSymlinks(root)
	require(t, err)
	legacy, err := eng.SyncFiles(ctx, engine.FileSyncRequest{Scope: scope, RootID: "legacy-root", CanonicalPath: canonical})
	require(t, err)
	if legacy.Generation != 1 || legacy.Phase != "completed" {
		t.Fatal(legacy)
	}
	require(t, os.WriteFile(filepath.Join(root, "guide.txt"), []byte("Store uses SQLite."), 0600))
	first := nativeHandlerRequest(t, h, "POST", "/api/projects/files/files/sync", "", 200)
	files, err := eng.ListFiles(ctx, engine.FileListRequest{Scope: scope})
	require(t, err)
	if len(files.Items) != 1 || first["phase"] != "completed" || first["root_id"] != legacy.RootID || first["generation"] != float64(2) {
		t.Fatal(files, first)
	}
	file := files.Items[0]
	extractPath := "/api/projects/files/files/" + file.DocumentID + "/extract"
	mismatch := nativeHandlerRequest(t, h, "POST", extractPath, `{"expected_content_hash":"wrong"}`, 409)
	got := nativeHandlerRequest(t, h, "POST", extractPath, fmt.Sprintf(`{"expected_content_hash":%q}`, file.ContentHash), 200)
	if mismatch["error"] != "content_hash_mismatch" || !reflect.DeepEqual(got["touched_doc_ids"], []any{file.DocumentID}) {
		t.Fatal(mismatch, got)
	}

	remove := httptest.NewRequest("DELETE", "/api/projects/files", nil)
	remove.Header.Set("Authorization", "Bearer "+nativeTestManagement)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, remove)
	if rec.Code != 204 {
		t.Fatalf("unbind = %d %s", rec.Code, rec.Body)
	}
	reattached := nativeHandlerRequest(t, h, "POST", "/api/projects",
		fmt.Sprintf(`{"id":"reattached","name":"Reattached","dataset_id":%q,"aliases":[%q]}`, ds, root), 201)
	if reattached["dataset_id"] != ds {
		t.Fatal(reattached)
	}
	second := nativeHandlerRequest(t, h, "POST", "/api/projects/reattached/files/sync",
		fmt.Sprintf(`{"root_id":%q}`, file.RootID), 200)
	files, err = eng.ListFiles(ctx, engine.FileListRequest{Scope: scope})
	require(t, err)
	if len(files.Items) != 1 || files.Items[0].DocumentID != file.DocumentID || files.Items[0].ExtractState != "extracted" ||
		second["root_id"] != first["root_id"] || second["generation"] != float64(3) || second["scan_id"] == first["scan_id"] {
		t.Fatal(first, second, files)
	}
}

func TestNativeStoreRejectsConfiguredCogneeRoots(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Chdir(base)
	daily := filepath.Join(base, ".local", "daily", "runtime.json")
	nativeConfig := filepath.Join(base, ".local", "native", "runtime.json")
	for _, official := range []string{"", " ../cognee-data "} {
		config := map[string]any{"store_root": " ../cognee-governance "}
		roots := []string{"../cognee-governance", " ../cognee-governance "}
		if official != "" {
			config["official_data"] = official
			roots = append(roots, "../cognee-data", official)
		}
		writeNativeRuntime(t, daily, config)
		for _, name := range roots {
			root := filepath.Join(filepath.Dir(daily), name)
			require(t, os.MkdirAll(root, 0o700))
			const url = "http://127.0.0.1:18890"
			cfg := runtimeConfig{Engine: "native", Path: nativeConfig, ExplicitStore: root, ExplicitGateway: url, GatewayURL: url}
			if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
				t.Fatalf("resolve %s with official_data %q: %v", name, official, err)
			}
		}
	}
}

func TestNativeStoreRejectsLiteralRelativeCogneeRoot(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Chdir(base)
	daily := filepath.Join(base, ".local", "daily")
	writeNativeRuntime(t, filepath.Join(daily, "runtime.json"), map[string]any{"store_root": " legacy-store"})
	root := filepath.Join(daily, " legacy-store")
	require(t, os.MkdirAll(root, 0o700))
	const url = "http://127.0.0.1:18890"
	cfg := runtimeConfig{Engine: "native", Path: filepath.Join(base, ".local", "native", "runtime.json"), ExplicitStore: root, ExplicitGateway: url, GatewayURL: url}
	if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
		t.Fatalf("literal Cognee root was not reserved: %v", err)
	}
}

func TestNativeStoreRejectsSharedPermissions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []os.FileMode{0o755, 0o777} {
		root := t.TempDir()
		require(t, os.Chmod(root, mode))
		const url = "http://127.0.0.1:18890"
		cfg := runtimeConfig{Engine: "native", ExplicitStore: root, ExplicitGateway: url, GatewayURL: url}
		if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "private permissions") {
			t.Fatalf("resolve store mode %o: %v", mode, err)
		}
		if err := ensureNativeStoreRoot(root); err == nil || !strings.Contains(err.Error(), "private permissions") {
			t.Fatalf("ensure store mode %o: %v", mode, err)
		}
	}
}

func TestNativeStoreRejectsSharedAncestor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []os.FileMode{0o775, 0o777} {
		parent := t.TempDir()
		require(t, os.Chmod(parent, mode))
		root := filepath.Join(parent, "missing", "native")
		for _, err := range []error{validateNativeStoreFiles(root, ""), ensureNativeStoreRoot(root)} {
			if err == nil || !strings.Contains(err.Error(), "unsafe native store ancestor") {
				t.Fatalf("ancestor mode %o: %v", mode, err)
			}
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("unsafe store was created: %v", err)
		}
	}
}

func TestNativeStoreRejectsHardLinkedAppLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	target := filepath.Join(t.TempDir(), appInstanceLockFilename)
	require(t, os.WriteFile(target, nil, 0o644))
	require(t, os.Chmod(target, 0o644))
	root := filepath.Join(t.TempDir(), "store")
	require(t, os.Mkdir(root, 0o700))
	path := filepath.Join(root, appInstanceLockFilename)
	require(t, os.Link(target, path))
	if err := validateNativeStoreFiles(root, ""); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("validate hard-linked app lock: %v", err)
	}
	file, acquired, err := lockSingleInstanceFile(path)
	if file != nil {
		require(t, file.Close())
	}
	if err == nil || acquired || !strings.Contains(err.Error(), "single link") {
		t.Fatalf("lock hard-linked app lock: acquired=%v err=%v", acquired, err)
	}
	info, err := os.Stat(target)
	require(t, err)
	if info.Mode() != 0o644 {
		t.Fatalf("hard-link target permissions changed: %o", info.Mode())
	}
}

type nativeProbeExecutor struct {
	*completion.Executor
	executeWithProfile func(context.Context, *completion.ActiveProfile, completion.ExecuteRequest) (completion.ExecuteResult, error)
}

func (e nativeProbeExecutor) ExecuteWithProfile(ctx context.Context, p *completion.ActiveProfile, req completion.ExecuteRequest) (completion.ExecuteResult, error) {
	return e.executeWithProfile(ctx, p, req)
}

func TestNativeBridgeProbeCustomSelection(t *testing.T) {
	for _, tc := range []struct{ kind, provider, model, effort string }{
		{agents.HostCodex, "", "model-b", "high"},
		{agents.HostPi, "anthropic", "claude-custom", "medium"},
		{agents.HostPi, "ollama", "openai/team-model", "medium"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			discovery := nativeProbeDiscovery(t)
			calls := 0
			executor, err := completion.NewExecutor(completion.ExecutorConfig{
				Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
					if opts.Model != tc.model || opts.Defaults.ReasoningEffort != tc.effort {
						t.Fatalf("execution options = %+v, defaults = %+v", opts, opts.Defaults)
					}
					return nativeProbeReply(calls), nil
				},
			})
			require(t, err)
			probe := bridgeCompleter{discovery: discovery, executor: nativeProbeExecutor{
				Executor: executor,
				executeWithProfile: func(ctx context.Context, profile *completion.ActiveProfile, req completion.ExecuteRequest) (completion.ExecuteResult, error) {
					calls++
					if profile.Mode != "agent_bridge" || profile.BridgeKind != tc.kind || profile.BridgeProvider != tc.provider ||
						profile.Model != tc.model || profile.RouteModel != tc.model || profile.SelectionDigest != "candidate-digest" ||
						profile.FollowAgentDefaults || profile.MaxConcurrency != 3 || profile.Defaults == nil {
						t.Fatalf("profile = %+v", profile)
					}
					if tc.kind == agents.HostCodex {
						return executor.ExecuteWithProfile(ctx, profile, req)
					}
					// Pi Anthropic is outside the real executor's provider allowlist.
					if profile.Defaults.Provider != tc.provider || profile.Defaults.Model != tc.model || profile.Defaults.ThinkingLevel != tc.effort {
						t.Fatalf("Pi defaults = %+v", profile.Defaults)
					}
					return completion.ExecuteResult{Content: nativeProbeReply(calls)}, nil
				},
			}}
			wireModel, explicitModel := "openai/"+tc.model, ""
			if tc.provider == "ollama" {
				wireModel, explicitModel = tc.model, tc.model
			}
			out, err := probe.Probe(t.Context(), engine.ProbeRequest{
				GenerationMode: "agent_bridge", BackendKind: tc.kind, AgentModelMode: "custom",
				BridgeProvider: tc.provider, ReasoningEffort: tc.effort, SelectionDigest: "candidate-digest", MaxConcurrentRequests: 3,
				Model:       explicitModel,
				Environment: map[string]string{"LLM_PROVIDER": "openai", "LLM_MODEL": wireModel},
			})
			require(t, err)
			if out.Status != "passed" || calls != 3 {
				t.Fatalf("probe = %+v, calls = %d", out, calls)
			}
		})
	}
}

func TestNativeBridgeProbePreservesCleanupFailure(t *testing.T) {
	for i, stage := range []string{"plain", "schema", "quality"} {
		t.Run(stage, func(t *testing.T) {
			calls := 0
			cleanupErr := &bridge.BridgeError{Code: "codex_process_cleanup_unknown", Status: http.StatusServiceUnavailable}
			executor, err := completion.NewExecutor(completion.ExecutorConfig{
				Executor: func(ctx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
					require(t, ctx.Err())
					calls++
					if calls == i+1 {
						return "", fmt.Errorf("probe execution: %w", cleanupErr)
					}
					return nativeProbeReply(calls), nil
				},
			})
			require(t, err)
			probe := bridgeCompleter{executor: executor, discovery: nativeProbeDiscovery(t)}
			out, err := probe.Probe(t.Context(), engine.ProbeRequest{
				GenerationMode: "agent_bridge", BackendKind: agents.HostCodex,
				Environment: map[string]string{"LLM_PROVIDER": "openai", "LLM_MODEL": "openai/model-a"},
			})
			if !errors.Is(err, cleanupErr) || out.ErrorCode != "probe_"+stage+"_failed" || out.AdapterCalls != i+1 {
				t.Fatalf("probe = %+v, err = %v", out, err)
			}
		})
	}
}

func nativeProbeDiscovery(t *testing.T) agents.DiscoveryOptions {
	t.Helper()
	home := t.TempDir()
	profile := filepath.Join(home, ".codex")
	bin := filepath.Join(home, "codex")
	require(t, os.Mkdir(profile, 0o700))
	require(t, os.WriteFile(filepath.Join(profile, "config.toml"), []byte("model = \"model-a\"\n"), 0o600))
	require(t, os.WriteFile(filepath.Join(profile, "auth.json"), []byte(`{"tokens":{"access_token":"test-token"}}`), 0o600))
	require(t, os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	return agents.DiscoveryOptions{Home: home, AppDirs: []string{},
		Environ: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "codex" {
				return bin, nil
			}
			return "", os.ErrNotExist
		},
	}
}

func nativeProbeReply(call int) string {
	if call == 1 {
		return "OK"
	}
	return `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`
}

func TestResolveRetiredCogneeEngineRejected(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	require(t, os.Mkdir(root, 0o700))
	alias := filepath.Join(base, "alias")
	require(t, os.Symlink(root, alias))
	path := filepath.Join(base, "runtime.json")
	for _, tc := range []struct{ engine, want string }{
		{" cognee ", "cognee engine has been retired"},
		{"native", "symlink"},
	} {
		writeNativeRuntime(t, path, map[string]any{
			"engine": tc.engine, "store_root": alias, "gateway_url": "http://127.0.0.1:18890",
		})
		cfg, err := readRuntime(path)
		require(t, err)
		cfg.ManagementTokenFile = filepath.Join(base, "management.token")
		require(t, os.WriteFile(cfg.ManagementTokenFile, []byte(nativeTestManagement), 0o600))
		if err := serveDaemon(t.Context(), cfg, false, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("serveDaemon with engine %q: %v, want %q", tc.engine, err, tc.want)
		}
		entries, err := os.ReadDir(root)
		require(t, err)
		if len(entries) != 0 {
			t.Fatalf("rejected runtime touched store: %v", entries)
		}
	}
}

func TestNativeStoreRejectsLegacyCogneeArtifacts(t *testing.T) {
	for _, marker := range []string{"cognee_db", "cache.db", "cognee.lancedb", "cognee_graph_kuzu", filepath.Join("system", "databases", "cognee_db")} {
		t.Run(marker, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, marker)
			require(t, os.MkdirAll(filepath.Dir(path), 0o700))
			switch marker {
			case "cache.db":
				require(t, os.WriteFile(path, nil, 0o600))
			case "cognee.lancedb":
				require(t, os.Symlink("missing", path))
			default:
				require(t, os.Mkdir(path, 0o700))
			}
			if err := validateNativeStoreFiles(root, ""); err == nil || !strings.Contains(err.Error(), "legacy Cognee store artifact") || !strings.Contains(err.Error(), marker) {
				t.Fatalf("validation error = %v, want legacy artifact %q", err, marker)
			}
		})
	}
}

func TestNativeStoreRejectsHardLinksToLegacyCogneeFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, ".memlane", "library")
	require(t, os.MkdirAll(library, 0o700))
	for _, name := range []string{"cache.db", "cognee_db"} {
		path := filepath.Join(library, name)
		require(t, os.WriteFile(path, []byte(name), 0o644))
		require(t, os.Chmod(path, 0o644))
	}

	nativeStoreRoot := filepath.Join(t.TempDir(), "store")
	require(t, os.Mkdir(nativeStoreRoot, 0o700))
	cfg := runtimeConfig{Engine: "native", ExplicitStore: nativeStoreRoot,
		ManagementTokenFile: filepath.Join(nativeStoreRoot, "token"),
		ExplicitGateway:     "http://127.0.0.1:18890", GatewayURL: "http://127.0.0.1:18890"}
	require(t, os.WriteFile(cfg.ManagementTokenFile, []byte(nativeTestManagement), 0o600))
	resolved, err := resolveRuntime(cfg)
	require(t, err)
	for i, name := range []string{"memory.sqlite3", "memlane.sqlite3", "memory.sqlite3-wal", "memory.sqlite3-shm"} {
		t.Run(name, func(t *testing.T) {
			legacy := []string{"cache.db", "cognee_db"}[i%2]
			link := filepath.Join(nativeStoreRoot, name)
			require(t, os.Link(filepath.Join(library, legacy), link))
			t.Cleanup(func() { require(t, os.Remove(link)) })
			if _, err := resolveRuntime(cfg); err == nil || !strings.Contains(err.Error(), "hard link") {
				t.Errorf("resolve runtime: %v", err)
			}
			if err := serveResolvedDaemon(t.Context(), cfg, resolved, false, io.Discard); err == nil || !strings.Contains(err.Error(), "hard link") {
				t.Errorf("serve daemon with hard link added after resolution: %v", err)
			}
			for _, name := range []string{"cache.db", "cognee_db"} {
				path := filepath.Join(library, name)
				info, err := os.Stat(path)
				require(t, err)
				data, err := os.ReadFile(path)
				require(t, err)
				if info.Mode() != 0o644 || string(data) != name {
					t.Errorf("%s changed: mode=%v, data=%q", name, info.Mode(), data)
				}
			}
		})
	}
}

type splitSchemaInboxCompleter struct {
	mu      sync.Mutex
	schemas []string
}

func (*splitSchemaInboxCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c *splitSchemaInboxCompleter) recordedSchemas() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.schemas)
}

var sessionSourceMarker = regexp.MustCompile(`(?m)^\[#([1-9][0-9]*)\](?:–\[#([1-9][0-9]*)\])? `)

func mockSessionSourceIndices(req native.CompletionRequest) ([]byte, error) {
	if len(req.Messages) < 2 {
		return nil, errors.New("missing session prompt")
	}
	_, window, ok := strings.Cut(req.Messages[1].Content, "\n</background_context>\nSESSION WINDOW\n")
	if !ok {
		return nil, errors.New("missing session window")
	}
	var indices []int
	for _, marker := range sessionSourceMarker.FindAllStringSubmatch(window, -1) {
		first, _ := strconv.Atoi(marker[1])
		last := first
		if marker[2] != "" {
			last, _ = strconv.Atoi(marker[2])
		}
		if first < 1 || last < first || last > native.MaxEntriesPerWindow || first > len(indices)+1 {
			return nil, fmt.Errorf("invalid session source marker %q", marker[0])
		}
		for len(indices) < last {
			indices = append(indices, len(indices)+1)
		}
	}
	if len(indices) == 0 {
		return nil, errors.New("missing session source indices")
	}
	return json.Marshal(indices)
}

func (c *splitSchemaInboxCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	switch req.SchemaName {
	case "ConflictReview":
		return native.CompletionResponse{Content: `{"reviewed_entity_ids":[],"supersessions":[]}`}, nil
	}
	c.mu.Lock()
	c.schemas = append(c.schemas, req.SchemaName)
	c.mu.Unlock()
	switch req.SchemaName {
	case "CodingDistillAndGraph":
		return native.CompletionResponse{}, &engine.EngineError{Code: "codex_schema_unsupported"}
	case "CodingDistillOnly":
		indices, err := mockSessionSourceIndices(req)
		if err != nil {
			return native.CompletionResponse{}, err
		}
		return native.CompletionResponse{Content: fmt.Sprintf(`{"lessons":[{"title":"Storage rule","statement":"Store uses SQLite.","why_learned":"Confirmed","lesson_type":"convention","state_key":"","source_indices":%s,"source_phrases":[]}]}`, indices)}, nil
	case "GraphExtraction":
		return native.CompletionResponse{Content: `{"entities":[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}],"edges":[{"lesson_index":0,"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]}`}, nil
	default:
		return native.CompletionResponse{}, fmt.Errorf("unexpected schema %q", req.SchemaName)
	}
}

func TestNativeInboxSplitSchemaDiscoverySucceedsWithoutFailedState(t *testing.T) {
	ctx := t.Context()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "gateway.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	require(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds", AutoCapture: true, Aliases: []string{t.TempDir()}}))
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: "agent", Name: "agent", Kind: "codex"}))
	maintain := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain}))
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "default-bridge", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostCodex, Model: "test-model",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	path := t.TempDir()

	for i, want := range [][]string{
		{"CodingDistillAndGraph", "CodingDistillOnly", "GraphExtraction"},
		{"CodingDistillOnly", "GraphExtraction"},
	} {
		t.Run(fmt.Sprintf("capture-%d", i+1), func(t *testing.T) {
			ctx := t.Context()
			completer := &splitSchemaInboxCompleter{}
			e, err := native.Open(ctx, native.Config{StorePath: path, Completer: completer})
			require(t, err)
			t.Cleanup(func() { require(t, e.Close()) })
			s, err := gateway.NewServer(gateway.Config{
				Store: store, Engine: e, Models: e, ManagementToken: nativeTestManagement, InProcessBridge: true,
			})
			require(t, err)
			t.Cleanup(func() { require(t, s.Shutdown(context.Background())) })
			require(t, s.ApplyActiveGeneration(ctx))
			session := fmt.Sprintf("split-session-%d", i)
			row, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
				ProjectID: "p", DatasetID: "ds", SessionID: session, AgentID: "agent", MessageID: session,
				Kind: "capture_qa", PayloadJSON: fmt.Sprintf(`{"content":{"qa_id":"qa","question":"What database does Store use?","answer":"Store uses SQLite."},"source_meta":{"session_id":%q}}`, session),
			})
			require(t, err)
			worked, err := s.Inbox().ProcessOnce(ctx)
			require(t, err)
			item, err := store.GetInboxItem(ctx, row.ID)
			require(t, err)
			schemas := completer.recordedSchemas()
			if !worked || item.Status != "succeeded" || !slices.Equal(schemas, want) {
				t.Fatalf("worked=%v item=%+v schemas=%v", worked, item, schemas)
			}
			snapshot, err := e.SnapshotCatalog(ctx, []engine.CatalogDatasetTarget{{DatasetID: "ds"}}, engine.CatalogSnapshotOptions{})
			require(t, err)
			if len(snapshot.Datasets) != 1 {
				t.Fatal(snapshot)
			}
			docs := snapshot.Datasets[0].Docs
			index := slices.IndexFunc(docs, func(doc engine.CatalogSnapshotDoc) bool {
				return doc.Kind == "knowledge" && doc.SessionID == session
			})
			if index < 0 {
				t.Fatal(snapshot)
			}
			graph, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds"}})
			require(t, err)
			if !slices.ContainsFunc(graph.Edges, func(edge engine.GraphEdge) bool {
				ids, _ := edge.Properties["document_ids"].([]string)
				return edge.Relationship == "uses" && slices.Contains(ids, docs[index].DocID)
			}) {
				t.Fatal(graph)
			}
		})
	}
}

func TestNativeDailyRuntimeConfigDoesNotSelfBlock(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	t.Setenv("HOME", base)
	t.Chdir(base)
	daily := filepath.Join(base, ".local", "daily", "runtime.json")
	store := filepath.Join(base, "native-store")
	legacyStore := filepath.Join(base, "legacy-store")
	defaultLegacy := filepath.Join(base, ".memlane", "library")
	officialStore := filepath.Join(filepath.Dir(daily), "official-store")
	markedStore := filepath.Join(base, "marked-store")
	marker := filepath.Join(markedStore, "system", "databases", "cache.db")
	for _, dir := range []string{store, legacyStore, defaultLegacy, officialStore, filepath.Dir(marker)} {
		require(t, os.MkdirAll(dir, 0o700))
	}
	require(t, os.WriteFile(marker, []byte("legacy"), 0o600))

	const overlap = "overlaps with Cognee library"
	for _, tc := range []struct {
		name, dailyEngine, dailyStore, officialData, nativeStore, wantError string
	}{
		{name: "native daily store", dailyEngine: "native", dailyStore: store, nativeStore: store},
		{name: "implicit legacy engine", dailyStore: legacyStore, nativeStore: legacyStore, wantError: overlap},
		{name: "explicit legacy engine", dailyEngine: "cognee", dailyStore: legacyStore, nativeStore: legacyStore, wantError: overlap},
		{name: "default library", dailyEngine: "native", dailyStore: defaultLegacy, nativeStore: defaultLegacy, wantError: overlap},
		{name: "default official store", dailyEngine: "native", dailyStore: officialStore, nativeStore: officialStore, wantError: overlap},
		{name: "configured official data", dailyEngine: " native ", dailyStore: store, officialData: legacyStore, nativeStore: legacyStore, wantError: overlap},
		{name: "nested cache marker", dailyEngine: "native", dailyStore: markedStore, nativeStore: markedStore, wantError: "legacy Cognee store artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const url = "http://127.0.0.1:18890"
			writeNativeRuntime(t, daily, map[string]any{
				"engine": tc.dailyEngine, "store_root": tc.dailyStore, "gateway_url": url, "official_data": tc.officialData,
			})
			path := daily
			if tc.dailyEngine != "native" {
				path = writeNativeRuntime(t, filepath.Join(base, ".local", "native", "runtime.json"), map[string]any{
					"engine": "native", "store_root": tc.nativeStore, "gateway_url": url,
				})
			}
			cfg, err := readRuntime(path)
			require(t, err)
			got, err := resolveRuntime(cfg)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("resolveRuntime error = %v, want %q", err, tc.wantError)
				}
				return
			}
			require(t, err)
			if got.CanonicalStoreRoot != tc.nativeStore {
				t.Fatalf("native store = %q, want %q", got.CanonicalStoreRoot, tc.nativeStore)
			}
		})
	}
}

func TestNativeGatewayReadsLiteralRawQAKnowledgeDocument(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	dbPath := filepath.Join(dir, "memory.sqlite3")
	eng, err := native.Open(ctx, native.Config{DBPath: dbPath})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })
	const dsID = "rawqa-literal-ds"
	require(t, store.UpsertProject(ctx, domain.Project{ID: "rawqa-literal", Name: "Literal raw QA", DatasetID: dsID}))
	scope := engine.Scope{DatasetID: dsID, UserID: "reader"}
	const knowledgeBody = "Literal rawqa knowledge body."
	ordinary, err := eng.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureQA,
		SourceMeta: engine.SourceMeta{SessionID: "session"},
		Content:    map[string]any{"question": "Original question", "answer": "Unshadowed QA answer"}})
	require(t, err)
	db, err := sql.Open("sqlite", dbPath)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	_, err = db.ExecContext(ctx, `INSERT INTO raw_entries (id,dataset_id,kind,session_id,user_id,idempotency_key,content_hash,payload_json,created_at)
		VALUES ('literal',?,'qa','session','reader','literal','raw-hash','{"question":"Original question","answer":"Colliding QA answer"}','2026-12-01')`, dsID)
	require(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO documents (id,dataset_id,kind,content,content_hash,created_at,updated_at)
		VALUES ('rawqa:literal',?,'memory',?,'doc-hash','2026-12-01','2026-12-01')`, dsID, knowledgeBody)
	require(t, err)
	require(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{DatasetID: dsID, DocID: "rawqa:literal", Kind: "knowledge", IsKnowledge: true}))

	s, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, ManagementToken: nativeTestManagement})
	require(t, err)
	t.Cleanup(func() { require(t, s.Shutdown(context.Background())) })
	for _, tc := range []struct {
		doc, want string
		exact     bool
	}{{"rawqa:literal", knowledgeBody, true}, {native.RawQADocPrefix + ordinary.EntryID, "Unshadowed QA answer", false}} {
		body := nativeHandlerRequest(t, s.Handler(), "GET", "/api/knowledge/"+dsID+"/"+tc.doc+"/body", "", http.StatusOK)
		content, _ := body["content"].(string)
		if body["document_id"] != tc.doc || (tc.exact && content != tc.want) || !strings.Contains(content, tc.want) {
			t.Fatalf("document %s returned %+v, want %q", tc.doc, body, tc.want)
		}
	}
}

type archiveProvenanceCompleter struct {
	native.Completer
}

func (archiveProvenanceCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName != "CodingDistillAndGraph" {
		return native.CompletionResponse{}, fmt.Errorf("unexpected schema %q", req.SchemaName)
	}
	indices, err := mockSessionSourceIndices(req)
	if err != nil {
		return native.CompletionResponse{}, err
	}
	if string(indices) != "[1,2]" {
		return native.CompletionResponse{}, fmt.Errorf("expected QA and trace in the same claimed window, got source indices %s", indices)
	}
	return native.CompletionResponse{Content: fmt.Sprintf(`{"lessons":[{"title":"Checkpoint policy","statement":"Use the checkpoint semaphore for background writes.","why_learned":"Verified in the session","lesson_type":"convention","state_key":"","source_indices":%s,"source_phrases":[]}],"entities":[],"edges":[]}`, indices)}, nil
}

func TestNativeHookMemorySearchAndArchivePreserveQAAndTraceEntryIDs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.Open(ctx, native.Config{StorePath: dir, Completer: archiveProvenanceCompleter{}})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })

	const projectID, sessionID = "project", "hook-session"
	const principalID = "11111111-1111-1111-1111-111111111111"
	scope := engine.Scope{DatasetID: "dataset", UserID: principalID}
	agent := domain.Agent{ID: "agent", Name: "Codex", Kind: "codex", PrincipalID: principalID}
	require(t, store.UpsertProject(ctx, domain.Project{ID: projectID, Name: "Project", DatasetID: scope.DatasetID}))
	require(t, store.UpsertAgent(ctx, agent))
	access := domain.AccessRead
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: projectID, AgentID: agent.ID, Access: &access}))

	const question, answer, result = "How do writes behave?", "The test completed.", "checkpoint response: ok"
	events := []struct {
		kind    engine.IngestKind
		eventAt string
		content map[string]any
	}{
		{engine.IngestKindCaptureTrace, "2026-12-03T10:00:05Z", map[string]any{
			"origin_function": "Bash", "status": "success",
			"method_params":       map[string]any{"command": "go test ./..."},
			"method_return_value": result, "time": "2026-12-03T10:00:05Z",
		}},
		{engine.IngestKindCaptureQA, "2026-12-03T10:00:10Z", map[string]any{
			"question": question, "answer": answer, "time": "2026-12-03T10:00:10Z",
			"prompt_time": "2026-12-03T10:00:00Z",
		}},
	}
	var ids []string
	for _, event := range events {
		key := string(event.kind)
		payload, err := json.Marshal(map[string]any{"content": event.content})
		require(t, err)
		_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: key, UserID: principalID, DatasetID: scope.DatasetID,
				SessionID: sessionID, MessageID: key, PayloadSHA256: "sha-" + key, EntryType: key, Status: "pending",
			},
			Inbox: domain.CaptureInboxItem{
				ProjectID: projectID, DatasetID: scope.DatasetID, AgentID: agent.ID, SessionID: sessionID,
				MessageID: key, CaptureKey: key, Kind: key, PayloadJSON: string(payload),
			},
			Archive: &domain.CaptureArchiveInput{EventAt: event.eventAt, DeliveryPurpose: "qa"},
		})
		require(t, err)
		ingest, err := eng.Ingest(ctx, engine.IngestRequest{
			Scope: scope, Kind: event.kind, IdempotencyKey: key, Content: event.content,
			SourceMeta: engine.SourceMeta{SessionID: sessionID, ContextDate: "2026-12-03"},
		})
		require(t, err)
		require(t, store.MarkCaptureReceiptSaved(ctx, key, ingest.EntryID))
		ids = append(ids, ingest.EntryID)
	}

	distilled, err := eng.Extract(ctx, engine.ExtractRequest{
		Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{sessionID}, ExpectedEntryIDs: ids,
	})
	require(t, err)
	if len(distilled.TouchedDocIDs) != 1 {
		t.Fatalf("wanted one distilled document, got %+v", distilled)
	}
	recall, err := eng.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{scope}, Mode: engine.SearchModeChunks, Query: "checkpoint semaphore",
		Filters: engine.SearchFilters{Kind: "distilled"},
	})
	require(t, err)
	if len(recall.Hits) != 1 || recall.Hits[0].DocumentID != distilled.TouchedDocIDs[0] {
		t.Fatalf("search did not return distilled memory: %+v", recall.Hits)
	}
	hit := recall.Hits[0]
	gotIDs, _ := hit.Metadata["source_entry_ids"].([]string)
	if len(gotIDs) != 2 || !slices.Contains(gotIDs, ids[0]) || !slices.Contains(gotIDs, ids[1]) {
		t.Fatalf("search source IDs = %v, want QA and trace IDs %v", gotIDs, ids)
	}

	reader := mcp.NewDefaultArchiveService(store, eng)
	zero := 0
	assertOriginal := func(message mcp.ArchiveMessage, id string) {
		t.Helper()
		if !message.IsAnchor || message.EntryID != id {
			t.Fatalf("incorrect archive anchor: %+v, want %s", message, id)
		}
		switch id {
		case ids[0]:
			if message.Kind != "capture_trace" || message.ToolName != "Bash" || message.Result != result {
				t.Fatalf("trace payload = %+v", message)
			}
		case ids[1]:
			if message.Kind != "capture_qa" || message.Question != question || message.Answer != answer {
				t.Fatalf("QA payload = %+v", message)
			}
		}
	}
	byDoc, err := reader.ReadArchive(ctx, agent, mcp.ReadArchiveRequest{
		ProjectID: projectID, DocumentID: hit.DocumentID, ContextTurns: &zero,
	})
	require(t, err)
	if len(byDoc.Messages) != len(ids) {
		t.Fatalf("document archive omitted source entries: %+v", byDoc)
	}
	for i, id := range ids {
		assertOriginal(byDoc.Messages[i], id)
		byEntry, err := reader.ReadArchive(ctx, agent, mcp.ReadArchiveRequest{
			ProjectID: projectID, EntryID: id, ContextTurns: &zero,
		})
		require(t, err)
		if len(byEntry.Messages) != 1 {
			t.Fatalf("entry archive = %+v", byEntry)
		}
		assertOriginal(byEntry.Messages[0], id)
	}

	t.Run("historical document with only extraction receipts", func(t *testing.T) {
		db, err := sql.Open("sqlite", filepath.Join(dir, native.NativeDBFilename))
		require(t, err)
		t.Cleanup(func() { require(t, db.Close()) })
		_, err = db.ExecContext(ctx, `UPDATE documents
		SET metadata_json=json_remove(metadata_json,'$.source_entry_ids','$.source_qa_ids','$.qa_ids')
		WHERE dataset_id=? AND id=?`, scope.DatasetID, hit.DocumentID)
		require(t, err)
		var receiptCount int
		require(t, db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT raw_entry_id) FROM extract_attempt_entries
		WHERE dataset_id=? AND output_doc_id=? AND outcome='accepted'`, scope.DatasetID, hit.DocumentID).Scan(&receiptCount))
		if receiptCount != len(ids) {
			t.Fatalf("legacy harness has %d receipts, want %d", receiptCount, len(ids))
		}

		got, err := eng.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{scope}, Mode: engine.SearchModeChunks, Query: "checkpoint semaphore",
			Filters: engine.SearchFilters{Kind: "distilled"},
		})
		require(t, err)
		if len(got.Hits) != 1 || got.Hits[0].DocumentID != hit.DocumentID {
			t.Fatalf("search did not return the historical document: %+v", got.Hits)
		}
		recovered, ok := got.Hits[0].Metadata["source_entry_ids"].([]string)
		if !ok || len(recovered) != len(ids) || !slices.Contains(recovered, ids[0]) || !slices.Contains(recovered, ids[1]) {
			t.Fatalf("historical search source IDs = %v, want %v", recovered, ids)
		}

		archive, err := reader.ReadArchive(ctx, agent, mcp.ReadArchiveRequest{
			ProjectID: projectID, DocumentID: hit.DocumentID, ContextTurns: &zero,
		})
		require(t, err)
		if len(archive.Messages) != len(ids) {
			t.Fatalf("historical archive omitted source entries: %+v", archive)
		}
		for i, id := range ids {
			assertOriginal(archive.Messages[i], id)
		}
	})
}

func TestLegacyQAProvenanceForTwoMemories(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })

	const projectID, sessionID = "legacy-project", "legacy-session"
	const ds, principalID = "legacy-dataset", "11111111-1111-1111-1111-111111111111"
	agent := domain.Agent{ID: "agent", Name: "Codex", Kind: "codex", PrincipalID: principalID}
	require(t, store.UpsertProject(ctx, domain.Project{ID: projectID, Name: "Legacy project", DatasetID: ds}))
	require(t, store.UpsertAgent(ctx, agent))
	access := domain.AccessRead
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: projectID, AgentID: agent.ID, Access: &access}))

	dbPath := filepath.Join(dir, native.NativeDBFilename)
	mem, err := native.Open(ctx, native.Config{DBPath: dbPath})
	require(t, err)
	t.Cleanup(func() { require(t, mem.Close()) })
	scope := engine.Scope{DatasetID: ds, UserID: agent.PrincipalID}
	const hostQAID = "legacy-host-qa"
	const question, answer = "What was the original question?", "This is the original answer."
	qa, err := mem.Ingest(ctx, engine.IngestRequest{
		Scope: scope, Kind: engine.IngestKindCaptureQA,
		Content:    map[string]any{"qa_id": hostQAID, "question": question, "answer": answer},
		SourceMeta: engine.SourceMeta{SessionID: sessionID},
	})
	if err != nil || qa.EntryID == "" || qa.EntryID == hostQAID {
		t.Fatalf("legacy QA ingest = %+v, err=%v", qa, err)
	}
	var docs []string
	for _, key := range []string{"source_qa_ids", "qa_ids"} {
		doc, err := mem.Ingest(ctx, engine.IngestRequest{
			Scope: scope, Kind: engine.IngestKindDocument, Content: "moonvault legacy memory " + key,
			SourceMeta: engine.SourceMeta{
				SessionID:        sessionID,
				ExternalMetadata: map[string]any{"kind": "memory", key: []string{hostQAID}},
			},
		})
		if err != nil || doc.DocumentID == "" {
			t.Fatalf("legacy memory ingest = %+v, err=%v", doc, err)
		}
		docs = append(docs, doc.DocumentID)
	}

	db, err := sql.Open("sqlite", dbPath)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	// This duplicate sorts first in the legacy host-QA lookup.
	_, err = db.ExecContext(ctx, `INSERT INTO raw_entries
		(id,dataset_id,kind,session_id,user_id,idempotency_key,content_hash,payload_json,created_at)
		SELECT '!other-qa',dataset_id,kind,'other-session',user_id,'other-key',content_hash,payload_json,created_at
		FROM raw_entries WHERE id=?`, qa.EntryID)
	require(t, err)
	if _, err := db.ExecContext(ctx, `INSERT INTO extract_attempts
		(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,started_at)
		VALUES ('legacy-attempt',?,'sessions','digest','[]','committed','2026-12-03T13:00:00Z')`, ds); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO extract_attempt_entries
		(attempt_id,dataset_id,raw_entry_id,outcome,output_doc_id) VALUES ('legacy-attempt',?,?,'accepted',?)`,
		ds, qa.EntryID, docs[0]); err != nil {
		t.Fatal(err)
	}
	hits, err := mem.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{scope}, Query: "moonvault", Mode: engine.SearchModeChunks, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, docID := range docs {
		i := slices.IndexFunc(hits.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == docID })
		if i < 0 {
			t.Fatalf("Search missed %s: %+v", docID, hits.Hits)
		}
		ids, ok := hits.Hits[i].Metadata["source_entry_ids"].([]string)
		if !ok || !slices.Equal(ids, []string{qa.EntryID}) {
			t.Fatalf("Search source_entry_ids for %s = %v, want [%s]", docID, ids, qa.EntryID)
		}
	}
	const captureKey = "legacy-qa"
	payload, err := json.Marshal(map[string]any{"content": map[string]any{
		"qa_id": hostQAID, "question": question, "answer": answer,
	}})
	require(t, err)
	archived, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: captureKey, UserID: principalID, DatasetID: ds,
			SessionID: sessionID, MessageID: captureKey, PayloadSHA256: "sha-legacy", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ProjectID: projectID, DatasetID: ds, AgentID: agent.ID, SessionID: sessionID,
			MessageID: captureKey, CaptureKey: captureKey, Kind: "capture_qa", PayloadJSON: string(payload),
		},
		Archive: &domain.CaptureArchiveInput{EventAt: "2026-12-03T13:00:00Z", DeliveryPurpose: "qa"},
	})
	require(t, err)
	require(t, store.MarkCaptureReceiptSaved(ctx, captureKey, qa.EntryID))
	service := mcp.NewDefaultArchiveService(store, mem)
	zero := 0
	for _, req := range []mcp.ReadArchiveRequest{
		{ProjectID: projectID, DocumentID: docs[1], ContextTurns: &zero},
		{ProjectID: projectID, EntryID: hostQAID, ContextTurns: &zero},
	} {
		got, err := service.ReadArchive(ctx, agent, req)
		if err != nil || len(got.Messages) != 1 {
			t.Fatalf("read_archive %+v: messages=%+v err=%v", req, got.Messages, err)
		}
		msg := got.Messages[0]
		if !msg.IsAnchor || msg.ArchiveID != archived.ArchiveID || msg.EntryID != qa.EntryID || msg.Question != question || msg.Answer != answer {
			t.Fatalf("read_archive %+v returned the wrong anchor: %+v", req, msg)
		}
	}
}

type inboxTraceResultEngine struct {
	*native.Engine
	result engine.IngestResult
	err    error
}

func (e *inboxTraceResultEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	e.result, e.err = e.Engine.Ingest(ctx, req)
	return e.result, e.err
}

func TestNativeInboxRetryConfirmsLegacyTraceWrite(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	mem, err := native.Open(ctx, native.Config{DBPath: filepath.Join(dir, native.NativeDBFilename)})
	require(t, err)
	t.Cleanup(func() { require(t, mem.Close()) })
	eng := &inboxTraceResultEngine{Engine: mem}
	const ds, session, key, agentID = "ds", "legacy-trace-session", "trace-key", "legacy-agent"
	require(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: ds}))
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: agentID, Name: agentID, Kind: "codex"}))
	access := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: agentID, Access: &access}))
	const payload = `{"idempotency_key":"trace-key","source_meta":{"session_id":"legacy-trace-session","node_set":["legacy"],"external_metadata":{"agent_id":"legacy-agent"}},"content":{"origin_function":"Read","result":9007199254740993}}`
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{CaptureKey: key, UserID: agentID, DatasetID: ds, SessionID: session, MessageID: "trace", PayloadSHA256: "original-request-digest", EntryType: "capture_trace"},
		Inbox: domain.CaptureInboxItem{ID: "trace-task", ProjectID: "p", DatasetID: ds, SessionID: session, AgentID: agentID,
			MessageID: "trace", CaptureKey: key, Kind: "capture_trace", PayloadJSON: payload},
	})
	require(t, err)
	first, err := store.ClaimNextInboxItem(ctx)
	require(t, err)
	if first.Attempts != 1 {
		t.Fatalf("interrupted claim = %+v", first)
	}
	// The old float64 writer rounded the large integer after adding the node set.
	legacy, err := mem.Ingest(ctx, engine.IngestRequest{Kind: engine.IngestKindCaptureTrace, Scope: engine.Scope{DatasetID: ds},
		IdempotencyKey: key, Content: json.RawMessage(`{"origin_function":"Read","result":9007199254740992}`),
		SourceMeta: engine.SourceMeta{SessionID: session, NodeSet: []string{"legacy"}, ExternalMetadata: map[string]any{"agent_id": agentID}}})
	require(t, err)
	db, err := sql.Open("sqlite", filepath.Join(dir, native.NativeDBFilename))
	require(t, err)
	const legacyID = "e88962f3-96b8-4cbc-9bc6-65a9bb96eed9"
	_, err = db.ExecContext(ctx, "UPDATE raw_entries SET id=? WHERE id=?", legacyID, legacy.EntryID)
	require(t, err)
	require(t, db.Close())
	legacy.EntryID = legacyID
	const legacyHash = "13d0213e52a6731a1c025ab93d2d861aabbecb1fe3e69f13d05554e4d46d6239"
	if legacy.ContentHash != legacyHash {
		t.Fatalf("legacy fixture has the wrong hash: %+v", legacy)
	}
	require(t, store.RequeueInboxItem(ctx, first.ID))
	before, err := store.GetCaptureReceipt(ctx, key)
	require(t, err)
	if before.Status != "pending" || before.EntryID != "" {
		t.Fatalf("test setup confirmed the interrupted receipt: %+v", before)
	}
	s, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, ManagementToken: nativeTestManagement})
	require(t, err)
	t.Cleanup(func() { require(t, s.Shutdown(context.Background())) })
	s.SetManagedEngineGate(true)
	worked, err := s.Inbox().ProcessOnce(ctx)
	require(t, err)
	after, err := store.GetCaptureReceipt(ctx, key)
	require(t, err)
	if !worked || eng.err != nil || !eng.result.Deduplicated || eng.result.EntryID != legacy.EntryID ||
		eng.result.ContentHash != legacy.ContentHash || after.Status != "saved" || after.EntryID != legacy.EntryID {
		t.Fatalf("retry did not recover the existing Native receipt: worked=%t ingest=%+v err=%v domain=%+v legacy=%+v",
			worked, eng.result, eng.err, after, legacy)
	}
}
