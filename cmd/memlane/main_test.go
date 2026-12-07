package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
)

func invoke(t *testing.T, input string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), args, strings.NewReader(input), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestHeadlessDispatch(t *testing.T) {
	for _, arg := range []string{"--help", "help", "-h"} {
		code, out, notes := invoke(t, "", arg)
		if code != 0 || notes != "" {
			t.Fatalf("%d %q %q", code, out, notes)
		}
		for _, command := range []string{"app", "daemon", "hook", "mcp", "setup", "dev"} {
			if !strings.Contains(out, command) {
				t.Fatal(out)
			}
		}
	}
	if code, _, _ := invoke(t, "", "daemon", "--help"); code != 0 {
		t.Fatal(code)
	}
	t.Setenv("MEMLANE_PROCESSING_SESSION", "1")
	if code, out, notes := invoke(t, "invalid", "hook", "pi", "recall"); code != 0 || out != "{}\n" || notes != "" {
		t.Fatalf("%d %q %q", code, out, notes)
	}
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	if code, out, notes := invoke(t, `{"prompt":"q"}`, "hook", "codex", "UserPromptSubmit",
		"--gateway-url", "http://127.0.0.1:1", "--key-file", filepath.Join(t.TempDir(), "missing")); code != 0 || out != "{}\n" || notes != "" {
		t.Fatalf("%d %q %q", code, out, notes)
	}
}

func TestHookDispatchForwarding(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, err)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/recall" || r.Header.Get("X-Api-Key") != "agent-test" {
			t.Error("wrong CLI hook forwarding")
		}
		if _, err := io.WriteString(w, `{"hits":[{"title":"hook context"}]}`); err != nil {
			t.Error(err)
		}
	})
	gateway := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	gateway.Start()
	defer gateway.Close()
	key := filepath.Join(t.TempDir(), "key")
	require(t, os.WriteFile(key, []byte("agent-test"), 0o600))
	t.Setenv("MEMLANE_GATEWAY_URL", gateway.URL)
	t.Setenv("MEMLANE_AGENT_KEY_FILE", key)
	code, out, notes := invoke(t, `{"prompt":"help","cwd":"/tmp"}`, "hook", "antigravity", "UserPromptSubmit")
	if code != 0 || notes != "" || !strings.Contains(out, "hook context") {
		t.Fatalf("%d %q %q", code, out, notes)
	}
}

func TestHookSessionStartRuntimeFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, err)
	requests := make(chan map[string]any, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/recall" || r.Header.Get("X-Api-Key") != "runtime-codex-key" {
			t.Errorf("unexpected request %s key=%q", r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- body
		if _, err := io.WriteString(w, `{"context":"restored via runtime fallback"}`); err != nil {
			t.Error(err)
		}
	})
	gateway := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	gateway.Start()
	defer gateway.Close()

	dir := t.TempDir()
	key := filepath.Join(dir, "codex.key")
	require(t, os.WriteFile(key, []byte("runtime-codex-key\n"), 0o600))
	cfgPath := filepath.Join(dir, "runtime.json")
	cfgBytes, err := json.Marshal(map[string]any{
		"gateway_url":     gateway.URL,
		"agent_key_files": map[string]string{"codex": key},
	})
	require(t, err)
	require(t, os.WriteFile(cfgPath, cfgBytes, 0o600))
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", cfgPath)

	code, out, notes := invoke(t, `{"source":"startup","cwd":"/tmp","session_id":"s1"}`, "hook", "codex", "SessionStart")
	if code != 0 || out != "{}\n" || notes != "" || len(requests) != 0 {
		t.Fatalf("startup must remain a zero-network no-op: code=%d out=%q notes=%q reqs=%d", code, out, notes, len(requests))
	}

	code, out, notes = invoke(t, `{"source":"compact","cwd":"/tmp","session_id":"s1"}`, "hook", "codex", "SessionStart")
	if code != 0 || notes != "" || !strings.Contains(out, "restored via runtime fallback") {
		t.Fatalf("compact restore failed: code=%d out=%q notes=%q", code, out, notes)
	}
	select {
	case got := <-requests:
		if got["purpose"] != "compact_restore" || got["mode"] != "hybrid" {
			t.Fatalf("unexpected recall body: %+v", got)
		}
	default:
		t.Fatal("expected /recall request on SessionStart compact")
	}
}

func TestDevSyncHooksDryRunApplyAndIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	storeRoot := filepath.Join(t.TempDir(), "official-store")
	codexProfile := filepath.Join(home, ".codex")
	require(t, os.MkdirAll(codexProfile, 0o700))
	require(t, os.MkdirAll(filepath.Join(storeRoot, "agent-keys"), 0o700))

	// Create deterministic existing key for codex (leave traex unconnected).
	sum := sha256.Sum256([]byte(codexProfile))
	codexKey := filepath.Join(storeRoot, "agent-keys", "codex-"+hex.EncodeToString(sum[:12])+".token")
	require(t, os.WriteFile(codexKey, []byte("codex-secret\n"), 0o600))

	fakeBin := filepath.Join(t.TempDir(), "memlane-beta")
	require(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	cfgRaw, err := json.Marshal(map[string]string{
		"store_root":  storeRoot,
		"gateway_url": "http://127.0.0.1:18777",
	})
	require(t, err)
	require(t, os.WriteFile(cfgPath, cfgRaw, 0o600))

	// Seed an outdated codex hooks.json missing PreCompact plus an unrelated third-party hook.
	hooksPath := filepath.Join(codexProfile, "hooks.json")
	initial := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"echo third-party"}]}]}}`
	require(t, os.WriteFile(hooksPath, []byte(initial), 0o600))

	// 1. Dry-run previews changes without mutating hooks.json.
	code, out, notes := invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--binary", fakeBin, "--dry-run", "--json")
	if code != 0 || notes != "" {
		t.Fatalf("dry-run failed: code=%d out=%q stderr=%q", code, out, notes)
	}
	var dry struct {
		Applied bool                     `json:"applied"`
		Skill   hooks.SkillInstallResult `json:"skill"`
		Hosts   []struct {
			Host    string   `json:"host"`
			Changed bool     `json:"changed"`
			Applied bool     `json:"applied"`
			Files   []string `json:"files"`
		} `json:"hosts"`
	}
	require(t, json.Unmarshal([]byte(out), &dry))
	if dry.Applied || len(dry.Hosts) != 1 || dry.Hosts[0].Host != "codex" || !dry.Hosts[0].Changed || dry.Hosts[0].Applied {
		t.Fatalf("unexpected dry-run result: %+v", dry)
	}
	afterDry, err := os.ReadFile(hooksPath)
	require(t, err)
	if string(afterDry) != initial {
		t.Fatalf("dry-run mutated hooks.json: %s", afterDry)
	}
	if _, err := os.Stat(dry.Skill.Path); dry.Skill.Action != "created" || !os.IsNotExist(err) {
		t.Fatalf("unexpected skill dry-run: %+v, stat=%v", dry.Skill, err)
	}

	if got := hooks.ReadSyncedHookBinary(storeRoot, "codex", codexProfile); got != "" {
		t.Fatalf("dry-run persisted a hook binary: %q", got)
	}

	// 2. Apply writes PreCompact while preserving unrelated third-party hooks and existing key.
	code, out, notes = invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--host", "codex", "--binary", fakeBin, "--apply", "--json")
	if code != 0 || notes != "" {
		t.Fatalf("apply failed: code=%d out=%q stderr=%q", code, out, notes)
	}
	var applied struct {
		Applied bool                     `json:"applied"`
		Skill   hooks.SkillInstallResult `json:"skill"`
		Hosts   []struct {
			Host    string `json:"host"`
			Changed bool   `json:"changed"`
			Applied bool   `json:"applied"`
		} `json:"hosts"`
	}
	require(t, json.Unmarshal([]byte(out), &applied))
	if !applied.Applied || len(applied.Hosts) != 1 || !applied.Hosts[0].Applied {
		t.Fatalf("unexpected apply result: %+v", applied)
	}
	skill, err := os.ReadFile(applied.Skill.Path)
	require(t, err)
	if applied.Skill.Action != "created" || applied.Skill.Version != hooks.MemlaneRecallSkillVersion ||
		!strings.Contains(string(skill), fmt.Sprintf("\nversion: %d\n", hooks.MemlaneRecallSkillVersion)) {
		t.Fatalf("skill not installed: %+v", applied.Skill)
	}
	bindingPath, err := hooks.ResolveBindingFilePath(home, os.Getenv)
	require(t, err)
	_, entry, found, err := hooks.ReadHookBinding(bindingPath, "codex", codexProfile)
	require(t, err)
	if !found || entry.HooksVersion != hooks.ManagedHooksVersion {
		t.Fatalf("hook version not recorded: %+v", entry)
	}
	written, err := os.ReadFile(hooksPath)
	require(t, err)
	if !strings.Contains(string(written), `"PreCompact"`) || !strings.Contains(string(written), "echo third-party") || !strings.Contains(string(written), fakeBin) {
		t.Fatalf("unexpected hooks.json after apply: %s", written)
	}

	if got := hooks.ReadSyncedHookBinary(storeRoot, "codex", codexProfile); got != fakeBin {
		t.Fatalf("persisted hook binary = %q, want %q", got, fakeBin)
	}
	cachePath := filepath.Join(storeRoot, "cache", "hook-binaries.json")
	info, err := os.Stat(cachePath)
	require(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("hook binary file mode = %o", info.Mode().Perm())
	}
	info, err = os.Stat(filepath.Dir(cachePath))
	require(t, err)
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("hook binary cache directory mode = %o", info.Mode().Perm())
	}

	// 3. Repeat dry-run is idempotent (changed=false).
	code, out, notes = invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--host", "codex", "--binary", fakeBin, "--dry-run", "--json")
	if code != 0 || notes != "" {
		t.Fatalf("repeat dry-run failed: code=%d out=%q stderr=%q", code, out, notes)
	}
	require(t, json.Unmarshal([]byte(out), &dry))
	if len(dry.Hosts) != 1 || dry.Hosts[0].Changed {
		t.Fatalf("expected idempotent sync, got: %+v", dry)
	}

	// 4. Unconnected host explicitly requested returns non-zero without minting a key.
	code, _, _ = invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--host", "traex", "--binary", fakeBin, "--dry-run", "--json")
	if code == 0 {
		t.Fatal("expected error for unconnected host without existing key file")
	}
}

func TestReadSyncedHookBinaryRejectsInvalidPaths(t *testing.T) {
	storeRoot := t.TempDir()
	codexProfile := t.TempDir()
	path := filepath.Join(storeRoot, "cache", "hook-binary.path")
	require(t, os.MkdirAll(filepath.Dir(path), 0o700))
	for _, content := range []string{"", "memlane-beta", "/opt/../bin/memlane-beta", "/opt/memlane-beta\x00", "/opt/memlane-beta\nother"} {
		require(t, os.WriteFile(path, []byte(content), 0o600))
		if got := hooks.ReadSyncedHookBinary(storeRoot, "codex", codexProfile); got != "" {
			t.Errorf("readSyncedHookBinary accepted %q as %q", content, got)
		}
	}
}

type stubMCPEngine struct {
	lastReq engine.SearchRequest
}

func (s *stubMCPEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{OK: true, Engine: "native"}, nil
}

func (s *stubMCPEngine) Ingest(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
	return engine.IngestResult{OK: true}, nil
}

func (s *stubMCPEngine) Extract(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
	return engine.ExtractResult{OK: true}, nil
}

func (s *stubMCPEngine) Search(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	s.lastReq = req
	return engine.SearchResult{
		OK: true,
		Hits: []engine.SearchHit{{
			DatasetID:  "ds-demo",
			DocumentID: "doc-1",
			Title:      "MCP Bridge Note",
			Snippet:    "Stdio MCP bridge forwards X-Api-Key cleanly.",
		}},
	}, nil
}

func (s *stubMCPEngine) ListItems(context.Context, engine.ListRequest) (engine.ListResult, error) {
	return engine.ListResult{}, nil
}

func (s *stubMCPEngine) GetItem(context.Context, engine.Scope, string) (engine.Item, error) {
	return engine.Item{}, nil
}

func (s *stubMCPEngine) DeleteItem(context.Context, engine.Scope, string) error {
	return nil
}

func (s *stubMCPEngine) Graph(context.Context, engine.GraphRequest) (engine.GraphPayload, error) {
	return engine.GraphPayload{}, nil
}

func TestMCPStdioBridgeEndToEnd(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	t.Setenv("MEMLANE_GATEWAY_URL", "")
	t.Setenv("MEMLANE_AGENT_KEY_FILE", "")

	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	require(t, err)
	defer store.Close()
	ctx := context.Background()

	keyFile := filepath.Join(t.TempDir(), "codex.token")
	const secret = "mcp-bridge-test-secret-0123456789"
	require(t, os.WriteFile(keyFile, []byte(secret+"\n"), 0o600))
	require(t, store.ConnectAgent(ctx, domain.Agent{
		ID: "codex-1", Kind: "codex", Name: "Codex", KeyFile: keyFile, DefaultAccess: domain.AccessNone,
	}))
	require(t, store.UpsertProject(ctx, domain.Project{
		ID: "proj-demo", Name: "Demo", DatasetID: "ds-demo", Aliases: []string{"/tmp/demo"},
	}))
	readAccess := domain.AccessRead
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "proj-demo", AgentID: "codex-1", Access: &readAccess,
	}))

	eng := &stubMCPEngine{}
	mcpSrv, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	require(t, err)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, err)
	gw := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mcpSrv.Handler()}}
	gw.Start()
	defer gw.Close()

	// 1. Full handshake + notification (202 -> no output) + tools/list + tools/call recall (scoped + fail-closed unscoped).
	stdin := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"recall","arguments":{"project_id":"proj-demo","query":"stdio bridge"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"recall","arguments":{"query":"stdio bridge"}}}`,
	}, "\n") + "\n"
	code, out, notes := invoke(t, stdin, "mcp", "--gateway-url", gw.URL, "--key-file", keyFile)
	if code != 0 || notes != "" {
		t.Fatalf("mcp bridge failed: code=%d stderr=%q out=%q", code, notes, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSON-RPC responses (notification must emit none), got %d:\n%s", len(lines), out)
	}
	byID := map[float64]map[string]any{}
	for _, line := range lines {
		var msg map[string]any
		require(t, json.Unmarshal([]byte(line), &msg))
		id, ok := msg["id"].(float64)
		if !ok {
			t.Fatalf("unexpected message without numeric id: %s", line)
		}
		byID[id] = msg
	}
	initResult := byID[1]["result"].(map[string]any)
	if initResult["protocolVersion"] != "2025-03-26" {
		t.Fatalf("unexpected initialize result: %+v", initResult)
	}
	toolsResult := byID[2]["result"].(map[string]any)
	if len(toolsResult["tools"].([]any)) == 0 {
		t.Fatalf("expected non-empty tools list: %+v", toolsResult)
	}
	recallText, _ := json.Marshal(byID[3]["result"])
	if !strings.Contains(string(recallText), "MCP Bridge Note") || eng.lastReq.Mode != engine.SearchModeHybrid {
		t.Fatalf("unexpected recall response=%s lastReq=%+v", recallText, eng.lastReq)
	}
	unscopedErr, _ := byID[4]["error"].(map[string]any)
	if unscopedErr == nil || unscopedErr["code"] != float64(-32602) {
		t.Fatalf("expected unscoped recall to fail closed with -32602 through transparent stdio bridge, got %+v", byID[4])
	}

	// 2. Wrong key returns -32001 without leaking token, and notification emits nothing.
	wrongKey := filepath.Join(t.TempDir(), "wrong.token")
	require(t, os.WriteFile(wrongKey, []byte("wrong-secret-canary\n"), 0o600))
	authIn := "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":\"a1\",\"method\":\"tools/list\"}\n"
	code, out, notes = invoke(t, authIn, "mcp", "--gateway-url", gw.URL, "--key-file", wrongKey)
	if code != 0 || notes != "" || strings.Contains(out, "wrong-secret-canary") {
		t.Fatalf("auth error handling failed: code=%d stderr=%q out=%q", code, notes, out)
	}
	var authResp struct {
		ID    string `json:"id"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &authResp))
	if authResp.ID != "a1" || authResp.Error.Code != -32001 {
		t.Fatalf("unexpected auth error response: %s", out)
	}

	// 3. Unreachable gateway returns -32603 for request and nothing for notification.
	downIn := "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"ping\"}\n"
	code, out, notes = invoke(t, downIn, "mcp", "--gateway-url", "http://127.0.0.1:1", "--key-file", keyFile, "--timeout", "200ms")
	if code != 0 || notes != "" {
		t.Fatalf("down gateway failed: code=%d stderr=%q out=%q", code, notes, out)
	}
	var downResp struct {
		ID    int `json:"id"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &downResp))
	if downResp.ID != 9 || downResp.Error.Code != -32603 {
		t.Fatalf("unexpected down gateway response: %s", out)
	}

	// 5. Oversized frame returns -32600 without aborting subsequent valid requests.
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	oversized := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("a", mcpMaxFrameBytes+64) + `"}}` + "\n" +
		`{"jsonrpc":"2.0","id":77,"method":"ping"}` + "\n"
	code, out, notes = invoke(t, oversized, "mcp", "--gateway-url", gw.URL, "--key-file", keyFile)
	if code != 0 || notes != "" {
		t.Fatalf("oversized frame test failed: code=%d stderr=%q out=%q", code, notes, out)
	}
	if !strings.Contains(out, `-32600`) || !strings.Contains(out, `"id":77`) {
		t.Fatalf("expected -32600 followed by id 77 response, got: %s", out)
	}

	// 6. http://localhost:<port> is pinned to IPv4 127.0.0.1 (tcp4-only listener succeeds).
	localhostURL := strings.Replace(gw.URL, "127.0.0.1", "localhost", 1)
	code, out, notes = invoke(t, `{"jsonrpc":"2.0","id":55,"method":"ping"}`+"\n", "mcp", "--gateway-url", localhostURL, "--key-file", keyFile)
	if code != 0 || notes != "" || !strings.Contains(out, `"id":55`) || strings.Contains(out, `"error"`) {
		t.Fatalf("localhost IPv4 pinning failed: code=%d stderr=%q out=%q", code, notes, out)
	}

}

