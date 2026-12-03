package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/kit/agents"
)

func TestHealthMonitorAndDelegates(t *testing.T) {
	delegate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"path": r.URL.Path})
	})
	s, _, _ := testServer(t, func(c *Config) {
		c.CompletionHandler, c.MCPHandler, c.ProfilesHandler = delegate, delegate, delegate
		c.DaemonStatus = func(context.Context) map[string]any { return map[string]any{"owner": "test-daemon"} }
	})
	for _, prefix := range []string{"/api", "/v1"} {
		health := decodeResponse[map[string]any](t, manage(t, s, "GET", prefix+"/health", "", 200))
		if health["ok"] != true || health["engine_ok"] != true || health["inbox"] == nil {
			t.Fatal(health)
		}
		caps := decodeResponse[map[string]any](t, manage(t, s, "GET", prefix+"/capabilities", "", 200))
		if caps["reading_contract"] != "catalog-cursor-v1" || len(caps["api_versions"].([]any)) != 2 {
			t.Fatal(caps)
		}
		monitor := decodeResponse[map[string]any](t, manage(t, s, "GET", prefix+"/runtime/monitor", "", 200))
		if monitor["daemon"].(map[string]any)["owner"] != "test-daemon" ||
			monitor["engine"].(map[string]any)["engine"] != "fake" || monitor["inbox"].(map[string]any)["running"] != false {
			t.Fatal(monitor)
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/mcp", "/mcp/session"} {
		req := request(t, s, "POST", path, "", nil, 200)
		if got := decodeResponse[map[string]string](t, req)["path"]; got != path {
			t.Fatal(got)
		}
		requireCode(t, request(t, s, "POST", path, "", map[string]string{"Origin": "https://example.invalid"}, 403), "browser_origin_rejected")
	}
	for _, path := range []string{
		"//api/projects", "/./api/projects", "/api", "/v1", "//api/%2e%2e/projects",
		"/v1//chat/completions", "/v1/chat/./completions", "/v1/chat/%63ompletions",
	} {
		requireCode(t, request(t, s, "GET", path, "", nil, 401), "unauthorized")
	}
	manage(t, s, "GET", "//api/projects", "", http.StatusTemporaryRedirect)
	for _, tc := range []struct{ path, want string }{
		{"/api/profiles", "/api/profiles"},
		{"/api/profiles/", "/api/profiles/"},
		{"/api/profiles/codex", "/api/profiles/codex"},
		{"/v1/profiles", ""},
		{"/v1/profiles/", "/"},
		{"/v1/profiles/codex", "/codex"},
	} {
		request(t, s, "GET", tc.path, "", nil, http.StatusUnauthorized)
		res := manage(t, s, "GET", tc.path, "", http.StatusOK)
		if got := decodeResponse[map[string]string](t, res)["path"]; got != tc.want {
			t.Errorf("GET %s delegated path = %q, want %q", tc.path, got, tc.want)
		}
	}
	if _, err := s.StartLoopback("0.0.0.0:0"); err == nil {
		t.Fatal("non-loopback accepted")
	}
	if _, err := s.StartLoopback("127.0.0.1:http"); err == nil {
		t.Fatal("service-name port accepted")
	}
}

func TestCompletionHealthRoute(t *testing.T) {
	unconfigured, _, _ := testServer(t, nil)
	for _, prefix := range []string{"/api", "/v1"} {
		requireCode(t, request(t, unconfigured, "GET", prefix+"/completion/health", "", nil, http.StatusUnauthorized), "unauthorized")
		requireCode(t, manage(t, unconfigured, "GET", prefix+"/completion/health", "", http.StatusNotFound), "not_configured")
	}

	var seenMethod, seenPath, seenRequestURI, seenAuth, seenMgmt string
	delegate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod, seenPath, seenRequestURI = r.Method, r.URL.Path, r.RequestURI
		seenAuth, seenMgmt = r.Header.Get("Authorization"), r.Header.Get("X-Memlane-Management")
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready", "path": r.URL.Path})
	})
	configured, _, _ := testServer(t, func(c *Config) {
		c.CompletionHandler = delegate
	})
	for _, prefix := range []string{"/api", "/v1"} {
		requireCode(t, request(t, configured, "GET", prefix+"/completion/health", "", nil, http.StatusUnauthorized), "unauthorized")
		res := manage(t, configured, "GET", prefix+"/completion/health", "", http.StatusOK)
		got := decodeResponse[map[string]string](t, res)
		if seenMethod != http.MethodGet || seenPath != "/health" || seenRequestURI != "" ||
			seenAuth != "" || seenMgmt != "" || got["path"] != "/health" || got["status"] != "ready" {
			t.Fatalf("GET %s/completion/health delegated (%s %s uri=%q auth=%q mgmt=%q) body=%+v",
				prefix, seenMethod, seenPath, seenRequestURI, seenAuth, seenMgmt, got)
		}
	}
}

func TestLoopbackLifecycle(t *testing.T) {
	s, _, _ := testServer(t, nil)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.ListenAndServeLoopback(cancelled, "127.0.0.1:0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listener start = %v", err)
	}
	addr, err := s.StartLoopback("127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("sandbox denies loopback bind: %v", err)
	}
	must(t, err)
	if _, err := s.StartLoopback("127.0.0.1:0"); err == nil {
		t.Fatal("second listener started")
	}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/api/health", nil)
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+testManagement)
	response, err := http.DefaultClient.Do(req)
	must(t, err)
	must(t, response.Body.Close())
	if response.StatusCode != 200 {
		t.Fatalf("live /api/health HTTP status = %d", response.StatusCode)
	}
	summary, err := s.Inbox().Summary(ctx, "")
	must(t, err)
	if !summary.Running {
		t.Fatal("listener did not start the worker")
	}
	must(t, s.Shutdown(ctx))
	summary, err = s.Inbox().Summary(ctx, "")
	must(t, err)
	if summary.Running {
		t.Fatal("listener did not stop the worker")
	}
}

func TestJSONRequestBounds(t *testing.T) {
	s, _, _ := testServer(t, func(c *Config) { c.MaxBodyBytes = 32 })
	headers := map[string]string{"Authorization": "Bearer " + testManagement}
	for _, input := range []string{`null`, `[]`, `{"name":"one"} {}`} {
		requireCode(t, request(t, s, "POST", "/api/projects", input, headers, 400), "invalid_json")
	}
	requireCode(t, request(t, s, "POST", "/api/projects", `{"name":"x"}`,
		map[string]string{"Authorization": "Bearer " + testManagement, "Content-Type": "text/plain"}, 415), "unsupported_media_type")
	requireCode(t, request(t, s, "POST", "/api/projects", `{"name":"`+strings.Repeat("x", 35)+`"}`, headers, 413),
		"request_body_too_large")
}

func TestProjectsAndZeroDefaultGrant(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	if got := decodeResponse[projectView](t, manage(t, s, "POST", "/api/projects", `{"name":"Generated"}`, 201)); got.ProjectID == "" || !got.AutoCapture {
		t.Fatal(got)
	}
	requireCode(t, manage(t, s, "POST", "/api/projects", `{"name":"Malformed","aliases":["relative"]}`, 400), "invalid_argument")
	created := decodeResponse[projectView](t, manage(t, s, "POST", "/v1/projects", `{"project_id":"test","name":"Example","dataset_id":"example","aliases":["/work/example"],"auto_capture":false}`, 201))
	if created.ProjectID != "test" || created.AutoCapture || !reflect.DeepEqual(created.Aliases, []string{"/work/example"}) {
		t.Fatal(created)
	}
	requireCode(t, manage(t, s, "POST", "/api/projects", `{"id":"test","name":"Duplicate"}`, 409), "conflict")
	manage(t, s, "PUT", "/api/projects/test/name", `{"name":"Renamed"}`, 200)
	manage(t, s, "POST", "/v1/projects/test/aliases", `{"alias_path":"/work/other"}`, 200)
	manage(t, s, "PATCH", "/api/projects/test", `{"status":"ready","code_enabled":true,"code_dataset_id":"code"}`, 200)
	changed := decodeResponse[projectView](t, manage(t, s, "PUT", "/v1/projects/test/auto-capture", `{"auto_capture":true}`, 200))
	if changed.Name != "Renamed" || !changed.AutoCapture || changed.AutoCaptureVersion != 2 || !changed.CodeEnabled || len(changed.Aliases) != 2 {
		t.Fatal(changed)
	}
	toggle := "/v1/projects/test/auto-capture"
	for _, body := range []string{`{"enabled":false}`, `{"auto_capture":false,"enabled":false}`} {
		got := decodeResponse[projectView](t, manage(t, s, "PUT", toggle, body, 200))
		if got.AutoCapture || got.AutoCaptureVersion != 3 {
			t.Fatal(got)
		}
	}
	requireCode(t, manage(t, s, "PUT", toggle, `{"auto_capture":true,"enabled":false}`, 400), "invalid_argument")
	withWorkspace := decodeResponse[projectView](t, manage(t, s, "POST", "/v1/projects/test/aliases", `{"workspace":"/work/workspace"}`, 200))
	if withWorkspace.AutoCapture || !reflect.DeepEqual(withWorkspace.Aliases, []string{"/work/example", "/work/other", "/work/workspace"}) {
		t.Fatal(withWorkspace)
	}
	for _, access := range []domain.AccessLevel{domain.AccessNone, domain.AccessRead, domain.AccessMaintain} {
		out := decodeResponse[struct {
			Projects []projectView `json:"projects"`
		}](t, manage(t, s, "PUT", "/v1/projects/test/overrides", fmt.Sprintf(`{"agent_id":"agent","access":%q,"capture":false}`, access), 200))
		found := false
		for _, p := range out.Projects {
			if p.ID == "test" {
				override, ok := p.Overrides["agent"]
				found = ok && override.Access != nil && *override.Access == access
			}
		}
		if !found {
			t.Fatal("override missing from access directory")
		}
		got, err := store.EvaluateProjectACL(ctx, "test", "agent")
		must(t, err)
		if got.Access != access || got.CanCapture {
			t.Fatal(got)
		}
	}
	manage(t, s, "DELETE", "/api/projects/test/acl/agent", "", 204)
	manage(t, s, "PUT", "/api/projects/test/acl/unknown", `{"access":"read"}`, 404)
	manage(t, s, "POST", "/api/projects", `{"id":"protected","name":"ml-user-profiles","dataset_id":"profiles"}`, 201)
	a := decodeResponse[agentView](t, manage(t, s, "POST", "/v1/agents", `{"id":"new","kind":"pi","default_access":"maintain"}`, 201))
	if a.DefaultAccess != domain.AccessNone {
		t.Fatal(a)
	}
	for _, id := range []string{"protected", "test", "p"} {
		acl, err := store.EvaluateProjectACL(ctx, id, "new")
		must(t, err)
		if acl.Access != domain.AccessNone {
			t.Fatal(id, acl)
		}
	}
	acl, err := store.EvaluateCommonACL(ctx, "new")
	must(t, err)
	if acl.Access != domain.AccessNone {
		t.Fatal(acl)
	}
	api := manage(t, s, "GET", "/api/projects/test", "", 200).Body.String()
	if same := manage(t, s, "GET", "/v1/projects/test", "", 200).Body.String(); api != same {
		t.Fatalf("alias mismatch: %s vs %s", api, same)
	}
	manage(t, s, "GET", "/api/projects", "", 200)
	manage(t, s, "DELETE", "/api/projects/test", "", 204)
	manage(t, s, "GET", "/api/projects/test", "", 404)
}

