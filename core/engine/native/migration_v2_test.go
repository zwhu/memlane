package native

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestNativeFreshV2Schema(t *testing.T) {
	e, err := Open(t.Context(), Config{StorePath: t.TempDir(), OutputLanguage: "ja"})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	assertNativeV2Schema(t, e.store)
	state, err := e.LoadRuntimeState(t.Context())
	must(t, err)
	if state != (ModelRuntimeSnapshot{Mode: "setup_ready"}) || e.model.OutputLanguage != "ja" {
		t.Fatalf("fresh model state = %+v, configured language = %q", state, e.model.OutputLanguage)
	}

	execSQL(t, e, `
INSERT INTO embedding_spaces(id,provider,model,dims,created_at) VALUES('space','test','model',4,'now');
INSERT INTO datasets(id,name,kind,created_at) VALUES('ds','Code','code','now');
INSERT INTO project_content_roots(root_id,dataset_id,canonical_path,updated_at) VALUES('root','ds','/example','now');
INSERT INTO documents(id,dataset_id,kind,content,content_hash,root_id,source_path,created_at,updated_at)
VALUES('doc','ds','code','package example','h','root','main.go','now','now');
INSERT INTO chunks(dataset_id,document_id,kind,text,fts_tokens,content_hash,embed_space_id,created_at)
VALUES('ds','doc','code','package example','package example','h','space','now');
INSERT INTO raw_entries(id,dataset_id,session_id,kind,idempotency_key,content_hash,payload_json,created_at,
    distill_state,tool_graph_state,tool_graph_doc_id,tool_graph_op_id,tool_graph_updated_at)
VALUES('trace','ds','session','trace','trace-key','trace-h','{}','now','model_failed','staged','doc','op','staged-at');
INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,started_at)
VALUES('op','ds','tool_graph','input','["trace"]','engine_waiting','now');
INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at,scan_kind)
VALUES('scan','ds','root',1,'running','now','code_index');
INSERT INTO model_handoffs(operation_id,config_digest,status,started_at,is_current)
VALUES('current','config','applied','now',1);
`)
	for _, query := range []string{
		`INSERT INTO documents(id,dataset_id,kind,content,content_hash,created_at,updated_at)
 VALUES('no-root','ds','code','code','h','now','now')`,
		`INSERT INTO documents(id,dataset_id,kind,content,content_hash,root_id,source_path,created_at,updated_at)
 VALUES('duplicate-path','ds','file','file','h','root','main.go','now','now')`,
		`INSERT INTO model_handoffs(operation_id,config_digest,status,started_at,is_current) VALUES('second','c','applied','now',1)`,
	} {
		if _, err := e.store.Writer().ExecContext(t.Context(), query); err == nil {
			t.Errorf("constraint accepted %s", query)
		}
	}
	execSQL(t, e, "DELETE FROM embedding_spaces WHERE id='space'")
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM chunks WHERE kind='code' AND embed_space_id IS NULL", 1)
	assertMigrationValue(t, e.store.Reader(), `SELECT json_array(distill_state,tool_graph_state,tool_graph_doc_id,tool_graph_op_id,tool_graph_updated_at)
 FROM raw_entries WHERE id='trace'`, `["model_failed","staged","doc","op","staged-at"]`)
	assertMigrationValue(t, e.store.Reader(), "SELECT mode FROM extract_attempts WHERE attempt_id='op'", "tool_graph")
	assertMigrationValue(t, e.store.Reader(), "SELECT scan_kind FROM file_scan_runs WHERE scan_id='scan'", "code_index")

	err = e.FinishHandoffAndApply(t.Context(), ModelHandoffRecord{OperationID: "missing"}, ModelRuntimeSnapshot{})
	expectError(t, err, engine.ErrNotFound)
	assertMigrationValue(t, e.store.Reader(), "SELECT operation_id FROM model_handoffs WHERE is_current=1", "current")
}

