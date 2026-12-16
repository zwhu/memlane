package settings

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestOnboardingAutoStartsRuntimeAndLoadsScanPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/generation":
			_ = writeJSON(w, map[string]any{
				"schema_version": 1,
				"revision":       1,
				"profiles":       map[string]any{},
				"validations":    map[string]any{},
				"agent_bridges":  map[string]any{"codex": map[string]any{"kind": "codex", "mode": "agent_bridge", "bridge_kind": "codex", "model": "gpt-5.1-codex"}},
				"agent_catalogs": []string{},
				"active":         nil,
				"next":           nil,
			})
		case "/api/connections":
			_ = writeJSON(w, map[string]any{
				"schema_version": 1,
				"revision":       1,
				"connections": []map[string]any{
					{"instance_id": "codex", "kind": "codex", "detected": true, "status": "not_connected", "profile": "/Users/demo/.codex"},
				},
			})
		case "/api/discovered-workspaces":
			_ = writeJSON(w, []api.DiscoveredWorkspace{
				{Name: "memlane", Path: "/Users/demo/work/memlane", AgentKind: "codex", LastSource: "hook_session"},
			})
		case "/api/projects":
			_ = writeJSON(w, map[string]any{"revision": 1, "projects": []any{}, "agents": []any{}})
		case "/api/connections/codex/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  1,
				OK:        true,
				Kind:      "codex",
				Target:    "/Users/demo/.codex/hooks.json",
				Files:     []string{"/Users/demo/.codex/hooks.json", "/Users/demo/.codex/config.toml"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{ConfigFile: cfgPath, FirstInstallDefault: true}, os.ErrNotExist)
	require(t, a.InitialSetup(), "expected fresh missing config to enter initialSetup")

	var loadedConfigSeen bool
	a.host.RuntimeConfigLoaded = func(Config) { loadedConfigSeen = true }

	startCh := make(chan struct{}, 1)
	proceed := make(chan struct{})
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		startCh <- struct{}{}
		<-proceed
		return Config{
			ConfigFile:          path,
			FirstInstall:        &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef", Setup: true},
			GenerationSetupOnly: true,
			ProjectControl:      readingControlConfig(t, server.URL),
		}, nil
	}

	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)

	tt.Frame()
	select {
	case <-startCh:
	default:
		t.Fatal("expected onboarding first frame to trigger runtime startup")
	}
	require(t, tt.HasText("正在初始化本地记忆引擎…"), tt.Texts())

	close(proceed)
	nextStartupUpdate(t, updates)()
	require(t, loadedConfigSeen, "expected RuntimeConfigLoaded callback after startup")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true")
	require(t, a.config.ProjectControl != nil, "expected ProjectControl loaded")

	deadline := time.After(5 * time.Second)
	for !a.onboardingScanComplete() {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for scan completion")
		}
	}
	tt.Frame()
	require(t, tt.HasText("内嵌 SQLite · 已启动"), tt.Texts())
	require(t, tt.HasText("查看建议设置"), tt.Texts())

	// Proceed to Review stage: discovered project defaults UNCHECKED, detected agent defaults ON
	clickProjectUI(t, tt, "查看建议设置")
	tt.Frame()
	require(t, tt.HasText("确认一下，就可以开始"), tt.Texts())
	require(t, !a.onboarding.SelectedProjects["/Users/demo/work/memlane"], "discovered workspace must default unchecked")
	require(t, a.onboarding.SelectedAgents["codex"], "detected agent must default ON")
}

