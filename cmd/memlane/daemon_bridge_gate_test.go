package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestActiveProfileGateResolvesBridgeExecutableAndAuthHome(t *testing.T) {
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	require(t, err)

	store, err := domain.OpenStore(filepath.Join(resolvedRoot, "memlane.sqlite3"))
	require(t, err)
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	}()

	homeDir := filepath.Join(resolvedRoot, "home")
	traeDir := filepath.Join(homeDir, ".trae")
	require(t, os.MkdirAll(filepath.Join(traeDir, "cli"), 0o700))
	require(t, os.WriteFile(filepath.Join(traeDir, "cli", "auth.json"), []byte(`{"token":"fake"}`), 0o600))
	require(t, os.WriteFile(filepath.Join(traeDir, "traecli.toml"), []byte("model = \"GPT-6.1-Sol\"\nmodel_provider = \"trae\"\n"), 0o600))

	exePath := filepath.Join(resolvedRoot, "bin", "traecli")
	require(t, os.MkdirAll(filepath.Dir(exePath), 0o700))
	require(t, os.WriteFile(exePath, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	ctx := context.Background()
	saved, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID:  "agent-traex",
		Revision:   1,
		Mode:       "agent_bridge",
		BridgeKind: agents.HostTraeX,
		Model:      "GPT-6.1-Sol",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, saved.ProfileID, saved.Revision))

	gate := activeProfileGate{
		store: store,
		discovery: agents.DiscoveryOptions{
			Home:    homeDir,
			AppDirs: []string{},
			Environ: func(string) string { return "" },
			LookPath: func(name string) (string, error) {
				if name == "traecli" {
					return exePath, nil
				}
				return "", os.ErrNotExist
			},
		},
	}

	active, err := gate.ResolveActive(ctx)
	require(t, err)
	if active == nil {
		t.Fatal("expected active bridge profile")
	}
	if active.Executable != exePath {
		t.Fatalf("expected Executable=%q, got %q", exePath, active.Executable)
	}
	if active.AuthHome != traeDir {
		t.Fatalf("expected AuthHome=%q, got %q", traeDir, active.AuthHome)
	}

	rt, err := agents.CheckBridgeRuntime(active.BridgeKind, active.Executable, active.AuthHome, agents.ModelDefaultsOptions{})
	require(t, err)
	if rt.Executable != exePath || rt.Home != traeDir {
		t.Fatalf("unexpected verified runtime: %+v", rt)
	}
	if !active.FollowAgentDefaults || active.RouteModel != "GPT-6.1-Sol" {
		t.Fatalf("expected FollowAgentDefaults=true and RouteModel=GPT-6.1-Sol, got %+v", active)
	}

	// Updating the host CLI default model on disk must be followed live by the
	// completion server without failing with 409 bridge_profile_mismatch, while
	// still accepting requests routed with the saved RouteModel placeholder.
	require(t, os.WriteFile(filepath.Join(traeDir, "traecli.toml"), []byte("model = \"GPT-6.2-Astra\"\nmodel_provider = \"trae\"\n"), 0o600))
	var executedModel string
	srv, err := completion.NewServer(completion.Config{
		Token: "test-completion-token-0123456789abcdef",
		Gate:  gate,
		Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			executedModel = opts.Model
			return "ok", nil
		},
	})
	require(t, err)

	hw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hw, httptest.NewRequest(http.MethodGet, "/health", nil))
	if hw.Code != http.StatusOK {
		t.Fatalf("GET /health after host model switch = %d %s, want 200", hw.Code, hw.Body.String())
	}
	var healthBody map[string]any
	require(t, json.Unmarshal(hw.Body.Bytes(), &healthBody))
	if healthBody["model"] != "GPT-6.2-Astra" {
		t.Fatalf("health model = %v, want GPT-6.2-Astra", healthBody["model"])
	}

	// Request carrying Cognee's saved routing model name succeeds and executes with live model.
	cw := httptest.NewRecorder()
	creq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"GPT-6.1-Sol","messages":[{"role":"user","content":"hi"}]}`))
	creq.Header.Set("Authorization", "Bearer test-completion-token-0123456789abcdef")
	srv.Handler().ServeHTTP(cw, creq)
	if cw.Code != http.StatusOK || executedModel != "GPT-6.2-Astra" {
		t.Fatalf("routed completion = %d %s (executedModel=%q), want 200 / GPT-6.2-Astra", cw.Code, cw.Body.String(), executedModel)
	}

	// Request carrying an unrelated model name is still rejected.
	bw := httptest.NewRecorder()
	breq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"unrelated-model","messages":[{"role":"user","content":"hi"}]}`))
	breq.Header.Set("Authorization", "Bearer test-completion-token-0123456789abcdef")
	srv.Handler().ServeHTTP(bw, breq)
	if bw.Code != http.StatusBadRequest {
		t.Fatalf("unrelated model completion = %d %s, want 400", bw.Code, bw.Body.String())
	}
}

