package native

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/zwhu/memlane/core/engine"
)

func inspectSQLiteSchema(ctx context.Context, dsn string, immutable bool) (err error) {
	// Immutable mode avoids creating sidecars for a checkpointed WAL database.
	// A live WAL may contain a schema version newer than the main file.
	params := "?mode=ro&_pragma=busy_timeout(5000)"
	if immutable {
		params += "&immutable=1"
	}
	db, err := sql.Open("sqlite", dsn+params)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, _, err = readStoreSchema(ctx, tx)
	return err
}

func readStoreSchema(ctx context.Context, tx *sql.Tx) (version int, empty bool, err error) {
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, false, err
	}
	switch version {
	case NativeSchemaVersion, 7:
		return version, false, requireMigrationTables(ctx, tx, version, "datasets", "graph_lexical", "graph_fts", "session_extract_work")
	case 6:
		return version, false, requireMigrationTables(ctx, tx, version, "datasets", "graph_lexical", "graph_fts")
	case 5, 4, 3:
		return version, false, requireMigrationTables(ctx, tx, version, "datasets", "graph_vectors", "graph_fts")
	case 2:
		return version, false, requireMigrationTables(ctx, tx, version, "datasets", "entities", "edges")
	case 0:
		var count, legacyCore int
		err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(name IN ('datasets','documents')),0)
 FROM main.sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'`).Scan(&count, &legacyCore)
		if err == nil && count != 0 && legacyCore != 2 {
			err = fmt.Errorf("%w: unrecognized unversioned native schema", engine.ErrConflict)
		}
		return version, count == 0, err
	default:
		return version, false, fmt.Errorf("%w: unsupported native schema version %d", engine.ErrConflict, version)
	}
}

func requireMigrationTables(ctx context.Context, tx *sql.Tx, version int, names ...string) error {
	for _, name := range names {
		exists, err := migrationTableExists(ctx, tx, name)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: native schema version %d is missing %s", engine.ErrConflict, version, name)
		}
	}
	return nil
}

func migrationTableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name=?)", name).Scan(&exists)
	return exists, err
}

func (s *sqliteStore) verifyOrUpgradeSchema(ctx context.Context) error {
	// The immutable precheck may have missed a WAL that appeared after stat.
	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	version, _, err := readStoreSchema(ctx, tx)
	if err = errors.Join(err, tx.Rollback()); err != nil || version == NativeSchemaVersion {
		return err
	}
	return s.upgradeSchema(ctx)
}

func (s *sqliteStore) upgradeSchema(ctx context.Context) (err error) {
	conn, err := s.writerDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer func() {
		if restoreErr := restoreMigrationForeignKeys(context.WithoutCancel(ctx), conn); restoreErr != nil {
			// Discard the physical connection if it cannot safely return to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, restoreErr)
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	var fkEnabled int
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fkEnabled); err != nil {
		return fmt.Errorf("verify native foreign keys disabled: %w", err)
	}
	if fkEnabled != 0 {
		return fmt.Errorf("native foreign keys failed to disable before migration (got %d)", fkEnabled)
	}
	// The writer's _txlock=immediate serializes schema changes across concurrent opens.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	return finishTx(tx, func(tx *sql.Tx) error {
		version, empty, err := readStoreSchema(ctx, tx)
		if err != nil || version == NativeSchemaVersion {
			return err
		}
		switch {
		case version == 7:
			return migrateV7ToV8(ctx, tx)
		case version == 6:
			// The only change is the private session work journal applied below.
		case version == 5:
			err = migrateV5ToV6(ctx, tx)
		case version == 4:
			if err = migrateV4ToV5(ctx, tx); err == nil {
				err = migrateV5ToV6(ctx, tx)
			}
		case version == 3 || version == 2:
			if err = migrateV3ToV4(ctx, tx); err == nil {
				if err = migrateV4ToV5(ctx, tx); err == nil {
					err = migrateV5ToV6(ctx, tx)
				}
			}
		case empty:
			_, err = tx.ExecContext(ctx, SchemaSQL)
		default:
			if err = migrateLegacySchema(ctx, tx); err == nil {
				err = finishGraphLexicalMigration(ctx, tx)
			}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, sessionWorkSQL); err != nil {
			return fmt.Errorf("install native session work journal: %w", err)
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", NativeSchemaVersion))
		return err
	})
}