func TestNativeV0MigrationPreservesRowsAndIndexes(t *testing.T) {
	path, legacy := openLegacyMigrationDB(t)
	seed, err := os.ReadFile("testdata/migration_v0_rows.sql")
	must(t, err)
	_, err = legacy.ExecContext(t.Context(), string(seed))
	must(t, err)
	_, err = legacy.ExecContext(t.Context(), "DROP INDEX idx_edges_src")
	must(t, err)
	must(t, finishTx(mustBeginMigrationTestTx(t, legacy), func(tx *sql.Tx) error {
		table, err := ensureVecTable(t.Context(), tx, 4)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), "INSERT INTO "+table+"(chunk_id,dataset_id,kind,embedding) VALUES(7,'ds','memory',?),(42,'ds','file',?)",
			vectorBytes([]float32{1, 0, 0, 0}), vectorBytes([]float32{0, 1, 0, 0}))
		return err
	}))
	assertMigrationValue(t, legacy, "PRAGMA user_version", 0)
	assertMigrationValue(t, legacy, nativeBusinessTableCountSQL, 18)

	// Capture every original column and row, including nulls and historical data.
	// The current handoff is compared separately because it is updated by design.
	snapshots := map[string]string{}
	for _, table := range []string{
		"datasets", "documents", "raw_entries", "extract_attempts", "chunks", "file_scan_runs", "model_handoffs",
		"embedding_spaces", "project_content_roots", "extract_attempt_entries", "entities", "entity_aliases", "edges", "edge_sources",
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

	e, err := Open(t.Context(), Config{DBPath: path})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	assertNativeV2Schema(t, e.store)
	for query, want := range snapshots {
		if got := migrationStrings(t, e.store.Reader(), query); got != want {
			t.Errorf("%s\ngot  %s\nwant %s", query, got, want)
		}
	}
	reader := e.store.Reader()
	assertMigrationValue(t, reader, `SELECT json_array(embed_active_space_id,embed_building_space_id,embed_backfill_state,
    embed_last_error,embed_updated_at,conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,
    conflict_last_error,conflict_next_retry_at,conflict_updated_at) FROM datasets WHERE id='ds'`,
		`["active","building","building","embedding warning","embed-stamp",12,1,"[\"service\"]","conflict warning","conflict-retry","conflict-stamp"]`)
	assertMigrationValue(t, reader, `SELECT json_array(embed_active_space_id,embed_building_space_id,embed_backfill_state,
    embed_last_error,embed_updated_at,conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,
    conflict_last_error,conflict_next_retry_at,conflict_updated_at) FROM datasets WHERE id='common'`,
		`[null,null,"idle","","",0,0,"[]","","",""]`)
	assertMigrationValue(t, reader, "SELECT count(*) FROM raw_entries WHERE tool_graph_state='pending' AND tool_graph_doc_id='' AND tool_graph_op_id='' AND tool_graph_updated_at=''", 2)
	assertMigrationValue(t, reader, "SELECT scan_kind FROM file_scan_runs WHERE scan_id='scan'", "file_sync")
	assertMigrationValue(t, reader, "SELECT json_array(embed_space_id,embed_content_hash,embedded_at) FROM chunks WHERE id=7", `["building","old-hash","earlier"]`)
	assertMigrationValue(t, reader, "SELECT json_array(embed_space_id,embed_content_hash,embedded_at) FROM chunks WHERE id=42", `["last","hash-file","middle"]`)
	assertMigrationValue(t, reader, "SELECT json_array(embed_space_id,embed_content_hash,embedded_at) FROM chunks WHERE id=90", `[null,"",""]`)
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='idx_edges_src'", 1)
	assertMigrationValue(t, reader, "SELECT seq FROM sqlite_sequence WHERE name='chunks'", 208)
	assertMigrationValue(t, reader, "SELECT rowid FROM chunks_fts WHERE chunks_fts MATCH 'retention'", 7)
	execSQL(t, e, "INSERT INTO chunks_fts(chunks_fts) VALUES('integrity-check')")
	execSQL(t, e, "INSERT INTO chunks_fts(chunks_fts,rank) VALUES('integrity-check',1)")
	read(t, e, func(tx *sql.Tx) error {
		ids, err := knn(t.Context(), tx, "ds", []float32{0, 1, 0, 0}, 2, "")
		if err == nil && !slices.Equal(ids, []int64{42, 7}) {
			t.Errorf("migrated vector row IDs = %v", ids)
		}
		return err
	})

	state, err := e.LoadRuntimeState(t.Context())
	must(t, err)
	want := ModelRuntimeSnapshot{Mode: "ready", ModelDigest: "digest", ConfigDigest: "config",
		OutputLanguage: "ja", LastOpID: "current", UpdatedAt: "runtime-stamp"}
	if state != want || e.model.ModelRuntimeSnapshot != want {
		t.Fatalf("migrated runtime state = %+v, restored = %+v, want %+v", state, e.model.ModelRuntimeSnapshot, want)
	}
	assertMigrationValue(t, reader, "SELECT json_array(status,started_at,finished_at) FROM model_handoffs WHERE operation_id='current'",
		`["applied","handoff-start","runtime-stamp"]`)
	health, err := e.Health(t.Context())
	must(t, err)
	if !health.OK || health.Mode != engine.HealthModeReady || health.ModelDigest != want.ModelDigest {
		t.Fatalf("migrated health = %+v", health)
	}
}

