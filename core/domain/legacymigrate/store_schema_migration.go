package legacymigrate

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateStoreSchema(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 3 {
		const text = "TEXT NOT NULL DEFAULT ''"
		if err := addMissingColumns(ctx, tx, "projects", schemaColumn{"auto_capture_reason", text}, schemaColumn{"auto_capture_actor", text}); err != nil {
			return err
		}
		if err := addMissingColumns(ctx, tx, "capture_inbox", schemaColumn{"last_error_at", text}); err != nil {
			return err
		}
	}

	if version < 4 {
		if err := execSQL(ctx, tx, sessionRelationsDDL); err != nil {
			return fmt.Errorf("migrate session_relations: %w", err)
		}
	}
	if version < 5 {
		if err := execSQL(ctx, tx, sessionFlushDDL); err != nil {
			return fmt.Errorf("migrate session_flush_jobs: %w", err)
		}
		if err := execSQL(ctx, tx, captureInboxV5IndexesDDL); err != nil {
			return fmt.Errorf("migrate capture_inbox indexes: %w", err)
		}
	}
	if version < 6 {
		if err := migrateCaptureTablesToV6(ctx, tx); err != nil {
			return err
		}
	}
	if version < 7 {
		if err := migrateSessionFlushToV7(ctx, tx); err != nil {
			return err
		}
	}
	if version < 8 {
		if err := migrateCatalogToV8(ctx, tx); err != nil {
			return err
		}
	}
	if version < 9 {
		return migrateCaptureMessages(ctx, tx)
	}
	return nil
}

func migrateCatalogToV8(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `
DROP TABLE IF EXISTS ui_read_items;
DROP TABLE IF EXISTS ui_read_scopes;
DROP INDEX IF EXISTS idx_catalog_docs_unread;
`); err != nil {
		return fmt.Errorf("remove retired reading state: %w", err)
	}
	for _, column := range []string{"created_at_invalid", "doc_seq"} {
		exists, err := columnExists(ctx, tx, "catalog_docs", column)
		if err != nil {
			return fmt.Errorf("inspect catalog_docs.%s: %w", column, err)
		}
		if exists {
			if err := execSQL(ctx, tx, "ALTER TABLE catalog_docs DROP COLUMN "+column); err != nil {
				return fmt.Errorf("migrate catalog_docs.%s: %w", column, err)
			}
		}
	}
	return nil
}

func migrateSessionFlushToV7(ctx context.Context, tx *sql.Tx) error {
	if err := addMissingColumns(ctx, tx, "session_flush_jobs",
		schemaColumn{"ready_at", "TEXT NOT NULL DEFAULT ''"},
		schemaColumn{"first_queued_at", "TEXT NOT NULL DEFAULT ''"},
		schemaColumn{"pending_qa_count", "INTEGER NOT NULL DEFAULT 0"},
	); err != nil {
		return err
	}
	return execSQL(ctx, tx, `CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_ready ON session_flush_jobs(status,ready_at,updated_at)`)
}

