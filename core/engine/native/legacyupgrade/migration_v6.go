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

// migrateV5ToV6 removes all vector virtual tables, embedding_spaces, and vector
// columns, rebuilds datasets/documents/file_scan_runs/chunks using the FK-safe
// CREATE <t>_new -> INSERT -> DROP <t> -> ALTER <t>_new RENAME TO <t> pattern
// (never renaming parent tables to *_old), replaces graph_vectors with
// graph_lexical, and rebuilds chunks_fts and graph_fts.
// Caller MUST disable PRAGMA foreign_keys outside the transaction and restore it after.
func migrateV5ToV6(ctx context.Context, tx *sql.Tx) error {
	if err := dropAllVecTablesTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS chunks_fts; DROP TABLE IF EXISTS graph_fts;`); err != nil {
		return fmt.Errorf("drop fts tables for v6 rebuild: %w", err)
	}

	// 1. Rebuild datasets without embed_* columns and tighten kind CHECK.
	const rebuildDatasetsSQL = `
CREATE TABLE datasets_new (
    id                              TEXT PRIMARY KEY,
    name                            TEXT NOT NULL,
    kind                            TEXT NOT NULL DEFAULT 'project' CHECK(kind IN ('project','common','profile')),
    protected                       INTEGER NOT NULL DEFAULT 0,
    created_at                      TEXT NOT NULL,
    conflict_last_reviewed_seq      INTEGER NOT NULL DEFAULT 0,
    conflict_dirty                  INTEGER NOT NULL DEFAULT 0,
    conflict_failed_entity_ids_json TEXT NOT NULL DEFAULT '[]',
    conflict_last_error             TEXT NOT NULL DEFAULT '',
    conflict_next_retry_at          TEXT NOT NULL DEFAULT '',
    conflict_updated_at             TEXT NOT NULL DEFAULT ''
);
INSERT INTO datasets_new (
    id, name, kind, protected, created_at,
    conflict_last_reviewed_seq, conflict_dirty, conflict_failed_entity_ids_json,
    conflict_last_error, conflict_next_retry_at, conflict_updated_at
)
SELECT
    id, name, CASE WHEN kind='code' THEN 'project' ELSE kind END, protected, created_at,
    conflict_last_reviewed_seq, conflict_dirty, conflict_failed_entity_ids_json,
    conflict_last_error, conflict_next_retry_at, conflict_updated_at
FROM datasets;
DROP TABLE datasets;
ALTER TABLE datasets_new RENAME TO datasets;
`
	if _, err := tx.ExecContext(ctx, rebuildDatasetsSQL); err != nil {
		return fmt.Errorf("rebuild datasets for v6: %w", err)
	}

	// 2. Rebuild documents to tighten kind CHECK and root_id CHECK.
	const rebuildDocumentsSQL = `
CREATE TABLE documents_new (
    id                 TEXT PRIMARY KEY,
    dataset_id         TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    kind               TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','profile')),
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
    CHECK((kind = 'file' AND root_id IS NOT NULL) OR (kind <> 'file' AND root_id IS NULL)),
    CHECK(superseded_by_doc IS NULL OR superseded_by_doc <> id),
    FOREIGN KEY(dataset_id, root_id)           REFERENCES project_content_roots(dataset_id, root_id),
    FOREIGN KEY(dataset_id, superseded_by_doc) REFERENCES documents(dataset_id, id)
);
INSERT INTO documents_new (
    id, dataset_id, kind, idempotency_key, title, content, content_hash,
    session_id, lesson_type, state_key, common_category, root_id, source_path,
    source_mtime_ns, last_seen_gen, effective_date, effective_date_src,
    extract_state, lifecycle_state, superseded_by_doc, index_revoked_at,
    metadata_json, created_at, updated_at
)
SELECT
    id, dataset_id, kind, idempotency_key, title, content, content_hash,
    session_id, lesson_type, state_key, common_category, root_id, source_path,
    source_mtime_ns, last_seen_gen, effective_date, effective_date_src,
    extract_state, lifecycle_state, superseded_by_doc, index_revoked_at,
    metadata_json, created_at, updated_at
FROM documents;
DROP TABLE documents;
ALTER TABLE documents_new RENAME TO documents;
CREATE INDEX IF NOT EXISTS idx_docs_active ON documents(dataset_id, kind, updated_at DESC)
    WHERE lifecycle_state = 'active';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_idem ON documents(dataset_id, kind, idempotency_key)
    WHERE idempotency_key <> '' AND lifecycle_state <> 'deleted';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_file_path ON documents(dataset_id, root_id, source_path)
    WHERE kind = 'file' AND lifecycle_state = 'active';
`
	if _, err := tx.ExecContext(ctx, rebuildDocumentsSQL); err != nil {
		return fmt.Errorf("rebuild documents for v6: %w", err)
	}

	// 3. Rebuild file_scan_runs to tighten scan_kind CHECK.
	const rebuildFileScanRunsSQL = `
CREATE TABLE file_scan_runs_new (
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
    scan_kind       TEXT NOT NULL DEFAULT 'file_sync' CHECK(scan_kind IN ('file_sync')),
    FOREIGN KEY(dataset_id, root_id) REFERENCES project_content_roots(dataset_id, root_id) ON DELETE CASCADE
);
INSERT INTO file_scan_runs_new (
    scan_id, dataset_id, root_id, generation, phase,
    scanned_count, added_count, updated_count, deleted_count, skipped_count,
    error_dirs_json, started_at, finished_at, scan_kind
)
SELECT
    scan_id, dataset_id, root_id, generation, phase,
    scanned_count, added_count, updated_count, deleted_count, skipped_count,
    error_dirs_json, started_at, finished_at, scan_kind
FROM file_scan_runs;
DROP TABLE file_scan_runs;
ALTER TABLE file_scan_runs_new RENAME TO file_scan_runs;
CREATE INDEX IF NOT EXISTS idx_file_scan_runs_ds ON file_scan_runs(dataset_id, started_at DESC);
`
	if _, err := tx.ExecContext(ctx, rebuildFileScanRunsSQL); err != nil {
		return fmt.Errorf("rebuild file_scan_runs for v6: %w", err)
	}

	// 4. Rebuild chunks without vector_*/embed_* columns, preserving id, phrase_* columns, and sqlite_sequence.
	const rebuildChunksSQL = `
CREATE TEMP TABLE _mig_v6_chunk_seq AS SELECT seq FROM main.sqlite_sequence WHERE name='chunks';
CREATE TABLE chunks_new (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id          TEXT NOT NULL REFERENCES datasets(id) ON DELETE RESTRICT,
    document_id         TEXT NULL,
    raw_entry_id        TEXT NULL,
    kind                TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','qa')),
    chunk_index         INTEGER NOT NULL DEFAULT 0,
    title               TEXT NOT NULL DEFAULT '',
    heading_path        TEXT NOT NULL DEFAULT '',
    text                TEXT NOT NULL,
    exact_tokens        TEXT NOT NULL DEFAULT '',
    fts_tokens          TEXT NOT NULL,
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
    content_hash        TEXT NOT NULL,
    created_at          TEXT NOT NULL,
    CHECK((document_id IS NOT NULL) <> (raw_entry_id IS NOT NULL)),
    FOREIGN KEY(dataset_id, document_id)  REFERENCES documents(dataset_id, id)  ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE RESTRICT
);
INSERT INTO chunks_new (
    id, dataset_id, document_id, raw_entry_id, kind, chunk_index,
    title, heading_path, text, exact_tokens, fts_tokens,
    phrase_exact_tokens, phrase_fts_tokens, content_hash, created_at
)
SELECT
    id, dataset_id, document_id, raw_entry_id, kind, chunk_index,
    title, heading_path, text, exact_tokens, fts_tokens,
    phrase_exact_tokens, phrase_fts_tokens, content_hash, created_at
FROM chunks;
DROP TABLE chunks;
ALTER TABLE chunks_new RENAME TO chunks;
UPDATE main.sqlite_sequence SET seq=(SELECT seq FROM _mig_v6_chunk_seq)
WHERE name='chunks' AND seq<(SELECT seq FROM _mig_v6_chunk_seq);
INSERT INTO main.sqlite_sequence(name,seq)
SELECT 'chunks',seq FROM _mig_v6_chunk_seq
WHERE NOT EXISTS(SELECT 1 FROM main.sqlite_sequence WHERE name='chunks');
DROP TABLE temp._mig_v6_chunk_seq;
CREATE INDEX IF NOT EXISTS idx_chunks_doc ON chunks(dataset_id, document_id) WHERE document_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chunks_raw ON chunks(dataset_id, raw_entry_id) WHERE raw_entry_id IS NOT NULL;
`
	if _, err := tx.ExecContext(ctx, rebuildChunksSQL); err != nil {
		return fmt.Errorf("rebuild chunks for v6: %w", err)
	}

	// 5. Create graph_lexical and retain rows from graph_vectors if present.
	hasGraphVectors, err := migrationTableExists(ctx, tx, "graph_vectors")
	if err != nil {
		return fmt.Errorf("check graph_vectors existence: %w", err)
	}
	const createGraphLexicalSQL = `
CREATE INDEX IF NOT EXISTS idx_entity_aliases_entity ON entity_aliases(entity_id, dataset_id, norm_alias);
CREATE TABLE IF NOT EXISTS graph_lexical (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id   TEXT NOT NULL REFERENCES datasets(id) ON DELETE RESTRICT,
    target_kind  TEXT NOT NULL CHECK(target_kind IN ('entity','edge')),
    target_id    TEXT NOT NULL,
    text         TEXT NOT NULL,
    exact_tokens TEXT NOT NULL DEFAULT '',
    fts_tokens   TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL,
    updated_at   TEXT NOT NULL,
    UNIQUE(dataset_id, target_kind, target_id)
);
`
	if _, err := tx.ExecContext(ctx, createGraphLexicalSQL); err != nil {
		return fmt.Errorf("create graph_lexical for v6: %w", err)
	}
	if hasGraphVectors {
		const migrateGraphVectorsSQL = `
INSERT INTO graph_lexical (id, dataset_id, target_kind, target_id, text, exact_tokens, fts_tokens, content_hash, updated_at)
SELECT id, dataset_id, target_kind, target_id, text, exact_tokens, fts_tokens, content_hash, updated_at
FROM graph_vectors;
DROP TABLE graph_vectors;
`
		if _, err := tx.ExecContext(ctx, migrateGraphVectorsSQL); err != nil {
			return fmt.Errorf("migrate graph_vectors to graph_lexical: %w", err)
		}
	}

	// 6. Drop embedding_spaces.
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS embedding_spaces;`); err != nil {
		return fmt.Errorf("drop embedding_spaces for v6: %w", err)
	}

	// 7. Recreate chunks_fts and graph_fts and rebuild indexes.
	const rebuildFTSSQL = `
CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    phrase_exact_tokens,
    phrase_fts_tokens,
    content='chunks',
    content_rowid='id',
    tokenize='unicode61'
);
CREATE VIRTUAL TABLE IF NOT EXISTS graph_fts USING fts5(
    exact_tokens,
    fts_tokens,
    content='graph_lexical',
    content_rowid='id',
    tokenize='unicode61'
);
INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');
`
	if _, err := tx.ExecContext(ctx, rebuildFTSSQL); err != nil {
		return fmt.Errorf("rebuild fts tables for v6: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO graph_fts(graph_fts) VALUES('rebuild');`); err != nil {
		return fmt.Errorf("rebuild graph_fts for v6: %w", err)
	}
	// Refresh copied postings with normalized aliases and seed missing targets.
	// Upserts need the rebuilt index to remove the old postings.
	if err := seedGraphLexicalMigrationTx(ctx, tx); err != nil {
		return fmt.Errorf("seed graph_lexical for v6: %w", err)
	}

	// 8. Verify foreign key integrity before committing.
	return verifyMigrationForeignKeysTx(ctx, tx, "v6")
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
