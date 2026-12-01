PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS datasets (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL DEFAULT 'project' CHECK(kind IN ('project','common','profile')),
    protected  INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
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

-- Documents table: stores memory / common / direct / file / profile records.
CREATE TABLE IF NOT EXISTS documents (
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
CREATE INDEX IF NOT EXISTS idx_docs_active ON documents(dataset_id, kind, updated_at DESC)
    WHERE lifecycle_state = 'active';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_idem ON documents(dataset_id, kind, idempotency_key)
    WHERE idempotency_key <> '' AND lifecycle_state <> 'deleted';
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_file_path ON documents(dataset_id, root_id, source_path)
    WHERE kind = 'file' AND lifecycle_state = 'active';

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
    UNIQUE(dataset_id, id),
    UNIQUE(dataset_id, kind, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_raw_session ON raw_entries(dataset_id, session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_raw_user_session ON raw_entries(user_id, session_id, dataset_id);

-- Durable extraction attempt receipts for replay, ConfirmSessionEntryCoverage, and crash recovery.
CREATE TABLE IF NOT EXISTS extract_attempts (
    attempt_id             TEXT PRIMARY KEY,
    dataset_id             TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    mode                   TEXT NOT NULL CHECK(mode IN ('sessions','documents','conflict_review')),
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
    kind         TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','qa')),
    chunk_index  INTEGER NOT NULL DEFAULT 0,
    title        TEXT NOT NULL DEFAULT '',
    heading_path TEXT NOT NULL DEFAULT '',
    text         TEXT NOT NULL,
    exact_tokens TEXT NOT NULL DEFAULT '',
    fts_tokens   TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    vector_state TEXT NOT NULL DEFAULT 'pending'
                 CHECK(vector_state IN ('pending','indexed','embed_unavailable','embed_failed','stale')),
    vector_error TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    CHECK((document_id IS NOT NULL) <> (raw_entry_id IS NOT NULL)),
    FOREIGN KEY(dataset_id, document_id)  REFERENCES documents(dataset_id, id)  ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, raw_entry_id) REFERENCES raw_entries(dataset_id, id) ON DELETE RESTRICT
);
CREATE INDEX IF NOT EXISTS idx_chunks_doc ON chunks(dataset_id, document_id) WHERE document_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chunks_raw ON chunks(dataset_id, raw_entry_id) WHERE raw_entry_id IS NOT NULL;

CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    content='chunks',
    content_rowid='id',
    tokenize='unicode61'
);

-- Embedding spaces catalog, per-dataset active/building state, and per-chunk receipts.
CREATE TABLE IF NOT EXISTS embedding_spaces (
    id            TEXT PRIMARY KEY,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    dims          INTEGER NOT NULL CHECK(dims > 0),
    mrl_supported INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    UNIQUE(provider, model, dims)
);

CREATE TABLE IF NOT EXISTS dataset_embedding_state (
    dataset_id        TEXT PRIMARY KEY REFERENCES datasets(id) ON DELETE CASCADE,
    active_space_id   TEXT NULL REFERENCES embedding_spaces(id),
    building_space_id TEXT NULL REFERENCES embedding_spaces(id),
    backfill_state    TEXT NOT NULL DEFAULT 'idle'
                      CHECK(backfill_state IN ('idle','building','ready','degraded_fts','failed')),
    last_error        TEXT NOT NULL DEFAULT '',
    updated_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS chunk_embeddings (
    space_id     TEXT NOT NULL REFERENCES embedding_spaces(id) ON DELETE CASCADE,
    chunk_id     INTEGER NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
    dataset_id   TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    embedded_at  TEXT NOT NULL,
    PRIMARY KEY(space_id, chunk_id)
);
CREATE INDEX IF NOT EXISTS idx_chunk_emb_ds ON chunk_embeddings(dataset_id, space_id);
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

-- Conflict review watermark (advances to review_start_seq, never completion time).
CREATE TABLE IF NOT EXISTS conflict_watermarks (
    dataset_id             TEXT PRIMARY KEY REFERENCES datasets(id) ON DELETE CASCADE,
    last_reviewed_seq      INTEGER NOT NULL DEFAULT 0,
    dirty                  INTEGER NOT NULL DEFAULT 0,
    failed_entity_ids_json TEXT NOT NULL DEFAULT '[]',
    last_error             TEXT NOT NULL DEFAULT '',
    next_retry_at          TEXT NOT NULL DEFAULT '',
    updated_at             TEXT NOT NULL
);

-- Model runtime state and handoff receipts for restart reconciliation and idempotent replay.
CREATE TABLE IF NOT EXISTS model_runtime_state (
    singleton_id    INTEGER PRIMARY KEY CHECK(singleton_id = 1),
    mode            TEXT NOT NULL DEFAULT 'setup_ready'
                    CHECK(mode IN ('setup_ready','ready')),
    model_digest    TEXT NOT NULL DEFAULT '',
    config_digest   TEXT NOT NULL DEFAULT '',
    output_language TEXT NOT NULL DEFAULT '',
    last_op_id      TEXT NOT NULL DEFAULT '',
    updated_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS model_handoffs (
    operation_id    TEXT PRIMARY KEY,
    config_digest   TEXT NOT NULL,
    model_digest    TEXT NOT NULL DEFAULT '',
    output_language TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK(status IN ('applying','applied','rejected_conflict','failed')),
    error_message   TEXT NOT NULL DEFAULT '',
    started_at      TEXT NOT NULL,
    finished_at     TEXT NOT NULL DEFAULT ''
);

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
    FOREIGN KEY(dataset_id, root_id) REFERENCES project_content_roots(dataset_id, root_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_file_scan_runs_ds ON file_scan_runs(dataset_id, started_at DESC);
