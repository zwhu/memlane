package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
)

type testDriver struct {
	observed         map[string]Observation
	installs         []string
	fail             string
	cancel           context.CancelFunc
	postInstallProbe func() (Observation, error)
}

func (d *testDriver) Probe(ctx context.Context, r Requirement) (Observation, error) {
	if isPostInstallProbe(ctx) && d.postInstallProbe != nil {
		return d.postInstallProbe()
	}
	return d.observed[r.ID], nil
}

func (d *testDriver) Install(_ context.Context, r Requirement) error {
	d.installs = append(d.installs, r.ID)
	if d.fail == r.ID {
		return errors.New("network unavailable")
	}
	d.observed[r.ID] = Observation{Status: Available, Path: r.Destination}
	if d.cancel != nil {
		d.cancel()
	}
	return nil
}

func fixture(t *testing.T) (Installer, *testDriver, []Requirement) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "state")
	d := &testDriver{observed: map[string]Observation{"python": {Status: Missing}, "cognee": {Status: Missing}}}
	reqs := []Requirement{}
	for _, id := range []string{"python", "cognee"} {
		reqs = append(reqs, Requirement{ID: id, Name: id, Purpose: "engine", Version: "pinned", Source: "https://example.com/pinned", Digest: "hash", DownloadBytes: 100, InstalledBytes: 200, Destination: filepath.Join(root, id)})
	}
	return Installer{Root: root, Driver: d, CheckSpace: func(context.Context) error { return nil }}, d, reqs
}

func approved(t *testing.T, i Installer, reqs []Requirement) Plan {
	t.Helper()
	p, err := i.Detect(context.Background(), reqs)
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Review("operation", p, p.Digest(), true); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPostInstallVerification(t *testing.T) {
	maxAttempts, retryDelay := postInstallProbeMaxAttempts, postInstallProbeRetryDelay
	postInstallProbeMaxAttempts, postInstallProbeRetryDelay = 2, time.Millisecond
	t.Cleanup(func() {
		postInstallProbeMaxAttempts, postInstallProbeRetryDelay = maxAttempts, retryDelay
	})
	timedOut := Observation{Status: Incompatible, Reason: "运行库探测超时（90 秒）", transientTimeout: true}
	lastTimeout := timedOut
	lastTimeout.Reason = "运行库探测超时（90 秒），原生库尚未加载完毕"
	probeErr := errors.New("probe failed")
	for _, tc := range []struct {
		name         string
		observations []Observation
		probeErr     error
		status       Status
		reason       string
	}{
		{"retry succeeds", []Observation{timedOut, {Status: Available}}, nil, Ready, ""},
		{"retry exhausted", []Observation{timedOut, lastTimeout}, nil, Failed, lastTimeout.Reason},
		{"missing module", []Observation{{Status: Incompatible, Reason: "原生运行库加载失败：ModuleNotFoundError"}}, nil, Failed, "原生运行库加载失败：ModuleNotFoundError"},
		{"checksum", []Observation{{Status: Incompatible, Reason: "checksum mismatch"}}, nil, Failed, "checksum mismatch"},
		{"driver error", []Observation{timedOut}, probeErr, Failed, probeErr.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, d, reqs := fixture(t)
			calls := 0
			d.postInstallProbe = func() (Observation, error) {
				if calls >= len(tc.observations) {
					t.Fatal("unexpected post-install probe")
				}
				o := tc.observations[calls]
				calls++
				return o, tc.probeErr
			}
			p := approved(t, i, reqs[:1])
			err := i.Run(context.Background(), "operation", p)
			if calls != len(tc.observations) || len(d.installs) != 1 {
				t.Fatalf("probe calls: %d, installs: %v", calls, d.installs)
			}
			if tc.status == Ready && err != nil {
				t.Fatal(err)
			}
			if tc.status == Failed && (err == nil || !strings.Contains(err.Error(), tc.reason)) {
				t.Fatalf("probe failure lost its reason: %v", err)
			}
			if tc.probeErr != nil && !errors.Is(err, tc.probeErr) {
				t.Fatalf("driver error lost: %v", err)
			}
			j, readErr := i.Snapshot()
			if readErr != nil {
				t.Fatal(readErr)
			}
			step := j.Steps["python"]
			if j.Status != tc.status || step.Status != tc.status || step.Attempts != 1 ||
				(err != nil && step.Error != err.Error()) {
				t.Fatalf("unexpected journal: %s, %+v", j.Status, step)
			}
		})
	}
}

