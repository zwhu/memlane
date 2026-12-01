package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zwhu/memlane"
)

func TestPrepareRuntimeResourcesLockFreeWhenStaged(t *testing.T) {
	installer := Installer{Root: filepath.Join(privateTestRoot(t), "installation")}
	ctx := t.Context()
	assets := fstest.MapFS{"engines/cognee/runner.py": {Data: []byte("# bundled launcher")}}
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
		"engines/cognee/service.py":      {Data: []byte("# fixed adapter\n")},
		"engines/cognee/test_service.py": {Data: []byte("# never materialize tests\n")},
		"engine/components.json":         {Data: []byte("{}")},
	}
	directory, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, "engines/cognee/test_service.py")); !os.IsNotExist(err) {
		t.Fatal("test module materialized", err)
	}
	if same, err := PrepareRuntimeResources(context.Background(), root, assets); err != nil || same != directory {
		t.Fatal(same, err)
	}
	injected := filepath.Join(directory, "engines/cognee/extra.py")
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
	service := filepath.Join(directory, "engines/cognee/service.py")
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
	assets := fstest.MapFS{"engines/cognee/service.py": {Data: []byte("# first")}}
	first, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil {
		t.Fatal(err)
	}
	assets["engines/cognee/service.py"].Data = []byte("# second")
	second, err := PrepareRuntimeResources(context.Background(), root, assets)
	if err != nil || first == second {
		t.Fatal(first, second, err)
	}
	if b, _ := os.ReadFile(filepath.Join(first, "engines/cognee/service.py")); string(b) != "# first" {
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

func fakeDependencyPython(t *testing.T, probeScript string) string {
	t.Helper()
	executable := fakePython(t, "if [ \"$#\" = 4 ]; then "+pythonVersionScript()+"; exit 0; fi\n"+probeScript)
	if bootstrapWarmDispatcher == "" {
		// Fallback warmup only when shared warm dispatcher is unavailable.
		if out, err := exec.Command(executable, "-I", "-B", "-c", "warmup").CombinedOutput(); err != nil {
			t.Fatalf("warm up fake python: %v (%s)", err, string(out))
		}
	}
	return executable
}

func TestDependencyProbeReportsDeterministicFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script, reason string
	}{
		{"wrong version", `echo '{"version":"old"}'`, "当前 Python 环境需要 Cognee 1.6.7"},
		{"native import", `echo '{"version":"1.6.7","error":"ImportError"}'`, "Cognee 或原生运行库加载失败：ImportError"},
		{"nonzero exit dyld", "printf 'dyld: Library not loaded: /Volumes/PrivateDisk/libssl.3.dylib\\n' >&2; exit 42", "exit_code=42）：动态库加载失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			python := fakeDependencyPython(t, tc.script)
			o, err := probeLocalCognee(context.Background(), python, "1.6.7")
			if err != nil || o.Status != Incompatible || o.transientTimeout || !strings.Contains(o.Reason, tc.reason) {
				t.Fatalf("unexpected probe result: %+v, %v", o, err)
			}
			if strings.Contains(o.Reason, "/Volumes/PrivateDisk") || strings.ContainsAny(o.Reason, "\r\n") {
				t.Fatalf("raw stderr path or newline leaked into reason: %q", o.Reason)
			}
		})
	}
}

func TestDependencyProbeRedactsStderrBeforePersistingPlan(t *testing.T) {
	t.Parallel()
	python := fakeDependencyPython(t, "printf 'dyld: Library not loaded: /Volumes/SecretMount/private.dylib\\nAuthorization: Bearer secret-tok\\nAPI_KEY=top-secret\\n/Users/alice/private\\nhttps://u:pw@host/p?k=secret\\n' >&2; exit 17")
	o, err := probeLocalCognee(context.Background(), python, "1.6.7")
	if err != nil || o.Status != Incompatible || o.transientTimeout || o.Reason != "Cognee 探测进程退出（exit_code=17）：动态库加载失败" {
		t.Fatalf("unexpected probe result: %+v, %v", o, err)
	}
	for _, secret := range []string{"/Volumes/SecretMount", "private.dylib", "secret-tok", "top-secret", "/Users/alice", "u:pw", "k=secret"} {
		if strings.Contains(o.Reason, secret) {
			t.Fatalf("secret %q leaked in observation reason: %q", secret, o.Reason)
		}
	}

}

