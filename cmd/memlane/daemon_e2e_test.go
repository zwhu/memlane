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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestLiveGoNativeGatewayE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, err)
	base := "http://" + listener.Addr().String()
	require(t, listener.Close())
	storage := filepath.Join(t.TempDir(), "store")
	require(t, os.Mkdir(storage, 0o700))
	workspace := t.TempDir()
	const management = "management-token-for-loopback-e2e"
	const agentKey = "private-agent-token-for-loopback-e2e"
	agentFile := filepath.Join(storage, "agent.key")
	managementFile := filepath.Join(storage, "management.key")
	require(t, os.WriteFile(agentFile, []byte(agentKey+"\n"), 0o600))
	require(t, os.WriteFile(managementFile, []byte(management+"\n"), 0o600))
	daemonCtx, stop := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() {
		finished <- serveDaemon(daemonCtx, runtimeConfig{
			Engine: "native", Path: filepath.Join(storage, "runtime.json"),
			ExplicitStore: storage, ExplicitGateway: base, ManagementTokenFile: managementFile,
		}, io.Discard)
	}()
	stopped := false
	defer func() {
		stop()
		if stopped {
			return
		}
		select {
		case err := <-finished:
			require(t, err)
		case <-time.After(10 * time.Second):
			t.Error("daemon did not shut down")
		}
	}()
	for {
		req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/health", nil)
		require(t, err)
		req.Header.Set("Authorization", "Bearer "+management)
		if res, err := client.Do(req); err == nil {
			var health map[string]any
			err := json.NewDecoder(res.Body).Decode(&health)
			require(t, res.Body.Close())
			if err == nil && res.StatusCode == 200 && health["status"] == "ready" {
				assertNativeSetupHealth(t, health)
				break
			}
		}
		select {
		case err := <-finished:
			stopped = true
			t.Fatalf("daemon stopped during startup: %v", err)
		case <-ctx.Done():
			t.Fatal("daemon did not begin serving")
		case <-time.After(25 * time.Millisecond):
		}
	}
	db, err := domain.OpenStore(filepath.Join(storage, "memlane.sqlite3"))
	require(t, err)
	defer func() { require(t, db.Close()) }()
	manage := func(method, path string, body any, status int) map[string]any {
		return liveRequest(t, ctx, client, base, method, path, "Authorization", "Bearer "+management, body, status)
	}
	agent := func(path string, body any, status int) map[string]any {
		return liveRequest(t, ctx, client, base, "POST", path, "X-Api-Key", agentKey, body, status)
	}
	monitor := manage("GET", "/api/runtime/monitor", nil, 200)
	if status := asObject(t, monitor["engine"]); status["engine"] != "native" || status["ok"] != true {
		t.Fatalf("native engine health = %v", status)
	}
	project := manage("POST", "/api/projects", map[string]any{
		"id": "project", "name": "Native project", "aliases": []string{workspace},
	}, 201)
	dataset, ok := project["dataset_id"].(string)
	if !ok || dataset == "" {
		t.Fatal(project)
	}
	manage("POST", "/api/agents", map[string]any{"id": "agent", "kind": "codex", "name": "Test Codex", "key_file": agentFile}, 201)
	qa := map[string]any{"project_id": "project", "kind": "capture_qa", "mode": "manual", "session_id": "session",
		"message_id": "qa", "content": map[string]string{"question": "Where is the needle?", "answer": "SQLite stores the index."}}
	manage("PUT", "/api/projects/project/acl/agent", map[string]any{"access": "read"}, 200)
	agent("/ingest", qa, 403)
	manage("PUT", "/api/projects/project/acl/agent", map[string]any{"access": "maintain", "capture": true}, 200)

	receipt := agent("/ingest", qa, 202)
	id, ok := receipt["inbox_id"].(string)
	if !ok || id == "" {
		t.Fatal(receipt)
	}
	for {
		item, err := db.GetInboxItem(ctx, id)
		require(t, err)
		if item.Status == "succeeded" {
			if item.DatasetID != dataset {
				t.Fatalf("ingest reached dataset %q, want %q", item.DatasetID, dataset)
			}
			break
		}
		if item.Status == "failed" {
			t.Fatalf("ingest failed: %s", item.LastError)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("ingest did not complete: %+v", item)
		case <-time.After(25 * time.Millisecond):
		}
	}
	// Document extraction waits for a verified generation profile in setup mode.
	document := agent("/ingest", map[string]any{
		"project_id": "project", "kind": "document", "mode": "manual", "message_id": "doc",
		"content": "Native document about needle indexing",
	}, 202)
	docID, ok := document["inbox_id"].(string)
	if !ok || docID == "" {
		t.Fatal(document)
	}
	item, err := db.GetInboxItem(ctx, docID)
	require(t, err)
	if item.Status != "pending" || item.DatasetID != dataset || item.Kind != "document" {
		t.Fatalf("document was not queued for native processing: %+v", item)
	}
	search := manage("GET", "/api/search?q=needle&filter=all&project_id=project", nil, 200)
	if items, ok := search["items"].([]any); !ok || len(items) == 0 {
		t.Fatalf("native search did not find ingested content: %v", search)
	}
}

func TestUnifiedStartupReadsSharedStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	defer func() { require(t, db.Close()) }()
	const dataset = "11111111-1111-4111-8111-111111111111"
	require(t, db.UpsertProject(ctx, domain.Project{ID: "project", Name: "Project", DatasetID: dataset}))
	const management = "shared-store-startup-test-management-token"
	stack, err := MountGatewayStack(StackConfig{Native: &native.Config{StorePath: dir}, Config: gateway.Config{Store: db, ManagementToken: management, AgentTokens: map[string]string{"agent": "test-agent-secret"}}})
	require(t, err)
	defer func() { require(t, stack.Engine.Close()) }()
	defer func() { require(t, stack.Profiles.Close(ctx)) }()
	defer func() { require(t, stack.Gateway.Shutdown(ctx)) }()

	// A managed dataset can be registered before native ingestion provisions it.
	require(t, stack.Gateway.ApplyActiveGeneration(ctx))
	adapter := stack.Engine
	scope := engine.Scope{DatasetID: dataset}
	_, err = adapter.Ingest(ctx, engine.IngestRequest{
		Scope: scope, Kind: engine.IngestKindDocument, Content: "Imported knowledge",
		SourceMeta: engine.SourceMeta{ContextDate: "2025-01-01", ExternalMetadata: map[string]any{
			"lesson_type": "state", "state_key": "initial", "first_source_date": "2025-01-01",
		}},
	})
	require(t, err)
	require(t, db.ConnectAgent(ctx, domain.Agent{ID: "agent", Kind: "codex", Name: "Test Agent"}))
	require(t, db.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "project", AgentID: "agent", Access: new(domain.AccessMaintain)}))
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/ingest", strings.NewReader(`{"project_id":"project","session_id":"imported-session","mode":"manual","kind":"capture_qa","content":{"question":"What is imported?","answer":"A session."}}`))
	request.Header.Set("Authorization", "Bearer test-agent-secret")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	stack.Gateway.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("capture=%d %s", response.Code, response.Body)
	}
	worked, err := stack.Gateway.Inbox().ProcessOnce(ctx)
	require(t, err)
	if !worked {
		t.Fatal("queued capture was not processed")
	}

	docs, err := db.ListCatalogDocs(ctx, dataset, "knowledge", 10)
	require(t, err)
	sessions, err := db.ListCatalogSessions(ctx, dataset, 10)
	require(t, err)
	if len(docs) != 1 || len(sessions) != 1 || sessions[0].SessionID != "imported-session" {
		t.Fatalf("shared store has %d knowledge documents and %d sessions", len(docs), len(sessions))
	}
	if _, err := os.Stat(filepath.Join(dir, "memory.sqlite3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy database exists or could not be checked: %v", err)
	}
	require(t, db.UpsertProject(ctx, domain.Project{ID: "profiles", Name: "Profiles", DatasetID: uuid.NewString(), DatasetName: "ml-user-profiles"}))
	get := func(path string, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+management)
		response := httptest.NewRecorder()
		stack.Gateway.Handler().ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body)
		}
		require(t, json.Unmarshal(response.Body.Bytes(), out))
	}
	var profile struct {
		Protected bool `json:"protected"`
	}
	get("/api/projects/profiles", &profile)
	if !profile.Protected {
		t.Fatal("project directory did not mark profiles as protected")
	}
	var overview struct {
		FirstUseDays int `json:"first_use_days"`
		Projects     []struct {
			ID        string `json:"project_id"`
			Protected bool   `json:"protected"`
		}
		RecentItems []struct{ Title string } `json:"recent_items"`
	}
	get("/api/overview/bootstrap?days=10", &overview)
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	want := int(today.Sub(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))/(24*time.Hour)) + 1
	if overview.FirstUseDays != want || len(overview.Projects) != 2 ||
		overview.Projects[0].ID != "profiles" || !overview.Projects[0].Protected ||
		len(overview.RecentItems) != 1 || overview.RecentItems[0].Title != "Imported knowledge" {
		t.Fatalf("overview = %+v, want %d days and a readable title", overview, want)
	}
}

func liveRequest(t *testing.T, ctx context.Context, client *http.Client, base, method, path, header, token string, body any, status int) map[string]any {
	t.Helper()
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require(t, err)
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, payload)
	require(t, err)
	req.Header.Set(header, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require(t, err)
	if resp.StatusCode != status {
		t.Fatalf("%s %s: HTTP %d, want %d: %s", method, path, resp.StatusCode, status, strings.TrimSpace(string(raw)))
	}
	var out map[string]any
	require(t, json.Unmarshal(raw, &out))
	return out
}