func TestPostInstallProbeRetryDelayIsCancellable(t *testing.T) {
	retryDelay := postInstallProbeRetryDelay
	postInstallProbeRetryDelay = 10 * time.Second
	t.Cleanup(func() { postInstallProbeRetryDelay = retryDelay })

	i, d, reqs := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	d.postInstallProbe = func() (Observation, error) {
		calls++
		time.AfterFunc(30*time.Millisecond, cancel)
		return Observation{Status: Incompatible, transientTimeout: true}, nil
	}
	p := approved(t, i, reqs[:1])
	start := time.Now()
	err := i.Run(ctx, "operation", p)
	if !errors.Is(err, context.Canceled) || calls != 1 || time.Since(start) >= 2*time.Second {
		t.Fatalf("retry delay did not stop promptly: %d calls, %v", calls, err)
	}
	j, err := i.Snapshot()
	if err != nil || j.Status != Cancelled || j.Steps["python"].Status != Cancelled {
		t.Fatalf("unexpected cancellation journal: %+v, %v", j, err)
	}
}

func TestReuseAndChangedExternalDependency(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	d.observed["python"] = Observation{Status: Available, Path: "/external/python", Fingerprint: "one"}
	p := approved(t, i, reqs)
	if err := i.Run(context.Background(), "operation", p); err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.installs, ",") != "cognee" {
		t.Fatal(d.installs)
	}
	d.observed["python"] = Observation{Status: Missing}
	if err := i.Run(context.Background(), "operation", p); !errors.Is(err, ErrPlanChanged) {
		t.Fatal(err)
	}
	if len(d.installs) != 1 {
		t.Fatal("external disappearance authorized a replacement")
	}
}

func TestInterruptedInstallResumesAndReprobesReady(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	p := approved(t, i, reqs)
	d.fail = "cognee"
	if err := i.Run(context.Background(), "operation", p); err == nil {
		t.Fatal("expected failure")
	}
	j, err := i.Snapshot()
	if err != nil || j.Steps["python"].Status != Ready || j.Steps["cognee"].Status != Failed {
		t.Fatal(j, err)
	}
	// Simulate an application restart: approval and step receipts live on disk.
	i = Installer{Root: i.Root, Driver: d, CheckSpace: i.CheckSpace}
	d.fail = ""
	if err := i.Run(context.Background(), "operation", p); err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.installs, ",") != "python,cognee,cognee" {
		t.Fatal(d.installs)
	}
	j, _ = i.Snapshot()
	if j.Status != Ready || j.Steps["cognee"].Attempts != 2 {
		t.Fatal(j)
	}
	// A ready receipt alone cannot bypass a new probe after external damage.
	d.observed["cognee"] = Observation{Status: Missing}
	d.fail = "cognee"
	if err := i.Run(context.Background(), "operation", p); err == nil {
		t.Fatal("stale ready receipt trusted")
	}
}

func TestCancelledInstallRechecksBeforeResume(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	p := approved(t, i, reqs)
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	if err := i.Run(ctx, "operation", p); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	j, _ := i.Snapshot()
	if j.Status != Cancelled || j.Steps["python"].Status != Cancelled || j.Steps["cognee"].Attempts != 0 {
		t.Fatal(j)
	}
	d.cancel = nil
	if err := i.Run(context.Background(), "operation", p); err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.installs, ",") != "python,cognee" {
		t.Fatal("cancelled but installed component was downloaded again", d.installs)
	}
}

type waitingDriver struct{}

func (waitingDriver) Probe(context.Context, Requirement) (Observation, error) {
	return Observation{Status: Missing}, nil
}