func TestCreateProjectInitialAgentAccess(t *testing.T) {
	for _, path := range []string{"/api/projects", "/v1/projects"} {
		t.Run(path, func(t *testing.T) {
			s, store, _ := testServer(t, nil)
			ctx := t.Context()
			defaults, err := store.GetRegistryDefaults(ctx)
			must(t, err)
			defaults.Access = domain.AccessMaintain
			must(t, store.UpsertRegistryDefaults(ctx, defaults))
			for _, agent := range []domain.Agent{
				{ID: "legacy", Name: "Legacy", DefaultAccess: domain.AccessMaintain},
				{ID: "archived", Name: "Archived", Archived: true},
				{ID: "retired", Name: "Retired", RetiredAt: "2026-11-25T00:00:00Z"},
			} {
				must(t, store.UpsertAgent(ctx, agent))
			}

			for _, tc := range []struct {
				id, fields string
				protected  bool
				overrides  map[string]domain.AccessLevel
				legacy     domain.AccessLevel
			}{
				{
					id: "default", fields: `"name":"Default"`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessMaintain, "legacy": domain.AccessMaintain},
					legacy:    domain.AccessMaintain,
				},
				{
					id: "null", fields: `"name":"Null","agent_access":null`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessMaintain, "legacy": domain.AccessMaintain},
					legacy:    domain.AccessMaintain,
				},
				{
					id: "subset", fields: `"name":"Subset","agent_access":{"agent":"read"}`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessRead, "legacy": domain.AccessNone},
					legacy:    domain.AccessNone,
				},
				{
					id: "empty", fields: `"name":"Empty","agent_access":{}`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessNone, "legacy": domain.AccessNone},
					legacy:    domain.AccessNone,
				},
				{
					id: "reconnect", fields: `"name":"Reconnect","dataset_id":"old-dataset"`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessNone},
					legacy:    domain.AccessMaintain,
				},
				{
					id: "reconnect-explicit", fields: `"name":"Reconnect explicit","dataset_id":"other-dataset","agent_access":{"agent":"read","legacy":"none"}`,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessRead, "legacy": domain.AccessNone},
					legacy:    domain.AccessNone,
				},
				{
					id: "protected-name", fields: `"name":"ml-user-profiles"`, protected: true,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessNone, "legacy": domain.AccessNone},
					legacy:    domain.AccessNone,
				},
				{
					id: "protected-dataset", fields: `"name":"Profiles","dataset_id":"ml-user-profiles","agent_access":{"agent":"none"}`, protected: true,
					overrides: map[string]domain.AccessLevel{"agent": domain.AccessNone, "legacy": domain.AccessNone},
					legacy:    domain.AccessNone,
				},
			} {
				t.Run(tc.id, func(t *testing.T) {
					body := fmt.Sprintf(`{"id":%q,%s}`, tc.id, tc.fields)
					view := decodeResponse[projectView](t, manage(t, s, http.MethodPost, path, body, http.StatusCreated))
					if view.ID != tc.id || view.ProjectID != tc.id || view.Protected != tc.protected {
						t.Fatalf("created project ID=%q project_id=%q protected=%t", view.ID, view.ProjectID, view.Protected)
					}
					got := make(map[string]domain.AccessLevel)
					for id, override := range view.Overrides {
						if id != override.AgentID || override.Access == nil {
							t.Fatalf("unexpected override for %s: %+v", id, override)
						}
						got[id] = *override.Access
					}
					if !reflect.DeepEqual(got, tc.overrides) {
						t.Fatalf("response overrides = %v, want %v", got, tc.overrides)
					}
					for id, want := range map[string]domain.AccessLevel{"agent": tc.overrides["agent"], "legacy": tc.legacy} {
						acl, err := store.EvaluateProjectACL(ctx, tc.id, id)
						must(t, err)
						if acl.Access != want {
							t.Errorf("stored access for %s = %s, want %s", id, acl.Access, want)
						}
					}
				})
			}

			for _, tc := range []struct {
				id, fields, code string
				status           int
			}{
				{"invalid-level", `"name":"Project","agent_access":{"agent":"write"}`, "invalid_argument", http.StatusBadRequest},
				{"unknown-agent", `"name":"Project","agent_access":{"unknown":"read"}`, "not_found", http.StatusNotFound},
				{"archived-agent", `"name":"Project","agent_access":{"archived":"none"}`, "forbidden", http.StatusForbidden},
				{"retired-agent", `"name":"Project","agent_access":{"retired":"maintain"}`, "forbidden", http.StatusForbidden},
				{"protected-read", `"name":"Project","dataset_name":"ml-user-profiles","agent_access":{"agent":"read"}`, "project_protected", http.StatusForbidden},
				{"protected-maintain", `"name":"ml-user-profiles","agent_access":{"agent":"maintain"}`, "project_protected", http.StatusForbidden},
			} {
				t.Run(tc.id, func(t *testing.T) {
					body := fmt.Sprintf(`{"id":%q,%s}`, tc.id, tc.fields)
					requireCode(t, manage(t, s, http.MethodPost, path, body, tc.status), tc.code)
					requireCode(t, manage(t, s, http.MethodGet, path+"/"+tc.id, "", http.StatusNotFound), "not_found")
				})
			}

			requireCode(t, manage(t, s, http.MethodPost, path, `{"id":"subset","name":"Duplicate"}`, http.StatusConflict), "conflict")
			subset := decodeResponse[projectView](t, manage(t, s, http.MethodGet, path+"/subset", "", http.StatusOK))
			agentAccess := subset.Overrides["agent"].Access
			if subset.Name != "Subset" || agentAccess == nil || *agentAccess != domain.AccessRead {
				t.Fatalf("duplicate creation changed existing project: %+v", subset)
			}

			agentPath := strings.TrimSuffix(path, "/projects") + "/agents"
			later := decodeResponse[agentView](t, manage(t, s, http.MethodPost, agentPath, `{"id":"later","kind":"pi","default_access":"maintain"}`, http.StatusCreated))
			if later.DefaultAccess != domain.AccessNone {
				t.Fatalf("connected agent default access = %s, want none", later.DefaultAccess)
			}
			for _, id := range []string{"p", "default", "subset", "reconnect", "protected-name"} {
				acl, err := store.EvaluateProjectACL(ctx, id, "later")
				must(t, err)
				if acl.Access != domain.AccessNone {
					t.Errorf("later agent access on project %s = %s, want none", id, acl.Access)
				}
			}
			common, err := store.EvaluateCommonACL(ctx, "later")
			must(t, err)
			if common.Access != domain.AccessNone {
				t.Fatalf("later agent common access = %s, want none", common.Access)
			}
		})
	}
}

func TestCreateProjectReattachesOnlyCodeDataset(t *testing.T) {
	projector := &reconnectProjector{}
	s, store, _ := testServer(t, func(c *Config) { c.Projector = projector })
	for _, tc := range []struct {
		id, grants string
		want       domain.AccessLevel
	}{
		{id: "implicit", want: domain.AccessNone},
		{id: "explicit", grants: `,"agent_access":{"agent":"maintain"}`, want: domain.AccessMaintain},
	} {
		t.Run(tc.id, func(t *testing.T) {
			codeDataset := "existing-code-" + tc.id
			body := fmt.Sprintf(`{"name":"Reconnect code","code_enabled":true,"code_dataset_id":%q%s}`, codeDataset, tc.grants)
			p := decodeResponse[projectView](t, manage(t, s, http.MethodPost, "/api/projects", body, http.StatusCreated))
			acl, err := store.EvaluateProjectACL(t.Context(), p.ID, "agent")
			must(t, err)
			if p.DatasetID == "" || p.DatasetID == codeDataset || p.CodeDatasetID != codeDataset || !p.CodeEnabled || acl.Access != tc.want {
				t.Fatalf("reattached project = %+v, access = %s, want %s", p, acl.Access, tc.want)
			}
			if n := projector.calls.Load(); n != 0 {
				t.Fatalf("reattaching only the code dataset triggered %d main catalog syncs", n)
			}
		})
	}
}

func TestProtectedProjectRejectsACLUpdatesByEveryIdentifier(t *testing.T) {
	s, store, _ := testServer(t, nil)
	for _, tc := range []struct{ id, fields string }{
		{"by-name", `"name":"ml-user-profiles","dataset_name":"Profiles"`},
		{"by-normalized-name", `"name":" ML-USER-PROFILES ","dataset_name":"Profiles"`},
		{"by-dataset-name", `"name":"Profiles","dataset_name":"ml-user-profiles"`},
		{"ml-user-profiles", `"name":"Profiles"`},
		{"by-dataset-id", `"name":"Profiles","dataset_id":"ml-user-profiles"`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			body := fmt.Sprintf(`{"id":%q,%s}`, tc.id, tc.fields)
			p := decodeResponse[projectView](t, manage(t, s, http.MethodPost, "/api/projects", body, http.StatusCreated))
			if !p.Protected {
				t.Fatal("project should be protected")
			}
			direct := "/api/projects/" + tc.id + "/acl/agent"
			directory := "/v1/projects/" + tc.id + "/overrides"
			for _, fields := range []string{`"access":"read"`, `"access":"maintain"`, `"capture":true`, `"auto_process":true`} {
				requireCode(t, manage(t, s, http.MethodPut, direct, "{"+fields+"}", http.StatusForbidden), "project_protected")
				body := `{"agent_id":"agent","fields":{` + fields + `}}`
				requireCode(t, manage(t, s, http.MethodPut, directory, body, http.StatusForbidden), "project_protected")
			}
			manage(t, s, http.MethodPut, direct, `{"access":"none","capture":false,"auto_process":false}`, http.StatusOK)
			manage(t, s, http.MethodPut, directory, `{"agent_id":"agent","fields":{"access":"none"}}`, http.StatusOK)
			acl, err := store.EvaluateProjectACL(t.Context(), p.ID, "agent")
			must(t, err)
			if acl.Access != domain.AccessNone || acl.CanCapture || acl.CanAutoProcess || acl.CaptureScope != "default" {
				t.Fatalf("protected project ACL = %+v", acl)
			}
		})
	}
}

func TestListProjectsReturnsRealDefaultsAndAgentDefaultAccess(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "legacy-maintain", Kind: "gemini", Name: "Gemini App", DefaultAccess: domain.AccessMaintain}))
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "trae-cn", Kind: "trae_ide", Name: "TRAE CN", DefaultAccess: domain.AccessNone}))
	must(t, store.UpsertRegistryDefaults(ctx, domain.RegistryDefaults{
		Access:      domain.AccessMaintain,
		Capture:     true,
		AutoProcess: true,
		Revision:    5,
	}))

	type projectsPayload struct {
		Defaults struct {
			Access      domain.AccessLevel `json:"access"`
			Capture     bool               `json:"capture"`
			AutoProcess bool               `json:"auto_process"`
		} `json:"defaults"`
		Agents   []accessAgent `json:"agents"`
		Revision int           `json:"revision"`
	}
	got := decodeResponse[projectsPayload](t, manage(t, s, "GET", "/api/projects", "", 200))
	if got.Defaults.Access != domain.AccessMaintain || !got.Defaults.Capture || !got.Defaults.AutoProcess || got.Revision != 5 {
		t.Fatalf("GET /api/projects returned wrong defaults: %+v", got)
	}
	agentDefaults := map[string]domain.AccessLevel{}
	for _, a := range got.Agents {
		agentDefaults[a.ID] = a.DefaultAccess
	}
	if agentDefaults["legacy-maintain"] != domain.AccessMaintain {
		t.Fatalf("expected legacy-maintain default_access=maintain, got %+v", agentDefaults)
	}
	if agentDefaults["trae-cn"] != domain.AccessNone {
		t.Fatalf("expected trae-cn default_access=none, got %+v", agentDefaults)
	}
	if agentDefaults["agent"] != domain.AccessNone {
		t.Fatalf("expected connected agent default_access=none, got %+v", agentDefaults)
	}

	must(t, store.UpsertRegistryDefaults(ctx, domain.RegistryDefaults{
		Access:      domain.AccessRead,
		Capture:     false,
		AutoProcess: true,
		Revision:    6,
	}))
	gotRead := decodeResponse[projectsPayload](t, manage(t, s, "GET", "/v1/projects", "", 200))
	if gotRead.Defaults.Access != domain.AccessRead || gotRead.Defaults.Capture || !gotRead.Defaults.AutoProcess || gotRead.Revision != 6 {
		t.Fatalf("GET /v1/projects did not reflect updated defaults: %+v", gotRead)
	}
}

