package setupcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	testAgent     = "trae_ide"
	testInstance  = "trae_ide-0123456789abcdef01234567"
	testOperation = "ui-cli-retained"
	testToken     = "fixture-management-token-1234567890"
)

var testSHA = strings.Repeat("a", 64)

var testFingerprint = strings.Repeat("f", 64)

type fixture struct {
	t                              *testing.T
	r                              Runner
	base, root, config, store, ops string
	assets                         fs.FS
	owner                          bootstrap.OwnerRuntimeStatus
	doc                            runtimeConfig
	plan                           bootstrap.Plan
	row                            controlplane.AgentConnection
	writes                         int
	revision                       int64
	handler                        func(*http.Request, requestBody) (*http.Response, error)
}

type requestBody struct {
	DryRun      bool   `json:"dry_run"`
	OperationID string `json:"operation_id"`
	Revision    int64  `json:"expected_revision"`
	ProposedSHA string `json:"proposed_sha256"`
	ReviewedSHA string `json:"reviewed_sha"`
	Profile     string `json:"profile"`
	Kind        string `json:"kind"`
	InstanceID  string `json:"instance_id"`
	Action      string `json:"action"`
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	f := &fixture{
		t: t, base: base, root: filepath.Join(base, "components"), config: filepath.Join(base, "runtime.json"),
		store: filepath.Join(base, "library"), revision: 9,
		assets: fstest.MapFS{"engine/prompts/runtime.txt": {Data: []byte("runtime")}},
	}
	const origin = "http://127.0.0.1:12345"
	f.doc = runtimeConfig{
		First:     &bootstrap.FirstInstallation{Schema: 1, StoreID: strings.Repeat("a", 32), Setup: true},
		StoreRoot: f.store, GatewayURL: origin,
		OwnerTokenFile: filepath.Join(f.store, "owner.token"), GenerationFile: filepath.Join(f.store, "generation.json"),
		Control: controlplane.Config{URL: origin, PluginDir: filepath.Join(base, "legacy"), ManagementTokenFile: filepath.Join(f.store, "management.token")},
	}
	f.ops = controlplane.OperationsDir(f.doc.GenerationFile, f.doc.Control.ManagementTokenFile)
	f.writeConfig()
	writeJSON(t, filepath.Join(f.store, "store-identity.json"), bootstrap.StoreReceipt{
		Schema: 1, StoreID: f.doc.First.StoreID, OwnerID: "owner", KeyID: "key", SourceCommit: "native", StorageInitialized: true,
	})
	writeFile(t, f.doc.Control.ManagementTokenFile, []byte(testToken))
	hash, err := bootstrap.BundledRuntimeHash(f.assets)
	requireNoError(t, err)
	f.owner = bootstrap.OwnerRuntimeStatus{
		State: "ready", OwnerLocked: true, HasReceipt: true, OwnerPID: 123, OwnerStarted: "kernel-start",
		OwnerPhase: "ready", OwnerFingerprint: testFingerprint, RunningRuntimeHash: hash,
	}
	f.plan = bootstrap.Plan{Items: []bootstrap.Item{
		{Requirement: bootstrap.Requirement{ID: "native-engine"}, Observation: bootstrap.Observation{Status: bootstrap.Available}},
	}}
	f.row = controlplane.AgentConnection{ID: testInstance, Kind: testAgent, Detected: true, Status: "prepared"}
	f.r = Runner{
		HomeDir: base, Executable: filepath.Join(base, "Memlane.app", "Contents", "MacOS", "Memlane"),
		Environ:                func(string) string { return "" },
		DefaultConfigFn:        func() (string, error) { return f.config, nil },
		DefaultComponentRootFn: func() (string, error) { return f.root, nil },
		DiskFreeFn:             func(string) (uint64, error) { return 3 << 30, nil },
		DetectAgentsFn: func(agents.DiscoveryOptions) []agents.DetectedHost {
			return []agents.DetectedHost{{Kind: testAgent, Detected: true}}
		},
		InspectOwnerStatusFn: func(context.Context, string, string, fs.FS) (bootstrap.OwnerRuntimeStatus, error) {
			return f.owner, nil
		},
		InspectLocalRuntimeFn: func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
			state := f.owner.State
			if state == "stale_runtime" {
				state = "ready"
			}
			var detail string
			for _, item := range f.plan.Items {
				if item.Observation.Status != bootstrap.Available {
					state = "error"
					detail = item.Observation.Reason
					break
				}
			}
			return bootstrap.LocalRuntimeStatus{State: state, Plan: f.plan, Detail: detail}, nil
		},
		StartLocalRuntimeFn: func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) error {
			t.Fatal("unexpected service launch")
			return nil
		},
	}
	f.transport(f.request)
	return f
}