func migrateCaptureTablesToV6(ctx context.Context, tx *sql.Tx) error {
	const inboxRebuildDDL = `
CREATE TABLE capture_inbox_v6 (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, agent_id TEXT NOT NULL, session_id TEXT NOT NULL,
 message_id TEXT NOT NULL, capture_key TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, payload_json TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
INSERT INTO capture_inbox_v6 (id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,attempts,created_at,updated_at)
 SELECT id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,attempts,created_at,updated_at
 FROM capture_inbox;
DROP TABLE capture_inbox;
ALTER TABLE capture_inbox_v6 RENAME TO capture_inbox;
CREATE INDEX IF NOT EXISTS idx_capture_inbox_status_updated ON capture_inbox(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_project_status ON capture_inbox(project_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_claim ON capture_inbox(status,created_at);
` + captureInboxV5IndexesDDL
	if err := execSQL(ctx, tx, inboxRebuildDDL); err != nil {
		return fmt.Errorf("migrate capture_inbox to v6: %w", err)
	}

	hasFlushLastErrorAt, err := columnExists(ctx, tx, "session_flush_jobs", "last_error_at")
	if err != nil {
		return fmt.Errorf("inspect session_flush_jobs columns: %w", err)
	}
	flushLastErrorAtExpr := "''"
	if hasFlushLastErrorAt {
		flushLastErrorAtExpr = "last_error_at"
	}

	flushRebuildDDL := `
CREATE TABLE session_flush_jobs_v6 (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, session_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, rerun_requested INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 UNIQUE(dataset_id,session_id)
);
INSERT INTO session_flush_jobs_v6 (id,project_id,dataset_id,session_id,status,last_error,last_error_at,attempts,rerun_requested,created_at,updated_at)
 SELECT id,project_id,dataset_id,session_id,status,last_error,` + flushLastErrorAtExpr + `,attempts,rerun_requested,created_at,updated_at
 FROM session_flush_jobs;
DROP TABLE session_flush_jobs;
ALTER TABLE session_flush_jobs_v6 RENAME TO session_flush_jobs;
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_status_updated ON session_flush_jobs(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_project_status ON session_flush_jobs(project_id,status);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_claim ON session_flush_jobs(status,created_at);
`
	if err := execSQL(ctx, tx, flushRebuildDDL); err != nil {
		return fmt.Errorf("migrate session_flush_jobs to v6: %w", err)
	}
	if err := execSQL(ctx, tx, `
CREATE TABLE IF NOT EXISTS removed_session_owners (
 dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, removed_at TEXT NOT NULL,
 PRIMARY KEY(dataset_id, session_id)
);
CREATE INDEX IF NOT EXISTS idx_removed_session_owners_session ON removed_session_owners(session_id);
`); err != nil {
		return fmt.Errorf("migrate removed_session_owners to v6: %w", err)
	}
	if err := normalizeStoredProjectUUIDsTx(ctx, tx); err != nil {
		return fmt.Errorf("normalize project UUIDs to v6: %w", err)
	}
	return nil
}

