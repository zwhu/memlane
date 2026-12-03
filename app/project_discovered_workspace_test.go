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
		Engine:          &zeroDirectStubEngine{},
		ManagementToken: mgmtToken,
		AgentTokens:     map[string]string{"e2e-codex-agent": agentToken},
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
	project := a.Config.Projects[0]
	assertProjectCreationIngest(t, srv.Handler(), agentToken, subDir, project, http.StatusAccepted)
	recall := projectCreationHookRequest(t, srv.Handler(), agentToken, "/recall", recallPayload, http.StatusOK)
	var recalled struct {
		Scopes []engine.Scope `json:"scopes"`
	}
	check(json.Unmarshal(recall.Body.Bytes(), &recalled))
	if len(recalled.Scopes) != 1 || recalled.Scopes[0].DatasetID != project.Dataset {
		t.Fatalf("Codex recalled scopes = %+v, want newly created dataset %q", recalled.Scopes, project.Dataset)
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

func TestProjectCreateAgentAuthorizationOptOut(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	const (
		managementToken = "project-create-authorization-management-token"
		codexToken      = "project-create-authorization-codex-token"
		piToken         = "project-create-authorization-pi-token"
	)
	codex := domain.Agent{ID: "codex-agent", Kind: "codex", Name: "Codex"}
	pi := domain.Agent{ID: "pi-agent", Kind: "pi", Name: "Pi"}
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { _ = store.Close() })
	for _, agent := range []domain.Agent{
		codex, pi,
		{ID: "archived-agent", Kind: "codex", Name: "Archived Agent", Archived: true},
		{ID: "retired-agent", Kind: "codex", Name: "Retired Agent", RetiredAt: domain.NowUTCNS()},
	} {
		check(store.UpsertAgent(ctx, agent))
	}
	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: &zeroDirectStubEngine{}, ManagementToken: managementToken,
		AgentTokens: map[string]string{codex.ID: codexToken, pi.ID: piToken},
	})
	check(err)
	var submitted struct {
		AgentAccess map[string]domain.AccessLevel `json:"agent_access"`
	}
	a, updates := newProjectCreationTestApp(t, managementToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/projects" {
			var body bytes.Buffer
			if err := json.NewDecoder(io.TeeReader(r.Body, &body)).Decode(&submitted); err != nil {
				t.Errorf("decode project submission: %v", err)
			}
			r.Body = io.NopCloser(io.MultiReader(&body, r.Body))
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	base, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	workspace := filepath.Join(base, "project-authorization")
	check(os.Mkdir(workspace, 0o755))
	a.ChooseProjectFolder = func() (string, error) { return workspace, nil }

	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"授权 Agent", "授权 Agent：" + codex.Name, "授权 Agent：" + pi.Name} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("missing %q in project creation, got %v", label, tt.Texts())
		}
	}
	for _, label := range []string{"Archived Agent", "Retired Agent"} {
		if tt.HasText(label) {
			t.Fatalf("inactive Agent %q appeared in project creation, got %v", label, tt.Texts())
		}
	}
	maintainCount := func() int {
		count := 0
		for _, label := range tt.Texts() {
			if label == "读写" {
				count++
			}
		}
		return count
	}
	if maintainCount() != 2 {
		t.Fatalf("expected both active Agents to show 读写 by default, got %v", tt.Texts())
	}
	clickProjectUI(t, tt, "授权 Agent："+codex.Name)
	if maintainCount() != 1 || !tt.HasText("不可访问") {
		t.Fatalf("expected one 读写 Agent and one 不可访问 Agent after turning Codex off, got %v", tt.Texts())
	}
	captureProjectAuthorizationView(t, "project-create-agent-authorization", a.View)
	tt.Frame()
	clickProjectUI(t, tt, "添加文件夹")
	tt.Key(0, ui.KeyEnter)
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })

	want := map[string]domain.AccessLevel{codex.ID: domain.AccessNone, pi.ID: domain.AccessMaintain}
	if !maps.Equal(submitted.AgentAccess, want) {
		t.Fatalf("create agent_access = %v, want explicit %v", submitted.AgentAccess, want)
	}
	if len(a.Config.Projects) != 1 || a.Config.Projects[0].Path != workspace {
		t.Fatalf("project not created/applied: %+v", a.Config.Projects)
	}
	project := a.Config.Projects[0]
	assertProjectCreationIngest(t, srv.Handler(), codexToken, workspace, project, http.StatusForbidden)
	assertProjectCreationIngest(t, srv.Handler(), piToken, workspace, project, http.StatusAccepted)
}