func (f *fixture) transport(send transportFunc) {
	f.r.ControlClientFn = func(config controlplane.Config) *controlplane.Client {
		return &controlplane.Client{Config: config, HTTP: &http.Client{Transport: send}}
	}
}

func (f *fixture) recordOperation(op controlplane.UIOperation) {
	f.t.Helper()
	_, err := controlplane.RecordUIOperation(f.ops, op)
	requireNoError(f.t, err)
}

func (f *fixture) writeConfig() {
	f.t.Helper()
	writeJSON(f.t, f.config, struct {
		runtimeConfig
		GenerationMode string `json:"generation_mode"`
	}{f.doc, "unconfigured"})
}

func (f *fixture) command(want int, args ...string) envelope {
	f.t.Helper()
	return f.rawCommand(want, args).envelope
}

type commandOutput struct {
	envelope
	raw string
}

func (f *fixture) rawCommand(want int, args []string) commandOutput {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	handled, got := f.r.DispatchIO(context.Background(), args, f.assets, "", &stdout, &stderr)
	failIf(f.t, !handled || got != want || stderr.Len() != 0, "%v: handled=%v exit=%d (want %d) stderr=%q stdout=%s", args, handled, got, want, &stderr, &stdout)
	raw := stdout.String()
	var e envelope
	if err := json.Unmarshal(stdout.Bytes(), &e); err != nil {
		f.t.Fatalf("%v: invalid envelope: %v (%s)", args, err, raw)
	}
	failIf(f.t, e.ExitCode != want || e.Status != statuses[want] || e.OK != (want == 0) || e.SchemaVersion != 1, "%v: inconsistent envelope: %+v", args, e)
	failIf(f.t, e.Blockers == nil || e.NextActions == nil || e.HumanSteps == nil || e.Environment.SelectedAgents == nil || e.Components.Items == nil ||
		e.Connections.Pending == nil || e.Connections.Hosts == nil || e.Generation.AvailableBridges == nil || e.Generation.RecommendedProcessingCLIs == nil, "%v: null slice in envelope", args)
	return commandOutput{e, raw}
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	requireNoError(t, err)
	writeFile(t, path, data)
}

func writeExecutable(t *testing.T, path, script string) {
	t.Helper()
	writeFile(t, path, []byte(script))
	requireNoError(t, os.Chmod(path, 0700))
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	requireNoError(t, os.WriteFile(path, data, 0600))
}

func response(code int, output any) (*http.Response, error) {
	raw, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
}

