package setupcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/agents"
)

func TestExternalSetupDiagnosesPrerequisitesAndReusesReadyService(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leaveFirstSetup()
	f.markCaptureHealthy()
	f.owner.State, f.owner.OwnerLocked = "stopped", false
	f.plan.Items[0].Observation.Status = bootstrap.Missing
	f.plan.Items[0].Observation.Reason = "原生运行资源未通过验证"
	for _, command := range []string{"doctor", "start"} {
		e := f.command(ExitNeedsReview, command, "--json")
		failIf(t, e.Daemon.State != "error" || e.Components.Complete || len(e.Components.Items) != 1 ||
			e.Components.Items[0].Status != "missing" || !slices.Contains(e.HumanSteps, f.plan.Items[0].Observation.Reason), "%s did not report its missing prerequisite: %+v", command, e)
	}
	f.plan.Items[0].Observation.Status = bootstrap.Available
	e := f.command(ExitActionRequired, "doctor", "--json")
	failIf(t, e.Daemon.State != "stopped" || !hasAction(e, "start", "--json"), "doctor did not distinguish stopped services from missing prerequisites: %+v", e)
	starts := 0
	f.r.StartLocalRuntimeFn = func(_ context.Context, config, executable string, _ fs.FS, _ bootstrap.EnvironmentOptions) error {
		starts++
		failIf(t, config != f.config || executable != f.r.Executable, "start abandoned the existing runtime configuration")
		f.owner.State, f.owner.OwnerLocked = "ready", true
		return nil
	}
	before := readTestFile(t, f.config)
	for _, command := range []string{"start", "doctor", "start"} {
		e := f.command(ExitOK, command, "--json")
		failIf(t, e.Daemon.State != "ready" || !e.Daemon.OwnerLocked || e.Daemon.OwnerFingerprint != f.owner.OwnerFingerprint, "%s did not confirm readiness: %+v", command, e)
	}
	failIf(t, starts != 1 || !bytes.Equal(before, readTestFile(t, f.config)) || f.writes != 0, "expected one launch and unchanged configuration and host connections, got starts=%d writes=%d", starts, f.writes)
}

func TestDoctorDistinguishesStartingFromUnhealthyService(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.owner = bootstrap.OwnerRuntimeStatus{State: "starting", OwnerLocked: true, OwnerPhase: "starting"}
	e := f.command(ExitInProgressOrBusy, "doctor", "--json")
	failIf(t, e.Daemon.State != "starting" || !hasAction(e, "doctor", "--json") || hasAction(e, "start", "--json"), "doctor did not offer read-only polling for the starting service: %+v", e)
	f.owner.State, f.owner.OwnerPhase = "ready", "ready"
	f.r.InspectLocalRuntimeFn = func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "error", Detail: "记忆引擎健康检查未通过"}, nil
	}
	for _, command := range []string{"doctor", "start"} {
		e = f.command(ExitNeedsReview, command, "--json")
		failIf(t, e.Daemon.State != "error" || !slices.Contains(e.HumanSteps, "记忆引擎健康检查未通过"), "%s did not report the unhealthy engine: %+v", command, e)
	}
}

func TestOfflineDoctorAvailableBridges(t *testing.T) {
	t.Parallel()
	gui := agents.DetectedHost{Kind: "trae_ide", Detected: true, Executable: "/Applications/Trae CN.app/Contents/MacOS/Electron"}
	codex := agents.DetectedHost{Kind: "codex", Detected: true, SupportsProcessingCLI: true, Executable: "/usr/local/bin/codex"}
	for _, tc := range []struct {
		name    string
		hosts   []agents.DetectedHost
		bridges []string
	}{
		{"processing CLI", []agents.DetectedHost{gui, codex, codex}, []string{"codex"}},
		{"GUI only", []agents.DetectedHost{gui}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.owner = bootstrap.OwnerRuntimeStatus{State: "stopped"}
			f.r.DetectAgentsFn = func(agents.DiscoveryOptions) []agents.DetectedHost { return tc.hosts }
			generation := f.command(ExitActionRequired, "doctor", "--json").Generation
			failIf(t, !slices.Equal(generation.AvailableBridges, tc.bridges) || len(generation.DetectedUnconfiguredCLIs) != 0, "available bridges: %v, want %v", generation.AvailableBridges, tc.bridges)
			missing := len(tc.bridges) == 0
			failIf(t, (len(generation.RecommendedProcessingCLIs) > 0) != missing ||
				(generation.MissingProcessingCLIHint != "") != missing, "unexpected processing CLI guidance: %+v", generation)
		})
	}
}

