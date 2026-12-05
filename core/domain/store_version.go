package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const firstPragmaSchemaVersion = 23

func preflightStoreVersion(ctx context.Context, path string) error {
	dirFD, _, err := openDirNoFollow(filepath.Dir(path))
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)

	var st unix.Stat_t
	err = unix.Fstatat(dirFD, filepath.Base(path), &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("domain store %q must not be a symlink: %w", path, unix.ELOOP)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("domain store is not a regular file: %w", ErrConflict)
	}
	_, err = readStoreVersion(ctx, path)
	return err
}

func readStoreVersion(ctx context.Context, path string) (int, error) {
	version, err := readStoreVersionWithMode(ctx, path, "ro")
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_READONLY_ROLLBACK {
		return version, err
	}
	// A read-only connection cannot roll back a hot journal. Let SQLite
	// recover a private copy before authorizing any writes to the original.
	source, err := filepath.EvalSymlinks(path)
	if err != nil {
		return 0, err
	}
	dir, err := os.MkdirTemp("", "memlane-store-version-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	name := filepath.Base(source)
	files, err := snapshotLegacyFiles(filepath.Dir(source), dir, []string{name, name + "-journal"})
	if err != nil {
		return 0, err
	}
	if len(files) != 2 {
		// Another connection may have finished recovery during discovery.
		return readStoreVersionWithMode(ctx, path, "ro")
	}
	return readStoreVersionWithMode(ctx, filepath.Join(dir, name), "rw")
}

func readStoreVersionWithMode(ctx context.Context, path, mode string) (int, error) {
	db, err := openMigrationSQLite(path, mode)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	version, _, err := inspectStoreVersion(ctx, tx)
	return version, err
}

type storeVersionMarker struct {
	version              int
	createdAt, updatedAt string
}

func readStoreVersionMarker(ctx context.Context, db sqlReader) (storeVersionMarker, error) {
	var marker storeVersionMarker
	var count, valid int
	err := db.QueryRowContext(ctx, `SELECT count(*),
		COALESCE(sum(CASE WHEN typeof(singleton)='integer' AND singleton=1 AND
			typeof(schema_version)='integer' AND typeof(created_at)='text' AND typeof(updated_at)='text'
			THEN 1 ELSE 0 END),0),
		COALESCE(max(schema_version),0), COALESCE(max(created_at),''), COALESCE(max(updated_at),'')
		FROM schema_meta`).Scan(&count, &valid, &marker.version, &marker.createdAt, &marker.updatedAt)
	if err != nil || count != 1 || valid != 1 {
		return marker, fmt.Errorf("invalid schema_meta singleton: %w", errors.Join(ErrConflict, err))
	}
	return marker, nil
}

func validatePublishedStore(ctx context.Context, db sqlReader, version int) error {
	var count, expected int
	if err := db.QueryRowContext(ctx, `SELECT count(*), COALESCE(sum(name IN ('catalog','conversation','operations','registry')),0)
		FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'`).Scan(&count, &expected); err != nil {
		return err
	}
	if count != 4 || expected != 4 {
		return fmt.Errorf("published store has incompatible business tables: %w", ErrConflict)
	}
	marker, err := readStoreVersionMarker(ctx, db)
	if err != nil {
		return err
	}
	if marker.version != version {
		return fmt.Errorf("user_version %d disagrees with schema_meta version %d: %w", version, marker.version, ErrConflict)
	}
	var valid int
	var createdAt, updatedAt string
	err = db.QueryRowContext(ctx, `SELECT count(*),
		COALESCE(sum(typeof(schema_created_at)='text' AND typeof(schema_updated_at)='text'),0),
		COALESCE(max(schema_created_at),''), COALESCE(max(schema_updated_at),'')
		FROM registry WHERE record_kind='global'`).Scan(&count, &valid, &createdAt, &updatedAt)
	if err != nil || count != 1 || valid != 1 || createdAt != marker.createdAt || updatedAt != marker.updatedAt {
		return fmt.Errorf("schema_meta disagrees with global schema metadata: %w", errors.Join(ErrConflict, err))
	}
	if _, err := time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return fmt.Errorf("invalid global schema publication time: %w", ErrConflict)
	}
	if version >= 24 {
		var objects int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE tbl_name='conversation' AND (
			(type='index' AND name IN ('idx_archive_session_identity','idx_archive_session_page','idx_archive_session_parent','idx_capture_messages_deleted_session')) OR
			(type='trigger' AND name IN ('archive_session_insert','archive_session_gain','archive_session_repair','archive_session_delete')))`).Scan(&objects); err != nil {
			return err
		}
		if objects != 8 {
			return fmt.Errorf("published archive session indexes or triggers missing: %w", ErrConflict)
		}
	}
	if version >= 25 {
		var objects int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE
			(type='index' AND tbl_name='operations' AND name IN ('idx_operations_discovered_workspace','idx_operations_discovered_workspace_pending')) OR
			(type='view' AND name='discovered_workspaces')`).Scan(&objects); err != nil {
			return err
		}
		if objects != 3 {
			return fmt.Errorf("published discovered workspace indexes or view missing: %w", ErrConflict)
		}
	}
	if version >= 26 {
		for _, target := range []string{"conversation", "capture_messages", "capture_work_messages"} {
			var cols int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?)
				WHERE name IN ('extract_queued_at','extract_trigger_reason','extract_slice_index','extract_last_progress_at')`, target).Scan(&cols); err != nil {
				return err
			}
			if cols != 4 {
				return fmt.Errorf("published session scheduler columns missing on %s: %w", target, ErrConflict)
			}
		}
	}
	if version >= 27 {
		var entryIndex bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type='index' AND tbl_name='conversation' AND name='idx_capture_messages_entry_id')`).Scan(&entryIndex); err != nil {
			return err
		}
		if !entryIndex {
			return fmt.Errorf("published archive entry index missing: %w", ErrConflict)
		}
	}
	if version == 27 || version == 28 {
		var objects int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE
			(type='index' AND tbl_name='conversation' AND name IN (
				'idx_file_read_identity',
				'idx_file_read_by_path',
				'idx_file_read_by_session',
				'idx_file_read_by_message'
			)) OR
			(type='view' AND name='file_read_index')`).Scan(&objects); err != nil {
			return err
		}
		if objects != 5 {
			return fmt.Errorf("published file read index objects missing: %w", ErrConflict)
		}
	}
	if version >= 29 {
		var retiredObjects bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name IN (
			'file_read_index','idx_file_read_identity','idx_file_read_by_path',
			'idx_file_read_by_session','idx_file_read_by_message'))`).Scan(&retiredObjects); err != nil {
			return err
		}
		if retiredObjects {
			return fmt.Errorf("published store contains retired file read objects: %w", ErrConflict)
		}
	}
	return nil
}

