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

const (
	UnifiedSchemaVersion = 31
	unifiedSchemaV30     = 30
)

func isSupportedUnifiedVersion(version int) bool {
	return version == UnifiedSchemaVersion || version == unifiedSchemaV30
}

type UnifiedStore = Store

// Store owns the pools lent to its WriteCoordinator.
type Store struct {
	*WriteCoordinator
	path            string
	cleanupDir      string
	publicationGate chan struct{}
}

func (s *UnifiedStore) Close() error {
	var errs []error
	if r := s.Reader(); r != nil {
		errs = append(errs, r.Close())
	}
	if w := s.Writer(); w != nil {
		errs = append(errs, w.Close())
	}
	if s.cleanupDir != "" {
		errs = append(errs, os.RemoveAll(s.cleanupDir))
	}
	return errors.Join(errs...)
}

// OpenUnifiedStoreReadOnly opens an existing Unified Schema store strictly
// read-only without creating the database file, running schema migrations, or
// creating -wal/-shm journal sidecars in the store directory.
func OpenUnifiedStoreReadOnly(path string) (*UnifiedStore, error) {
	ctx := context.Background()
	path, err := privatesqlite.AbsolutePath(path)
	if err != nil {
		return nil, err
	}
	if _, err := validateStoreLocation(filepath.Dir(path), "", false); err != nil {
		return nil, err
	}
	if err := privatesqlite.CheckPath(path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrInvalidArgument
	}
	if jInfo, jErr := os.Lstat(path + "-journal"); jErr == nil && jInfo.Size() > 0 {
		return nil, fmt.Errorf("database has a rollback journal: %w", ErrConflict)
	} else if jErr != nil && !errors.Is(jErr, os.ErrNotExist) {
		return nil, jErr
	}

	dsnPath := path
	cleanupDir := ""
	q := url.Values{
		"mode":      {"ro"},
		"immutable": {"1"},
		"_pragma":   {"query_only=ON", "temp_store=MEMORY", "cache_size=-16384"},
	}
	if wal, walErr := os.Lstat(path + "-wal"); walErr == nil && wal.Size() > 0 {
		q.Del("immutable")
		if _, shmErr := os.Lstat(path + "-shm"); shmErr == nil {
			q.Set("readonly_shm", "1")
			q.Add("_pragma", "busy_timeout=5000")
		} else if errors.Is(shmErr, os.ErrNotExist) {
			dir, tmpErr := os.MkdirTemp("", "memlane-ro-")
			if tmpErr != nil {
				return nil, tmpErr
			}
			copyPath := filepath.Join(dir, "store.sqlite3")
			for _, suffix := range []string{"", "-wal"} {
				if cpErr := copyVersionProbeFile(path+suffix, copyPath+suffix); cpErr != nil {
					_ = os.RemoveAll(dir)
					return nil, cpErr
				}
			}
			dsnPath = copyPath
			cleanupDir = dir
		} else {
			return nil, shmErr
		}
	} else if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
		return nil, walErr
	}

	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(dsnPath), RawQuery: q.Encode()}
	reader, err := privatesqlite.OpenPool("readonly", dsn.String())
	if err != nil {
		if cleanupDir != "" {
			_ = os.RemoveAll(cleanupDir)
		}
		return nil, err
	}
	reader.SetMaxOpenConns(4)
	if _, err := unifiedVersion(ctx, reader, false); err != nil {
		closeErr := reader.Close()
		var rmErr error
		if cleanupDir != "" {
			rmErr = os.RemoveAll(cleanupDir)
		}
		return nil, errors.Join(err, closeErr, rmErr)
	}
	return &Store{
		WriteCoordinator: NewWriteCoordinator(nil, reader),
		path:             path,
		cleanupDir:       cleanupDir,
		publicationGate:  make(chan struct{}, 1),
	}, nil
}