func TestKnowledgeWaterfallAndBody(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	base := time.Now().Add(-4 * time.Hour)
	seedDoc(t, store, "ds", "old", "knowledge", "rules", base, -10)
	seedDoc(t, store, "ds", "middle", "knowledge", "tips", base.Add(time.Hour), -20)
	seedDoc(t, store, "ds", "new", "knowledge", "rules", base.Add(2*time.Hour), -30)
	seedDoc(t, store, "foreign", "leak", "knowledge", "rules", base, -100)
	seedDoc(t, store, "ds", "raw", "raw_doc", "rules", base, -100)
	must(t, store.RecordRecallQueryStat(ctx, "automatic", 1, ""))
	_, err := store.RecordRecallEvent(ctx, domain.RecallEventInput{AgentID: "agent", EventID: "seen", Channel: "automatic",
		Hits: []domain.RecallHit{{DatasetID: "ds", DocumentID: "old"}}})
	must(t, err)
	path := "/api/projects/p/knowledge?limit=1"
	first := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", path, "", 200))
	if len(first.Items) != 1 || first.Items[0].DocID != "new" || !first.HasMore || first.HasPrev {
		t.Fatal(first)
	}
	next := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", path+"&cursor="+url.QueryEscape(first.NextCursor), "", 200))
	if len(next.Items) != 1 || next.Items[0].DocID != "middle" || !next.HasPrev {
		t.Fatal(next)
	}
	prev := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", path+"&direction=prev&cursor="+url.QueryEscape(next.PrevCursor), "", 200))
	if len(prev.Items) != 1 || prev.Items[0].DocID != "new" || prev.HasPrev {
		t.Fatal(prev)
	}
	manage(t, s, "GET", path+"&cursor="+first.NextCursor+"a", "", 400)
	manage(t, s, "GET", path+"&category=rules&cursor="+first.NextCursor, "", 400)
	manage(t, s, "GET", "/v1/projects/p/knowledge?cursor="+first.NextCursor, "", 400)
	recall := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/knowledge?sort=recall&limit=1", "", 200))
	if recall.Items[0].DocID != "old" || recall.Items[0].RecallCount != 1 {
		t.Fatal(recall)
	}
	category := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/v1/projects/p/knowledge?category=rules&anchor_doc_id=old", "", 200))
	if len(category.Items) != 1 || category.Items[0].DocID != "old" || !category.HasPrev {
		t.Fatal(category)
	}
	event := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/knowledge?recall_agent_id=agent&recall_event_id=seen", "", 200))
	if len(event.Items) != 1 || event.Items[0].DocID != "old" {
		t.Fatal(event)
	}
	for _, route := range []string{"/api/knowledge/ds/new", "/api/datasets/ds/documents/new", "/v1/datasets/ds/documents/new/body"} {
		got := decodeResponse[map[string]any](t, manage(t, s, "GET", route, "", 200))
		if got["content"] != "projector body" || got["document_id"] != "new" {
			t.Fatal(got)
		}
	}
	if len(fake.local) != 3 || fake.local[2].MaxBytes != 1<<20 || fake.local[2].Location != "owned://new" {
		t.Fatal(fake.local)
	}
	manage(t, s, "GET", "/api/knowledge/foreign/leak/body", "", 403)
	manage(t, s, "DELETE", "/api/knowledge/ds/new", "", 204)
	if countRows(t, store, "catalog_docs") != 4 {
		t.Fatal("catalog did not update after deleting document")
	}
}

func TestKnowledgeSameDayOrderMatchesOverviewTimestampOrder(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	day := "2026-11-28"
	dayKey := int64(-20261128)
	// Seed three same-day docs whose UUID order (01 < 09 < d3) is opposite to
	// their exact creation timestamp order (d3 newest, 09 middle, 01 oldest).
	seedSameDay := func(id string, ts time.Time, sortKey int64) {
		must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
			DatasetID:       "ds",
			DocID:           id,
			Kind:            "knowledge",
			IsKnowledge:     true,
			Category:        "code_change",
			DocLabel:        "label " + id,
			CreatedAtRaw:    domain.FormatUTCNS(ts),
			CreatedAtNS:     domain.FormatUTCNS(ts),
			EffectiveDate:   day,
			DayDescKey:      dayKey,
			SortTSDescKey:   sortKey,
			RawDataLocation: "owned://" + id,
		}))
	}
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	seedSameDay("01f66593-older", base, -base.UnixNano())
	seedSameDay("0910f9b2-middle", base.Add(2*time.Hour), -base.Add(2*time.Hour).UnixNano())
	seedSameDay("d3af674c-newest", base.Add(3*time.Hour), -base.Add(3*time.Hour).UnixNano())

	want := []string{"d3af674c-newest", "0910f9b2-middle", "01f66593-older"}
	extractIDs := func(items []catalogItem) []string {
		out := make([]string, 0, len(items))
		for _, it := range items {
			out = append(out, it.DocID)
		}
		return out
	}

	overviewResp := decodeResponse[struct {
		RecentItems []catalogItem `json:"recent_items"`
	}](t, manage(t, s, "GET", "/api/overview/bootstrap", "", 200))
	if got := extractIDs(overviewResp.RecentItems); !reflect.DeepEqual(got, want) {
		t.Fatalf("overview order = %v, want %v", got, want)
	}

	projResp := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?sort=date", "", 200))
	if got := extractIDs(projResp.Items); !reflect.DeepEqual(got, want) {
		t.Fatalf("project knowledge same-day order = %v, want %v", got, want)
	}

	dayResp := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/overview/day?day="+day, "", 200))
	if got := extractIDs(dayResp.Items); !reflect.DeepEqual(got, want) {
		t.Fatalf("overview day drawer same-day order = %v, want %v", got, want)
	}

	// Verify anchor & cursor pagination stay consistent within the same day.
	anchored := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?sort=date&anchor_doc_id=d3af674c-newest", "", 200))
	if len(anchored.Items) != 3 || anchored.Items[0].DocID != "d3af674c-newest" || anchored.HasPrev {
		t.Fatalf("newest same-day doc should anchor at head with has_prev=false: %+v", anchored)
	}
	anchoredMid := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?sort=date&anchor_doc_id=0910f9b2-middle", "", 200))
	if got := extractIDs(anchoredMid.Items); !reflect.DeepEqual(got, []string{"0910f9b2-middle", "01f66593-older"}) || !anchoredMid.HasPrev {
		t.Fatalf("middle same-day anchor mismatch: items=%v has_prev=%v", got, anchoredMid.HasPrev)
	}
	prevPage := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?sort=date&direction=prev&cursor="+url.QueryEscape(anchoredMid.PrevCursor), "", 200))
	if got := extractIDs(prevPage.Items); !reflect.DeepEqual(got, []string{"d3af674c-newest"}) || prevPage.HasPrev {
		t.Fatalf("prev cursor from middle same-day anchor = %v has_prev=%v", got, prevPage.HasPrev)
	}
}

func TestRawRecordsCommonAndSearch(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	now := time.Now()
	seedDoc(t, store, "ds", "knowledge", "knowledge", "tips", now, -10)
	seedDoc(t, store, "ds", "raw", "raw_doc", "", now, -20)
	seedDoc(t, store, "common", "common", "common", "preference", now, -30)
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "ds", SessionID: "match-session", UserID: "u", IsTopLevel: true, SortTSDescKey: -40}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "ds", SessionID: "child", UserID: "u", ParentSessionID: "match-session", SortTSDescKey: -50}))
	path := "/api/raw-records?limit=1"
	raw := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path, "", 200))
	if len(raw.Items) != 1 || raw.Items[0].Kind != "session" || !raw.HasMore {
		t.Fatal(raw)
	}
	second := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path+"&cursor="+raw.NextCursor, "", 200))
	if len(second.Items) != 1 || second.Items[0].DocID != "raw" || second.HasMore {
		t.Fatal(second)
	}
	children := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/v1/projects/p/raw-records/sessions/match-session/children", "", 200))
	if len(children.Items) != 1 || children.Items[0].SessionID != "child" {
		t.Fatal(children)
	}
	manage(t, s, "GET", "/v1/datasets/ds/sessions/child", "", 200)
	manage(t, s, "GET", "/api/datasets/unmanaged/sessions/child", "", 403)

	created := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/common", `{"common_category":"experience","label":"label","content":"hello"}`, 201))
	doc, _ := created["document_id"].(string)
	if doc == "" {
		t.Fatal(created)
	}
	detail := decodeResponse[map[string]any](t, manage(t, s, "GET", "/api/common/"+doc, "", 200))
	if detail["content"] != "hello" || detail["common_category"] != "experience" {
		t.Fatal(detail)
	}
	updated := decodeResponse[map[string]any](t, manage(t, s, "PATCH", "/api/common/"+doc, `{"content":"changed"}`, 200))
	id := updated["document_id"].(string)
	if id == doc || fake.deleted[doc] != "common" {
		t.Fatal(updated)
	}
	manage(t, s, "GET", "/api/common/"+doc, "", 404)
	common := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/v1/common/knowledge?common_category=experience", "", 200))
	if len(common.Items) != 1 || common.Items[0].DocID != id {
		t.Fatal(common)
	}
	manage(t, s, "DELETE", "/api/common/"+id, "", 204)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"maintain"}`, 400)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	fake.hits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "knowledge"}, {DatasetID: "private", DocumentID: "leak"}}
	out := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/search", `{"q":"match","filter":"all","semantic":true}`, 200))
	if len(out["items"].([]any)) != 4 || len(out["semantic_hits"].([]any)) != 1 {
		t.Fatal(out)
	}
	semantic := decodeResponse[map[string]any](t, manage(t, s, "GET", "/api/search?q=match&filter=raw&semantic=true", "", 200))
	if len(semantic["semantic_hits"].([]any)) != 0 {
		t.Fatal("raw search returned a knowledge hit")
	}
	filtered := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/search/metadata?q=match&filter=raw", "", 200))
	if len(filtered["items"].([]any)) != 2 {
		t.Fatal(filtered)
	}
	history := decodeResponse[struct {
		Searches []searchEntry `json:"recent_searches"`
		Items    []catalogItem `json:"recent_items"`
	}](
		t, manage(t, s, "GET", "/api/search/recent", "", 200))
	if len(history.Searches) != 1 || history.Searches[0].Filter != "all" || len(history.Items) != 2 {
		t.Fatal(history)
	}
	for _, table := range []string{"recall_events", "recall_doc_counts", "recall_query_stats"} {
		if countRows(t, store, table) != 0 {
			t.Fatal("user search changed", table)
		}
	}
}

func TestGraphAuthorization(t *testing.T) {
	s, _, fake := testServer(t, nil)
	graph := decodeResponse[engine.GraphPayload](t, manage(t, s, "GET", "/v1/graph?project_id=p&filter=topic", "", 200))
	if !graph.OK || len(graph.Nodes) != 1 || graph.Edges == nil || fake.graph[0].Filter != "topic" {
		t.Fatal(graph)
	}
	manage(t, s, "GET", "/api/graph?dataset_id=unmanaged", "", 403)
	manage(t, s, "GET", "/api/graph?project_id=p&dataset_id=common", "", 403)
}

func TestAgentConflictPreview(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".codex")
	must(t, os.Mkdir(profile, 0o700))
	must(t, os.WriteFile(filepath.Join(profile, "config.toml"), []byte(`
