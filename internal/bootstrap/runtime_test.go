package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller"
)

func TestFirstRuntimeLauncherEnvUsesNativeSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("MEMLANE_RUNTIME_RESOURCES", "/legacy/resources")

	want := []string{
		"HOME=" + home,
		"PATH=" + filepath.Join(home, ".local/bin") + ":/usr/bin:/bin",
		"LANG=en_US.UTF-8",
	}
	if got := firstRuntimeLauncherEnv(home); !slices.Equal(got, want) {
		t.Fatalf("launcher environment = %v, want %v", got, want)
	}
}

func privateTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	return root
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	requireNoError(t, err)
	return data
}

func mustLoadRuntimeConfig(t *testing.T, path string) firstRuntimeConfig {
	t.Helper()
	config, err := loadFirstRuntimeConfig(path)
	requireNoError(t, err)
	return config
}

func requireTest(t *testing.T, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Fatal(detail...)
	}
}

func requireTestf(t *testing.T, ok bool, format string, detail ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, detail...)
	}
}

func testRuntimeAssets(prompt string) fstest.MapFS {
	return fstest.MapFS{"engine/prompts/runtime.txt": {Data: []byte(prompt)}}
}

func withInstallationLock(t *testing.T, installer aiinstaller.Installer, check func()) {
	t.Helper()
	requireNoError(t, installer.WithLock(func() error { check(); return nil }))
}

func requireEqual[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func requireErrorIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func requireMissing(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	requireErrorIs(t, err, os.ErrNotExist)
}

func requireFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	if got := readTestFile(t, path); !bytes.Equal(got, want) {
		t.Fatalf("%s contents = %q, want %q", path, got, want)
	}
}

func writeTestText(t *testing.T, path, content string) {
	t.Helper()
	requireNoError(t, os.WriteFile(path, []byte(content), 0600))
}

func newRuntimePreparationFixture(t *testing.T) (FirstRuntime, *environment, fstest.MapFS) {
	t.Helper()
	prepared := newReadOnlyRuntimeFixture(t)
	root := filepath.Join(prepared.HostHome, "components")
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	config.GenerationFile = filepath.Join(prepared.StoreRoot, "generation.json")
	writeBootstrapTestJSON(t, prepared.ConfigPath, config)

	env := environment{
		Options: EnvironmentOptions{Root: root, ProtectedStore: prepared.StoreRoot},
		plan:    Plan{Items: []Item{{Observation: Observation{Status: Available}}}},
	}
	assets := fstest.MapFS{
		"engine/prompts/runtime.txt": {Data: []byte("# upgraded runtime")},
	}
	return prepared, &env, assets
}

func TestPrepareFirstRuntimeForUpgradePreservesConfig(t *testing.T) {
	t.Parallel()
	prepared, env, assets := newRuntimePreparationFixture(t)
	wantConfig := readTestFile(t, prepared.ConfigPath)
	got, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, assets, true)
	requireNoError(t, err)
	hash, err := BundledRuntimeHash(assets)
	requireNoError(t, err)
	if got.Resources != filepath.Join(env.installer().Root, "runtime-"+hash) || !verifyPreparedRuntimeResources(got.Resources, assets) ||
		got.ConfigPath != prepared.ConfigPath || got.StoreRoot != prepared.StoreRoot || got.HostHome == "" || !got.Plan.Complete() {
		t.Fatalf("unexpected upgrade preparation: %+v", got)
	}
	assertConfig := func(t *testing.T) {
		t.Helper()
		requireFileContent(t, prepared.ConfigPath, wantConfig)
	}
	assertConfig(t)
	if err := env.installer().WithLock(func() error {
		reused, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, assets, true)
		requireTestf(t, err == nil && reused.Resources == got.Resources, "upgrade preflight with installation.lock held = %+v, %v", reused, err)
		assertConfig(t)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("missing store identity", func(t *testing.T) {
		requireNoError(t, os.Remove(filepath.Join(prepared.StoreRoot, "store-identity.json")))
		if _, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, assets, true); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("upgrade accepted a store without its identity: %v", err)
		}
		assertConfig(t)
	})
	requireNoError(t, os.WriteFile(filepath.Join(got.Resources, "unexpected.py"), nil, 0600))
	requireTest(t, !verifyPreparedRuntimeResources(got.Resources, assets), "verified runtime generation with an unexpected module")
}