func (f *fixture) request(req *http.Request) (*http.Response, error) {
	var body requestBody
	if req.Body != nil {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
	}
	if req.Method != http.MethodGet && !body.DryRun {
		f.writes++
	}
	if f.handler != nil {
		if res, err := f.handler(req, body); res != nil || err != nil {
			return res, err
		}
	}
	switch {
	case req.URL.Path == "/v1/connections":
		return response(200, controlplane.ConnectionsDirectory{Revision: f.revision, Connections: []controlplane.AgentConnection{f.row}})
	case strings.HasSuffix(req.URL.Path, "/preview"):
		return response(200, controlplane.ConnectionPreview{Revision: f.revision, ProposedSHA256: testSHA})
	case strings.HasSuffix(req.URL.Path, "/reconcile") && body.DryRun:
		return response(200, controlplane.ConnectionOperationReceipt{Recorded: true, Status: "unknown", Reconcilable: true, Phase: "pre_mutation"})
	case strings.HasSuffix(req.URL.Path, "/repair-trae-hooks") && body.DryRun:
		return response(200, controlplane.TraeHooksRepairResult{Revision: f.revision, ReviewedSHA: testSHA, NeedsHookRepair: true, Repairable: true})
	case strings.HasPrefix(req.URL.Path, "/v1/connections/operations/") && req.Method == http.MethodGet:
		return response(200, controlplane.ConnectionOperationReceipt{Recorded: true, InstanceID: f.row.ID, Action: "activate"})
	case req.URL.Path == "/v1/generation/snapshot":
		return response(200, controlplane.GenerationDirectory{})
	}
	return response(500, map[string]string{"code": "unexpected_mock_request"})
}

func (f *fixture) pending() {
	f.t.Helper()
	f.recordOperation(controlplane.UIOperation{
		Kind: "connection_activate", Operation: testOperation, Profile: testInstance, Revision: f.revision,
	})
}

func hasBlocker(e envelope, code string) bool {
	for _, item := range e.Blockers {
		if item.Code == code {
			return true
		}
	}
	return false
}

func TestSetupCLIHasZeroMyGoDependency(t *testing.T) {
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "list", "-deps", "github.com/zwhu/memlane/internal/setupcli")
	out, err := cmd.CombinedOutput()
	failIf(t, err != nil, "go list: %v: %s", err, out)
	for _, path := range []string{"github.com/egoist/mygo", "github.com/zwhu/memlane/app"} {
		failIf(t, bytes.Contains(out, []byte(path)), "unexpected dependency %s", path)
	}
}

