package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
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
	current := filepath.Join(home, ".memlane", "library")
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
	assertStore(config, legacy)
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
	if _, err := ProspectiveStoreRoot(config); err == nil {
		t.Fatal("resolved two distinct library locations")
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(current, legacy); err != nil {
		t.Fatal(err)
	}
	assertStore(config, current)
	if err := os.Chmod(filepath.Dir(current), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ProspectiveStoreRoot(config); err == nil {
		t.Fatal("accepted a non-private default parent")
	}
	assertStore(custom, filepath.Join(filepath.Dir(custom), "library"))
}