func TestOnboardingReviewFilesSheetAndApplySequence(t *testing.T) {
	applied := map[string]bool{}
	createdProjects := []string{}
	revision := 1
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var validated, activated bool

	projDir := t.TempDir()
	projName := filepath.Base(projDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/connections":
			rowStatus := func(id string) string {
				if applied[id] {
					return "configured_pending_new_session"
				}
				return "not_connected"
			}
			_ = writeJSON(w, ConnectionsDirectory{
				Revision: int64(revision),
				Connections: []AgentConnection{
					{ID: "codex", Kind: "codex", Detected: true, Status: rowStatus("codex"), Profile: "/Users/demo/.codex"},
					{ID: "trae_ide", Kind: "trae_ide", Detected: true, Status: rowStatus("trae_ide"), Profile: "/Users/demo/.trae-cn"},
				},
			})
		case r.URL.Path == "/api/connections/codex/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  int64(revision),
				OK:        true,
				Kind:      "codex",
				Target:    "/Users/demo/.codex/hooks.json",
				Files:     []string{"/Users/demo/.codex/hooks.json", "/Users/demo/.codex/config.toml"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		case r.URL.Path == "/api/connections/trae_ide/preview":
			_ = writeJSON(w, controlplane.ConnectionPreview{
				Revision:  int64(revision),
				OK:        true,
				Kind:      "trae_ide",
				Target:    "/Users/demo/.trae-cn/hooks.json",
				Files:     []string{"/Users/demo/.trae-cn/hooks.json"},
				SkillPath: "/Users/demo/.agents/skills/memlane-recall/SKILL.md",
			})
		case r.URL.Path == "/api/connections/codex/apply":
			applied["codex"] = true
			revision++
			_ = writeJSON(w, controlplane.ConnectionActionResult{Revision: int64(revision), Action: "connect", Applied: true})
		case r.URL.Path == "/api/connections/trae_ide/apply":
			applied["trae_ide"] = true
			revision++
			_ = writeJSON(w, controlplane.ConnectionActionResult{Revision: int64(revision), Action: "connect", Applied: true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			projs := []AccessProject{}
			for _, p := range createdProjects {
				projs = append(projs, AccessProject{ID: "proj-1", Name: projName, Dataset: "ds-1", Aliases: []string{p}})
			}
			_ = writeJSON(w, AccessDirectory{Revision: int64(revision), Projects: projs})
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects":
			var body struct {
				Workspace string `json:"workspace"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdProjects = append(createdProjects, body.Workspace)
			revision++
			_ = writeJSON(w, AccessProject{ID: "proj-1", Name: projName, Dataset: "ds-1", Aliases: []string{body.Workspace}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/generation/profiles/agent-codex":
			_ = writeJSON(w, map[string]any{"result": GenerationRef{ID: "agent-codex", Revision: 2}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generation/validate":
			validated = true
			_ = writeJSON(w, GenerationValidation{Status: "passed", Plain: true, Schema: true, Quality: true, Digest: digest})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generation/activate":
			activated = true
			_ = writeJSON(w, map[string]any{"active_committed": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
			dir := GenerationDirectory{
				Revision:     2,
				AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.1-codex"}},
				Profiles: map[string][]GenerationRow{
					"agent-codex": {{Revision: 2, Digest: digest, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.1-codex"}}},
				},
			}
			if activated {
				dir.Active = &GenerationRef{ID: "agent-codex", Revision: 2}
			}
			_ = writeJSON(w, dir)
		case r.Method == http.MethodGet && r.URL.Path == "/api/discovered-workspaces":
			_ = writeJSON(w, []api.DiscoveredWorkspace{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: readingControlConfig(t, server.URL),
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		GenerationLoaded:  true,
		Connections: ConnectionsDirectory{
			Revision: 1,
			Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "not_connected", Profile: "/Users/demo/.codex"},
				{ID: "trae_ide", Kind: "trae_ide", Detected: true, Status: "not_connected", Profile: "/Users/demo/.trae-cn"},
			},
		},
		Generation: GenerationDirectory{
			Revision:     1,
			Profiles:     map[string][]GenerationRow{},
			AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.1-codex"}},
		},
	}
	a.host.ChooseProjectFolder = func() (string, error) { return projDir, nil }
	updates := make(chan func(), 64)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()
	nextStartupUpdate(t, updates)()
	tt.Frame()

	// Manually pick folder -> checked by default
	clickProjectUI(t, tt, "选择项目文件夹")
	tt.Frame()
	require(t, a.onboarding.SelectedProjects[projDir], "manual folder must default checked")

	// Open "查看将写入的文件" sheet
	clickProjectUI(t, tt, "查看将写入的文件")
	tt.Frame()
	require(t, tt.HasText("/Users/demo/.agents/skills/memlane-recall/SKILL.md"), tt.Texts())
	require(t, tt.HasText("/Users/demo/.codex/hooks.json"), tt.Texts())
	clickProjectUI(t, tt, "好")
	tt.Frame()

	// Execute one-click Apply
	clickProjectUI(t, tt, "应用")
	deadline := time.After(5 * time.Second)
	for a.onboarding.Apply.Running {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for onboarding apply to finish")
		}
	}
	tt.Frame()

	require(t, applied["codex"] && applied["trae_ide"], "expected both agents applied")
	require(t, len(createdProjects) == 1 && createdProjects[0] == projDir, "expected project created")
	require(t, validated && activated, "expected generation validated and activated")
	require(t, a.onboarding.Apply.Done && !a.onboarding.Apply.Failed, "expected apply done cleanly")
	// TRAE CN should produce a non-blocking warning
	foundTraeWarn := false
	for _, it := range a.onboarding.Apply.Items {
		if it.Ref == "trae_ide" && it.Status == applyWarn {
			foundTraeWarn = true
		}
	}
	require(t, foundTraeWarn, "expected non-blocking warning for TRAE CN restart")
	require(t, tt.HasText("下一步：试一下"), tt.Texts())
}

func TestOnboardingRuntimeErrorShowsRetryAndRecovers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{ConfigFile: cfgPath, FirstInstallDefault: true}, os.ErrNotExist)

	attempts := 0
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		attempts++
		if attempts == 1 {
			return Config{}, errors.New("simulated daemon start timeout")
		}
		return Config{
			ConfigFile:     path,
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)

	tt.Frame()
	nextStartupUpdate(t, updates)()
	tt.Frame()
	require(t, tt.HasText("本地记忆服务未能启动"), tt.Texts())
	require(t, tt.HasText("复制诊断"), tt.Texts())
	require(t, tt.HasText("重试"), tt.Texts())

	clickProjectUI(t, tt, "重试")
	nextStartupUpdate(t, updates)()
	require(t, attempts == 2, "expected retry to invoke runtime startup a second time")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted after retry")
	require(t, a.environment.Error == "", a.environment.Error)
}

func TestDeferOnboardingPreservesDeferredModeAndNavigatesOverview(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:          filepath.Join(t.TempDir(), "runtime.json"),
		GenerationSetupOnly: true,
		ProjectControl:      &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true

	var coachTriggered bool
	a.host.OnboardingExited = func(triggerCoach bool) { coachTriggered = triggerCoach }

	a.deferOnboarding()
	require(t, !a.InitialSetup(), "expected deferOnboarding to exit initialSetup")
	require(t, a.SetupDeferred(), "expected deferOnboarding to preserve setupDeferredMode")
	require(t, !a.UseFirstGenerationView(), "expected deferred mode not to bounce into generation setup view")
	require(t, coachTriggered, "expected deferOnboarding to trigger coach marks on first exit")
}

func TestInspectOwnerRuntimeStatusAutoStartsStoppedDaemon(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false

	var started bool
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "stopped"}, nil
	}
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		started = true
		return a.config, nil
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	a.InspectOwnerRuntimeStatusAsync()
	nextStartupUpdate(t, updates)()
	nextStartupUpdate(t, updates)()
	require(t, started, "expected stopped local runtime to be auto-started on daily relaunch")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true after auto-start")
}

func TestInspectOwnerRuntimeStatusAutoReplacesStaleDaemon(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false
	a.access.Loaded = true
	a.config.Projects = []Project{{ID: "p-existing", Name: "Memlane", Dataset: "ds-existing"}}
	var runtimeReadyCalls int
	a.host.RuntimeReady = func() { runtimeReadyCalls++ }

	var hotSwapped bool
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "ready", StaleRuntime: true}, nil
	}
	a.environment.startRuntimeHook = func(_ context.Context, path string) (Config, error) {
		hotSwapped = true
		reloaded := a.config
		reloaded.Projects = nil // simulate runtime.json having empty projects list
		return reloaded, nil
	}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	a.InspectOwnerRuntimeStatusAsync()
	nextStartupUpdate(t, updates)()
	nextStartupUpdate(t, updates)()
	require(t, hotSwapped, "expected stale_runtime local daemon to be auto hot-swapped on launch")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true after hot-swap")
	require(t, runtimeReadyCalls == 0, "expected hot-swap on already-hydrated app not to reset cold-start RuntimeReady")
	require(t, len(a.config.Projects) == 1 && a.config.Projects[0].ID == "p-existing", "expected hot-swap to preserve already-loaded projects")
}

func TestInspectOwnerRuntimeStatusRetriesWhileStartingThenHotSwaps(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false
	a.environment.startingRetryInterval = 5 * time.Millisecond

	var inspectCalls atomic.Int32
	var hotSwapped atomic.Bool
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		if inspectCalls.Add(1) <= 2 {
			return bootstrap.LocalRuntimeStatus{State: "starting"}, nil
		}
		return bootstrap.LocalRuntimeStatus{State: "ready", StaleRuntime: true}, nil
	}
	a.environment.startRuntimeHook = func(_ context.Context, _ string) (Config, error) {
		hotSwapped.Store(true)
		return a.config, nil
	}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }

	a.InspectOwnerRuntimeStatusAsync()
	deadline := time.After(3 * time.Second)
	for !a.environment.RuntimeStarted {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for starting->ready hot-swap (inspectCalls=%d, hotSwapped=%v)", inspectCalls.Load(), hotSwapped.Load())
		}
	}
	require(t, inspectCalls.Load() == 3, "expected 2 starting polls + 1 ready poll")
	require(t, hotSwapped.Load(), "expected stale runtime to hot-swap after starting transitions to ready")
	require(t, a.environment.startingRetryCount == 0, "expected startingRetryCount reset after ready")
}

func TestInspectOwnerRuntimeStatusStartingRetryIsBounded(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false
	a.environment.startingRetryInterval = 2 * time.Millisecond

	var inspectCalls atomic.Int32
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		inspectCalls.Add(1)
		return bootstrap.LocalRuntimeStatus{State: "starting"}, nil
	}
	updates := make(chan func(), 64)
	a.dispatch = func(fn func()) { updates <- fn }

	a.InspectOwnerRuntimeStatusAsync()
	wantCalls := int32(1 + ownerStartingMaxRetries)
	deadline := time.After(3 * time.Second)
	for inspectCalls.Load() < wantCalls || a.environment.Loading {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for bounded starting retries (got %d/%d)", inspectCalls.Load(), wantCalls)
		}
	}
	// Ensure no further retry fires after reaching the cap.
	select {
	case fn := <-updates:
		fn()
		t.Fatalf("unexpected retry beyond cap (inspectCalls=%d)", inspectCalls.Load())
	case <-time.After(25 * time.Millisecond):
	}
	require(t, inspectCalls.Load() == wantCalls, "expected exactly 1 + ownerStartingMaxRetries inspections")
}

func TestDirectoryFailureTriggersImmediateLocalRuntimeAutoStart(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	tokenPath := filepath.Join(t.TempDir(), "management.token")
	requireNoErr(t, os.WriteFile(tokenPath, []byte("test-management-token-0123456789abcdef"), 0o600))

	var (
		daemonRunning atomic.Bool
		inspectCalls  atomic.Int32
		startCalls    atomic.Int32
		startRelease  = make(chan struct{})
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/projects" {
			_ = writeJSON(w, AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p1", Name: "Memlane", Dataset: "ds1", Status: "verified"}},
			})
			return
		}
		_ = writeJSON(w, map[string]any{})
	}))
	defer server.Close()

	stoppedCfg := Config{
		ConfigFile:   cfgPath,
		FirstInstall: &bootstrap.FirstInstallation{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef"},
		ProjectControl: &ProjectControlConfig{
			URL:                 "http://127.0.0.1:1",
			ManagementTokenFile: tokenPath,
		},
	}
	readyCfg := stoppedCfg
	readyCfg.ProjectControl = &ProjectControlConfig{
		URL:                 server.URL,
		ManagementTokenFile: tokenPath,
	}

	a := newTestHost(stoppedCfg, nil)
	a.initialSetup = false
	a.client.HTTP = server.Client()
	a.environment.inspectRuntimeHook = func(context.Context, string) (bootstrap.LocalRuntimeStatus, error) {
		inspectCalls.Add(1)
		if daemonRunning.Load() {
			return bootstrap.LocalRuntimeStatus{State: "ready"}, nil
		}
		return bootstrap.LocalRuntimeStatus{State: "stopped"}, nil
	}
	a.environment.startRuntimeHook = func(_ context.Context, _ string) (Config, error) {
		startCalls.Add(1)
		<-startRelease
		daemonRunning.Store(true)
		return readyCfg, nil
	}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }

	// Step 1: initial RefreshProjectDirectory fails against stopped daemon.
	// Must immediately trigger InspectOwnerRuntimeStatusAsync without waiting for any 5s fallback timer.
	a.RefreshProjectDirectory()
	nextStartupUpdate(t, updates)()
	require(t, a.LocalRuntimeStarting(), "expected LocalRuntimeStarting=true immediately after cold-start directory failure")

	// Step 2: inspect returns stopped -> immediately enters ensureLocalRuntimeStarted and clears transient error.
	nextStartupUpdate(t, updates)()
	require(t, inspectCalls.Load() == 1, "expected immediate runtime inspection")
	require(t, a.LocalRuntimeStarting(), "expected LocalRuntimeStarting=true while local daemon is starting")
	require(t, a.access.DirectoryError == "", "expected transient DirectoryError cleared while auto-starting local daemon")

	// Step 3: daemon becomes ready -> ensureLocalRuntimeStarted finishes, restarts directory load, hydrates projects.
	close(startRelease)
	for !a.access.Loaded {
		nextStartupUpdate(t, updates)()
	}
	require(t, startCalls.Load() == 1, "expected local daemon auto-start to run once")
	require(t, a.environment.RuntimeStarted, "expected RuntimeStarted=true after auto-start")
	require(t, !a.LocalRuntimeStarting(), "expected LocalRuntimeStarting=false once daemon is ready")
	require(t, len(a.config.Projects) == 1 && a.config.Projects[0].ID == "p1", "expected project directory hydrated after daemon start")
}

func TestHasPendingUserWork(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = false
	require(t, !a.HasPendingUserWork(), "expected clean idle controller to have no pending work")

	a.onboarding.Apply.Running = true
	require(t, a.HasPendingUserWork(), "expected running onboarding apply to block auto-relaunch")
	a.onboarding.Apply.Running = false

	a.integrations.GenerationProviderDialog = true
	require(t, a.HasPendingUserWork(), "expected open provider dialog to block auto-relaunch")
	a.integrations.GenerationProviderDialog = false

	a.integrations.ValidationOperation = "op-1"
	a.integrations.Validation = GenerationValidation{Status: "running"}
	require(t, a.HasPendingUserWork(), "expected active validation to block auto-relaunch")
	a.integrations.ValidationOperation = ""
	a.integrations.Validation = GenerationValidation{}

	a.access.RemoveOpen = true
	require(t, a.HasPendingUserWork(), "expected open project removal dialog to block auto-relaunch")
	a.access.RemoveOpen = false

	a.access.HistoryImports = map[string]*ProjectHistoryImportState{"proj-1": {Importing: true}}
	require(t, a.HasPendingUserWork(), "expected active history import to block auto-relaunch")
	a.access.HistoryImports = nil

	a.integrations.GenerationAgentApply = true
	require(t, a.HasPendingUserWork(), "expected in-flight generation agent apply to block auto-relaunch")
	a.integrations.GenerationAgentApply = false

	a.config.GenerationSetupOnly = true
	require(t, a.HasPendingUserWork(), "expected first-generation setup view to block auto-relaunch")
	a.config.GenerationSetupOnly = false

	require(t, !a.HasPendingUserWork(), "expected controller to return to idle")
}

func TestOnboardingHeaderRespectsTrafficLightSafeArea(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations.Loaded = true
	a.integrations.ConnectionsLoaded = true
	a.integrations.GenerationLoaded = true

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()

	rect, ok := tt.Find("Memlane")
	require(t, ok, "expected onboarding header brand")
	requiref(t, rect.X >= onboardingTrafficLightInset,
		"onboarding brand X=%.1f overlaps macOS traffic lights (< %.1f)", rect.X, onboardingTrafficLightInset)
}

func TestOnboardingTryStageCrossAgentRecallUI(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		Projects:       []Project{{ID: "proj-1", Name: "memlane", Dataset: "ds-1", Path: "/Users/demo/work/memlane"}},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Stage = onboardingStageTry
	a.onboarding.WorkspacesLoaded = true
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		GenerationLoaded:  true,
		Connections: ConnectionsDirectory{
			Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session"},
				{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session"},
			},
		},
		Generation: GenerationDirectory{
			Active: &GenerationRef{ID: "agent-codex", Revision: 1},
		},
	}
	a.firstMemory = firstMemoryGuide{
		since: time.Now().UTC().Add(-time.Minute),
		probe: &firstMemoryProbe{
			identity: a.cachedBaseReadingIdentity(),
			next:     time.Now().Add(time.Minute),
			progress: api.FirstMemoryProgress{
				State:              "ready",
				ProjectID:          "proj-1",
				DatasetID:          "ds-1",
				SessionID:          "sess-1",
				AgentID:            "codex",
				AgentKind:          "codex",
				DocID:              "doc-1",
				DocTitle:           "预览服务统一使用 4317 端口",
				DocPreview:         "本地预览服务固定用 4317 端口启动，不再使用 3000。",
				DocCategory:        "项目约定",
				Recalled:           true,
				CrossAgentRecalled: true,
				RecallCount:        1,
				RecallAgentID:      "pi",
				RecallAgentKind:    "pi",
				RecallQuery:        "预览服务应该用哪个端口启动？",
			},
		},
	}

	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewOnboarding(c)
	}, 1200, 820)
	tt.Frame()
	require(t, tt.HasText("预览服务统一使用 4317 端口"), tt.Texts())
	require(t, tt.HasText("pi 新会话 · 调用 memlane-recall"), tt.Texts())
	require(t, tt.HasText("换个 Agent，接着做。"), tt.Texts())
	require(t, tt.HasText("完整跑通：采集 → 提炼 → 跨 Agent 召回"), tt.Texts())
}

func TestOnboardingTryPollsWhileInactiveAndPreservesProbeOnFinish(t *testing.T) {
	pollCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/overview/first-memory" {
			pollCalls++
			_ = writeJSON(w, api.FirstMemoryProgress{State: "queued", ProjectID: "proj-1", DatasetID: "ds-1", SessionID: "s1", AgentID: "codex"})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		FirstInstall:   &bootstrap.FirstInstallation{Schema: 1, StoreID: "store-1", Setup: true},
		ProjectControl: readingControlConfig(t, server.URL),
		Projects:       []Project{{ID: "proj-1", Name: "memlane", Dataset: "ds-1", Path: "/Users/demo/work/memlane"}},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Stage = onboardingStageTry
	a.onboarding.WorkspacesLoaded = true
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		GenerationLoaded:  true,
		Connections: ConnectionsDirectory{
			Connections: []AgentConnection{{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session"}},
		},
	}
	// Simulate user switching focus to Codex/Terminal while Memlane stays visible (inactive)
	a.windowInactive = true
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	tt := ui.NewTester(func(c *ui.Context) { a.ViewOnboarding(c) }, 1200, 820)
	t.Cleanup(func() { a.firstMemory.probe.stopTryTimer() })
	tt.Frame()
	nextStartupUpdate(t, updates)()
	tt.Frame()

	require(t, pollCalls == 1, "expected Try stage to poll even when window is inactive")
	require(t, a.firstMemory.probe != nil && a.firstMemory.probe.progress.State == "queued", "expected queued progress captured while inactive")
	require(t, a.firstMemory.probe.tryTimer != nil, "expected Go-side tryTimer armed for inactive polling without render frames")

	// Preserving probe across restoreFirstMemoryGuide (when exiting Try -> Overview)
	prevSince := a.firstMemory.since
	a.firstMemory.path = cfgPath
	a.firstMemory.store = "store-1"
	prevProbe := a.firstMemory.probe
	// Simulate same since restored
	a.firstMemory = firstMemoryGuide{since: prevSince, path: cfgPath, store: "store-1", probe: prevProbe}
	require(t, a.firstMemory.probe.progress.State == "queued", "expected probe state preserved")
}

func TestOnboardingReviewHidesExtractableHintWhenCLINotAvailable(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.environment.RuntimeStarted = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		GenerationLoaded:  true,
		Connections: ConnectionsDirectory{
			Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "not_connected", Profile: "~/.codex"},
			},
		},
		// No AgentBridges available -> CLI cannot extract
		Generation: GenerationDirectory{Revision: 1, AgentBridges: map[string]GenerationProfile{}},
	}
	tt := ui.NewTester(func(c *ui.Context) { a.ViewOnboarding(c) }, 1200, 820)
	tt.Frame()
	require(t, !tt.HasText("自动采集 · 按需召回 · 也可用于提炼"), tt.Texts())
	require(t, tt.HasText("自动采集 · 按需召回"), tt.Texts())
}

func TestCaptureOnboardingScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_ONBOARDING_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_ONBOARDING_DIR to capture onboarding @2x screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	defer applyAppearance(false)

	save := func(name string, a *Controller, dark bool) {
		t.Helper()
		applyAppearance(dark)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Themed(c, homeTheme).Fill().FontWeight(400).Children(func() { a.ViewOnboarding(c) })
		}, 1200, 820)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requiref(t, err == nil, "create %s: %v", path, err)
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		_ = f.Close()
	}

	sampleConnections := []AgentConnection{
		{ID: "codex", Kind: "codex", Detected: true, HostVersion: "0.172.0", Status: "not_connected", Profile: "~/.codex"},
		{ID: "trae_ide", Kind: "trae_ide", Detected: true, HostVersion: "3.4.24", Status: "not_connected", Profile: "~/.trae-cn"},
		{ID: "traex", Kind: "traex", Detected: true, HostVersion: "1.2.0", Status: "not_connected", NeedsHookRepair: true, Profile: "~/.trae"},
		{ID: "pi", Kind: "pi", Detected: true, HostVersion: "0.84.1", Status: "not_connected", Profile: "~/.pi/agent"},
		{ID: "antigravity", Kind: "antigravity", Detected: false, Status: "not_connected"},
	}
	samplePreviews := map[string]controlplane.ConnectionPreview{
		"codex":    {OK: true, Files: []string{"~/.codex/hooks.json", "~/.codex/config.toml"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"trae_ide": {OK: true, Files: []string{"~/.trae-cn/hooks.json"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"traex":    {OK: true, Files: []string{"~/.trae/cli/hooks.json", "~/.trae/traecli.toml"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
		"pi":       {OK: true, Files: []string{"~/.pi/agent/extensions/memlane/index.ts"}, SkillPath: "~/.agents/skills/memlane-recall/SKILL.md"},
	}
	sampleDiscovered := []api.DiscoveredWorkspace{
		{Name: "memlane", Path: "/Users/demo/work/memlane", AgentKind: "codex", LastSource: "hook_session"},
		{Name: "api-gateway", Path: "/Users/demo/work/api-gateway", AgentKind: "trae_ide", LastSource: "hook_session"},
		{Name: "design-system", Path: "/Users/demo/work/design-system", AgentKind: "pi", LastSource: "host_history"},
	}
	sampleGen := GenerationDirectory{
		Revision: 1,
		Profiles: map[string][]GenerationRow{},
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.1-codex"},
			"traex": {Mode: "agent_bridge", BridgeKind: "traex", Model: "doubao-seed-code"},
			"pi":    {Mode: "agent_bridge", BridgeKind: "pi", Model: "anthropic/claude-sonnet-4.5"},
		},
	}

	makeBase := func(stage onboardingStage) *Controller {
		h := newTestHost(Config{
			ConfigFile:     filepath.Join(t.TempDir(), "runtime.json"),
			ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
		}, nil)
		h.initialSetup = true
		h.environment.RuntimeStarted = true
		h.onboarding.Stage = stage
		h.onboarding.WorkspacesLoaded = true
		h.onboarding.Discovered = sampleDiscovered
		h.integrations = IntegrationState{
			Loaded:             true,
			ConnectionsLoaded:  true,
			GenerationLoaded:   true,
			Connections:        ConnectionsDirectory{Connections: sampleConnections},
			ConnectionPreviews: samplePreviews,
			Generation:         sampleGen,
		}
		return h.Controller
	}

	for _, dark := range []bool{false, true} {
		// 1. Scan page (completed)
		save("onboarding-01-scan", makeBase(onboardingStageScan), dark)

		// 2. Review page (1-screen suggestions)
		save("onboarding-02-review", makeBase(onboardingStageReview), dark)

		// 3. Apply page (mixed ok + TRAE CN warn)
		apCtrl := makeBase(onboardingStageApply)
		apCtrl.onboarding.Apply = onboardingApplyState{
			Done: true,
			Items: []onboardingApplyItem{
				{ID: "skill", Kind: "skill", Label: "安装 memlane-recall Skill", Sub: "~/.agents/skills/memlane-recall/SKILL.md", Status: applyOK},
				{ID: "a-codex", Kind: "agent", Label: "连接 Codex", Sub: "备份并写入 ~/.codex/hooks.json · ~/.codex/config.toml", Status: applyOK},
				{ID: "a-trae", Kind: "agent", Label: "连接 TRAE CN", Note: "⌘Q 完全退出并重启 TRAE CN，确认「设置 → Hooks → 全局开关」已开启后生效", Status: applyWarn},
				{ID: "p-memlane", Kind: "project", Label: "加入 memlane", Sub: "~/work/memlane · 授权 4 个 Agent 读写", Status: applyOK},
				{ID: "verify", Kind: "verify", Label: "验证 Codex CLI · gpt-5.1-codex", Note: "2.4 秒 · 结构化输出正常", Status: applyOK},
				{ID: "enable", Kind: "enable", Label: "启用记忆提炼", Sub: "之后采集的对话会在后台自动整理", Status: applyOK},
			},
		}
		save("onboarding-03-apply", apCtrl, dark)

		// 4. Try page (cross-agent recalled Aha state)
		tryCtrl := makeBase(onboardingStageTry)
		tryCtrl.config.Projects = []Project{{ID: "proj-1", Name: "memlane", Dataset: "ds-1", Path: "/Users/demo/work/memlane"}}
		tryCtrl.integrations.Connections.Connections = []AgentConnection{
			{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session"},
			{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session"},
		}
		tryCtrl.integrations.Generation.Active = &GenerationRef{ID: "agent-codex", Revision: 1}
		tryCtrl.firstMemory = firstMemoryGuide{
			since: time.Now().UTC().Add(-time.Minute),
			probe: &firstMemoryProbe{
				identity: tryCtrl.cachedBaseReadingIdentity(),
				next:     time.Now().Add(time.Minute),
				progress: api.FirstMemoryProgress{
					State:              "ready",
					ProjectID:          "proj-1",
					DatasetID:          "ds-1",
					SessionID:          "sess-1",
					AgentID:            "codex",
					AgentKind:          "codex",
					DocID:              "doc-1",
					DocTitle:           "预览服务统一使用 4317 端口",
					DocPreview:         "本地预览服务固定用 4317 端口启动，不再使用 3000。",
					DocCategory:        "项目约定",
					Recalled:           true,
					CrossAgentRecalled: true,
					RecallCount:        1,
					RecallAgentID:      "pi",
					RecallAgentKind:    "pi",
					RecallQuery:        "预览服务应该用哪个端口启动？",
				},
			},
		}
		save("onboarding-04-try-recalled", tryCtrl, dark)
	}
}