func OpenUnifiedStore(path string) (*UnifiedStore, error) {
	ctx := context.Background()
	path, err := privatesqlite.AbsolutePath(path)
	if err != nil {
		return nil, err
	}
	if _, err := validateStoreLocation(filepath.Dir(path), "", false); err != nil {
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
			_, err := unifiedVersion(ctx, db, true)
			return err
		}); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	writer, err := privatesqlite.Open(path, true, "temp_store=MEMORY", "cache_size=-16384")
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
	if s.Writer() == nil {
		return fmt.Errorf("store opened read-only: %w", ErrForbidden)
	}
	waitStart := time.Now()
	select {
	case s.publicationGate <- struct{}{}:
		defer func() { <-s.publicationGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if privatesqlite.CurrentSQLLogger() != nil {
		ctx = privatesqlite.WithTxGateWait(ctx, time.Since(waitStart))
	}
	return s.WriteCoordinator.WriteTx(ctx, fn)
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
	db, err := privatesqlite.OpenPool("probe", dsn.String())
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
	db, err := privatesqlite.OpenPool("reader", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

const sqliteUserVersion = "PRAGMA user_version"

func unifiedVersion(ctx context.Context, db sqlReader, allowEmpty bool) (int, error) {
	version, err := queryScalar[int](ctx, db, sqliteUserVersion)
	if err != nil || isSupportedUnifiedVersion(version) {
		return version, err
	}
	if allowEmpty && version == 0 {
		objects, err := queryScalar[int](ctx, db, "SELECT count(*) FROM sqlite_schema")
		if err != nil || objects == 0 {
			return version, err
		}
	}
	return version, fmt.Errorf("unsupported unified schema version %d: %w", version, ErrConflict)
}

const migrateV30ToV31SQL = `
DROP TABLE IF EXISTS search_fts;

CREATE TABLE search_chunks_v31 (
    chunk_rowid         INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id          TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    source_kind         TEXT NOT NULL CHECK(source_kind IN ('memory','common','direct','file','qa')),
    memory_id           TEXT NULL,
    message_row_id      INTEGER NULL,
    ordinal             INTEGER NOT NULL DEFAULT 0,
    lifecycle_state     TEXT NOT NULL DEFAULT 'active' CHECK(lifecycle_state IN ('active','stale','superseded')),
    title               TEXT NOT NULL DEFAULT '',
    heading_path        TEXT NOT NULL DEFAULT '',
    content             TEXT NOT NULL DEFAULT '',
    exact_tokens        TEXT NOT NULL DEFAULT '',
    fts_tokens          TEXT NOT NULL DEFAULT '',
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
    synonym_tokens      TEXT NOT NULL DEFAULT '',
    content_hash        TEXT NOT NULL DEFAULT '',
    updated_at          TEXT NOT NULL,
    CHECK(((memory_id IS NOT NULL) + (message_row_id IS NOT NULL)) = 1),
    CHECK(
        (source_kind IN ('memory','common','direct','file') AND memory_id IS NOT NULL) OR
        (source_kind = 'qa' AND message_row_id IS NOT NULL)
    ),
    FOREIGN KEY(dataset_id, memory_id)      REFERENCES memories(dataset_id, id)     ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, message_row_id) REFERENCES messages(dataset_id, row_id) ON DELETE RESTRICT
);
INSERT INTO search_chunks_v31 (
    chunk_rowid, dataset_id, source_kind, memory_id, message_row_id,
    ordinal, lifecycle_state, title, heading_path, content,
    exact_tokens, fts_tokens, phrase_exact_tokens, phrase_fts_tokens,
    synonym_tokens, content_hash, updated_at
)
SELECT
    chunk_rowid, dataset_id, source_kind, memory_id, message_row_id,
    ordinal, lifecycle_state, title, heading_path, content,
    exact_tokens, fts_tokens, phrase_exact_tokens, phrase_fts_tokens,
    synonym_tokens, content_hash, updated_at
FROM search_chunks
WHERE source_kind IN ('memory','common','direct','file','qa')
  AND ((memory_id IS NOT NULL) + (message_row_id IS NOT NULL)) = 1;
DROP TABLE search_chunks;
ALTER TABLE search_chunks_v31 RENAME TO search_chunks;
CREATE INDEX IF NOT EXISTS idx_search_chunks_memory
    ON search_chunks(dataset_id, memory_id) WHERE memory_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_search_chunks_message
    ON search_chunks(dataset_id, message_row_id) WHERE message_row_id IS NOT NULL;
CREATE VIRTUAL TABLE IF NOT EXISTS search_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    phrase_exact_tokens,
    phrase_fts_tokens,
    synonym_tokens,
    content='search_chunks',
    content_rowid='chunk_rowid',
    tokenize='unicode61 tokenchars ''_.-:/'''
);
INSERT INTO search_fts(search_fts) VALUES('rebuild');

DROP TABLE IF EXISTS graph_edges;
DROP TABLE IF EXISTS graph_entities;

ALTER TABLE projects RENAME COLUMN tool_graph_json TO tool_evidence_json;

UPDATE ops_records
SET payload_json = json_set(
    json_remove(payload_json, '$.tool_graph'),
    '$.tool_evidence',
    CASE
        WHEN json_type(payload_json, '$.tool_graph') IN ('object','array')
        THEN json(json_extract(payload_json, '$.tool_graph'))
        ELSE json_extract(payload_json, '$.tool_graph')
    END
)
WHERE kind = 'app_config'
  AND json_type(payload_json, '$.tool_graph') IS NOT NULL
  AND json_type(payload_json, '$.tool_evidence') IS NULL;
UPDATE ops_records
SET payload_json = json_remove(payload_json, '$.tool_graph')
WHERE kind = 'app_config'
  AND json_type(payload_json, '$.tool_graph') IS NOT NULL;
DELETE FROM ops_records WHERE kind = 'tool_graph_job';
CREATE TABLE ops_records_v31 (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK(kind IN (
                      'app_config','extract_attempt','extract_group_run',
                      'recall_event','recall_stat','recall_count',
                      'session_binding','removed_owner','removed_binding','key_evidence',
                      'doc_redirect','filter_event','discovered_workspace','user_profile',
                      'profile_attempt','file_scan_run','legacy_history',
                      'model_validation','model_handoff','model_receipt','migration_quarantine'
                  )),
    scope_id      TEXT NOT NULL DEFAULT '',
    subject_id    TEXT NOT NULL DEFAULT '',
    ref_id        TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT '' CHECK(status IN (
                      '','active','pending','running','staged','linked','dismissed',
                      'passed','committed','applied','succeeded','partial_failed',
                      'failed','rejected_conflict','result_unknown','interrupted',
                      'cancelled','aborted_unbind','archived'
                  )),
    error_code    TEXT NOT NULL DEFAULT '',
    attempt_count INTEGER NOT NULL DEFAULT 0,
    schema_ver    INTEGER NOT NULL DEFAULT 1,
    payload_json  TEXT NOT NULL DEFAULT '{}' CHECK(json_type(payload_json)='object'),
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    CHECK(kind <> 'removed_binding' OR (scope_id <> '' AND subject_id <> '' AND ref_id <> '')),
    CHECK(kind <> 'model_receipt' OR (subject_id = '' AND ((scope_id = 'generation' AND ref_id <> '') OR (scope_id = 'generation_source' AND ref_id = 'source'))))
);
INSERT INTO ops_records_v31 (
    id, kind, scope_id, subject_id, ref_id, status,
    error_code, attempt_count, schema_ver, payload_json, created_at, updated_at
)
SELECT
    id, kind, scope_id, subject_id, ref_id, status,
    error_code, attempt_count, schema_ver, payload_json, created_at, updated_at
FROM ops_records;
DROP TABLE ops_records;
ALTER TABLE ops_records_v31 RENAME TO ops_records;
CREATE UNIQUE INDEX IF NOT EXISTS idx_ops_records_identity
    ON ops_records(kind, scope_id, subject_id, ref_id) WHERE ref_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_ops_records_group_committed
    ON ops_records(scope_id, ref_id)
    WHERE kind = 'extract_group_run' AND status = 'committed';
CREATE INDEX IF NOT EXISTS idx_ops_records_kind_created
    ON ops_records(kind, created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_ops_records_scope_kind
    ON ops_records(scope_id, kind, status, updated_at DESC) WHERE scope_id <> '';

UPDATE memories
SET meta_json = json_remove(meta_json, '$.graph_entity_ids', '$.graph_entity_hash')
WHERE json_type(meta_json, '$.graph_entity_ids') IS NOT NULL
   OR json_type(meta_json, '$.graph_entity_hash') IS NOT NULL;

UPDATE messages
SET extract_phase = CASE WHEN delivery_purpose = 'archive_only' THEN 'not_required' ELSE 'reviewed_empty' END,
    extract_result_unknown = 0,
    extract_ready_at = '',
    extract_attempt_id = '',
    extract_batch_id = '',
    meta_json = CASE
        WHEN coalesce(json_extract(meta_json, '$.extract_mode'), '') = 'tool_graph'
        THEN json_remove(meta_json, '$.tool_graph', '$.extract_mode')
        ELSE json_remove(meta_json, '$.tool_graph')
    END
WHERE kind = 'capture_trace'
  AND (
      coalesce(json_extract(meta_json, '$.extract_mode'), json_extract(payload_json, '$.extract_mode'), '') = 'tool_graph'
      OR extract_phase NOT IN ('not_required', 'reviewed_empty', 'succeeded', 'cancelled_project_removed')
      OR extract_result_unknown = 1
  );

UPDATE messages
SET extract_phase = 'not_required',
    extract_result_unknown = 0,
    extract_ready_at = '',
    meta_json = json_remove(meta_json, '$.tool_graph', '$.extract_mode')
WHERE kind = 'document'
  AND coalesce(json_extract(meta_json, '$.extract_mode'), json_extract(payload_json, '$.extract_mode'), '') = 'tool_graph';

PRAGMA user_version = 31;
`

func migrateV30ToV31(ctx context.Context, writer *sql.DB) error {
	conn, err := writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	evictBadConn := func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	fkRestored := false
	defer func() {
		if !fkRestored {
			if _, fkErr := conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON"); fkErr != nil {
				evictBadConn()
			}
		}
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if _, rbErr := conn.ExecContext(context.Background(), "ROLLBACK"); rbErr != nil {
				evictBadConn()
			}
		}
	}()
	version, err := queryScalar[int](ctx, conn, sqliteUserVersion)
	if err != nil {
		return err
	}
	if version == UnifiedSchemaVersion {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return err
		}
		committed = true
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
			evictBadConn()
			return err
		}
		fkRestored = true
		return nil
	}
	if version != unifiedSchemaV30 {
		return fmt.Errorf("unsupported unified schema version %d: %w", version, ErrConflict)
	}
	if _, err := conn.ExecContext(ctx, migrateV30ToV31SQL); err != nil {
		return fmt.Errorf("migrate unified schema v30 to v31: %w", err)
	}
	if err := checkForeignKeys(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		evictBadConn()
		return err
	}
	fkRestored = true
	return nil
}

