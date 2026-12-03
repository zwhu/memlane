CREATE TABLE IF NOT EXISTS embedding_spaces (
    id            TEXT PRIMARY KEY,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    dims          INTEGER NOT NULL CHECK(dims > 0),
    mrl_supported INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    UNIQUE(provider, model, dims)
);

CREATE TABLE IF NOT EXISTS datasets (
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

CREATE TABLE IF NOT EXISTS project_content_roots (
    root_id         TEXT PRIMARY KEY,
    dataset_id      TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    canonical_path  TEXT NOT NULL,
    binding_version INTEGER NOT NULL DEFAULT 1,
    state           TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','disabled')),
    updated_at      TEXT NOT NULL,
    UNIQUE(dataset_id, canonical_path),
    UNIQUE(dataset_id, root_id)
);

CREATE TABLE IF NOT EXISTS documents (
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
CREATE INDEX IF NOT EXISTS idx_docs_active ON documents(dataset_id, kind, updated_at DESC)
    WHERE lifecycle_state = 'active';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_idem ON documents(dataset_id, kind, idempotency_key)
    WHERE idempotency_key <> '' AND lifecycle_state <> 'deleted';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_file_path ON documents(dataset_id, root_id, source_path)
    WHERE kind IN ('file','code') AND lifecycle_state = 'active';

-- Raw session QAs and tool traces.
CREATE TABLE IF NOT EXISTS raw_entries (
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
CREATE INDEX IF NOT EXISTS idx_raw_session ON raw_entries(dataset_id, session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_raw_user_session ON raw_entries(user_id, session_id, dataset_id);
CREATE INDEX IF NOT EXISTS idx_raw_tool_graph ON raw_entries(dataset_id, session_id, kind, tool_graph_state, created_at)
    WHERE kind = 'trace';

-- Durable extraction attempt receipts for replay, ConfirmSessionEntryCoverage, and crash recovery.
CREATE TABLE IF NOT EXISTS extract_attempts (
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
CREATE INDEX IF NOT EXISTS idx_extract_attempts_ds ON extract_attempts(dataset_id, started_at DESC);

CREATE TABLE IF NOT EXISTS extract_attempt_entries (
    attempt_id    TEXT NOT NULL REFERENCES extract_attempts(attempt_id) ON DELETE CASCADE,
    dataset_id    TEXT NOT NULL,
    raw_entry_id  TEXT NOT NULL,
    outcome       TEXT NOT NULL CHECK(outcome IN ('accepted','reviewed_empty','deferred_overflow','model_failed')),
    output_doc_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(attempt_id, raw_entry_id),
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_extract_attempt_entries_raw ON extract_attempt_entries(dataset_id, raw_entry_id);

-- Retrieval chunks: nullable composite FKs, XOR source CHECK, same-dataset FKs,
-- and ON DELETE RESTRICT to mechanically prevent bypassing ChunkRepo.
CREATE TABLE IF NOT EXISTS chunks (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id   TEXT NOT NULL REFERENCES datasets(id) ON DELETE RESTRICT,
    document_id  TEXT NULL,
    raw_entry_id TEXT NULL,
    kind         TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','qa','code')),
    chunk_index  INTEGER NOT NULL DEFAULT 0,
    title        TEXT NOT NULL DEFAULT '',
    heading_path TEXT NOT NULL DEFAULT '',
    text         TEXT NOT NULL,
    exact_tokens TEXT NOT NULL DEFAULT '',
    fts_tokens   TEXT NOT NULL,
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL,
    vector_state TEXT NOT NULL DEFAULT 'pending'
                 CHECK(vector_state IN ('pending','indexed','embed_unavailable','embed_failed','stale')),
    vector_error TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    embed_space_id     TEXT NULL REFERENCES embedding_spaces(id) ON DELETE SET NULL,
    embed_content_hash TEXT NOT NULL DEFAULT '',
    embedded_at        TEXT NOT NULL DEFAULT '',
    CHECK((document_id IS NOT NULL) <> (raw_entry_id IS NOT NULL)),
    FOREIGN KEY(dataset_id, document_id)  REFERENCES documents(dataset_id, id)  ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE RESTRICT
);
CREATE INDEX IF NOT EXISTS idx_chunks_doc ON chunks(dataset_id, document_id) WHERE document_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chunks_raw ON chunks(dataset_id, raw_entry_id) WHERE raw_entry_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chunks_embed ON chunks(dataset_id, embed_space_id);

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

-- Dynamic fixed-dimension vec0 table template (created on demand per embedding space dims):
-- CREATE VIRTUAL TABLE IF NOT EXISTS chunks_vec_<DIMS> USING vec0(
--     dataset_id text partition key,
--     chunk_id   integer primary key,
--     kind       text,
--     embedding  float[<DIMS>]
-- );

-- Lightweight property graph with type disambiguation, alias index, same-dataset FKs, and versioned provenance.
CREATE TABLE IF NOT EXISTS entities (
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

CREATE TABLE IF NOT EXISTS entity_aliases (
    dataset_id TEXT NOT NULL,
    norm_alias TEXT NOT NULL,
    entity_id  TEXT NOT NULL,
    PRIMARY KEY(dataset_id, norm_alias, entity_id),
    FOREIGN KEY(dataset_id, entity_id) REFERENCES entities(dataset_id, id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS edges (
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
CREATE INDEX IF NOT EXISTS idx_edges_active ON edges(dataset_id, superseded_by, seq);
CREATE INDEX IF NOT EXISTS idx_edges_src ON edges(dataset_id, src_id);
CREATE INDEX IF NOT EXISTS idx_edges_dst ON edges(dataset_id, dst_id);

CREATE TABLE IF NOT EXISTS edge_sources (
    dataset_id   TEXT NOT NULL,
    edge_id      TEXT NOT NULL,
    document_id  TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    PRIMARY KEY(dataset_id, edge_id, document_id, content_hash),
    FOREIGN KEY(dataset_id, edge_id)     REFERENCES edges(dataset_id, id)     ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, document_id) REFERENCES documents(dataset_id, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_edge_sources_doc ON edge_sources(dataset_id, document_id);

-- Model handoff history, including the currently applied model.
CREATE TABLE IF NOT EXISTS model_handoffs (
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
CREATE UNIQUE INDEX IF NOT EXISTS idx_model_handoffs_current ON model_handoffs(is_current) WHERE is_current = 1;

-- File sync scan generation ledger.
CREATE TABLE IF NOT EXISTS file_scan_runs (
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
CREATE INDEX IF NOT EXISTS idx_file_scan_runs_ds ON file_scan_runs(dataset_id, started_at DESC);

-- Graph vector schema (v3)
CREATE INDEX IF NOT EXISTS idx_entity_aliases_entity ON entity_aliases(entity_id, dataset_id, norm_alias);
CREATE TABLE IF NOT EXISTS graph_vectors (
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
CREATE INDEX IF NOT EXISTS idx_graph_vec_embed ON graph_vectors(dataset_id, embed_space_id);
CREATE VIRTUAL TABLE IF NOT EXISTS graph_fts USING fts5(
    exact_tokens,
    fts_tokens,
    content='graph_vectors',
    content_rowid='id',
    tokenize='unicode61'
);

-- Created on demand for each embedding dimension:
-- CREATE VIRTUAL TABLE IF NOT EXISTS graph_vec_<DIMS> USING vec0(
--     dataset_id   text partition key,
--     graph_vec_id integer primary key,
--     target_kind  text,
--     embedding    float[<DIMS>]
-- );
