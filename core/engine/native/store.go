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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := privateFiles(path); err != nil {
		return nil, err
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
		err = privateFiles(path)
	}
	if err == nil {
		err = s.VerifyExtensions(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func privateFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := chmod0600(path + suffix)
		if err != nil && !(suffix != "" && os.IsNotExist(err)) {
			return err
		}
	}
	return nil
}
func chmod0600(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("native SQLite entry %q must be a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("native SQLite entry %q changed during open", path)
	}
	return f.Chmod(0600)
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
	return errors.Join(err, privateFiles(s.path))
}
func (s *sqliteStore) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.closeErr = errors.Join(s.checkpoint(ctx), s.readerDB.Close(), s.writerDB.Close(), privateFiles(s.path))
	})
	return s.closeErr
}
