package legacymigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"modernc.org/sqlite"
)

const SchemaVersion = 29

const utcNSLayout = "2006-01-02T15:04:05.000000000Z"

const utcMicroLayout = "2006-01-02T15:04:05.000000+00:00"

var (
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrInvalidArgument = errors.New("invalid argument")
)

const schemaMetaDDL = `
CREATE TABLE IF NOT EXISTS schema_meta (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 schema_version INTEGER NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
`

const storeBaseDDL = schemaMetaDDL + registryDDL + generationDDL

func NowUTCNS() string { return FormatUTCNS(time.Now()) }

func NowUTCMicro() string { return FormatUTCMicro(time.Now()) }

func FormatUTCMicro(t time.Time) string { return t.UTC().Format(utcMicroLayout) }

func FormatUTCNS(t time.Time) string { return t.UTC().Format(utcNSLayout) }

type scanner = privatesqlite.Scanner
type sqlReader = privatesqlite.Reader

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

var execSQL = privatesqlite.Exec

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
	return privatesqlite.QueryList(ctx, db, scan, []T{}, query, args...)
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

// UpgradeDomainToV29 upgrades a private copy of a pre-v30 domain database.
func UpgradeDomainToV29(ctx context.Context, path string) error {
	absPath, err := privatesqlite.AbsolutePath(path)
	if err != nil {
		return err
	}
	if err := preflightStoreVersion(ctx, absPath); err != nil {
		return fmt.Errorf("initialize domain store: %w", err)
	}
	migrationDB, err := privatesqlite.Open(absPath, true)
	if err != nil {
		return err
	}
	var repaired rememberArchiveMigration
	var migratedRememberArchive bool
	err = transact(ctx, migrationDB, nil, func(tx *sql.Tx) error {
		version, published, err := inspectStoreVersion(ctx, tx)
		if err != nil {
			return err
		}
		var publicationTime string
		if !published {
			publicationTime, err = migrateUnpublishedStore(ctx, tx, version)
			if err != nil {
				return err
			}
		}
		// v24 and v25 rebuild tables. Check the v25 constraint even on published
		// stores carrying a version marker from before the NULL-status repair.
		if !published || version < 24 {
			if err := migrateArchiveSessions(ctx, tx); err != nil {
				return fmt.Errorf("migrate archive sessions: %w", err)
			}
		}
		repairWorkspaces := !published || version < 25
		if published {
			var ddl string
			if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='table' AND name='operations'`).Scan(&ddl); err != nil {
				return err
			}
			repairWorkspaces = repairWorkspaces || !strings.Contains(ddl, discoveredWorkspaceStatusCheck)
		}
		if repairWorkspaces {
			if err := migrateDiscoveredWorkspaces(ctx, tx); err != nil {
				return fmt.Errorf("migrate discovered workspaces: %w", err)
			}
		}
		if published && version == SchemaVersion {
			if repairWorkspaces {
				return validatePublishedStore(ctx, tx, SchemaVersion)
			}
			return nil
		}

		if err := runMigrationSteps(ctx, tx, version, []migrationStep{
			{26, "migrate session scheduler columns", migrateSessionSchedulerColumns},
			{27, "migrate file read index", migrateFileReadIndex},
			{28, "migrate remember archive", func(ctx context.Context, tx *sql.Tx) error {
				migratedRememberArchive = true
				var err error
				repaired, err = migrateRememberArchive(ctx, tx)
				return err
			}},
			{29, "", migrateRetireFileReads},
		}); err != nil {
			return err
		}
		if published {
			err = PublishVersion(ctx, tx, SchemaVersion, NowUTCNS())
		} else {
			err = migrateStoreVersionMarker(ctx, tx, publicationTime)
		}
		if err != nil {
			return err
		}
		return validatePublishedStore(ctx, tx, SchemaVersion)
	})
	if err := errors.Join(err, migrationDB.Close()); err != nil {
		return fmt.Errorf("initialize domain store: %w", err)
	}
	if migratedRememberArchive {
		log.Printf("remember archive migration v28: available=%d legacy_missing=%d deleted=%d skipped=%d", repaired.available, repaired.missing, repaired.deleted, repaired.skipped)
	}
	return nil
}

// OpenV29ForTest creates or opens a v29 fixture. Use only with test databases.
func OpenV29ForTest(path string) (*sql.DB, error) {
	if err := UpgradeDomainToV29(context.Background(), path); err != nil {
		return nil, err
	}
	return privatesqlite.Open(path, false)
}

var transact = privatesqlite.Transact