func TestDispatchAllowlistAndExitCodes(t *testing.T) {
	f := newFixture(t)
	for _, args := range [][]string{nil, {"-psn_0_123456"}, {"-AppleLanguages"}, {"-NSRecentDocumentsLimit"}, {"--check-first-store-resources"}, {"launch-ui"}} {
		var out bytes.Buffer
		handled, code := f.r.DispatchIO(context.Background(), args, nil, "", &out, &out)
		failIf(t, handled || code != 0 || out.Len() != 0, "GUI args %q were consumed", args)
	}
	for _, args := range [][]string{
		{"--cli"}, {"--cli", "unknown"}, {"--cli", "-AppleLanguages"}, {"doctor", "--unknown"}, {"doctor", "garbage"},
		{"--cli", "install", "--plan"}, {"--cli", "__install-worker"}, {"start", "--plan"}, {"start", "--python", "/usr/bin/python3"}, {"start", "--config", "relative"},
		{"repair", "bogus"}, {"repair"}, {"repair", "stale-owner", "stale-daemon"}, {"repair", "pending-ops", "--apply"},
		{"connect", "--agent", "bogus"}, {"connect"}, {"connect", "--agent", "pi", "--phase", "bogus"},
		{"connect", "--agent", "pi", "--phase", "select-env", "--profile", "/synthetic/profile", "--apply"},
		{"connect", "--agent", "pi", "--phase", "allow-capture", "--reviewed-sha", testSHA, "--apply"},
		{"connect", "--agent", "pi", "--phase", "defer-capture", "--reviewed-sha", testSHA, "--apply"},
		{"connect", "--agent", "pi", "--apply"},
		{"doctor", "--config", "relative"}, {"doctor", "--component-root=relative"}, {"doctor", "--check-network"},
		{"verify", "--stage=all"}, {"verify", "--expect-zero-downloads"}, {"stop", "--apply"}, {"stop", "--apply", "--dry-run"}, {"version", "garbage"},
	} {
		f.command(ExitInvalidArguments, args...)
	}
	for _, args := range [][]string{{"doctor", "--api-key", "foo"}, {"connect", "--agent", "codex", "--token", "bar"},
		{"developer", "--token", "bar"}, {"stop", "--LLM_API_KEY=foo"}, {"verify", "--vendor-secret=bar"}} {
		if args[0] == "developer" {
			args = append([]string{"--cli"}, args...)
		}
		res := f.rawCommand(ExitFatal, args)
		failIf(t, !hasBlocker(res.envelope, "secret_input_forbidden") || strings.Contains(res.raw, "foo") || strings.Contains(res.raw, "bar"), "secret rejection failed for %v", args[:1])
	}
	f.r.Environ = func(name string) string {
		if name == "MEMLANE_API_KEY" {
			return "secret-env-value"
		}
		return ""
	}
	f.command(ExitFatal, "doctor")
	f.r.Environ = func(name string) string {
		if name == "MEMLANE_DEV_RUNTIME_CONFIG" {
			t.Error("development config environment was consulted")
		}
		return ""
	}
	for _, args := range [][]string{{"doctor"}, {"--cli", "doctor", "--json"}} {
		e := f.command(ExitActionRequired, args...)
		failIf(t, e.Environment.StoreMode != "first_install_setup" || len(e.Generation.RecommendedProcessingCLIs) == 0 ||
			!strings.Contains(e.Generation.MissingProcessingCLIHint, "记忆") || strings.Contains(e.Generation.MissingProcessingCLIHint, "知识"), "unexpected doctor data: %+v %+v", e.Environment, e.Generation)
	}
	dev := filepath.Join(f.base, ".local", "daily", "runtime.json")
	writeJSON(t, dev, map[string]string{"official_data": f.store})
	e := f.command(ExitOK, "doctor", "--config", dev)
	failIf(t, e.Environment.StoreMode != "external_readonly", "expected external config, got %+v", e.Environment)
	for _, args := range [][]string{
		{"start", "--json"}, {"connect", "--apply", "--agent", "codex", "--phase", "prepare"},
		{"repair", "stale-owner", "--apply"}, {"stop", "--apply", "--owner-fingerprint", testFingerprint},
	} {
		e := f.command(ExitFatal, append(args, "--config", dev)...)
		failIf(t, !hasBlocker(e, "non_first_install_config_read_only"), "missing external config blocker for %v", args[:1])
	}
	for _, args := range [][]string{{"version", "--json"}, {"--version"}, {"help"}, {"--help", "--json"}, {"-h"}} {
		e := f.command(ExitOK, args...)
		failIf(t, e.Capabilities == nil || len(e.Capabilities.ExitCodes) != 8 || e.App.BundledRuntimeHash != f.owner.RunningRuntimeHash || e.App.Version != DefaultVersion, "incomplete version/help manifest: %+v", e)
	}
}

func TestConfigPathSafetyAndBundleVersion(t *testing.T) {
	f := newFixture(t)
	alias := filepath.Join(f.base, "alias")
	requireNoError(t, os.Symlink(f.store, alias))
	f.command(ExitFatal, "doctor", "--component-root", alias+"/../components")
	f.command(ExitFatal, "doctor", "--config", filepath.Join(alias, "missing.json"))
	configLink := filepath.Join(f.base, "linked.json")
	requireNoError(t, os.Symlink(f.config, configLink))
	f.command(ExitFatal, "doctor", "--config", configLink)
	oversize := filepath.Join(f.base, "oversize.json")
	writeFile(t, oversize, bytes.Repeat([]byte(" "), (2<<20)+1))
	f.command(ExitFatal, "doctor", "--config", oversize)
	bundle := filepath.Join(f.base, "Memlane.app", "Contents")
	writeFile(t, filepath.Join(bundle, "Info.plist"), []byte(`<plist><dict><key>CFBundleShortVersionString</key><string>9.8.7</string></dict></plist>`))
	f.r.Executable = filepath.Join(bundle, "MacOS", "Memlane")
	if e := f.command(ExitOK, "version"); e.App.Version != "9.8.7" {
		t.Fatalf("bundle version = %s", e.App.Version)
	}
}

