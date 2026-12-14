package bootstrap

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/zwhu/memlane/internal/runtimeassets"
)

func TestPrepareRuntimeResourcesLockFreeWhenStaged(t *testing.T) {
	installer := installerLock{Root: filepath.Join(privateTestRoot(t), "installation")}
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
		for _, name := range []string{".cache", "build"} {
			requireMissing(t, filepath.Join(staged, name))
		}
	})
	target := filepath.Join(staged, piExtensionPath)
	requireNoError(t, os.Remove(target))
	requireNoError(t, os.Symlink(t.TempDir(), target))
	_, err = prepare()
	requireTest(t, err != nil, "staging accepted a symlinked resource")
}

func TestRuntimeResourcesRejectModifiedFiles(t *testing.T) {
	root := filepath.Join(privateTestRoot(t), "resources")
	assets := testRuntimeAssets("# fixed prompt")
	for _, name := range []string{piExtensionPath, "engine/prompts/runtime.txt"} {
		t.Run(name, func(t *testing.T) {
			directory, err := PrepareRuntimeResources(t.Context(), root, assets)
			requireNoError(t, err)
			file := filepath.Join(directory, name)
			writeTestText(t, file, "// modified")
			_, err = PrepareRuntimeResources(t.Context(), root, assets)
			requireTest(t, err != nil, "modified asset accepted", name)
			requireFileContent(t, file, []byte("// modified"))
			writeTestText(t, file, string(assets[name].Data))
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
	requireFileContent(t, filepath.Join(first, piExtensionPath), assets[piExtensionPath].Data)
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
	requireNoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(piExtensionPath)), 0700))
	writeTestText(t, filepath.Join(source, piExtensionPath), "export {}")
	assets := os.DirFS(source)
	before, err := os.ReadDir(source)
	requireNoError(t, err)
	hash, err := BundledRuntimeHash(assets)
	requireTest(t, err == nil && len(hash) == 16, hash, err)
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

func TestPrepareRuntimeResourcesPreservesEmbeddedFiles(t *testing.T) {
	root := filepath.Join(privateTestRoot(t), "installation")
	dir, err := PrepareRuntimeResources(t.Context(), root, runtimeassets.FS)
	requireNoError(t, err)
	requireNoError(t, fs.WalkDir(runtimeassets.FS, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		staged := filepath.Join(dir, path)
		info, err := os.Lstat(staged)
		requireNoError(t, err)
		wantMode := fs.FileMode(0600)
		if entry.IsDir() {
			wantMode = fs.ModeDir | 0700
		} else {
			requireFileContent(t, staged, readFixtureAsset(runtimeassets.FS, path))
		}
		requireEqual(t, info.Mode(), wantMode)
		return nil
	}))
	assets := nativeTestAssets()
	assets["unexpected-link"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("target")}
	_, err = PrepareRuntimeResources(t.Context(), root, assets)
	requireTest(t, err != nil, "accepted non-regular asset")
}

func verifyPreparedRuntimeResources(destination string, assets fs.FS) bool {
	actual, err := os.ReadFile(filepath.Join(destination, piExtensionPath))
	return err == nil && bytes.Equal(actual, readFixtureAsset(assets, piExtensionPath))
}

func readFixtureAsset(assets fs.FS, path string) []byte {
	raw, _ := fs.ReadFile(assets, path)
	return raw
}