[mcp_servers.memlane-cognee]
command = "legacy"
[mcp_servers.custom-cognee]
command = "custom"
[mcp_servers.unrelated]
command = "ordinary"
`), 0o600))
	s, _, _ := testServer(t, func(c *Config) {
		c.DiscoveryOptions = agents.DiscoveryOptions{Home: home, Kinds: []string{"codex"}, AppDirs: []string{home},
			LookPath: func(string) (string, error) { return "", errors.New("not in test path") }}
	})
	listed := decodeResponse[map[string]any](t, manage(t, s, "GET", "/api/agents", "", 200))
	if len(listed["detected_hosts"].([]any)) != 1 || len(listed["registered_agents"].([]any)) != 1 {
		t.Fatal(listed)
	}
	for _, route := range []struct{ method, path, body string }{{"GET", "/api/agents/conflicts?kind=codex", ""}, {"POST", "/api/agents/conflicts", `{"kind":"codex"}`}} {
		w := manage(t, s, route.method, route.path, route.body, 200)
		out := decodeResponse[map[string]any](t, w)
		if len(out["managed_legacy"].([]any)) != 1 || len(out["third_party_conflicts"].([]any)) != 1 ||
			out["unrelated_count"] != float64(1) || out["blocked"] != true || strings.Contains(w.Body.String(), "api_key") {
			t.Fatal(out)
		}
	}
}

func TestCaptureFilterGatewayFlow(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	patchRequest := func(id, target, line string) string {
		return fmt.Sprintf(`{"project_id":"p","host":"traex","kind":"capture_trace","session_id":"session","message_id":%q,"content":{"origin_function":"apply_patch","method_params":{"command":%q}}}`,
			id, "*** Begin Patch\n*** Update File: "+target+"\n@@\n+"+line+"\n*** End Patch")
	}
	ok := agentRequest(t, s, "/ingest", patchRequest("ordinary", "foo.go", "obj.key = item.key"), 202)
	if ok["accepted"] != true || ok["status"] != "pending" {
		t.Fatal(ok)
	}
	const path, raw, secret = "certs/server.key", "body-stays-local", "sk-abcdefghijklmnopqrstuvwxyz01234"
	filtered := agentRequest(t, s, "/ingest", patchRequest("sensitive", path, raw), 200)
	if filtered["accepted"] != false || filtered["status"] != "filtered" || filtered["filtered"] != true ||
		filtered["filter_rule"] != "*.key" || filtered["filter_source"] != "apply_patch" || filtered["filter_category"] != "sensitive_path" {
		t.Fatal(filtered)
	}
	_, err := time.Parse(time.RFC3339Nano, fmt.Sprint(filtered["occurred_at"]))
	must(t, err)
	secretReply := agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":%q,"content":{"question":"q","answer":%q}}`, path, secret), 200)
	if secretReply["filter_rule"] != "api_token" || secretReply["filter_category"] != "secret_value" {
		t.Fatal(secretReply)
	}
	for _, denied := range []string{path, raw, secret} {
		if strings.Contains(fmt.Sprint(filtered, secretReply), denied) {
			t.Fatal("filter receipt disclosed private content")
		}
	}
	if countRows(t, store, "capture_messages") != 1 || countRows(t, store, "capture_messages") != 1 {
		t.Fatal("filtered records reached inbox or receipts")
	}
	if processed, err := s.inbox.ProcessOnce(ctx); err != nil || !processed {
		t.Fatalf("ordinary patch was not processed: %v, %v", processed, err)
	}
	if len(fake.ingest) != 1 {
		t.Fatal("ordinary patch never reached the engine")
	}
	ingested, err := json.Marshal(fake.ingest[0].Content)
	must(t, err)
	if !strings.Contains(string(ingested), "obj.key = item.key") {
		t.Fatal("ordinary patch did not reach the engine with body intact")
	}

	changed := decodeResponse[projectView](t, manage(t, s, "PUT", "/api/projects/p/auto-capture",
		`{"auto_capture":false,"actor":"system","reason":"maintenance"}`, 200))
	_, err = time.Parse(time.RFC3339Nano, changed.AutoCaptureUpdatedAt)
	must(t, err)
	if changed.AutoCapture || changed.AutoCaptureActor != "system" || changed.AutoCaptureReason != "maintenance" {
		t.Fatal(changed.projectSummary)
	}
	agentRequest(t, s, "/ingest", patchRequest("paused", path, raw), 403)
	manage(t, s, "PUT", "/api/projects/p/auto-capture", `{"auto_capture":true}`, 200)
	fake.ingestErr = errors.New("dial tcp: connection refused")
	agentRequest(t, s, "/ingest", patchRequest("failure", "foo.go", "item.key"), 202)
	if processed, err := s.inbox.ProcessOnce(ctx); err != nil || !processed {
		t.Fatalf("failed capture was not processed: %v, %v", processed, err)
	}
	for _, route := range []string{"/api/projects/p", "/api/projects", "/api/overview/bootstrap", "/api/runtime/monitor",
		"/api/projects/p/filtered-captures", "/v1/projects/p/filtered-captures"} {
		response := manage(t, s, "GET", route, "", 200).Body.String()
		for _, denied := range []string{path, raw, secret} {
			if strings.Contains(response, denied) {
				t.Fatalf("%s disclosed private content", route)
			}
		}
		if !strings.Contains(response, `"filtered_count":2`) || !strings.Contains(response, "TRAE CLI 补丁路径命中") ||
			!strings.Contains(response, fmt.Sprint(filtered["occurred_at"])) {
			t.Fatalf("%s omitted filter evidence: %s", route, response)
		}
	}
	project := decodeResponse[projectView](t, manage(t, s, "GET", "/api/projects/p", "", 200))
	if len(project.Inbox.RecentFailures) != 1 || project.LastErrorAt == "" {
		t.Fatal(project.Inbox)
	}
	failure := project.Inbox.RecentFailures[0]
	if failure.LastErrorAt != project.LastErrorAt || failure.ErrorCode != "engine_unavailable" || failure.Summary == "" || failure.NextAction == "" {
		t.Fatal(failure)
	}
	request(t, s, "GET", "/api/projects/p/filtered-captures", "", map[string]string{"X-Api-Key": testAgent}, 403)
	manage(t, s, "POST", "/api/projects/p/retry", "", 200)
	project = decodeResponse[projectView](t, manage(t, s, "GET", "/api/projects/p", "", 200))
	if project.LastErrorAt != "" || project.Inbox.Failed != 0 || project.FilteredCount != 2 {
		t.Fatal(project)
	}
}

type monitorTestEngine struct {
	engine.MemoryEngine
	err error
}

func (e *monitorTestEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{OK: e.err == nil}, e.err
}

type codeActivityTestEngine struct {
	*fakeEngine
	activity      map[string]engine.CodeActivitySnapshot
	activityErr   map[string]error
	pipelineRuns  []engine.PipelineRun
	ensured       engine.DatasetRecord
	ensureCalls   int
	ensureName    string
	indexResult   engine.CodeIndexResult
	indexCalls    []engine.CodeIndexRequest
	indexHook     func(engine.CodeIndexRequest)
	searchByScope func(engine.Scope) (engine.SearchResult, error)
}

func (e *codeActivityTestEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	if e.searchByScope != nil && len(req.Scopes) == 1 {
		return e.searchByScope(req.Scopes[0])
	}
	return e.fakeEngine.Search(ctx, req)
}

func (e *codeActivityTestEngine) EnsureDataset(_ context.Context, name string) (engine.DatasetRecord, error) {
	e.ensureCalls++
	e.ensureName = name
	if e.ensured.ID != "" {
		return e.ensured, nil
	}
	return engine.DatasetRecord{ID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", Name: name}, nil
}

func (e *codeActivityTestEngine) IndexCode(_ context.Context, req engine.CodeIndexRequest) (engine.CodeIndexResult, error) {
	e.indexCalls = append(e.indexCalls, req)
	if e.indexHook != nil {
		e.indexHook(req)
	}
	if e.indexResult.Status != "" {
		return e.indexResult, nil
	}
	return engine.CodeIndexResult{
		OK:             true,
		Status:         "completed",
		DatasetID:      req.DatasetID,
		PipelineRunID:  "run-code-1",
		ItemsProcessed: 5,
	}, nil
}

func (e *codeActivityTestEngine) ProjectCodeActivity(_ context.Context, datasetID string) (engine.CodeActivitySnapshot, error) {
	if err, ok := e.activityErr[datasetID]; ok {
		return engine.CodeActivitySnapshot{}, err
	}
	if snap, ok := e.activity[datasetID]; ok {
		return snap, nil
	}
	return engine.CodeActivitySnapshot{}, engine.ErrNotFound
}

func (e *codeActivityTestEngine) ListPipelineRuns(_ context.Context, q engine.PipelineRunsQuery) ([]engine.PipelineRun, error) {
	out := make([]engine.PipelineRun, 0)
	for _, r := range e.pipelineRuns {
		if q.DatasetID != "" && r.DatasetID != q.DatasetID {
			continue
		}
		if q.DatasetID == "" && q.AllowedDatasetIDs != nil {
			matched := false
			for _, allowed := range q.AllowedDatasetIDs {
				if allowed == r.DatasetID {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, r)
	}
	if q.Offset >= len(out) {
		return []engine.PipelineRun{}, nil
	}
	out = out[q.Offset:]
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func decodeRecMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	must(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestCodeActivityAndPipelineRunsRoutes(t *testing.T) {
	var eng *codeActivityTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &codeActivityTestEngine{
			fakeEngine:  cfg.Engine.(*fakeEngine),
			activity:    map[string]engine.CodeActivitySnapshot{},
			activityErr: map[string]error{},
			pipelineRuns: []engine.PipelineRun{
				{ID: "r1", PipelineRunID: "pr1", DatasetID: "ds", OperationName: "remember", Outcome: "succeeded"},
				{ID: "r2", PipelineRunID: "pr2", DatasetID: "unmanaged-ds", OperationName: "remember", Outcome: "succeeded"},
				{ID: "r3", PipelineRunID: "pr3", DatasetID: "common", OperationName: "cognify", Outcome: "succeeded"},
			},
		}
		cfg.Engine = eng
	})
	ctx := t.Context()
	repoDir := t.TempDir()
	resolvedRepoDir, err := filepath.EvalSymlinks(repoDir)
	must(t, err)
	symlinkAlias := filepath.Join(t.TempDir(), "sym-repo")
	must(t, os.Symlink(repoDir, symlinkAlias))
	p, err := store.GetProject(ctx, "p")
	must(t, err)
	p.Aliases = []string{repoDir, symlinkAlias}
	must(t, store.UpsertProject(ctx, p))

	// 1. code-activity before code dataset is configured -> 409 code_dataset_not_configured.
	for _, prefix := range []string{"/api", "/v1"} {
		out := decodeRecMap(t, manage(t, s, "GET", prefix+"/projects/p/code-activity", "", http.StatusConflict))
		if out["error"] != "code_dataset_not_configured" {
			t.Fatalf("%s code-activity error = %+v", prefix, out)
		}
	}

	// 2. POST code-dataset creates and persists CodeDatasetID + CodeConfigured=true;
	// second call preserves existing binding without calling EnsureDataset again.
	dsOut := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-dataset", "", http.StatusOK))
	codeDS := dsOut["id"].(string)
	if codeDS != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" || dsOut["name"] != "p-code" || dsOut["project_id"] != "p" {
		t.Fatalf("unexpected code-dataset response: %+v", dsOut)
	}
	eng.activity[codeDS] = engine.CodeActivitySnapshot{CodeDatasetID: codeDS}
	dsOut2 := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-dataset", "", http.StatusOK))
	if dsOut2["id"] != codeDS || eng.ensureCalls != 1 {
		t.Fatalf("second code-dataset should preserve existing binding: out=%+v calls=%d", dsOut2, eng.ensureCalls)
	}
	updated, err := store.GetProject(ctx, "p")
	must(t, err)
	if updated.CodeDatasetID != codeDS || !updated.CodeConfigured {
		t.Fatalf("project not persisted with code dataset: %+v", updated)
	}

	// 3. code-activity when dataset not yet in official store -> 404 code_dataset_not_found.
	delete(eng.activity, codeDS)
	notFoundOut := decodeRecMap(t, manage(t, s, "GET", "/v1/projects/p/code-activity", "", http.StatusNotFound))
	if notFoundOut["error"] != "code_dataset_not_found" {
		t.Fatalf("expected code_dataset_not_found, got %+v", notFoundOut)
	}

	// 4. code-activity returns exact contract when present (even with CodeEnabled=false),
	// while POST code-index rejects when CodeEnabled=false (409 code_indexing_disabled).
	eng.activity[codeDS] = engine.CodeActivitySnapshot{
		CodeDatasetID:    codeDS,
		DatasetCreatedAt: "2026-11-27T10:00:00Z",
		Active:           false,
		Status:           "DATASET_PROCESSING_COMPLETED",
		RunID:            "run-prev",
		LatestCreatedAt:  "2026-11-27T10:05:00Z",
	}
	actOut := decodeRecMap(t, manage(t, s, "GET", "/v1/projects/p/code-activity", "", http.StatusOK))
	if actOut["project_id"] != "p" || actOut["code_dataset_id"] != codeDS || actOut["active"] != false || actOut["run_id"] != "run-prev" {
		t.Fatalf("unexpected code-activity response: %+v", actOut)
	}
	disabledIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", `{}`, http.StatusConflict))
	if disabledIdx["error"] != "code_indexing_disabled" {
		t.Fatalf("expected code_indexing_disabled, got %+v", disabledIdx)
	}
	updated.CodeEnabled = true
	must(t, store.UpsertProject(ctx, updated))

	// 5. POST code-index rejects unregistered & symlink paths (403), succeeds with default alias (200),
	// rejects concurrent in-flight request (409), and rejects when active (409).
	deniedIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", `{"repo_path":"/etc/passwd"}`, http.StatusForbidden))
	if deniedIdx["error"] != "repo_path_not_allowed" {
		t.Fatalf("expected repo_path_not_allowed, got %+v", deniedIdx)
	}
	symBody, _ := json.Marshal(map[string]string{"repo_path": symlinkAlias})
	symIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", string(symBody), http.StatusForbidden))
	if symIdx["error"] != "repo_path_not_allowed" {
		t.Fatalf("expected symlink alias rejected with repo_path_not_allowed, got %+v", symIdx)
	}
	okIdx := decodeRecMap(t, manage(t, s, "POST", "/v1/projects/p/code-index", `{}`, http.StatusOK))
	if okIdx["status"] != "completed" || okIdx["dataset_id"] != codeDS || len(eng.indexCalls) != 1 || eng.indexCalls[0].RepoPath != resolvedRepoDir {
		t.Fatalf("unexpected code-index response: %+v calls=%+v", okIdx, eng.indexCalls)
	}

	// Concurrent re-entrancy guard returns 409 code_index_already_active,
	// AND stays held even if the original HTTP client disconnects early!
	started := make(chan struct{})
	release := make(chan struct{})
	eng.indexHook = func(engine.CodeIndexRequest) {
		close(started)
		<-release
	}
	reqCtx, cancelReq := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/projects/p/code-index", strings.NewReader(`{}`)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+testManagement)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
	}()
	<-started
	// Disconnect original client while engine IndexCode is still running.
	cancelReq()
	wg.Wait()
	// Retry must still see 409 code_index_already_active until engine finishes.
	dupIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", `{}`, http.StatusConflict))
	if dupIdx["error"] != "code_index_already_active" {
		t.Fatalf("post-disconnect retry code-index = %+v, want code_index_already_active", dupIdx)
	}
	close(release)
	// Wait briefly for detached goroutine to release in-flight lock.
	for i := 0; i < 50; i++ {
		s.codeIndexMu.Lock()
		_, busy := s.codeIndexInFlight[codeDS]
		s.codeIndexMu.Unlock()
		if !busy {
			break
		}
		os.Stat(repoDir)
	}
	eng.indexHook = nil

	// Parent directory replaced by a symlink pointing elsewhere must be rejected (403).
	parentBase := t.TempDir()
	realTarget := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(realTarget, "sub"), 0o700))
	parentLink := filepath.Join(parentBase, "parent-link")
	must(t, os.Symlink(realTarget, parentLink))
	escapedAlias := filepath.Join(parentLink, "sub")
	updated.Aliases = append(updated.Aliases, escapedAlias)
	must(t, store.UpsertProject(ctx, updated))
	escBody, _ := json.Marshal(map[string]string{"repo_path": escapedAlias})
	escIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", string(escBody), http.StatusForbidden))
	if escIdx["error"] != "repo_path_not_allowed" {
		t.Fatalf("parent-symlink alias = %+v, want 403 repo_path_not_allowed", escIdx)
	}

	eng.activity[codeDS] = engine.CodeActivitySnapshot{CodeDatasetID: codeDS, Active: true, Status: "running", RunID: "run-active"}
	activeIdx := decodeRecMap(t, manage(t, s, "POST", "/api/projects/p/code-index", `{}`, http.StatusConflict))
	if activeIdx["error"] != "code_index_already_active" {
		t.Fatalf("expected code_index_already_active, got %+v", activeIdx)
	}

	// 6. GET activity/pipeline-runs filters out unmanaged datasets and rejects unmanaged dataset_id.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/activity/pipeline-runs?limit=50&offset=0", nil)
	req.Header.Set("Authorization", "Bearer "+testManagement)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/activity/pipeline-runs = %d: %s", rec.Code, rec.Body.String())
	}
	var runs []engine.PipelineRun
	must(t, json.Unmarshal(rec.Body.Bytes(), &runs))
	if len(runs) != 2 {
		t.Fatalf("expected only 2 managed runs (excluding unmanaged-ds), got %+v", runs)
	}
	manage(t, s, "GET", "/v1/activity/pipeline-runs?dataset_id=unmanaged-ds", "", http.StatusForbidden)
}