func TestOwnerRepairAndStop(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
	configBefore := readTestFile(t, f.config)
	preparations := 0
	f.r.PrepareRuntimeForUpgradeFn = func(_ context.Context, config, executable string, assets fs.FS, opts bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error) {
		preparations++
		failIf(t, opts.ProtectedStore != f.store || config != f.config || executable != f.r.Executable || assets == nil, "upgrade preparation target mismatch")
		return bootstrap.FirstRuntime{ConfigPath: f.config}, nil
	}
	var restartErr error
	calls := 0
	f.r.RestartStaleOwnerFn = func(_ context.Context, rt bootstrap.FirstRuntime, fingerprint string, _ fs.FS) error {
		calls++
		failIf(t, rt.ConfigPath != f.config || fingerprint != testFingerprint || preparations != calls, "restart did not bind reviewed owner")
		failIf(t, !bytes.Equal(configBefore, readTestFile(t, f.config)), "upgrade preparation changed runtime.json before restart")
		return restartErr
	}
	e := f.command(ExitActionRequired, "repair", "--json", "stale-daemon")
	failIf(t, e.Artifacts.OwnerFingerprint != testFingerprint, "stale daemon preview did not expose the owner fingerprint")
	args := []string{"repair", "stale-daemon", "--apply", "--owner-fingerprint"}
	f.command(ExitPreflightBlocked, append(slices.Clone(args), "changed")...)
	failIf(t, calls != 0, "stale fingerprint attempted a restart")
	for _, tc := range []struct {
		err  error
		code int
	}{{supervisor.ErrUpgradeLocked, ExitInProgressOrBusy},
		{supervisor.ErrOwnerFingerprintMismatch, ExitPreflightBlocked}, {nil, ExitOK}} {
		restartErr = tc.err
		f.command(tc.code, append(slices.Clone(args), testFingerprint)...)
	}
	f.owner.DeveloperCheckout = true
	f.command(ExitFatal, "repair", "stale-daemon")
	f.command(ExitFatal, "stop", "--apply", "--owner-fingerprint", testFingerprint)
	f.owner.DeveloperCheckout = false

	f.owner = bootstrap.OwnerRuntimeStatus{State: "stale_owner", HasReceipt: true}
	f.command(ExitActionRequired, "repair", "stale-owner")
	var recoverErr error
	f.r.RecoverStaleOwnerFn = func(_ context.Context, config string) (supervisor.RecoverResult, error) {
		failIf(t, config != f.config, "recovery config mismatch")
		return supervisor.RecoverResult{}, recoverErr
	}
	for _, tc := range []struct {
		err  error
		code int
	}{{supervisor.ErrOwnerLocked, ExitInProgressOrBusy},
		{supervisor.ErrRecoveryRefused, ExitNeedsReview}, {supervisor.ErrOwnerMismatch, ExitFatal}, {nil, ExitOK}} {
		recoverErr = tc.err
		f.command(tc.code, "repair", "stale-owner", "--apply")
	}

	f.owner = bootstrap.OwnerRuntimeStatus{State: "ready", OwnerLocked: true, OwnerPID: 99, OwnerStarted: "bound-start", OwnerFingerprint: testFingerprint}
	f.r.StopOwnerBoundFn = func(_ context.Context, opts supervisor.StopOwnerOptions, pid int, started string) error {
		failIf(t, opts.ConfigPath != f.config || opts.StoreRoot != f.store || opts.ExpectedFingerprint != testFingerprint || pid != 99 || started != "bound-start", "stop did not bind reviewed owner: %+v pid=%d started=%q", opts, pid, started)
		f.owner = bootstrap.OwnerRuntimeStatus{State: "stopped"}
		return nil
	}
	stop := []string{"stop", "--apply", "--owner-fingerprint"}
	f.command(ExitPreflightBlocked, append(slices.Clone(stop), "changed")...)
	f.command(ExitOK, append(slices.Clone(stop), testFingerprint)...)
	f.command(ExitOK, append(slices.Clone(stop), testFingerprint)...)
}

