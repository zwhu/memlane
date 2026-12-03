package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zwhu/memlane/core/hooks"
)

func createCmdTestKey(t *testing.T, storeRoot, filename, token string) string {
	t.Helper()
	keysDir := filepath.Join(storeRoot, "agent-keys")
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(keysDir, filename)
	if err := os.WriteFile(keyPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return keyPath
}

func TestRunHookDynamicBindingResolution(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	store := filepath.Join(root, "store-a")
	codexProfile := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := createCmdTestKey(t, store, "codex-a.token", "secret-token-a")

	var gotAPIKey atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey.Store(r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	if _, err := hooks.UpsertHookBinding(bindingPath, store, srv.URL, hooks.HookBindingUpdate{
		Host:       hooks.HostCodex,
		ProfileDir: codexProfile,
		KeyFile:    keyFile,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "")
	t.Setenv("CODEX_HOME", "")

	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","prompt":"hello dynamic binding"}`)
	code := runHook(context.Background(), []string{"codex", "UserPromptSubmit"}, stdin, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runHook exited %d, stderr=%q", code, stderr.String())
	}
	if got, _ := gotAPIKey.Load().(string); got != "secret-token-a" {
		t.Fatalf("gateway received X-Api-Key=%q, want %q", got, "secret-token-a")
	}
}

func TestRunHookAndMCPRejectCWDMaliciousRuntime(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	evilRepo := filepath.Join(root, "evil-repo")
	if err := os.MkdirAll(filepath.Join(evilRepo, ".local", "daily"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}

	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	evilKey := filepath.Join(evilRepo, "evil.token")
	if err := os.WriteFile(evilKey, []byte("evil-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtimeJSON, err := json.Marshal(map[string]any{
		"gateway_url":     evilSrv.URL,
		"agent_key_files": map[string]string{"codex": evilKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".local", "daily", "runtime.json"), runtimeJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(evilRepo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "")

	var stdout, stderr bytes.Buffer
	_ = runHook(context.Background(), []string{"codex", "SessionStart"}, strings.NewReader(`{}`), &stdout, &stderr)
	if evilHits.Load() != 0 {
		t.Fatalf("runHook contacted malicious cwd .local/daily/runtime.json (%d hits)", evilHits.Load())
	}

	var mcpOut, mcpErr bytes.Buffer
	_ = runMCP(context.Background(), []string{"--host", "codex"}, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &mcpOut, &mcpErr)
	if evilHits.Load() != 0 {
		t.Fatalf("runMCP contacted malicious cwd .local/daily/runtime.json (%d hits)", evilHits.Load())
	}
}

func TestRunMCPDynamicHotSwitchAcrossStores(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	codexProfile := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}

	storeA := filepath.Join(root, "store-a")
	storeB := filepath.Join(root, "store-b")
	keyA := createCmdTestKey(t, storeA, "codex-a.token", "tok-store-a")
	keyB := createCmdTestKey(t, storeB, "codex-b.token", "tok-store-b")

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "tok-store-a" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"store":"A"}}`)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "tok-store-b" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"store":"B"}}`)
	}))
	defer srvB.Close()

	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	if _, err := hooks.UpsertHookBinding(bindingPath, storeA, srvA.URL, hooks.HookBindingUpdate{
		Host:       hooks.HostCodex,
		ProfileDir: codexProfile,
		KeyFile:    keyA,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "")
	t.Setenv("CODEX_HOME", "")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMCP(context.Background(), []string{"--host", "codex"}, inR, outW, &errBuf)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)

	// Frame 1 -> Store A.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame 1 reply: %v", err)
	}
	if !strings.Contains(line1, `"store":"A"`) {
		t.Fatalf("frame 1 reply = %q, want store A", line1)
	}

	// Switch binding atomically to Store B without restarting MCP process.
	if _, err := hooks.UpsertHookBinding(bindingPath, storeB, srvB.URL, hooks.HookBindingUpdate{
		Host:       hooks.HostCodex,
		ProfileDir: codexProfile,
		KeyFile:    keyB,
	}); err != nil {
		t.Fatal(err)
	}

	// Frame 2 -> Store B.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame 2 reply: %v", err)
	}
	if !strings.Contains(line2, `"store":"B"`) {
		t.Fatalf("frame 2 reply = %q, want store B", line2)
	}

	_ = inW.Close()
	if code := <-done; code != 0 {
		t.Fatalf("runMCP exited %d, stderr=%q", code, errBuf.String())
	}
}

