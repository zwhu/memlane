package legacymigrate

const sessionRelationsDDL = `
CREATE TABLE IF NOT EXISTS session_relations (
 dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, parent_session_id TEXT NOT NULL DEFAULT '',
 root_session_id TEXT NOT NULL DEFAULT '', subagent_role TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(dataset_id,session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_relations_parent ON session_relations(dataset_id,parent_session_id);
`

const catalogDDL = `
CREATE TABLE IF NOT EXISTS catalog_docs (
 dataset_id TEXT NOT NULL, doc_id TEXT NOT NULL, cognee_rowid INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL CHECK(kind IN ('knowledge','common','raw_doc')),
 is_knowledge INTEGER NOT NULL CHECK(is_knowledge IN (0,1)),
 common_category TEXT NOT NULL DEFAULT '' CHECK(common_category IN ('','preference','experience')),
 lesson_type TEXT NOT NULL DEFAULT '', state_key TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '', doc_name TEXT NOT NULL DEFAULT '', doc_label TEXT NOT NULL DEFAULT '',
 raw_data_location TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '', created_at_raw TEXT NOT NULL DEFAULT '',
 created_at_ns TEXT NOT NULL DEFAULT '',
 updated_at_ns TEXT NOT NULL DEFAULT '', effective_date TEXT NOT NULL DEFAULT '', effective_date_source TEXT NOT NULL DEFAULT '',
 day_desc_key INTEGER NOT NULL DEFAULT 0, sort_ts_desc_key INTEGER NOT NULL DEFAULT 0, recall_count INTEGER NOT NULL DEFAULT 0,
 recall_desc_key INTEGER NOT NULL DEFAULT 0, pipeline_status TEXT NOT NULL DEFAULT '', source_updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(dataset_id,doc_id)
);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_page ON catalog_docs(dataset_id,kind,day_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_page_ts ON catalog_docs(dataset_id,kind,day_desc_key,sort_ts_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_recall ON catalog_docs(dataset_id,kind,recall_desc_key,day_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_common_page ON catalog_docs(dataset_id,kind,common_category,sort_ts_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_raw_page ON catalog_docs(dataset_id,kind,sort_ts_desc_key,doc_id);
CREATE TABLE IF NOT EXISTS catalog (
 dataset_id TEXT PRIMARY KEY,
 has_snapshot INTEGER NOT NULL DEFAULT 0 CHECK(has_snapshot IN (0,1)), dataset_hex TEXT NOT NULL DEFAULT '', doc_count INTEGER NOT NULL DEFAULT 0,
 max_rowid INTEGER NOT NULL DEFAULT 0, sum_rowid INTEGER NOT NULL DEFAULT 0, max_updated_at TEXT NOT NULL DEFAULT '',
 id_checksum INTEGER NOT NULL DEFAULT 0, data_hash TEXT NOT NULL DEFAULT '', knowledge_count INTEGER NOT NULL DEFAULT 0,
 raw_doc_count INTEGER NOT NULL DEFAULT 0, common_count INTEGER NOT NULL DEFAULT 0, session_count INTEGER NOT NULL DEFAULT 0,
 session_sig TEXT NOT NULL DEFAULT '', catalog_version TEXT NOT NULL DEFAULT '', synced_at TEXT NOT NULL DEFAULT '',
 project_id TEXT NOT NULL DEFAULT '',
 publish_phase TEXT CHECK(publish_phase IN ('ok','pending','failed')),
 publish_error TEXT NOT NULL DEFAULT '', publish_error_at TEXT NOT NULL DEFAULT '',
 publish_attempts INTEGER NOT NULL DEFAULT 0, publish_updated_at TEXT NOT NULL DEFAULT '',
 publish_revision TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_catalog_publish_queue ON catalog(publish_phase,publish_updated_at,dataset_id);
CREATE INDEX IF NOT EXISTS idx_catalog_publish_project ON catalog(project_id,publish_phase);
CREATE TABLE IF NOT EXISTS catalog_doc_redirects (
 dataset_id TEXT NOT NULL, old_doc_id TEXT NOT NULL, new_doc_id TEXT NOT NULL,
 updated_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(dataset_id,old_doc_id)
);
CREATE INDEX IF NOT EXISTS idx_catalog_doc_redirects_new ON catalog_doc_redirects(dataset_id,new_doc_id);
`

const catalogDocColumns = `dataset_id, doc_id,` + catalogDocProjectionColumns

const catalogDocProjectionColumns = `kind, is_knowledge, common_category, lesson_type,
		state_key, category, session_id, doc_name, doc_label, raw_data_location, content_hash,
		created_at_raw, created_at_ns, updated_at_ns, effective_date, effective_date_source, day_desc_key,
		sort_ts_desc_key, recall_count, recall_desc_key, pipeline_status, source_updated_at`

const catalogSessionColumns = `dataset_id, user_id, session_id, agent_id, status, started_at, last_activity_at,
		sort_ts_desc_key, parent_session_id, root_session_id, subagent_role, nesting_depth, is_top_level, child_count`

const catalogSyncColumns = `dataset_id, dataset_hex, doc_count, max_rowid, sum_rowid, max_updated_at, id_checksum,
		data_hash, knowledge_count, raw_doc_count, common_count, session_count, session_sig, catalog_version,
		synced_at`

const sessionRelationColumns = `dataset_id, session_id, parent_session_id, root_session_id, subagent_role, updated_at`
