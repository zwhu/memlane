package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
)

func openMigrationSQLite(path, mode string) (*sql.DB, error) {
	q := url.Values{"mode": {mode}, "_pragma": {"busy_timeout=5000"}}
	if mode == "ro" {
		q.Add("_pragma", "query_only=ON")
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func snapshotLegacyFiles(source, destination string, names []string) ([]string, error) {
	stats := make(map[string]os.FileInfo)
	for _, name := range names {
		if info, err := os.Lstat(filepath.Join(source, name)); err == nil {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("legacy file %s is not regular: %w", name, ErrInvalidArgument)
			}
			stats[name] = info
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	var copied []string
	for _, name := range names {
		if info := stats[name]; info != nil {
			if err := copyLegacyFile(filepath.Join(source, name), filepath.Join(destination, name), info); err != nil {
				return nil, fmt.Errorf("copy legacy file %s: %w", name, err)
			}
			copied = append(copied, name)
		}
	}
	for _, name := range names {
		before := stats[name]
		after, err := os.Lstat(filepath.Join(source, name))
		if before == nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || before == nil || !sameLegacyFile(before, after) {
			return nil, fmt.Errorf("legacy file %s changed during snapshot: %w", name, errors.Join(ErrConflict, err))
		}
	}
	return copied, nil
}

func sameLegacyFile(first, second os.FileInfo) bool {
	return os.SameFile(first, second) && first.Size() == second.Size() && first.ModTime().Equal(second.ModTime())
}

func copyLegacyFile(source, destination string, before os.FileInfo) error {
	fd, err := syscall.Open(source, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	in := os.NewFile(uintptr(fd), source)
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !sameLegacyFile(before, info) {
		return ErrConflict
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	return errors.Join(copyErr, out.Chmod(0o600), os.Chtimes(destination, info.ModTime(), info.ModTime()), out.Sync(), out.Close())
}

func removeMigrationSQLite(path string) error {
	var result error
	for _, suffix := range []string{"-wal", "-shm", ""} {
		// Unlink only files, never directories, even for stale temporary paths.
		if err := syscall.Unlink(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func checkpointMigrationDB(db *sql.DB) error {
	var busy, frames, checkpointed int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || frames != checkpointed {
		return fmt.Errorf("SQLite checkpoint incomplete: %w", ErrConflict)
	}
	return nil
}

func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func readStoreVersion(ctx context.Context, path string) (int, error) {
	version, err := legacymigrate.ReadDomainVersion(ctx, path)
	if errors.Is(err, legacymigrate.ErrConflict) {
		return version, errors.Join(ErrConflict, err)
	}
	return version, err
}
