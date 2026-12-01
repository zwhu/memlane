package domain

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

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

func openPrivateSQLite(path string, immediate bool) (*sql.DB, error) {
	absPath, err := sqliteAbsolutePath(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		return nil, fmt.Errorf("create SQLite directory: %w", err)
	}
	preInfo, err := prepareSQLiteFile(absPath)
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := prepareSQLiteFile(absPath + suffix); err != nil {
			return nil, err
		}
	}

	q := url.Values{"_pragma": {
		"busy_timeout=" + strconv.Itoa(DefaultSQLiteBusyTimeoutMS),
		"foreign_keys=ON",
		"journal_mode=WAL",
		"journal_size_limit=" + strconv.Itoa(DefaultSQLiteJournalSizeLimit),
		"synchronous=NORMAL",
	}}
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
	if err := db.Ping(); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize SQLite: %w", err), db.Close())
	}

	if err := verifySQLiteFiles(absPath, preInfo); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func prepareSQLiteFile(path string) (_ os.FileInfo, err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open SQLite file %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("SQLite entry %q must be a regular file", path)
	}
	return info, f.Chmod(0o600)
}

// An independent descriptor close can release SQLite's POSIX record locks.
func verifySQLiteFiles(path string, expected os.FileInfo) error {
	dirFD, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)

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
		if suffix == "" && expected != nil {
			exp, ok := expected.Sys().(*syscall.Stat_t)
			if !ok || int64(st.Dev) != int64(exp.Dev) || uint64(st.Ino) != uint64(exp.Ino) {
				return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
			}
		}
		if st.Mode&0o777 == 0o600 {
			continue
		}

		if err := unix.Fchmodat(dirFD, name, 0o600, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		var updated unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &updated, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if updated.Mode&unix.S_IFMT != unix.S_IFREG || updated.Mode&0o777 != 0o600 ||
			updated.Dev != st.Dev || updated.Ino != st.Ino {
			return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
		}
	}
	return nil
}
