package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/kit/agents"
)

func TestDiscoveredWorkspaceOneClickAddFlow(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		requireNoErr(t, err)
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
		Store:            store,
		Engine:           &zeroDirectStubEngine{},
		ManagementToken:  mgmtToken,
		AgentTokens:      map[string]string{"e2e-codex-agent": agentToken},
		DiscoveryOptions: agents.DiscoveryOptions{Home: base},
	})
	check(err)

	// 1. Agent starts a chat in the unregistered repo subdirectory -> hook /recall returns 403 and records repo root.
	recallPayload := map[string]any{
		"workspace": subDir, "session_id": "sess-new-1", "query": "hello", "channel": "automatic",
	}
	projectCreationHookRequest(t, srv.Handler(), agentToken, "/recall", recallPayload, http.StatusForbidden)

	// 2. Wire desktop App against the real gateway server.
	a, updates := newProjectCreationTestApp(t, mgmtToken, srv.Handler())

	// 3. Open「新建项目」dialog -> automatically loads discovered workspace with Codex brand info.
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })

	requiref(t, !(len(a.projectCreate.Workspaces) != 1 || a.projectCreate.Workspaces[0].Path != filepath.Clean(newRepo)), "expected 1 discovered workspace %q, got %+v", newRepo, a.projectCreate.Workspaces)
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(!tt.HasText("近期对话发现的项目") || !tt.HasText("my-new-service") || !tt.HasText("加入项目")), "discovered workspace section missing in dialog: %v", tt.Texts())
	foundCodexSummary := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "Codex 对话发现") && strings.Contains(txt, "my-new-service") {
			foundCodexSummary = true
			break
		}
	}
	requiref(t, foundCodexSummary, "expected Codex discovery summary text, got %v", tt.Texts())
	requiref(t, !(tt.HasText("没有发现尚未关联的项目")), "must not show empty suggestion message when discovered workspaces exist: %v", tt.Texts())

	// 4. Click「加入项目」-> creates project, closes dialog, adds project to Config, and clears pending workspace.
	clickProjectUI(t, tt, "一键加入项目：my-new-service")
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })

	requiref(t, !(len(a.Config.Projects) != 1 || a.Config.Projects[0].Name != "my-new-service"), "project not created/applied: %+v", a.Config.Projects)
	project := a.Config.Projects[0]
	assertProjectCreationIngest(t, srv.Handler(), agentToken, subDir, project, http.StatusAccepted)
	recall := projectCreationHookRequest(t, srv.Handler(), agentToken, "/recall", recallPayload, http.StatusOK)
	var recalled struct {
		Scopes []engine.Scope `json:"scopes"`
	}
	check(json.Unmarshal(recall.Body.Bytes(), &recalled))
	requiref(t, !(len(recalled.Scopes) != 1 || recalled.Scopes[0].DatasetID != project.Dataset), "Codex recalled scopes = %+v, want newly created dataset %q", recalled.Scopes, project.Dataset)

	// 5. Reopen「新建项目」-> discovered workspace is now linked and no longer listed.
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	requiref(t, len(a.projectCreate.Workspaces) == 0, "linked workspace still listed on reopen: %+v", a.projectCreate.Workspaces)
	tt.Frame()
	requiref(t, tt.HasText("没有发现尚未关联的项目"), "expected empty suggestion notice after linking, got %v", tt.Texts())
}