func migrateV7ToV8(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
DROP TRIGGER IF EXISTS delete_session_extract_work_doc;
CREATE TRIGGER delete_session_extract_work_doc AFTER UPDATE OF lifecycle_state ON documents
WHEN NEW.lifecycle_state <> 'active' AND NEW.lifecycle_state <> OLD.lifecycle_state BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value = 'document:' || OLD.id);
END;
DELETE FROM session_extract_work
WHERE EXISTS (
    SELECT 1 FROM json_each(session_extract_work.references_json) AS ref
    JOIN documents AS d ON ref.value = 'document:' || d.id AND d.dataset_id = session_extract_work.dataset_id
    WHERE d.lifecycle_state <> 'active'
);
PRAGMA user_version = 8;`)
	return err
}

func restoreMigrationForeignKeys(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("restore native foreign keys: %w", err)
	}
	var enabled bool
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil {
		return fmt.Errorf("verify native foreign keys: %w", err)
	}
	if !enabled {
		return errors.New("native foreign keys remain disabled after migration")
	}
	return nil
}

func migrateLegacySchema(ctx context.Context, tx *sql.Tx) error {
	if err := dropAllVecTablesTx(ctx, tx); err != nil {
		return fmt.Errorf("drop legacy vec tables: %w", err)
	}
	tables, err := stageLegacyTables(ctx, tx)
	if err != nil {
		return fmt.Errorf("stage native v0 schema: %w", err)
	}
	// The unchanged tables and virtual indexes reference the original table names
	// and chunk rowids. Recreate the changed tables without renaming those references.
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS main."+table); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS main.embedding_spaces; DROP TABLE IF EXISTS main.chunks_fts;"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, SchemaSQL+copyNativeV2Rows); err != nil {
		return fmt.Errorf("copy native v0 rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');`); err != nil {
		return fmt.Errorf("rebuild chunks_fts for v0 migration: %w", err)
	}
	for _, table := range append(tables, "chunk_sequence") {
		if _, err := tx.ExecContext(ctx, "DROP TABLE temp._mig_"+table); err != nil {
			return err
		}
	}
	return nil
}

func finishGraphLexicalMigration(ctx context.Context, tx *sql.Tx) error {
	if err := seedGraphLexicalMigrationTx(ctx, tx); err != nil {
		return err
	}
	return verifyMigrationForeignKeysTx(ctx, tx, "v6")
}

func stageLegacyTables(ctx context.Context, tx *sql.Tx) ([]string, error) {
	tables := []string{"datasets", "documents", "raw_entries", "extract_attempts", "chunks", "model_handoffs", "file_scan_runs"}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE _mig_"+table+" AS SELECT * FROM main."+table); err != nil {
			return nil, err
		}
	}
	for _, old := range []struct{ table, columns string }{
		{"dataset_embedding_state", "dataset_id,active_space_id,building_space_id,backfill_state,last_error,updated_at"},
		{"conflict_watermarks", "dataset_id,last_reviewed_seq,dirty,failed_entity_ids_json,last_error,next_retry_at,updated_at"},
		{"chunk_embeddings", "space_id,chunk_id,content_hash,embedded_at"},
		{"model_runtime_state", "mode,model_digest,config_digest,output_language,last_op_id,updated_at"},
	} {
		exists, err := migrationTableExists(ctx, tx, old.table)
		if err != nil {
			return nil, err
		}
		query := "CREATE TEMP TABLE _mig_" + old.table
		if exists {
			query += " AS SELECT " + old.columns + " FROM main." + old.table
		} else {
			query += "(" + old.columns + ")"
		}
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return nil, err
		}
		tables = append(tables, old.table)
	}
	_, err := tx.ExecContext(ctx, "CREATE TEMP TABLE _mig_chunk_sequence AS SELECT seq FROM main.sqlite_sequence WHERE name='chunks'")
	return tables, err
}

