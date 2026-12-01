package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestProspectiveStoreRoot(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	config, err := DefaultRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(home, ".memlane", "library-native")
	legacy := filepath.Join(filepath.Dir(config), "library")
	assertStore := func(config, want string) {
		t.Helper()
		if got, err := ProspectiveStoreRoot(config); err != nil || got != want {
			t.Fatalf("ProspectiveStoreRoot(%q) = %q, %v, want %q", config, got, err, want)
		}
	}
	assertStore(config, current)
	custom := filepath.Join(home, "isolated", "runtime.json")
	assertStore(custom, filepath.Join(filepath.Dir(custom), "library"))
	if _, err := os.Stat(filepath.Dir(current)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolution created a directory: %v", err)
	}
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	assertStore(config, current)
	if _, err := PrepareDefaultStoreParent(current); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(current))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("default parent is not private: %v, %v", info, err)
	}
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparing the parent created the library: %v", err)
	}
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyHome := filepath.Join(filepath.Dir(current), "library")
	if err := os.Mkdir(legacyHome, 0700); err != nil {
		t.Fatal(err)
	}
	for _, library := range []string{legacy, legacyHome} {
		if err := os.WriteFile(filepath.Join(library, "cache.db"), []byte("legacy"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	assertStore(config, current)
	for _, library := range []string{legacy, legacyHome} {
		if got, err := os.ReadFile(filepath.Join(library, "cache.db")); err != nil || string(got) != "legacy" {
			t.Fatalf("legacy library changed: %q, %v", got, err)
		}
	}
	if err := os.Chmod(filepath.Dir(current), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ProspectiveStoreRoot(config); err == nil {
		t.Fatal("accepted a non-private default parent")
	}
	assertStore(custom, filepath.Join(filepath.Dir(custom), "library"))
}

func TestCheckNativeStoreLocationRejectsLegacyOverlapCaseVariantsAndMarkers(t *testing.T) {
	home := privateTestRoot(t)
	t.Setenv("HOME", home)
	parent := filepath.Join(home, ".memlane")
	legacy := filepath.Join(parent, "library")
	sentinel := filepath.Join(legacy, "sentinel")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("existing content"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(legacy, alias); err != nil {
		t.Fatal(err)
	}

	const overlap = "原生日常库必须与旧版内容库分开"
	caseVariant := filepath.Join(parent, "Library", "sub")
	paths := []string{legacy, parent, alias, filepath.Join(alias, "sub")}
	if runtime.GOOS == "darwin" {
		paths = append(paths, filepath.Join(parent, "Library"), filepath.Join(parent, "LIBRARY", "sub"))
	}
	for _, root := range paths {
		if err := checkNativeStoreLocation(root); err == nil || err.Error() != overlap {
			t.Errorf("checkNativeStoreLocation(%q) = %v, want %q", root, err, overlap)
		}
	}

	for _, marker := range []string{filepath.Join("system", "databases", "cache.db"), "cognee_db"} {
		root := privateTestRoot(t)
		path := filepath.Join(root, marker)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("legacy"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkNativeStoreLocation(root); err == nil || err.Error() != "检测到旧版内容库，请使用独立的原生库目录" {
			t.Errorf("checkNativeStoreLocation with marker %q = %v", marker, err)
		}
	}

	if runtime.GOOS == "darwin" {
		assets := nativeTestAssets()
		env, err := localRuntimeEnvironment(t.Context(), filepath.Join(home, "runtime.json"), assets,
			EnvironmentOptions{Root: filepath.Join(home, "components")}, firstRuntimeConfig{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.InitializeStore(t.Context(), caseVariant, assets); err == nil || err.Error() != overlap {
			t.Errorf("InitializeStore(%q) = %v, want %q", caseVariant, err, overlap)
		}
		if _, err := os.Lstat(caseVariant); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("initialization created %q or it could not be checked: %v", caseVariant, err)
		}
	}
	entries, err := os.ReadDir(legacy)
	if err != nil || len(entries) != 1 || entries[0].Name() != "sentinel" {
		t.Fatalf("legacy directory entries changed: %v, %v", entries, err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "existing content" {
		t.Fatalf("legacy sentinel changed: %q, %v", got, err)
	}
	if err := checkNativeStoreLocation(filepath.Join(parent, "library-native")); err != nil {
		t.Fatalf("separate native store rejected: %v", err)
	}
}