func TestProjectCreationUsesDefaultPolicyAndOmitsAgentAccess(t *testing.T) {
	for _, tc := range []struct {
		desc, name          string
		protected, oneClick bool
	}{
		{desc: "manual normal", name: "fresh-project"},
		{desc: "one-click normal", name: "fresh-project", oneClick: true},
		{desc: "manual protected", name: "ml-user-profiles", protected: true},
		{desc: "one-click protected", name: "ml-user-profiles", protected: true, oneClick: true},
		{desc: "case-insensitive protected", name: "ML-USER-PROFILES", protected: true},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			const managementToken = "project-create-regression-management-token"
			ctx := t.Context()
			agent := domain.Agent{ID: "active-agent", Kind: "pi", Name: "Pi"}
			store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
			requireNoErr(t, err)
			t.Cleanup(func() { _ = store.Close() })
			requireNoErr(t, store.ConnectAgent(ctx, agent))
			srv, err := gateway.NewServer(gateway.Config{
				Store: store, Engine: &zeroDirectStubEngine{}, ManagementToken: managementToken,
			})
			requireNoErr(t, err)
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

			type submission struct {
				req map[string]json.RawMessage
				rec *httptest.ResponseRecorder
			}
			submissions := make(chan submission, 1)
			a, updates := newProjectCreationTestApp(t, managementToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/projects" {
					srv.Handler().ServeHTTP(w, r)
					return
				}
				var req map[string]json.RawMessage
				var body bytes.Buffer
				if err := json.NewDecoder(io.TeeReader(r.Body, &body)).Decode(&req); err != nil {
					t.Errorf("decode project submission: %v", err)
				}
				r.Body = io.NopCloser(io.MultiReader(&body, r.Body))
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, r)
				submissions <- submission{req, rec}
				maps.Copy(w.Header(), rec.Header())
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			}))
			root, err := filepath.EvalSymlinks(t.TempDir())
			requireNoErr(t, err)
			workspace := filepath.Join(root, tc.name)
			requireNoErr(t, os.Mkdir(workspace, 0o700))
			a.openProjectCreation("")
			drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })

			tt := ui.NewTester(a.View, 1200, 820)
			tt.Frame()
			require(t, !tt.HasText("授权 Agent"), "project creation should not render inline Agent authorization matrix")

			if tc.oneClick {
				a.projectCreate.Workspaces = []DiscoveredWorkspace{{Name: tc.name, Path: workspace}}
				tt.Frame()
				clickProjectUI(t, tt, "一键加入项目："+tc.name)
			} else {
				a.projectCreate.Name = tc.name
				a.projectCreate.Folder = workspace
				a.submitProjectCreation()
			}
			drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
			select {
			case submitted := <-submissions:
				requiref(t, !(submitted.rec.Code != http.StatusCreated || a.projectCreate.Open), "create status = %d, dialog open = %t, message = %q", submitted.rec.Code, a.projectCreate.Open, a.projectCreate.Message)
				if _, ok := submitted.req["agent_access"]; ok {
					t.Fatal("project creation must omit agent_access and rely on backend default policy")
				}
				var p AccessProject
				requireNoErr(t, json.Unmarshal(submitted.rec.Body.Bytes(), &p))
				requiref(t, !(p.ID == "" || p.Name != tc.name || len(p.Aliases) != 1 || p.Aliases[0] != workspace || p.IsProtected() != tc.protected), "created project has unexpected name, workspace, or protection")
				acl, err := store.EvaluateProjectACL(ctx, p.ID, agent.ID)
				requireNoErr(t, err)
				if tc.protected {
					requiref(t, acl.Access == domain.AccessNone, "protected project enabled Agent access: %+v", acl)
				}
			default:
				t.Fatal("project creation did not submit a request")
			}
		})
	}
}

func captureProjectAuthorizationView(t *testing.T, name string, view func(*ui.Context)) {
	t.Helper()
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		return
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))
	for _, dark := range []bool{false, true} {
		tt := ui.NewTester(view, 1200, 820)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		suffix := "-light.png"
		if dark {
			suffix = "-dark.png"
		}
		var data bytes.Buffer
		requireNoErr(t, png.Encode(&data, tt.Image()))
		requireNoErr(t, os.WriteFile(filepath.Join(outDir, name+suffix), data.Bytes(), 0o644))
	}
}

func newProjectCreationTestApp(t *testing.T, managementToken string, handler http.Handler) (*App, chan func()) {
	t.Helper()
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "management.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte(managementToken), 0o600))
	a := New(Config{ProjectControl: &ProjectControlConfig{
		URL: "http://127.0.0.1:61256", ManagementTokenFile: tokenFile,
	}}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(handler.ServeHTTP)}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	requiref(t, a.access.Loaded, "project directory not loaded: %s", a.access.DirectoryError)
	return a, updates
}