func TestMCPStdioLocalResponses(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "1")
	procIn := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-03-26\"}}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"recall\",\"arguments\":{\"query\":\"x\"}}}\n"
	code, out, notes := invoke(t, procIn, "mcp", "--gateway-url", "http://127.0.0.1:1", "--key-file", "/nonexistent")
	if code != 0 || notes != "" {
		t.Fatalf("processing session mcp failed: code=%d stderr=%q out=%q", code, notes, out)
	}
	if !strings.Contains(out, `"tools":[]`) || !strings.Contains(out, `"isError":true`) {
		t.Fatalf("expected empty tools and disabled call in processing session: %s", out)
	}

	keyFile := filepath.Join(t.TempDir(), "agent.token")
	require(t, os.WriteFile(keyFile, []byte("test-key\n"), 0o600))
	// 7. Invalid JSON-RPC IDs ({} / [] / bool) and invalid objects return -32600 with id:null
	// in both processing mode and gateway-failure mode.
	badFrames := strings.Join([]string{
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
		`{"jsonrpc":"2.0","id":[],"method":"ping"}`,
		`{"jsonrpc":"2.0","id":true,"method":"ping"}`,
		`{}`,
	}, "\n") + "\n"
	for _, tc := range []struct {
		name string
		proc string
		url  string
	}{
		{"processing", "1", "http://127.0.0.1:1"},
		{"gateway-down", "", "http://127.0.0.1:1"},
	} {
		t.Setenv("MEMLANE_PROCESSING_SESSION", tc.proc)
		code, out, notes = invoke(t, badFrames, "mcp", "--gateway-url", tc.url, "--key-file", keyFile, "--timeout", "100ms")
		if code != 0 || notes != "" {
			t.Fatalf("%s invalid-id test failed: code=%d stderr=%q out=%q", tc.name, code, notes, out)
		}
		gotLines := strings.Split(strings.TrimSpace(out), "\n")
		if len(gotLines) != 4 {
			t.Fatalf("%s expected 4 -32600 errors, got %d:\n%s", tc.name, len(gotLines), out)
		}
		for _, line := range gotLines {
			if !strings.Contains(line, `"id":null`) || !strings.Contains(line, `-32600`) {
				t.Fatalf("%s expected id:null -32600, got: %s", tc.name, line)
			}
		}
	}
}

