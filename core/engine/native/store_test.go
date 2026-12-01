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
	existingSub := filepath.Join(targetDir, "existing")
	must(t, os.Mkdir(existingSub, 0o700))
	const name = "memory.sqlite3"
	for _, dir := range []string{targetDir, existingSub} {
		sentinel := filepath.Join(dir, name)
		must(t, os.WriteFile(sentinel, []byte("untouched"), 0o644))
		must(t, os.Chmod(sentinel, 0o644))
	}
	for _, dir := range []string{linkDir, filepath.Join(linkDir, "sub"), filepath.Join(linkDir, "existing")} {
		path := filepath.Join(dir, name)
		store, err := OpenStore(t.Context(), path, 1)
		if store != nil {
			store.Close()
		}
		if !errors.Is(err, unix.ELOOP) {
			t.Errorf("OpenStore(%q) = %v, want ELOOP", path, err)
		}
	}
	for _, dir := range []string{targetDir, existingSub} {
		sentinel := filepath.Join(dir, name)
		entries, err := os.ReadDir(dir)
		must(t, err)
		wantCount := 1
		if dir == targetDir {
			wantCount++
		}
		if len(entries) != wantCount {
			t.Errorf("unexpected entries in %s: %v", dir, entries)
		}
		info, err := os.Stat(sentinel)
		must(t, err)
		data, err := os.ReadFile(sentinel)
		must(t, err)
		if info.Mode() != 0o644 || string(data) != "untouched" {
			t.Errorf("%s changed: mode=%v, data=%q", sentinel, info.Mode(), data)
		}
	}
}