func (waitingDriver) Install(ctx context.Context, _ Requirement) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSpaceMonitorCancelsInFlightInstallation(t *testing.T) {
	prevInterval := spaceCheckInterval
	spaceCheckInterval = 10 * time.Millisecond
	t.Cleanup(func() { spaceCheckInterval = prevInterval })
	i, _, reqs := fixture(t)
	i.Driver = waitingDriver{}
	p := approved(t, i, reqs)
	var checks atomic.Int64
	low := errors.New("runtime free space below 55 GiB")
	i.CheckSpace = func(context.Context) error {
		if checks.Add(1) > 2 {
			return low
		}
		return nil
	}
	if err := i.Run(context.Background(), "operation", p); !errors.Is(err, low) {
		t.Fatal(err)
	}
	j, err := i.Snapshot()
	if err != nil || j.Status != Failed || j.Steps["python"].Error != low.Error() {
		t.Fatal(j, err)
	}
}

func TestPlanChangeRequiresNewConsent(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	p := approved(t, i, reqs)
	p.Items[0].Requirement.Source = "https://example.com/different"
	if err := i.Run(context.Background(), "operation", p); !errors.Is(err, ErrConsent) {
		t.Fatal(err)
	}
	if err := i.Review("operation", p, "stale-displayed-digest", true); !errors.Is(err, ErrPlanChanged) {
		t.Fatal(err)
	}
	if len(d.installs) != 0 {
		t.Fatal("changed plan installed")
	}
}

func TestResourceGuardBeforeInstall(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	p := approved(t, i, reqs)
	i.CheckSpace = func(context.Context) error { return errors.New("space below guard") }
	if err := i.Run(context.Background(), "operation", p); err == nil || len(d.installs) != 0 {
		t.Fatal(err, d.installs)
	}
}

func TestStateSymlinkRejected(t *testing.T) {
	t.Parallel()
	i, _, reqs := fixture(t)
	target := t.TempDir()
	if err := os.Symlink(target, i.Root); err != nil {
		t.Fatal(err)
	}
	p, _ := i.Detect(context.Background(), reqs)
	if err := i.Review("operation", p, p.Digest(), true); err == nil {
		t.Fatal("symlink accepted")
	}
	if _, err := os.Stat(filepath.Join(target, "installation.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("external directory changed")
	}
}

func TestDiagnosticsWithoutRuntimeAndRedaction(t *testing.T) {
	t.Parallel()
	code := 1
	r, prompt, err := Diagnostics(DiagnosticInput{Operation: "op", Stage: "python", ExitCode: &code, Error: "download failed", InstallerLog: "Authorization: Bearer private-token\nAPI_KEY=top-secret\nhttps://user:pw@example.com/file?custom=unknown-secret#fragment\n/Users/private-user/cache\nsk-testsecret123456\neyJtest.abc.def"})
	if err != nil || !json.Valid([]byte(r)) {
		t.Fatal(r, err)
	}
	for _, secret := range []string{"private-token", "top-secret", "user:pw", "unknown-secret", "private-user", "sk-testsecret", "eyJtest"} {
		if strings.Contains(r, secret) || strings.Contains(prompt, secret) {
			t.Fatalf("leaked %s", secret)
		}
	}
	if !strings.Contains(prompt, "文字回复不能") || !strings.Contains(r, "download failed") {
		t.Fatal(prompt)
	}
}

func TestRedactInstallerTextCoversProxyURLsAndSocksSchemes(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		"HTTP_PROXY=http://alice:topsecret@corp-proxy.internal:8080",
		"HTTPS_PROXY=https://bob:pw123@10.20.30.40:8443",
		"ALL_PROXY=socks5h://carol:s3cr3t@10.0.0.5:1080",
		"failed via proxy http://192.168.55.9:7890",
		"Get https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz: proxyconnect tcp: dial tcp 172.16.8.4:3128: i/o timeout",
		"dial socks5://dave:pw456@198.51.100.7:1081 refused",
		"socks5h://127.0.0.1:7891 handshake failed",
		"bare cred url http://eve:secretpass@private-host.corp:9090/internal",
	}, "\n")

	out := RedactInstallerText(input)
	for _, leaked := range []string{
		"alice", "topsecret", "corp-proxy.internal", "8080",
		"bob", "pw123", "10.20.30.40", "8443",
		"carol", "s3cr3t", "10.0.0.5", "1080",
		"192.168.55.9", "7890",
		"172.16.8.4", "3128",
		"dave", "pw456", "198.51.100.7", "1081",
		"127.0.0.1:7891",
		"eve", "secretpass", "private-host.corp", "9090",
	} {
		if strings.Contains(out, leaked) {
			t.Fatalf("proxy or credential token %q leaked in redacted output:\n%s", leaked, out)
		}
	}
	if !strings.Contains(out, "https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz") {
		t.Fatalf("public download URL should remain readable:\n%s", out)
	}
	if !strings.Contains(out, "socks5://[代理已脱敏]") || !strings.Contains(out, "socks5h://[代理已脱敏]") {
		t.Fatalf("expected socks proxy placeholders in redacted output:\n%s", out)
	}
}

