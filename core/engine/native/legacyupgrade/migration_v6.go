package legacyupgrade

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	// Retained solely for safely dropping legacy pre-v6 vec0 virtual tables
	// (chunks_vec_<DIMS>, graph_vec_<DIMS>) during schema migration to v6.
	// Runtime code performs zero vec0 table creation, writes, queries, or vec_version() checks.
	_ "modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"
)

func dimensionVecTables(ctx context.Context, tx *sql.Tx, prefix string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name GLOB ?", prefix+"[0-9]*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		dims, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err == nil && dims >= 1 && dims <= 8192 && name == prefix+strconv.Itoa(dims) {
			names = append(names, name)
		}
	}
	return names, rows.Err()
}

func dropAllVecTablesTx(ctx context.Context, tx *sql.Tx) error {
	for _, prefix := range []string{"chunks_vec_", "graph_vec_"} {
		tables, err := dimensionVecTables(ctx, tx, prefix)
		if err != nil {
			return err
		}
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
				return fmt.Errorf("drop legacy vec0 table %s: %w", table, err)
			}
		}
	}
	return nil
}

// The v6 definitions are also the destination of the pre-v2 migration.
// Retain the original table names in foreign keys while copying each table.
func migrateV5ToV6(ctx context.Context, tx *sql.Tx) error {
	if err := dropAllVecTablesTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS chunks_fts; DROP TABLE IF EXISTS graph_fts;
CREATE TEMP TABLE _mig_chunk_sequence AS SELECT seq FROM main.sqlite_sequence WHERE name='chunks';`); err != nil {
		return err
	}
	for _, table := range []struct {
		name, columns, selectColumns string
		indexes                      []string
	}{
		{
			name:          "datasets",
			columns:       "id,name,kind,protected,created_at,conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,conflict_last_error,conflict_next_retry_at,conflict_updated_at",
			selectColumns: "id,name,CASE WHEN kind='code' THEN 'project' ELSE kind END,protected,created_at,conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,conflict_last_error,conflict_next_retry_at,conflict_updated_at",
		},
		{
			name:    "documents",
			columns: "id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,lesson_type,state_key,common_category,root_id,source_path,source_mtime_ns,last_seen_gen,effective_date,effective_date_src,extract_state,lifecycle_state,superseded_by_doc,index_revoked_at,metadata_json,created_at,updated_at",
			indexes: []string{"idx_docs_active", "idx_docs_idem", "idx_docs_file_path"},
		},
		{
			name:    "file_scan_runs",
			columns: "scan_id,dataset_id,root_id,generation,phase,scanned_count,added_count,updated_count,deleted_count,skipped_count,error_dirs_json,started_at,finished_at,scan_kind",
			indexes: []string{"idx_file_scan_runs_ds"},
		},
		{
			name:    "chunks",
			columns: "id,dataset_id,document_id,raw_entry_id,kind,chunk_index,title,heading_path,text,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,content_hash,created_at",
			indexes: []string{"idx_chunks_doc", "idx_chunks_raw"},
		},
	} {
		prefix := "CREATE TABLE IF NOT EXISTS " + table.name
		ddl := strings.Replace(schemaStatement(prefix), prefix, "CREATE TABLE "+table.name+"_new", 1)
		selectColumns := table.selectColumns
		if selectColumns == "" {
			selectColumns = table.columns
		}
		copySQL := fmt.Sprintf("INSERT INTO %[1]s_new(%[2]s) SELECT %[3]s FROM %[1]s; DROP TABLE %[1]s; ALTER TABLE %[1]s_new RENAME TO %[1]s;", table.name, table.columns, selectColumns)
		for _, index := range table.indexes {
			copySQL += schemaIndex(index)
		}
		if _, err := tx.ExecContext(ctx, ddl+copySQL); err != nil {
			return fmt.Errorf("rebuild %s for v6: %w", table.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, restoreChunkSequenceSQL+`DROP TABLE temp._mig_chunk_sequence;`+
		schemaIndex("idx_entity_aliases_entity")+schemaStatement("CREATE TABLE IF NOT EXISTS graph_lexical")); err != nil {
		return err
	}
	hasVectors, err := migrationTableExists(ctx, tx, "graph_vectors")
	if err != nil {
		return err
	}
	if hasVectors {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO graph_lexical(id,dataset_id,target_kind,target_id,text,exact_tokens,fts_tokens,content_hash,updated_at)
SELECT id,dataset_id,target_kind,target_id,text,exact_tokens,fts_tokens,content_hash,updated_at FROM graph_vectors;
DROP TABLE graph_vectors;`); err != nil {
			return fmt.Errorf("migrate graph_vectors to graph_lexical: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS embedding_spaces;`+
		schemaStatement("CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts")+
		schemaStatement("CREATE VIRTUAL TABLE IF NOT EXISTS graph_fts")+
		`INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');
          INSERT INTO graph_fts(graph_fts) VALUES('rebuild');`); err != nil {
		return fmt.Errorf("rebuild fts tables for v6: %w", err)
	}
	return finishGraphLexicalMigration(ctx, tx)
}

func schemaStatement(prefix string) string {
	_, rest, found := strings.Cut(schemaSQL, "\n"+prefix+" ")
	if !found && strings.HasPrefix(schemaSQL, prefix+" ") {
		rest, found = strings.CutPrefix(schemaSQL, prefix+" ")
	}
	if !found {
		panic("missing legacy schema statement: " + prefix)
	}
	statement, _, _ := strings.Cut(rest, ";")
	return prefix + " " + statement + ";"
}

func schemaIndex(name string) string {
	prefix := "INDEX IF NOT EXISTS " + name
	if strings.Contains(schemaSQL, "\nCREATE UNIQUE "+prefix+" ") {
		return schemaStatement("CREATE UNIQUE " + prefix)
	}
	return schemaStatement("CREATE " + prefix)
}

func verifyMigrationForeignKeysTx(ctx context.Context, tx *sql.Tx, label string) error {
	var table, parent string
	var rowID sql.NullInt64
	var fk int
	err := tx.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&table, &rowID, &parent, &fk)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("native %s foreign key violation: %s row %v references %s (key %d)", label, table, rowID, parent, fk)
}
