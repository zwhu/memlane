package domain

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("memlane_catalog_identity", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if raw, ok := args[0].(string); ok {
			return CatalogIdentityKey(raw), nil
		}
		return args[0], nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("memlane_v30_sort", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].(string)
		raw = strings.Replace(strings.TrimSpace(raw), " ", "T", 1)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
			if stamp, err := time.Parse(layout, raw); err == nil && !stamp.IsZero() {
				switch {
				case stamp.Before(time.Unix(0, math.MinInt64+1)):
					return int64(math.MaxInt64), nil
				case stamp.After(time.Unix(0, math.MaxInt64)):
					return int64(-math.MaxInt64), nil
				default:
					return -stamp.UnixNano(), nil
				}
			}
		}
		return int64(0), nil
	})
}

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
	if err := rejectV30HistoricalRoot(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := privatesqlite.CheckPath(path); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, ErrInvalidArgument
		}
		if err := probeUnifiedDatabase(path, func(db *sql.DB) error {
			return unifiedVersion(ctx, db, true)
		}); err != nil {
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
	reader, err := openUnifiedReader(path)
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	return &Store{WriteCoordinator: NewWriteCoordinator(writer, reader), path: path, publicationGate: make(chan struct{}, 1)}, nil
}

// Store mutations share a gate in addition to the SQLite writer transaction.
func (s *Store) WriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	select {
	case s.publicationGate <- struct{}{}:
		defer func() { <-s.publicationGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.WriteCoordinator.WriteTx(ctx, fn)
}

func isV30OfficialStorePath(root string) bool {
	path := "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean(root)), "/")
	const protected = "/.local/daily/official-store"
	return strings.HasSuffix(path, protected) || strings.Contains(path, protected+"/")
}

func rejectV30HistoricalRoot(root string) error {
	if isV30OfficialStorePath(root) {
		return fmt.Errorf("historical store location: %w", ErrConflict)
	}
	protected := []string{".local/daily/official-store"}
	if home, err := os.UserHomeDir(); err == nil {
		protected = append(protected, filepath.Join(home, ".memlane", "library"))
	}
	for _, path := range protected {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		resolved, _ := filepath.EvalSymlinks(abs)
		for _, protected := range []string{abs, resolved} {
			if protected != "" && (root == protected || strings.HasPrefix(root, protected+string(filepath.Separator))) {
				return fmt.Errorf("historical store location: %w", ErrConflict)
			}
		}
	}
	for _, name := range []string{"cognee_db", "cache.db", "system/databases/cognee_db", "system/databases/cache.db", "cognee.lancedb", "cognee_graph_kuzu"} {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("historical store marker: %w", ErrConflict)
		}
	}
	return nil
}

// Version probes must avoid creating or modifying journal sidecars in the store.
func probeUnifiedDatabase(path string, read func(*sql.DB) error) error {
	if info, err := os.Lstat(path + "-journal"); err == nil && info.Size() > 0 {
		return fmt.Errorf("database has a rollback journal: %w", ErrConflict)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	query := "mode=ro&immutable=1"
	if wal, err := os.Lstat(path + "-wal"); err == nil && wal.Size() > 0 {
		query = "mode=ro&readonly_shm=1"
		if _, err := os.Lstat(path + "-shm"); errors.Is(err, os.ErrNotExist) {
			// SQLite needs a WAL index to read uncheckpointed data. Build it
			// beside a temporary copy when the store has no index.
			dir, err := os.MkdirTemp("", "memlane-version-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			copyPath := filepath.Join(dir, "store.sqlite3")
			for _, suffix := range []string{"", "-wal"} {
				if err := copyVersionProbeFile(path+suffix, copyPath+suffix); err != nil {
					return err
				}
			}
			path, query = copyPath, "mode=ro"
		} else if err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	return errors.Join(read(db), db.Close())
}

func copyVersionProbeFile(source, destination string) error {
	fd, err := syscall.Open(source, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	in := os.NewFile(uintptr(fd), source)
	defer in.Close()
	before, err := in.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return ErrInvalidArgument
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	after, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("database changed during version probe: %w", ErrConflict)
	}
	return nil
}

func openUnifiedReader(path string) (*sql.DB, error) {
	q := url.Values{"mode": {"ro"}, "_pragma": {
		"foreign_keys=ON", "query_only=ON", "journal_size_limit=4194304",
		"busy_timeout=5000", "temp_store=MEMORY", "cache_size=-16384",
	}}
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

// IsUnifiedDatabase reports whether the database has the current schema version.
func IsUnifiedDatabase(ctx context.Context, path string) (bool, error) {
	path, err := sqliteAbsolutePath(path)
	if err != nil {
		return false, err
	}
	if err := rejectV30HistoricalRoot(filepath.Dir(path)); err != nil {
		return false, err
	}
	if info, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	} else if !info.Mode().IsRegular() {
		return false, ErrInvalidArgument
	}
	if err := privatesqlite.CheckPath(path); err != nil {
		return false, err
	}
	var version int
	err = probeUnifiedDatabase(path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	})
	return err == nil && version == UnifiedSchemaVersion, err
}

func (s *UnifiedStore) Path() string { return s.path }