// The installed App has no checkout disk reserve. Development callers may still
// supply a guard, covered by the cancellation and pre-install guard tests above.
func TestAppInstallationDoesNotRequireDevelopmentDiskGuard(t *testing.T) {
	t.Parallel()
	i, d, reqs := fixture(t)
	i.CheckSpace = nil
	p := approved(t, i, reqs)
	if err := i.Run(context.Background(), "operation", p); err != nil {
		t.Fatal(err)
	}
	if len(d.installs) != len(reqs) {
		t.Fatal("approved components not installed", d.installs)
	}
	j, err := i.Snapshot()
	if err != nil || j.Status != Ready {
		t.Fatal("installation did not finish", j, err)
	}
}

func TestActivateFirstRuntimeReceiptRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, status, phase string
		matching, supersede bool
	}{
		{name: "pre-mutation rejection", status: "rejected", phase: "pre_mutation", supersede: true},
		{name: "check matching pre-mutation rejection", status: "rejected", phase: "pre_mutation", matching: true},
		{name: "legacy rejection", status: "rejected"},
		{name: "post-mutation rejection", status: "rejected", phase: "post_mutation"},
		{name: "approved mismatch", status: "approved"},
		{name: "stopping mismatch", status: "stopping"},
		{name: "starting mismatch", status: "starting"},
		{name: "unknown result mismatch", status: "result_unknown"},
		{name: "unknown result match", status: "result_unknown", matching: true},
		{name: "approved retry", status: "approved", matching: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared := newReadOnlyRuntimeFixture(t)
			prepared.Resources = filepath.Join(prepared.HostHome, "installation", "runtime")
			config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(prepared.StoreRoot, "first-install-activation.json")
			existing := FirstActivationRequest{
				Schema: 1, StoreID: config.First.StoreID, Operation: "first-original",
				Reference: FirstGenerationReference{ID: "profile", Revision: 1},
				Digest:    strings.Repeat("a", 64), Revision: 1, Status: tc.status, Phase: tc.phase,
			}
			writeBootstrapTestJSON(t, path, existing)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Continue through the real receipt path without launching a runtime.
			lock, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			reference, digest, revision := existing.Reference, existing.Digest, existing.Revision
			if !tc.matching {
				reference.Revision++
				digest = strings.Repeat("b", 64)
				revision++
			}
			err = ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
			if tc.supersede || (tc.matching && tc.status == "approved") {
				if !errors.Is(err, supervisor.ErrUpgradeLocked) {
					t.Fatalf("activation did not proceed to startup: %v", err)
				}
			} else if tc.matching && tc.phase == "pre_mutation" {
				if !errors.Is(err, ErrFirstActivationRejected) {
					t.Fatalf("matching rejection could not be reconciled: %v", err)
				}
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("acknowledged pre_mutation rejection should be cleared for same-revision retry, got stat err=%v", statErr)
				}
				// Retrying with the exact same (reference, digest, revision) must now create a fresh operation.
				retryErr := ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
				if !errors.Is(retryErr, supervisor.ErrUpgradeLocked) {
					t.Fatalf("same-revision retry after pre_mutation rejection did not proceed: %v", retryErr)
				}
				return
			} else if err == nil || err.Error() != "原启用操作尚待核对，未创建另一项操作" {
				t.Fatalf("activation did not refuse the retained receipt: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.supersede {
				if !bytes.Equal(before, after) {
					t.Fatal("activation changed the retained receipt")
				}
				return
			}
			var got FirstActivationRequest
			if err := json.Unmarshal(after, &got); err != nil {
				t.Fatal(err)
			}
			suffix, ok := strings.CutPrefix(got.Operation, "first-")
			id, err := hex.DecodeString(suffix)
			if !ok || err != nil || len(id) != 16 || got.Operation == existing.Operation {
				t.Fatalf("invalid replacement operation ID: %q", got.Operation)
			}
			want := FirstActivationRequest{
				Schema: 1, StoreID: existing.StoreID, Operation: got.Operation,
				Reference: reference, Digest: digest, Revision: revision, Status: "approved",
			}
			if got != want {
				t.Fatalf("replacement receipt = %+v, want %+v", got, want)
			}
		})
	}
}

