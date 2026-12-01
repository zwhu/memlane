package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestPrepareRuntimeResourcesLockFreeWhenStaged(t *testing.T) {
	installer := Installer{Root: filepath.Join(privateTestRoot(t), "installation")}
	ctx := t.Context()
	assets := fstest.MapFS{"engine/prompts/runtime.txt": {Data: []byte("# bundled launcher")}}
	wantBusy := func() {
		t.Helper()
		if dir, err := PrepareRuntimeResources(ctx, installer.Root, assets); !errors.Is(err, ErrPreparationBusy) || dir != "" {
			t.Fatalf("prepare with lock held = %q, %v", dir, err)
		}
	}
	if err := installer.withLock(func() error {
		wantBusy()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	staged, err := PrepareRuntimeResources(ctx, installer.Root, assets)
	if err != nil {
		t.Fatal(err)
	}
	if err := installer.withLock(func() error {
		if dir, err := PrepareRuntimeResources(ctx, installer.Root, assets); err != nil || dir != staged {
			t.Fatalf("reuse with lock held = %q, %v; want %q", dir, err, staged)
		}
		for _, name := range []string{".cache", "build/disk-cleanup"} {
			dir := filepath.Join(staged, name)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			wantBusy()
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cleanup := filepath.Join(staged, "build/disk-cleanup")
	if err := os.Remove(cleanup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), cleanup); err != nil {
		t.Fatal(err)
	}
	if verifyPreparedRuntimeResources(staged, assets) {
		t.Fatal("verified a symlinked runtime workspace")
	}
	if _, err := PrepareRuntimeResources(ctx, installer.Root, assets); err == nil {
		t.Fatal("staging accepted a symlinked runtime workspace")
	}
}

func TestRuntimeResourcesRejectChangedAndExtraModules(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "resources")
	assets := fstest.MapFS{
		"engine/prompts/runtime.txt": {Data: []byte("# fixed adapter\n")},
		"engine/components.json":     {Data: []byte("{}")},
	}
	directory, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := PrepareRuntimeResources(context.Background(), root, assets); err != nil || same != directory {
		t.Fatal(same, err)
	}
	injected := filepath.Join(directory, "engine/prompts/extra.txt")
	if err := os.WriteFile(injected, []byte("# foreign import"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntimeResources(context.Background(), root, assets); err == nil {
		t.Fatal("extra import accepted")
	}
	if b, _ := os.ReadFile(injected); string(b) != "# foreign import" {
		t.Fatal("foreign material removed")
	}
	if err := os.Remove(injected); err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(directory, "engine/prompts/runtime.txt")
	if err := os.WriteFile(service, []byte("# modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRuntimeResources(context.Background(), root, assets); err == nil {
		t.Fatal("modified adapter accepted")
	}
	if b, _ := os.ReadFile(service); string(b) != "# modified" {
		t.Fatal("modified adapter replaced")
	}
}

func TestRuntimeResourcesVersionChangesDoNotRewritePreviousGeneration(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "resources")
	assets := fstest.MapFS{"engine/prompts/runtime.txt": {Data: []byte("# first")}}
	first, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil {
		t.Fatal(err)
	}
	assets["engine/prompts/runtime.txt"].Data = []byte("# second")
	second, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil || first == second {
		t.Fatal(first, second, err)
	}
	if b, _ := os.ReadFile(filepath.Join(first, "engine/prompts/runtime.txt")); string(b) != "# first" {
		t.Fatal("previous generation changed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PrepareRuntimeResources(ctx, root, assets); err == nil {
		t.Fatal("cancel ignored")
	}
}

func TestBundledRuntimeHashReadOnly(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "manifest.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	assets := os.DirFS(source)
	before, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	full, err := BundledRuntimeSHA256(assets)
	if err != nil || len(full) != 64 {
		t.Fatal(full, err)
	}
	hash, err := BundledRuntimeHash(assets)
	if err != nil || hash != full[:16] {
		t.Fatal(hash, err)
	}
	if after, err := os.ReadDir(source); err != nil || len(after) != len(before) || after[0].Name() != before[0].Name() {
		t.Fatal(after, err)
	}
	if after, err := os.ReadDir(root); err != nil || len(after) != 1 {
		t.Fatal(after, err)
	}
	dir, err := PrepareRuntimeResources(context.Background(), filepath.Join(root, "installation"), assets)
	if got, ok := RuntimeHashFromDir(dir); err != nil || !ok || got != hash {
		t.Fatal(dir, got, err)
	}
}

func TestRefreshManagedGraphAssetsCAS(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(root, "installation")
	next := filepath.Join(install, "runtime-0123456789abcdef")
	if err := os.MkdirAll(next, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "runtime.json")
	old := filepath.Join(install, "runtime-aaaaaaaaaaaaaaaa", graphAssetsSuffix)
	target := filepath.Join(next, graphAssetsSuffix)
	for _, tc := range []struct {
		path    string
		changed bool
	}{
		{old, true}, {"", true}, {target, false},
		{filepath.Join(root, "dev checkout", graphAssetsSuffix), false},
		{filepath.Join(root, "installation-other", "runtime-aaaaaaaaaaaaaaaa", graphAssetsSuffix), false},
	} {
		original := fmt.Sprintf(`{"graph_assets":%q,"other":{"count":9007199254740993,"id":"kept"}}`, tc.path)
		if err := os.WriteFile(config, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := RefreshManagedGraphAssets(config, install, next)
		if got != tc.changed || err != nil {
			t.Fatal(tc, got, err)
		}
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if !got && string(raw) != original {
			t.Fatal("unchanged config rewritten")
		}
		if got && (!strings.Contains(string(raw), fmt.Sprintf("%q", target)) || !strings.Contains(string(raw), "9007199254740993") || !strings.HasSuffix(string(raw), "\n")) {
			t.Fatal(string(raw))
		}
	}
	linked := filepath.Join(install, "runtime-bbbbbbbbbbbbbbbb")
	if err := os.Symlink(next, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshManagedGraphAssets(config, install, linked); err == nil {
		t.Fatal("linked runtime accepted")
	}
}

func TestRefreshManagedGraphAssetsConcurrentCalls(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(root, "installation")
	next := filepath.Join(install, "runtime-0123456789abcdef")
	config := filepath.Join(root, "runtime.json")
	writeBootstrapTestJSON(t, config, map[string]any{"graph_assets": ""})
	type result struct {
		changed bool
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			changed, err := RefreshManagedGraphAssets(config, install, next)
			results <- result{changed, err}
		}()
	}
	changes := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.changed {
			changes++
		}
	}
	if changes != 1 {
		t.Fatal("expected one write, got", changes)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "runtime.json" {
		t.Fatal(entries, err)
	}
}

func TestFirstStoreNeverCreatesAnotherLibraryForExistingDailyEnvironment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "must-not-create")
	env := environment{Options: EnvironmentOptions{Root: root, ProtectedStore: "/existing/daily"}}
	if _, err := env.InitializeStore(context.Background(), filepath.Join(root, "new-library"), nil); err == nil {
		t.Fatal("existing daily environment created a second store")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("existing store guard mutated state")
	}
}

func TestPrepareRuntimeResourcesStagesNativeAssetsAndRejectsPython(t *testing.T) {
	root := filepath.Join(privateTestRoot(t), "installation")
	assets := nativeTestAssets()
	dir, err := PrepareRuntimeResources(t.Context(), root, assets)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range assets {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != string(want.Data) {
			t.Fatalf("materialized %s = %q, %v", name, got, err)
		}
	}
	for _, name := range []string{"unexpected.py", "engines/cognee/test_runner.py"} {
		bad := nativeTestAssets()
		bad[name] = &fstest.MapFile{Data: []byte("# unexpected")}
		if _, err := PrepareRuntimeResources(t.Context(), root, bad); err == nil || err.Error() != "unexpected python runtime asset" {
			t.Fatalf("accepted Python asset %s: %v", name, err)
		}
	}
}

func TestUpgradeCleanupPlansAndAppliesSafely(t *testing.T) {
	root := t.TempDir()
	compRoot := filepath.Join(root, "components")
	storeRoot := filepath.Join(root, "library-native")
	installRoot := filepath.Join(compRoot, "installation")
	activeRuntime := filepath.Join(installRoot, "runtime-0123456789abcdef")
	retiredRuntime := filepath.Join(installRoot, "runtime-fedcba9876543210")
	unrelatedDir := filepath.Join(installRoot, "other-data")
	for _, d := range []string{activeRuntime, retiredRuntime, unrelatedDir, storeRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	storeDB := filepath.Join(storeRoot, "memlane.sqlite3")
	if err := os.WriteFile(storeDB, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := UpgradeCleanupOptions{
		ComponentRoot:     compRoot,
		StoreRoot:         storeRoot,
		KeepRuntimeHashes: []string{"0123456789abcdef"},
	}

	plan, err := PlanUpgradeCleanup(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.NeedsCleanup || plan.LegacyPycCount != 0 || plan.LegacyPycacheDirs != 0 || len(plan.RetiredRuntimeDirs) != 1 || plan.RetiredRuntimeDirs[0] != "runtime-fedcba9876543210" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if plan.PlanSHA == "" || len(plan.InstallItems) == 0 || len(plan.CleanupItems) == 0 || len(plan.PreservedItems) == 0 {
		t.Fatalf("expected manifest lists and plan sha: %+v", plan)
	}

	// Wrong reviewed SHA fails closed without deleting anything.
	if _, err := ApplyUpgradeCleanup(context.Background(), opts, "wrong-sha"); !errors.Is(err, ErrUpgradeCleanupPlanChanged) {
		t.Fatalf("expected ErrUpgradeCleanupPlanChanged, got %v", err)
	}

	res, err := ApplyUpgradeCleanup(context.Background(), opts, plan.PlanSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Applied || res.RemovedPycCount != 0 || res.RemovedPycacheDirs != 0 || len(res.RemovedRuntimeDirs) != 1 {
		t.Fatalf("unexpected apply result: %+v", res)
	}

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
	if err != nil {
		t.Fatal(err)
	}
	if after.LegacyPycCount != 0 || len(after.RetiredRuntimeDirs) != 0 {
		t.Fatalf("expected 0 pyc and 0 retired runtimes after cleanup, got %+v", after)
	}
}

func privateTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}
