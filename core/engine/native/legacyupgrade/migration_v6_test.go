package legacyupgrade

import (
	"database/sql"
	"encoding/binary"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine/native/internal/lexical"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

func openVectorMigrationDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory.sqlite3")
	db, err := sql.Open("sqlite", path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	base, err := os.ReadFile("../testdata/schema_v2.sql")
	must(t, err)
	// The v3/v5 fixtures extend the frozen v2 schema with graph vectors and
	// source-phrase columns. The separate v2 fixture exercises adding them.
	sql := strings.NewReplacer(
		"fts_tokens   TEXT NOT NULL,", "fts_tokens TEXT NOT NULL, phrase_exact_tokens TEXT NOT NULL DEFAULT '', phrase_fts_tokens TEXT NOT NULL DEFAULT '',",
		"    heading_path,\n    content=", "    heading_path,\n    phrase_exact_tokens, phrase_fts_tokens,\n    content=",
	).Replace(string(base))
	execSQL(t, db, sql+vectorFixtureSQL)
	return path, db
}

const vectorFixtureSQL = `
CREATE INDEX idx_entity_aliases_entity ON entity_aliases(entity_id, dataset_id, norm_alias);
CREATE TABLE graph_vectors (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id         TEXT NOT NULL REFERENCES datasets(id) ON DELETE RESTRICT,
    target_kind        TEXT NOT NULL CHECK(target_kind IN ('entity','edge')),
    target_id          TEXT NOT NULL,
    text               TEXT NOT NULL,
    exact_tokens       TEXT NOT NULL DEFAULT '',
    fts_tokens         TEXT NOT NULL DEFAULT '',
    content_hash       TEXT NOT NULL,
    embed_space_id     TEXT NULL REFERENCES embedding_spaces(id) ON DELETE SET NULL,
    embed_content_hash TEXT NOT NULL DEFAULT '',
    embedded_at        TEXT NOT NULL DEFAULT '',
    vector_state       TEXT NOT NULL DEFAULT 'pending'
                       CHECK(vector_state IN ('pending','indexed','embed_unavailable','embed_failed','stale')),
    vector_error       TEXT NOT NULL DEFAULT '',
    updated_at         TEXT NOT NULL,
    UNIQUE(dataset_id, target_kind, target_id)
);
CREATE INDEX idx_graph_vec_embed ON graph_vectors(dataset_id, embed_space_id);
CREATE VIRTUAL TABLE graph_fts USING fts5(
    exact_tokens, fts_tokens,
    content='graph_vectors', content_rowid='id', tokenize='unicode61'
);
CREATE VIRTUAL TABLE chunks_vec_4 USING vec0(
    dataset_id text partition key, chunk_id integer primary key, kind text, embedding float[4]
);
CREATE VIRTUAL TABLE graph_vec_4 USING vec0(
    dataset_id text partition key, graph_vec_id integer primary key, target_kind text, embedding float[4]
);
`

func testFloat32Bytes(v []float32) []byte {
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func normalizeSchemaDDL(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for _, tbl := range []string{"datasets", "documents", "chunks", "file_scan_runs"} {
		s = strings.Replace(s, `CREATE TABLE "`+tbl+`"`, `CREATE TABLE `+tbl, 1)
	}
	return s
}

func collectSchemaMap(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, coalesce(sql, '') FROM sqlite_master
WHERE name NOT GLOB 'sqlite_*'
  AND name NOT GLOB 'chunks_fts_*'
  AND name NOT GLOB 'graph_fts_*'
ORDER BY type, name`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var typ, name, ddl string
		if err := rows.Scan(&typ, &name, &ddl); err != nil {
			t.Fatalf("scan sqlite_master: %v", err)
		}
		out[typ+":"+name] = normalizeSchemaDDL(ddl)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows sqlite_master: %v", err)
	}
	return out
}

func TestMigrateV5ToV6DropsAllVecTablesPreservesDataAndGraphIndex(t *testing.T) {
	ctx := t.Context()
	dbPath, rawDB := openVectorMigrationDB(t)

	const ds = "proj-v5"
	const now = "2026-12-03T10:00:00Z"
	docAText := "ZephyrGateway enforces strict mTLS handshake on port 9443."
	docBText := "AuroraVault stores rotated TLS certificates in hardware enclave."
	docAHash := contentHash(docAText)
	docBHash := contentHash(docBText)
	exactA, ftsA := lexical.TokenizeForIndex(docAText, "ZephyrGateway TLS", "")
	exactB, ftsB := lexical.TokenizeForIndex(docBText, "AuroraVault Enclave", "")
	phraseExactA, phraseFTSA := lexical.TokenizeForIndex("mTLS handshake 9443", "", "")

	vec := testFloat32Bytes([]float32{1, 0, 0, 0})
	seedStmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO embedding_spaces(id,provider,model,dims,created_at) VALUES('sp-4','test','embed-v5',4,?)`, []any{now}},
		{`INSERT INTO datasets(id,name,kind,protected,created_at,embed_active_space_id,embed_backfill_state) VALUES(?,'proj-v5','project',0,?,'sp-4','ready')`, []any{ds, now}},
		{`INSERT INTO raw_entries(id,dataset_id,session_id,user_id,agent_id,kind,idempotency_key,content_hash,payload_json,created_at) VALUES('qa-1',?,'sess-v5','u1','codex','qa','ik-1','h1','{"question":"How does ZephyrGateway terminate TLS?","answer":"Strict mTLS on 9443 using AuroraVault certs."}',?)`, []any{ds, now}},
		{`INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,session_id,metadata_json,created_at,updated_at) VALUES ('doc-a',?,'memory','ZephyrGateway TLS',?,?,'sess-v5','{"source_qa_ids":["qa-1"]}',?,?), ('doc-b',?,'memory','AuroraVault Enclave',?,?,'sess-v5','{"source_qa_ids":["qa-1"]}',?,?)`, []any{ds, docAText, docAHash, now, now, ds, docBText, docBHash, now, now}},
		{`INSERT INTO chunks(id,dataset_id,document_id,kind,chunk_index,title,text,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,content_hash,vector_state,created_at,embed_space_id,embed_content_hash,embedded_at) VALUES (10,?,'doc-a','memory',0,'ZephyrGateway TLS',?,?,?,?,?,?,'indexed',?,'sp-4',?,?), (11,?,'doc-b','memory',0,'AuroraVault Enclave',?,?,?,'','',?,'indexed',?,'sp-4',?,?)`, []any{ds, docAText, exactA, ftsA, phraseExactA, phraseFTSA, docAHash, now, docAHash, now, ds, docBText, exactB, ftsB, docBHash, now, docBHash, now}},
		{`INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild')`, nil},
		{`INSERT INTO entities(id,dataset_id,name,entity_type,norm_name,summary,updated_at) VALUES ('ent-zg',?,'ZephyrGateway','service','zephyrgateway','edge ingress proxy',?), ('ent-av',?,'AuroraVault','service','auroravault','certificate vault',?)`, []any{ds, now, ds, now}},
		{`INSERT INTO entity_aliases(dataset_id,norm_alias,entity_id) VALUES (?,'zephyrgateway','ent-zg'),(?,'auroravault','ent-av'),(?,'zephyrgatewaylegacy','ent-zg')`, []any{ds, ds, ds}},
		{`INSERT INTO edges(id,dataset_id,src_id,dst_id,rel,fact_text,created_at) VALUES ('edge-1',?,'ent-zg','ent-av','depends_on','ZephyrGateway loads mTLS certificates from AuroraVault',?)`, []any{ds, now}},
		{`INSERT INTO edge_sources(dataset_id,edge_id,document_id,content_hash) VALUES (?,'edge-1','doc-a',?),(?,'edge-1','doc-b',?)`, []any{ds, docAHash, ds, docBHash}},
		{`INSERT INTO graph_vectors(id,dataset_id,target_kind,target_id,text,exact_tokens,fts_tokens,content_hash,embed_space_id,embed_content_hash,embedded_at,vector_state,updated_at) VALUES (1,?,'entity','ent-zg','ZephyrGateway (service) | edge ingress proxy','zephyrgateway','zephyrgateway service edge ingress proxy','gh1','sp-4','gh1',?,'indexed',?), (2,?,'edge','edge-1','ZephyrGateway loads mTLS certificates from AuroraVault','zephyrgateway auroravault','zephyrgateway loads mtls certificates from auroravault','gh2','sp-4','gh2',?,'indexed',?)`, []any{ds, now, now, ds, now, now}},
		{`INSERT INTO graph_fts(graph_fts) VALUES('rebuild')`, nil},
		{`INSERT INTO chunks_vec_4(chunk_id,dataset_id,kind,embedding) VALUES(10,?,'memory',?),(11,?,'memory',?)`, []any{ds, vec, ds, vec}},
		{`INSERT INTO graph_vec_4(graph_vec_id,dataset_id,target_kind,embedding) VALUES(1,?,'entity',?),(2,?,'edge',?)`, []any{ds, vec, ds, vec}},
		{`PRAGMA user_version = 5`, nil},
	}
	for _, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatalf("seed v5 (%s): %v", stmt.query, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v5 db: %v", err)
	}

	must(t, Upgrade(ctx, dbPath))
	reader := openMigrationTestDB(t, dbPath)

	assertMigrationValue(t, reader, "PRAGMA user_version", schemaVersion)
	assertMigrationValue(t, reader, "PRAGMA integrity_check", "ok")
	assertMigrationValue(t, reader, "PRAGMA foreign_keys", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM pragma_foreign_key_check", 0)
	assertNoVectorObjects(t, reader)

	// 3. Verify child table FK DDL still points to datasets(id) and documents(dataset_id, id) with zero *_old / *_new.
	childTables := []string{
		"project_content_roots", "documents", "raw_entries", "extract_attempts",
		"chunks", "entities", "edges", "file_scan_runs", "graph_lexical",
	}
	for _, tbl := range childTables {
		var ddl string
		if err := reader.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&ddl); err != nil {
			t.Fatalf("read ddl for %s: %v", tbl, err)
		}
		if !strings.Contains(ddl, "REFERENCES datasets(id)") {
			t.Fatalf("table %s lost REFERENCES datasets(id): %s", tbl, ddl)
		}
		if strings.Contains(ddl, "_old") || strings.Contains(ddl, "_new") {
			t.Fatalf("table %s contains temporary rename artifact: %s", tbl, ddl)
		}
	}
	for _, tbl := range []string{"chunks", "edge_sources"} {
		var ddl string
		if err := reader.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&ddl); err != nil {
			t.Fatalf("read ddl for %s: %v", tbl, err)
		}
		if !strings.Contains(ddl, "REFERENCES documents(dataset_id, id)") {
			t.Fatalf("table %s lost REFERENCES documents(dataset_id, id): %s", tbl, ddl)
		}
	}

	// Compare the upgraded schema with the embedded v8 schema.
	fresh := openMigrationTestDB(t, filepath.Join(t.TempDir(), "schema.sqlite3"))
	execSQL(t, fresh, schemaSQL+sessionWorkSQL)
	upgradedSchema := collectSchemaMap(t, reader)
	freshSchema := collectSchemaMap(t, fresh)
	if len(upgradedSchema) != len(freshSchema) {
		t.Fatalf("schema object count mismatch: upgraded=%d fresh=%d", len(upgradedSchema), len(freshSchema))
	}
	for _, k := range slices.Sorted(maps.Keys(freshSchema)) {
		if upgradedSchema[k] != freshSchema[k] {
			t.Fatalf("DDL mismatch for %s:\nupgraded: %s\nfresh:    %s", k, upgradedSchema[k], freshSchema[k])
		}
	}

	// The legacy index omitted ent-av. The seed must fill its FTS posting
	// exactly once, even when called again with existing rows.
	const entityPosting = `SELECT count(*) FROM graph_fts JOIN graph_lexical ON graph_lexical.id=graph_fts.rowid
	WHERE graph_fts MATCH '"auroravault"' AND target_kind='entity' AND target_id='ent-av'`
	const copiedPosting = `SELECT count(*) FROM graph_fts JOIN graph_lexical ON graph_lexical.id=graph_fts.rowid
		WHERE graph_fts MATCH '"zephyrgatewaylegacy"' AND target_kind='entity' AND target_id='ent-zg' AND graph_lexical.id=1`
	assertMigrationValue(t, reader, entityPosting, 1)
	assertMigrationValue(t, reader, copiedPosting, 1)
	execSQL(t, reader, "UPDATE graph_lexical SET updated_at='test-before-reseed' WHERE id=1")
	tx, err := reader.BeginTx(ctx, nil)
	must(t, err)
	must(t, sqliteutil.FinishTx(tx, func(tx *sql.Tx) error {
		return seedGraphLexicalMigrationTx(ctx, tx)
	}))
	assertMigrationValue(t, reader, entityPosting, 1)
	assertMigrationValue(t, reader, copiedPosting, 1)
	assertMigrationValue(t, reader, "SELECT updated_at FROM graph_lexical WHERE id=1", "test-before-reseed")

}