func TestEnsurePreboundProjectCodeDataset(t *testing.T) {
	const codeDS = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	var eng *codeActivityTestEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &codeActivityTestEngine{
			fakeEngine: cfg.Engine.(*fakeEngine),
			ensured:    engine.DatasetRecord{ID: "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"},
		}
		cfg.Engine = eng
	})
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.CodeDatasetID = codeDS
	must(t, store.UpsertProject(ctx, project))

	const route = "/api/projects/p/code-dataset"
	mismatch := decodeRecMap(t, manage(t, s, "POST", route, "", http.StatusBadGateway))
	if mismatch["error"] != "engine_error" || eng.ensureCalls != 1 || eng.ensureName != codeDS {
		t.Fatalf("mismatched ensure = %+v, calls=%d name=%q", mismatch, eng.ensureCalls, eng.ensureName)
	}
	project, err = store.GetProject(ctx, "p")
	must(t, err)
	if project.CodeConfigured || project.CodeDatasetID != codeDS {
		t.Fatalf("project after mismatched ensure = %+v", project)
	}

	eng.ensured.ID = codeDS
	out := decodeRecMap(t, manage(t, s, "POST", route, "", http.StatusOK))
	if out["id"] != codeDS || out["name"] != "p-code" || eng.ensureCalls != 2 || eng.ensureName != codeDS {
		t.Fatalf("prebound ensure = %+v, calls=%d name=%q", out, eng.ensureCalls, eng.ensureName)
	}
	project, err = store.GetProject(ctx, "p")
	must(t, err)
	if !project.CodeConfigured || project.CodeDatasetID != codeDS {
		t.Fatalf("project after successful ensure = %+v", project)
	}
}

func TestRecallPartialAndSharedMCPAuthenticator(t *testing.T) {
	var eng *codeActivityTestEngine
	var mcpSrv *mcp.Server
	s, store, _ := testServer(t, func(cfg *Config) {
		eng = &codeActivityTestEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
		cfg.Engine = eng
		var err error
		mcpSrv, err = mcp.NewServer(mcp.Config{Store: cfg.Store, Engine: eng})
		must(t, err)
		cfg.MCPHandler = mcpSrv.Handler()
	})
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"read"}`, 200)

	// 1. Gateway injects shared authenticator into MCPHandler, so in-memory AgentTokens work on /mcp too.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("X-Api-Key", testAgent)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"agent_id":"agent"`) {
		t.Fatalf("MCP with shared gateway authenticator = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Hook /recall: project hits + common failure -> 200 with partial=true and scope_errors.
	eng.searchByScope = func(sc engine.Scope) (engine.SearchResult, error) {
		if sc.DatasetID == "common" {
			return engine.SearchResult{}, engine.ErrUnavailable
		}
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "ds", DocumentID: "doc-1", Snippet: "project hit"}}}, nil
	}
	out := agentRequest(t, s, "/recall", `{"project_id":"p","query":"check"}`, http.StatusOK)
	if out["partial"] != true {
		t.Fatalf("expected partial=true, got %+v", out)
	}
	scopeErrs, _ := out["scope_errors"].([]any)
	if len(scopeErrs) != 1 || scopeErrs[0].(map[string]any)["scope_kind"] != "common" {
		t.Fatalf("unexpected scope_errors: %+v", out["scope_errors"])
	}

	// 3. Hook /recall: new unprovisioned project + common hit -> 200 with partial=false and no scope_errors.
	eng.searchByScope = func(sc engine.Scope) (engine.SearchResult, error) {
		if sc.DatasetID == "ds" {
			return engine.SearchResult{}, errors.Join(engine.ErrDatasetNotProvisioned, engine.ErrNotFound)
		}
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "common", DocumentID: "c-1", Snippet: "common pref"}}}, nil
	}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","query":"check"}`, http.StatusOK)
	if out["partial"] != false || out["scope_errors"] != nil || len(out["hits"].([]any)) != 1 {
		t.Fatalf("unprovisioned project recall = %+v", out)
	}

	eng.searchByScope = func(engine.Scope) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{}}, nil
	}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","query":"empty"}`, http.StatusOK)
	if out["event_id"] != "" || len(out["hits"].([]any)) != 0 {
		t.Fatalf("empty recall changed its response: %+v", out)
	}
	var empties int
	must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM recall_events e WHERE NOT EXISTS
		(SELECT 1 FROM recall_hits h WHERE h.agent_id=e.agent_id AND h.event_id=e.event_id)`).Scan(&empties))
	if empties != 1 {
		t.Fatalf("successful empty recall persisted %d empty events", empties)
	}
	eng.searchByScope = func(engine.Scope) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "common", DocumentID: "c-1"}}}, nil
	}

	// 4. A query totals write failure must leave telemetry unchanged and /recall successful.
	_, err := store.DB().ExecContext(t.Context(), `CREATE TEMP TRIGGER fail_recall_stats BEFORE INSERT ON operations
		WHEN NEW.kind='recall_stats' BEGIN SELECT RAISE(ABORT,'test recall stats failure'); END;`)
	must(t, err)
	out = agentRequest(t, s, "/recall", `{"project_id":"p","query":"check"}`, http.StatusOK)
	if out["ok"] != true || len(out["hits"].([]any)) != 1 {
		t.Fatalf("telemetry failure should not block recall: %+v", out)
	}
	if out["event_id"] != "" {
		t.Fatalf("recall returned an ID for a rolled-back event: %v", out["event_id"])
	}
	if events := countRows(t, store, "recall_events"); events != 3 {
		t.Fatalf("failed telemetry left an event behind: %d total", events)
	}

	// 5. Conflicting / duplicate auth headers are rejected on both management and agentOnly endpoints.
	conflictMgmt := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	conflictMgmt.Header.Set("Authorization", "Bearer "+testManagement)
	conflictMgmt.Header.Set("X-Memlane-Management", "wrong-token")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, conflictMgmt)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("conflicting management headers = %d, want 401", rec.Code)
	}

	// Valid ManagementToken alongside conflicting or duplicate X-Api-Key must also be rejected (401).
	conflictMgmtAPIKey := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	conflictMgmtAPIKey.Header.Set("Authorization", "Bearer "+testManagement)
	conflictMgmtAPIKey.Header.Set("X-Api-Key", testAgent)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, conflictMgmtAPIKey)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("management token + conflicting X-Api-Key = %d, want 401", rec.Code)
	}
	dupMgmtAPIKey := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	dupMgmtAPIKey.Header.Set("Authorization", "Bearer "+testManagement)
	dupMgmtAPIKey.Header.Add("X-Api-Key", testManagement)
	dupMgmtAPIKey.Header.Add("X-Api-Key", testManagement)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, dupMgmtAPIKey)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("management token + duplicate X-Api-Key = %d, want 401", rec.Code)
	}

	conflictAgent := httptest.NewRequest(http.MethodPost, "/recall", strings.NewReader(`{"project_id":"p","query":"check"}`))
	conflictAgent.Header.Set("Content-Type", "application/json")
	conflictAgent.Header.Set("Authorization", "Bearer "+testAgent)
	conflictAgent.Header.Set("X-Api-Key", "other-token")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, conflictAgent)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("conflicting agent headers = %d, want 401", rec.Code)
	}

	// 6. MCP 403 preserves res.Code (agent_retired) in response body.
	retiredKey := filepath.Join(t.TempDir(), "retired.key")
	must(t, os.WriteFile(retiredKey, []byte("retired-mcp-token\n"), 0o600))
	must(t, store.UpsertAgent(t.Context(), domain.Agent{ID: "ret-mcp", Name: "RetiredMCP", KeyFile: retiredKey, RetiredAt: "2026-11-27T00:00:00Z"}))
	retReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	retReq.Header.Set("X-Api-Key", "retired-mcp-token")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, retReq)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "agent_retired") {
		t.Fatalf("MCP retired agent = %d %q, want 403 agent_retired", rec.Code, rec.Body.String())
	}
}

func TestOverviewSnapshotParityAndLatency(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	now := time.Now()
	day := now.Format(time.DateOnly)
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 800; i++ {
			kind, isKnowledge := "knowledge", true
			at := now
			if i > 600 {
				kind, isKnowledge = "raw_doc", false
			}
			if i <= 500 {
				at = now.Add(-2 * time.Hour)
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO catalog(record_kind,visible,dataset_id,doc_id,cognee_rowid,kind,is_knowledge,doc_label,
				created_at_ns,created_at_raw,effective_date,category,day_desc_key,sort_ts_desc_key)
				VALUES('document',1,'ds',?,?,?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("doc-%04d", i), i, kind, isKnowledge, "snap match",
				domain.FormatUTCNS(at), domain.FormatUTCNS(at), day, "tips", -i, -i)
			if err != nil {
				return err
			}
		}
		for i := 1; i <= 240; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO conversation(record_kind,dataset_id,session_id,is_top_level) VALUES('session','ds',?,1)`, fmt.Sprintf("session-%d", i)); err != nil {
				return err
			}
		}
		return nil
	}))
	seedDoc(t, store, "common", "general01", "common", "preference", now, -1000)
	seedDoc(t, store, "outside", "foreign", "knowledge", "tips", now, -2000)
	must(t, store.UpsertCatalogSyncState(ctx, domain.CatalogSyncState{DatasetID: "ds", CatalogVersion: "sync-version"}))
	for i := range 10 {
		_, err := store.RecordRecallEvent(ctx, domain.RecallEventInput{AgentID: "agent", EventID: fmt.Sprint("recall-", i), Channel: "automatic",
			Hits: []domain.RecallHit{{DatasetID: "ds", DocumentID: "doc-0600"}}})
		must(t, err)
		must(t, store.RecordRecallQueryStat(ctx, "automatic", 1, ""))
	}
	queued, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", AgentID: "agent",
		SessionID: "s", MessageID: "m", Kind: "capture_qa", PayloadJSON: `{}`})
	must(t, err)
	_, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.MarkInboxFailed(ctx, queued.ID, "pipeline rejected"))
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ProjectID: "p", DatasetID: "ds", AgentID: "agent",
		SessionID: "s", MessageID: "m2", Kind: "capture_qa", PayloadJSON: `{}`})
	must(t, err)
	_, _, err = store.EnqueueSessionFlushJob(ctx, "p", "ds", "pending-session")
	must(t, err)
	manage(t, s, "POST", "/api/search", `{"q":"snap","limit":2}`, 200)
	before := overviewTableCounts(t, store)
	var changesBefore, changesAfter int
	must(t, store.DB().QueryRow("SELECT total_changes()").Scan(&changesBefore))
	start := time.Now()
	response := manage(t, s, "GET", "/api/overview/bootstrap?days=10&recent_limit=4&recall_limit=3&search_limit=1", "", 200)
	d := time.Since(start)
	if d >= 150*time.Millisecond {
		t.Fatalf("bootstrap exceeded 150ms for seeded catalog: %s", d)
	}
	t.Logf("bootstrap for 802 documents and 240 sessions took %s", d)
	out := decodeResponse[overviewSnapshot](t, response)
	if out.LocalTZName == "" || out.TotalKnowledge != 601 || out.TotalRaw != 440 ||
		len(out.DayBuckets) != 1 || out.DayBuckets[0] != (dayBucket{day, 601}) || len(out.Projects) != 1 ||
		out.Common == nil || out.Common.KnowledgeCount != 1 || len(out.RecentItems) != 4 || out.RecentItems[1].DocID != "doc-0600" ||
		out.RecentItems[1].RecallCount != 10 {
		t.Fatal(out)
	}
	p := out.Projects[0]
	if p.CatalogVersion != "sync-version" || p.InboxPending != 1 || p.InboxFailed != 1 ||
		p.SessionCount != 240 || p.LastError != "pipeline rejected" || out.Inbox.Pending != 1 || out.Inbox.Failed != 1 {
		t.Fatal(p, out.Inbox)
	}
	if len(out.RecallEvents) != 3 || !out.RecallEventsMore || len(out.RecallStats) != 1 || out.RecallStats[0].TotalQueries != 10 ||
		len(out.Searches) != 1 || out.Searches[0].Query != "snap" {
		t.Fatal(out)
	}
	page := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/v1/overview/day?day="+day+"&limit=3", "", 200))
	if len(page.Items) != 3 || !page.HasMore {
		t.Fatal(page)
	}
	manage(t, s, "GET", "/api/overview/day?day=bad", "", 400)
	must(t, store.DB().QueryRow("SELECT total_changes()").Scan(&changesAfter))
	if after := overviewTableCounts(t, store); after != before || changesAfter != changesBefore {
		t.Fatal("GET changed the domain store", before, after)
	}
}

