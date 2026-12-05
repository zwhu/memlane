package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

func TestUpgradeCleanupPlansAndAppliesSafely(t *testing.T) {
	root := t.TempDir()
	compRoot := filepath.Join(root, "components")
	storeRoot := filepath.Join(root, "library-native")
	installRoot := filepath.Join(compRoot, "installation")
	activeRuntime := filepath.Join(installRoot, "runtime-0123456789abcdef")
	retiredRuntime := filepath.Join(installRoot, "runtime-fedcba9876543210")
	unrelatedDir := filepath.Join(installRoot, "other-data")
	for _, d := range []string{activeRuntime, retiredRuntime, unrelatedDir, storeRoot} {
		requireNoError(t, os.MkdirAll(d, 0o700))
	}
	storeDB := filepath.Join(storeRoot, "memlane.sqlite3")
	writeTestText(t, storeDB, "sqlite")

	opts := UpgradeCleanupOptions{
		ComponentRoot:     compRoot,
		StoreRoot:         storeRoot,
		KeepRuntimeHashes: []string{"0123456789abcdef"},
	}

	plan, err := PlanUpgradeCleanup(opts)
	requireNoError(t, err)
	requireTestf(t, plan.NeedsCleanup && len(plan.RetiredRuntimeDirs) == 1 && plan.RetiredRuntimeDirs[0] == "runtime-fedcba9876543210", "unexpected plan: %+v", plan)
	requireTestf(t, plan.PlanSHA != "" && len(plan.InstallItems) != 0 && len(plan.CleanupItems) != 0 && len(plan.PreservedItems) != 0, "expected manifest lists and plan sha: %+v", plan)

	// Wrong reviewed SHA fails closed without deleting anything.
	if _, err := ApplyUpgradeCleanup(context.Background(), opts, "wrong-sha"); !errors.Is(err, ErrUpgradeCleanupPlanChanged) {
		t.Fatalf("expected ErrUpgradeCleanupPlanChanged, got %v", err)
	}

	res, err := ApplyUpgradeCleanup(context.Background(), opts, plan.PlanSHA)
	requireNoError(t, err)
	requireTestf(t, res.Applied && len(res.RemovedRuntimeDirs) == 1, "unexpected apply result: %+v", res)

	// Verify preserved assets are untouched.
	for _, preserved := range []string{
		activeRuntime,
		unrelatedDir,
		storeDB,
	} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("expected preserved path %q to exist: %v", preserved, err)
		}
	}
	if _, err := os.Stat(retiredRuntime); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected retired runtime %q to be removed, got %v", retiredRuntime, err)
	}

	// A second preview has no retired generations.
	after, err := PlanUpgradeCleanup(opts)
	requireNoError(t, err)
	requireTestf(t, len(after.RetiredRuntimeDirs) == 0, "expected no retired runtimes after cleanup, got %+v", after)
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

func TestInspectOwnerRuntimeStatusFiltersUpgradeReceipt(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	root := filepath.Join(prepared.HostHome, "components")
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	path, err := RuntimeUpgradeReceiptPath(root, prepared.ConfigPath)
	requireNoError(t, err)
	requireNoError(t, aiinstaller.PreparePrivateDir(filepath.Dir(path)))
	assets := testRuntimeAssets("new runtime")
	hash, err := BundledRuntimeHash(assets)
	requireNoError(t, err)
	for _, tc := range []struct {
		name, storeID, hash string
		assets              fs.FS
		attached            bool
	}{
		{"matching generation and store", config.First.StoreID, hash, assets, true},
		{"unknown bundled generation", config.First.StoreID, hash, nil, true},
		{"different generation", config.First.StoreID, "previous", assets, false},
		{"different store", "another-store", hash, assets, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := RuntimeUpgradeReceipt{
				Schema: 1, StoreID: tc.storeID, ToRuntimeHash: tc.hash, OwnerFingerprint: "verified-owner",
			}
			writeBootstrapTestJSON(t, path, receipt)
			status, err := InspectOwnerRuntimeStatus(t.Context(), prepared.ConfigPath, root, tc.assets)
			if err != nil || (status.UpgradeReceipt != nil) != tc.attached ||
				(tc.attached && *status.UpgradeReceipt != receipt) {
				t.Fatalf("attached upgrade receipt = %+v, %v; want attached=%t", status.UpgradeReceipt, err, tc.attached)
			}
			got, err := readUpgradeReceiptForTest(root, prepared.ConfigPath)
			requireTestf(t, err == nil && got == receipt, "retained upgrade receipt = %+v, %v; want %+v", got, err, receipt)
		})
	}
}

