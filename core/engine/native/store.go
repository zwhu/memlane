package native

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"
)

type sqliteStore struct {
	writerDB, readerDB *sql.DB
	path               string
	closed             atomic.Bool
	once               sync.Once
	closeErr           error
}

func OpenStore(ctx context.Context, path string, maxReadConns int) (Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	preInfo, err := prepareSQLiteFile(path)
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := prepareSQLiteFile(path + suffix); err != nil {
			return nil, err
		}
	}
	dsn := (&url.URL{Scheme: "file", Path: path}).String() + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(4194304)"
	writer, err := sql.Open("sqlite", dsn+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	reader, err := sql.Open("sqlite", dsn+"&mode=ro")
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	if maxReadConns <= 0 {
		maxReadConns = DefaultMaxReadConns
	}
	writer.SetMaxOpenConns(1)
	reader.SetMaxOpenConns(maxReadConns)
	reader.SetMaxIdleConns(maxReadConns)
	s := &sqliteStore{writerDB: writer, readerDB: reader, path: path}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, SchemaSQL)
		return err
	})
	if err == nil {
		err = verifySQLiteFiles(path, preInfo)
	}
	if err == nil {
		err = s.VerifyExtensions(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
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

func (s *sqliteStore) Writer() *sql.DB { return s.writerDB }
func (s *sqliteStore) Reader() *sql.DB { return s.readerDB }
func (s *sqliteStore) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.writerDB.BeginTx(ctx, nil)
		if err == nil {
			return finishTx(tx, fn)
		}
		var se *sqlite.Error
		if attempt >= 2 || !errors.As(err, &se) || se.Code()&255 != 5 {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func (s *sqliteStore) WithReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	tx, err := s.readerDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	return finishTx(tx, fn)
}
func finishTx(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *sqliteStore) VerifyExtensions(ctx context.Context) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var version string
		if err := tx.QueryRowContext(ctx, "SELECT vec_version()").Scan(&version); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_fts WHERE chunks_fts MATCH '"nativeextensionprobe"'`).Scan(&count); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT e.dims FROM embedding_spaces e JOIN dataset_embedding_state s ON e.id=s.active_space_id OR e.id=s.building_space_id`)
		if err != nil {
			return err
		}
		dimensions, err := collectRows(rows, func(rows *sql.Rows) (int, error) {
			var dim int
			err := rows.Scan(&dim)
			return dim, err
		})
		if err != nil {
			return err
		}
		for _, dims := range dimensions {
			table, err := vecTable(dims)
			if err != nil {
				return err
			}
			var id int64
			err = tx.QueryRowContext(ctx, "SELECT chunk_id FROM "+table+" LIMIT 1").Scan(&id)
			if err != nil && !isMissing(err) {
				return err
			}
		}
		return nil
	})
}
func (s *sqliteStore) CheckpointPassive(ctx context.Context) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	return s.checkpoint(ctx)
}
func (s *sqliteStore) checkpoint(ctx context.Context) error {
	var busy, frames, written int
	err := s.writerDB.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &written)
	if err != nil {
		err = fmt.Errorf("passive checkpoint: %w", err)
	}
	return errors.Join(err, verifySQLiteFiles(s.path, nil))
}
func (s *sqliteStore) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.closeErr = errors.Join(s.checkpoint(ctx), s.readerDB.Close(), s.writerDB.Close())
	})
	return s.closeErr
}