func TestTier0StrictlyReadOnly(t *testing.T) {
	f := newFixture(t)
	f.pending()
	writeFile(t, filepath.Join(f.store, "catalog.sqlite3"), []byte("SQLite format 3\x00"))
	writeJSON(t, filepath.Join(f.store, "registry.json"), map[string]int64{"revision": f.revision})
	writeFile(t, filepath.Join(f.base, "runtime-logs", "launcher.log"), []byte("starting\nready\n"))
	type entry struct {
		mode    fs.FileMode
		mtime   time.Time
		content string
	}
	snapshot := func() map[string]entry {
		result := map[string]entry{}
		err := filepath.WalkDir(f.base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			e := entry{mode: info.Mode(), mtime: info.ModTime()}
			if !d.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				e.content = string(data)
			}
			result[path] = e
			return nil
		})
		requireNoError(t, err)
		return result
	}
	before := snapshot()
	initialRevision := f.revision
	for _, tc := range []struct {
		code int
		args []string
	}{
		{ExitActionRequired, []string{"doctor", "--json"}},
		{ExitActionRequired, []string{"connect", "--agent", testAgent, "--dry-run", "--json"}},
		{ExitOK, []string{"repair", "stale-daemon", "--dry-run", "--json"}},
		{ExitActionRequired, []string{"repair", "pending-ops", "--dry-run", "--json"}},
		{ExitActionRequired, []string{"repair", "--json", "trae-hooks", "--dry-run"}},
		{ExitInProgressOrBusy, []string{"repair", "stale-owner", "--dry-run", "--json"}},
		{ExitOK, []string{"verify", "--stage", "setup", "--expect-runtime-current", "--json"}},
		{ExitActionRequired, []string{"verify", "--stage", "connection", "--agent", testAgent, "--json"}},
		{ExitActionRequired, []string{"stop", "--dry-run", "--json"}},
		{ExitOK, []string{"version", "--json"}},
		{ExitOK, []string{"--help", "--json"}},
	} {
		f.command(tc.code, tc.args...)
		if after := snapshot(); !reflect.DeepEqual(before, after) || f.writes != 0 || f.revision != initialRevision {
			t.Fatalf("%v changed persistent state or issued a mutating request", tc.args)
		}
	}
}

func TestCLIOutputNeverLeaksSecrets(t *testing.T) {
	f := newFixture(t)
	canary := "canarysecret9f8e7d6c5b4a3210"
	receiptCanary := "upgrade-receipt-error-canary"
	f.owner.UpgradeReceiptError = receiptCanary
	sk := "sk-secret-0123456789abcdef"
	proxy := "http://user:" + canary + "@127.0.0.1:8888"
	privatePath := "/tmp/.local/daily/owner.token"
	payload := canary + " " + sk + " Bearer " + testToken + " " + proxy + " " + privatePath + " hooks.json {\"hooks\":[\"" + canary + "\"]}"
	writeFile(t, filepath.Join(f.base, "hooks.json"), []byte(payload))
	f.r.Environ = func(key string) string {
		if oneOf(key, "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY") {
			t.Error("CLI read a proxy environment variable")
			return proxy
		}
		return ""
	}
	f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/runtime/monitor":
			return response(200, controlplane.ServiceMonitorSnapshot{LogTail: append(make([]string, 60), payload)})
		default:
			return response(503, map[string]string{"code": canary, "error": payload, "phase": canary})
		}
	}
	f.plan.Items[0].Observation.Reason = payload
	f.plan.Items[0].Observation.Path = privatePath
	for _, tc := range []struct {
		code int
		args []string
	}{
		{ExitPreflightBlocked, []string{"doctor", "--include-logs", "--operation-id", testOperation}},
		{ExitPreflightBlocked, []string{"connect", "--agent", testAgent}},
		{ExitPreflightBlocked, []string{"repair", "trae-hooks"}},
		{ExitPreflightBlocked, []string{"verify", "--stage", "connection"}},
		{ExitOK, []string{"verify", "--stage", "components"}},
		{ExitActionRequired, []string{"stop"}},
	} {
		out := f.rawCommand(tc.code, tc.args)
		failIf(t, tc.args[0] == "doctor" && len(out.Artifacts.LogTail) != 1, "doctor did not include the bounded redacted log")
		for _, forbidden := range []string{canary, receiptCanary, sk, testToken, ".local/", proxy, "hooks.json"} {
			failIf(t, strings.Contains(out.raw, forbidden), "secret material leaked for %s", tc.args[0])
		}
	}
	f.r.InspectLocalRuntimeFn = func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{}, errors.New(payload)
	}
	out := f.rawCommand(ExitFatal, []string{"doctor"})
	failIf(t, strings.Contains(out.raw, canary), "probe error leaked")
}

