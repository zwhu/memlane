package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"net/http"
	"net/http/httptest"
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
)

type step1EventRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w step1EventRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestStep1APIRouteCompleteness(t *testing.T) {
	probe := &controllableProbeEngine{
		fakeEngine: newFakeEngine(),
		probeFn: func(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
			<-ctx.Done()
			return engine.ProbeResult{}, ctx.Err()
		},
	}
	s, store, _ := testServer(t, probe.configure)

	t.Run("events", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/events", nil)
		req.Header.Set("Authorization", "Bearer "+testManagement)
		w := step1EventRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" ||
			!w.Flushed || !strings.Contains(w.Body.String(), "event: connected\n") {
			t.Fatalf("GET /api/events: status=%d headers=%v body=%s", w.Code, w.Header(), w.Body)
		}
	})

	t.Run("project and common overrides", func(t *testing.T) {
		type directory struct {
			Projects []projectView `json:"projects"`
			Common   projectView   `json:"common"`
		}
		const body = `{"agent_id":"agent","fields":{"access":"read"}}`
		project := manageJSON[directory](t, s, http.MethodPut, "/api/projects/p/overrides", body, http.StatusOK)
		if len(project.Projects) != 1 || project.Projects[0].ID != "p" {
			t.Fatalf("project override did not return the project directory: %+v", project)
		}
		access := project.Projects[0].Overrides["agent"].Access
		if access == nil || *access != domain.AccessRead {
			t.Fatalf("project directory missing read override: %+v", project.Projects[0].Overrides)
		}
		common := manageJSON[directory](t, s, http.MethodPut, "/api/projects/general/overrides", body, http.StatusOK)
		access = common.Common.Overrides["agent"].Access
		if common.Common.ID != "general" || access == nil || *access != domain.AccessRead {
			t.Fatalf("common directory missing read override: %+v", common.Common)
		}
	})

	t.Run("knowledge recalls", func(t *testing.T) {
		_, err := store.RecordRecallEvent(t.Context(), domain.RecallEventInput{
			AgentID: "agent", EventID: "step1-recall", Channel: "explicit",
			Hits: []domain.RecallHit{{DatasetID: "ds", DocumentID: "doc"}},
		})
		must(t, err)
		events := manageJSON[struct {
			Items []overviewRecall `json:"items"`
		}](t, s, http.MethodGet, "/api/knowledge/recall-events", "", http.StatusOK)
		if len(events.Items) != 1 || events.Items[0].EventID != "step1-recall" {
			t.Fatalf("unexpected recall events: %+v", events.Items)
		}
		type recallCount struct {
			DocumentID string `json:"document_id"`
			Count      int64  `json:"count"`
		}
		want := recallCount{DocumentID: "doc", Count: 1}
		const query = "?dataset_id=ds&document_id=doc"
		if got := manageJSON[recallCount](t, s, http.MethodGet, "/api/knowledge/recalls"+query, "", http.StatusOK); got != want {
			t.Fatalf("unexpected recall count: %+v", got)
		}
		counts := manageJSON[struct {
			Items []recallCount `json:"items"`
		}](t, s, http.MethodGet, "/api/knowledge/recall-counts"+query, "", http.StatusOK)
		if len(counts.Items) != 1 || counts.Items[0] != want {
			t.Fatalf("unexpected recall counts wrapper: %+v", counts)
		}
	})

	t.Run("generation", func(t *testing.T) {
		next, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
			ProfileID: "step1-next", Mode: "agent_bridge", BridgeKind: "codex", Model: "test-next",
		})
		must(t, err)
		draft, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
			ProfileID: "step1-draft", Mode: "agent_bridge", BridgeKind: "codex", Model: "test-draft",
		})
		must(t, err)
		selection := fmt.Sprintf(`"profile":{"id":%q,"revision":%d}`, next.ProfileID, next.Revision)
		const generation = "/api/generation"
		type selectionReceipt struct {
			Recorded bool `json:"recorded"`
			Result   struct {
				Next generationRef `json:"next"`
			} `json:"result"`
		}
		want := generationRef{ID: next.ProfileID, Revision: next.Revision}
		selected := manageJSON[selectionReceipt](t, s, http.MethodPut, generation+"/next", "{"+selection+`,"operation_id":"step1-select"}`, http.StatusOK)
		if selected.Result.Next != want {
			t.Fatalf("unexpected next selection receipt: %+v", selected)
		}
		recorded := manageJSON[selectionReceipt](t, s, http.MethodGet, generation+"/operations/step1-select", "", http.StatusOK)
		if !recorded.Recorded || recorded.Result.Next != want {
			t.Fatalf("unexpected generation operation receipt: %+v", recorded)
		}
		deleted := manageJSON[struct {
			Result struct {
				ID      string `json:"id"`
				Deleted bool   `json:"deleted"`
			} `json:"result"`
		}](t, s, http.MethodPost, generation+"/profiles/"+draft.ProfileID+"/delete",
			fmt.Sprintf(`{"operation_id":"step1-delete","profile_revision":%d}`, draft.Revision), http.StatusOK)
		if deleted.Result.ID != draft.ProfileID || !deleted.Result.Deleted {
			t.Fatalf("unexpected profile deletion receipt: %+v", deleted)
		}

		const validations = generation + "/validations"
		const validationID = "step1-validate"
		started := manageJSON[struct {
			OperationID string `json:"operation_id"`
		}](t, s, http.MethodPost, validations, "{"+selection+`,"operation_id":"step1-validate"}`, http.StatusAccepted)
		status := manageJSON[validationView](t, s, http.MethodGet, validations+"/"+validationID, "", http.StatusOK)
		if started.OperationID != validationID || status.Reference != want || status.Status != "running" {
			t.Fatalf("unexpected validation receipts: started=%+v status=%+v", started, status)
		}
		cancelled := manageJSON[testValidationCancellation](t, s, http.MethodDelete, validations+"/"+validationID, "", http.StatusOK)
		if cancelled.Result.OperationID != validationID || !cancelled.Result.LocalProcessExited {
			t.Fatalf("unexpected validation cancellation receipt: %+v", cancelled)
		}

		const handoffs = generation + "/handoffs"
		listed := manageJSON[map[string]any](t, s, http.MethodGet, handoffs, "", http.StatusOK)
		requireJSONFields(t, listed, map[string]any{"handoff": nil, "pending_sessions": float64(0), "running_sessions": float64(0)})
		type handoffEnvelope struct {
			Handoff struct {
				OperationID string        `json:"operation_id"`
				Status      string        `json:"status"`
				Reference   generationRef `json:"reference"`
			} `json:"handoff"`
		}
		applied := manageJSON[handoffEnvelope](t, s, http.MethodPost, handoffs, "{"+selection+`,"operation_id":"step1-handoff"}`, http.StatusOK)
		if applied.Handoff.OperationID != "step1-handoff" || applied.Handoff.Status != "applied" || applied.Handoff.Reference != want {
			t.Fatalf("unexpected handoff receipt: %+v", applied)
		}
		if got := manageJSON[handoffEnvelope](t, s, http.MethodGet, handoffs+"/step1-handoff", "", http.StatusOK); got != applied {
			t.Fatalf("handoff lookup returned %+v, want %+v", got, applied)
		}
	})
}