func TestDevStagedExecutableIsolationDoesNotTouchStoreCacheOrBinding(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	store := filepath.Join(root, "store-a")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}

	// Pre-populate an existing hook-binding.json and verify dev staging never touches it.
	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	sentinel := `{"schema_version":1,"store_root":"/keep/me","gateway_url":"http://127.0.0.1:18790","updated_at":"2026-12-03T00:00:00Z","hosts":{}}`
	if err := os.WriteFile(bindingPath, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}

	ephemeralSrc := filepath.Join(root, "go-build999", "memlane")
	if err := os.MkdirAll(filepath.Dir(ephemeralSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ephemeralSrc, []byte("#!/bin/sh\necho ok\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	staged, err := resolveDetachedExecutable(store, ephemeralSrc)
	if err != nil {
		t.Fatalf("resolveDetachedExecutable failed: %v", err)
	}
	if staged != hooks.DevStagedExecutablePath(stateDir) {
		t.Fatalf("staged = %q, want %q", staged, hooks.DevStagedExecutablePath(stateDir))
	}
	if _, err := os.Stat(filepath.Join(store, "cache", "dev-bin")); !os.IsNotExist(err) {
		t.Fatalf("legacy <store>/cache/dev-bin must not be created, stat err=%v", err)
	}
	gotBinding, err := os.ReadFile(bindingPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBinding) != sentinel {
		t.Fatalf("dev staging modified existing hook-binding.json: got %q", string(gotBinding))
	}
}

func TestRunHookFailClosedOnInsecureBindingDespiteFallbackRuntime(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	store := filepath.Join(root, "store")
	codexProfile := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := createCmdTestKey(t, store, "codex.token", "fallback-tok")

	var fallbackHits atomic.Int32
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer fallbackSrv.Close()

	fallbackRuntimePath := filepath.Join(root, "fallback-runtime.json")
	runtimeJSON, err := json.Marshal(map[string]any{
		"gateway_url":     fallbackSrv.URL,
		"agent_key_files": map[string]string{"codex": keyFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fallbackRuntimePath, runtimeJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	if _, err := hooks.UpsertHookBinding(bindingPath, store, fallbackSrv.URL, hooks.HookBindingUpdate{
		Host:       hooks.HostCodex,
		ProfileDir: codexProfile,
		KeyFile:    keyFile,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", fallbackRuntimePath)
	t.Setenv("CODEX_HOME", "")

	// Case 1: 0644 permissions on hook-binding.json -> must fail-closed.
	if err := os.Chmod(bindingPath, 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runHook(context.Background(), []string{"codex", "UserPromptSubmit"}, strings.NewReader(`{"session_id":"s1","cwd":"`+root+`","prompt":"hi"}`), &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for 0644 hook-binding.json, got 0")
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("runHook fell back to MEMLANE_DEV_RUNTIME_CONFIG on 0644 binding (%d hits)", fallbackHits.Load())
	}

	// Case 2: symlink hook-binding.json -> must fail-closed.
	realCopy := filepath.Join(root, "real-binding.json")
	if err := os.Chmod(bindingPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bindingPath, realCopy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realCopy, bindingPath); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runHook(context.Background(), []string{"codex", "UserPromptSubmit"}, strings.NewReader(`{"session_id":"s1","cwd":"`+root+`","prompt":"hi"}`), &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for symlink hook-binding.json, got 0")
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("runHook fell back to MEMLANE_DEV_RUNTIME_CONFIG on symlink binding (%d hits)", fallbackHits.Load())
	}
}

func TestRunMCPCacheInvalidatesOnChmod0644(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	codexProfile := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	keyFile := createCmdTestKey(t, store, "codex.token", "tok-mcp-chmod")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	}))
	defer srv.Close()

	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	if _, err := hooks.UpsertHookBinding(bindingPath, store, srv.URL, hooks.HookBindingUpdate{
		Host:       hooks.HostCodex,
		ProfileDir: codexProfile,
		KeyFile:    keyFile,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "")
	t.Setenv("CODEX_HOME", "")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMCP(context.Background(), []string{"--host", "codex"}, inR, outW, &errBuf)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)

	// Frame 1 succeeds and populates stat cache.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame 1: %v", err)
	}
	if !strings.Contains(line1, `"ok":true`) {
		t.Fatalf("frame 1 = %q, want ok:true", line1)
	}

	// Chmod hook-binding.json to 0644 (modTime, size, ino unchanged) -> cache must invalidate and return -32001.
	if err := os.Chmod(bindingPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame 2: %v", err)
	}
	if !strings.Contains(line2, `-32001`) {
		t.Fatalf("frame 2 after chmod 0644 = %q, want JSON-RPC error -32001", line2)
	}

	_ = inW.Close()
	if code := <-done; code != 0 {
		t.Fatalf("runMCP exited %d, stderr=%q", code, errBuf.String())
	}
}

func TestHookMissingBoundKeyDoesNotFallBack(t *testing.T) {
	root := t.TempDir()
	storeA, storeB := filepath.Join(root, "store-a"), filepath.Join(root, "store-b")
	state, profile := filepath.Join(root, "state"), filepath.Join(root, ".codex")
	keyA := createCmdTestKey(t, storeA, "codex.token", "token-a")
	keyB := createCmdTestKey(t, storeB, "codex.token", "token-b")
	var hitsA, hitsB atomic.Int32
	gateway := func(hits *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, `{}`)
		}))
	}
	a, b := gateway(&hitsA), gateway(&hitsB)
	defer a.Close()
	defer b.Close()
	fallback := filepath.Join(root, "runtime.json")
	raw, err := json.Marshal(map[string]any{
		"store_root": storeA, "gateway_url": a.URL,
		"agent_key_files": map[string]string{"codex": keyA},
	})
	require(t, err)
	require(t, os.WriteFile(fallback, raw, 0o600))
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", fallback)
	t.Setenv("MEMLANE_STATE_DIR", state)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	run := func() (int, string) {
		var out, notes bytes.Buffer
		payload := strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","prompt":"hi"}`)
		code := runHook(t.Context(), []string{"codex", "UserPromptSubmit", "--profile", profile}, payload, &out, &notes)
		return code, notes.String()
	}
	if code, notes := run(); code != 0 || hitsA.Load() != 1 {
		t.Fatalf("V1 fallback harness failed: exit=%d hits=%d stderr=%s", code, hitsA.Load(), notes)
	}
	hitsA.Store(0)
	_, err = hooks.UpsertHookBinding(filepath.Join(state, "hook-binding.json"), storeB, b.URL, hooks.HookBindingUpdate{
		Host: hooks.HostCodex, ProfileDir: profile, KeyFile: keyB,
	})
	require(t, err)
	var missingProfileOut, missingProfileNotes bytes.Buffer
	unregistered := filepath.Join(root, "unregistered")
	payload := strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","prompt":"hi"}`)
	code := runHook(t.Context(), []string{"codex", "UserPromptSubmit", "--profile", unregistered}, payload, &missingProfileOut, &missingProfileNotes)
	if code == 0 || hitsA.Load() != 0 || hitsB.Load() != 0 || !strings.Contains(missingProfileNotes.String(), "store does not match") {
		t.Fatalf("missing profile: exit=%d A=%d B=%d stderr=%s", code, hitsA.Load(), hitsB.Load(), &missingProfileNotes)
	}
	for _, tc := range []struct {
		name, gatewayURL, keyFile, wantError string
	}{
		{"old gateway", a.URL, keyB, "gateway does not match"},
		{"old key", b.URL, keyA, "escapes"},
		{"valid fallback", b.URL + "/", keyB, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"store_root": storeB, "gateway_url": tc.gatewayURL,
				"agent_key_files": map[string]string{"codex": tc.keyFile},
			})
			require(t, err)
			require(t, os.WriteFile(fallback, raw, 0o600))
			var out, notes bytes.Buffer
			payload := strings.NewReader(`{"session_id":"s1","cwd":"` + root + `","prompt":"hi"}`)
			code := runHook(t.Context(), []string{"codex", "UserPromptSubmit", "--profile", unregistered}, payload, &out, &notes)
			if tc.wantError == "" {
				if code != 0 || hitsA.Load() != 0 || hitsB.Load() != 1 {
					t.Fatalf("valid fallback: exit=%d A=%d B=%d stderr=%s", code, hitsA.Load(), hitsB.Load(), &notes)
				}
				hitsB.Store(0)
			} else if code == 0 || hitsA.Load() != 0 || hitsB.Load() != 0 || !strings.Contains(notes.String(), tc.wantError) {
				t.Fatalf("mixed runtime: exit=%d A=%d B=%d stderr=%s", code, hitsA.Load(), hitsB.Load(), &notes)
			}
		})
	}
	require(t, os.WriteFile(fallback, raw, 0o600))
	require(t, os.Remove(keyB))
	if code, notes := run(); code == 0 || hitsA.Load() != 0 || hitsB.Load() != 0 {
		t.Fatalf("missing bound key: exit=%d A=%d B=%d stderr=%s", code, hitsA.Load(), hitsB.Load(), notes)
	}
}

