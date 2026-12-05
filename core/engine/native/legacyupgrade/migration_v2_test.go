package legacyupgrade

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreV2MigrationPreservesRowsAndIndexes(t *testing.T) {
	for _, version := range []int{0, 1} {
		t.Run(fmt.Sprintf("version_%d", version), func(t *testing.T) {
			assertPreV2MigrationPreservesRows(t, version)
		})
	}
}

func assertPreV2MigrationPreservesRows(t *testing.T, version int) {
	t.Helper()
	path, legacy := openLegacyMigrationDB(t)
	seed, err := os.ReadFile("../testdata/migration_v0_rows.sql")
	must(t, err)
	_, err = legacy.ExecContext(t.Context(), string(seed))
	must(t, err)
	_, err = legacy.ExecContext(t.Context(), "DROP INDEX idx_edges_src")
	must(t, err)
	must(t, finishTx(mustBeginMigrationTestTx(t, legacy), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `CREATE VIRTUAL TABLE IF NOT EXISTS chunks_vec_4 USING vec0(
 dataset_id text partition key, chunk_id integer primary key, kind text, embedding float[4])`); err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), "INSERT INTO chunks_vec_4(chunk_id,dataset_id,kind,embedding) VALUES(7,'ds','memory',?),(42,'ds','file',?)",
			testFloat32Bytes([]float32{1, 0, 0, 0}), testFloat32Bytes([]float32{0, 1, 0, 0}))
		return err
	}))
	execSQL(t, legacy, fmt.Sprintf("PRAGMA user_version = %d", version))
	assertMigrationValue(t, legacy, nativeBusinessTableCountSQL, 18)

	// Capture every original non-vector table row.
	snapshots := map[string]string{}
	for _, table := range []string{
		"documents", "raw_entries", "extract_attempts", "file_scan_runs", "model_handoffs",
		"project_content_roots", "extract_attempt_entries", "entities", "entity_aliases", "edges", "edge_sources",
	} {
		q := "SELECT group_concat(name,',') FROM pragma_table_info('" + table + "')"
		var columns string
		must(t, legacy.QueryRowContext(t.Context(), q).Scan(&columns))
		query := "SELECT json_array(" + columns + ") FROM " + table
		if table == "model_handoffs" {
			query += " WHERE operation_id<>'current'"
		}
		query += " ORDER BY 1"
		snapshots[query] = migrationStrings(t, legacy, query)
	}
	must(t, legacy.Close())

	must(t, Upgrade(t.Context(), path))
	reader := openMigrationTestDB(t, path)
	assertV8Schema(t, reader)
	for query, want := range snapshots {
		if got := migrationStrings(t, reader, query); got != want {
			t.Errorf("%s\ngot  %s\nwant %s", query, got, want)
		}
	}
	assertMigrationValue(t, reader, `SELECT json_array(conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,
    conflict_last_error,conflict_next_retry_at,conflict_updated_at) FROM datasets WHERE id='ds'`,
		`[12,1,"[\"service\"]","conflict warning","conflict-retry","conflict-stamp"]`)
	assertMigrationValue(t, reader, `SELECT json_array(conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,
    conflict_last_error,conflict_next_retry_at,conflict_updated_at) FROM datasets WHERE id='common'`,
		`[0,0,"[]","","",""]`)
	assertMigrationValue(t, reader, "SELECT count(*) FROM raw_entries WHERE tool_graph_state='pending' AND tool_graph_doc_id='' AND tool_graph_op_id='' AND tool_graph_updated_at=''", 2)
	assertMigrationValue(t, reader, "SELECT scan_kind FROM file_scan_runs WHERE scan_id='scan'", "file_sync")
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='idx_edges_src'", 1)
	assertMigrationValue(t, reader, "SELECT seq FROM sqlite_sequence WHERE name='chunks'", 208)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_lexical", 3)
	assertMigrationValue(t, reader, `SELECT group_concat(target_id,',') FROM
 (SELECT target_id FROM graph_lexical ORDER BY target_id)`, "new,port,service")
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_lexical WHERE target_id='old'", 0)
	execSQL(t, reader, "INSERT INTO graph_fts(graph_fts,rank) VALUES('integrity-check',1)")
	assertGraphFTSCount(t, reader, `"daemon"`, 1)
	assertGraphFTSCount(t, reader, `"uses new port"`, 1)
	assertGraphFTSCount(t, reader, `"used old port"`, 0)
	assertMigrationValue(t, reader, "SELECT rowid FROM chunks_fts WHERE chunks_fts MATCH 'retention'", 7)
	execSQL(t, reader, "INSERT INTO chunks_fts(chunks_fts) VALUES('integrity-check')")
	execSQL(t, reader, "INSERT INTO chunks_fts(chunks_fts,rank) VALUES('integrity-check',1)")
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE name GLOB '*_vec_*' OR name IN ('embedding_spaces','graph_vectors')", 0)

	assertMigrationValue(t, reader, "SELECT json_array(status,started_at,finished_at) FROM model_handoffs WHERE operation_id='current'",
		`["applied","handoff-start","runtime-stamp"]`)

}