func TestInspectOwnerRuntimeStatusSurvivesCorruptUpgradeReceipt(t *testing.T) {
	t.Parallel()
	const token = "sk-upgrade-receipt-fixture"
	const oldHash = "1111111111111111"
	assets := testRuntimeAssets("new runtime")
	for _, mode := range []string{"corrupt JSON", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			prepared := newReadOnlyRuntimeFixture(t)
			component := filepath.Join(prepared.HostHome, "components-"+token)
			path, err := RuntimeUpgradeReceiptPath(component, prepared.ConfigPath)
			requireNoError(t, err)
			oldRuntime := filepath.Join(filepath.Dir(path), "runtime-"+oldHash)
			requireNoError(t, os.MkdirAll(oldRuntime, 0700))
			config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
			graphAssets := filepath.Join(oldRuntime, graphAssetsSuffix)
			config.GraphAssets, _ = json.Marshal(graphAssets)
			writeBootstrapTestJSON(t, prepared.ConfigPath, config)
			if mode == "corrupt JSON" {
				writeTestText(t, path, `{"token":"`+token+`",`)
			} else if err := os.Symlink(filepath.Join(prepared.HostHome, "missing-receipt"), path); err != nil {
				t.Fatal(err)
			}
			readStatus := func(t *testing.T) OwnerRuntimeStatus {
				t.Helper()
				status, err := InspectOwnerRuntimeStatus(t.Context(), prepared.ConfigPath, component, assets)
				requireTestf(t, err == nil, "inspect owner status: %v", err)
				requireTestf(t, status.UpgradeReceipt == nil && status.UpgradeReceiptError != "" && !strings.Contains(status.UpgradeReceiptError, token), "unexpected upgrade receipt diagnostics: receipt=%+v error=%q", status.UpgradeReceipt, status.UpgradeReceiptError)
				requireTest(t, status.GraphAssetsPath == graphAssets && status.GraphAssetsStale, "graph assets status was not populated")
				return status
			}
			status := readStatus(t)
			if status.State != "stopped" || status.OwnerLocked || status.HasReceipt || status.OwnerPID != 0 ||
				status.OwnerFingerprint != "" || status.RunningRuntimeHash != "" || status.StaleVersionDetected {
				t.Fatalf("unexpected stopped owner status: %+v", status)
			}
			t.Run("live owner", func(t *testing.T) {
				pid := os.Getpid()
				started, err := supervisor.ProcessStartTime(t.Context(), pid)
				if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
					t.Skipf("ps unavailable in sandbox: %v", err)
				}
				requireNoError(t, err)
				lock, err := supervisor.AcquireOwner(prepared.StoreRoot)
				requireNoError(t, err)
				defer lock.Release()
				defer lock.RemoveRecord()
				record := supervisor.OwnerRecord{
					PID: pid, Started: started, Phase: "ready", Config: prepared.ConfigPath,
					OfficialData: prepared.StoreRoot, ResourcesDir: oldRuntime, ResourcesHash: oldHash,
				}
				requireNoError(t, lock.WriteRecord(record))
				status := readStatus(t)
				if status.State != "stale_runtime" || !status.OwnerLocked || !status.HasReceipt || status.OwnerPID != pid ||
					status.OwnerFingerprint != supervisor.OwnerFingerprint(record) || status.RunningRuntimeHash != oldHash || !status.StaleVersionDetected {
					t.Fatalf("unexpected live owner status: %+v", status)
				}
			})
		})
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
	oldHash, err := BundledRuntimeHash(oldAssets)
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
	receipt, err := readUpgradeReceiptForTest(filepath.Dir(install), prepared.ConfigPath)
	if err != nil || !receipt.ZeroDownloads || receipt.FromRuntimeHash != oldHash || receipt.ToRuntimeHash != bundledHash ||
		receipt.OwnerFingerprint != supervisor.OwnerFingerprint(newOwner) || receipt.CompletedAt == "" {
		t.Fatalf("upgrade receipt = %+v, %v", receipt, err)
	}
	requireTestf(t, status.UpgradeReceipt != nil && *status.UpgradeReceipt == receipt, "status upgrade receipt = %+v, want %+v", status.UpgradeReceipt, receipt)

}

func readUpgradeReceiptForTest(componentRoot, configPath string) (RuntimeUpgradeReceipt, error) {
	path, err := RuntimeUpgradeReceiptPath(componentRoot, configPath)
	if err != nil {
		return RuntimeUpgradeReceipt{}, err
	}
	return readRuntimeUpgradeReceipt(path)
}
