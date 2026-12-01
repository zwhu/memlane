package domain

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPrivateSQLiteRejectsSymlinks(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("database"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "database")
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte("untouched"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path+suffix); err != nil {
				t.Fatal(err)
			}
			if db, err := OpenPrivateSQLite(path); err == nil {
				db.Close()
				t.Fatal("opened a database with a symlink")
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "untouched" || info.Mode().Perm() != 0o644 {
				t.Fatalf("symlink target changed: mode=%o, data=%q, err=%v", info.Mode().Perm(), data, err)
			}
		})
	}
}

func TestOpenPrivateSQLitePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "database")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := OpenPrivateSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE test (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != 0o600 {
			t.Errorf("%s permissions = %v, want 0600", suffix, info.Mode())
		}
	}
}
