package domain

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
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
	var limit int
	if err := db.QueryRow("PRAGMA journal_size_limit").Scan(&limit); err != nil || limit != 4*1024*1024 {
		t.Fatalf("WAL journal size limit = %d, err = %v", limit, err)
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

func TestOpenPrivateSQLiteVerificationKeepsLocks(t *testing.T) {
	const probePath = "MEMLANE_TEST_SQLITE_LOCK_PATH"
	if path := os.Getenv(probePath); path != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			f, err := os.Open(path + suffix)
			if err != nil {
				t.Fatal(err)
			}
			lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 1}
			err = syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock)
			f.Close()
			if err != nil || lock.Type != syscall.F_WRLCK {
				t.Fatalf("%s lock was released: %+v, %v", suffix, lock, err)
			}
		}
		return
	}

	path := filepath.Join(t.TempDir(), "database")
	db, err := OpenPrivateSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE test (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	var dirSt, mainSt unix.Stat_t
	if err := unix.Stat(filepath.Dir(path), &dirSt); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(path, &mainSt); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Lstat(path + suffix)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s permissions: %v, %v", suffix, info, err)
		}
		f, err := os.OpenFile(path+suffix, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 1}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifySQLiteFiles(path, &dirSt, &mainSt); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenPrivateSQLiteVerificationKeepsLocks$")
	cmd.Env = append(os.Environ(), probePath+"="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock probe: %v\n%s", err, output)
	}
}

func TestOpenPrivateSQLiteRejectsSymlinkParentWithoutWrites(t *testing.T) {
	targetDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(targetDir, linkDir); err != nil {
		t.Fatal(err)
	}
	existingSub := filepath.Join(targetDir, "existing")
	if err := os.Mkdir(existingSub, 0o700); err != nil {
		t.Fatal(err)
	}
	files := []string{"database", "memlane.sqlite3"}
	for _, dir := range []string{targetDir, existingSub} {
		for _, name := range files {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("untouched"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"database", filepath.Join("sub", "database"), filepath.Join("existing", "database")} {
		path := filepath.Join(linkDir, name)
		db, err := OpenPrivateSQLite(path)
		if db != nil {
			db.Close()
		}
		if !errors.Is(err, unix.ELOOP) {
			t.Errorf("OpenPrivateSQLite(%q) = %v, want ELOOP", path, err)
		}
	}
	for _, dir := range []string{linkDir, filepath.Join(linkDir, "existing")} {
		path := filepath.Join(dir, "memlane.sqlite3")
		store, err := OpenStore(path)
		if store != nil {
			store.Close()
		}
		if !errors.Is(err, unix.ELOOP) {
			t.Errorf("OpenStore(%q) = %v, want ELOOP", path, err)
		}
	}

	for _, dir := range []string{targetDir, existingSub} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		wantCount := len(files)
		if dir == targetDir {
			wantCount++
		}
		if len(entries) != wantCount {
			t.Errorf("unexpected entries in %s: %v", dir, entries)
		}
		for _, name := range files {
			path := filepath.Join(dir, name)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil || info.Mode() != 0o644 || string(data) != "untouched" {
				t.Errorf("%s changed: mode=%v, data=%q, err=%v", path, info.Mode(), data, err)
			}
		}
	}
}