func TestProjectCreateAgentToggleAfterRejectedSave(t *testing.T) {
	agent := AccessAgent{ID: "codex-agent", Name: "Codex", Kind: "codex"}
	var agentConnected atomic.Bool
	rejectSave := make(chan struct{})
	a, updates := newProjectCreationTestApp(t, "project-create-rejection-management-token", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			directory := AccessDirectory{Revision: 1}
			if agentConnected.Load() {
				directory.Revision++
				directory.Agents = []AccessAgent{agent}
			}
			_ = json.NewEncoder(w).Encode(directory)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
			select {
			case <-rejectSave:
				http.Error(w, `{"error":"conflict"}`, http.StatusConflict)
			case <-t.Context().Done():
			}
		case r.URL.Path == "/v1/linkable-datasets" || r.URL.Path == "/v1/discovered-workspaces":
			_, _ = io.WriteString(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return !a.projectCreate.Loading })
	s := &a.projectCreate
	if len(a.access.Directory.Agents) != 0 || s.AgentAccess != nil {
		t.Fatalf("expected no agents or authorization at open, got %v and %v", a.access.Directory.Agents, s.AgentAccess)
	}

	s.Name, s.Folder = "demo-project", t.TempDir()
	agentConnected.Store(true)
	a.RefreshProjectDirectory()
	a.submitProjectCreation()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	if !s.Saving || !s.Submitted || len(a.access.Directory.Agents) != 1 || s.AgentAccess != nil {
		t.Fatalf("expected one agent with an uninitialized map during save, got state %+v, agents %v", s, a.access.Directory.Agents)
	}
	close(rejectSave)
	drainReading(t, updates, func() bool { return !s.Saving && !s.Submitted })
	if !s.Open || s.Message == "" {
		t.Fatalf("expected the dialog to reopen for editing with a rejection message, got %+v", s)
	}

	assertToggle := func(t *testing.T) {
		t.Helper()
		tt := ui.NewTester(a.View, 1200, 820)
		for _, want := range []string{"none", "maintain"} {
			clickProjectUI(t, tt, "授权 Agent："+agent.Name)
			if got := s.AgentAccess[agent.ID]; got != want {
				t.Fatalf("agent access = %q, want %q", got, want)
			}
		}
	}
	t.Run("after rejection", func(t *testing.T) {
		if got := s.AgentAccess[agent.ID]; got != "maintain" {
			t.Fatalf("agent access after rejection = %q, want maintain", got)
		}
		captureProjectAuthorizationView(t, "project-create-after-rejected-save", a.View)
		assertToggle(t)
	})
	t.Run("nil map on toggle", func(t *testing.T) {
		s.AgentAccess = nil
		assertToggle(t)
	})
}

