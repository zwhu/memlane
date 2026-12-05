package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
)

const SchemaVersion = 29
const utcNSLayout = "2006-01-02T15:04:05.000000000Z"
const utcMicroLayout = "2006-01-02T15:04:05.000000+00:00"

var (
	ErrNotFound              = errors.New("not found")
	ErrConflict              = errors.New("conflict")
	ErrInvalidArgument       = errors.New("invalid argument")
	ErrForbidden             = errors.New("forbidden")
	ErrProjectProtected      = fmt.Errorf("project protected: %w", ErrForbidden)
	ErrInboxCapacityExceeded = errors.New("inbox capacity exceeded")
)

type Store struct {
	path string
	db   *sql.DB
	mu   sync.Mutex
}

const schemaMetaDDL = `
CREATE TABLE IF NOT EXISTS schema_meta (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 schema_version INTEGER NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
`

const storeBaseDDL = schemaMetaDDL + registryDDL + generationDDL

const schemaDDL = storeBaseDDL + operationsWorkSourcesDDL + recallDDL + operationsHistoryDDL + captureMessagesDDL + conversationSessionsDDL + catalogDDL + provenanceDDL + recallDocCountsDDL

func OpenStore(path string) (*Store, error) {
	ctx := context.Background()
	absPath, err := sqliteAbsolutePath(path)
	if err != nil {
		return nil, err
	}
	if err := preflightStoreVersion(ctx, absPath); err != nil {
		return nil, fmt.Errorf("initialize domain store: %w", err)
	}
	migrationDB, err := openPrivateSQLite(absPath, true)
	if err != nil {
		return nil, err
	}
	var repaired rememberArchiveMigration
	var migratedRememberArchive bool
	err = (&Store{db: migrationDB}).WithTx(ctx, func(tx *sql.Tx) error {
		version, published, err := inspectStoreVersion(ctx, tx)
		if err != nil {
			return err
		}
		if published {
			if version < 24 {
				if err := migrateArchiveSessions(ctx, tx); err != nil {
					return fmt.Errorf("migrate archive sessions: %w", err)
				}
			}
			var operationsDDL string
			if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='table' AND name='operations'`).Scan(&operationsDDL); err != nil {
				return err
			}
			if version < 25 || !strings.Contains(operationsDDL, discoveredWorkspaceStatusCheck) {
				if err := migrateDiscoveredWorkspaces(ctx, tx); err != nil {
					return fmt.Errorf("migrate discovered workspaces: %w", err)
				}
			} else if version == SchemaVersion {
				return nil
			}
			if version == SchemaVersion {
				return validatePublishedStore(ctx, tx, SchemaVersion)
			}
			if version < 26 {
				if err := migrateSessionSchedulerColumns(ctx, tx); err != nil {
					return fmt.Errorf("migrate session scheduler columns: %w", err)
				}
			}
			if version < 27 {
				if err := migrateFileReadIndex(ctx, tx); err != nil {
					return fmt.Errorf("migrate file read index: %w", err)
				}
			}
			if version < 28 {
				migratedRememberArchive = true
				repaired, err = migrateRememberArchive(ctx, tx)
				if err != nil {
					return fmt.Errorf("migrate remember archive: %w", err)
				}
			}
			if version < 29 {
				if err := migrateRetireFileReads(ctx, tx); err != nil {
					return err
				}
			}
			if err := publishStoreVersion(ctx, tx, SchemaVersion, NowUTCNS()); err != nil {
				return err
			}
			return validatePublishedStore(ctx, tx, SchemaVersion)
		}

		if version < 21 {
			if err := execSQL(ctx, tx, storeBaseDDL); err != nil {
				return err
			}
		}
		if version < 20 {
			if err := execSQL(ctx, tx, operationsWorkSourcesDDL); err != nil {
				return err
			}
		}
		if version < 19 {
			if err := execSQL(ctx, tx, recallDDL+operationsHistoryDDL); err != nil {
				return err
			}
		}
		if version < 18 {
			if err := execSQL(ctx, tx, catalogDDL+provenanceDDL+recallDocCountsDDL); err != nil {
				return err
			}
		}
		if version < 17 {
			if err := execSQL(ctx, tx, captureMessagesDDL+conversationSessionsDDL); err != nil {
				return err
			}
		}
		if version < 16 {
			if err := execSQL(ctx, tx, legacySessionDDL); err != nil {
				return err
			}
		}
		if version > 0 && version < 9 {
			if err := execSQL(ctx, tx, captureDDL); err != nil {
				return err
			}
			if err := migrateStoreSchema(ctx, tx, version); err != nil {
				return err
			}
		}
		if version < 16 {
			if err := migrateConversationSessions(ctx, tx); err != nil {
				return err
			}
		}
		if version < 10 {
			if err := migrateCaptureArchive(ctx, tx); err != nil {
				return err
			}
		}
		if version < 11 {
			if err := migrateAuxiliaryArchiveSchema(ctx, tx); err != nil {
				return err
			}
		}
		if version < 12 {
			if err := execSQL(ctx, tx, `
				ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_at TEXT NOT NULL DEFAULT '';
				ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_fingerprint TEXT NOT NULL DEFAULT '';
			`); err != nil {
				return err
			}
		}
		if version < 13 {
			if err := migrateAgentModelSelection(ctx, tx); err != nil {
				return err
			}
		}
		if version > 0 && version < 14 {
			if err := migrateCatalogStates(ctx, tx); err != nil {
				return err
			}
		}
		if version > 0 && version < 15 {
			if err := execSQL(ctx, tx, retiredHistorySourceDDL); err != nil {
				return err
			}
			if err := archiveRetiredHistory(ctx, tx); err != nil {
				return err
			}
		}
		if version < 17 {
			if err := migrateConversationMessages(ctx, tx); err != nil {
				return err
			}
		}
		if version < 11 {
			if err := migrateAuxiliaryArchiveRows(ctx, tx); err != nil {
				return err
			}
		}
		if version < 18 {
			if err := migrateCatalogDocuments(ctx, tx); err != nil {
				return err
			}
		}
		if version < 19 {
			if err := migrateOperationsRecall(ctx, tx); err != nil {
				return err
			}
		}
		if version < 20 {
			if err := migrateOperationsWork(ctx, tx); err != nil {
				return err
			}
		}
		now := NowUTCNS()
		if version < 21 {
			if err := migrateRegistryRows(ctx, tx); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `
				INSERT INTO registry(record_kind,access,capture,auto_process) VALUES('defaults','maintain',1,1)
					`+registrySingletonConflict+` DO NOTHING;
				INSERT INTO registry(record_kind,updated_at) VALUES('generation_state',?)
					`+registrySingletonConflict+` DO NOTHING;`, now); err != nil {
				return err
			}
		}
		if version < 22 {
			if err := migrateRegistryGlobal(ctx, tx); err != nil {
				return err
			}
		}
		if err := migrateArchiveSessions(ctx, tx); err != nil {
			return fmt.Errorf("migrate archive sessions: %w", err)
		}
		if err := migrateDiscoveredWorkspaces(ctx, tx); err != nil {
			return fmt.Errorf("migrate discovered workspaces: %w", err)
		}
		if err := migrateSessionSchedulerColumns(ctx, tx); err != nil {
			return fmt.Errorf("migrate session scheduler columns: %w", err)
		}
		if err := migrateFileReadIndex(ctx, tx); err != nil {
			return fmt.Errorf("migrate file read index: %w", err)
		}
		migratedRememberArchive = true
		repaired, err = migrateRememberArchive(ctx, tx)
		if err != nil {
			return fmt.Errorf("migrate remember archive: %w", err)
		}
		if err := migrateRetireFileReads(ctx, tx); err != nil {
			return err
		}
		if err := migrateStoreVersionMarker(ctx, tx, now); err != nil {
			return err
		}
		return validatePublishedStore(ctx, tx, SchemaVersion)
	})
	if err := errors.Join(err, migrationDB.Close()); err != nil {
		return nil, fmt.Errorf("initialize domain store: %w", err)
	}
	if migratedRememberArchive {
		log.Printf("remember archive migration v28: available=%d legacy_missing=%d deleted=%d skipped=%d", repaired.available, repaired.missing, repaired.deleted, repaired.skipped)
	}
	db, err := OpenPrivateSQLite(absPath)
	if err != nil {
		return nil, err
	}
	return &Store{path: path, db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) Path() string { return s.path }
func (s *Store) DB() *sql.DB  { return s.db }

func (s *Store) SchemaVersion() (int, error) {
	var version int
	err := s.db.QueryRow("PRAGMA user_version").Scan(&version)
	return version, rowError(err)
}

func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transact(ctx, nil, fn)
}

func (s *Store) readTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.transact(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

func (s *Store) transact(ctx context.Context, options *sql.TxOptions, fn func(tx *sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func NowUTCNS() string                  { return FormatUTCNS(time.Now()) }
func NowUTCMicro() string               { return FormatUTCMicro(time.Now()) }
func FormatUTCMicro(t time.Time) string { return t.UTC().Format(utcMicroLayout) }
func FormatUTCNS(t time.Time) string    { return t.UTC().Format(utcNSLayout) }

func ParseUTCMicro(s string) (time.Time, bool) {
	t, err := time.Parse(utcMicroLayout, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

type scanner interface{ Scan(...any) error }

type sqlReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func rowError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func insertError(err error) error {
	var constraint *sqlite.Error
	if errors.As(err, &constraint) {
		switch constraint.Code() {
		case 1555, 2067: // SQLITE_CONSTRAINT_PRIMARYKEY, SQLITE_CONSTRAINT_UNIQUE
			return errors.Join(ErrConflict, err)
		}
	}
	return err
}

func execSQL(ctx context.Context, db sqlExecer, query string, args ...any) error {
	_, err := db.ExecContext(ctx, query, args...)
	return err
}

func requireAffected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return ErrNotFound
	}
	return err
}

func queryList[T any](ctx context.Context, db sqlReader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func defaultText(value, otherwise string) string {
	if value == "" {
		return otherwise
	}
	return value
}

func requireIDs(values ...string) error {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("missing identifier: %w", ErrInvalidArgument)
		}
	}
	return nil
}

func pageLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}

const registryDDL = `
CREATE TABLE IF NOT EXISTS projects (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, dataset_id TEXT NOT NULL DEFAULT '', dataset_name TEXT NOT NULL DEFAULT '',
 code_dataset_id TEXT NOT NULL DEFAULT '', code_enabled INTEGER NOT NULL DEFAULT 0, code_configured INTEGER NOT NULL DEFAULT 0,
 auto_capture INTEGER NOT NULL DEFAULT 1, auto_capture_version INTEGER NOT NULL DEFAULT 1, auto_capture_updated_at TEXT NOT NULL DEFAULT '',
 auto_capture_reason TEXT NOT NULL DEFAULT '', auto_capture_actor TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', desired_revision INTEGER NOT NULL DEFAULT 0,
 operation_id TEXT NOT NULL DEFAULT '', import_acl INTEGER NOT NULL DEFAULT 0, tool_graph_json TEXT NOT NULL DEFAULT '{}',
 applied_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS project_aliases (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 alias_path TEXT NOT NULL, PRIMARY KEY(project_id,alias_path)
);
CREATE INDEX IF NOT EXISTS idx_project_aliases_path ON project_aliases(alias_path);
CREATE TABLE IF NOT EXISTS agents (
 id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT '', name TEXT NOT NULL, principal_id TEXT NOT NULL DEFAULT '',
 key_file TEXT NOT NULL DEFAULT '', control_token_file TEXT NOT NULL DEFAULT '', default_access TEXT NOT NULL DEFAULT 'none',
 host_profile TEXT NOT NULL DEFAULT '', host_profile_fingerprint TEXT NOT NULL DEFAULT '', capabilities_json TEXT NOT NULL DEFAULT '{}',
 entrypoints_json TEXT NOT NULL DEFAULT '[]', installation_json TEXT NOT NULL DEFAULT '{}', archived INTEGER NOT NULL DEFAULT 0,
 retired_at TEXT NOT NULL DEFAULT '', extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS project_acl_overrides (
 target_kind TEXT NOT NULL CHECK(target_kind IN ('project','common')), target_id TEXT NOT NULL, agent_id TEXT NOT NULL,
 access TEXT CHECK(access IS NULL OR access IN ('none','read','maintain')), capture INTEGER CHECK(capture IS NULL OR capture IN (0,1)),
 auto_process INTEGER CHECK(auto_process IS NULL OR auto_process IN (0,1)), PRIMARY KEY(target_kind,target_id,agent_id)
);
CREATE TABLE IF NOT EXISTS defaults (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), access TEXT NOT NULL DEFAULT 'maintain' CHECK(access IN ('none','read','maintain')),
 capture INTEGER NOT NULL DEFAULT 1 CHECK(capture IN (0,1)), auto_process INTEGER NOT NULL DEFAULT 1 CHECK(auto_process IN (0,1)),
 revision INTEGER NOT NULL DEFAULT 0, service_namespace TEXT NOT NULL DEFAULT '', runtime_catalog_imported INTEGER NOT NULL DEFAULT 0,
 reserved_datasets_json TEXT NOT NULL DEFAULT '[]', tool_graph_json TEXT NOT NULL DEFAULT '{}',
 host_targets_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO defaults(singleton,tool_graph_json) VALUES(1,'{"enabled":true}') ON CONFLICT(singleton) DO NOTHING;
CREATE TABLE IF NOT EXISTS common_config (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'common',
 dataset_id TEXT NOT NULL DEFAULT '', dataset_name TEXT NOT NULL DEFAULT '', code_enabled INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL DEFAULT '', desired_revision INTEGER NOT NULL DEFAULT 0, operation_id TEXT NOT NULL DEFAULT '',
 applied_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}'
);
`
