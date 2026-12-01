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
	file, err := os.OpenFile(absPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create SQLite file: %w", err)
	}
	preInfo, err := secureSQLiteFile(file, nil)
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := secureSQLitePath(absPath+suffix, nil); err != nil {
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

	if err := secureSQLitePath(absPath, preInfo); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := secureSQLitePath(absPath+suffix, nil); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	return db, nil
}

func secureSQLitePath(path string, expected os.FileInfo) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if expected == nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open SQLite file %q: %w", path, err)
	}
	_, err = secureSQLiteFile(f, expected)
	return err
}

func secureSQLiteFile(f *os.File, expected os.FileInfo) (_ os.FileInfo, err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || expected != nil && !os.SameFile(expected, info) {
		return nil, fmt.Errorf("invalid or replaced SQLite file %q", f.Name())
	}
	return info, f.Chmod(0o600)
}