func overviewTableCounts(t *testing.T, store *domain.Store) [3]int {
	t.Helper()
	return [3]int{countRows(t, store, "capture_messages"), countRows(t, store, "recall_events"), countRows(t, store, "recall_query_stats")}
}

func TestOverviewImportedDailyShadow(t *testing.T) {
	daily := filepath.Join("..", "..", ".local", "daily")
	if info, err := os.Stat(daily); errors.Is(err, os.ErrNotExist) {
		t.Skip("legacy daily store is absent")
	} else if err != nil || !info.IsDir() {
		t.Fatalf("cannot inspect daily store directory: %v", err)
	}
	temp := t.TempDir()
	shadow := filepath.Join(temp, "legacy")
	must(t, os.Mkdir(shadow, 0o700))
	names := strings.Fields("project-registry.json generation.json generation-handoff-runtime.json user-profiles.json " +
		"tool-graph-control-jobs.json tool-graph-service-jobs.json tool-graph-trace-watermarks.json")
	for _, db := range strings.Fields("registry-sessions.sqlite3 lesson-provenance.sqlite3 knowledge-recall.sqlite3 " +
		"capture-receipts.sqlite3 session-drift.sqlite3") {
		names = append(names, db, db+"-wal", db+"-shm")
	}
	for _, name := range names {
		copyDailyFile(t, filepath.Join(daily, name), filepath.Join(shadow, name))
	}
	path := filepath.Join(temp, "shadow.sqlite3")
	report, err := domain.ImportLegacyDailyStore(shadow, path)
	must(t, err)
	if !report.InvariantsVerified {
		t.Fatal("shadow migration did not verify its invariants")
	}
	store, err := domain.OpenStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	s, err := NewServer(Config{Store: store, Engine: newFakeEngine(), ManagementToken: testManagement})
	must(t, err)
	before := overviewTableCounts(t, store)
	projects, err := store.ListProjects(context.Background())
	must(t, err)
	out := decodeResponse[overviewSnapshot](t, manage(t, s, "GET", "/api/overview/bootstrap?recent_limit=5", "", 200))
	if len(out.Projects) != len(projects) || overviewTableCounts(t, store) != before {
		t.Fatal("shadow overview differs from the imported registry")
	}
}

func copyDailyFile(t *testing.T, source, dest string) {
	t.Helper()
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	must(t, err)
	if !info.Mode().IsRegular() {
		t.Fatalf("daily source %s is not a regular file", filepath.Base(source))
	}
	in, err := os.Open(source)
	must(t, err)
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		must(t, errors.Join(err, in.Close()))
	}
	n, copyErr := io.Copy(out, in)
	after, statErr := in.Stat()
	must(t, errors.Join(copyErr, statErr, in.Close(), out.Close()))
	if n != info.Size() || !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
		t.Fatalf("daily source %s changed during read-only copy", filepath.Base(source))
	}
}

type captureSearchKindEngine struct {
	engine.MemoryEngine
	seenKinds  []string
	seenLimits []int
	hits       []engine.SearchHit
}

func (e *captureSearchKindEngine) Search(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	e.seenKinds = append(e.seenKinds, req.Filters.Kind)
	e.seenLimits = append(e.seenLimits, req.Limit)
	return engine.SearchResult{OK: true, Hits: e.hits}, nil
}

func TestSearchDoesNotForwardDesktopFilterAsEngineKind(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const ds = "aaaaaaaa-1111-2222-3333-444444444444"
	if err := store.UpsertProject(ctx, domain.Project{
		ID: "p1", Name: "P1", DatasetID: ds, Status: "verified",
	}); err != nil {
		t.Fatal(err)
	}
	now := domain.FormatUTCNS(time.Now().UTC())
	for _, doc := range []domain.CatalogDoc{
		{DatasetID: ds, DocID: "k-doc", Kind: "knowledge", DocName: "K", IsKnowledge: true, CreatedAtNS: now, CreatedAtRaw: now},
		{DatasetID: ds, DocID: "r-doc", Kind: "raw_doc", DocName: "R", IsKnowledge: false, CreatedAtNS: now, CreatedAtRaw: now},
	} {
		if err := store.UpsertCatalogDoc(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}

	eng := &captureSearchKindEngine{
		hits: []engine.SearchHit{
			{DatasetID: ds, DocumentID: "k-doc", Title: "K", Snippet: "knowledge snippet"},
			{DatasetID: ds, DocumentID: "r-doc", Title: "R", Snippet: "raw snippet"},
		},
	}
	s, err := NewServer(Config{Store: store, Engine: eng, ManagementToken: testManagement})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		filter   string
		wantDocs []string
	}{
		{"all", []string{"k-doc", "r-doc"}},
		{"knowledge", []string{"k-doc"}},
		{"raw", []string{"r-doc"}},
	}
	for _, tc := range cases {
		rec := manage(t, s, http.MethodPost, "/api/search", `{"q":"needle","filter":"`+tc.filter+`","semantic":true}`, http.StatusOK)
		out := decodeResponse[struct {
			OK           bool               `json:"ok"`
			SemanticHits []engine.SearchHit `json:"semantic_hits"`
		}](t, rec)
		if !out.OK || len(out.SemanticHits) != len(tc.wantDocs) {
			t.Fatalf("filter=%s: got hits=%+v want=%v", tc.filter, out.SemanticHits, tc.wantDocs)
		}
		for i, want := range tc.wantDocs {
			if out.SemanticHits[i].DocumentID != want {
				t.Fatalf("filter=%s hit[%d]=%q, want %q", tc.filter, i, out.SemanticHits[i].DocumentID, want)
			}
		}
	}
	for i, gotKind := range eng.seenKinds {
		if gotKind != "" {
			t.Fatalf("call %d forwarded non-empty engine filter kind %q; want empty string", i, gotKind)
		}
	}

	// Regression: filter=knowledge with limit=1 must not truncate before catalog classification
	// when a raw_doc precedes the matching knowledge doc in engine hits.
	eng.hits = []engine.SearchHit{
		{DatasetID: ds, DocumentID: "r-doc", Title: "R", Snippet: "raw first"},
		{DatasetID: ds, DocumentID: "k-doc", Title: "K", Snippet: "knowledge second"},
	}
	eng.seenLimits = nil
	rec := manage(t, s, http.MethodPost, "/api/search", `{"q":"needle","filter":"knowledge","limit":1,"semantic":true}`, http.StatusOK)
	out := decodeResponse[struct {
		OK           bool               `json:"ok"`
		SemanticHits []engine.SearchHit `json:"semantic_hits"`
	}](t, rec)
	if !out.OK || len(out.SemanticHits) != 1 || out.SemanticHits[0].DocumentID != "k-doc" {
		t.Fatalf("filter=knowledge limit=1 lost hit ranked after raw_doc: %+v", out.SemanticHits)
	}
	if len(eng.seenLimits) != 1 || eng.seenLimits[0] < 50 {
		t.Fatalf("expected oversampled engine limit >= 50 for filtered search, got %v", eng.seenLimits)
	}
}

type toolGraphTestEngine struct {
	fakeEngine
	mu          sync.Mutex
	previewRes  engine.ToolGraphPreviewResult
	previewErr  error
	previewReqs []engine.ToolGraphPreviewRequest
	extractGate chan struct{}
	extractDone chan engine.ExtractRequest
	graphRes    engine.GraphPayload
}

func (e *toolGraphTestEngine) PreviewToolGraph(_ context.Context, req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
	e.mu.Lock()
	e.previewReqs = append(e.previewReqs, req)
	res, err := e.previewRes, e.previewErr
	e.mu.Unlock()
	return res, err
}

func (e *toolGraphTestEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	if e.extractGate != nil {
		e.extractDone <- req
		select {
		case <-e.extractGate:
		case <-ctx.Done():
			return engine.ExtractResult{}, ctx.Err()
		}
	}
	res, err := e.fakeEngine.Extract(ctx, req)
	if e.extractDone != nil {
		select {
		case e.extractDone <- req:
		default:
		}
	}
	return res, err
}

func (e *toolGraphTestEngine) Graph(_ context.Context, req engine.GraphRequest) (engine.GraphPayload, error) {
	if e.graphRes.OK {
		return e.graphRes, nil
	}
	return e.fakeEngine.Graph(context.Background(), req)
}