func TestShouldStartHiddenAtLogin(t *testing.T) {
	for _, tc := range []struct{ mygo, event, hidden bool }{
		{false, false, false}, {true, false, true},
		{false, true, true}, {true, true, true},
	} {
		if got := shouldStartHiddenAtLogin(tc.mygo, tc.event); got != tc.hidden {
			t.Errorf("MyGo=%t event=%t: hidden=%t, want %t", tc.mygo, tc.event, got, tc.hidden)
		}
	}
}

func TestIsLoginLaunchPropDescriptor(t *testing.T) {
	for _, tc := range []struct {
		kind, enum, code uint32
		want             bool
	}{
		{enumeratedDescriptor, launchedAsLoginItem, 0, true},
		{typeDescriptor, 0, launchedAsLoginItem, true},
		{keywordDescriptor, launchedAsLoginItem, 0, true},
		{keywordDescriptor, 0, launchedAsLoginItem, true},
		{enumeratedDescriptor, 0, launchedAsLoginItem, true},
		{typeDescriptor, launchedAsLoginItem, 0, true},
		{enumeratedDescriptor, 0x74657374, 0x74657374, false},
		{0, launchedAsLoginItem, launchedAsLoginItem, false},
	} {
		if got := isLoginLaunchPropDescriptor(tc.kind, tc.enum, tc.code); got != tc.want {
			t.Errorf("descriptor %#x, enum %#x, type %#x: got %t, want %t", tc.kind, tc.enum, tc.code, got, tc.want)
		}
	}
}