func TestMalformedFirstInstallIdentityRemainsReadOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	requireNoError(t, os.Remove(filepath.Join(f.store, "store-identity.json")))
	f.command(ExitOK, "doctor")
	f.command(ExitFatal, "start", "--json")
}

func hasAction(e Envelope, args ...string) bool {
	return slices.ContainsFunc(e.NextActions, func(action NextAction) bool { return slices.Equal(action.Args, args) })
}

func TestRepairStaleDaemonStagesNativeResourcesWithoutChangingConfig(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	for _, setup := range []bool{true, false} {
		name := "ready"
		if setup {
			name = "first_install_setup"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.assets = memlane.RuntimeAssets
			f.doc.First.Setup = setup
			f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
			f.writeConfig()
			before := readTestFile(t, f.config)
			python := filepath.Join(f.root, "test-python")
			probe := filepath.Join(f.root, "runtime-probe-called")
			writeFile(t, python, []byte("#!/bin/sh\n: > \"$(/usr/bin/dirname \"$0\")/runtime-probe-called\"\nexit 1\n"))
			requireNoError(t, os.Chmod(python, 0700))
			requireNoError(t, bootstrap.SaveSelections(bootstrap.EnvironmentOptions{Root: f.root}, f.config))
			matches, err := filepath.Glob(filepath.Join(f.root, "installation", "selection-*.json"))
			failIf(t, err != nil || len(matches) != 1, "selection file glob = %v, %v", matches, err)
			var selDoc map[string]any
			requireNoError(t, json.Unmarshal(readTestFile(t, matches[0]), &selDoc))
			selDoc["python"] = python
			selDoc["uv"] = "/legacy/uv"
			selBytes, err := json.MarshalIndent(selDoc, "", "  ")
			requireNoError(t, err)
			writeFile(t, matches[0], selBytes)
			restarted := false
			f.r.RestartStaleOwnerFn = func(_ context.Context, prepared bootstrap.FirstRuntime, fingerprint string, assets fs.FS) error {
				restarted = true
				hash, err := bootstrap.BundledRuntimeHash(assets)
				failIf(t, err != nil || prepared.StoreRoot != f.store || filepath.Base(prepared.Resources) != "runtime-"+hash || fingerprint != testFingerprint, "unexpected upgrade preparation: %+v, %q, %v", prepared, fingerprint, err)
				return nil
			}
			f.command(ExitOK, "repair", "stale-daemon", "--apply", "--owner-fingerprint", testFingerprint)
			failIf(t, !restarted, "repair did not request a native restart")
			if _, err := os.Stat(probe); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("upgrade preparation ran the legacy interpreter: %v", err)
			}
			failIf(t, !bytes.Equal(before, readTestFile(t, f.config)), "real upgrade preparation changed runtime.json")
		})
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	requireNoError(t, err)
	return data
}

func TestRepairRespectsRuntimePreparationLocks(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{supervisor.ErrUpgradeLocked, supervisor.ErrOwnerBusy, supervisor.ErrOwnerLocked} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
			f.r.PrepareRuntimeForUpgradeFn = func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error) {
				return bootstrap.FirstRuntime{}, cause
			}
			f.r.RestartStaleOwnerFn = func(context.Context, bootstrap.FirstRuntime, string, fs.FS) error {
				t.Fatal("attempted restart after lock contention")
				return nil
			}
			e := f.command(ExitInProgressOrBusy, "repair", "stale-daemon", "--apply", "--owner-fingerprint", testFingerprint)
			failIf(t, e.RetryAfterMS != 10000 || !hasBlocker(e, "owner_busy"), "missing lock retry advice: %+v", e)
		})
	}
}