func modelFixture(t *testing.T) (string, ModelSpec) {
	t.Helper()
	root := t.TempDir()
	data := []byte("synthetic model fixture")
	h := sha256.Sum256(data)
	s := ModelSpec{Schema: 1, Model: "synthetic/model", Dimensions: 3, Repositories: []ModelRepository{{Repo: "synthetic/model", Revision: strings.Repeat("a", 40), Files: []ModelFile{{Name: "model.onnx", SHA256: hex.EncodeToString(h[:]), DownloadBytes: int64(len(data)), URL: "https://invalid.example.test/no-network"}}}}}
	p := filepath.Join(modelSnapshot(root, s.Repositories[0]), "model.onnx")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	return root, s
}

func TestModelFilesArePinnedAndTamperingIsDetected(t *testing.T) {
	root, spec := modelFixture(t)
	if err := VerifyModelFiles(context.Background(), root, spec); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(modelSnapshot(root, spec.Repositories[0]), "model.onnx")
	if err := os.WriteFile(p, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyModelFiles(context.Background(), root, spec); err == nil {
		t.Fatal("modified model accepted")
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

func TestPackagedFirstStoreResources(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python required for packaged resource check")
	}
	if err := CheckFirstStoreResources(context.Background(), python, memlane.RuntimeAssets); err != nil {
		t.Fatal(err)
	}
	// Reproduce the original split resource package using the real scripts.
	partial := fstest.MapFS{}
	for _, name := range []string{
		"engines/cognee/first_install_store.py",
		"engines/cognee/__init__.py",
		"engine/coding-memory-components.json",
	} {
		data, err := fs.ReadFile(memlane.RuntimeAssets, name)
		if err != nil {
			t.Fatal(err)
		}
		partial[name] = &fstest.MapFile{Data: data}
	}
	if err := CheckFirstStoreResources(context.Background(), python, partial); err == nil || !strings.Contains(err.Error(), "ModuleNotFoundError: No module named 'engines.cognee.ladybug_extension'") {
		t.Fatalf("expected the missing packaged dependency error, got %v", err)
	}
}

func TestUpgradeCleanupPlansAndAppliesSafely(t *testing.T) {
	root := t.TempDir()
	compRoot := filepath.Join(root, "components")
	storeRoot := filepath.Join(root, "library")
	cogneeDir := filepath.Join(compRoot, "service-ec6f40859e5f2df9e7862dde27d580ac3268ed43")
	installRoot := filepath.Join(compRoot, "installation")

	// Create verified Cognee source tree with legacy .pyc/.pyo and a non-pyc sentinel file inside __pycache__.
	if err := os.MkdirAll(filepath.Join(cogneeDir, "cognee", "__pycache__"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cogneeDir, "cognee", "sub", "__pycache__"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cogneeDir, "cognee", "__init__.py"), []byte("# init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cogneeDir, "cognee", "__pycache__", "mod.cpython-312.pyc"), []byte("pyc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cogneeDir, "cognee", "sub", "__pycache__", "sub.pyo"), []byte("pyo"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Unexpected regular non-bytecode file inside __pycache__ must be preserved!
	keepInCache := filepath.Join(cogneeDir, "cognee", "sub", "__pycache__", "notes.txt")
	if err := os.WriteFile(keepInCache, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create one active runtime dir (kept), one retired runtime dir (cleaned), and one unrelated dir (kept).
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
		CogneeSourceDir:   cogneeDir,
		KeepRuntimeHashes: []string{"0123456789abcdef"},
	}

	plan, err := PlanUpgradeCleanup(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.NeedsCleanup || plan.LegacyPycCount != 2 || plan.LegacyPycacheDirs != 2 || len(plan.RetiredRuntimeDirs) != 1 || plan.RetiredRuntimeDirs[0] != "runtime-fedcba9876543210" {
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
	if !res.Applied || res.RemovedPycCount != 2 || res.RemovedPycacheDirs != 1 || len(res.RemovedRuntimeDirs) != 1 {
		t.Fatalf("unexpected apply result: %+v", res)
	}

	// Verify preserved assets are untouched.
	for _, preserved := range []string{
		filepath.Join(cogneeDir, "cognee", "__init__.py"),
		keepInCache,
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

	// Second plan is clean (only the non-empty __pycache__ containing notes.txt remains, wait: verify pyc count is 0).
	after, err := PlanUpgradeCleanup(opts)
	if err != nil {
		t.Fatal(err)
	}
	if after.LegacyPycCount != 0 || len(after.RetiredRuntimeDirs) != 0 {
		t.Fatalf("expected 0 pyc and 0 retired runtimes after cleanup, got %+v", after)
	}
}

func TestUpgradeCleanupRejectsSymlinkedCogneeSource(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "cognee"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "cognee", "__init__.py"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanUpgradeCleanup(UpgradeCleanupOptions{CogneeSourceDir: linkDir}); err == nil {
		t.Fatal("expected symlinked cognee source to be rejected")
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