func TestHealthMonitorAndDelegates(t *testing.T) {
	delegate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"path": r.URL.Path})
	})
	s, _, _ := testServer(t, func(c *Config) {
		c.CompletionHandler, c.MCPHandler, c.ProfilesHandler = delegate, delegate, delegate
		c.DaemonStatus = func(context.Context) map[string]any { return map[string]any{"owner": "test-daemon"} }
	})
	for _, prefix := range []string{"/api", "/v1"} {
		health := manageJSON[map[string]any](t, s, "GET", prefix+"/health", "", 200)
		if health["ok"] != true || health["engine_ok"] != true || health["inbox"] == nil {
			t.Fatal(health)
		}
		caps := manageJSON[map[string]any](t, s, "GET", prefix+"/capabilities", "", 200)
		if caps["reading_contract"] != "catalog-cursor-v1" || len(caps["api_versions"].([]any)) != 2 {
			t.Fatal(caps)
		}
		monitor := manageJSON[map[string]any](t, s, "GET", prefix+"/runtime/monitor", "", 200)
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
	if got := manageJSON[projectView](t, s, "POST", "/api/projects", `{"name":"Generated"}`, 201); got.ProjectID == "" || !got.AutoCapture {
		t.Fatal(got)
	}
	requireCode(t, manage(t, s, "POST", "/api/projects", `{"name":"Malformed","aliases":["relative"]}`, 400), "invalid_argument")
	created := manageJSON[projectView](t, s, "POST", "/v1/projects", `{"project_id":"test","name":"Example","dataset_id":"example","aliases":["/work/example"],"auto_capture":false}`, 201)
	if created.ProjectID != "test" || created.AutoCapture || !reflect.DeepEqual(created.Aliases, []string{"/work/example"}) {
		t.Fatal(created)
	}
	requireCode(t, manage(t, s, "POST", "/api/projects", `{"id":"test","name":"Duplicate"}`, 409), "conflict")
	manage(t, s, "PUT", "/api/projects/test/name", `{"name":"Renamed"}`, 200)
	manage(t, s, "POST", "/v1/projects/test/aliases", `{"alias_path":"/work/other"}`, 200)
	manage(t, s, "PATCH", "/api/projects/test", `{"status":"ready","code_enabled":true}`, 501)
	manage(t, s, "PATCH", "/api/projects/test", `{"status":"ready"}`, 200)
	changed := manageJSON[projectView](t, s, "PUT", "/v1/projects/test/auto-capture", `{"auto_capture":true}`, 200)
	if changed.Name != "Renamed" || !changed.AutoCapture || changed.AutoCaptureVersion != 2 || changed.CodeEnabled || len(changed.Aliases) != 2 {
		t.Fatal(changed)
	}
	toggle := "/v1/projects/test/auto-capture"
	for _, body := range []string{`{"enabled":false}`, `{"auto_capture":false,"enabled":false}`} {
		got := manageJSON[projectView](t, s, "PUT", toggle, body, 200)
		if got.AutoCapture || got.AutoCaptureVersion != 3 {
			t.Fatal(got)
		}
	}
	requireCode(t, manage(t, s, "PUT", toggle, `{"auto_capture":true,"enabled":false}`, 400), "invalid_argument")
	withWorkspace := manageJSON[projectView](t, s, "POST", "/v1/projects/test/aliases", `{"workspace":"/work/workspace"}`, 200)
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
	a := manageJSON[agentView](t, s, "POST", "/v1/agents", `{"id":"new","kind":"pi","default_access":"maintain"}`, 201)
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

			maintainBoth := map[string]domain.AccessLevel{"agent": domain.AccessMaintain, "legacy": domain.AccessMaintain}
			noneBoth := map[string]domain.AccessLevel{"agent": domain.AccessNone, "legacy": domain.AccessNone}
			readAgent := map[string]domain.AccessLevel{"agent": domain.AccessRead, "legacy": domain.AccessNone}
			for _, tc := range []struct {
				id, fields string
				overrides  map[string]domain.AccessLevel
				legacy     domain.AccessLevel
				protected  bool
			}{
				{"default", `"name":"Default"`, maintainBoth, domain.AccessMaintain, false},
				{"null", `"name":"Null","agent_access":null`, maintainBoth, domain.AccessMaintain, false},
				{"subset", `"name":"Subset","agent_access":{"agent":"read"}`, readAgent, domain.AccessNone, false},
				{"empty", `"name":"Empty","agent_access":{}`, noneBoth, domain.AccessNone, false},
				{"reconnect", `"name":"Reconnect","dataset_id":"old-dataset"`, map[string]domain.AccessLevel{"agent": domain.AccessNone}, domain.AccessMaintain, false},
				{"reconnect-explicit", `"name":"Reconnect explicit","dataset_id":"other-dataset","agent_access":{"agent":"read","legacy":"none"}`, readAgent, domain.AccessNone, false},
				{"protected-name", `"name":"ml-user-profiles"`, noneBoth, domain.AccessNone, true},
				{"protected-dataset", `"name":"Profiles","dataset_id":"ml-user-profiles","agent_access":{"agent":"none"}`, noneBoth, domain.AccessNone, true},
			} {
				t.Run(tc.id, func(t *testing.T) {
					body := fmt.Sprintf(`{"id":%q,%s}`, tc.id, tc.fields)
					view := manageJSON[projectView](t, s, http.MethodPost, path, body, http.StatusCreated)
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
			subset := manageJSON[projectView](t, s, http.MethodGet, path+"/subset", "", http.StatusOK)
			agentAccess := subset.Overrides["agent"].Access
			if subset.Name != "Subset" || agentAccess == nil || *agentAccess != domain.AccessRead {
				t.Fatalf("duplicate creation changed existing project: %+v", subset)
			}

			agentPath := strings.TrimSuffix(path, "/projects") + "/agents"
			later := manageJSON[agentView](t, s, http.MethodPost, agentPath, `{"id":"later","kind":"pi","default_access":"maintain"}`, http.StatusCreated)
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
			p := manageJSON[projectView](t, s, http.MethodPost, "/api/projects", body, http.StatusCreated)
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
	got := manageJSON[projectsPayload](t, s, "GET", "/api/projects", "", 200)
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
	gotRead := manageJSON[projectsPayload](t, s, "GET", "/v1/projects", "", 200)
	if gotRead.Defaults.Access != domain.AccessRead || gotRead.Defaults.Capture || !gotRead.Defaults.AutoProcess || gotRead.Revision != 6 {
		t.Fatalf("GET /v1/projects did not reflect updated defaults: %+v", gotRead)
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
	raw := manageJSON[pageResult[rawItem]](t, s, "GET", path, "", 200)
	if len(raw.Items) != 1 || raw.Items[0].Kind != "session" || !raw.HasMore {
		t.Fatal(raw)
	}
	second := manageJSON[pageResult[rawItem]](t, s, "GET", path+"&cursor="+raw.NextCursor, "", 200)
	if len(second.Items) != 1 || second.Items[0].DocID != "raw" || second.HasMore {
		t.Fatal(second)
	}
	children := manageJSON[pageResult[rawItem]](t, s, "GET", "/v1/projects/p/raw-records/sessions/match-session/children", "", 200)
	if len(children.Items) != 1 || children.Items[0].SessionID != "child" {
		t.Fatal(children)
	}
	manage(t, s, "GET", "/v1/datasets/ds/sessions/child", "", 200)
	manage(t, s, "GET", "/api/datasets/unmanaged/sessions/child", "", 403)

	created := manageJSON[map[string]any](t, s, "POST", "/api/common", `{"common_category":"experience","label":"label","content":"hello"}`, 201)
	doc, _ := created["document_id"].(string)
	if doc == "" {
		t.Fatal(created)
	}
	detail := manageJSON[map[string]any](t, s, "GET", "/api/common/"+doc, "", 200)
	if detail["content"] != "hello" || detail["common_category"] != "experience" {
		t.Fatal(detail)
	}
	updated := manageJSON[map[string]any](t, s, "PATCH", "/api/common/"+doc, `{"content":"changed"}`, 200)
	id := updated["document_id"].(string)
	if id == doc || fake.deleted[doc] != "common" {
		t.Fatal(updated)
	}
	manage(t, s, "GET", "/api/common/"+doc, "", 404)
	common := manageJSON[pageResult[catalogItem]](t, s, "GET", "/v1/common/knowledge?common_category=experience", "", 200)
	if len(common.Items) != 1 || common.Items[0].DocID != id {
		t.Fatal(common)
	}
	put := manageJSON[catalogItem](t, s, "PUT", "/api/common/"+id, `{"title":"Renamed"}`, 200)
	detail = manageJSON[map[string]any](t, s, "GET", "/api/common/"+put.DocID, "", 200)
	if put.DocID == id || detail["title"] != "Renamed" || detail["content"] != "changed" || detail["common_category"] != "experience" {
		t.Fatalf("PUT lost existing values: %+v", detail)
	}
	manage(t, s, "DELETE", "/api/common/"+put.DocID, "", 204)
	manage(t, s, "GET", "/api/common/"+put.DocID, "", 404)
	manage(t, s, "PUT", "/api/common/acl/agent", `{"access":"maintain"}`, 400)
	for _, access := range []domain.AccessLevel{domain.AccessRead, domain.AccessNone} {
		manage(t, s, "PUT", "/api/common/acl/agent", fmt.Sprintf(`{"access":%q}`, access), 200)
		acl, err := store.EvaluateCommonACL(ctx, "agent")
		must(t, err)
		if acl.Access != access {
			t.Fatalf("common ACL = %s, want %s", acl.Access, access)
		}
	}

	fake.hits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "knowledge"}, {DatasetID: "private", DocumentID: "leak"}}
	out := manageJSON[map[string]any](t, s, "POST", "/api/search", `{"q":"match","filter":"all","semantic":true}`, 200)
	if len(out["items"].([]any)) != 4 || len(out["semantic_hits"].([]any)) != 1 {
		t.Fatal(out)
	}
	semantic := manageJSON[map[string]any](t, s, "GET", "/api/search?q=match&filter=raw&semantic=true", "", 200)
	if len(semantic["semantic_hits"].([]any)) != 0 {
		t.Fatal("raw search returned a knowledge hit")
	}
	filtered := manageJSON[map[string]any](t, s, "GET", "/v1/search/metadata?q=match&filter=raw", "", 200)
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
	for _, kind := range []string{"recall_event", "recall_count", "recall_stat"} {
		if countTestOperations(t, store, kind) != 0 {
			t.Fatal("user search changed", kind)
		}
	}
}

func TestGraphAuthorization(t *testing.T) {
	s, _, fake := testServer(t, nil)
	graph := manageJSON[engine.GraphPayload](t, s, "GET", "/v1/graph?project_id=p&filter=topic", "", 200)
	if !graph.OK || len(graph.Nodes) != 1 || graph.Edges == nil || fake.graph[0].Filter != "topic" {
		t.Fatal(graph)
	}
	manage(t, s, "GET", "/api/graph?dataset_id=unmanaged", "", 403)
	manage(t, s, "GET", "/api/graph?project_id=p&dataset_id=common", "", 403)
}

func TestCaptureFilterGatewayFlow(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)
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
	if countRows(t, store, "messages") != 1 {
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
	project := manageJSON[projectView](t, s, "GET", "/api/projects/p", "", 200)
	if len(project.Inbox.RecentFailures) != 1 || project.LastErrorAt == "" {
		t.Fatal(project.Inbox)
	}
	failure := project.Inbox.RecentFailures[0]
	if failure.LastErrorAt != project.LastErrorAt || failure.ErrorCode != "engine_unavailable" || failure.Summary == "" || failure.NextAction == "" {
		t.Fatal(failure)
	}
	request(t, s, "GET", "/api/projects/p/filtered-captures", "", map[string]string{"X-Api-Key": testAgent}, 403)
	manage(t, s, "POST", "/api/projects/p/retry", "", 200)
	project = manageJSON[projectView](t, s, "GET", "/api/projects/p", "", 200)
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
	searchByScope func(engine.Scope) (engine.SearchResult, error)
}

func (e *codeActivityTestEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	if e.searchByScope != nil && len(req.Scopes) == 1 {
		return e.searchByScope(req.Scopes[0])
	}
	return e.fakeEngine.Search(ctx, req)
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
	out := decodeTestJSON[map[string]any](t, rec.Body.Bytes())
	return out
}

func TestPipelineRunsRoutesFilterUnmanagedDatasets(t *testing.T) {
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
	p, err := store.GetProject(ctx, "p")
	must(t, err)
	p.Aliases = []string{repoDir}
	must(t, store.UpsertProject(ctx, p))

	// GET activity/pipeline-runs filters out unmanaged datasets and rejects unmanaged dataset_id.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/activity/pipeline-runs?limit=50&offset=0", nil)
	req.Header.Set("Authorization", "Bearer "+testManagement)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/activity/pipeline-runs = %d: %s", rec.Code, rec.Body.String())
	}
	runs := decodeTestJSON[[]engine.PipelineRun](t, rec.Body.Bytes())
	if len(runs) != 2 {
		t.Fatalf("expected only 2 managed runs (excluding unmanaged-ds), got %+v", runs)
	}
	manage(t, s, "GET", "/v1/activity/pipeline-runs?dataset_id=unmanaged-ds", "", http.StatusForbidden)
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
	grantTestProject(t, s, domain.AccessRead)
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
	must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM ops_records
		WHERE kind='recall_event' AND json_array_length(payload_json,'$.hits')=0`).Scan(&empties))
	if empties != 1 {
		t.Fatalf("successful empty recall persisted %d empty events", empties)
	}
	eng.searchByScope = func(engine.Scope) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "common", DocumentID: "c-1"}}}, nil
	}

	// 4. A query totals write failure must leave telemetry unchanged and /recall successful.
	_, err := store.DB().ExecContext(t.Context(), `CREATE TEMP TRIGGER fail_recall_stats BEFORE INSERT ON ops_records
		WHEN NEW.kind='recall_stat' BEGIN SELECT RAISE(ABORT,'test recall stats failure'); END;`)
	must(t, err)
	out = agentRequest(t, s, "/recall", `{"project_id":"p","query":"check"}`, http.StatusOK)
	if out["ok"] != true || len(out["hits"].([]any)) != 1 {
		t.Fatalf("telemetry failure should not block recall: %+v", out)
	}
	if out["event_id"] != "" {
		t.Fatalf("recall returned an ID for a rolled-back event: %v", out["event_id"])
	}
	if events := countTestOperations(t, store, "recall_event"); events != 3 {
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

func overviewTableCounts(t *testing.T, store *domain.Store) [3]int {
	t.Helper()
	var out [3]int
	must(t, store.Reader().QueryRow(`SELECT (SELECT count(*) FROM messages),
	  (SELECT count(*) FROM ops_records WHERE kind='recall_event'),(SELECT count(*) FROM ops_records WHERE kind='recall_stat')`).
		Scan(&out[0], &out[1], &out[2]))
	return out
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
	must(t, err)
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
		must(t, store.UpsertCatalogDoc(ctx, doc))
	}

	eng := &captureSearchKindEngine{
		hits: []engine.SearchHit{
			{DatasetID: ds, DocumentID: "k-doc", Title: "K", Snippet: "knowledge snippet"},
			{DatasetID: ds, DocumentID: "r-doc", Title: "R", Snippet: "raw snippet"},
		},
	}
	s, err := NewServer(Config{Store: store, Engine: eng, ManagementToken: testManagement})
	must(t, err)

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
	preview := manageJSON[map[string]any](t, s, "GET", path+"/preview", "", 200)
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
	preview = manageJSON[map[string]any](t, s, "GET", path+"/preview", "", 200)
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
		return manageJSON[overviewSnapshot](t, s, "GET", path, "", 200)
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