func hasHostHookRepair(e Envelope, kind string) bool {
	return slices.ContainsFunc(e.Connections.Hosts, func(h hostSummary) bool { return h.Kind == kind && h.NeedsHookRepair })
}

func (f *fixture) assertHookRepairNeeded(kind string) {
	f.t.Helper()
	e := f.command(ExitActionRequired, "doctor")
	failIf(f.t, !hasBlocker(e, "hook_repair_required") || !hasHostHookRepair(e, kind) ||
		kind == agents.HostAntigravity && hasBlocker(e, "connection_config_unreadable"), "missing legacy repair guidance for %s: %+v", kind, e)
}

func (f *fixture) assertHookRepairComplete(kind string) {
	f.t.Helper()
	e := f.command(ExitOK, "doctor")
	failIf(f.t, hasBlocker(e, "hook_repair_required") || hasHostHookRepair(e, kind), "%s still needs hook repair: %+v", kind, e)
}

func TestOptionCHostConfiguration(t *testing.T) {
	for _, kind := range []string{agents.HostCodex, agents.HostTraeX, agents.HostPi, agents.HostTraeIDE, agents.HostAntigravity} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			profile := filepath.Join(f.base, "host-profile")
			f.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, ProfileDir: profile})
			f.handler = localConnectionResponses
			args := []string{"connect", "--agent", kind}
			var config string
			switch kind {
			case agents.HostCodex, agents.HostTraeX:
				file, canary := "config.toml", "raw-test-canary"
				original := "[mcp_servers.user]\nurl = \"http://localhost:9910\"\n"
				if kind == agents.HostCodex {
					original = "[mcp_servers.memlane-cognee]\ncommand = \"legacy helper\"\n" + original
				} else {
					file, canary = "traecli.toml", "raw-traex-canary"
					writeFile(t, filepath.Join(profile, "hooks.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo keep-legacy-traex"}]},{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/old/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18790' --key-file '/tmp/old.key'","_memlane_managed":"memlane-hook"}]}]}}`))
					writeFile(t, filepath.Join(profile, "cli", "hooks.json"), []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/opt/flux/flux-hook session-start"}]}]}}`))
				}
				config = filepath.Join(profile, file)
				conflicting := original + "[mcp_servers.third-party-cognee]\ncommand = \"external-cognee --token " + canary + "\"\n"
				writeFile(t, config, []byte(conflicting))
				f.command(ExitPreflightBlocked, append(slices.Clone(args), "--dry-run")...)
				out := f.rawCommand(ExitPreflightBlocked, []string{"doctor", "--json"})
				assertText(t, out.raw, []string{"third_party_cognee_conflict"}, []string{canary})
				failIf(t, string(readTestFile(t, config)) != conflicting, "%s third-party integration was changed", kind)
				writeFile(t, config, []byte(original))
				f.assertHookRepairNeeded(kind)
			case agents.HostTraeIDE:
				args = []string{"repair", "trae-hooks"}
				config = filepath.Join(profile, "hooks.json")
				writeFile(t, config, []byte(`{"version":1,"hooks":{"SessionStart":[{"hooks":[
					{"type":"command","command":"python3 -B '/synthetic/.trae/managed-marketplaces/trae_ide-0123456789abcdef01234567/0123456789abcdef0123/plugins/cognee/scripts/trae_ide_hook.py' SessionStart"},
					{"type":"command","command":"/opt/memlane-cognee/custom-review SessionStart"}
				]},{"hooks":[{"command":"keep-user-command"}]}]}}`))
			case agents.HostPi:
				config = filepath.Join(profile, "extensions", "memlane-cognee", "host-binding.json")
			case agents.HostAntigravity:
				config = filepath.Join(profile, "config.json")
				writeFile(t, filepath.Join(profile, "mcp_config.json"), nil)
				writeFile(t, filepath.Join(profile, "plugins", "memlane-cognee", "plugin.json"), []byte(`{"name":"memlane-cognee"}`))
				writeFile(t, config, []byte(`{"plugins":{"memlane-cognee":{"enabled":true},"swarm":{"enabled":true}}}`))
				thirdPartyDir := filepath.Join(profile, "plugins", "third-party-cognee")
				writeFile(t, filepath.Join(thirdPartyDir, "plugin.json"), []byte(`{"name":"third-party-cognee"}`))
				f.command(ExitPreflightBlocked, append(slices.Clone(args), "--dry-run")...)
				requireNoError(t, os.RemoveAll(thirdPartyDir))
				f.assertHookRepairNeeded(kind)
			}
			preview := f.command(ExitActionRequired, append(slices.Clone(args), "--dry-run")...)
			failIf(t, len(preview.Artifacts.ReviewedSHA) != 64 || f.writes != 0, "dry-run did not return a digest or issued a write")
			// Both user commands survive, including the custom script inside the old namespace.
			failIf(t, kind == agents.HostTraeIDE && (preview.Artifacts.HookRepair == nil || preview.Artifacts.HookRepair.PreservedThirdPartyGroups != 2), "repair did not account for the user hook")
			keyDir := filepath.Join(f.store, "agent-keys")
			f.command(ExitPreflightBlocked, append(slices.Clone(args), "--apply", "--reviewed-sha", strings.Repeat("0", 64))...)
			if _, err := os.Stat(keyDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preview or mismatched apply created key directory: %v", err)
			}
			f.command(ExitHumanRequired, append(slices.Clone(args), "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA)...)
			keys, err := os.ReadDir(keyDir)
			failIf(t, err != nil || len(keys) != 1, "managed agent key missing: %v", err)
			if info, err := keys[0].Info(); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("managed agent key mode: %v, %v", info, err)
			}
			raw := readTestFile(t, config)
			switch kind {
			case agents.HostCodex, agents.HostTraeX:
				required := []string{`"mcp"`, `"--host"`, "mcp_servers.user"}
				forbidden := []string{`"--key-file"`}
				if kind == agents.HostCodex {
					assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{" hook codex "}, nil)
					forbidden = append(forbidden, "bearer_token_file", "memlane-cognee")
				} else {
					assertText(t, string(readTestFile(t, filepath.Join(profile, "cli", "hooks.json"))), []string{" hook traex ", "/opt/flux/flux-hook session-start"}, nil)
					assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{"echo keep-legacy-traex"}, []string{"memlane-hook", " hook traex "})
				}
				assertText(t, string(raw), required, forbidden)
				if kind == agents.HostTraeX {
					f.assertHookRepairComplete(kind)
				}
			case agents.HostTraeIDE:
				assertText(t, string(raw), []string{" hook trae-ide ", "keep-user-command", "memlane-cognee/custom-review"}, []string{"scripts/trae_ide_hook.py"})
			case agents.HostPi:
				assertText(t, string(raw), []string{"managed_by", "token_file"}, nil)
			case agents.HostAntigravity:
				assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{"hook antigravity PreInvocation", `"matcher"`}, []string{`"UserPromptSubmit"`})
				assertText(t, string(readTestFile(t, filepath.Join(profile, "mcp_config.json"))), []string{`"command"`, `"--host"`}, []string{`"--key-file"`, `"serverUrl"`})
				assertText(t, string(raw), []string{`"swarm"`}, nil)
				cfgDoc, err := agents.ParseJSONC(raw)
				failIf(t, err != nil || cfgDoc["plugins"].(map[string]any)["memlane-cognee"].(map[string]any)["enabled"] != false, "Antigravity legacy plugin not disabled: %s %v", raw, err)
				f.assertHookRepairComplete(kind)
			}
			f.command(ExitActionRequired, append(slices.Clone(args), "--dry-run")...)
			verify := []string{"verify", "--stage", "connection", "--agent", kind}
			sum := sha256.Sum256([]byte(profile))
			f.row = controlplane.AgentConnection{Kind: kind, ID: kind + "-" + hex.EncodeToString(sum[:12]), Profile: profile,
				AgentRegistered: true, Detected: true, Status: "configured_pending_new_session", Capture: &controlplane.AgentCaptureState{State: "waiting_session"}}
			f.command(ExitOK, append(slices.Clone(args), "--dry-run")...)
			f.command(ExitHumanRequired, verify...)
			f.row.Capture.State = "healthy"
			out := f.command(ExitOK, verify...)
			failIf(t, len(out.Connections.Hosts) != 1 || out.Connections.Hosts[0].Status != "connected", "healthy capture missing from connection result")
		})
	}
}