func TestFirstProgressRequiresAppliedGenerationAndDurableClientReceipt(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "library")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, value any) {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	storeID := strings.Repeat("a", 32)
	write(filepath.Join(root, "store-identity.json"), StoreReceipt{Schema: 1, StoreID: storeID, SourceCommit: "fixed", OwnerID: "synthetic-owner", KeyID: "synthetic-key", StorageInitialized: true})
	configPath := filepath.Join(parent, "runtime.json")
	first := &FirstInstallation{Schema: 1, StoreID: storeID, Setup: true}
	config := map[string]any{"first_install": first, "official_data": root, "service_commit": "fixed", "token_file": filepath.Join(root, "owner.token"), "generation_file": filepath.Join(root, "generation.json"), "generation_mode": "agent_bridge", "model": "synthetic-model"}
	write(configPath, config)
	state := map[string]any{"schema_version": 1, "initialization_completed_at": "2026-11-18T02:00:00Z", "first_used_date": "2026-11-18", "first_used_timezone": "UTC"}
	write(filepath.Join(root, "client-state.json"), state)
	assertComplete := func(expected bool, expectError bool) {
		t.Helper()
		complete, err := FirstInitializationComplete(configPath)
		if complete != expected || (err != nil) != expectError {
			t.Fatalf("complete=%v error=%v", complete, err)
		}
	}
	assertComplete(false, false) // An old client date cannot bypass setup.
	first.Setup = false
	write(configPath, config)
	assertComplete(false, false) // No generation receipt yet.
	generation := map[string]any{"schema_version": 2, "active": nil, "profiles": map[string]any{"candidate": []any{map[string]any{"revision": 1, "profile": map[string]any{"mode": "agent_bridge", "model": "synthetic-model"}}}}}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(false, false) // Saving a profile is not activation.
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 2}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(false, true)
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 1}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(true, false)
	state["initialization_completed_at"] = "2026-11-18T02:00:00"
	write(filepath.Join(root, "client-state.json"), state)
	assertComplete(false, true) // Completion requires an explicit timezone.
	if step, err := FirstWizardStep(configPath); err != nil || step != 2 {
		t.Fatal(step, err)
	}
	if err := SaveFirstWizardStep(configPath, 3); err != nil {
		t.Fatal(err)
	}
	if step, err := FirstWizardStep(configPath); err != nil || step != 3 {
		t.Fatal(step, err)
	}
	write(filepath.Join(root, "first-install-wizard.json"), firstWizardProgress{Schema: 1, StoreID: "another-store", Step: 3})
	if _, err := FirstWizardStep(configPath); err == nil {
		t.Fatal("foreign wizard receipt accepted")
	}
}