func projectCreationHookRequest(t *testing.T, handler http.Handler, token, path string, payload any, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	requireNoErr(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	requiref(t, rec.Code == wantStatus, "%s status = %d, want %d (%s)", path, rec.Code, wantStatus, rec.Body.String())
	return rec
}

func assertProjectCreationIngest(t *testing.T, handler http.Handler, token, workspace string, project Project, wantStatus int) {
	t.Helper()
	rec := projectCreationHookRequest(t, handler, token, "/ingest", map[string]any{
		"workspace": workspace, "session_id": "capture-session", "message_id": "capture-turn",
		"content": map[string]string{"question": "How is this project configured?", "answer": "Project configuration is described in the README."},
	}, wantStatus)
	var reply struct {
		ProjectID string `json:"project_id"`
		DatasetID string `json:"dataset_id"`
		Error     string `json:"error"`
	}
	requireNoErr(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	if wantStatus == http.StatusForbidden {
		requiref(t, reply.Error == "dataset_write_denied", "expected denial based on the project write grant, got %s", rec.Body.String())
		return
	}
	requiref(t, !(reply.ProjectID != project.ID || reply.DatasetID != project.Dataset), "ingest did not resolve the newly created project %q and dataset %q: %s", project.ID, project.Dataset, rec.Body.String())
}

func TestProjectCreateSuggestionRaceAndErrorSurfacing(t *testing.T) {
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "management.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("project-create-race-management-token-123"), 0o600))
	projDir := filepath.Join(tokenDir, "demo-proj")
	requireNoErr(t, os.MkdirAll(projDir, 0o755))

	releaseSuggestions := make(chan struct{})
	var failDiscovered atomic.Bool
	httpClient := &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/linkable-datasets":
			if !failDiscovered.Load() {
				<-releaseSuggestions
			}
			_ = writeJSON(w, []any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/discovered-workspaces":
			if failDiscovered.Load() {
				http.Error(w, `{"code":"internal_error","message":"db unavailable"}`, http.StatusInternalServerError)
				return
			}
			_ = writeJSON(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects":
			_ = writeJSON(w, AccessProject{ID: "p-new", Name: "demo-proj", Dataset: "ds-new", Aliases: []string{projDir}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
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
	require(t, a.projectCreate.Loading, "expected suggestions to be loading")
	a.projectCreate.Name = "demo-proj"
	a.projectCreate.Folder = projDir
	a.submitProjectCreation()
	// Calling loadProjectSuggestions while Saving must be ignored and MUST NOT cancel submission or deadlock Busy.
	a.loadProjectSuggestions()
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })
	requiref(t, !(a.access.Busy || a.projectCreate.Loading), "stuck state after create while loading suggestions: busy=%v loading=%v", a.access.Busy, a.projectCreate.Loading)
	close(releaseSuggestions)

	// 2. Reopen when /api/linkable-datasets succeeds empty but /api/discovered-workspaces returns 500: error must surface.
	failDiscovered.Store(true)
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	require(t, a.projectCreate.LoadError != "", "expected LoadError when discovered-workspaces returns 500")
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(!tt.HasText(a.projectCreate.LoadError) || !tt.HasText("重新读取")), "expected error + retry button in dialog, got %v", tt.Texts())
	requiref(t, !(tt.HasText("没有发现尚未关联的项目")), "must not display false empty message when discovered-workspaces failed: %v", tt.Texts())
}

func TestDiscoveredWorkspaceSummary(t *testing.T) {
	path, displayPath := "/synthetic/discovered-project", "/synthetic/discovered-project"
	if home := cachedUserHomeDir(); home != "" {
		path = filepath.Join(home, "discovered-project")
		displayPath = "~/discovered-project"
	}
	sources := []struct {
		name, lastSource, branded, fallback string
	}{
		{"host_history", "host_history", "本机历史", "本机历史项目"},
		{"mcp_recall", "mcp_recall", "MCP 发现", "近期 MCP 发现"},
		{"mcp_remember", "mcp_remember", "MCP 发现", "近期 MCP 发现"},
		{"hook_recall", "hook_recall", "对话发现", "近期对话发现"},
		{"empty_source", "", "对话发现", "近期对话发现"},
	}
	brands := []struct {
		name, kind, id, display string
	}{
		{"kind_takes_precedence", "codex", "claude-code-local", "Codex"},
		{"id_fallback", "unknown-kind", "claude-code-local", "Claude Code"},
		{"unrecognized_brand", "unknown-kind", "unknown-id", ""},
		{"missing_brand", "", "", ""},
	}
	for _, source := range sources {
		for _, brand := range brands {
			t.Run(source.name+"/"+brand.name, func(t *testing.T) {
				ws := DiscoveredWorkspace{
					Path: path, AgentKind: brand.kind, AgentID: brand.id, LastSource: source.lastSource,
				}
				want := source.fallback
				if brand.display != "" {
					want = brand.display + " " + source.branded
				}
				want += " · " + displayPath
				if got := discoveredWorkspaceSummary(ws); got != want {
					t.Errorf("discoveredWorkspaceSummary(%+v) = %q, want %q", ws, got, want)
				}
			})
		}
	}
}

const discoveredWorkspaceEmptyCaption = "在已接入的 Agent 中发起对话，或在「设置 → Agent 与模型」接入宿主后将自动发现项目"

func TestDiscoveredWorkspaceMixedSectionsAndHostHistoryAdd(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		requireNoErr(t, err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	const mgmtToken = "discovered-host-history-ui-management-token"
	tokenFile := filepath.Join(base, "management.token")
	check(os.Chmod(base, 0o700))
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))
	store, err := domain.OpenStore(filepath.Join(base, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { _ = store.Close() })

	workspaces := []struct {
		name, agentKind, source, summary string
	}{
		{"hook-project", "codex", "hook_recall", "Codex 对话发现"},
		{"mcp-project", "claude_code", "mcp_recall", "Claude Code MCP 发现"},
		{"history-project", "codex", "host_history", "Codex 本机历史"},
	}
	for _, ws := range workspaces {
		dir := filepath.Join(base, ws.name)
		check(os.Mkdir(dir, 0o755))
		check(store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
			WorkspacePath: dir, Name: ws.name, AgentKind: ws.agentKind, Source: ws.source,
		}))
	}

	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: mgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{Home: base},
	})
	check(err)
	a := New(Config{ProjectControl: &ProjectControlConfig{
		URL: "http://127.0.0.1:61258", ManagementTokenFile: tokenFile,
	}}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(srv.Handler().ServeHTTP)}
	a.syncSettingsTransport()
	a.access.Loaded = true
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	tt := ui.NewTester(a.projectCreateDialog, 1200, 820)
	chatHeader, chatFound := tt.Find("近期对话发现的项目")
	hostHeader, hostFound := tt.Find("本机历史项目")
	requiref(t, !(!chatFound || !hostFound), "expected both discovery sections, got %v", tt.Texts())
	for _, ws := range workspaces {
		summary := ws.summary + " · " + compactWorkspacePath(filepath.Join(base, ws.name))
		row, found := tt.Find(summary)
		requiref(t, found, "missing workspace summary %q, got %v", summary, tt.Texts())
		if ws.source == "host_history" {
			checkf(t, row.Y > hostHeader.Y, "%q should appear below the host history heading", summary)
		} else if row.Y <= chatHeader.Y || row.Y >= hostHeader.Y {
			t.Errorf("%q should appear in the chat section", summary)
		}
	}
	requiref(t, !(tt.HasText("没有发现尚未关联的项目") || tt.HasText(discoveredWorkspaceEmptyCaption)), "empty state shown with discovered workspaces: %v", tt.Texts())

	const hostName = "history-project"
	clickProjectUI(t, tt, "一键加入项目："+hostName)
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })
	requiref(t, !(a.access.Busy || a.projectCreate.Message != ""), "host history save left the dialog in an unfinished state: busy=%v, state=%+v", a.access.Busy, a.projectCreate)
	projects := a.Config.Projects
	requiref(t, !(len(projects) != 1 || projects[0].Name != hostName || projects[0].Path != filepath.Join(base, hostName)), "expected the host history project to be created and applied, got %+v", projects)
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	tt.Frame()
	requiref(t, !(!tt.HasText("近期对话发现的项目") || tt.HasText("本机历史项目")), "expected only the remaining chat section after linking the host project, got %v", tt.Texts())
}