func TestConnectApplyReconcilesRegisteredHookAgentKey(t *testing.T) {
	f := newFixture(t)
	const kind = agents.HostPi
	profile := filepath.Join(f.base, "pi-profile")
	executable := filepath.Join(f.base, "bin", "pi")
	writeExecutable(t, executable, "#!/bin/sh\nexit 0\n")
	f.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, ProfileDir: profile, Executable: executable})
	hash := sha256.Sum256([]byte(profile))
	id := kind + "-" + hex.EncodeToString(hash[:12])
	oldKey := filepath.Join(f.base, "previous-store", "agent-keys", id+".token")
	newKey := filepath.Join(f.store, "agent-keys", id+".token")
	writeFile(t, oldKey, []byte("old-test-key"))
	writeFile(t, newKey, []byte("new-test-key"))
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: kind, ProfileDir: profile, GatewayURL: f.doc.Control.URL, KeyFile: newKey, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	store, err := domain.OpenStore(filepath.Join(f.base, "gateway.sqlite3"))
	requireNoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	original := domain.Agent{
		ID: id, Name: "Pi", Kind: kind, HostProfile: profile, KeyFile: oldKey, PrincipalID: "u-pi", DefaultAccess: domain.AccessRead,
	}
	requireNoError(t, store.UpsertAgent(t.Context(), original))
	project := domain.Project{ID: "project", DatasetID: "project-ds", Name: "Project"}
	requireNoError(t, store.UpsertProject(t.Context(), project))
	access, capture := domain.AccessMaintain, false
	override := domain.ACLOverride{TargetKind: "project", TargetID: project.ID, AgentID: id, Access: &access, Capture: &capture}
	requireNoError(t, store.SetACLOverride(t.Context(), override))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: generationTestEngine{}, ManagementToken: testToken, GatewayURL: f.doc.Control.URL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: f.base, Kinds: []string{kind}, AppDirs: []string{f.base},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				kind: {Executable: executable, ProfileDir: profile},
			},
		},
	})
	requireNoError(t, err)
	var posted struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		KeyFile     string `json:"key_file"`
		HostProfile string `json:"host_profile"`
		Reconcile   bool   `json:"reconcile"`
	}
	var posts int
	f.transport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == "/api/agents" {
			posts++
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			if err := json.NewDecoder(body).Decode(&posted); err != nil {
				return nil, err
			}
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w.Result(), nil
	})
	client := f.r.ControlClientFn(f.doc.Control)
	connection := func() controlplane.AgentConnection {
		t.Helper()
		var dir controlplane.ConnectionsDirectory
		err := client.Request(t.Context(), http.MethodGet, "/api/connections", nil, &dir)
		failIf(t, err != nil || len(dir.Connections) != 1 || dir.Connections[0].ID != id, "expected Pi connection %q: %+v, %v", id, dir, err)
		return dir.Connections[0]
	}
	if row := connection(); !row.NeedsHookRepair || row.Capture == nil || row.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("expected stale key mismatch before reconnect: %+v", row)
	}
	preview := f.command(ExitActionRequired, "connect", "--agent", kind, "--dry-run")
	failIf(t, !hasBlocker(preview, "connection_confirmation_required") || preview.Artifacts.ReviewedSHA != hookPreviewSHA(nil) || posts != 0, "expected read-only registration confirmation with no hook edits: %+v (posts=%d)", preview, posts)
	wantArgs := []string{"connect", "--agent", kind, "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA, "--json"}
	action := slices.IndexFunc(preview.NextActions, func(action NextAction) bool {
		return action.Requires == confirmation && slices.Equal(action.Args, wantArgs)
	})
	failIf(t, action == -1, "expected confirmation command %v, got %+v", wantArgs, preview.NextActions)
	f.command(ExitOK, preview.NextActions[action].Args...)
	failIf(t, posts != 1 || !posted.Reconcile || posted.ID != id || posted.Kind != kind || posted.KeyFile != newKey || posted.HostProfile != profile, "expected one reconciliation with the current key and profile, got %d: %+v", posts, posted)
	got, err := store.GetAgent(t.Context(), id)
	failIf(t, err != nil || got.KeyFile != newKey || got.PrincipalID != original.PrincipalID || got.DefaultAccess != original.DefaultAccess, "expected reconciled key and preserved agent identity and access: %+v, %v", got, err)
	if got, err := store.GetACLOverride(t.Context(), override.TargetKind, override.TargetID, id); err != nil || !reflect.DeepEqual(got, override) {
		t.Fatalf("expected preserved project ACL override: %+v, %v", got, err)
	}
	if row := connection(); row.NeedsHookRepair || row.Capture == nil || row.Capture.State != "waiting_session" || row.Capture.Reason != "" {
		t.Fatalf("expected binding mismatch to clear after reconnect: %+v", row)
	}
}

