-- Memlane Unified SQLite Schema (v30 — Stage 0 FROZEN)
-- 11 narrow business tables (max 25 cols, 207 total) + 1 unified FTS5 | 0 views | 0 triggers | 33 indexes
-- ============================================================================

-- 1. projects (24 cols): 以不可变 dataset_id 为主键 + 活跃逻辑 id 偏唯一索引（闭环 P1-1：同 project_id 换新 dataset_id 重建零主键/外键冲突，旧解绑记忆完整保留且旧 ACL 绝不复活）
--    config_json 确定键: {code_enabled:bool, code_configured:bool, source:string, desired_revision:int64,
--      operation_id:string, import_acl:string, applied:object, extra:object,
--      content_roots:[{root_id, canonical_path, binding_version, state, updated_at}]}
--    conflict_state_json 确定键: {failed_entity_ids:[string], last_error:string, next_retry_at:string, updated_at:string}
CREATE TABLE IF NOT EXISTS projects (
    dataset_id                 TEXT PRIMARY KEY,
    id                         TEXT NOT NULL,
    kind                       TEXT NOT NULL CHECK(kind IN ('project','common','profile','code')),
    name                       TEXT NOT NULL,
    dataset_name               TEXT NOT NULL DEFAULT '',
    code_dataset_id            TEXT NOT NULL DEFAULT '',
    root_path                  TEXT NOT NULL DEFAULT '',
    aliases_json               TEXT NOT NULL DEFAULT '[]' CHECK(json_type(aliases_json)='array'),
    is_protected               INTEGER NOT NULL DEFAULT 0 CHECK(is_protected IN (0,1)),
    status                     TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','unbound','disabled','removing')),
    auto_capture               INTEGER NOT NULL DEFAULT 1 CHECK(auto_capture IN (0,1)),
    auto_capture_version       INTEGER NOT NULL DEFAULT 0,
    auto_capture_updated_at    TEXT NOT NULL DEFAULT '',
    auto_capture_reason        TEXT NOT NULL DEFAULT '',
    auto_capture_actor         TEXT NOT NULL DEFAULT '',
    tool_graph_json            TEXT NOT NULL DEFAULT '{}' CHECK(json_type(tool_graph_json)='object'),
    conflict_last_reviewed_seq INTEGER NOT NULL DEFAULT 0,
    conflict_dirty             INTEGER NOT NULL DEFAULT 0 CHECK(conflict_dirty IN (0,1)),
    conflict_state_json        TEXT NOT NULL DEFAULT '{}' CHECK(json_type(conflict_state_json)='object'),
    config_json                TEXT NOT NULL DEFAULT '{}' CHECK(json_type(config_json)='object'),
    catalog_version            TEXT NOT NULL DEFAULT '1',
    deleted_at                 TEXT NOT NULL DEFAULT '',
    created_at                 TEXT NOT NULL,
    updated_at                 TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_active_id
    ON projects(id) WHERE status <> 'unbound';

-- 2. agents (18 cols): 1:1 完整保留旧 registered_agents 字段（含 control_token_file / 指纹 / archived / retired_at）
CREATE TABLE IF NOT EXISTS agents (
    id                       TEXT PRIMARY KEY,
    kind                     TEXT NOT NULL DEFAULT '',
    name                     TEXT NOT NULL,
    principal_id             TEXT NOT NULL DEFAULT '',
    key_file                 TEXT NOT NULL DEFAULT '',
    control_token_file       TEXT NOT NULL DEFAULT '',
    default_access           TEXT NOT NULL DEFAULT 'none' CHECK(default_access IN ('none','read','maintain')),
    host_profile             TEXT NOT NULL DEFAULT '',
    host_profile_fingerprint TEXT NOT NULL DEFAULT '',
    capabilities_json        TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(capabilities_json)),
    entrypoints_json         TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(entrypoints_json)),
    installation_json        TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(installation_json)),
    archived                 INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)),
    retired_at               TEXT NOT NULL DEFAULT '',
    extra_json               TEXT NOT NULL DEFAULT '{}' CHECK(json_type(extra_json)='object'),
    last_seen_at             TEXT NOT NULL DEFAULT '',
    created_at               TEXT NOT NULL,
    updated_at               TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agents_principal
    ON agents(principal_id) WHERE principal_id <> '';