func TestQuitCoordinatorDeduplicatesConcurrentQuitDuringShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	quitCh := make(chan struct{}, 2)
	var shutdownCalls atomic.Int32

	coord := newQuitCoordinator(
		func() bool { return false },
		func(context.Context) error {
			if shutdownCalls.Add(1) == 1 {
				close(started)
			}
			<-release
			return nil
		},
		func() { quitCh <- struct{}{} },
		time.Second,
		nil,
	)

	var wg sync.WaitGroup
	var preventedCount atomic.Int32
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			coord.HandleBeforeQuit(func() { preventedCount.Add(1) })
		}()
	}

	<-started
	coord.RequestQuit(true)
	coord.HandleBeforeQuit(func() { preventedCount.Add(1) })
	wg.Wait()

	if shutdownCalls.Load() != 1 {
		t.Fatalf("expected 1 concurrent shutdown call, got %d", shutdownCalls.Load())
	}
	if preventedCount.Load() != 4 {
		t.Fatalf("expected all 4 HandleBeforeQuit calls during shutdown to prevent quit, got %d", preventedCount.Load())
	}

	close(release)
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for requestQuit after releasing shutdown")
	}
	if shutdownCalls.Load() != 1 {
		t.Fatalf("expected 1 total shutdown call, got %d", shutdownCalls.Load())
	}
	coord.HandleBeforeQuit(func() { t.Fatal("quit was blocked after shutdown completed") })
}