func TestHookTrustDetectionInDoctorVerifyAndConnect(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{agents.HostCodex, agents.HostTraeX} {
		t.Run("option_c_"+kind, func(t *testing.T) {
			lf := newFixture(t)
			lf.r.Executable = "/opt/memlane-beta"
			profile := filepath.Join(lf.base, "profile-"+kind)
			binPath := filepath.Join(lf.base, "bin", kind)
			respPath := filepath.Join(lf.base, kind+"_hooks_list.json")
			hooksPath := filepath.Join(profile, "hooks.json")
			if kind == agents.HostTraeX {
				hooksPath = filepath.Join(profile, "cli", "hooks.json")
			}
			stableBin, _, err := hooks.ResolveStableHookBinary(lf.r.Executable, lf.r.HomeDir, lf.r.Environ)
			if err != nil || stableBin == "" {
				stableBin = lf.r.Executable
			}
			stopCommand := fmt.Sprintf("'%s' hook %s Stop --profile '%s'", stableBin, kind, profile)
			writeResp := func(trustStatus string) {
				hook := map[string]any{
					"key": hooksPath + ":stop:0:0", "eventName": "stop", "command": stopCommand,
					"sourcePath": hooksPath, "enabled": true, "trustStatus": trustStatus,
				}
				data := []any{map[string]any{"hooks": []any{hook}}}
				writeJSON(t, respPath, map[string]any{"id": 2, "result": map[string]any{"data": data}})
			}
			writeResp("untrusted")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != \"app-server\" ]; then exit 0; fi\nwhile IFS= read -r line; do\n  case \"$line\" in\n    *'\"method\":\"initialize\"'*) printf '%%s\\n' '{\"id\":1,\"result\":{}}' ;;\n    *'\"method\":\"hooks/list\"'*) IFS= read -r resp < %q; printf '%%s\\n' \"$resp\" ;;\n  esac\ndone\n", respPath)
			writeExecutable(t, binPath, script)
			lf.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, Executable: binPath, ProfileDir: profile})
			lf.handler = localConnectionResponses

			preview := lf.command(ExitActionRequired, "connect", "--agent", kind, "--dry-run")
			applied := lf.command(ExitHumanRequired, "connect", "--agent", kind, "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA)
			assertText(t, strings.Join(applied.HumanSteps, "\n"), []string{"/hooks", "Trust all"}, nil)
			assertHookTrust(t, lf.command(ExitHumanRequired, "doctor", "--agent", kind), kind, 1, -1)
			localVer := lf.command(ExitHumanRequired, "verify", "--stage", "connection", "--agent", kind)
			failIf(t, !hasBlocker(localVer, "host_hooks_untrusted") || !strings.Contains(strings.Join(localVer.HumanSteps, "\n"), "/hooks"), "local verify for %s did not flag host_hooks_untrusted: %+v", kind, localVer)

			// After user trusts hooks in CLI, both doctor and verify turn green.
			writeResp("trusted")
			lf.command(ExitOK, "doctor", "--agent", kind)
			lf.command(ExitHumanRequired, "verify", "--stage", "connection", "--agent", kind)
		})
	}
}