func TestSafePathCanonicalizesMacOSSystemAliases(t *testing.T) {
	f := newFixture(t)
	temp, err := os.MkdirTemp("/tmp", "memlane-safe-path-")
	requireNoError(t, err)
	t.Cleanup(func() { os.RemoveAll(temp) })
	canonical, err := filepath.EvalSymlinks(temp)
	requireNoError(t, err)
	if got, err := resolveSafePath(filepath.Join(temp, "components")); err != nil || got != filepath.Join(canonical, "components") {
		t.Fatalf("system temporary directory resolved to %q: %v", got, err)
	}
	if runtime.GOOS == "darwin" {
		if got, err := resolveSafePath("/var/folders"); err != nil || got != "/private/var/folders" {
			t.Fatalf("system var resolved to %q: %v", got, err)
		}
	}
	f.r.DefaultConfigFn = func() (string, error) { return filepath.Join(temp, "runtime.json"), nil }
	f.owner = bootstrap.OwnerRuntimeStatus{State: "stopped"}
	e := f.command(ExitActionRequired, "doctor", "--component-root", filepath.Join(temp, "components"))
	failIf(t, e.Environment.ConfigPath != filepath.Join(canonical, "runtime.json") || e.Environment.ComponentRoot != filepath.Join(canonical, "components"), "loadPaths retained system aliases: %+v", e.Environment)
	link := filepath.Join(temp, "user-link")
	requireNoError(t, os.Symlink(f.base, link))
	for _, bad := range []string{link + "/components", temp + "/../components"} {
		e := f.command(ExitFatal, "doctor", "--component-root", bad)
		failIf(t, !hasBlocker(e, "unsafe_local_path"), "missing unsafe path blocker: %+v", e)
	}
	if _, err := resolveSafePath(temp + "/nul\x00"); !errors.Is(err, errUnsafePath) {
		t.Fatalf("NUL was not rejected: %v", err)
	}
}