func TestFirstWizardStageBeta2Compat(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	wizard := filepath.Join(config.Root, "first-install-wizard.json")
	assertState := func(step int, stage string) {
		t.Helper()
		if got, err := ReadFirstWizardState(prepared.ConfigPath); err != nil || got != (FirstWizardState{Step: step, Stage: stage}) {
			t.Fatal(got, err)
		}
	}
	assertState(3, WizardStageConnectAndEnable)
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 2})
	assertState(3, WizardStageConnectAndEnable)
	if got, err := FirstWizardStep(prepared.ConfigPath); got != 3 || err != nil {
		t.Fatal(got, err)
	}
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 1})
	assertState(2, WizardStagePrepareEnv)
	for i, stage := range []string{WizardStageSelectAgent, WizardStagePrepareEnv, WizardStageConnectAndEnable} {
		if err := SaveFirstWizardState(prepared.ConfigPath, i+1, stage); err != nil {
			t.Fatal(err)
		}
		assertState(i+1, stage)
	}
	if err := SaveFirstWizardState(prepared.ConfigPath, 2, "unknown"); err == nil {
		t.Fatal("invalid stage accepted")
	}
	client := filepath.Join(config.Root, "client-state.json")
	if err := os.WriteFile(client, []byte("client state"), 0600); err != nil {
		t.Fatal(err)
	}
	assertDeferred := func(want bool) {
		t.Helper()
		if got, err := FirstSetupDeferred(prepared.ConfigPath); got != want || err != nil {
			t.Fatal(got, err)
		}
	}
	assertDeferred(false)
	if err := SaveFirstSetupDeferred(prepared.ConfigPath); err != nil {
		t.Fatal(err)
	}
	assertDeferred(true)
	writeBootstrapTestJSON(t, filepath.Join(config.Root, firstSetupDeferredFilename), firstSetupDeferredReceipt{Schema: 1, StoreID: "foreign", Deferred: true})
	if _, err := FirstSetupDeferred(prepared.ConfigPath); err == nil {
		t.Fatal("foreign deferred receipt accepted")
	}
	for range 2 {
		if err := ClearFirstSetupDeferred(prepared.ConfigPath); err != nil {
			t.Fatal(err)
		}
		assertDeferred(false)
	}
	if data, err := os.ReadFile(client); string(data) != "client state" || err != nil {
		t.Fatal(string(data), err)
	}
}

type progressTestTransport func(*http.Request) (*http.Response, error)