func assertHookTrust(t *testing.T, out Envelope, kind string, untrusted, modified int) {
	t.Helper()
	failIf(t, !hasBlocker(out, "host_hooks_untrusted"), "missing trust blocker: %+v", out.Blockers)
	failIf(t, !slices.ContainsFunc(out.Connections.Hosts, func(h hostSummary) bool {
		return h.Kind == kind && h.NeedsHookTrust && h.UntrustedHookCount == untrusted && (modified < 0 || h.ModifiedHookCount == modified)
	}), "missing trust counts for %s: %+v", kind, out.Connections.Hosts)
}

func writeLegacyManagedHook(t *testing.T, path, kind string) {
	t.Helper()
	writeFile(t, path, []byte(fmt.Sprintf(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook %s Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}]}}`, kind)))
}

func TestDoctorRecognizesSyncedCustomCodexBinary(t *testing.T) {
	f := newFixture(t)
	f.writeConfig()
	f.r.Executable = "/usr/local/bin/memlane"
	profile := filepath.Join(f.base, ".codex")
	binary := "/opt/custom-cognee-codex"
	sum := sha256.Sum256([]byte(profile))
	key := filepath.Join(f.store, "agent-keys", "codex-"+hex.EncodeToString(sum[:12])+".token")
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostCodex, ProfileDir: profile, BinaryPath: binary,
		GatewayURL: f.doc.Control.URL, KeyFile: key, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(f.store, "cache", "hook-binaries.json"), map[string]map[string]string{
		"codex": {profile: binary},
	})
	cli := filepath.Join(f.base, "bin", "codex")
	writeExecutable(t, cli, "#!/bin/sh\nexit 0\n")
	f.detectHosts(agents.DetectedHost{Kind: agents.HostCodex, Detected: true, Executable: cli, ProfileDir: profile})
	f.r.ScanConflictsFn = agents.ScanHostConflicts
	f.handler = localGenerationResponse
	path := filepath.Join(profile, "hooks.json")
	toml := filepath.Join(profile, "config.toml")
	installedConfig := readTestFile(t, toml)
	events := []string{"session_start", "user_prompt_submit", "post_tool_use", "post_tool_use_failure", "stop", "pre_compact", "session_end"}
	seedTrust := func(trusted bool) {
		var state strings.Builder
		state.Write(installedConfig)
		state.WriteByte('\n')
		for _, event := range events {
			fmt.Fprintf(&state, "[hooks.state.%q]\n", path+":"+event+":0:0")
			if trusted || event != "stop" {
				state.WriteString("trusted_hash = 'hash'\n")
			} else {
				state.WriteString("enabled = true\n")
			}
		}
		writeFile(t, toml, []byte(state.String()))
	}
	seedTrust(false)
	doc := f.command(ExitHumanRequired, "doctor")
	if !hasBlocker(doc, "host_hooks_untrusted") || hasBlocker(doc, "third_party_cognee_conflict") ||
		!slices.ContainsFunc(doc.Connections.Hosts, func(host hostSummary) bool {
			return host.Kind == agents.HostCodex && host.NeedsHookTrust && !host.NeedsHookRepair && host.UntrustedHookCount == 1
		}) {
		t.Fatalf("expected one untrusted custom hook without conflicts or repair: %+v, %+v", doc.Blockers, doc.Connections.Hosts)
	}
	seedTrust(true)
	doc = f.command(ExitOK, "doctor")
	if len(doc.Blockers) != 0 || slices.ContainsFunc(doc.Connections.Hosts, func(host hostSummary) bool {
		return host.NeedsHookTrust || host.NeedsHookRepair
	}) {
		t.Fatalf("trusted custom hook was flagged: %+v, %+v", doc.Blockers, doc.Connections.Hosts)
	}
}
