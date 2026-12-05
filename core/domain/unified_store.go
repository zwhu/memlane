package domain

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed unified_schema.sql
var unifiedSchema string

const UnifiedSchemaVersion = 30

type UnifiedStore = Store

// Store owns the pools lent to its WriteCoordinator.
type Store struct {
	*WriteCoordinator
	path            string
	publicationGate chan struct{}
}

func (s *UnifiedStore) Close() error {
	return errors.Join(s.Reader().Close(), s.Writer().Close())
}

func OpenUnifiedStore(path string) (*UnifiedStore, error) {
	ctx := context.Background()
	path, err := sqliteAbsolutePath(path)
	if err != nil {
		return nil, err
	}
	if err := privatesqlite.CheckPath(path); err != nil {
		return nil, err
	}
	if err := rejectV30HistoricalRoot(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if filepath.Base(path) == v30DomainName {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(path), v30JournalName)); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("unified migration publication is pending: %w", ErrConflict)
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, ErrInvalidArgument
		}
		db, err := openUnifiedReader(path, false)
		if err != nil {
			return nil, err
		}
		err = unifiedVersion(ctx, db, true)
		if err := errors.Join(err, db.Close()); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	writer, err := openPrivateSQLite(path, true, "temp_store=MEMORY", "cache_size=-16384")
	if err != nil {
		return nil, err
	}
	if err := InitUnifiedSchema(ctx, writer); err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	reader, err := openUnifiedReader(path, false)
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	return &Store{WriteCoordinator: NewWriteCoordinator(writer, reader), path: path, publicationGate: make(chan struct{}, 1)}, nil
}

func (s *Store) WriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withPublicationGuard(ctx, nil, func() error { return s.WriteCoordinator.WriteTx(ctx, fn) })
}

// The older publication callbacks invoke engine writes through SQLiteHandles.
// Keep Store mutations excluded while letting the engine take the writer.
func (s *Store) withPublicationGuard(ctx context.Context, check, publish func() error) error {
	select {
	case s.publicationGate <- struct{}{}:
		defer func() { <-s.publicationGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return publish()
}

func openUnifiedReader(path string, immutable bool) (*sql.DB, error) {
	q := url.Values{"mode": {"ro"}, "_pragma": {
		"foreign_keys=ON", "query_only=ON", "journal_size_limit=4194304",
		"busy_timeout=5000", "temp_store=MEMORY", "cache_size=-16384",
	}}
	if immutable {
		q.Set("immutable", "1")
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

func unifiedVersion(ctx context.Context, db sqlReader, allowEmpty bool) error {
	var version, objects int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == UnifiedSchemaVersion {
		return nil
	}
	if allowEmpty && version == 0 {
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
			return err
		}
		if objects == 0 {
			return nil
		}
	}
	return fmt.Errorf("unsupported unified schema version %d: %w", version, ErrConflict)
}

// InitUnifiedSchema initializes an empty database through the configured writer.
func InitUnifiedSchema(ctx context.Context, writer *sql.DB) error {
	return transact(ctx, writer, nil, func(tx *sql.Tx) error {
		if err := unifiedVersion(ctx, tx, true); err != nil {
			return err
		}
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version == UnifiedSchemaVersion {
			var covering bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM pragma_index_info('idx_memories_superseded') WHERE name='superseded_by_id')`).Scan(&covering); err != nil || covering {
				return err
			}
			return execSQL(ctx, tx, `DROP INDEX IF EXISTS idx_memories_superseded;
 CREATE INDEX idx_memories_superseded
 ON memories(dataset_id, sort_ts_desc_key ASC, id ASC, title, superseded_by_id, lifecycle_state)
 WHERE lifecycle_state='superseded';`)
		}
		if err := execSQL(ctx, tx, unifiedSchema); err != nil {
			return err
		}
		return execSQL(ctx, tx, "PRAGMA user_version = 30")
	})
}

// SQLiteHandles lends the shared pools and transaction coordinator to the engine.
func (s *UnifiedStore) SQLiteHandles() *WriteCoordinator { return s.WriteCoordinator }

// IsUnifiedDatabase probes the SQLite marker without opening the legacy store.
func IsUnifiedDatabase(ctx context.Context, path string) (bool, error) {
	if info, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	} else if !info.Mode().IsRegular() {
		return false, ErrInvalidArgument
	}
	db, err := openUnifiedReader(path, false)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var version int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_READONLY_ROLLBACK {
		// Retain legacy hot-journal recovery through the existing read-only preflight.
		version, err = readStoreVersion(ctx, path)
	}
	return version >= UnifiedSchemaVersion, err
}

func (s *UnifiedStore) Path() string { return s.path }