const copyNativeV2Rows = `
INSERT INTO datasets(id,name,kind,protected,created_at,
    conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,conflict_last_error,conflict_next_retry_at,conflict_updated_at)
SELECT d.id,d.name,d.kind,d.protected,d.created_at,
    coalesce(w.last_reviewed_seq,0),coalesce(w.dirty,0),coalesce(w.failed_entity_ids_json,'[]'),
    coalesce(w.last_error,''),coalesce(w.next_retry_at,''),coalesce(w.updated_at,'')
FROM _mig_datasets d
LEFT JOIN _mig_conflict_watermarks w ON w.dataset_id=d.id
WHERE d.kind <> 'code';

INSERT INTO documents(id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,lesson_type,state_key,
    common_category,root_id,source_path,source_mtime_ns,last_seen_gen,effective_date,effective_date_src,extract_state,
    lifecycle_state,superseded_by_doc,index_revoked_at,metadata_json,created_at,updated_at)
SELECT id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,lesson_type,state_key,
    common_category,root_id,source_path,source_mtime_ns,last_seen_gen,effective_date,effective_date_src,extract_state,
    lifecycle_state,superseded_by_doc,index_revoked_at,metadata_json,created_at,updated_at
FROM _mig_documents
WHERE kind <> 'code' AND dataset_id IN (SELECT id FROM datasets);

INSERT INTO raw_entries(id,dataset_id,session_id,user_id,agent_id,kind,idempotency_key,content_hash,payload_json,
    context_date,distill_state,last_attempt_id,distilled_at,created_at)
SELECT id,dataset_id,session_id,user_id,agent_id,kind,idempotency_key,content_hash,payload_json,
    context_date,distill_state,last_attempt_id,distilled_at,created_at
FROM _mig_raw_entries
WHERE dataset_id IN (SELECT id FROM datasets);

INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,model_digest,pipeline_run_id,
    covered_entry_ids_json,touched_doc_ids_json,llm_calls,error_class,error_message,started_at,finished_at)
SELECT attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,model_digest,pipeline_run_id,
    covered_entry_ids_json,touched_doc_ids_json,llm_calls,error_class,error_message,started_at,finished_at
FROM _mig_extract_attempts
WHERE dataset_id IN (SELECT id FROM datasets);

INSERT INTO chunks(id,dataset_id,document_id,raw_entry_id,kind,chunk_index,title,heading_path,text,exact_tokens,fts_tokens,
    content_hash,created_at)
SELECT c.id,c.dataset_id,c.document_id,c.raw_entry_id,c.kind,c.chunk_index,c.title,c.heading_path,c.text,c.exact_tokens,c.fts_tokens,
    c.content_hash,c.created_at
FROM _mig_chunks c
WHERE c.kind <> 'code' AND c.dataset_id IN (SELECT id FROM datasets);

-- Explicit inserts restore max(id). Also keep a higher historical sequence when
-- the last allocated row was deleted, including when no chunks survive.
UPDATE main.sqlite_sequence SET seq=(SELECT seq FROM _mig_chunk_sequence)
WHERE name='chunks' AND seq<(SELECT seq FROM _mig_chunk_sequence);
INSERT INTO main.sqlite_sequence(name,seq)
SELECT 'chunks',seq FROM _mig_chunk_sequence
WHERE NOT EXISTS(SELECT 1 FROM main.sqlite_sequence WHERE name='chunks');

INSERT INTO model_handoffs(operation_id,config_digest,model_digest,output_language,status,error_message,started_at,finished_at)
SELECT operation_id,config_digest,model_digest,output_language,status,error_message,started_at,finished_at
FROM _mig_model_handoffs;

UPDATE model_handoffs AS h SET status='applied',is_current=1,
    model_digest=coalesce(nullif(rt.model_digest,''),h.model_digest),
    config_digest=coalesce(nullif(rt.config_digest,''),h.config_digest),
    output_language=coalesce(nullif(rt.output_language,''),h.output_language),
    finished_at=coalesce(nullif(h.finished_at,''),rt.updated_at)
FROM _mig_model_runtime_state rt
WHERE rt.mode='ready' AND rt.last_op_id<>'' AND h.operation_id=rt.last_op_id;

WITH RECURSIVE current_ids(suffix, operation_id) AS (
    VALUES(0,'migrated-v2-current')
    UNION ALL
    SELECT suffix+1,'migrated-v2-current-' || (suffix+1) FROM current_ids
    WHERE EXISTS(SELECT 1 FROM model_handoffs h WHERE h.operation_id=current_ids.operation_id)
)
INSERT INTO model_handoffs(operation_id,config_digest,model_digest,output_language,status,started_at,finished_at,is_current)
SELECT coalesce(nullif(rt.last_op_id,''),(SELECT operation_id FROM current_ids ORDER BY suffix DESC LIMIT 1)),
    rt.config_digest,rt.model_digest,rt.output_language,'applied',rt.updated_at,rt.updated_at,1
FROM _mig_model_runtime_state rt
WHERE rt.mode='ready' AND NOT EXISTS(SELECT 1 FROM model_handoffs WHERE is_current=1);

INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,scanned_count,added_count,updated_count,
    deleted_count,skipped_count,error_dirs_json,started_at,finished_at)
SELECT scan_id,dataset_id,root_id,generation,phase,scanned_count,added_count,updated_count,
    deleted_count,skipped_count,error_dirs_json,started_at,finished_at
FROM _mig_file_scan_runs;
`