func TestQuitCoordinatorStillQuitsWhenShutdownErrors(t *testing.T) {
	quitCh := make(chan struct{}, 1)
	var logged string
	var logMu sync.Mutex

	coord := newQuitCoordinator(
		func() bool { return false },
		func(context.Context) error {
			return errors.New("mock stop error")
		},
		func() { quitCh <- struct{}{} },
		time.Second,
		func(format string, args ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			logged = format
		},
	)

	prevented := false
	coord.HandleBeforeQuit(func() { prevented = true })
	if !prevented {
		t.Fatal("expected HandleBeforeQuit to prevent while waiting for shutdown")
	}
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected requestQuit even when shutdown returns an error")
	}
	logMu.Lock()
	gotLog := logged
	logMu.Unlock()
	if gotLog == "" {
		t.Fatal("expected shutdown error to be logged")
	}
	if !coord.IsQuitting() {
		t.Fatal("expected IsQuitting() to be true even after shutdown error")
	}
}

func TestQuitCoordinatorDefaultTimeoutAligned(t *testing.T) {
	quitCh := make(chan struct{}, 1)
	deadlineCh := make(chan time.Duration, 1)

	coord := newQuitCoordinator(
		func() bool { return false },
		func(ctx context.Context) error {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("expected shutdown ctx to carry a deadline")
				return nil
			}
			deadlineCh <- time.Until(dl)
			return nil
		},
		func() { quitCh <- struct{}{} },
		0,
		nil,
	)

	coord.RequestQuit(true)
	select {
	case rem := <-deadlineCh:
		if rem < defaultShutdownTimeout-2*time.Second || rem > defaultShutdownTimeout+time.Second {
			t.Fatalf("unexpected default shutdown deadline: got %v, want ~%v", rem, defaultShutdownTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shutdown ctx")
	}
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for requestQuit")
	}
}

func TestQuitCoordinatorRefusesQuitAndRetriesOnShutdownError(t *testing.T) {
	failure := errors.New("owner busy")
	failedCh := make(chan error, 1)
	quitCh := make(chan struct{}, 1)
	var attempts atomic.Int32
	coord := newQuitCoordinator(nil, func(context.Context) error {
		if attempts.Add(1) == 1 {
			return failure
		}
		return nil
	}, func() { quitCh <- struct{}{} }, time.Second, nil)
	coord.SetRefuseQuitOnShutdownError(true)
	coord.SetOnShutdownError(func(err error) { failedCh <- err })
	if coord.ShutdownFailed() || coord.LastShutdownError() != nil {
		t.Fatal("new coordinator has shutdown failure state")
	}
	coord.RequestQuit(true)
	select {
	case err := <-failedCh:
		if !errors.Is(err, failure) {
			t.Fatalf("reported error = %v", err)
		}
	case <-quitCh:
		t.Fatal("quit after shutdown failed")
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown error callback did not run")
	}
	if !coord.ShutdownFailed() || !errors.Is(coord.LastShutdownError(), failure) || coord.IsQuitting() {
		t.Fatalf("shutdown state after failure: %v, %v, %v", coord.ShutdownFailed(), coord.LastShutdownError(), coord.IsQuitting())
	}
	coord.RequestQuit(true)
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not request quit")
	}
	if attempts.Load() != 2 || coord.ShutdownFailed() || coord.LastShutdownError() != nil || !coord.IsQuitting() {
		t.Fatalf("shutdown state after retry: %d, %v, %v, %v", attempts.Load(), coord.ShutdownFailed(), coord.LastShutdownError(), coord.IsQuitting())
	}
}