func (fn progressTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type progressTestReader func([]byte) (int, error)

func (fn progressTestReader) Read(b []byte) (int, error) { return fn(b) }

func TestInstallProgressThrottlingAndMirrorReset(t *testing.T) {
	t.Run("throttle and completion", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var events []InstallProgress
			ctx := WithInstallProgress(t.Context(), func(p InstallProgress) { events = append(events, p) })
			progressComponent(ctx, "embedding", true)
			progressStage(ctx, "probing")
			progressAttempt(ctx, "downloading", "https://first.example/file", 1, 1)
			tracker := progressTracker(ctx)
			tracker.setLength(-1)
			reader := installProgressReader{strings.NewReader("abcdef"), tracker}
			b := make([]byte, 1)
			_, _ = reader.Read(b)
			time.Sleep(DefaultProgressThrottle - time.Millisecond)
			_, _ = reader.Read(b)
			if len(events) != 3 || !events[2].Indeterminate || events[2].BytesTotal != 0 {
				t.Fatalf("early ticks or incorrect unknown length: %+v", events)
			}
			time.Sleep(time.Millisecond)
			_, _ = reader.Read(b)
			_, _ = reader.Read(b)
			if len(events) != 4 || events[3].BytesDone != 3 || events[3].BytesPerSec <= 0 {
				t.Fatalf("expected one timed tick: %+v", events)
			}
			_, _ = io.Copy(io.Discard, reader)
			tracker.finishTransfer(6, false)
			progressStage(ctx, "verifying")
			if len(events) != 6 || events[4].BytesDone != 6 || events[5].Stage != "verifying" {
				t.Fatalf("completion or transition was throttled: %+v", events)
			}
		})
	})

	t.Run("mirror retry and cached batch", func(t *testing.T) {
		root := t.TempDir()
		journal := filepath.Join(root, "installation.json")
		if err := os.WriteFile(journal, []byte("retained journal"), 0600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1234, 0)
		if err := os.Chtimes(journal, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "artifact")
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(testArtifact)))
		if err := os.WriteFile(target, []byte(testArtifact), 0600); err != nil {
			t.Fatal(err)
		}
		var events []InstallProgress
		ctx := WithInstallProgressInterval(t.Context(), 0, func(p InstallProgress) {
			events = append(events, p)
			info, err := os.Stat(journal)
			if err != nil || !info.ModTime().Equal(stamp) {
				t.Fatalf("download tick modified the journal: %v, %v", info, err)
			}
		})
		progressBatch(ctx, 2*int64(len(testArtifact)))
		if err := fetchArchive(ctx, "https://cached.example/file", digest, target); err != nil {
			t.Fatal(err)
		}
		cached := events[len(events)-1]
		if cached.BytesDone != int64(len(testArtifact)) || cached.NetworkBytesDownloaded != 0 {
			t.Fatalf("cache hit progress = %+v", cached)
		}
		old := artifactHTTPClientFactory
		t.Cleanup(func() { artifactHTTPClientFactory = old })
		artifactHTTPClientFactory = func(context.Context) *http.Client {
			return &http.Client{Transport: progressTestTransport(func(req *http.Request) (*http.Response, error) {
				if ua := req.UserAgent(); ua != "Memlane/0.1.0-beta.3" {
					t.Fatalf("unexpected User-Agent: %q", ua)
				}
				r := strings.NewReader(testArtifact)
				response := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(r)}
				if req.URL.Host == "first.example" {
					response.Body = io.NopCloser(progressTestReader(func(b []byte) (int, error) {
						if r.Len() == len(testArtifact) {
							return r.Read(b[:3])
						}
						return 0, io.ErrUnexpectedEOF
					}))
				}
				return response, nil
			})}
		}
		target = filepath.Join(root, "second-artifact")
		candidates := []ArtifactCandidate{
			{URL: "https://first.example/file", SHA256: digest},
			{URL: "https://second.example/file", SHA256: digest},
		}
		if _, err := fetchArtifactCandidates(ctx, candidates, func(ArtifactCandidate) string { return target }); err != nil {
			t.Fatal(err)
		}
		base := int64(len(testArtifact))
		var partial, reset bool
		for _, p := range events {
			if p.Mirror == "first.example" && p.FallbackAttempt == 1 && p.BytesDone == base+3 && p.BytesPerSec > 0 {
				partial = p.NetworkBytesDownloaded == 3
			}
			if p.Mirror == "second.example" {
				reset = p.BytesDone == base && p.BytesPerSec == 0 && p.FallbackAttempt == 2 &&
					p.FallbackTotal == 2 && p.Indeterminate && p.NetworkBytesDownloaded == 3
				break
			}
		}
		last := events[len(events)-1]
		if !partial || !reset || last.BytesDone != base*2 || last.BytesTotal != base*2 || last.NetworkBytesDownloaded != base+3 {
			t.Fatalf("incorrect mirror reset or batch totals: %+v", events)
		}
		progressComponent(ctx, "next component", true)
		progressAttempt(ctx, "downloading", "https://next.example/file", 1, 1)
		if err := fetchArchive(ctx, "https://next.example/file", digest, filepath.Join(root, "third-artifact")); err != nil {
			t.Fatal(err)
		}
		var previous int64
		for _, p := range events {
			if p.NetworkBytesDownloaded < previous {
				t.Fatalf("network bytes decreased from %d to %d", previous, p.NetworkBytesDownloaded)
			}
			previous = p.NetworkBytesDownloaded
		}
		if previous != 2*base+3 {
			t.Fatalf("network bytes after component change = %d, want %d", previous, 2*base+3)
		}
	})
}