func TestInspectOwnerRuntimeStatusReadOnly(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	assets := testRuntimeAssets("new runtime")
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	component := filepath.Join(prepared.HostHome, "missing components")
	old := filepath.Join(component, "installation", "runtime-1111111111111111")
	config.GraphAssets, _ = json.Marshal(filepath.Join(old, graphAssetsSuffix))
	writeBootstrapTestJSON(t, prepared.ConfigPath, config)
	before := readTestFile(t, prepared.ConfigPath)
	status, err := InspectOwnerRuntimeStatus(context.Background(), prepared.ConfigPath, component, assets)
	requireTest(t, err == nil && status.State == "stopped" && status.GraphAssetsStale && !status.OwnerLocked && !status.HasReceipt, status, err)
	if _, err := os.Stat(component); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	requireFileContent(t, prepared.ConfigPath, before)
	if entries, err := os.ReadDir(prepared.StoreRoot); err != nil || len(entries) != 1 || entries[0].Name() != "store-identity.json" {
		t.Fatal(entries, err)
	}
	lock, err := supervisor.AcquireOwner(prepared.StoreRoot)
	requireNoError(t, err)
	defer lock.Release()
	status, err = InspectOwnerRuntimeStatus(context.Background(), prepared.ConfigPath, component, assets)
	requireTest(t, err == nil && status.State == "starting" && status.OwnerLocked && !status.HasReceipt, status, err)
}

func TestInspectOwnerRuntimeStatusReportsStaleLiveOwner(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	started, err := supervisor.ProcessStartTime(t.Context(), pid)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("ps unavailable in sandbox: %v", err)
	}
	requireNoError(t, err)
	prepared := newReadOnlyRuntimeFixture(t)
	component := filepath.Join(prepared.HostHome, "components")
	const oldHash = "1111111111111111"
	oldRuntime := filepath.Join(component, "installation", "runtime-"+oldHash)
	requireNoError(t, os.MkdirAll(oldRuntime, 0700))
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	graphPath := filepath.Join(oldRuntime, graphAssetsSuffix)
	config.GraphAssets, _ = json.Marshal(graphPath)
	writeBootstrapTestJSON(t, prepared.ConfigPath, config)
	lock, err := supervisor.AcquireOwner(prepared.StoreRoot)
	requireNoError(t, err)
	defer lock.Release()
	defer lock.RemoveRecord()
	record := supervisor.OwnerRecord{
		PID: pid, Started: started, Phase: "ready", Config: prepared.ConfigPath,
		OfficialData: prepared.StoreRoot, ResourcesDir: oldRuntime, ResourcesHash: oldHash,
	}
	requireNoError(t, lock.WriteRecord(record))
	status, err := InspectOwnerRuntimeStatus(t.Context(), prepared.ConfigPath, component, testRuntimeAssets("new runtime"))
	requireNoError(t, err)
	requireTest(t, status.GraphAssetsPath == graphPath && status.GraphAssetsStale, "graph assets status was not populated")
	if status.State != "stale_runtime" || !status.OwnerLocked || !status.HasReceipt || status.OwnerPID != pid ||
		status.OwnerFingerprint != supervisor.OwnerFingerprint(record) || status.RunningRuntimeHash != oldHash || !status.StaleVersionDetected {
		t.Fatalf("unexpected live owner status: %+v", status)
	}
}

func TestDetectOwnerRuntimeUsesNativeResourceRecord(t *testing.T) {
	root := privateTestRoot(t)
	install := filepath.Join(root, "installation")
	managed := filepath.Join(install, "runtime-1111111111111111")
	checkout := filepath.Join(root, "developer checkout")
	for _, dir := range []string{managed, checkout} {
		requireNoError(t, os.MkdirAll(dir, 0700))
	}
	rec := supervisor.OwnerRecord{ResourcesDir: managed, ResourcesHash: strings.Repeat("1", 64)}
	var status OwnerRuntimeStatus
	detectOwnerRuntime(&status, install, rec)
	requireTest(t, status.RunningRuntimeDir == managed && status.RunningRuntimeHash == "1111111111111111" && !status.DeveloperCheckout, status)
	rec.ResourcesHash = strings.Repeat("2", 64)
	status = OwnerRuntimeStatus{}
	detectOwnerRuntime(&status, install, rec)
	requireTest(t, status.RunningRuntimeDir == "" && status.RunningRuntimeHash == "", "accepted a mismatched resource hash", status)
	rec.ResourcesDir = checkout
	status = OwnerRuntimeStatus{}
	detectOwnerRuntime(&status, install, rec)
	requireTest(t, status.DeveloperCheckout && status.RunningRuntimeDir == "", status)
}

func TestRestartStaleRuntimeOwnerRejectsUnboundOwner(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	install := filepath.Join(prepared.HostHome, "installation")
	prepared.Resources = filepath.Join(install, "runtime-1111111111111111")
	requireNoError(t, os.Mkdir(install, 0700))
	ctx := context.Background()
	if _, err := RestartStaleRuntimeOwner(ctx, prepared, "", nil); err == nil {
		t.Fatal("empty fingerprint accepted")
	}
	lock, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
	requireNoError(t, err)
	if err := RestartStaleRuntimeOwnerDetached(ctx, prepared, "fingerprint", nil); !errors.Is(err, supervisor.ErrUpgradeLocked) {
		t.Fatal(err)
	}
	requireNoError(t, lock.Release())
	if _, err := RestartStaleRuntimeOwner(ctx, prepared, "fingerprint", nil); !errors.Is(err, supervisor.ErrOwnerFingerprintMismatch) {
		t.Fatal(err)
	}
	if _, err := os.Stat(prepared.Resources); !os.IsNotExist(err) {
		t.Fatal("resources unexpectedly changed", err)
	}
}

