package domain

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

const (
	DefaultSQLiteJournalSizeLimit = 4 * 1024 * 1024
	DefaultSQLiteBusyTimeoutMS    = 5000
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("memlane_catalog_identity", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if raw, ok := args[0].(string); ok {
			return CatalogIdentityKey(raw), nil
		}
		return args[0], nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("memlane_has_operation_id", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, ok := args[0].(string)
		return ok && HasOperationID(raw), nil
	})
}

// OpenPrivateSQLite opens a private WAL database with one pooled connection.
func OpenPrivateSQLite(path string) (*sql.DB, error) {
	return openPrivateSQLite(path, false)
}

func sqliteAbsolutePath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", errors.New("SQLite path is empty")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve SQLite path: %w", err)
	}
	return absPath, nil
}

func openPrivateSQLite(path string, immediate bool, additionalPragmas ...string) (*sql.DB, error) {
	absPath, err := sqliteAbsolutePath(path)
	if err != nil {
		return nil, err
	}
	dirFD, preDir, err := ensureSQLiteDir(filepath.Dir(absPath))
	if err != nil {
		return nil, fmt.Errorf("prepare SQLite directory: %w", err)
	}
	preMain, err := prepareSQLiteFiles(dirFD, absPath)
	if err != nil {
		return nil, err
	}

	q := url.Values{"_pragma": {
		"busy_timeout=" + strconv.Itoa(DefaultSQLiteBusyTimeoutMS),
		"foreign_keys=ON",
		"journal_mode=WAL",
		"journal_size_limit=" + strconv.Itoa(DefaultSQLiteJournalSizeLimit),
		"synchronous=NORMAL",
	}}
	for _, pragma := range additionalPragmas {
		q.Add("_pragma", pragma)
	}
	if immediate {
		q.Set("_txlock", "immediate")
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := pingSQLite(db); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize SQLite: %w", err), db.Close())
	}

	if err := verifySQLiteFiles(absPath, &preDir, &preMain); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func pingSQLite(db *sql.DB) error {
	deadline := time.Now().Add(DefaultSQLiteBusyTimeoutMS * time.Millisecond)
	// A WAL lock upgrade can return SQLITE_BUSY immediately during database creation.
	for delay := 10 * time.Millisecond; ; delay = min(delay*2+5*time.Millisecond, 50*time.Millisecond) {
		err := db.Ping()
		if err == nil {
			return nil
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&0xff != 5 {
			return err
		}
		if remaining := time.Until(deadline); remaining > 0 {
			time.Sleep(min(delay, remaining))
		}
		if !time.Now().Before(deadline) {
			return err
		}
	}
}

const sqliteDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func normalizeDarwinRootPrefix(dir string) string {
	if runtime.GOOS == "darwin" {
		for _, prefix := range []string{"/tmp", "/var", "/etc"} {
			if dir == prefix || strings.HasPrefix(dir, prefix+"/") {
				if resolved, err := filepath.EvalSymlinks(prefix); err == nil && resolved == "/private"+prefix {
					return "/private" + dir
				}
			}
		}
	}
	return dir
}

func openChildDirNoFollow(parentFD int, name string) (int, error) {
	fd, err := unix.Openat(parentFD, name, sqliteDirFlags, 0)
	if errors.Is(err, unix.ENOTDIR) {
		var entry unix.Stat_t
		if unix.Fstatat(parentFD, name, &entry, unix.AT_SYMLINK_NOFOLLOW) == nil && entry.Mode&unix.S_IFMT == unix.S_IFLNK {
			err = unix.ELOOP
		}
	}
	return fd, err
}

func walkSQLiteDir(dir string, create bool) (int, unix.Stat_t, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	absDir = normalizeDarwinRootPrefix(filepath.Clean(absDir))
	curFD, err := unix.Open("/", sqliteDirFlags, 0)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	for _, seg := range strings.Split(strings.TrimPrefix(absDir, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		nextFD, err := openChildDirNoFollow(curFD, seg)
		if create && errors.Is(err, unix.ENOENT) {
			if mkErr := unix.Mkdirat(curFD, seg, 0o700); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(curFD)
				return -1, unix.Stat_t{}, mkErr
			}
			nextFD, err = openChildDirNoFollow(curFD, seg)
		}
		if err != nil {
			_ = unix.Close(curFD)
			return -1, unix.Stat_t{}, err
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}
	return statSQLiteDir(curFD, nil)
}

func openDirNoFollow(dir string) (int, unix.Stat_t, error) {
	return walkSQLiteDir(dir, false)
}

func ensureSQLiteDir(dir string) (int, unix.Stat_t, error) {
	return walkSQLiteDir(dir, true)
}

func statSQLiteDir(fd int, err error) (int, unix.Stat_t, error) {
	var st unix.Stat_t
	if err != nil {
		return -1, st, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return -1, unix.Stat_t{}, errors.Join(err, unix.Close(fd))
	}
	return fd, st, nil
}

func prepareSQLiteFiles(dirFD int, path string) (_ unix.Stat_t, err error) {
	defer func() { err = errors.Join(err, unix.Close(dirFD)) }()
	base := filepath.Base(path)
	main, err := prepareSQLiteFileAt(dirFD, path, base)
	if err != nil {
		return unix.Stat_t{}, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := prepareSQLiteFileAt(dirFD, path+suffix, base+suffix); err != nil {
			return unix.Stat_t{}, err
		}
	}
	return main, nil
}

func prepareSQLiteFileAt(dirFD int, fullPath, name string) (unix.Stat_t, error) {
	for attempt := 0; attempt < 8; attempt++ {
		var st unix.Stat_t
		err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			// Closing a descriptor for an existing file can release SQLite's POSIX locks.
			if st.Mode&unix.S_IFMT == unix.S_IFLNK {
				return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, unix.ELOOP)
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				return unix.Stat_t{}, fmt.Errorf("SQLite entry %q must be a regular file", fullPath)
			}
			if st.Mode&0o7777 != 0o600 {
				err := unix.Fchmodat(dirFD, name, 0o600, unix.AT_SYMLINK_NOFOLLOW)
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				if err != nil {
					return unix.Stat_t{}, err
				}
				var updated unix.Stat_t
				err = unix.Fstatat(dirFD, name, &updated, unix.AT_SYMLINK_NOFOLLOW)
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				if err != nil {
					return unix.Stat_t{}, err
				}
				if updated.Mode&unix.S_IFMT != unix.S_IFREG || updated.Mode&0o7777 != 0o600 ||
					updated.Dev != st.Dev || updated.Ino != st.Ino {
					return unix.Stat_t{}, fmt.Errorf("invalid or replaced SQLite file %q", fullPath)
				}
				st = updated
			}
			return st, nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, err)
		}

		fd, err := unix.Openat(dirFD, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, err)
		}
		statErr := unix.Fstat(fd, &st)
		if statErr == nil && st.Mode&0o7777 != 0o600 {
			statErr = unix.Fchmod(fd, 0o600)
		}
		closeErr := unix.Close(fd)
		if err := errors.Join(statErr, closeErr); err != nil {
			return unix.Stat_t{}, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return unix.Stat_t{}, fmt.Errorf("SQLite entry %q must be a regular file", fullPath)
		}
		return st, nil
	}
	return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, unix.EAGAIN)
}

// An independent descriptor close can release SQLite's POSIX record locks.
func verifySQLiteFiles(path string, expectedDir, expectedMain *unix.Stat_t) error {
	dirFD, dirSt, err := openDirNoFollow(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)

	if expectedDir != nil && (dirSt.Dev != expectedDir.Dev || dirSt.Ino != expectedDir.Ino) {
		return fmt.Errorf("invalid or replaced SQLite directory %q", filepath.Dir(path))
	}

	base := filepath.Base(path)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		name := base + suffix
		var st unix.Stat_t
		err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if suffix != "" && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
		}
		if suffix == "" && expectedMain != nil && (st.Dev != expectedMain.Dev || st.Ino != expectedMain.Ino) {
			return fmt.Errorf("invalid or replaced SQLite file %q", path)
		}
		if st.Mode&0o7777 == 0o600 {
			continue
		}

		if err := unix.Fchmodat(dirFD, name, 0o600, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		var updated unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &updated, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if updated.Mode&unix.S_IFMT != unix.S_IFREG || updated.Mode&0o7777 != 0o600 ||
			updated.Dev != st.Dev || updated.Ino != st.Ino {
			return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
		}
	}
	return nil
}