func TestNativeV0MigrationSynthesizesHandoff(t *testing.T) {
	for _, tc := range []struct{ name, lastOp, want string }{
		{"empty", "", "migrated-v2-current-1"},
		{"missing handoff", "missing", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, legacy := openLegacyMigrationDB(t)
			_, err := legacy.ExecContext(t.Context(), `
INSERT INTO model_handoffs(operation_id,config_digest,status,started_at) VALUES('migrated-v2-current','old','failed','old-start');
INSERT INTO model_runtime_state VALUES(1,'ready','digest','config','ja',?,'runtime-stamp');
DROP TABLE dataset_embedding_state;
DROP TABLE conflict_watermarks;
DROP TABLE chunk_embeddings;
`, tc.lastOp)
			must(t, err)
			must(t, legacy.Close())
			e, err := Open(t.Context(), Config{DBPath: path})
			must(t, err)
			t.Cleanup(func() { must(t, e.Close()) })
			assertNativeV2Schema(t, e.store)
			state, err := e.LoadRuntimeState(t.Context())
			must(t, err)
			if state != (ModelRuntimeSnapshot{Mode: "ready", ModelDigest: "digest", ConfigDigest: "config",
				OutputLanguage: "ja", LastOpID: tc.want, UpdatedAt: "runtime-stamp"}) {
				t.Fatalf("synthesized runtime state = %+v", state)
			}
			assertMigrationValue(t, e.store.Reader(), "SELECT json_array(status,started_at,finished_at) FROM model_handoffs WHERE is_current=1",
				`["applied","runtime-stamp","runtime-stamp"]`)
			assertMigrationValue(t, e.store.Reader(), "SELECT status FROM model_handoffs WHERE operation_id='migrated-v2-current'", "failed")
		})
	}
}