func TestDiscoveredWorkspaceDialogStates(t *testing.T) {
	const emptyMessage = "没有发现尚未关联的项目"
	const chatHeading = "近期对话发现的项目"
	const hostHeading = "本机历史项目"
	cases := []struct {
		name       string
		workspaces []DiscoveredWorkspace
		visible    []string
		hidden     []string
	}{
		{
			name: "host_history_only",
			workspaces: []DiscoveredWorkspace{
				{Path: "/synthetic/history-project", Name: "history-project", LastSource: "host_history"},
			},
			visible: []string{hostHeading, "本机历史项目 · /synthetic/history-project", "一键加入项目：history-project"},
			hidden:  []string{chatHeading, emptyMessage, discoveredWorkspaceEmptyCaption},
		},
		{
			name:    "empty",
			visible: []string{emptyMessage, discoveredWorkspaceEmptyCaption},
			hidden:  []string{chatHeading, hostHeading},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{}, nil)
			a.projectCreate = projectCreateState{Open: true, Loaded: true, Workspaces: tc.workspaces}
			tt := ui.NewTester(a.projectCreateDialog, 1200, 820)
			for _, label := range tc.visible {
				if _, found := tt.Find(label); !found {
					t.Errorf("missing %q from dialog, got %v", label, tt.Texts())
				}
			}
			for _, label := range tc.hidden {
				checkf(t, !(tt.HasText(label)), "unexpected %q in dialog, got %v", label, tt.Texts())
			}
		})
	}
}