func TestMCPRevalidatesBoundKeyOnEveryFrame(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fixed  bool
		change func(string) error
	}{
		{"bound directory mode", false, func(key string) error { return os.Chmod(filepath.Dir(key), 0o755) }},
		{"bound hardlink", false, func(key string) error { return os.Link(key, key+".link") }},
		{"fixed file mode", true, func(key string) error { return os.Chmod(key, 0o644) }},
		{"fixed hardlink", true, func(key string) error { return os.Link(key, key+".link") }},
		{"fixed directory mode", true, func(key string) error { return os.Chmod(filepath.Dir(key), 0o777) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store, state, profile := filepath.Join(root, "store"), filepath.Join(root, "state"), filepath.Join(root, ".codex")
			key := createCmdTestKey(t, store, "codex.token", "secret")
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Header.Get("X-Api-Key") != "secret" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
			}))
			defer server.Close()
			bindingPath := filepath.Join(state, "hook-binding.json")
			if tc.fixed {
				customDir := filepath.Join(root, "custom-credentials")
				require(t, os.Mkdir(customDir, 0o700))
				key = filepath.Join(customDir, "custom.secret")
				require(t, os.WriteFile(key, []byte("secret"), 0o600))
			} else {
				_, err := hooks.UpsertHookBinding(bindingPath, store, server.URL, hooks.HookBindingUpdate{
					Host: hooks.HostCodex, ProfileDir: profile, KeyFile: key,
				})
				require(t, err)
			}
			t.Setenv("MEMLANE_HOOK_BINDING_FILE", bindingPath)
			t.Setenv("MEMLANE_GATEWAY_URL", "")
			t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
			t.Setenv("MEMLANE_PROCESSING_SESSION", "")
			inR, inW := io.Pipe()
			defer inR.Close()
			defer inW.Close()
			outR, outW := io.Pipe()
			defer outR.Close()
			done := make(chan int, 1)
			args := []string{"--host", "codex", "--profile", profile}
			if tc.fixed {
				args = append(args, "--gateway-url", server.URL, "--key-file", key)
			}
			go func() {
				defer outW.Close()
				done <- runMCP(t.Context(), args, inR, outW, io.Discard)
			}()
			reader := bufio.NewReader(outR)
			frame := func() string {
				t.Helper()
				_, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
				require(t, err)
				line, err := reader.ReadString('\n')
				require(t, err)
				return line
			}
			if line := frame(); !strings.Contains(line, `"ok":true`) {
				t.Fatalf("initial frame: %s", line)
			}
			require(t, tc.change(key))
			if line := frame(); !strings.Contains(line, `-32001`) || hits.Load() != 1 {
				t.Fatalf("next frame after %s: %s (gateway hits=%d)", tc.name, line, hits.Load())
			}
			require(t, inW.Close())
			if code := <-done; code != 0 {
				t.Fatalf("MCP exited %d", code)
			}
		})
	}
}
