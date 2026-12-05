package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zwhu/memlane/core/domain"
)

func TestProspectiveStoreRoot(t *testing.T) {
	home := privateTestRoot(t)
	t.Setenv("HOME", home)
	config, err := DefaultRuntimeConfig()
	requireNoError(t, err)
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
	requireNoError(t, os.MkdirAll(legacy, 0o700))
	assertStore(config, current)
	if _, err := PrepareDefaultStoreParent(current); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(current))
	requireTestf(t, err == nil && info.Mode().Perm() == 0o700, "default parent is not private: %v, %v", info, err)
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparing the parent created the library: %v", err)
	}
	requireNoError(t, os.Mkdir(current, 0o700))
	legacyHome := filepath.Join(filepath.Dir(current), "library")
	requireNoError(t, os.Mkdir(legacyHome, 0700))
	for _, library := range []string{legacy, legacyHome} {
		writeTestText(t, filepath.Join(library, "cache.db"), "legacy")
	}
	assertStore(config, current)
	for _, library := range []string{legacy, legacyHome} {
		requireFileContent(t, filepath.Join(library, "cache.db"), []byte("legacy"))
	}
	requireNoError(t, os.Chmod(filepath.Dir(current), 0o755))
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
	requireNoError(t, os.MkdirAll(legacy, 0o700))
	writeTestText(t, sentinel, "existing content")
	alias := filepath.Join(home, "alias")
	requireNoError(t, os.Symlink(legacy, alias))

	caseVariant := filepath.Join(parent, "Library", "sub")
	paths := []string{legacy, parent, alias, filepath.Join(alias, "sub")}
	if runtime.GOOS == "darwin" {
		paths = append(paths, filepath.Join(parent, "Library"), filepath.Join(parent, "LIBRARY", "sub"))
	}
	for _, root := range paths {
		if err := domain.ValidateStorePath(t.Context(), root, ""); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("CheckNativeStoreLocation(%q) = %v, want historical-store conflict", root, err)
		}
	}

	for _, marker := range []string{filepath.Join("system", "databases", "cache.db"), "cognee_db"} {
		root := privateTestRoot(t)
		path := filepath.Join(root, marker)
		requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		writeTestText(t, path, "legacy")
		if err := domain.ValidateStorePath(t.Context(), root, ""); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("checkNativeStoreLocation with marker %q = %v", marker, err)
		}
	}

	if runtime.GOOS == "darwin" {
		assets := nativeTestAssets()
		env, err := localRuntimeEnvironment(t.Context(), filepath.Join(home, "runtime.json"), assets,
			EnvironmentOptions{Root: filepath.Join(home, "components")}, firstRuntimeConfig{}, false)
		requireNoError(t, err)
		if _, err := env.InitializeStore(t.Context(), caseVariant, "", assets); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("InitializeStore(%q) = %v, want historical-store conflict", caseVariant, err)
		}
		if _, err := os.Lstat(caseVariant); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("initialization created %q or it could not be checked: %v", caseVariant, err)
		}
	}
	entries, err := os.ReadDir(legacy)
	requireTestf(t, err == nil && len(entries) == 1 && entries[0].Name() == "sentinel", "legacy directory entries changed: %v, %v", entries, err)
	requireFileContent(t, sentinel, []byte("existing content"))
	if err := domain.ValidateStorePath(t.Context(), filepath.Join(parent, "library-native"), ""); err != nil {
		t.Fatalf("separate native store rejected: %v", err)
	}
}

func TestInitializeNativeStoreReusesIdentityAndToken(t *testing.T) {
	parent := privateTestRoot(t)
	env := environment{Options: EnvironmentOptions{Root: filepath.Join(parent, "components")},
		plan: Plan{Items: []Item{{Observation: Observation{Status: Available}}}},
	}
	root := filepath.Join(parent, "library")
	first, err := env.InitializeStore(t.Context(), root, "", nativeTestAssets())
	requireNoError(t, err)
	token, err := readFirstRuntimeSecretFile(first.TokenFile)
	requireNoError(t, err)
	second, err := env.InitializeStore(t.Context(), root, "", nativeTestAssets())
	if err != nil || first != second || second.Receipt.SourceCommit != "native" ||
		second.Receipt.OwnerID != "native-local" || second.Receipt.KeyID != "native-local" || !second.Receipt.StorageInitialized {
		t.Fatalf("native receipt changed on retry: %+v, %v", second, err)
	}
	if again, err := readFirstRuntimeSecretFile(second.TokenFile); err != nil || !bytes.Equal(again, token) {
		t.Fatalf("owner token changed on retry: %v", err)
	}
}

func TestInitializeNativeStoreRejectsLegacyLocations(t *testing.T) {
	home := privateTestRoot(t)
	t.Setenv("HOME", home)
	env := environment{Options: EnvironmentOptions{Root: filepath.Join(home, "components")},
		plan: Plan{Items: []Item{{Observation: Observation{Status: Available}}}},
	}
	legacy := filepath.Join(home, ".memlane", "library")
	if _, err := env.InitializeStore(t.Context(), legacy, "", nativeTestAssets()); err == nil {
		t.Fatal("native initialization accepted the legacy default library")
	}
	for _, marker := range []string{"cognee_db", "cache.db", "system/databases/cognee_db", "cognee.lancedb", "cognee_graph_kuzu"} {
		root := privateTestRoot(t)
		path := filepath.Join(root, marker)
		requireNoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		writeTestText(t, path, "legacy")
		if _, err := env.InitializeStore(t.Context(), root, "", nativeTestAssets()); err == nil {
			t.Fatalf("native initialization accepted legacy marker %s", marker)
		}
		requireFileContent(t, path, []byte("legacy"))
		if _, err := os.Stat(filepath.Join(root, ".memlane-first-store.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy library claimed: %v", err)
		}
	}
}
func TestFirstStoreNeverCreatesAnotherLibraryForExistingDailyEnvironment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "must-not-create")
	env := environment{Options: EnvironmentOptions{Root: root, ProtectedStore: "/existing/daily"}}
	if _, err := env.InitializeStore(context.Background(), filepath.Join(root, "new-library"), "", nil); err == nil {
		t.Fatal("existing daily environment created a second store")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("existing store guard mutated state")
	}
}