func TestVerifyRestartedRuntimeGeneration(t *testing.T) {
	t.Parallel()
	const bundledHash = "2222222222222222"
	for _, tc := range []struct {
		name string
		post OwnerRuntimeStatus
		ok   bool
	}{
		{name: "matching hash", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready", RunningRuntimeHash: bundledHash}, ok: true},
		{name: "starting", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "starting", RunningRuntimeHash: bundledHash}},
		{name: "stale graph assets", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready", GraphAssetsStale: true, RunningRuntimeHash: bundledHash}},
		{name: "wrong hash", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready", RunningRuntimeHash: "1111111111111111"}},
		{name: "missing hash", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready"}},
		{name: "unlocked", post: OwnerRuntimeStatus{HasReceipt: true, State: "ready", RunningRuntimeHash: bundledHash}},
		{name: "missing receipt", post: OwnerRuntimeStatus{OwnerLocked: true, State: "ready", RunningRuntimeHash: bundledHash}},
		{name: "developer checkout", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready", DeveloperCheckout: true, RunningRuntimeHash: bundledHash}},
		{name: "stale generation", post: OwnerRuntimeStatus{OwnerLocked: true, HasReceipt: true, State: "ready", StaleVersionDetected: true, RunningRuntimeHash: bundledHash}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyRestartedRuntimeGeneration(tc.post, bundledHash)
			if tc.ok {
				requireNoError(t, err)
			} else if err == nil || !strings.Contains(err.Error(), "restarted runtime generation mismatch") {
				t.Fatalf("expected generation mismatch, got %v", err)
			}
		})
	}
}

func TestRestartStaleRuntimeOwnerReplacesVerifiedOwner(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	_, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", nil)
	install := filepath.Join(prepared.HostHome, "components", "installation")
	oldAssets := testRuntimeAssets("# old runtime")
	newAssets := testRuntimeAssets("# new runtime")
	ctx := testContext(t, 20*time.Second)
	oldResources, err := PrepareRuntimeResources(ctx, install, oldAssets)
	requireNoError(t, err)
	prepared.Resources = oldResources
	if _, err := RefreshManagedGraphAssets(prepared.ConfigPath, install, prepared.Resources); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownRuntimeForTest(cleanup, prepared.ConfigPath)
	})
	requireNoError(t, StartFirstRuntimeDetached(ctx, prepared))
	oldOwner, err := supervisor.VerifyOwnerRecord(ctx, prepared.StoreRoot, prepared.ConfigPath)
	requireNoError(t, err)
	fingerprint := supervisor.OwnerFingerprint(oldOwner)
	installer := aiinstaller.Installer{Root: install}
	bundledHash, err := BundledRuntimeHash(newAssets)
	requireNoError(t, err)
	prepared.Resources = filepath.Join(install, "runtime-"+bundledHash)
	if err := installer.WithLock(func() error {
		handle, err := RestartStaleRuntimeOwner(ctx, prepared, fingerprint, newAssets)
		requireTestf(t, handle == nil && errors.Is(err, ErrPreparationBusy), "restart without staging while installation.lock held = %v, %v", handle, err)
		owner, err := supervisor.VerifyOwnerRecord(ctx, prepared.StoreRoot, prepared.ConfigPath)
		requireTestf(t, err == nil && supervisor.OwnerFingerprint(owner) == fingerprint, "unstaged restart disturbed existing owner: %+v, %v", owner, err)
		requireRuntimeReady(t, ctx, prepared.ConfigPath)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntimeResources(ctx, install, newAssets); err != nil {
		t.Fatal(err)
	}
	if err := installer.WithLock(func() error {
		handle, err := RestartStaleRuntimeOwner(ctx, prepared, fingerprint, newAssets,
			shortTestStop)
		requireTestf(t, err == nil && handle != nil && handle.Owned(), "restart with staged resources while installation.lock held = %v, %v", handle, err)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	newOwner, err := supervisor.VerifyOwnerRecord(ctx, prepared.StoreRoot, prepared.ConfigPath)
	requireTest(t, err == nil && supervisor.OwnerFingerprint(newOwner) != supervisor.OwnerFingerprint(oldOwner), newOwner, err)
	status, err := InspectOwnerRuntimeStatus(ctx, prepared.ConfigPath, filepath.Dir(install), newAssets)
	if err != nil || status.RunningRuntimeHash != status.BundledRuntimeHash || status.GraphAssetsStale ||
		status.GraphAssetsPath != filepath.Join(install, "runtime-"+status.BundledRuntimeHash, graphAssetsSuffix) {
		t.Fatal(status, err)
	}
}