-- 3. acl_overrides (8 cols): 独立三维可空权限表，行级原子更新 + registry_revision CAS
CREATE TABLE IF NOT EXISTS acl_overrides (
    target_kind  TEXT NOT NULL CHECK(target_kind IN ('project','common')),
    target_id    TEXT NOT NULL,
    agent_id     TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    access       TEXT NULL CHECK(access IS NULL OR access IN ('none','read','maintain')),
    capture      INTEGER NULL CHECK(capture IS NULL OR capture IN (0,1)),
    auto_process INTEGER NULL CHECK(auto_process IS NULL OR auto_process IN (0,1)),
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL,
    PRIMARY KEY (target_kind, target_id, agent_id)
);

-- 4. model_profiles (24 cols): 保留可空数值契约、软删 removed/removed_at 及单例 active/next 约束
CREATE TABLE IF NOT EXISTS model_profiles (
    profile_id              TEXT NOT NULL,
    revision                INTEGER NOT NULL,
    digest                  TEXT NOT NULL,
    name                    TEXT NOT NULL DEFAULT '',
    mode                    TEXT NOT NULL CHECK(mode IN ('provider','local','in_session','agent_bridge')),
    provider                TEXT NOT NULL DEFAULT '',
    endpoint                TEXT NOT NULL DEFAULT '',
    model                   TEXT NOT NULL DEFAULT '',
    credential_ref          TEXT NOT NULL DEFAULT '',
    credential_version      INTEGER NOT NULL DEFAULT 0,
    bridge_kind             TEXT NOT NULL DEFAULT '',
    bridge_provider         TEXT NOT NULL DEFAULT '',
    agent_model_mode        TEXT NOT NULL DEFAULT '',
    reasoning_effort        TEXT NOT NULL DEFAULT '',
    temperature             REAL,
    max_output_tokens       INTEGER,
    max_concurrent_requests INTEGER,
    is_active               INTEGER NOT NULL DEFAULT 0 CHECK(is_active IN (0,1)),
    is_next                 INTEGER NOT NULL DEFAULT 0 CHECK(is_next IN (0,1)),
    removed                 INTEGER NOT NULL DEFAULT 0 CHECK(removed IN (0,1)),
    removed_at              TEXT NOT NULL DEFAULT '',
    validation_status       TEXT NOT NULL DEFAULT 'unvalidated'
                            CHECK(validation_status IN ('unvalidated','running','passed','failed','result_unknown')),
    validation_json         TEXT NOT NULL DEFAULT '{}' CHECK(json_type(validation_json)='object'),
    created_at              TEXT NOT NULL,
    PRIMARY KEY (profile_id, revision)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_model_profiles_single_active
    ON model_profiles(is_active) WHERE is_active = 1 AND removed = 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_model_profiles_single_next
    ON model_profiles(is_next) WHERE is_next = 1 AND removed = 0;
CREATE INDEX IF NOT EXISTS idx_model_profiles_digest
    ON model_profiles(digest);

-- 5. sessions (25 cols): 显式 is_top_level (nesting_depth=0, 覆盖父未归档子会话!) + ON DELETE RESTRICT
CREATE TABLE IF NOT EXISTS sessions (
    dataset_id          TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    session_id          TEXT NOT NULL,
    agent_id            TEXT NOT NULL DEFAULT '',
    user_id             TEXT NOT NULL DEFAULT '',
    project_id          TEXT NOT NULL DEFAULT '',
    parent_session_id   TEXT NOT NULL DEFAULT '',
    root_session_id     TEXT NOT NULL DEFAULT '',
    subagent_role       TEXT NOT NULL DEFAULT '',
    nesting_depth       INTEGER NOT NULL DEFAULT 0,
    is_top_level        INTEGER NOT NULL DEFAULT 1 CHECK(is_top_level IN (0,1)),
    child_count         INTEGER NOT NULL DEFAULT 0,
    title               TEXT NOT NULL DEFAULT '',
    title_priority      INTEGER NOT NULL DEFAULT 2,
    title_event_at      TEXT NOT NULL DEFAULT '',
    title_row_id        INTEGER NOT NULL DEFAULT 0,
    auxiliary_kind      TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'active'
                        CHECK(status IN ('active','ended','archived','deleted')),
    archive_msg_count   INTEGER NOT NULL DEFAULT 0,
    qa_count            INTEGER NOT NULL DEFAULT 0,
    trace_count         INTEGER NOT NULL DEFAULT 0,
    started_at          TEXT NOT NULL DEFAULT '',
    last_activity_at    TEXT NOT NULL DEFAULT '',
    sort_ts_desc_key    INTEGER NOT NULL DEFAULT 0,
    cache_cleanup_state TEXT NOT NULL DEFAULT ''
                        CHECK(cache_cleanup_state IN ('','pending','complete','needs_review')),
    updated_at          TEXT NOT NULL,
    PRIMARY KEY (dataset_id, session_id, agent_id, user_id)
);
-- 与真实游标顺序 (sort_ts_desc_key ASC, user_id ASC, agent_id ASC, session_id ASC) 完全对齐，ZERO TEMP B-TREE
CREATE INDEX IF NOT EXISTS idx_sessions_top_level
    ON sessions(dataset_id, sort_ts_desc_key ASC, user_id ASC, agent_id ASC, session_id ASC)
    WHERE is_top_level = 1 AND status <> 'deleted' AND auxiliary_kind <> 'codex_title';
CREATE INDEX IF NOT EXISTS idx_sessions_parent
    ON sessions(dataset_id, parent_session_id, sort_ts_desc_key ASC, user_id ASC, agent_id ASC, session_id ASC)
    WHERE is_top_level = 0 AND status <> 'deleted' AND auxiliary_kind <> 'codex_title';

-- 6. messages (25 cols): 可空外部 task_id (支持多条无任务旧回执) + 分离 capture_key/native_idem_key + 独立 session_end_phase
--    meta_json 确定键: {message_id, engine_user_id, payload_sha256, archive_cleanup_state,
--      extract_target, extract_attempts, extract_error_code, extract_error, extract_error_at,
--      extract_phase_at, extract_failed_phase, extract_dispatched_at, extract_engine_waiting_at,
--      extract_engine_started_at, extract_checked_at, session_end_attempt_id, session_end_checked_at,
--      session_end_result_unknown, queued_at, trigger_reason, slice_index, last_progress_at,
--      manual_requested_at, reminder_ignored_at, reminder_fingerprint, policy_version, archive_title,
--      archive_parent_id, archive_subagent_role, auxiliary_turn_id, auxiliary_stop_hash,
--      auxiliary_answer_hash, auxiliary_question_hash, baseline_count, document_id, task_aliases:[string],
--      tool_graph:{state,doc_id,op_id,updated_at}, last_outcome, output_doc_ids:[string],
--      in_session_receipt_id, in_session_fallback_attempt_id}
CREATE TABLE IF NOT EXISTS messages (
    row_id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id                TEXT NULL,
    entry_id               TEXT NOT NULL DEFAULT '',
    capture_key            TEXT NOT NULL DEFAULT '',
    native_idem_key        TEXT NOT NULL DEFAULT '',
    dataset_id             TEXT NOT NULL,
    project_id             TEXT NOT NULL,
    session_id             TEXT NOT NULL,
    agent_id               TEXT NOT NULL DEFAULT '',
    user_id                TEXT NOT NULL DEFAULT '',
    kind                   TEXT NOT NULL CHECK(kind IN ('capture_qa','capture_trace','document','session_end')),
    delivery_purpose       TEXT NOT NULL DEFAULT 'qa'
                           CHECK(delivery_purpose IN ('qa','tool_evidence','archive_only','direct_memory','document','in_session_pending')),
    archive_state          TEXT NOT NULL DEFAULT 'available'
                           CHECK(archive_state IN ('','available','legacy_missing','deleted')),
    auxiliary_kind         TEXT NOT NULL DEFAULT '',
    capture_phase          TEXT NOT NULL DEFAULT 'pending'
                           CHECK(capture_phase IN ('pending','claimed','saved','failed','cancelled_project_removed','historical_unknown')),
    extract_phase          TEXT NOT NULL DEFAULT 'not_required'
                           CHECK(extract_phase IN (
                               'awaiting_capture','not_required','debouncing','queued','claimed',
                               'dispatched','engine_waiting','engine_started','retry_backoff',
                               'succeeded','reviewed_empty','evidence_rejected',
                               'in_session_waiting','in_session_committed','in_session_failed',
                               'paused_config_error','failed_permanent','cancelled_project_removed',
                               'historical_unknown'
                           )),
    session_end_phase      TEXT NOT NULL DEFAULT ''
                           CHECK(session_end_phase IN (
                               '','not_required','debouncing','queued','claimed','dispatched',
                               'engine_waiting','engine_started','retry_backoff','succeeded',
                               'reviewed_empty','evidence_rejected','paused_config_error',
                               'failed_permanent','cancelled_project_removed','historical_unknown'
                           )),
    extract_result_unknown INTEGER NOT NULL DEFAULT 0 CHECK(extract_result_unknown IN (0,1)),
    extract_batch_id       TEXT NOT NULL DEFAULT '',
    extract_attempt_id     TEXT NOT NULL DEFAULT '',
    extract_ready_at       TEXT NOT NULL DEFAULT '',
    payload_json           TEXT NOT NULL CHECK(json_valid(payload_json)),
    meta_json              TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    event_at               TEXT NOT NULL,
    updated_at             TEXT NOT NULL,
    UNIQUE(dataset_id, row_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_task_id
    ON messages(task_id) WHERE task_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_capture_key
    ON messages(capture_key) WHERE capture_key <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_native_idem
    ON messages(dataset_id, kind, native_idem_key) WHERE native_idem_key <> '';
CREATE INDEX IF NOT EXISTS idx_messages_entry_id
    ON messages(dataset_id, entry_id) WHERE entry_id <> '';
CREATE INDEX IF NOT EXISTS idx_messages_session_timeline
    ON messages(dataset_id, session_id, agent_id, user_id, archive_state, kind, event_at, row_id);
CREATE INDEX IF NOT EXISTS idx_messages_extract_claim
    ON messages(extract_phase, extract_ready_at, dataset_id, session_id, event_at)
    WHERE extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff')
       OR extract_result_unknown = 1;
CREATE INDEX IF NOT EXISTS idx_messages_project_work
    ON messages(project_id, capture_phase, extract_phase, extract_result_unknown, updated_at DESC)
    WHERE capture_phase IN ('pending','claimed','failed')
       OR extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff')
       OR extract_result_unknown = 1;

-- 7. memories (25 cols): ON DELETE RESTRICT (软解绑保留记忆!) + 与真实游标完全对齐的零临时排序索引
--    meta_json 确定键: {doc_name, doc_label, mime_type, root_id, source_path, source_mtime_ns, last_seen_gen,
--      effective_date_src, extract_state, index_revoked_at, origin_channel, stale_reason, superseded_at,
--      recall_auto, recall_explicit, recall_rev, last_recalled_at, graph_entity_ids:[string],
--      graph_entity_hash, extraction_diagnostics:[string]}
CREATE TABLE IF NOT EXISTS memories (
    id                      TEXT PRIMARY KEY,
    dataset_id              TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    kind                    TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','profile')),
    idempotency_key         TEXT NOT NULL DEFAULT '',
    file_key                TEXT NOT NULL DEFAULT '',
    lifecycle_state         TEXT NOT NULL DEFAULT 'active'
                            CHECK(lifecycle_state IN ('active','stale','superseded','deleted')),
    superseded_by_id        TEXT NULL,
    category                TEXT NOT NULL DEFAULT '',
    lesson_type             TEXT NOT NULL DEFAULT '',
    state_key               TEXT NOT NULL DEFAULT '',
    title                   TEXT NOT NULL,
    content                 TEXT NOT NULL,
    content_hash            TEXT NOT NULL,
    session_id              TEXT NOT NULL DEFAULT '',
    agent_id                TEXT NOT NULL DEFAULT '',
    effective_date          TEXT NOT NULL DEFAULT '',
    sort_ts_desc_key        INTEGER NOT NULL DEFAULT 0,
    source_message_ids_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(source_message_ids_json)='array'),
    source_phrases_json     TEXT NOT NULL DEFAULT '[]' CHECK(json_type(source_phrases_json)='array'),
    search_terms_json       TEXT NOT NULL DEFAULT '[]' CHECK(json_type(search_terms_json)='array'),
    code_anchors_json       TEXT NOT NULL DEFAULT '[]' CHECK(json_type(code_anchors_json)='array'),
    meta_json               TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    recall_total            INTEGER NOT NULL DEFAULT 0,
    created_at              TEXT NOT NULL,
    updated_at              TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    CHECK(superseded_by_id IS NULL OR superseded_by_id <> id),
    FOREIGN KEY(dataset_id, superseded_by_id) REFERENCES memories(dataset_id, id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_idem
    ON memories(dataset_id, kind, idempotency_key)
    WHERE idempotency_key <> '' AND lifecycle_state <> 'deleted';
CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_file_key
    ON memories(dataset_id, file_key)
    WHERE kind = 'file' AND file_key <> '' AND lifecycle_state = 'active';
CREATE INDEX IF NOT EXISTS idx_memories_project_date
    ON memories(dataset_id, effective_date DESC, sort_ts_desc_key ASC, id ASC)
    WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct');
-- 精确匹配 knowledge.go:148 游标顺序 (recall_total DESC, effective_date DESC, id ASC)，ZERO TEMP B-TREE
CREATE INDEX IF NOT EXISTS idx_memories_project_recall
    ON memories(dataset_id, recall_total DESC, effective_date DESC, id ASC)
    WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct');
CREATE INDEX IF NOT EXISTS idx_memories_recent_all
    ON memories(effective_date DESC, sort_ts_desc_key ASC, dataset_id ASC, id ASC)
    WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct','common');
CREATE INDEX IF NOT EXISTS idx_memories_common_date
    ON memories(dataset_id, sort_ts_desc_key ASC, id ASC)
    WHERE lifecycle_state IN ('active','stale') AND kind = 'common';
CREATE INDEX IF NOT EXISTS idx_memories_superseded
    ON memories(dataset_id, sort_ts_desc_key ASC, id ASC, title, superseded_by_id, lifecycle_state)
    WHERE lifecycle_state = 'superseded';
CREATE INDEX IF NOT EXISTS idx_memories_state_key
    ON memories(dataset_id, lifecycle_state, lesson_type, state_key)
    WHERE state_key <> '';

-- 8. search_chunks (19 cols) + search_fts (1 统一 FTS5 虚表): 4 路同数据集复合外键 + ON DELETE RESTRICT
CREATE TABLE IF NOT EXISTS search_chunks (
    chunk_rowid         INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id          TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    source_kind         TEXT NOT NULL CHECK(source_kind IN ('memory','common','direct','file','qa','entity','edge')),
    memory_id           TEXT NULL,
    message_row_id      INTEGER NULL,
    entity_id           TEXT NULL,
    edge_id             TEXT NULL,
    ordinal             INTEGER NOT NULL DEFAULT 0,
    lifecycle_state     TEXT NOT NULL DEFAULT 'active' CHECK(lifecycle_state IN ('active','stale','superseded')),
    title               TEXT NOT NULL DEFAULT '',
    heading_path        TEXT NOT NULL DEFAULT '',
    content             TEXT NOT NULL DEFAULT '',
    exact_tokens        TEXT NOT NULL DEFAULT '',
    fts_tokens          TEXT NOT NULL DEFAULT '',
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
    synonym_tokens      TEXT NOT NULL DEFAULT '',
    content_hash        TEXT NOT NULL DEFAULT '',
    updated_at          TEXT NOT NULL,
    CHECK(((memory_id IS NOT NULL) + (message_row_id IS NOT NULL) + (entity_id IS NOT NULL) + (edge_id IS NOT NULL)) = 1),
    CHECK(
        (source_kind IN ('memory','common','direct','file') AND memory_id IS NOT NULL) OR
        (source_kind = 'qa'     AND message_row_id IS NOT NULL) OR
        (source_kind = 'entity' AND entity_id      IS NOT NULL) OR
        (source_kind = 'edge'   AND edge_id        IS NOT NULL)
    ),
    FOREIGN KEY(dataset_id, memory_id)      REFERENCES memories(dataset_id, id)       ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, message_row_id) REFERENCES messages(dataset_id, row_id)   ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, entity_id)      REFERENCES graph_entities(dataset_id, id) ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, edge_id)        REFERENCES graph_edges(dataset_id, id)    ON DELETE RESTRICT
);
CREATE INDEX IF NOT EXISTS idx_search_chunks_memory
    ON search_chunks(dataset_id, memory_id) WHERE memory_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_search_chunks_message
    ON search_chunks(dataset_id, message_row_id) WHERE message_row_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_search_chunks_graph
    ON search_chunks(dataset_id, source_kind, entity_id, edge_id) WHERE entity_id IS NOT NULL OR edge_id IS NOT NULL;

CREATE VIRTUAL TABLE IF NOT EXISTS search_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    phrase_exact_tokens,
    phrase_fts_tokens,
    synonym_tokens,
    content='search_chunks',
    content_rowid='chunk_rowid',
    tokenize='unicode61 tokenchars ''_.-:/'''
);