func TestDoctorAndRepairUpgradeDryRunApply(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	retiredDir := filepath.Join(f.root, "installation", "runtime-aaaaaaaaaaaaaaaa")
	requireNoError(t, os.MkdirAll(retiredDir, 0o700))

	// 1. doctor surfaces legacy_upgrade_artifacts_present and points to repair upgrade --dry-run.
	doc := f.command(ExitActionRequired, "doctor")
	failIf(t, !hasBlocker(doc, "legacy_upgrade_artifacts_present"), "expected legacy_upgrade_artifacts_present blocker, got %+v", doc.Blockers)
	failIf(t, doc.Artifacts.UpgradeCleanup == nil || len(doc.Artifacts.UpgradeCleanup.RetiredRuntimeDirs) != 1, "unexpected doctor upgrade summary: %+v", doc.Artifacts.UpgradeCleanup)

	// 2. repair upgrade --dry-run returns reviewed_sha, install/cleanup/preserved manifest, and apply action.
	dry := f.command(ExitActionRequired, "repair", "upgrade", "--dry-run")
	failIf(t, dry.Artifacts.ReviewedSHA == "" || dry.Artifacts.UpgradeCleanup == nil || !dry.Artifacts.UpgradeCleanup.NeedsCleanup, "unexpected repair upgrade dry-run: %+v", dry.Artifacts)
	failIf(t, len(dry.Artifacts.UpgradeCleanup.InstallItems) == 0 || len(dry.Artifacts.UpgradeCleanup.PreservedItems) == 0, "expected manifest lists in dry-run output: %+v", dry.Artifacts.UpgradeCleanup)
	rawJSON, _ := json.Marshal(dry)
	failIf(t, strings.Contains(string(rawJSON), retiredDir), "upgrade cleanup preview leaked full local path: %s", rawJSON)

	// 3. Stale SHA fails closed with ExitPreflightBlocked.
	bad := f.command(ExitPreflightBlocked, "repair", "upgrade", "--apply", "--reviewed-sha", "stale-sha")
	failIf(t, !hasBlocker(bad, "reviewed_sha_mismatch"), "expected reviewed_sha_mismatch blocker, got %+v", bad.Blockers)

	// 4. Matching SHA applies cleanly and clears artifacts.
	applied := f.command(ExitOK, "repair", "upgrade", "--apply", "--reviewed-sha", dry.Artifacts.ReviewedSHA)
	failIf(t, applied.Artifacts.UpgradeCleanup == nil || !applied.Artifacts.UpgradeCleanup.Applied || len(applied.Artifacts.UpgradeCleanup.RemovedRuntimeDirs) != 1, "unexpected apply summary: %+v", applied.Artifacts.UpgradeCleanup)
	if _, err := os.Stat(retiredDir); !os.IsNotExist(err) {
		t.Fatalf("expected retired dir removed, got %v", err)
	}

	// 5. Subsequent repair upgrade --dry-run reports clean (ExitOK, NeedsCleanup=false).
	clean := f.command(ExitOK, "repair", "upgrade", "--dry-run")
	failIf(t, clean.Artifacts.UpgradeCleanup == nil || clean.Artifacts.UpgradeCleanup.NeedsCleanup, "expected clean state after apply, got %+v", clean.Artifacts.UpgradeCleanup)
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) leaveFirstSetup() {
	f.t.Helper()
	f.doc.First.Setup = false
	f.writeConfig()
}

func (f *fixture) markCaptureHealthy() {
	f.row.Status = "configured_pending_new_session"
	f.row.Capture = &controlplane.AgentCaptureState{State: "healthy"}
}

func (f *fixture) useLocalConnections() {
	f.t.Helper()
	f.doc.Control.PluginDir = ""
	f.writeConfig()
}

func (f *fixture) detectHosts(hosts ...agents.DetectedHost) {
	f.r.DetectAgentsFn = func(agents.DiscoveryOptions) []agents.DetectedHost { return hosts }
}

func localGenerationResponse(req *http.Request, _ requestBody) (*http.Response, error) {
	if req.URL.Path == "/api/generation/snapshot" {
		return response(200, map[string]any{"state": map[string]int{"active_revision": 1}})
	}
	return nil, nil
}

func localConnectionResponses(req *http.Request, body requestBody) (*http.Response, error) {
	if req.URL.Path == "/api/agents" {
		return response(200, map[string]any{"registered_agents": []any{}})
	}
	return localGenerationResponse(req, body)
}

func failIf(t *testing.T, failed bool, message string, args ...any) {
	t.Helper()
	if failed {
		t.Fatalf(message, args...)
	}
}

func assertText(t *testing.T, text string, present, absent []string) {
	t.Helper()
	for _, want := range present {
		failIf(t, !strings.Contains(text, want), "missing %q in %q", want, text)
	}
	for _, forbidden := range absent {
		failIf(t, strings.Contains(text, forbidden), "unexpected %q in %q", forbidden, text)
	}
}

func onlyEnv(key, value string) func(string) string {
	return func(name string) string {
		if name == key {
			return value
		}
		return ""
	}
}