func normalizeStoredProjectUUIDsTx(ctx context.Context, tx *sql.Tx) error {
	type projRow struct {
		id, ds, codeDS string
	}
	projects, err := queryList(ctx, tx, func(row scanner) (projRow, error) {
		var r projRow
		err := row.Scan(&r.id, &r.ds, &r.codeDS)
		return r, err
	}, `SELECT id, dataset_id, code_dataset_id FROM projects`)
	if err != nil {
		return err
	}
	for _, r := range projects {
		newDS, newCode := CanonicalUUID(r.ds), CanonicalUUID(r.codeDS)
		if newDS != r.ds || newCode != r.codeDS {
			if err := execSQL(ctx, tx, `UPDATE projects SET dataset_id=?, code_dataset_id=? WHERE id=?`, newDS, newCode, r.id); err != nil {
				return err
			}
		}
	}
	type commonRow struct {
		singleton int
		ds        string
	}
	commons, err := queryList(ctx, tx, func(row scanner) (commonRow, error) {
		var r commonRow
		err := row.Scan(&r.singleton, &r.ds)
		return r, err
	}, `SELECT singleton, dataset_id FROM common_config`)
	if err != nil {
		return err
	}
	for _, r := range commons {
		if newDS := CanonicalUUID(r.ds); newDS != r.ds {
			if err := execSQL(ctx, tx, `UPDATE common_config SET dataset_id=? WHERE singleton=?`, newDS, r.singleton); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateAgentModelSelection(ctx context.Context, tx *sql.Tx) error {
	const text = "TEXT NOT NULL DEFAULT ''"
	return addMissingColumns(ctx, tx, "generation_profiles",
		schemaColumn{"agent_model_mode", text}, schemaColumn{"reasoning_effort", text})
}

type migrationStep struct {
	version int
	name    string
	apply   func(context.Context, *sql.Tx) error
}

func runMigrationSteps(ctx context.Context, tx *sql.Tx, current int, steps []migrationStep) error {
	for _, step := range steps {
		if current >= step.version {
			continue
		}
		if err := step.apply(ctx, tx); err != nil {
			if step.name != "" {
				return fmt.Errorf("%s: %w", step.name, err)
			}
			return err
		}
	}
	return nil
}

func migrateUnpublishedStore(ctx context.Context, tx *sql.Tx, version int) (string, error) {
	// Bootstrap the historical sources before the conversions that read them.
	for _, source := range []struct {
		version int
		ddl     string
	}{
		{21, storeBaseDDL},
		{20, operationsWorkSourcesDDL},
		{19, recallDDL + operationsHistoryDDL},
		{18, catalogDDL + provenanceDDL + recallDocCountsDDL},
		{17, captureMessagesDDL + conversationSessionsDDL},
		{16, legacySessionDDL},
	} {
		if version < source.version {
			if err := execSQL(ctx, tx, source.ddl); err != nil {
				return "", err
			}
		}
	}
	if version > 0 && version < 9 {
		if err := execSQL(ctx, tx, captureDDL); err != nil {
			return "", err
		}
		if err := migrateStoreSchema(ctx, tx, version); err != nil {
			return "", err
		}
	}

	// The order follows the dependencies between the historical tables.
	if err := runMigrationSteps(ctx, tx, version, []migrationStep{
		{16, "", migrateConversationSessions},
		{10, "", migrateCaptureArchive},
		{11, "", migrateAuxiliaryArchiveSchema},
		{12, "", func(ctx context.Context, tx *sql.Tx) error {
			return execSQL(ctx, tx, `
				ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_at TEXT NOT NULL DEFAULT '';
				ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_fingerprint TEXT NOT NULL DEFAULT '';
			`)
		}},
		{13, "", migrateAgentModelSelection},
		{14, "", func(ctx context.Context, tx *sql.Tx) error {
			if version == 0 {
				return nil
			}
			return migrateCatalogStates(ctx, tx)
		}},
		{15, "", func(ctx context.Context, tx *sql.Tx) error {
			if version == 0 {
				return nil
			}
			if err := execSQL(ctx, tx, retiredHistorySourceDDL); err != nil {
				return err
			}
			return archiveRetiredHistory(ctx, tx)
		}},
		{17, "", migrateConversationMessages},
		{11, "", migrateAuxiliaryArchiveRows},
		{18, "", migrateCatalogDocuments},
		{19, "", migrateOperationsRecall},
		{20, "", migrateOperationsWork},
	}); err != nil {
		return "", err
	}
	now := NowUTCNS()
	if version < 21 {
		if err := migrateRegistryRows(ctx, tx); err != nil {
			return "", err
		}
		if err := execSQL(ctx, tx, `
			INSERT INTO registry(record_kind,access,capture,auto_process) VALUES('defaults','maintain',1,1)
				`+registrySingletonConflict+` DO NOTHING;
			INSERT INTO registry(record_kind,updated_at) VALUES('generation_state',?)
				`+registrySingletonConflict+` DO NOTHING;`, now); err != nil {
			return "", err
		}
	}
	if version < 22 {
		return now, migrateRegistryGlobal(ctx, tx)
	}
	return now, nil
}

type schemaColumn struct{ name, ddl string }

func columnExists(ctx context.Context, tx *sql.Tx, table, column string) (exists bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", table, column).Scan(&exists)
	return
}

// Identifiers and definitions are fixed by the corresponding migration.
func addMissingColumns(ctx context.Context, tx *sql.Tx, table string, columns ...schemaColumn) error {
	for _, column := range columns {
		exists, err := columnExists(ctx, tx, table, column.name)
		if err != nil {
			return fmt.Errorf("inspect %s.%s: %w", table, column.name, err)
		}
		if !exists {
			if err := execSQL(ctx, tx, "ALTER TABLE "+table+" ADD COLUMN "+column.name+" "+column.ddl); err != nil {
				return fmt.Errorf("add %s.%s: %w", table, column.name, err)
			}
		}
	}
	return nil
}