func testGatewayRequest(t *testing.T, handler http.Handler, method, path, token, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
	}
	return rec
}

func asObject(t *testing.T, value any) map[string]any {
	t.Helper()
	v, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected object, got %v", value)
	}
	return v
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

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

	// Reserve a loopback port for serveDaemon and stop it after startup.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("sandbox denies loopback bind: %v", err)
	}
	require(t, err)
	gwAddr := ln.Addr().String()
	require(t, ln.Close())

	storeRoot := filepath.Join(root, "store")
	require(t, os.MkdirAll(storeRoot, 0o700))
	mgmtTokenFile := filepath.Join(root, "mgmt.token")
	require(t, os.WriteFile(mgmtTokenFile, []byte("daemon-shutdown-mgmt-token-0123456789"), 0o600))

	cfg := runtimeConfig{
		Path:                filepath.Join(root, "runtime.json"),
		Engine:              "native",
		ExplicitStore:       storeRoot,
		ExplicitGateway:     "http://" + gwAddr,
		ManagementTokenFile: mgmtTokenFile,
	}
	pr, pw := io.Pipe()
	daemonCtx, stopDaemon := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		done <- serveDaemon(daemonCtx, cfg, pw)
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

func TestUserProfileSaveAndDetectedDirectoryEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	home := t.TempDir()
	appsDir := t.TempDir()
	binDir := t.TempDir()
	codexBin := filepath.Join(binDir, "codex")
	require(t, os.WriteFile(codexBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	db, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	defer db.Close()

	const management = "management-token-profile-e2e"
	stack, err := MountGatewayStack(StackConfig{
		Native: &native.Config{StorePath: dir},
		Config: gateway.Config{
			Store:           db,
			ManagementToken: management,
			GatewayURL:      "http://127.0.0.1:0",
			DiscoveryOptions: agents.DiscoveryOptions{
				Home:    home,
				AppDirs: []string{appsDir},
				Environ: func(string) string { return "" },
				LookPath: func(name string) (string, error) {
					if name == "codex" {
						return codexBin, nil
					}
					return "", errors.New("not found")
				},
			},
		},
	})
	require(t, err)
	defer func() {
		_ = stack.Gateway.Shutdown(ctx)
		_ = stack.Profiles.Close(ctx)
		_ = stack.Engine.Close()
	}()

	call := func(method, path, body string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+management)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		stack.Gateway.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d (want %d): %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// 1. Directory aligns strictly with detected local agents (only codex here).
	var dirResp struct {
		Profiles []struct {
			InstanceID  string `json:"instance_id"`
			CanGenerate bool   `json:"can_generate"`
		} `json:"profiles"`
	}
	require(t, json.Unmarshal(call(http.MethodGet, "/api/profiles", "", http.StatusOK), &dirResp))
	if len(dirResp.Profiles) != 1 || dirResp.Profiles[0].InstanceID != "codex" || !dirResp.Profiles[0].CanGenerate {
		t.Fatalf("unexpected detected profiles directory: %+v", dirResp.Profiles)
	}

	// 2. Saving a profile on a fresh native store must auto-provision ml-user-profiles
	// and succeed (no profile_save_unconfirmed).
	const profileBody = "# Codex 对我的了解\n\n- 偏好先给结论再给依据。\n"
	savePayload, err := json.Marshal(map[string]string{"body": profileBody, "operation_id": "op-save-1"})
	require(t, err)
	var saved struct {
		Status   string `json:"status"`
		Body     string `json:"body"`
		Document *struct {
			DatasetID string `json:"dataset_id"`
			DataID    string `json:"data_id"`
		} `json:"document"`
	}
	require(t, json.Unmarshal(call(http.MethodPost, "/api/profiles/codex/manual", string(savePayload), http.StatusOK), &saved))
	if saved.Status != "saved" || saved.Body != profileBody || saved.Document == nil || saved.Document.DatasetID != domain.DefaultProfileDatasetID || saved.Document.DataID == "" {
		t.Fatalf("unexpected saved profile response: %+v", saved)
	}

	// 3. Reading it back returns exact body; /api/projects never exposes ml-user-profiles.
	var readBack struct {
		Body string `json:"body"`
	}
	require(t, json.Unmarshal(call(http.MethodGet, "/api/profiles/codex", "", http.StatusOK), &readBack))
	if readBack.Body != profileBody {
		t.Fatalf("readBack body = %q, want %q", readBack.Body, profileBody)
	}
	var projResp struct {
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	require(t, json.Unmarshal(call(http.MethodGet, "/api/projects", "", http.StatusOK), &projResp))
	if len(projResp.Projects) != 0 {
		t.Fatalf("protected profile dataset leaked into /api/projects: %+v", projResp.Projects)
	}

	// 4. Delete works cleanly against native engine.
	call(http.MethodDelete, "/api/profiles/codex", "", http.StatusOK)
	call(http.MethodGet, "/api/profiles/codex", "", http.StatusNotFound)
}