func TestNativeV0MigrationRollsBackOnForeignKeyViolation(t *testing.T) {
	path, legacy := openLegacyMigrationDB(t)
	_, err := legacy.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF;
INSERT INTO entity_aliases VALUES('orphan-dataset','alias','orphan-entity');`)
	must(t, err)
	must(t, legacy.Close())

	err = Upgrade(t.Context(), path)
	if err == nil || !strings.Contains(err.Error(), "entity_aliases") {
		t.Fatalf("migration error = %v, want foreign key violation naming entity_aliases", err)
	}
	legacy = openMigrationTestDB(t, path)
	assertMigrationValue(t, legacy, "PRAGMA user_version", 0)
	assertMigrationValue(t, legacy, nativeBusinessTableCountSQL, 18)
	assertMigrationValue(t, legacy, "SELECT count(*) FROM pragma_table_info('datasets') WHERE name='embed_updated_at'", 0)
	assertMigrationValue(t, legacy, "SELECT entity_id FROM entity_aliases WHERE norm_alias='alias'", "orphan-entity")
}

// vec0 creates internal tables under the dimension table's prefix.
const nativeBusinessTableCountSQL = `SELECT count(*) FROM pragma_table_list
 WHERE schema='main' AND type='table' AND name NOT GLOB 'sqlite_*' AND name NOT GLOB 'chunks_vec_[0-9]*'
 AND name NOT GLOB 'graph_vec_[0-9]*'`

func assertV8Schema(t *testing.T, reader *sql.DB) {
	t.Helper()
	assertMigrationValue(t, reader, "PRAGMA user_version", schemaVersion)
	assertMigrationValue(t, reader, nativeBusinessTableCountSQL, 15)
	assertMigrationValue(t, reader, "SELECT count(*) FROM pragma_table_list WHERE name='graph_fts' AND type='virtual'", 1)
	assertMigrationValue(t, reader, `SELECT count(*) FROM sqlite_schema WHERE name IN
 ('dataset_embedding_state','chunk_embeddings','idx_chunk_emb_ds','conflict_watermarks','model_runtime_state')`, 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM pragma_foreign_key_check", 0)
	assertMigrationValue(t, reader, "PRAGMA foreign_keys", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_temp_schema WHERE name GLOB '_mig_*'", 0)
}

func assertMigrationValue[T comparable](t *testing.T, db *sql.DB, query string, want T) {
	t.Helper()
	var got T
	must(t, db.QueryRowContext(t.Context(), query).Scan(&got))
	if got != want {
		t.Errorf("%s = %v, want %v", query, got, want)
	}
}

func migrationStrings(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	must(t, err)
	values, err := collectRows(rows, func(row *sql.Rows) (string, error) {
		var value string
		err := row.Scan(&value)
		return value, err
	})
	if err != nil {
		t.Fatal(fmt.Errorf("snapshot %s: %w", query, err))
	}
	return strings.Join(values, "\n")
}

func openLegacyMigrationDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory.sqlite3")
	db := openMigrationTestDB(t, path)
	schema, err := os.ReadFile("../testdata/schema_v0.sql")
	must(t, err)
	_, err = db.ExecContext(t.Context(), string(schema))
	must(t, err)
	return path, db
}

func openMigrationTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	db, err := sql.Open("sqlite", dsn+"?_pragma=foreign_keys(1)")
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func TestNativeV2MigrationPreservesRowsAndBackfillsGraph(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "memory.sqlite3")
	legacy := openMigrationTestDB(t, path)
	schema, err := os.ReadFile("../testdata/schema_v2.sql")
	must(t, err)
	_, err = legacy.ExecContext(ctx, string(schema))
	must(t, err)
	_, err = legacy.ExecContext(ctx, `
PRAGMA user_version=2;
INSERT INTO embedding_spaces(id,provider,model,dims,created_at) VALUES('space','test','v2-graph',4,'now');
INSERT INTO datasets(id,name,created_at,embed_active_space_id,embed_backfill_state) VALUES('ds','Project','now','space','ready');
INSERT INTO project_content_roots(root_id,dataset_id,canonical_path,updated_at) VALUES('root','ds','/example','now');
INSERT INTO documents(id,dataset_id,kind,content,content_hash,root_id,source_path,created_at,updated_at) VALUES
 ('memory','ds','memory','Memlane 使用 pnpm 管理依赖','memory-hash',NULL,'','now','now');
INSERT INTO chunks(id,dataset_id,document_id,kind,text,fts_tokens,content_hash,vector_state,embed_space_id,embed_content_hash,embedded_at,created_at)
 VALUES(7,'ds','memory','memory','Memlane 使用 pnpm 管理依赖','memlane pnpm','chunk-hash','indexed','space','chunk-hash','prior','now');
INSERT INTO chunks_fts(rowid,exact_tokens,fts_tokens,title,heading_path)
 SELECT id,exact_tokens,fts_tokens,title,heading_path FROM chunks;
UPDATE sqlite_sequence SET seq=42 WHERE name='chunks';
INSERT INTO entities VALUES
 ('project','ds','Memlane','project','memlane','','now'),
 ('tool','ds','pnpm','tool','pnpm','Package tool','now');
INSERT INTO entity_aliases VALUES ('ds','zeta','tool'),('ds','package manager','tool'),('ds','pnpm','tool');
INSERT INTO edges(id,dataset_id,src_id,dst_id,rel,fact_text,superseded_by,created_at) VALUES
 ('new','ds','project','tool','uses',' Memlane 使用 pnpm 管理依赖 ',NULL,'now'),
 ('old','ds','project','tool','uses','prior tool','new','now');
INSERT INTO edge_sources VALUES ('ds','new','memory','memory-hash'),('ds','old','memory','memory-hash');
`)
	must(t, err)
	must(t, finishTx(mustBeginMigrationTestTx(t, legacy), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS chunks_vec_4 USING vec0(
 dataset_id text partition key, chunk_id integer primary key, kind text, embedding float[4])`); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO chunks_vec_4(chunk_id,dataset_id,kind,embedding) VALUES(7,'ds','memory',?)",
			testFloat32Bytes([]float32{0, 4, 0, 0}))
		return err
	}))
	assertMigrationValue(t, legacy, "PRAGMA user_version", 2)
	assertMigrationValue(t, legacy, nativeBusinessTableCountSQL, 14)
	snapshots := make(map[string]string)
	for _, table := range []string{
		"documents", "raw_entries", "extract_attempts", "file_scan_runs", "model_handoffs",
		"project_content_roots", "extract_attempt_entries", "entities", "entity_aliases", "edges", "edge_sources",
	} {
		var columns string
		must(t, legacy.QueryRowContext(ctx, "SELECT group_concat(name,',') FROM pragma_table_info(?)", table).Scan(&columns))
		query := "SELECT json_array(" + columns + ") FROM " + table + " ORDER BY 1"
		snapshots[query] = migrationStrings(t, legacy, query)
	}
	const ftsSnapshot = "SELECT json_array(rowid,fts_tokens) FROM chunks_fts WHERE chunks_fts MATCH 'pnpm' ORDER BY rowid"
	snapshots[ftsSnapshot] = migrationStrings(t, legacy, ftsSnapshot)
	if snapshots[ftsSnapshot] == "" {
		t.Fatalf("empty v2 index snapshot for %s", ftsSnapshot)
	}
	must(t, legacy.Close())

	must(t, Upgrade(ctx, path))
	reader := openMigrationTestDB(t, path)
	assertV8Schema(t, reader)
	for query, want := range snapshots {
		if got := migrationStrings(t, reader, query); got != want {
			t.Errorf("%s\ngot  %s\nwant %s", query, got, want)
		}
	}
	assertMigrationValue(t, reader, "SELECT seq FROM sqlite_sequence WHERE name='chunks'", 42)
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE name GLOB '*_vec_*' OR name IN ('embedding_spaces','graph_vectors')", 0)
	wantText := map[string]string{"project": "Memlane (project)", "tool": "pnpm (tool) | package manager, zeta | Package tool", "new": "Memlane 使用 pnpm 管理依赖"}
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_lexical", len(wantText))
	for id, want := range wantText {
		var text, hash string
		must(t, reader.QueryRowContext(ctx, "SELECT text,content_hash FROM graph_lexical WHERE target_id=?", id).Scan(&text, &hash))
		if text != want || hash != contentHash(want) {
			t.Errorf("migrated %s: text=%q hash=%q", id, text, hash)
		}
	}
	execSQL(t, reader, "INSERT INTO graph_fts(graph_fts,rank) VALUES('integrity-check',1)")
	assertGraphFTSCount(t, reader, `"package manager"`, 1)
	assertGraphFTSCount(t, reader, `"管理"`, 1)
	assertGraphFTSCount(t, reader, `"prior tool"`, 0)
	assertGraphFTSCount(t, reader, `"defines run"`, 0)
	var schemaVersion int
	must(t, reader.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion))
	must(t, reader.Close())

	// An already upgraded v8 copy must not rewrite the schema.
	must(t, Upgrade(ctx, path))
	assertMigrationValue(t, openMigrationTestDB(t, path), "PRAGMA schema_version", schemaVersion)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func execSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query)
	must(t, err)
}

func assertGraphFTSCount(t *testing.T, db *sql.DB, match string, want int) {
	t.Helper()
	var count int
	must(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM graph_fts WHERE graph_fts MATCH ?", match).Scan(&count))
	if count != want {
		t.Fatalf("graph FTS match %q: count %d, want %d", match, count, want)
	}
}
func mustBeginMigrationTestTx(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	return tx
}