func TestDevSyncHooksPreservesEachHostBinary(t *testing.T) {
	home, storeRoot := t.TempDir(), t.TempDir()
	require(t, os.Chmod(storeRoot, 0o700))
	t.Setenv("HOME", home)
	for _, name := range []string{"CODEX_HOME", "TRAE_HOME", "TRAECLI_HOME"} {
		t.Setenv(name, "")
	}
	cache := filepath.Join(storeRoot, "cache")
	require(t, os.Mkdir(cache, 0o700))
	legacy := filepath.Join(cache, "hook-binary.path")
	const legacyBinary = "/opt/legacy-memlane"
	require(t, os.WriteFile(legacy, []byte(legacyBinary+"\n"), 0o600))
	cfg := filepath.Join(t.TempDir(), "runtime.json")
	raw, err := json.Marshal(map[string]string{"store_root": storeRoot, "gateway_url": "http://127.0.0.1:18777"})
	require(t, err)
	require(t, os.WriteFile(cfg, raw, 0o600))
	require(t, os.Mkdir(filepath.Join(storeRoot, "agent-keys"), 0o700))
	codexProfile, traeProfile := filepath.Join(home, ".codex"), filepath.Join(home, ".trae")
	for kind, profile := range map[string]string{"codex": codexProfile, "traex": traeProfile} {
		require(t, os.Mkdir(profile, 0o700))
		sum := sha256.Sum256([]byte(profile))
		key := filepath.Join(storeRoot, "agent-keys", kind+"-"+hex.EncodeToString(sum[:12])+".token")
		require(t, os.WriteFile(key, []byte("secret\n"), 0o600))
	}
	binDir := t.TempDir()
	binA, binB, nextA := filepath.Join(binDir, "cognee-codex-bin"), filepath.Join(binDir, "trae-bin"), filepath.Join(binDir, "next-codex-bin")
	for _, bin := range []string{binA, binB, nextA} {
		require(t, os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	}
	syncHost := func(host, bin string) {
		t.Helper()
		code, out, notes := invoke(t, "", "dev", "sync-hooks", "--config", cfg, "--host", host, "--binary", bin, "--apply", "--json")
		if code != 0 {
			t.Fatalf("sync %s: exit=%d stdout=%s stderr=%s", host, code, out, notes)
		}
	}
	syncHost("codex", binA)
	syncHost("trae-cli", binB)
	checkMappings := func(wantA string) {
		t.Helper()
		got, err := os.ReadFile(legacy)
		require(t, err)
		if string(got) != legacyBinary+"\n" {
			t.Errorf("legacy fallback file changed to %q", got)
		}
		if got := hooks.ReadSyncedHookBinary(storeRoot, "codex", codexProfile); got != wantA {
			t.Errorf("codex synced binary = %q, want %q", got, wantA)
		}
		if got := hooks.ReadSyncedHookBinary(storeRoot, "trae-cli", traeProfile); got != binB {
			t.Errorf("TRAE CLI synced binary = %q, want %q", got, binB)
		}
		if got := hooks.ReadSyncedHookBinary(storeRoot, "codex", filepath.Join(home, "another-profile")); got != legacyBinary {
			t.Errorf("absent profile legacy fallback = %q, want %q", got, legacyBinary)
		}
	}
	checkMappings(binA)
	syncHost("codex", nextA)
	checkMappings(nextA)
	hooksJSON, err := os.ReadFile(filepath.Join(codexProfile, "hooks.json"))
	require(t, err)
	if strings.Contains(string(hooksJSON), binA) || !strings.Contains(string(hooksJSON), nextA) {
		t.Fatalf("old binary survived re-sync: %s", hooksJSON)
	}
}

func TestSyncHooksPreservesManualProfileAndRejectsExternalKey(t *testing.T) {
	root := t.TempDir()
	home, store := filepath.Join(root, "home"), filepath.Join(root, "store")
	defaultProfile, manualProfile := filepath.Join(home, ".codex"), filepath.Join(home, "custom")
	state := filepath.Join(root, "state")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", defaultProfile)
	t.Setenv("MEMLANE_STATE_DIR", state)
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	require(t, os.MkdirAll(defaultProfile, 0o700))
	require(t, os.MkdirAll(manualProfile, 0o700))
	sum := sha256.Sum256([]byte(defaultProfile))
	defaultKey := createCmdTestKey(t, store, "codex-"+hex.EncodeToString(sum[:12])+".token", "default")
	manualKey := createCmdTestKey(t, store, "manual.token", "manual")
	outsideKey := createCmdTestKey(t, filepath.Join(root, "other-store"), "outside.token", "outside")
	binary := filepath.Join(root, "memlane")
	require(t, os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	bindingPath := filepath.Join(state, "hook-binding.json")
	const gateway = "http://127.0.0.1:18777"
	_, err := hooks.UpsertHookBinding(bindingPath, store, gateway, hooks.HookBindingUpdate{
		Host: hooks.HostCodex, ProfileDir: manualProfile, KeyFile: manualKey, AgentID: "manual",
	})
	require(t, err)
	cfgPath := filepath.Join(root, "runtime.json")
	writeConfig := func(key string) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"store_root": store, "gateway_url": gateway, "agent_key_files": map[string]string{"codex": key},
		})
		require(t, err)
		require(t, os.WriteFile(cfgPath, raw, 0o600))
	}
	writeConfig(defaultKey)
	code, out, notes := invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--binary", binary, "--apply")
	if code != 0 {
		t.Fatalf("sync failed: exit=%d out=%q stderr=%q", code, out, notes)
	}
	_, entry, found, err := hooks.ReadHookBinding(bindingPath, hooks.HostCodex, manualProfile)
	require(t, err)
	if !found || entry.AgentID != "manual" {
		t.Fatalf("manual profile disappeared after full sync: %+v", entry)
	}

	require(t, os.Remove(defaultKey))
	writeConfig(outsideKey)
	hostPath := filepath.Join(defaultProfile, "hooks.json")
	before, err := os.ReadFile(hostPath)
	require(t, err)
	bindingBefore, err := os.ReadFile(bindingPath)
	require(t, err)
	nextBinary := filepath.Join(root, "memlane-next")
	require(t, os.WriteFile(nextBinary, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	code, out, notes = invoke(t, "", "dev", "sync-hooks", "--config", cfgPath, "--binary", nextBinary, "--apply")
	if code == 0 || !strings.Contains(notes, "escapes") {
		t.Fatalf("sync accepted out-of-store key: exit=%d out=%q stderr=%q", code, out, notes)
	}
	after, err := os.ReadFile(hostPath)
	require(t, err)
	bindingAfter, err := os.ReadFile(bindingPath)
	require(t, err)
	if string(before) != string(after) || string(bindingBefore) != string(bindingAfter) {
		t.Fatal("rejected sync modified host config or binding")
	}
}

func TestDevSyncHooksWithoutTargetsLeavesSkillUninstalled(t *testing.T) {
	home, store := t.TempDir(), t.TempDir()
	require(t, os.Chmod(store, 0o700))
	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", filepath.Join(home, "memlane-state"))
	cfg := filepath.Join(home, "runtime.json")
	raw, err := json.Marshal(map[string]string{"store_root": store, "gateway_url": "http://127.0.0.1:18790"})
	require(t, err)
	require(t, os.WriteFile(cfg, raw, 0o600))
	code, out, notes := invoke(t, "", "dev", "sync-hooks", "--config", cfg, "--apply", "--json")
	if code != 0 {
		t.Fatalf("sync without targets = %d: %s", code, notes)
	}
	var response struct {
		HostFilesChanged int               `json:"host_files_changed"`
		BindingUpdated   bool              `json:"binding_updated"`
		Hosts            []json.RawMessage `json:"hosts"`
	}
	require(t, json.Unmarshal([]byte(out), &response))
	if response.HostFilesChanged != 0 || response.BindingUpdated || len(response.Hosts) != 0 {
		t.Fatalf("sync without targets changed state: %s", out)
	}
	skill, err := hooks.MemlaneRecallSkillPath(home)
	require(t, err)
	if _, err := os.Stat(skill); !os.IsNotExist(err) {
		t.Fatalf("sync without targets installed Skill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "memlane-state")); !os.IsNotExist(err) {
		t.Fatalf("sync without targets created runtime state: %v", err)
	}
}
