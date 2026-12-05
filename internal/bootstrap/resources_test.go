package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

func TestPrepareRuntimeResourcesLockFreeWhenStaged(t *testing.T) {
	installer := aiinstaller.Installer{Root: filepath.Join(privateTestRoot(t), "installation")}
	assets := testRuntimeAssets("# bundled launcher")
	prepare := func() (string, error) { return PrepareRuntimeResources(t.Context(), installer.Root, assets) }
	wantBusy := func() {
		t.Helper()
		dir, err := prepare()
		requireErrorIs(t, err, ErrPreparationBusy)
		requireTest(t, dir == "", "unexpected staged directory", dir)
	}
	withInstallationLock(t, installer, wantBusy)
	staged, err := prepare()
	requireNoError(t, err)
	withInstallationLock(t, installer, func() {
		reused, err := prepare()
		requireEqual(t, reused, staged)
		requireNoError(t, err)
		for _, name := range []string{".cache", "build/disk-cleanup"} {
			dir := filepath.Join(staged, name)
			requireNoError(t, os.Remove(dir))
			wantBusy()
			requireNoError(t, os.Mkdir(dir, 0700))
		}
	})
	cleanup := filepath.Join(staged, "build/disk-cleanup")
	requireNoError(t, os.Remove(cleanup))
	requireNoError(t, os.Symlink(t.TempDir(), cleanup))
	requireTest(t, !verifyPreparedRuntimeResources(staged, assets), "verified a symlinked runtime workspace")
	_, err = prepare()
	requireTest(t, err != nil, "staging accepted a symlinked runtime workspace")
}

func TestRuntimeResourcesRejectChangedAndExtraModules(t *testing.T) {
	root := filepath.Join(privateTestRoot(t), "resources")
	assets := testRuntimeAssets("# fixed adapter\n")
	assets["engine/components.json"] = &fstest.MapFile{Data: []byte("{}")}
	prepare := func() (string, error) { return PrepareRuntimeResources(t.Context(), root, assets) }
	directory, err := prepare()
	requireNoError(t, err)
	same, err := prepare()
	requireNoError(t, err)
	requireEqual(t, same, directory)
	for _, tc := range []struct{ name, path, content string }{
		{"extra", "engine/prompts/extra.txt", "# foreign import"},
		{"changed", "engine/prompts/runtime.txt", "# modified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(directory, tc.path)
			writeTestText(t, file, tc.content)
			_, err := prepare()
			requireTest(t, err != nil, "modified resources accepted")
			requireFileContent(t, file, []byte(tc.content))
			requireNoError(t, os.Remove(file))
		})
	}
}

func TestRuntimeResourcesVersionChangesDoNotRewritePreviousGeneration(t *testing.T) {
	parent := privateTestRoot(t)
	root := filepath.Join(parent, "resources")
	assets := testRuntimeAssets("# first")
	first, err := PrepareRuntimeResources(context.Background(), root, assets)
	requireNoError(t, err)
	assets["engine/prompts/runtime.txt"].Data = []byte("# second")
	second, err := PrepareRuntimeResources(context.Background(), root, assets)
	requireTest(t, err == nil && first != second, first, second, err)
	requireFileContent(t, filepath.Join(first, "engine/prompts/runtime.txt"), []byte("# first"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PrepareRuntimeResources(ctx, root, assets); err == nil {
		t.Fatal("cancel ignored")
	}
}

func TestBundledRuntimeHashReadOnly(t *testing.T) {
	root := privateTestRoot(t)
	source := filepath.Join(root, "source")
	requireNoError(t, os.Mkdir(source, 0700))
	writeTestText(t, filepath.Join(source, "manifest.json"), "{}")
	assets := os.DirFS(source)
	before, err := os.ReadDir(source)
	requireNoError(t, err)
	full, err := bundledRuntimeSHA256(assets)
	requireTest(t, err == nil && len(full) == 64, full, err)
	hash, err := BundledRuntimeHash(assets)
	requireTest(t, err == nil && hash == full[:16], hash, err)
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

func TestPrepareRuntimeResourcesStagesNativeAssetsAndRejectsPython(t *testing.T) {
	root := filepath.Join(privateTestRoot(t), "installation")
	assets := nativeTestAssets()
	dir, err := PrepareRuntimeResources(t.Context(), root, assets)
	requireNoError(t, err)
	for name, want := range assets {
		got, err := os.ReadFile(filepath.Join(dir, name))
		requireTestf(t, err == nil && string(got) == string(want.Data), "materialized %s = %q, %v", name, got, err)
	}
	for _, name := range []string{"unexpected.py", "engines/cognee/test_runner.py"} {
		bad := nativeTestAssets()
		bad[name] = &fstest.MapFile{Data: []byte("# unexpected")}
		if _, err := PrepareRuntimeResources(t.Context(), root, bad); err == nil || err.Error() != "unexpected python runtime asset" {
			t.Fatalf("accepted Python asset %s: %v", name, err)
		}
	}
}