func TestNativeV0MigrationRollsBackOnForeignKeyViolation(t *testing.T) {
	path, legacy := openLegacyMigrationDB(t)
	_, err := legacy.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF;
INSERT INTO entity_aliases VALUES('orphan-dataset','alias','orphan-entity');`)
	must(t, err)
	must(t, legacy.Close())

	s, err := OpenStore(t.Context(), path, 1)
	if err == nil || !strings.Contains(err.Error(), "entity_aliases") {
		if s != nil {
			must(t, s.Close())
		}
		t.Fatalf("migration error = %v, want foreign key violation naming entity_aliases", err)
	}
	legacy = openMigrationTestDB(t, path)
	assertMigrationValue(t, legacy, "PRAGMA user_version", 0)
	assertMigrationValue(t, legacy, nativeBusinessTableCountSQL, 18)
	assertMigrationValue(t, legacy, "SELECT count(*) FROM pragma_table_info('datasets') WHERE name='embed_updated_at'", 0)
	assertMigrationValue(t, legacy, "SELECT entity_id FROM entity_aliases WHERE norm_alias='alias'", "orphan-entity")
}

func TestNativeV0MigrationConcurrentOpen(t *testing.T) {
	path, legacy := openLegacyMigrationDB(t)
	_, err := legacy.ExecContext(t.Context(), `INSERT INTO datasets(id,name,created_at) VALUES('ds','Test','created')`)
	must(t, err)
	must(t, legacy.Close())

	const opens = 3
	type openResult struct {
		store Store
		err   error
	}
	results := make(chan openResult, opens)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range opens {
		wg.Go(func() {
			<-start
			store, err := OpenStore(t.Context(), path, 1)
			results <- openResult{store, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	for result := range results {
		if result.err != nil {
			t.Error(result.err)
			continue
		}
		t.Cleanup(func() { must(t, result.store.Close()) })
		assertNativeV2Schema(t, result.store)
		assertMigrationValue(t, result.store.Reader(), "SELECT name FROM datasets WHERE id='ds'", "Test")
	}
}

func TestNativeOpenRejectsUnsupportedSchemaWithoutWrites(t *testing.T) {
	for _, tc := range []struct{ name, schema string }{
		{"future", "CREATE TABLE datasets(id); PRAGMA user_version=3"},
		{"negative", "PRAGMA user_version=-1"},
		{"version one", "PRAGMA user_version=1"},
		{"v2 missing datasets", "CREATE TABLE other(id); PRAGMA user_version=2"},
		{"unrecognized v0", "CREATE TABLE unrelated(id)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), NativeDBFilename)
			db := openMigrationTestDB(t, path)
			_, err := db.ExecContext(t.Context(), tc.schema)
			must(t, err)
			must(t, db.Close())
			before, err := os.ReadFile(path)
			must(t, err)
			s, err := OpenStore(t.Context(), path, 1)
			if s != nil {
				must(t, s.Close())
			}
			expectError(t, err, engine.ErrConflict)
			after, err := os.ReadFile(path)
			must(t, err)
			entries, err := os.ReadDir(filepath.Dir(path))
			must(t, err)
			if !bytes.Equal(before, after) || len(entries) != 1 {
				t.Fatalf("rejected open modified database or sidecars: entries=%v", entries)
			}
		})
	}
}

func TestConflictReviewOptimisticMergeIgnoresEmbeddingUpdates(t *testing.T) {
	e, err := Open(t.Context(), Config{StorePath: t.TempDir()})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	ctx := t.Context()
	execSQL(t, e, `INSERT INTO datasets(id,name,created_at,conflict_dirty,conflict_updated_at,embed_updated_at)
 VALUES('ds','Test','created',1,'review-start','embed-before')`)
	for _, newGraphWork := range []bool{false, true} {
		snapshot, err := e.conflictSnapshot(ctx, "ds")
		must(t, err)
		write(t, e, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE datasets SET embed_updated_at='embed-after' WHERE id='ds'")
			if err != nil || !newGraphWork {
				return err
			}
			return markGraphDirty(ctx, tx, "ds")
		})
		write(t, e, func(tx *sql.Tx) error {
			_, _, err := applyConflictReviewTx(ctx, tx, "ds", conflictReviewPlan{write: true, anchor: 5, updated: snapshot.updated})
			return err
		})
		assertMigrationValue(t, e.store.Reader(), "SELECT conflict_dirty FROM datasets WHERE id='ds'", newGraphWork)
		assertMigrationValue(t, e.store.Reader(), "SELECT conflict_last_reviewed_seq FROM datasets WHERE id='ds'", 5)
		assertMigrationValue(t, e.store.Reader(), "SELECT embed_updated_at FROM datasets WHERE id='ds'", "embed-after")
	}
}

// vec0 creates internal tables under the dimension table's prefix.
const nativeBusinessTableCountSQL = `SELECT count(*) FROM pragma_table_list
 WHERE schema='main' AND type='table' AND name NOT GLOB 'sqlite_*' AND name NOT GLOB 'chunks_vec_[0-9]*'`

func assertNativeV2Schema(t *testing.T, s Store) {
	t.Helper()
	reader := s.Reader()
	assertMigrationValue(t, reader, "PRAGMA user_version", 2)
	assertMigrationValue(t, reader, nativeBusinessTableCountSQL, 14)
	assertMigrationValue(t, reader, `SELECT count(*) FROM sqlite_schema WHERE name IN
 ('dataset_embedding_state','chunk_embeddings','idx_chunk_emb_ds','conflict_watermarks','model_runtime_state')`, 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM pragma_foreign_key_check", 0)
	assertMigrationValue(t, reader, "PRAGMA foreign_keys", 1)
	assertMigrationValue(t, s.Writer(), "PRAGMA foreign_keys", 1)
	assertMigrationValue(t, s.Writer(), "SELECT count(*) FROM sqlite_temp_schema WHERE name GLOB '_mig_*'", 0)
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
	path := filepath.Join(t.TempDir(), NativeDBFilename)
	db := openMigrationTestDB(t, path)
	schema, err := os.ReadFile("testdata/schema_v0.sql")
	must(t, err)
	_, err = db.ExecContext(t.Context(), string(schema))
	must(t, err)
	return path, db
}

func openMigrationTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	db, err := sql.Open("sqlite", dsn)
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func mustBeginMigrationTestTx(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	return tx
}
