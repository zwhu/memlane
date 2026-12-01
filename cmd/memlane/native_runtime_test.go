package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway/completion"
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
	if cfg.Embedding.APIKeyFile != filepath.Join(filepath.Dir(config), "embedding.token") {
		t.Fatalf("embedding key path = %q", cfg.Embedding.APIKeyFile)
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

	for _, name := range []string{"", "cognee"} {
		path := writeNativeRuntime(t, config, map[string]any{"engine": name, "official_data": "legacy"})
		cfg, err := readRuntime(path)
		require(t, err)
		resolved, err := resolveRuntime(cfg)
		require(t, err)
		if resolved.Engine != "cognee" || !resolved.RequiresPython || !resolved.RequiresEngineLoopback ||
			resolved.NativeDBPath != "" || resolved.GatewayURL != "http://127.0.0.1:18790" ||
			resolved.CanonicalStoreRoot != filepath.Join(filepath.Dir(path), "legacy") {
			t.Fatalf("legacy resolution = %+v", resolved)
		}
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
	require(t, prepareNativeGateway(ctx, stack.Gateway))
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require(t, stack.Gateway.Shutdown(stop))
		require(t, stack.Profiles.Close(stop))
	})
	handler := stack.Gateway.Handler()
	assertNativeSetupHealth(t, nativeHandlerRequest(t, handler, "GET", "/api/health", "", 200))
	caps := asObject(t, nativeHandlerRequest(t, handler, "GET", "/api/capabilities", "", 200)["capabilities"])
	codeSearch, _ := caps["code_search"].(bool) // The wire omits false code_search.
	if caps["tool_graph"] != false || codeSearch || caps["file_sync"] != true ||
		!reflect.DeepEqual(caps["search_modes"], []any{"chunks", "hybrid", "graph"}) {
		t.Fatalf("capabilities = %v", caps)
	}
	monitor := nativeHandlerRequest(t, handler, "GET", "/v1/runtime/monitor", "", 200)
	if monitor["vector_mode"] != "fts_fallback" || asObject(t, monitor["inbox"])["extraction_paused"] != true ||
		asObject(t, monitor["engine"])["mode"] != "setup_ready" {
		t.Fatalf("initial monitor = %v", monitor)
	}

	require(t, store.UpsertProject(ctx, domain.Project{ID: "native-project", Name: "Native", DatasetID: "native-dataset"}))
	for _, route := range []string{"code-index", "tool-graph"} {
		out := nativeHandlerRequest(t, handler, "POST", "/api/projects/native-project/"+route, "{}", 501)
		if out["error"] != "unsupported_capability" {
			t.Fatalf("%s = %v", route, out)
		}
	}
	preview := nativeHandlerRequest(t, handler, "GET", "/api/projects/native-project/tool-graph/preview", "", 200)
	if preview["supported"] != false {
		t.Fatalf("preview = %v", preview)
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
				return `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`, nil
			case req.OriginalSchema != nil:
				return `{"ok":true,"summary":"Schema check passed."}`, nil
			default:
				return "OK", nil
			}
		},
	})
	require(t, err)
	completer := bridgeCompleter{executor: exec, discovery: discovery}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	probe, err := completer.Probe(ctx, engine.ProbeRequest{
		GenerationMode: "agent_bridge", BackendKind: agents.HostTraeX,
		Environment: map[string]string{"LLM_MODEL": "trae/test-model", "LLM_PROVIDER": "trae"},
		Runtime:     map[string]any{"output_language": "en"},
	})
	require(t, err)
	if probe.Status != "passed" || !probe.PlainPassed || !probe.SchemaPassed || !probe.QualityPassed || probe.AdapterCalls != 3 {
		t.Fatalf("candidate probe without active profile = %+v", probe)
	}
	saved, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "active", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "test-model",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, saved.ProfileID, saved.Revision))
	server, err := completion.NewServer(completion.Config{Token: nativeTestManagement, SharedExecutor: exec})
	require(t, err)

	temp, tokens := 0.0, 0
	call := native.CompletionRequest{
		GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "test-model"},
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