func checkForeignKeys(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		var table, parent string
		var rowid, fkid sql.NullInt64
		if scanErr := rows.Scan(&table, &rowid, &parent, &fkid); scanErr != nil {
			return fmt.Errorf("foreign_key_check failed: %w", scanErr)
		}
		return fmt.Errorf("foreign_key_check failed on table %q rowid=%d parent=%q", table, rowid.Int64, parent)
	}
	return rows.Err()
}

const upgradeV31MessageWorkIndexesSQL = `
DROP INDEX IF EXISTS idx_messages_extract_claim;
CREATE INDEX idx_messages_extract_claim
    ON messages(capture_phase, extract_phase, row_id ASC, extract_ready_at, dataset_id, session_id, agent_id, user_id, kind)
    WHERE capture_phase IN ('pending','claimed','failed')
       OR extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed','historical_unknown')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff','failed_permanent','paused_config_error','evidence_rejected')
       OR extract_result_unknown = 1
       OR coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0) <> 0;
DROP INDEX IF EXISTS idx_messages_project_work;
CREATE INDEX idx_messages_project_work
    ON messages(project_id, updated_at DESC, row_id ASC, dataset_id, capture_phase, extract_phase, session_end_phase, extract_result_unknown)
    WHERE capture_phase IN ('pending','claimed','failed')
       OR extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed','historical_unknown')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff','failed_permanent','paused_config_error','evidence_rejected')
       OR extract_result_unknown = 1
       OR coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0) <> 0;
DROP INDEX IF EXISTS idx_messages_saved_stats;
CREATE INDEX idx_messages_saved_stats
    ON messages(
        capture_phase,
        project_id,
        dataset_id,
        (coalesce(json_extract(meta_json,'$.capture_origin'),'') <> 'history_import'),
        agent_id,
        user_id,
        session_id,
        (entry_id <> ''),
        coalesce(nullif(json_extract(meta_json,'$.capture_phase_at'),''),updated_at),
        coalesce(nullif(json_extract(meta_json,'$.receipt_updated_at'),''),updated_at)
    )
    WHERE capture_phase = 'saved';
`