func TestInstallProgressSyncElapsedStopsWithCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []InstallProgress
		ctx := WithInstallProgress(t.Context(), func(p InstallProgress) { events = append(events, p) })
		progressComponent(ctx, "runtime", true)
		stop := progressSync(ctx, "uv pip sync", "https://pypi.org/simple/", 2, 3)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		stop()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(events) != 2 {
			t.Fatalf("expected initial and one elapsed update: %+v", events)
		}
		p := events[1]
		if p.Stage != "syncing" || p.Detail != "uv pip sync" || p.Mirror != "pypi.org" || p.FallbackAttempt != 2 ||
			p.FallbackTotal != 3 || !p.Indeterminate || p.Elapsed != time.Second || p.ElapsedMs != 1000 {
			t.Fatalf("unexpected sync update: %+v", p)
		}
	})
}

func runtimeSyncTestDriver(t *testing.T, syncScript string) RuntimeDriver {
	t.Helper()
	uv := fakePython(t, `
case "$4 $5" in
	"venv --no-project") exit 0 ;;
	"pip sync") `+syncScript+` ;;
	*) exit 42 ;;
esac`)
	return RuntimeDriver{
		Lock:   []byte("# empty test lock\n"),
		Python: func(context.Context) (string, error) { return "/usr/bin/python3", nil },
		UV:     func(context.Context) (string, error) { return uv, nil },
	}
}

func TestRuntimeInstallProgressRecordsPipSyncAcrossRetries(t *testing.T) {
	driver := runtimeSyncTestDriver(t, `
		if [ ! -f first-sync ]; then
			touch first-sync
			exit 19
		fi
		exit 0`)
	driver.DownloadSource = DownloadSourceChina
	req := Requirement{ID: "runtime", Digest: driver.Digest(), Destination: filepath.Join(workerTestRoot(t), "runtime")}
	var events []InstallProgress
	ctx := WithInstallProgress(t.Context(), func(p InstallProgress) { events = append(events, p) })
	if err := driver.Install(ctx, req); err != nil {
		t.Fatal(err)
	}
	progressComponent(ctx, "next-component", true)
	progressStage(ctx, "ready")
	var venv, firstSync, retry bool
	for _, p := range events {
		switch p.Detail {
		case "uv venv":
			if p.RuntimeSyncRan {
				t.Fatalf("venv creation marked as pip sync: %+v", p)
			}
			venv = true
		case "uv pip sync":
			if !p.RuntimeSyncRan || p.NetworkBytesDownloaded != 0 {
				t.Fatalf("pip sync progress = %+v", p)
			}
			firstSync = firstSync || p.FallbackAttempt == 1
			retry = retry || p.FallbackAttempt == 2
		}
	}
	last := events[len(events)-1]
	if !venv || !firstSync || !retry || last.Component != "next-component" || !last.RuntimeSyncRan {
		t.Fatalf("expected sync tracking to survive retry and component change: %+v", events)
	}
}

func TestFirstMemoryGuideFollowsWizardAndStaysDismissedOnRestart(t *testing.T) {
	cfg := newReadOnlyRuntimeFixture(t).ConfigPath
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatalf("existing installation opened first memory guide: %v %v", got, err)
	}
	if err := SaveFirstWizardStep(cfg, 2); err != nil {
		t.Fatal(err)
	}
	since, err := FirstMemoryGuideSince(cfg)
	if err != nil || since.IsZero() {
		t.Fatal(since, err)
	}
	if err := SaveFirstWizardStep(cfg, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.Equal(since) {
		t.Fatal(got, err)
	}
	if err := DismissFirstMemoryGuide(cfg, since.Add(time.Second)); err == nil {
		t.Fatal("dismissed a different guide")
	}
	if err := DismissFirstMemoryGuide(cfg, since); err != nil {
		t.Fatal(err)
	}
	if err := SaveFirstWizardStep(cfg, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatal(got, err)
	}
}