func TestToolGraphSettingsPreviewStartCancelAndGraphColorMaps(t *testing.T) {
	ctx := context.Background()
	eng := &toolGraphTestEngine{
		previewRes: engine.ToolGraphPreviewResult{
			OK:           true,
			SessionCount: 2,
			ToolSteps:    7,
			Sessions: []engine.ToolGraphSessionPreview{
				{SessionID: "sess-a", Total: 4, Persisted: 0, Pending: 4},
				{SessionID: "sess-b", Total: 5, Persisted: 2, Pending: 3},
			},
		},
		extractDone: make(chan engine.ExtractRequest, 4),
		graphRes: engine.GraphPayload{
			OK: true,
			Nodes: []engine.GraphNode{
				{ID: "n1", Label: "Auth", Type: "Entity", Properties: map[string]any{"stage": "entity", "importance": 0.9}},
			},
			Edges:     []engine.GraphEdge{},
			ColorMaps: map[string]map[string]string{"node_set": {"auth": "#7C86E8"}},
		},
	}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Memlane", DatasetID: "ds-1", AutoCapture: true}))
	// Seed a session in catalog_sessions and a configured active generation profile.
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(record_kind,dataset_id,user_id,session_id,agent_id,status) VALUES('session','ds-1','','sess-a','codex','active'),('session','ds-1','','sess-b','codex','active')`)
	must(t, err)
	prof, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "prof-1", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-4o",
	})
	must(t, err)
	must(t, store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))
	s.freezeActiveDigest(prof.ProfileID, prof.Revision, "digest-tool-graph")

	// 1. /v1/graph forwards color_maps and node properties cleanly.
	graphResp := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/graph?project_id=p&dataset_id=ds-1", "", http.StatusOK))
	cm, _ := graphResp["color_maps"].(map[string]any)
	ns, _ := cm["node_set"].(map[string]any)
	if ns["auth"] != "#7C86E8" {
		t.Fatalf("expected color_maps.node_set.auth=#7C86E8, got %+v", graphResp)
	}

	// 2. /v1/projects includes global & project tool_graph settings (enabled for new stores).
	dir := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects", "", http.StatusOK))
	topTG, _ := dir["tool_graph"].(map[string]any)
	if topTG["global_enabled"] != true || topTG["effective"] != true || topTG["source"] != "global" {
		t.Fatalf("unexpected default global tool_graph: %+v", topTG)
	}
	rev := int(dir["revision"].(float64))

	// 3. PUT /v1/tool-graph/settings updates global setting & bumps revision; stale revision -> 409.
	manage(t, s, http.MethodPut, "/v1/tool-graph/settings", `{"expected_revision":999,"enabled":false}`, http.StatusConflict)
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":false}`, http.StatusOK))
	topTG = dir["tool_graph"].(map[string]any)
	if topTG["global_enabled"] != false || topTG["effective"] != false || int(dir["revision"].(float64)) <= rev {
		t.Fatalf("expected disabled global policy and new revision: %+v", dir)
	}
	rev = int(dir["revision"].(float64))

	// 4. PUT /v1/projects/p/tool-graph/settings overrides per project to true, then resets to null (follow global).
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/projects/p/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":true}`, http.StatusOK))
	projTG := dir["projects"].([]any)[0].(map[string]any)["tool_graph"].(map[string]any)
	if projTG["effective"] != true || projTG["source"] != "project" || projTG["override"] != true {
		t.Fatalf("expected project override=false, got %+v", projTG)
	}
	rev = int(dir["revision"].(float64))
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/projects/p/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":null}`, http.StatusOK))
	projTG = dir["projects"].([]any)[0].(map[string]any)["tool_graph"].(map[string]any)
	if projTG["effective"] != false || projTG["source"] != "global" || projTG["override"] != nil {
		t.Fatalf("expected project reset to global effective=true, got %+v", projTG)
	}

	// 5. GET /v1/projects/p/tool-graph/preview reads pending steps & issues review_token.
	prev := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/preview", "", http.StatusOK))
	token, _ := prev["review_token"].(string)
	if prev["session_count"] != float64(2) || prev["tool_steps"] != float64(7) || token == "" {
		t.Fatalf("unexpected tool-graph preview: %+v", prev)
	}

	// 6. POST /v1/projects/p/tool-graph rejects stale review_token (409) and starts valid job.
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-bad","review_token":"stale"}`, http.StatusConflict)
	started := decodeResponse[map[string]any](t, manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusOK))
	if started["operation_id"] != "op-1" || started["status"] != "running" {
		t.Fatalf("unexpected started job: %+v", started)
	}
	// Idempotent replay with same operation_id returns existing job.
	replay := decodeResponse[map[string]any](t, manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusOK))
	if replay["operation_id"] != "op-1" {
		t.Fatalf("unexpected idempotent replay: %+v", replay)
	}

	// Wait for background Extract(ModeToolGraph) to finish and check GET status == completed.
	select {
	case req := <-eng.extractDone:
		if req.Mode != engine.ExtractModeToolGraph || req.ExpectedModelDigest != "digest-tool-graph" || len(req.SessionIDs) != 2 {
			t.Fatalf("unexpected tool_graph extract request: %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool_graph Extract call")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/op-1", "", http.StatusOK))
		if st["status"] == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/op-1", "", http.StatusOK))
	if st["status"] != "completed" || st["session_count"] != float64(2) ||
		st["tool_steps"] != float64(7) || st["review_token"] != token {
		t.Fatalf("completed receipt lost its submitted scope: %+v", st)
	}

	// The original preview is still in memory. A new operation ID cannot reuse the completed scope.
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-stale","review_token":"`+token+`"}`, http.StatusConflict)

	_, err = store.GetToolGraphJob(ctx, toolGraphJobScopeControl, "op-stale")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale preview created a job: %v", err)
	}
	completedReplay := decodeResponse[map[string]any](t, manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusOK))
	if completedReplay["status"] != "completed" || completedReplay["tool_steps"] != float64(7) {
		t.Fatalf("original operation did not replay its completion: %+v", completedReplay)
	}

	// 7. Newly arrived evidence can be submitted after a fresh preview and cancelled.
	eng.previewRes = engine.ToolGraphPreviewResult{OK: true, SessionCount: 1, ToolSteps: 1,
		Sessions: []engine.ToolGraphSessionPreview{{SessionID: "sess-a", Total: 5, Persisted: 4, Pending: 1, Prefix: "new-trace"}}}
	eng.extractGate = make(chan struct{})
	prev2 := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/preview", "", http.StatusOK))
	tok2 := prev2["review_token"].(string)
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-cancel","review_token":"`+tok2+`"}`, http.StatusOK)
	select {
	case <-eng.extractDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for legacy extraction")
	}
	cancelled := decodeResponse[map[string]any](t, manage(t, s, http.MethodDelete, "/v1/projects/p/tool-graph/op-cancel", "", http.StatusOK))
	if cancelled["status"] != "stopping" || !strings.EqualFold(cancelled["operation_id"].(string), "op-cancel") {
		t.Fatalf("expected stopping job, got %+v", cancelled)
	}
	awaitToolGraphStatus(t, store, "op-cancel", "result_unknown")
	close(eng.extractGate)

	// A project ID reused for a different dataset cannot reuse either the old job or the old preview.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Rebound", DatasetID: "ds-2", AutoCapture: true}))
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusConflict)
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-rebound","review_token":"`+tok2+`"}`, http.StatusConflict)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

func TestToolGraphUnknownScopeRequiresProofOrIndependentSession(t *testing.T) {
	ctx := t.Context()
	old := engine.ToolGraphSessionPreview{SessionID: "same", Total: 1, Pending: 1, Prefix: "original-prefix"}
	tail := engine.ToolGraphSessionPreview{SessionID: "same", Total: 2, Pending: 2, Prefix: "different-prefix"}
	independent := engine.ToolGraphSessionPreview{SessionID: "other", Total: 1, Pending: 1, Prefix: "unrelated-prefix"}
	eng := &toolGraphTestEngine{
		extractDone: make(chan engine.ExtractRequest, 2),
		previewRes:  engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{tail, independent}},
	}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	for _, sid := range []string{"same", "other"} {
		must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "ds", UserID: "owner", SessionID: sid}))
	}
	payload, err := json.Marshal(toolGraphJobPayload{SessionIDs: []string{"same"}, Scope: []engine.ToolGraphSessionPreview{old}, ToolSteps: 1})
	must(t, err)
	unknown := domain.ToolGraphJob{Scope: toolGraphJobScopeControl, OperationID: "unknown", DatasetID: "ds",
		Status: "result_unknown", Signature: "old-token", PayloadJSON: string(payload), CreatedAt: "2026-11-29T00:00:00Z"}
	must(t, store.UpsertToolGraphJob(ctx, unknown))
	const path = "/v1/projects/p/tool-graph"
	s.toolGraph.previews = map[string]toolGraphPreviewPlan{"p": {
		ProjectID: "p", DatasetID: "ds", ReviewToken: "old-token", SessionIDs: []string{"same"},
		Scope: []engine.ToolGraphSessionPreview{old}, CreatedAt: time.Now(),
	}}
	manage(t, s, http.MethodPost, path, `{"operation_id":"force-unknown","review_token":"old-token"}`, 409)
	preview := decodeResponse[map[string]any](t, manage(t, s, "GET", path+"/preview", "", 200))
	if preview["independent_scope"] != true || preview["session_count"] != float64(1) || preview["tool_steps"] != float64(1) {
		t.Fatalf("a changed prefix allowed overlap or hid independent evidence: %+v", preview)
	}
	manage(t, s, "POST", path, `{"operation_id":"other-job","review_token":"`+preview["review_token"].(string)+`"}`, 200)
	select {
	case req := <-eng.extractDone:
		if !reflect.DeepEqual(req.SessionIDs, []string{"other"}) {
			t.Fatalf("unknown job scope was replayed: %v", req.SessionIDs)
		}
	case <-time.After(time.Second):
		t.Fatal("independent scope did not start")
	}
	unknown, err = store.GetToolGraphJob(ctx, toolGraphJobScopeControl, "unknown")
	must(t, err)
	if unknown.Status != "result_unknown" {
		t.Fatalf("unverified scope was reconciled: %+v", unknown)
	}

	// Only after a matching prefix is proven by the official watermark does the same-session tail become eligible.
	tail.Persisted, tail.Pending = 1, 1
	eng.previewRes = engine.ToolGraphPreviewResult{OK: true, Sessions: []engine.ToolGraphSessionPreview{tail},
		CoveredReviewed: []engine.ToolGraphSessionPreview{old}}
	preview = decodeResponse[map[string]any](t, manage(t, s, "GET", path+"/preview", "", 200))
	if preview["session_count"] != float64(1) || preview["tool_steps"] != float64(1) {
		t.Fatalf("verified new tail was not offered: %+v", preview)
	}
	unknown, err = store.GetToolGraphJob(ctx, toolGraphJobScopeControl, "unknown")
	must(t, err)
	if unknown.Status != "completed" {
		t.Fatalf("covered scope was not reconciled: %+v", unknown)
	}
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Rebound", DatasetID: "ds-2", AutoCapture: true}))
	manage(t, s, "POST", path, `{"operation_id":"unknown","review_token":"old-token"}`, 409)
}

func TestKnowledgeRecallCountFallbackAndExplicitZero(t *testing.T) {
	s, store, _ := testServer(t, nil)
	now := time.Now()
	seedDoc(t, store, "ds", "counts-fallback", "knowledge", "tips", now, -10)
	seedDoc(t, store, "ds", "counts-zero", "knowledge", "tips", now, -20)
	_, err := store.DB().Exec(`UPDATE catalog SET recall_count=CASE doc_id WHEN 'counts-fallback' THEN 3 ELSE 99 END,
		has_recall=(doc_id='counts-zero'),total_hits=0 WHERE record_kind='document' AND dataset_id='ds'`)
	must(t, err)

	assertCounts := func(items []catalogItem) {
		t.Helper()
		want := map[string]int{"counts-fallback": 3, "counts-zero": 0}
		for _, item := range items {
			if count, ok := want[item.DocID]; !ok || count != item.RecallCount {
				t.Fatalf("unexpected recall count for %s: %d", item.DocID, item.RecallCount)
			}
			delete(want, item.DocID)
		}
		if len(want) != 0 {
			t.Fatalf("missing items: %v", want)
		}
	}
	path := "/api/projects/p/knowledge?sort=recall&limit=1"
	first := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", path, "", 200))
	if len(first.Items) != 1 || first.Items[0].DocID != "counts-fallback" || !first.HasMore {
		t.Fatalf("first recall page: %+v", first)
	}
	next := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", path+"&cursor="+url.QueryEscape(first.NextCursor), "", 200))
	assertCounts(append(first.Items, next.Items...))

	assertCounts(decodeResponse[struct {
		Recent []catalogItem `json:"recent_items"`
	}](t, manage(t, s, "GET", "/api/overview/bootstrap", "", 200)).Recent)
	assertCounts(decodeResponse[struct {
		Items []catalogItem `json:"items"`
	}](t, manage(t, s, "GET", "/api/search?q=counts&filter=knowledge", "", 200)).Items)
	for id, want := range map[string]int{"counts-fallback": 3, "counts-zero": 0} {
		item := decodeResponse[catalogItem](t, manage(t, s, "GET", "/api/knowledge/ds/"+id, "", 200))
		if item.DocID != id || item.RecallCount != want {
			t.Fatalf("document %s: %+v", id, item)
		}
	}
}

