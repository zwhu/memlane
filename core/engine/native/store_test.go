package native

import (
	"os"
	"path/filepath"
	"testing"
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