func TestServeDaemonShutdownClosesPooledBridgeWorkers(t *testing.T) {
	t.Cleanup(bridge.CloseAllPools)

	root, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	pidFile := filepath.Join(root, "worker.pid")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := `#!/bin/sh
if [ "$1" = features ]; then printf 'plugins stable false\n'; exit 0; fi
printf '%s' "$$" > ` + quote(pidFile) + `
IFS= read -r _ || exit 3
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r _ || exit 3
while IFS= read -r line; do
  case "$line" in
    *thread/start*)
      printf '%s\n' '{"id":2,"result":{"thread":{"id":"t1"},"model":"test","modelProvider":"openai","runtimeWorkspaceRoots":[],"activePermissionProfile":{"id":"memlane_completion"}}}'
      ;;
    *turn/start*)
      printf '%s\n' '{"id":3,"result":{"turn":{"id":"turn1"}}}'
      printf '%s\n' '{"method":"turn/started","params":{"threadId":"t1","turn":{"id":"turn1"}}}'
      printf '%s\n' '{"method":"item/completed","params":{"threadId":"t1","turnId":"turn1","item":{"type":"agentMessage","text":"{\"text\":\"ok\"}"}}}'
      printf '%s\n' '{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"turn1","status":"completed","error":null}}}'
      ;;
  esac
done
`
	authHome := filepath.Join(root, "codex-home")
	require(t, os.MkdirAll(authHome, 0o700))
	cliPath := filepath.Join(authHome, "codex")
	require(t, os.WriteFile(cliPath, []byte(script), 0o700))
	require(t, os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"token":"fake"}`), 0o600))
	require(t, os.WriteFile(filepath.Join(authHome, "config.toml"), []byte("model = \"test\"\n"), 0o600))

	req, err := bridge.ParseChatRequest([]byte(`{"model":"test","messages":[{"role":"user","content":"hi"}]}`), "test", bridge.MaxBodyBytes)
	require(t, err)
	opts := bridge.ExecOptions{
		BridgeKind:        "codex",
		Model:             "test",
		Executable:        cliPath,
		AuthHome:          authHome,
		Defaults:          &agents.ModelDefaults{Model: "test", Provider: "openai", Source: "agent_config"},
		IdleTimeout:       10 * time.Second,
		ClientName:        "memlane_completion",
		PermissionProfile: "memlane_completion",
		AgentName:         "memlane-processing",
		ProcessingEnvKey:  "MEMLANE_PROCESSING_SESSION",
		SchemaEventPrefix: "memlane_schema",
		SchemaName:        "memlane_organization",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := bridge.Execute(ctx, opts, req)
	require(t, err)
	if out != "ok" {
		t.Fatalf("bridge.Execute = %q, want ok", out)
	}
	rawPID, err := os.ReadFile(pidFile)
	require(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	require(t, err)
	if killErr := syscall.Kill(pid, 0); killErr != nil {
		t.Fatalf("expected pooled codex worker %d alive before daemon shutdown: %v", pid, killErr)
	}

	// Reserve a loopback port for serveDaemon and run it with attach=true, then stop it.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("sandbox denies loopback bind: %v", err)
	}
	require(t, err)
	gwAddr := ln.Addr().String()
	require(t, ln.Close())

	engSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"mode":"setup_ready"}`)
	}))
	defer engSrv.Close()

	storeRoot := filepath.Join(root, "store")
	require(t, os.MkdirAll(storeRoot, 0o700))
	mgmtTokenFile := filepath.Join(root, "mgmt.token")
	engTokenFile := filepath.Join(root, "eng.token")
	require(t, os.WriteFile(mgmtTokenFile, []byte("daemon-shutdown-mgmt-token-0123456789"), 0o600))
	require(t, os.WriteFile(engTokenFile, []byte("daemon-shutdown-eng-token-01234567890"), 0o600))

	cfg := runtimeConfig{
		Path:                filepath.Join(root, "runtime.json"),
		StoreRoot:           storeRoot,
		GatewayURL:          "http://" + gwAddr,
		EngineURL:           engSrv.URL,
		ManagementTokenFile: mgmtTokenFile,
		EngineTokenFile:     engTokenFile,
		raw:                 []byte(`{}`),
	}
	pr, pw := io.Pipe()
	daemonCtx, stopDaemon := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		done <- serveDaemon(daemonCtx, cfg, true, pw)
	}()

	ready := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		for {
			n, rerr := pr.Read(buf)
			if n > 0 && strings.Contains(string(buf[:n]), "Memlane gateway listening on") {
				close(ready)
				_, _ = io.Copy(io.Discard, pr)
				return
			}
			if rerr != nil {
				return
			}
		}
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serveDaemon exited early before ready: %v", err)
	case <-ctx.Done():
		stopDaemon()
		t.Fatal("timed out waiting for serveDaemon ready")
	}

	stopDaemon()
	select {
	case err := <-done:
		require(t, err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for serveDaemon shutdown")
	}
	_ = pr.Close()

	if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
		t.Fatalf("pooled codex worker %d survived serveDaemon shutdown: %v", pid, killErr)
	}
}