func TestOverviewRecentRecallKeepsHitsAheadOfEmptyQueries(t *testing.T) {
	s, store, _ := testServer(t, nil)
	record := func(id, at string, hit bool) {
		t.Helper()
		in := domain.RecallEventInput{AgentID: "agent", EventID: id, Channel: "automatic", ReceivedAt: at}
		if hit {
			in.Hits = []domain.RecallHit{{DatasetID: "ds", DocumentID: "doc"}}
		}
		_, err := store.RecordRecallQuery(t.Context(), in)
		must(t, err)
	}
	record("first-hit", "2026-11-28T00:00:00Z", true)
	for i := range 4 {
		record(fmt.Sprintf("empty-%d", i), fmt.Sprintf("2026-11-29T00:00:0%dZ", i), false)
	}
	path := "/api/overview/bootstrap?recall_limit=1"
	read := func() overviewSnapshot {
		return decodeResponse[overviewSnapshot](t, manage(t, s, "GET", path, "", 200))
	}
	first := read()
	if len(first.RecallEvents) != 1 || first.RecallEvents[0].EventID != "first-hit" || first.RecallEventsMore ||
		len(first.RecallStats) != 1 || first.RecallStats[0].EmptyQueries != 4 {
		t.Fatalf("expected one displayable event and four counted empty queries: events=%+v more=%v stats=%+v",
			first.RecallEvents, first.RecallEventsMore, first.RecallStats)
	}

	record("newer-hit", "2026-11-30T00:00:00Z", true)
	next := read()
	if len(next.RecallEvents) != 1 || next.RecallEvents[0].EventID != "newer-hit" || !next.RecallEventsMore {
		t.Fatalf("expected a second displayable event beyond limit: events=%+v more=%v", next.RecallEvents, next.RecallEventsMore)
	}
}

func TestOverviewAndRecallEventsClassifyRawQAHits(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	const dataset = "12345678-9abc-4def-8123-123456789abc"
	const compact = "123456789abc4def8123123456789abc"
	const archive = `{"question":"private-prompt-marker","answer":"private-answer-marker","workspace":"/private/workspace-marker"}`
	must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: dataset, DocID: "rawqa:literal", Kind: "knowledge", IsKnowledge: true,
	}))
	must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: dataset, DocID: "rawqa:turn", Kind: "raw_doc",
	}))
	seed := func(id, ds, entry, session, message, user, kind, state, updated string) {
		t.Helper()
		_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
			(id,dataset_id,entry_id,session_id,message_id,user_id,agent_id,kind,archive_state,updated_at,payload_json)
			VALUES(?,?,?,?,?,?,'archive-agent',?,?,?,?)`, id, ds, entry, session, message, user, kind, state, updated, archive)
		must(t, err)
	}
	seed("best", dataset, "turn", "session", "message", "user", "capture_qa", "available", "2026-12-01")
	seed("legacy", compact, "turn", "legacy-session", "legacy-message", "user", "capture_qa", "legacy_missing", "2026-12-02")
	seed("tool", dataset, "turn", "tool-session", "tool-message", "user", "capture_tool", "available", "2026-12-02")
	seed("older", compact, "turn", "older-session", "older-message", "user", "capture_qa", "available", "2026-11-30")
	seed("foreign", "ds", "turn", "foreign-session", "foreign-message", "user", "capture_qa", "available", "2026-12-03")
	seed("literal", dataset, "literal", "literal-session", "literal-message", "user", "capture_qa", "available", "2026-12-02")
	seed("deleted", dataset, "gone", "deleted-session", "deleted-message", "user", "capture_qa", "deleted", "2026-12-02")
	seed("tombstoned", dataset, "purged", "purged-session", "retained-row", "user", "capture_qa", "available", "2026-12-01")
	seed("tombstone", compact, "", "purged-session", "", "user", "capture_qa", "deleted", "2026-12-02")
	seed("empty-session", dataset, "unbound", "", "unbound-message", "user", "capture_qa", "available", "2026-12-02")
	seed("legacy-only", dataset, "legacy-only", "legacy-only", "legacy-turn", "user", "capture_qa", "legacy_missing", "2026-12-02")
	seed("tool-only", dataset, "tool-only", "tool-only", "tool-turn", "user", "capture_tool", "available", "2026-12-02")
	seed("native-fallback", compact, "native-fallback", "native-session", "wrong-host-id", "", "capture_qa", "", "2026-12-02")
	seed("native-nested", compact, "native-nested", "native-session", "wrong-host-id", "user", "capture_qa", "", "2026-12-02")
	seed("native-object", compact, "native-object", "native-session", "wrong-host-id", "user", "capture_qa", "", "2026-12-02")
	seed("native-root", compact, "native-root", "native-session", "wrong-host-id", "user", "capture_qa", "", "2026-12-02")
	seed("native-missing", dataset, "native-missing", "no-catalog-session", "wrong-host-id", "user", "capture_qa", "", "2026-12-02")
	seed("native-hidden", dataset, "native-hidden", "hidden-session", "wrong-host-id", "user", "capture_qa", "", "2026-12-02")
	seed("hidden-archived", compact, "hidden-archived", "hidden-session", "legacy-turn", "different-user", "capture_qa", "legacy_missing", "2026-12-02")
	for _, session := range []string{"native-session", "hidden-session"} {
		must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
			DatasetID: dataset, SessionID: session, UserID: "user", AgentID: "archive-agent",
		}))
	}
	_, err := store.DB().ExecContext(ctx, `UPDATE conversation SET payload_json=CASE id
		WHEN 'native-fallback' THEN 'invalid legacy payload'
		WHEN 'native-nested' THEN '{"content":{"qa_id":"nested-qa","question":"private-prompt-marker"}}'
		WHEN 'native-root' THEN '{"qa_id":"root-qa"}'
		WHEN 'native-object' THEN '{"qa_id":{"question":"private-prompt-marker"}}' END
		WHERE id IN ('native-fallback','native-nested','native-root','native-object')`)
	must(t, err)
	var archiveID string
	must(t, store.DB().QueryRowContext(ctx, "SELECT CAST(message_row_id AS TEXT) FROM conversation WHERE id='best'").Scan(&archiveID))

	record := func(event string, docs ...string) {
		t.Helper()
		var hits []domain.RecallHit
		for _, doc := range docs {
			hits = append(hits, domain.RecallHit{DatasetID: compact, DocumentID: doc})
		}
		_, err := store.RecordRecallEvent(ctx, domain.RecallEventInput{AgentID: "agent", EventID: event, Channel: "automatic", Hits: hits})
		must(t, err)
	}
	record("qa-only", "rawqa:turn")
	record("mixed", "knowledge-doc", "rawqa:turn", "rawqa:literal", "rawqa:")
	unavailable := []string{"rawqa:gone", "rawqa:purged", "rawqa:missing", "rawqa:unbound",
		"rawqa:legacy-only", "rawqa:tool-only", "rawqa:native-missing", "rawqa:native-hidden"}
	record("unavailable", unavailable...)
	record("native", "rawqa:native-fallback", "rawqa:native-nested", "rawqa:native-root", "rawqa:native-object")
	qa := overviewRecallHit{DatasetID: compact, DocumentID: "rawqa:turn", Kind: "qa", SessionID: "session", MessageID: "message", UserID: "user", AgentID: "archive-agent", ArchiveID: archiveID}
	want := map[string]map[string]overviewRecallHit{
		"qa-only": {"rawqa:turn": qa},
		"mixed": {
			"knowledge-doc": {DatasetID: compact, DocumentID: "knowledge-doc", Kind: "knowledge"},
			"rawqa:literal": {DatasetID: compact, DocumentID: "rawqa:literal", Kind: "knowledge"},
			"rawqa:":        {DatasetID: compact, DocumentID: "rawqa:", Kind: "knowledge"},
			"rawqa:turn":    qa,
		},
		"unavailable": {},
		"native":      {},
	}
	for doc, id := range map[string]string{"rawqa:native-fallback": "native-fallback", "rawqa:native-nested": "nested-qa", "rawqa:native-root": "root-qa", "rawqa:native-object": "native-object"} {
		want["native"][doc] = overviewRecallHit{DatasetID: compact, DocumentID: doc, Kind: "qa",
			SessionID: "native-session", UserID: "user", AgentID: "archive-agent", MessageID: id}
	}
	for _, id := range unavailable {
		want["unavailable"][id] = overviewRecallHit{DatasetID: compact, DocumentID: id, Kind: "qa"}
	}
	for _, path := range []string{"/api/overview/bootstrap", "/v1/overview/bootstrap", "/v1/knowledge/recall-events"} {
		t.Run(path, func(t *testing.T) {
			response := manage(t, s, "GET", path, "", http.StatusOK)
			for _, secret := range []string{"private-prompt-marker", "private-answer-marker", "workspace-marker"} {
				if strings.Contains(response.Body.String(), secret) {
					t.Fatalf("recall response contains %q", secret)
				}
			}
			page := decodeResponse[struct {
				RecallEvents []overviewRecall `json:"recall_events"`
				Items        []overviewRecall `json:"items"`
			}](t, response)
			got := map[string]map[string]overviewRecallHit{}
			for _, event := range append(page.RecallEvents, page.Items...) {
				got[event.EventID] = map[string]overviewRecallHit{}
				for _, hit := range event.Hits {
					got[event.EventID][hit.DocumentID] = hit
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("recall hits = %#v, want %#v", got, want)
			}
		})
	}
}

func TestRecallNonArchivedQAKeepsCapturingUserAndAgent(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	for _, user := range []string{"u1", "u2"} {
		must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
			DatasetID: "ds", SessionID: "shared", UserID: user, AgentID: "agent-2",
		}))
	}
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
		(id,dataset_id,entry_id,session_id,message_id,user_id,agent_id,kind,archive_state,payload_json)
		VALUES ('turn-1','ds','turn-1','shared','host-1','u1','agent-1','capture_qa','','{"qa_id":"qa-1"}'),
		       ('turn-2','ds','turn-2','shared','host-2','u2','agent-2','capture_qa','','{"qa_id":"qa-2"}')`)
	must(t, err)
	_, err = store.RecordRecallEvent(ctx, domain.RecallEventInput{
		AgentID: "agent-1", EventID: "shared-session-recall", Channel: "automatic",
		Hits: []domain.RecallHit{{DatasetID: "ds", DocumentID: "rawqa:turn-1"}},
	})
	must(t, err)

	page := decodeResponse[struct {
		Items []overviewRecall `json:"items"`
	}](t, manage(t, s, http.MethodGet, "/v1/knowledge/recall-events", "", http.StatusOK))
	want := overviewRecallHit{DatasetID: "ds", DocumentID: "rawqa:turn-1", Kind: "qa",
		SessionID: "shared", MessageID: "qa-1", UserID: "u1", AgentID: "agent-1"}
	if len(page.Items) != 1 || !reflect.DeepEqual(page.Items[0].Hits, []overviewRecallHit{want}) {
		t.Fatalf("recall lost the first user's readable session: %+v, want %+v", page.Items, want)
	}
}

func TestKnowledgeRecallFilterMatchesDatasetAndDocumentUUIDSpellings(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	const dataset = "12345678-9abc-4def-8123-123456789abc"
	const datasetHit = "123456789abc4def8123123456789abc"
	const doc = "87654321-cba9-4fed-8123-987654321abc"
	const docHit = "87654321cba94fed8123987654321abc"
	must(t, store.UpsertProject(ctx, domain.Project{ID: "uuid-project", Name: "UUID", DatasetID: dataset}))
	seedDoc(t, store, dataset, doc, "knowledge", "rules", time.Now(), 0)
	seedDoc(t, store, dataset, "unrecalled", "knowledge", "rules", time.Now(), 0)
	_, err := store.RecordRecallEvent(ctx, domain.RecallEventInput{AgentID: "agent", EventID: "uuid", Channel: "explicit",
		Hits: []domain.RecallHit{{DatasetID: datasetHit, DocumentID: docHit}}})
	must(t, err)
	for _, route := range []string{"/api/knowledge", "/api/projects/uuid-project/knowledge"} {
		got := decodeResponse[struct {
			Items         []catalogItem `json:"items"`
			TotalFiltered int           `json:"total_filtered"`
		}](t, manage(t, s, "GET", route+"?recall_agent_id=agent&recall_event_id=uuid", "", 200))
		if got.TotalFiltered != 1 || len(got.Items) != 1 || got.Items[0].DocID != doc {
			t.Fatalf("%s recall filter returned %+v", route, got)
		}
	}
}