func TestProjectCreationOmitsAgentAccessAfterRetirementOrForProtectedName(t *testing.T) {
	for _, tc := range []struct {
		desc, name       string
		retire, oneClick bool
	}{
		{desc: "manual after retirement", name: "fresh-project", retire: true},
		{desc: "one-click after retirement", name: "fresh-project", retire: true, oneClick: true},
		{desc: "manual protected", name: "ml-user-profiles"},
		{desc: "one-click protected", name: "ml-user-profiles", oneClick: true},
		{desc: "case-insensitive protected", name: "ML-USER-PROFILES"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			const managementToken = "project-create-regression-management-token"
			ctx := t.Context()
			agent := domain.Agent{ID: "last-agent", Kind: "pi", Name: "Pi"}
			store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.ConnectAgent(ctx, agent); err != nil {
				t.Fatal(err)
			}
			srv, err := gateway.NewServer(gateway.Config{
				Store: store, Engine: &zeroDirectStubEngine{}, ManagementToken: managementToken,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

			type submission struct {
				req map[string]json.RawMessage
				rec *httptest.ResponseRecorder
			}
			submissions := make(chan submission, 1)
			a, updates := newProjectCreationTestApp(t, managementToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/projects" {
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
			if err != nil {
				t.Fatal(err)
			}
			workspace := filepath.Join(root, tc.name)
			if err := os.Mkdir(workspace, 0o700); err != nil {
				t.Fatal(err)
			}
			a.openProjectCreation("")
			drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
			choices := a.projectCreate.AgentAccess
			if choices[agent.ID] != "maintain" {
				t.Fatalf("expected active agent to start with a grant, got %v", choices)
			}
			tt := ui.NewTester(a.View, 1200, 820)
			tt.Frame()
			choices[agent.ID] = "none"
			if a.projectCreate.AgentAccess[agent.ID] != "none" {
				t.Fatal("rendering the dialog replaced the authorization map")
			}
			choices[agent.ID] = "maintain"

			if tc.retire {
				req := httptest.NewRequest(http.MethodPost, "/api/agents/"+agent.ID+"/retire", nil)
				req.Header.Set("Authorization", "Bearer "+managementToken)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("retirement status = %d, want 200", rec.Code)
				}
				a.RefreshProjectDirectory()
				drainReading(t, updates, func() bool { return !a.access.Loading })
				if len(a.access.Directory.Agents) != 0 || a.projectCreate.AgentAccess != nil {
					t.Fatalf("stale grants after retirement: %v", a.projectCreate.AgentAccess)
				}
			} else {
				a.projectCreate.Name = " " + tc.name + " "
				tt.Frame()
				if tt.HasText("授权 Agent") {
					t.Fatal("protected project showed Agent authorization controls")
				}
			}
			if tc.oneClick {
				a.projectCreate.Workspaces = []DiscoveredWorkspace{{Name: tc.name, Path: workspace}}
				tt.Frame()
				clickProjectUI(t, tt, "一键加入项目："+tc.name)
			} else {
				a.projectCreate.Name = tc.name
				if tc.name == "ml-user-profiles" {
					captureProjectAuthorizationView(t, "project-create-protected", a.View)
				}
				a.projectCreate.Folder = workspace
				a.submitProjectCreation()
			}
			drainReading(t, updates, func() bool { return !a.projectCreate.Saving })
			select {
			case submitted := <-submissions:
				if submitted.rec.Code != http.StatusCreated || a.projectCreate.Open {
					t.Fatalf("create status = %d, dialog open = %t, message = %q", submitted.rec.Code, a.projectCreate.Open, a.projectCreate.Message)
				}
				if _, ok := submitted.req["agent_access"]; ok {
					t.Fatal("project creation sent agent_access")
				}
				var p AccessProject
				if err := json.Unmarshal(submitted.rec.Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				if p.ID == "" || p.Name != tc.name || len(p.Aliases) != 1 || p.Aliases[0] != workspace || p.IsProtected() != !tc.retire {
					t.Fatalf("created project has unexpected name, workspace, or protection")
				}
				if !tc.retire {
					acl, err := store.EvaluateProjectACL(ctx, p.ID, agent.ID)
					if err != nil || acl.Access != domain.AccessNone {
						t.Fatalf("protected project enabled Agent access: %+v, %v", acl, err)
					}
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
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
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
		if err := png.Encode(&data, tt.Image()); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, name+suffix), data.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newProjectCreationTestApp(t *testing.T, managementToken string, handler http.Handler) (*App, chan func()) {
	t.Helper()
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(tokenDir, "management.token")
	if err := os.WriteFile(tokenFile, []byte(managementToken), 0o600); err != nil {
		t.Fatal(err)
	}
	a := New(Config{ProjectControl: &ProjectControlConfig{
		URL: "http://127.0.0.1:61256", ManagementTokenFile: tokenFile,
	}}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(handler.ServeHTTP)}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	if !a.access.Loaded {
		t.Fatalf("project directory not loaded: %s", a.access.DirectoryError)
	}
	return a, updates
}

func projectCreationHookRequest(t *testing.T, handler http.Handler, token, path string, payload any, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s status = %d, want %d (%s)", path, rec.Code, wantStatus, rec.Body.String())
	}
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
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if wantStatus == http.StatusForbidden {
		if reply.Error != "dataset_write_denied" {
			t.Fatalf("expected denial based on the project write grant, got %s", rec.Body.String())
		}
		return
	}
	if reply.ProjectID != project.ID || reply.DatasetID != project.Dataset {
		t.Fatalf("ingest did not resolve the newly created project %q and dataset %q: %s", project.ID, project.Dataset, rec.Body.String())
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
		if err != nil {
			t.Fatal(err)
		}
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
		Store: store, Engine: rawAgentParityEngine{}, ManagementToken: mgmtToken,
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
	if !chatFound || !hostFound {
		t.Fatalf("expected both discovery sections, got %v", tt.Texts())
	}
	for _, ws := range workspaces {
		summary := ws.summary + " · " + compactWorkspacePath(filepath.Join(base, ws.name))
		row, found := tt.Find(summary)
		if !found {
			t.Fatalf("missing workspace summary %q, got %v", summary, tt.Texts())
		}
		if ws.source == "host_history" {
			if row.Y <= hostHeader.Y {
				t.Errorf("%q should appear below the host history heading", summary)
			}
		} else if row.Y <= chatHeader.Y || row.Y >= hostHeader.Y {
			t.Errorf("%q should appear in the chat section", summary)
		}
	}
	if tt.HasText("没有发现尚未关联的项目") || tt.HasText(discoveredWorkspaceEmptyCaption) {
		t.Fatalf("empty state shown with discovered workspaces: %v", tt.Texts())
	}

	const hostName = "history-project"
	clickProjectUI(t, tt, "一键加入项目："+hostName)
	drainReading(t, updates, func() bool { return !a.projectCreate.Saving && !a.projectCreate.Open })
	if a.access.Busy || a.projectCreate.Submitted || a.projectCreate.Message != "" {
		t.Fatalf("host history save left the dialog in an unfinished state: busy=%v, state=%+v", a.access.Busy, a.projectCreate)
	}
	projects := a.Config.Projects
	if len(projects) != 1 || projects[0].Name != hostName || projects[0].Path != filepath.Join(base, hostName) {
		t.Fatalf("expected the host history project to be created and applied, got %+v", projects)
	}
	a.openProjectCreation("")
	drainReading(t, updates, func() bool { return a.projectCreate.Loaded && !a.projectCreate.Loading })
	tt.Frame()
	if !tt.HasText("近期对话发现的项目") || tt.HasText("本机历史项目") {
		t.Fatalf("expected only the remaining chat section after linking the host project, got %v", tt.Texts())
	}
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
				if tt.HasText(label) {
					t.Errorf("unexpected %q in dialog, got %v", label, tt.Texts())
				}
			}
		})
	}
}
