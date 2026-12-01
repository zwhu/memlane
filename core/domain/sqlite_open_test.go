package domain

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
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
	mainInfo, err := os.Lstat(path)
	if err != nil {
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
	if err := verifySQLiteFiles(path, mainInfo); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenPrivateSQLiteVerificationKeepsLocks$")
	cmd.Env = append(os.Environ(), probePath+"="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock probe: %v\n%s", err, output)
	}
}
