package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway"
)

func TestDiscoveredWorkspaceOneClickAddFlow(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	const (
		mgmtToken  = "discovered-workspace-ui-management-token"
		agentToken = "discovered-workspace-ui-agent-token-1234"
	)

	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { _ = store.Close() })

	check(store.UpsertAgent(ctx, domain.Agent{
		ID: "e2e-codex-agent", Kind: "codex", Name: "E2E Codex Agent",
	}))

	// Create a new unregistered git repository and a subdirectory inside it.
	base, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	newRepo := filepath.Join(base, "my-new-service")
	subDir := filepath.Join(newRepo, "internal", "api")
	check(os.MkdirAll(filepath.Join(newRepo, ".git"), 0o755))
	check(os.MkdirAll(subDir, 0o755))

	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          rawAgentParityEngine{},
		ManagementToken: mgmtToken,
		AgentTokens:     map[string]string{"e2e-codex-agent": agentToken},
	})
	check(err)

	// 1. Agent starts a chat in the unregistered repo subdirectory -> hook /recall returns 403 and records repo root.
	recallPayload, _ := json.Marshal(map[string]any{
		"workspace": subDir, "session_id": "sess-new-1", "query": "hello", "channel": "automatic",
	})
	req := httptest.NewRequest(http.MethodPost, "/recall", bytes.NewReader(recallPayload))
	req.Header.Set("Authorization", "Bearer "+agentToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unregistered /recall status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	// 2. Wire desktop App against the real gateway server.
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	check(os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	httpClient := &http.Client{Transport: queueTestTransport(srv.Handler().ServeHTTP)}
	cfg := Config{
		ProjectControl: &ProjectControlConfig{
			URL:                 "http://127.0.0.1:61256",
			ManagementTokenFile: tokenFile,
		},
	}
	a := New(cfg, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	// 3. Open「新建项目」dialog -> automatically loads discovered workspace with Codex brand info.
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })

	if len(a.projectCreate.Workspaces) != 1 || a.projectCreate.Workspaces[0].Path != filepath.Clean(newRepo) {
		t.Fatalf("expected 1 discovered workspace %q, got %+v", newRepo, a.projectCreate.Workspaces)
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("近期对话发现的项目") || !tt.HasText("my-new-service") || !tt.HasText("加入项目") {
		t.Fatalf("discovered workspace section missing in dialog: %v", tt.Texts())
	}
	foundCodexSummary := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "Codex 对话发现") && strings.Contains(txt, "my-new-service") {
			foundCodexSummary = true
			break
		}
	}
	if !foundCodexSummary {
		t.Fatalf("expected Codex discovery summary text, got %v", tt.Texts())
	}
	if tt.HasText("没有发现尚未关联的项目") {
		t.Fatalf("must not show empty suggestion message when discovered workspaces exist: %v", tt.Texts())
	}

	// 4. Click「加入项目」-> creates project, closes dialog, adds project to Config, and clears pending workspace.
	clickProjectUI(t, tt, "一键加入项目：my-new-service")
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })

	if len(a.Config.Projects) != 1 || a.Config.Projects[0].Name != "my-new-service" {
		t.Fatalf("project not created/applied: %+v", a.Config.Projects)
	}

	// 5. Reopen「新建项目」-> discovered workspace is now linked and no longer listed.
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	if len(a.projectCreate.Workspaces) != 0 {
		t.Fatalf("linked workspace still listed on reopen: %+v", a.projectCreate.Workspaces)
	}
	tt.Frame()
	if !tt.HasText("没有发现尚未关联的项目") {
		t.Fatalf("expected empty suggestion notice after linking, got %v", tt.Texts())
	}
}

func TestProjectCreateSuggestionRaceAndErrorSurfacing(t *testing.T) {
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(tokenDir, "management.token")
	if err := os.WriteFile(tokenFile, []byte("project-create-race-management-token-123"), 0o600); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(tokenDir, "demo-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	releaseSuggestions := make(chan struct{})
	var failDiscovered atomic.Bool
	httpClient := &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/linkable-datasets":
			if !failDiscovered.Load() {
				<-releaseSuggestions
			}
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/discovered-workspaces":
			if failDiscovered.Load() {
				http.Error(w, `{"code":"internal_error","message":"db unavailable"}`, http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(AccessProject{ID: "p-new", Name: "demo-proj", Dataset: "ds-new", Aliases: []string{projDir}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p-new", Name: "demo-proj", Dataset: "ds-new", Aliases: []string{projDir}}},
			})
		default:
			http.NotFound(w, r)
		}
	})}

	a := New(Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:61257", ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	// 1. Open dialog (suggestions in flight), immediately submit creation AND attempt loadProjectSuggestions while Saving.
	a.openProjectCreation("")
	if !a.projectCreate.Loading {
		t.Fatal("expected suggestions to be loading")
	}
	a.projectCreate.Name = "demo-proj"
	a.projectCreate.Folder = projDir
	a.submitProjectCreation()
	// Calling loadProjectSuggestions while Saving must be ignored and MUST NOT cancel submission or deadlock Busy.
	a.loadProjectSuggestions()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })
	if a.access.Busy || a.projectCreate.Loading {
		t.Fatalf("stuck state after create while loading suggestions: busy=%v loading=%v", a.access.Busy, a.projectCreate.Loading)
	}
	close(releaseSuggestions)

	// 2. Reopen when /v1/linkable-datasets succeeds empty but /v1/discovered-workspaces returns 500: error must surface.
	failDiscovered.Store(true)
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	if a.projectCreate.SuggestionError == "" {
		t.Fatal("expected SuggestionError when discovered-workspaces returns 500")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText(a.projectCreate.SuggestionError) || !tt.HasText("重新读取") {
		t.Fatalf("expected error + retry button in dialog, got %v", tt.Texts())
	}
	if tt.HasText("没有发现尚未关联的项目") {
		t.Fatalf("must not display false empty message when discovered-workspaces failed: %v", tt.Texts())
	}
}