-- 9. graph_entities (11 cols): ON DELETE RESTRICT + UNIQUE(dataset_id, id)
CREATE TABLE IF NOT EXISTS graph_entities (
    id            TEXT PRIMARY KEY,
    dataset_id    TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    name          TEXT NOT NULL,
    norm_name     TEXT NOT NULL,
    entity_type   TEXT NOT NULL DEFAULT 'concept',
    summary       TEXT NOT NULL DEFAULT '',
    aliases_json  TEXT NOT NULL DEFAULT '[]' CHECK(json_type(aliases_json)='array'),
    meta_json     TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    mention_count INTEGER NOT NULL DEFAULT 1,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    UNIQUE(dataset_id, entity_type, norm_name)
);
CREATE INDEX IF NOT EXISTS idx_graph_entities_dataset_name
    ON graph_entities(dataset_id, norm_name);

-- 10. graph_edges (16 cols): 同数据集复合外键 + 同端点同关系多 fact_text 共存 + 成对 sources_json (唯一事务入口强校验)
--     sources_json 元素强校验契约: [{"document_id":"...","content_hash":"..."}]，每个元素须在同 dataset_id 的 memories 中存在且去重
CREATE TABLE IF NOT EXISTS graph_edges (
    seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    id            TEXT NOT NULL UNIQUE,
    dataset_id    TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    src_id        TEXT NOT NULL,
    dst_id        TEXT NOT NULL,
    rel           TEXT NOT NULL,
    norm_rel      TEXT NOT NULL,
    fact_text     TEXT NOT NULL,
    source_date   TEXT NOT NULL DEFAULT '',
    superseded_by TEXT NULL,
    superseded_at TEXT NOT NULL DEFAULT '',
    sources_json  TEXT NOT NULL DEFAULT '[]' CHECK(json_type(sources_json)='array'),
    confidence    REAL NOT NULL DEFAULT 1.0,
    meta_json     TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    CHECK(src_id <> dst_id),
    CHECK(superseded_by IS NULL OR superseded_by <> id),
    FOREIGN KEY(dataset_id, src_id)        REFERENCES graph_entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, dst_id)        REFERENCES graph_entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, superseded_by) REFERENCES graph_edges(dataset_id, id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_graph_edges_active_fact
    ON graph_edges(dataset_id, src_id, dst_id, rel, fact_text)
    WHERE superseded_by IS NULL;
CREATE INDEX IF NOT EXISTS idx_graph_edges_active_seq
    ON graph_edges(dataset_id, superseded_by, seq);
CREATE INDEX IF NOT EXISTS idx_graph_edges_src_dst
    ON graph_edges(dataset_id, src_id, dst_id);

-- 11. ops_records (12 cols): 修正后的全部自然键与状态词表（支持多组回执、跨数据集绑定墓碑、工作区规范路径去重与完整扫描态）
CREATE TABLE IF NOT EXISTS ops_records (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK(kind IN (
                      'app_config','extract_attempt','extract_group_run',
                      'recall_event','recall_stat','recall_count',
                      'session_binding','removed_owner','removed_binding','key_evidence',
                      'doc_redirect','filter_event','discovered_workspace','user_profile',
                      'profile_attempt','tool_graph_job','file_scan_run','legacy_history',
                      'model_validation','model_handoff','model_receipt','migration_quarantine'
                  )),
    scope_id      TEXT NOT NULL DEFAULT '',
    subject_id    TEXT NOT NULL DEFAULT '',
    ref_id        TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT '' CHECK(status IN (
                      '','active','pending','running','staged','linked','dismissed',
                      'passed','committed','applied','succeeded','partial_failed',
                      'failed','rejected_conflict','result_unknown','interrupted',
                      'cancelled','aborted_unbind','archived'
                  )),
    error_code    TEXT NOT NULL DEFAULT '',
    attempt_count INTEGER NOT NULL DEFAULT 0,
    schema_ver    INTEGER NOT NULL DEFAULT 1,
    payload_json  TEXT NOT NULL DEFAULT '{}' CHECK(json_type(payload_json)='object'),
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    CHECK(kind <> 'removed_binding' OR (scope_id <> '' AND subject_id <> '' AND ref_id <> '')),
    CHECK(kind <> 'model_receipt' OR (subject_id = '' AND ((scope_id = 'generation' AND ref_id <> '') OR (scope_id = 'generation_source' AND ref_id = 'source'))))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ops_records_identity
    ON ops_records(kind, scope_id, subject_id, ref_id) WHERE ref_id <> '';
-- 闭环 P0-E：跨不同 attempt_id 重试时，同一 (dataset_id, group_key) 至多存在一条 committed 组回执
CREATE UNIQUE INDEX IF NOT EXISTS idx_ops_records_group_committed
    ON ops_records(scope_id, ref_id)
    WHERE kind = 'extract_group_run' AND status = 'committed';
CREATE INDEX IF NOT EXISTS idx_ops_records_kind_created
    ON ops_records(kind, created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_ops_records_scope_kind
    ON ops_records(scope_id, kind, status, updated_at DESC) WHERE scope_id <> '';