// Inspect the authoritative marker before touching the schema. Older stores
// have user_version=0 and an ordinary schema_meta table.
func inspectStoreVersion(ctx context.Context, db sqlReader) (version int, published bool, err error) {
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, false, err
	}
	if version > SchemaVersion {
		return version, true, unsupportedStoreVersion(version)
	}

	var markerType string
	err = db.QueryRowContext(ctx, "SELECT type FROM sqlite_schema WHERE name='schema_meta' AND type IN ('table','view')").Scan(&markerType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return version, false, err
	}
	if version != 0 {
		if version < firstPragmaSchemaVersion || markerType != "view" {
			return version, true, fmt.Errorf("user_version %d has incompatible schema_meta marker: %w", version, ErrConflict)
		}
		return version, true, validatePublishedStore(ctx, db, version)
	}

	switch markerType {
	case "":
		var nonempty bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*')").Scan(&nonempty); err != nil {
			return 0, false, err
		}
		if nonempty {
			return 0, false, fmt.Errorf("nonempty domain store has no version marker: %w", ErrConflict)
		}
		return 0, false, nil
	case "view":
		return 0, false, fmt.Errorf("schema_meta view requires a published user_version: %w", ErrConflict)
	}
	marker, err := readStoreVersionMarker(ctx, db)
	version = marker.version
	if err != nil {
		return version, false, err
	}
	if version > SchemaVersion {
		return version, false, unsupportedStoreVersion(version)
	}
	if version < 1 || version >= firstPragmaSchemaVersion {
		return version, false, fmt.Errorf("unsupported legacy schema_meta version %d: %w", version, ErrConflict)
	}
	return version, false, nil
}

func unsupportedStoreVersion(version int) error {
	return fmt.Errorf("schema version %d exceeds supported version %d: %w", version, SchemaVersion, ErrConflict)
}

func migrateStoreVersionMarker(ctx context.Context, tx *sql.Tx, updatedAt string) error {
	if err := execSQL(ctx, tx, `
		UPDATE registry SET schema_created_at=COALESCE((SELECT created_at FROM schema_meta WHERE singleton=1),?)
			WHERE record_kind='global';
		DROP TABLE schema_meta;
	`, updatedAt); err != nil {
		return err
	}
	return publishStoreVersion(ctx, tx, SchemaVersion, updatedAt)
}

// Keep both readers in lockstep when a schema upgrade is committed. The
// compatibility view uses a literal so legacy readers can use trusted_schema=OFF.
func publishStoreVersion(ctx context.Context, tx *sql.Tx, version int, updatedAt string) error {
	if err := requireAffected(tx.ExecContext(ctx, `UPDATE registry SET schema_updated_at=? WHERE record_kind='global'`, updatedAt)); err != nil {
		return err
	}
	return execSQL(ctx, tx, fmt.Sprintf(`
		DROP VIEW IF EXISTS schema_meta;
		CREATE VIEW schema_meta AS SELECT 1 AS singleton,%d AS schema_version,
			schema_created_at AS created_at,schema_updated_at AS updated_at FROM registry WHERE record_kind='global';
		PRAGMA user_version=%d;
	`, version, version))
}
