package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNativeOpenStoreRejectsSQLiteSymlinks(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("memory.sqlite3"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			db := filepath.Join(dir, "memory.sqlite3")
			target := filepath.Join(t.TempDir(), "old.db")
			must(t, os.WriteFile(target, []byte("untouched"), 0o644))
			must(t, os.Chmod(target, 0o644))
			must(t, os.Symlink(target, db+suffix))
			s, err := OpenStore(t.Context(), db, 1)
			if err == nil {
				s.Close()
				t.Fatal("opened a store with a SQLite symlink")
			}
			info, err := os.Stat(target)
			must(t, err)
			data, err := os.ReadFile(target)
			must(t, err)
			if info.Mode().Perm() != 0o644 || string(data) != "untouched" {
				t.Fatalf("target changed: mode=%o data=%q", info.Mode().Perm(), data)
			}
		})
	}
}

func TestNativeOpenStoreRejectsSymlinkParentWithoutWrites(t *testing.T) {
	targetDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(targetDir, linkDir))
	sentinel := filepath.Join(targetDir, "memory.sqlite3")
	must(t, os.WriteFile(sentinel, []byte("untouched"), 0o644))
	must(t, os.Chmod(sentinel, 0o644))
	for _, name := range []string{"memory.sqlite3", filepath.Join("sub", "memory.sqlite3")} {
		path := filepath.Join(linkDir, name)
		store, err := OpenStore(t.Context(), path, 1)
		if store != nil {
			store.Close()
		}
		if !errors.Is(err, unix.ELOOP) {
			t.Errorf("OpenStore(%q) = %v, want ELOOP", path, err)
		}
	}
	entries, err := os.ReadDir(targetDir)
	must(t, err)
	if len(entries) != 1 {
		t.Errorf("unexpected target entries: %v", entries)
	}
	info, err := os.Stat(sentinel)
	must(t, err)
	data, err := os.ReadFile(sentinel)
	must(t, err)
	if info.Mode() != 0o644 || string(data) != "untouched" {
		t.Errorf("sentinel changed: mode=%v, data=%q", info.Mode(), data)
	}
}
