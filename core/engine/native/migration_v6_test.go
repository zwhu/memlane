package native

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const testV5SchemaSQL = `
CREATE TABLE embedding_spaces (
    id            TEXT PRIMARY KEY,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    dims          INTEGER NOT NULL CHECK(dims > 0),
    mrl_supported INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    UNIQUE(provider, model, dims)
);
CREATE TABLE datasets (
    id                              TEXT PRIMARY KEY,
    name                            TEXT NOT NULL,
    kind                            TEXT NOT NULL DEFAULT 'project' CHECK(kind IN ('project','common','profile','code')),
    protected                       INTEGER NOT NULL DEFAULT 0,
    created_at                      TEXT NOT NULL,
    embed_active_space_id           TEXT NULL REFERENCES embedding_spaces(id),
    embed_building_space_id         TEXT NULL REFERENCES embedding_spaces(id),
    embed_backfill_state            TEXT NOT NULL DEFAULT 'idle'
                                    CHECK(embed_backfill_state IN ('idle','building','ready','degraded_fts','failed')),
    embed_last_error                TEXT NOT NULL DEFAULT '',
    embed_updated_at                TEXT NOT NULL DEFAULT '',
    conflict_last_reviewed_seq      INTEGER NOT NULL DEFAULT 0,
    conflict_dirty                  INTEGER NOT NULL DEFAULT 0,
    conflict_failed_entity_ids_json TEXT NOT NULL DEFAULT '[]',
    conflict_last_error             TEXT NOT NULL DEFAULT '',
    conflict_next_retry_at          TEXT NOT NULL DEFAULT '',
    conflict_updated_at             TEXT NOT NULL DEFAULT ''
);
CREATE TABLE project_content_roots (
    root_id         TEXT PRIMARY KEY,
    dataset_id      TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    canonical_path  TEXT NOT NULL,
    binding_version INTEGER NOT NULL DEFAULT 1,
    state           TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','disabled')),
    updated_at      TEXT NOT NULL,
    UNIQUE(dataset_id, canonical_path),
    UNIQUE(dataset_id, root_id)
);
CREATE TABLE documents (
    id                 TEXT PRIMARY KEY,
    dataset_id         TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    kind               TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','profile','code')),
    idempotency_key    TEXT NOT NULL DEFAULT '',
    title              TEXT NOT NULL DEFAULT '',
    content            TEXT NOT NULL,
    content_hash       TEXT NOT NULL,
    session_id         TEXT NOT NULL DEFAULT '',
    lesson_type        TEXT NOT NULL DEFAULT '',
    state_key          TEXT NOT NULL DEFAULT '',
    common_category    TEXT NOT NULL DEFAULT '',
    root_id            TEXT NULL,
    source_path        TEXT NOT NULL DEFAULT '',
    source_mtime_ns    INTEGER NOT NULL DEFAULT 0,
    last_seen_gen      INTEGER NOT NULL DEFAULT 0,
    effective_date     TEXT NOT NULL DEFAULT '',
    effective_date_src TEXT NOT NULL DEFAULT '',
    extract_state      TEXT NOT NULL DEFAULT 'not_requested'
                       CHECK(extract_state IN ('not_requested','queued','extracted','stale','failed')),
    lifecycle_state    TEXT NOT NULL DEFAULT 'active'
                       CHECK(lifecycle_state IN ('active','superseded','deleted')),
    superseded_by_doc  TEXT NULL,
    index_revoked_at   TEXT NOT NULL DEFAULT '',
    metadata_json      TEXT NOT NULL DEFAULT '{}',
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    CHECK((kind IN ('file','code') AND root_id IS NOT NULL) OR (kind NOT IN ('file','code') AND root_id IS NULL)),
    CHECK(superseded_by_doc IS NULL OR superseded_by_doc <> id),
    FOREIGN KEY(dataset_id, root_id)           REFERENCES project_content_roots(dataset_id, root_id),
    FOREIGN KEY(dataset_id, superseded_by_doc) REFERENCES documents(dataset_id, id)
);
CREATE INDEX idx_docs_active ON documents(dataset_id, kind, updated_at DESC) WHERE lifecycle_state = 'active';
CREATE UNIQUE INDEX idx_docs_idem ON documents(dataset_id, kind, idempotency_key) WHERE idempotency_key <> '' AND lifecycle_state <> 'deleted';
CREATE UNIQUE INDEX idx_docs_file_path ON documents(dataset_id, root_id, source_path) WHERE kind IN ('file','code') AND lifecycle_state = 'active';
CREATE TABLE raw_entries (
    id              TEXT PRIMARY KEY,
    dataset_id      TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    session_id      TEXT NOT NULL,
    user_id         TEXT NOT NULL DEFAULT '',
    agent_id        TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL CHECK(kind IN ('qa','trace')),
    idempotency_key TEXT NOT NULL,
    content_hash    TEXT NOT NULL,
    payload_json    TEXT NOT NULL,
    context_date    TEXT NOT NULL DEFAULT '',
    distill_state   TEXT NOT NULL DEFAULT 'pending'
                    CHECK(distill_state IN ('pending','accepted','reviewed_empty','deferred_overflow','model_failed')),
    last_attempt_id TEXT NOT NULL DEFAULT '',
    distilled_at    TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    tool_graph_state      TEXT NOT NULL DEFAULT 'pending'
                          CHECK(tool_graph_state IN ('pending','staged','indexed','skipped')),
    tool_graph_doc_id     TEXT NOT NULL DEFAULT '',
    tool_graph_op_id      TEXT NOT NULL DEFAULT '',
    tool_graph_updated_at TEXT NOT NULL DEFAULT '',
    UNIQUE(dataset_id, id),
    UNIQUE(dataset_id, kind, idempotency_key)
);
CREATE INDEX idx_raw_session ON raw_entries(dataset_id, session_id, created_at);
CREATE INDEX idx_raw_user_session ON raw_entries(user_id, session_id, dataset_id);
CREATE INDEX idx_raw_tool_graph ON raw_entries(dataset_id, session_id, kind, tool_graph_state, created_at) WHERE kind = 'trace';
CREATE TABLE extract_attempts (
    attempt_id             TEXT PRIMARY KEY,
    dataset_id             TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    mode                   TEXT NOT NULL CHECK(mode IN ('sessions','documents','conflict_review','tool_graph')),
    input_digest           TEXT NOT NULL,
    claimed_ids_json       TEXT NOT NULL,
    phase                  TEXT NOT NULL CHECK(phase IN ('engine_waiting','engine_started','committed','failed')),
    model_digest           TEXT NOT NULL DEFAULT '',
    pipeline_run_id        TEXT NOT NULL DEFAULT '',
    covered_entry_ids_json TEXT NOT NULL DEFAULT '[]',
    touched_doc_ids_json   TEXT NOT NULL DEFAULT '[]',
    llm_calls              INTEGER NOT NULL DEFAULT 0,
    error_class            TEXT NOT NULL DEFAULT '',
    error_message          TEXT NOT NULL DEFAULT '',
    started_at             TEXT NOT NULL,
    finished_at            TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_extract_attempts_ds ON extract_attempts(dataset_id, started_at DESC);
CREATE TABLE extract_attempt_entries (
    attempt_id    TEXT NOT NULL REFERENCES extract_attempts(attempt_id) ON DELETE CASCADE,
    dataset_id    TEXT NOT NULL,
    raw_entry_id  TEXT NOT NULL,
    outcome       TEXT NOT NULL CHECK(outcome IN ('accepted','reviewed_empty','deferred_overflow','model_failed')),
    output_doc_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(attempt_id, raw_entry_id),
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE CASCADE
);
CREATE INDEX idx_extract_attempt_entries_raw ON extract_attempt_entries(dataset_id, raw_entry_id);
CREATE TABLE chunks (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id          TEXT NOT NULL REFERENCES datasets(id) ON DELETE RESTRICT,
    document_id         TEXT NULL,
    raw_entry_id        TEXT NULL,
    kind                TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','qa','code')),
    chunk_index         INTEGER NOT NULL DEFAULT 0,
    title               TEXT NOT NULL DEFAULT '',
    heading_path        TEXT NOT NULL DEFAULT '',
    text                TEXT NOT NULL,
    exact_tokens        TEXT NOT NULL DEFAULT '',
    fts_tokens          TEXT NOT NULL,
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
    content_hash        TEXT NOT NULL,
    vector_state        TEXT NOT NULL DEFAULT 'pending'
                        CHECK(vector_state IN ('pending','indexed','embed_unavailable','embed_failed','stale')),
    vector_error        TEXT NOT NULL DEFAULT '',
    created_at          TEXT NOT NULL,
    embed_space_id      TEXT NULL REFERENCES embedding_spaces(id) ON DELETE SET NULL,
    embed_content_hash  TEXT NOT NULL DEFAULT '',
    embedded_at         TEXT NOT NULL DEFAULT '',
    CHECK((document_id IS NOT NULL) <> (raw_entry_id IS NOT NULL)),
    FOREIGN KEY(dataset_id, document_id)  REFERENCES documents(dataset_id, id)  ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE RESTRICT
);
CREATE INDEX idx_chunks_doc ON chunks(dataset_id, document_id) WHERE document_id IS NOT NULL;
CREATE INDEX idx_chunks_raw ON chunks(dataset_id, raw_entry_id) WHERE raw_entry_id IS NOT NULL;
CREATE INDEX idx_chunks_embed ON chunks(dataset_id, embed_space_id);
CREATE VIRTUAL TABLE chunks_fts USING fts5(
    exact_tokens, fts_tokens, title, heading_path, phrase_exact_tokens, phrase_fts_tokens,
    content='chunks', content_rowid='id', tokenize='unicode61'
);
CREATE TABLE entities (
    id          TEXT PRIMARY KEY,
    dataset_id  TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    entity_type TEXT NOT NULL DEFAULT 'concept',
    norm_name   TEXT NOT NULL,
    summary     TEXT NOT NULL DEFAULT '',
    updated_at  TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    UNIQUE(dataset_id, entity_type, norm_name)
);
CREATE TABLE entity_aliases (
    dataset_id TEXT NOT NULL,
    norm_alias TEXT NOT NULL,
    entity_id  TEXT NOT NULL,
    PRIMARY KEY(dataset_id, norm_alias, entity_id),
    FOREIGN KEY(dataset_id, entity_id) REFERENCES entities(dataset_id, id) ON DELETE CASCADE
);
CREATE TABLE edges (
    seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    id            TEXT NOT NULL UNIQUE,
    dataset_id    TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    src_id        TEXT NOT NULL,
    dst_id        TEXT NOT NULL,
    rel           TEXT NOT NULL,
    fact_text     TEXT NOT NULL,
    source_date   TEXT NOT NULL DEFAULT '',
    superseded_by TEXT NULL,
    superseded_at TEXT NOT NULL DEFAULT '',
    confidence    REAL NOT NULL DEFAULT 1.0,
    created_at    TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    CHECK(superseded_by IS NULL OR superseded_by <> id),
    FOREIGN KEY(dataset_id, src_id)        REFERENCES entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, dst_id)        REFERENCES entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, superseded_by) REFERENCES edges(dataset_id, id)
);
CREATE INDEX idx_edges_active ON edges(dataset_id, superseded_by, seq);
CREATE INDEX idx_edges_src ON edges(dataset_id, src_id);
CREATE INDEX idx_edges_dst ON edges(dataset_id, dst_id);
CREATE TABLE edge_sources (
    dataset_id   TEXT NOT NULL,
    edge_id      TEXT NOT NULL,
    document_id  TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    PRIMARY KEY(dataset_id, edge_id, document_id, content_hash),
    FOREIGN KEY(dataset_id, edge_id)     REFERENCES edges(dataset_id, id)     ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, document_id) REFERENCES documents(dataset_id, id) ON DELETE CASCADE
);
CREATE INDEX idx_edge_sources_doc ON edge_sources(dataset_id, document_id);
CREATE TABLE model_handoffs (
    operation_id    TEXT PRIMARY KEY,
    config_digest   TEXT NOT NULL,
    model_digest    TEXT NOT NULL DEFAULT '',
    output_language TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK(status IN ('applying','applied','rejected_conflict','failed')),
    error_message   TEXT NOT NULL DEFAULT '',
    started_at      TEXT NOT NULL,
    finished_at     TEXT NOT NULL DEFAULT '',
    is_current      INTEGER NOT NULL DEFAULT 0 CHECK(is_current IN (0,1))
);
CREATE UNIQUE INDEX idx_model_handoffs_current ON model_handoffs(is_current) WHERE is_current = 1;
CREATE TABLE file_scan_runs (
    scan_id         TEXT PRIMARY KEY,
    dataset_id      TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    root_id         TEXT NOT NULL,
    generation      INTEGER NOT NULL,
    phase           TEXT NOT NULL CHECK(phase IN ('running','completed','partial_error','cancelled','aborted_unbind')),
    scanned_count   INTEGER NOT NULL DEFAULT 0,
    added_count     INTEGER NOT NULL DEFAULT 0,
    updated_count   INTEGER NOT NULL DEFAULT 0,
    deleted_count   INTEGER NOT NULL DEFAULT 0,
    skipped_count   INTEGER NOT NULL DEFAULT 0,
    error_dirs_json TEXT NOT NULL DEFAULT '[]',
    started_at      TEXT NOT NULL,
    finished_at     TEXT NOT NULL DEFAULT '',
    scan_kind       TEXT NOT NULL DEFAULT 'file_sync' CHECK(scan_kind IN ('file_sync','code_index')),
    FOREIGN KEY(dataset_id, root_id) REFERENCES project_content_roots(dataset_id, root_id) ON DELETE CASCADE
);
CREATE INDEX idx_file_scan_runs_ds ON file_scan_runs(dataset_id, started_at DESC);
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

func TestMigrateV5ToV6DropsAllVecTablesPreservesDataAndGraph1Hop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, NativeDBFilename)

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw v5 db: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, testV5SchemaSQL); err != nil {
		t.Fatalf("init v5 schema: %v", err)
	}

	const ds = "proj-v5"
	const now = "2026-12-03T10:00:00Z"
	docAText := "ZephyrGateway enforces strict mTLS handshake on port 9443."
	docBText := "AuroraVault stores rotated TLS certificates in hardware enclave."
	docAHash := contentHash(docAText)
	docBHash := contentHash(docBText)
	exactA, ftsA := TokenizeForIndex(docAText, "ZephyrGateway TLS", "")
	exactB, ftsB := TokenizeForIndex(docBText, "AuroraVault Enclave", "")
	phraseExactA, phraseFTSA := TokenizeForIndex("mTLS handshake 9443", "", "")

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

	// Open with native engine to migrate the v5 store to the current schema.
	eng, err := Open(ctx, Config{DBPath: dbPath, Location: time.UTC})
	if err != nil {
		t.Fatalf("open upgraded engine: %v", err)
	}
	defer eng.Close()

	reader := eng.store.Reader()

	// 1. Verify the current user_version, integrity_check == ok, foreign_keys == 1, foreign_key_check == 0 rows.
	var version int
	if err := reader.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != NativeSchemaVersion {
		t.Fatalf("user_version = %d, err = %v; want %d", version, err, NativeSchemaVersion)
	}
	var integrity string
	if err := reader.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, err = %v; want ok", integrity, err)
	}
	var fkOn int
	if err := reader.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fkOn); err != nil || fkOn != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, err = %v; want 1", fkOn, err)
	}
	fkRows, err := reader.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	if fkRows.Next() {
		t.Fatalf("PRAGMA foreign_key_check returned unexpected violation row")
	}
	fkRows.Close()

	// 2. Verify zero vec tables, shadow tables, embedding_spaces, graph_vectors in sqlite_master.
	var forbiddenCount int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
WHERE name GLOB '*_vec_*' OR name IN ('embedding_spaces', 'graph_vectors')`).Scan(&forbiddenCount); err != nil || forbiddenCount != 0 {
		t.Fatalf("forbidden vector objects count = %d, err = %v; want 0", forbiddenCount, err)
	}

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

	// 4. Verify 100% DDL isomorphism with a freshly opened empty v6 DB.
	freshEng, err := Open(ctx, Config{StorePath: t.TempDir(), Location: time.UTC})
	if err != nil {
		t.Fatalf("open fresh v6 engine: %v", err)
	}
	defer freshEng.Close()
	upgradedSchema := collectSchemaMap(t, reader)
	freshSchema := collectSchemaMap(t, freshEng.store.Reader())
	if len(upgradedSchema) != len(freshSchema) {
		t.Fatalf("schema object count mismatch: upgraded=%d fresh=%d", len(upgradedSchema), len(freshSchema))
	}
	keys := make([]string, 0, len(freshSchema))
	for k := range freshSchema {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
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
	execSQL(t, eng, "UPDATE graph_lexical SET updated_at='test-before-reseed' WHERE id=1")
	must(t, eng.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return seedGraphLexicalMigrationTx(ctx, tx)
	}))
	assertMigrationValue(t, reader, entityPosting, 1)
	assertMigrationValue(t, reader, copiedPosting, 1)
	assertMigrationValue(t, reader, "SELECT updated_at FROM graph_lexical WHERE id=1", "test-before-reseed")
	// 5. Verify zero-vector 1-hop graph recall finds doc-b when searching for ZephyrGateway (doc-a).
	for _, mode := range []engine.SearchMode{engine.SearchModeHybrid, engine.SearchModeGraph} {
		res, err := eng.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{{DatasetID: ds}},
			Query:  "ZephyrGateway",
			Mode:   mode,
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("Search(%s): %v", mode, err)
		}
		foundA, foundB := false, false
		for _, hit := range res.Hits {
			if hit.DocumentID == "doc-a" {
				foundA = true
				if ids, ok := hit.Metadata["source_entry_ids"].([]string); !ok || len(ids) != 1 || ids[0] != "qa-1" {
					t.Fatalf("Search(%s) doc-a source_entry_ids = %#v, want [qa-1]", mode, hit.Metadata["source_entry_ids"])
				}
			}
			if hit.DocumentID == "doc-b" {
				foundB = true
			}
		}
		if !foundA || !foundB {
			t.Fatalf("Search(%s) expected both doc-a and 1-hop doc-b, got hits=%#v", mode, res.Hits)
		}
	}

	// 6. Verify GetItem and ReadSessionHistory preserve all content and raw entries.
	itemA, err := eng.GetItem(ctx, engine.Scope{DatasetID: ds}, "doc-a")
	if err != nil || itemA.Content != docAText {
		t.Fatalf("GetItem(doc-a) = %q, err=%v", itemA.Content, err)
	}
	itemB, err := eng.GetItem(ctx, engine.Scope{DatasetID: ds}, "doc-b")
	if err != nil || itemB.Content != docBText {
		t.Fatalf("GetItem(doc-b) = %q, err=%v", itemB.Content, err)
	}
	history, err := eng.ReadSessionHistory(ctx, engine.SessionHistoryRequest{
		DatasetID: ds,
		UserID:    "u1",
		SessionID: "sess-v5",
	})
	if err != nil || len(history.QAs) != 1 || !strings.Contains(history.QAs[0].Question, "ZephyrGateway") {
		t.Fatalf("ReadSessionHistory = %#v, err=%v", history, err)
	}
}