// InitUnifiedSchema initializes an empty database or upgrades a v30 database through the configured writer.
func InitUnifiedSchema(ctx context.Context, writer *sql.DB) error {
	version, err := unifiedVersion(ctx, writer, true)
	if err != nil {
		return err
	}
	if version == unifiedSchemaV30 {
		if err := migrateV30ToV31(ctx, writer); err != nil {
			return err
		}
	}
	return transact(ctx, writer, nil, func(tx *sql.Tx) error {
		version, err := unifiedVersion(ctx, tx, true)
		if err != nil {
			return err
		}
		if version == UnifiedSchemaVersion {
			covering, err := queryScalar[bool](ctx, tx, `SELECT EXISTS(
 SELECT 1 FROM pragma_index_info('idx_memories_superseded') WHERE name='superseded_by_id')`)
			if err != nil {
				return err
			}
			if !covering {
				if err := execSQL(ctx, tx, `DROP INDEX IF EXISTS idx_memories_superseded;
 CREATE INDEX idx_memories_superseded
 ON memories(dataset_id, sort_ts_desc_key ASC, id ASC, title, superseded_by_id, lifecycle_state)
 WHERE lifecycle_state='superseded';`); err != nil {
					return err
				}
			}
			msgIndexesCurrent, err := queryScalar[bool](ctx, tx, `SELECT
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='idx_messages_saved_stats')
 AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='idx_messages_extract_claim' AND instr(sql,'session_end_result_unknown')>0)
 AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='idx_messages_project_work' AND instr(sql,'failed_permanent')>0)`)
			if err != nil || msgIndexesCurrent {
				return err
			}
			return execSQL(ctx, tx, upgradeV31MessageWorkIndexesSQL)
		}
		if err := execSQL(ctx, tx, unifiedSchema); err != nil {
			return err
		}
		return execSQL(ctx, tx, "PRAGMA user_version = 31")
	})
}

// SQLiteHandles lends the shared pools and transaction coordinator to the engine.
func (s *UnifiedStore) SQLiteHandles() *WriteCoordinator { return s.WriteCoordinator }

// IsUnifiedDatabase reports whether the database has a supported native unified schema version (v30 or v31).
func IsUnifiedDatabase(ctx context.Context, path string) (bool, error) {
	path, err := privatesqlite.AbsolutePath(path)
	if err != nil {
		return false, err
	}
	if _, err := validateStoreLocation(filepath.Dir(path), "", false); err != nil {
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
		var err error
		version, err = queryScalar[int](ctx, db, sqliteUserVersion)
		return err
	})
	return err == nil && isSupportedUnifiedVersion(version), err
}

func (s *UnifiedStore) Path() string { return s.path }
