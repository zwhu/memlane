-- Memlane 业务库四表结构（SchemaVersion = 27）。包含物理表、索引、兼容视图与归档维护触发器。
-- 此文件用于在空库复现结构。新建可运行的 Memlane 库请对空路径调用 core/domain.OpenStore，由其写入业务初值并注册 SQLite 函数。

PRAGMA foreign_keys = ON;

CREATE TABLE catalog (
 rid INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL DEFAULT 'dataset' CHECK(record_kind IN ('dataset','document','key_evidence','redirect')),
 dataset_id TEXT,
 has_snapshot INTEGER NOT NULL DEFAULT 0 CHECK(has_snapshot IN (0,1)), dataset_hex TEXT NOT NULL DEFAULT '', doc_count INTEGER NOT NULL DEFAULT 0,
 max_rowid INTEGER NOT NULL DEFAULT 0, sum_rowid INTEGER NOT NULL DEFAULT 0, max_updated_at TEXT NOT NULL DEFAULT '',
 id_checksum INTEGER NOT NULL DEFAULT 0, data_hash TEXT NOT NULL DEFAULT '', knowledge_count INTEGER NOT NULL DEFAULT 0,
 raw_doc_count INTEGER NOT NULL DEFAULT 0, common_count INTEGER NOT NULL DEFAULT 0, session_count INTEGER NOT NULL DEFAULT 0,
 session_sig TEXT NOT NULL DEFAULT '', catalog_version TEXT NOT NULL DEFAULT '', synced_at TEXT NOT NULL DEFAULT '',
 project_id TEXT NOT NULL DEFAULT '',
 publish_phase TEXT CHECK(publish_phase IN ('ok','pending','failed')),
 publish_error TEXT NOT NULL DEFAULT '', publish_error_at TEXT NOT NULL DEFAULT '',
 publish_attempts INTEGER NOT NULL DEFAULT 0, publish_updated_at TEXT NOT NULL DEFAULT '',
 publish_revision TEXT NOT NULL DEFAULT '',
 doc_id TEXT NOT NULL DEFAULT '',
 cognee_rowid INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL DEFAULT '' CHECK(kind IN ('','knowledge','common','raw_doc')),
 is_knowledge INTEGER NOT NULL DEFAULT 0 CHECK(is_knowledge IN (0,1)),
 common_category TEXT NOT NULL DEFAULT '' CHECK(common_category IN ('','preference','experience')),
 lesson_type TEXT NOT NULL DEFAULT '', state_key TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '', doc_name TEXT NOT NULL DEFAULT '', doc_label TEXT NOT NULL DEFAULT '',
 raw_data_location TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '', created_at_raw TEXT NOT NULL DEFAULT '',
 created_at_ns TEXT NOT NULL DEFAULT '',
 updated_at_ns TEXT NOT NULL DEFAULT '', effective_date TEXT NOT NULL DEFAULT '', effective_date_source TEXT NOT NULL DEFAULT '',
 day_desc_key INTEGER NOT NULL DEFAULT 0, sort_ts_desc_key INTEGER NOT NULL DEFAULT 0, recall_count INTEGER NOT NULL DEFAULT 0,
 recall_desc_key INTEGER NOT NULL DEFAULT 0, pipeline_status TEXT NOT NULL DEFAULT '', source_updated_at TEXT NOT NULL DEFAULT '',
 visible INTEGER NOT NULL DEFAULT 0 CHECK(visible IN (0,1)),
 has_provenance INTEGER NOT NULL DEFAULT 0 CHECK(has_provenance IN (0,1)),
 provenance_type TEXT NOT NULL DEFAULT '', provenance_key TEXT NOT NULL DEFAULT '',
 first_source_date TEXT NOT NULL DEFAULT '', source_date_status TEXT NOT NULL DEFAULT '',
 source_qa_ids_json TEXT NOT NULL DEFAULT '[]', provenance_updated_at TEXT NOT NULL DEFAULT '', sync_seq INTEGER NOT NULL DEFAULT 0,
 has_recall INTEGER NOT NULL DEFAULT 0 CHECK(has_recall IN (0,1)),
 total_hits INTEGER NOT NULL DEFAULT 0, auto_hits INTEGER NOT NULL DEFAULT 0,
 explicit_hits INTEGER NOT NULL DEFAULT 0, last_recalled_at TEXT DEFAULT '', rev INTEGER NOT NULL DEFAULT 0,
 replacement_id TEXT NOT NULL DEFAULT '', redirect_updated_at TEXT NOT NULL DEFAULT '',
 CHECK(record_kind='dataset' OR dataset_id IS NOT NULL),
 CHECK(visible=0 OR (record_kind='document' AND kind<>'')),
 CHECK(has_recall=0 OR record_kind='document'),
 CHECK(has_provenance=0 OR record_kind='document')
);

CREATE TABLE conversation (
 message_row_id INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL DEFAULT 'message' CHECK(record_kind IN ('message','session','binding','relation','removed_owner','removed_binding','filter','archive_session','file_read')),
 id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL DEFAULT '',
 agent_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', message_id TEXT NOT NULL DEFAULT '',
 capture_key TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '', payload_sha256 TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL DEFAULT '', payload_json TEXT NOT NULL DEFAULT '{}', entry_id TEXT DEFAULT '', baseline_count INTEGER,
 receipt_status TEXT NOT NULL DEFAULT '' CHECK(receipt_status IN ('','pending','saved')),
 receipt_updated_at TEXT NOT NULL DEFAULT '', document_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT '' CHECK(record_kind='session' OR status IN ('','pending','processing','succeeded','failed','unconfirmed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '',
 capture_phase TEXT NOT NULL DEFAULT 'historical_unknown' CHECK(capture_phase IN
 ('historical_unknown','pending','claimed','saved','failed','cancelled_project_removed')),
 capture_phase_at TEXT NOT NULL DEFAULT '',
 extract_work_phase TEXT NOT NULL DEFAULT 'historical_unknown' CHECK(extract_work_phase IN
 ('historical_unknown','awaiting_capture','not_required','debouncing','queued','claimed','dispatched',
  'engine_waiting','engine_started','succeeded','failed','cancelled_project_removed')),
 extract_phase TEXT GENERATED ALWAYS AS (CASE WHEN extract_target='session_end' THEN session_end_phase ELSE extract_work_phase END) VIRTUAL,
 extract_work_phase_at TEXT NOT NULL DEFAULT '', extract_result_unknown INTEGER NOT NULL DEFAULT 0,
 extract_failed_phase TEXT NOT NULL DEFAULT '', extract_error TEXT NOT NULL DEFAULT '', extract_error_at TEXT NOT NULL DEFAULT '', extract_checked_at TEXT NOT NULL DEFAULT '',
 extract_batch_id TEXT NOT NULL DEFAULT '', extract_attempt_id TEXT NOT NULL DEFAULT '', extract_attempts INTEGER NOT NULL DEFAULT 0,
 extract_ready_at TEXT NOT NULL DEFAULT '', extract_first_queued_at TEXT NOT NULL DEFAULT '',
 extract_claimed_at TEXT NOT NULL DEFAULT '', extract_request_started_at TEXT NOT NULL DEFAULT '', extract_dispatched_at TEXT NOT NULL DEFAULT '',
 extract_engine_waiting_at TEXT NOT NULL DEFAULT '', extract_engine_started_at TEXT NOT NULL DEFAULT '',
 extract_engine_result_at TEXT NOT NULL DEFAULT '', extract_engine_run_id TEXT NOT NULL DEFAULT '',
 session_end_phase TEXT NOT NULL DEFAULT 'historical_unknown',
 extract_target TEXT NOT NULL DEFAULT '' CHECK(extract_target IN ('','message','session','session_end')),
 legacy_task_aliases TEXT NOT NULL DEFAULT '[]',
 archive_state TEXT NOT NULL DEFAULT '' CHECK(archive_state IN ('','available','legacy_missing','deleted')),
 archive_manual_requested_at TEXT NOT NULL DEFAULT '',
 archive_cleanup_state TEXT NOT NULL DEFAULT '' CHECK(archive_cleanup_state IN ('','pending','needs_review','complete')),
 archive_parent_id TEXT NOT NULL DEFAULT '',
 archive_subagent_role TEXT NOT NULL DEFAULT '',
 archive_title TEXT NOT NULL DEFAULT '',
 archived_at TEXT NOT NULL DEFAULT '',
 event_at TEXT NOT NULL DEFAULT '',
 delivery_purpose TEXT NOT NULL DEFAULT '' CHECK(delivery_purpose IN ('','qa','tool_evidence','archive_only')),
 delivery_policy_version TEXT NOT NULL DEFAULT '',
 archive_auxiliary_kind TEXT NOT NULL DEFAULT ''
 CHECK(archive_auxiliary_kind IN ('','codex_title','codex_summary')),
 auxiliary_turn_id TEXT NOT NULL DEFAULT '',
 auxiliary_stop_hash TEXT NOT NULL DEFAULT '',
 auxiliary_answer_hash TEXT NOT NULL DEFAULT '',
 auxiliary_question_hash TEXT NOT NULL DEFAULT '',
 extract_reminder_ignored_at TEXT NOT NULL DEFAULT '',
 extract_reminder_ignored_fingerprint TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL DEFAULT '',
 last_activity_at TEXT NOT NULL DEFAULT '',
 sort_ts_desc_key INTEGER NOT NULL DEFAULT 0,
 parent_session_id TEXT NOT NULL DEFAULT '',
 root_session_id TEXT NOT NULL DEFAULT '',
 subagent_role TEXT NOT NULL DEFAULT '',
 nesting_depth INTEGER NOT NULL DEFAULT 0,
 is_top_level INTEGER NOT NULL DEFAULT 1 CHECK(is_top_level IN (0,1)),
 child_count INTEGER NOT NULL DEFAULT 0,
 session_key TEXT,
 binding_updated_at REAL,
 removed_at TEXT NOT NULL DEFAULT '',
 filter_id TEXT,
 host_kind TEXT NOT NULL DEFAULT '',
 tool_name TEXT NOT NULL DEFAULT '',
 rule TEXT NOT NULL DEFAULT '',
 category TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL DEFAULT '',
 next_action TEXT NOT NULL DEFAULT '',
 occurred_at TEXT NOT NULL DEFAULT '',

 msg_count INTEGER NOT NULL DEFAULT 0 CHECK(msg_count>=0),
 tool_calls INTEGER NOT NULL DEFAULT 0 CHECK(tool_calls>=0),
 archive_message_count INTEGER NOT NULL DEFAULT 0 CHECK(archive_message_count>=0),
 archive_title_row_id INTEGER NOT NULL DEFAULT 0,
 archive_title_event_at TEXT NOT NULL DEFAULT '',
 archive_title_priority INTEGER NOT NULL DEFAULT 2 CHECK(archive_title_priority IN (0,1,2)),
 archive_min_auxiliary_kind TEXT NOT NULL DEFAULT '',
 archive_max_auxiliary_kind TEXT NOT NULL DEFAULT '',


 extract_queued_at TEXT NOT NULL DEFAULT '',
 extract_trigger_reason TEXT NOT NULL DEFAULT '' CHECK(extract_trigger_reason IN ('','debouncing','cooldown_24h','threshold_150','fallback_24h','session_end','manual','retry','legacy')),
 extract_slice_index INTEGER NOT NULL DEFAULT 0 CHECK(extract_slice_index>=0),
 extract_last_progress_at TEXT NOT NULL DEFAULT '',

 file_rel_path TEXT NOT NULL DEFAULT '',
 source_message_row_id INTEGER NOT NULL DEFAULT 0,

 filter_owner TEXT GENERATED ALWAYS AS (CASE WHEN record_kind='filter' THEN project_id END) VIRTUAL
    REFERENCES registry(project_identity) ON DELETE CASCADE,
 CHECK(record_kind<>'archive_session' OR
   (archive_state='' AND id='' AND capture_key='' AND payload_json='{}' AND status=''
    AND receipt_status='' AND delivery_purpose='' AND extract_target='')),

 CHECK(record_kind<>'file_read' OR (
   dataset_id<>'' AND project_id<>'' AND session_id<>''
   AND file_rel_path<>'' AND source_message_row_id>0
   AND archive_state='' AND id='' AND capture_key=''
   AND payload_json='{}' AND status='' AND receipt_status=''
   AND delivery_purpose='' AND extract_target=''
 )),

 CHECK(record_kind <> 'binding' OR binding_updated_at IS NOT NULL),
 CHECK(record_kind <> 'removed_binding' OR (dataset_id<>'' AND session_id<>'' AND session_key IS NOT NULL AND session_key<>'')),
 CHECK (record_kind<>'message' OR capture_key<>'' OR id<>''),
 CHECK (receipt_status<>'saved' OR capture_phase='saved')
);

CREATE TABLE operations (
 rid INTEGER PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind IN ('legacy_history','recall','hit','recall_stats','validation','handoff','profile_current','profile_attempt','tool_graph','model_receipt','discovered_workspace')),
 namespace TEXT,
 operation_id TEXT,
 legacy_updated_at REAL,
 op_status TEXT,
 op_details_json TEXT,
 agent_id TEXT, event_id TEXT, dataset_id TEXT, document_id TEXT,
 channel TEXT CHECK(channel IN ('automatic','explicit')),
 event_at TEXT, request_hash TEXT, query_hit_count INTEGER CHECK(query_hit_count>=0),
 parent_event TEXT GENERATED ALWAYS AS (CASE WHEN kind='hit' THEN event_id END) VIRTUAL,
 header_agent TEXT GENERATED ALWAYS AS (CASE WHEN kind='recall' THEN agent_id END) VIRTUAL,
 header_event TEXT GENERATED ALWAYS AS (CASE WHEN kind='recall' THEN event_id END) VIRTUAL,
 total_queries INTEGER NOT NULL DEFAULT 0, hit_queries INTEGER NOT NULL DEFAULT 0,
 empty_queries INTEGER NOT NULL DEFAULT 0, total_hits INTEGER NOT NULL DEFAULT 0, last_query_at TEXT DEFAULT ''
,
 profile_id TEXT NOT NULL DEFAULT '', profile_revision INTEGER NOT NULL DEFAULT 0,
 digest TEXT NOT NULL DEFAULT '', registered_revision INTEGER NOT NULL DEFAULT 0,
 plain_passed INTEGER NOT NULL DEFAULT 0, schema_passed INTEGER NOT NULL DEFAULT 0, quality_passed INTEGER NOT NULL DEFAULT 0,
 structured_mode TEXT NOT NULL DEFAULT '', error_code TEXT NOT NULL DEFAULT '',
 previous_profile_id TEXT NOT NULL DEFAULT '', previous_revision INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '',
 started_epoch REAL NOT NULL DEFAULT 0, ended_epoch REAL NOT NULL DEFAULT 0, updated_epoch REAL NOT NULL DEFAULT 0,
 active_committed INTEGER NOT NULL DEFAULT 0, cancelled_sessions INTEGER NOT NULL DEFAULT 0,
 pending_sessions INTEGER NOT NULL DEFAULT 0, unconfirmed_sessions INTEGER NOT NULL DEFAULT 0,
 instance_id TEXT, profile_kind TEXT NOT NULL DEFAULT '', method TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 exit_code INTEGER, failure_reason TEXT NOT NULL DEFAULT '',
 user_id TEXT NOT NULL DEFAULT '', signature TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL DEFAULT '',
 payload_json TEXT NOT NULL DEFAULT '{}', runtime_payload_json TEXT NOT NULL DEFAULT '{}',
 progress_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}'
, receipt_order INTEGER,
 UNIQUE(header_agent,header_event),
 FOREIGN KEY(agent_id,parent_event) REFERENCES operations(header_agent,header_event) ON DELETE CASCADE,
 CHECK(kind<>'legacy_history' OR (
  namespace IS NOT NULL AND namespace IN (
   'registry_connection_operations','registry_connection_receipts','session_project_hits',
   'session_drift_seen','session_drift_disposition','tool_graph_watermarks'
  ) AND operation_id IS NOT NULL AND json_valid(operation_id) AND json_type(operation_id)='array'
  AND op_details_json IS NOT NULL AND json_valid(op_details_json) AND json_type(op_details_json)='object'
 )),
 CHECK(kind<>'recall' OR (agent_id IS NOT NULL AND event_id IS NOT NULL AND channel IS NOT NULL
  AND event_at IS NOT NULL AND request_hash IS NOT NULL)),
 CHECK(kind<>'hit' OR (agent_id IS NOT NULL AND event_id IS NOT NULL AND dataset_id IS NOT NULL AND document_id IS NOT NULL)),
 CHECK(kind IN ('recall','hit') OR event_id IS NULL),
 CHECK(kind='recall' OR query_hit_count IS NULL)
,
 CHECK(kind NOT IN ('validation','handoff','profile_current','profile_attempt','tool_graph') OR op_status IS NOT NULL),
 CHECK(kind NOT IN ('profile_current','profile_attempt','tool_graph') OR dataset_id IS NOT NULL),
 CHECK(kind<>'profile_current' OR operation_id IS NOT NULL),
 CHECK(kind<>'profile_attempt' OR instance_id IS NOT NULL),
 CHECK(kind<>'tool_graph' OR (operation_id IS NOT NULL AND namespace IS NOT NULL AND namespace IN ('control','service')))
,
 CHECK(kind<>'model_receipt' OR (
  operation_id IS NOT NULL AND namespace IS NOT NULL AND op_status IS NOT NULL AND
  ((namespace='generation' AND op_status IN ('legacy_object','legacy_other','recorded')) OR
   (namespace='generation_source' AND operation_id='' AND op_status='source'))
 )),
 CHECK(kind<>'discovered_workspace' OR (
  operation_id IS NOT NULL AND operation_id<>'' AND
  op_status IS NOT NULL AND op_status IN ('pending','linked','dismissed')
 ))

);

CREATE TABLE registry (
 rid INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL CHECK(record_kind IN ('project','alias','agent','acl','common','model','global')),
 id TEXT, name TEXT,
 kind TEXT NOT NULL DEFAULT '',
 dataset_id TEXT NOT NULL DEFAULT '', dataset_name TEXT NOT NULL DEFAULT '',
 code_dataset_id TEXT NOT NULL DEFAULT '', code_enabled INTEGER NOT NULL DEFAULT 0, code_configured INTEGER NOT NULL DEFAULT 0,
 auto_capture INTEGER NOT NULL DEFAULT 1, auto_capture_version INTEGER NOT NULL DEFAULT 1, auto_capture_updated_at TEXT NOT NULL DEFAULT '',
 auto_capture_reason TEXT NOT NULL DEFAULT '', auto_capture_actor TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', desired_revision INTEGER NOT NULL DEFAULT 0,
 operation_id TEXT NOT NULL DEFAULT '', import_acl INTEGER NOT NULL DEFAULT 0, tool_graph_json TEXT NOT NULL DEFAULT '{}',
 applied_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}',
 project_id TEXT, alias_path TEXT,
 project_identity TEXT GENERATED ALWAYS AS (CASE WHEN record_kind='project' THEN id END) VIRTUAL UNIQUE,
 principal_id TEXT NOT NULL DEFAULT '', key_file TEXT NOT NULL DEFAULT '', control_token_file TEXT NOT NULL DEFAULT '',
 default_access TEXT NOT NULL DEFAULT 'none', host_profile TEXT NOT NULL DEFAULT '', host_profile_fingerprint TEXT NOT NULL DEFAULT '',
 capabilities_json TEXT NOT NULL DEFAULT '{}', entrypoints_json TEXT NOT NULL DEFAULT '[]', installation_json TEXT NOT NULL DEFAULT '{}',
 archived INTEGER NOT NULL DEFAULT 0, retired_at TEXT NOT NULL DEFAULT '',
 target_kind TEXT CHECK(target_kind IN ('project','common')), target_id TEXT, agent_id TEXT,
 access TEXT CHECK(access IN ('none','read','maintain')), capture INTEGER CHECK(capture IN (0,1)), auto_process INTEGER CHECK(auto_process IN (0,1)),
 revision INTEGER NOT NULL DEFAULT 0, service_namespace TEXT NOT NULL DEFAULT '', runtime_catalog_imported INTEGER NOT NULL DEFAULT 0,
 reserved_datasets_json TEXT NOT NULL DEFAULT '[]', host_targets_json TEXT NOT NULL DEFAULT '{}',
 profile_id TEXT, digest TEXT NOT NULL DEFAULT '',
 mode TEXT CHECK(mode IN ('agent_bridge','provider')), provider TEXT NOT NULL DEFAULT '',
 bridge_kind TEXT NOT NULL DEFAULT '', bridge_provider TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
 endpoint TEXT NOT NULL DEFAULT '', credential_ref TEXT NOT NULL DEFAULT '', credential_version TEXT NOT NULL DEFAULT '',
 temperature REAL, max_output_tokens INTEGER, max_concurrent_requests INTEGER, removed INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL DEFAULT '', agent_model_mode TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '',
 schema_version INTEGER NOT NULL DEFAULT 2,
 active_profile_id TEXT NOT NULL DEFAULT '', active_revision INTEGER NOT NULL DEFAULT 0,
 next_profile_id TEXT NOT NULL DEFAULT '', next_revision INTEGER NOT NULL DEFAULT 0, startup_error TEXT NOT NULL DEFAULT '',
 connected_agent_selections_json TEXT NOT NULL DEFAULT '{}',
 removed_profiles_json TEXT NOT NULL DEFAULT '{}', updated_at TEXT NOT NULL DEFAULT ''
,
 defaults_present INTEGER NOT NULL DEFAULT 0 CHECK(defaults_present IN (0,1)),
 generation_present INTEGER NOT NULL DEFAULT 0 CHECK(generation_present IN (0,1)),
 generation_revision INTEGER NOT NULL DEFAULT 0,
 schema_created_at TEXT NOT NULL DEFAULT '', schema_updated_at TEXT NOT NULL DEFAULT '',

 FOREIGN KEY(project_id) REFERENCES registry(project_identity) ON DELETE CASCADE,
 CHECK(record_kind NOT IN ('project','agent','common') OR name IS NOT NULL),
 CHECK(record_kind<>'common' OR id IS NOT NULL),
 CHECK(record_kind<>'alias' OR (project_id IS NOT NULL AND alias_path IS NOT NULL)),
 CHECK(record_kind='alias' OR project_id IS NULL),
 CHECK(record_kind<>'acl' OR (target_kind IS NOT NULL AND target_id IS NOT NULL AND agent_id IS NOT NULL)),
 CHECK(record_kind<>'model' OR (profile_id IS NOT NULL AND mode IS NOT NULL))
,
 CHECK(record_kind='global' OR (defaults_present=0 AND generation_present=0)),
 CHECK(defaults_present=0 OR (access IS NOT NULL AND capture IS NOT NULL AND auto_process IS NOT NULL))

);

CREATE UNIQUE INDEX idx_file_read_identity ON conversation(dataset_id,source_message_row_id,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_path ON conversation(dataset_id,file_rel_path,event_at DESC,session_id)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_session ON conversation(dataset_id,session_id,event_at DESC,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_message ON conversation(source_message_row_id)
 WHERE record_kind='file_read';
CREATE INDEX idx_capture_messages_entry_id ON conversation(entry_id,dataset_id)
 WHERE record_kind='message' AND entry_id<>'';

CREATE UNIQUE INDEX idx_archive_session_identity ON conversation(dataset_id,agent_id,user_id,session_id)
 WHERE record_kind='archive_session';

CREATE INDEX idx_archive_session_page ON conversation(dataset_id,sort_ts_desc_key,user_id,agent_id,session_id)
 WHERE record_kind='archive_session';

CREATE INDEX idx_archive_session_parent ON conversation(dataset_id,agent_id,user_id,parent_session_id,sort_ts_desc_key,session_id)
 WHERE record_kind='archive_session';

CREATE INDEX idx_capture_archive_cleanup ON conversation(updated_at,message_row_id)
 WHERE archive_state='deleted' AND archive_cleanup_state='pending';

CREATE INDEX idx_capture_messages_aliases ON conversation(legacy_task_aliases) WHERE legacy_task_aliases<>'[]';

CREATE INDEX idx_capture_messages_archive ON conversation(dataset_id,session_id,agent_id,user_id,kind,event_at,message_row_id)
 WHERE archive_state IN ('available','legacy_missing');

CREATE INDEX idx_capture_messages_archive_subject ON conversation(session_id,agent_id,user_id,dataset_id)
	WHERE record_kind='message';

CREATE INDEX idx_capture_messages_batch ON conversation(extract_batch_id,extract_attempt_id) WHERE extract_batch_id<>'';

CREATE INDEX idx_capture_messages_claim ON conversation(status,created_at) WHERE record_kind='message';

CREATE INDEX idx_capture_messages_dataset_session_agent ON conversation(dataset_id,session_id,updated_at DESC,agent_id,record_kind) WHERE record_kind='message';

CREATE INDEX idx_capture_messages_deleted_session ON conversation(session_id,dataset_id)
 WHERE record_kind='message' AND archive_state='deleted';

CREATE INDEX idx_capture_messages_extract_ready ON conversation(extract_target,extract_work_phase,extract_ready_at) WHERE record_kind='message';

CREATE UNIQUE INDEX idx_capture_messages_key ON conversation(capture_key) WHERE capture_key<>'';

CREATE INDEX idx_capture_messages_project_status ON conversation(project_id,status) WHERE record_kind='message';

CREATE UNIQUE INDEX idx_capture_messages_task ON conversation(id) WHERE id<>'';

CREATE UNIQUE INDEX idx_catalog_dataset_identity ON catalog(dataset_id) WHERE record_kind='dataset';

CREATE INDEX idx_catalog_doc_redirects_new ON catalog(dataset_id,replacement_id) WHERE record_kind='redirect';

CREATE INDEX idx_catalog_docs_common_page ON catalog(dataset_id,kind,common_category,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;

CREATE INDEX idx_catalog_docs_knowledge_page ON catalog(dataset_id,kind,day_desc_key,doc_id) WHERE record_kind='document' AND visible=1;

CREATE INDEX idx_catalog_docs_knowledge_page_ts ON catalog(dataset_id,kind,day_desc_key,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;

CREATE INDEX idx_catalog_docs_knowledge_recall ON catalog(dataset_id,kind,recall_desc_key,day_desc_key,doc_id) WHERE record_kind='document' AND visible=1;

CREATE INDEX idx_catalog_docs_raw_page ON catalog(dataset_id,kind,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;

CREATE UNIQUE INDEX idx_catalog_document_identity ON catalog(dataset_id,doc_id) WHERE record_kind='document';

CREATE UNIQUE INDEX idx_catalog_key_identity ON catalog(dataset_id,provenance_type,provenance_key) WHERE record_kind='key_evidence';

CREATE INDEX idx_catalog_publish_project ON catalog(project_id,publish_phase) WHERE record_kind='dataset';

CREATE INDEX idx_catalog_publish_queue ON catalog(publish_phase,publish_updated_at,dataset_id) WHERE record_kind='dataset';

CREATE UNIQUE INDEX idx_catalog_redirect_identity ON catalog(dataset_id,doc_id) WHERE record_kind='redirect';

CREATE UNIQUE INDEX idx_conversation_binding_identity ON conversation(session_key) WHERE record_kind='binding';

CREATE INDEX idx_conversation_binding_project ON conversation(project_id,session_key) WHERE record_kind='binding';

CREATE UNIQUE INDEX idx_conversation_filter_id ON conversation(filter_id) WHERE record_kind='filter';

CREATE INDEX idx_conversation_filter_owner ON conversation(filter_owner) WHERE filter_owner IS NOT NULL;

CREATE INDEX idx_conversation_filter_project_time ON conversation(project_id,occurred_at DESC,filter_id) WHERE record_kind='filter';

CREATE INDEX idx_conversation_filter_time ON conversation(occurred_at DESC,filter_id) WHERE record_kind='filter';

CREATE UNIQUE INDEX idx_conversation_relation_identity ON conversation(dataset_id,session_id) WHERE record_kind='relation';

CREATE INDEX idx_conversation_relation_parent ON conversation(dataset_id,parent_session_id) WHERE record_kind='relation';

CREATE UNIQUE INDEX idx_conversation_removed_binding_identity
 ON conversation(dataset_id,session_key,session_id) WHERE record_kind='removed_binding';

CREATE INDEX idx_conversation_removed_binding_session
 ON conversation(session_id,dataset_id) WHERE record_kind='removed_binding';

CREATE UNIQUE INDEX idx_conversation_removed_owner_identity ON conversation(dataset_id,session_id) WHERE record_kind='removed_owner';

CREATE INDEX idx_conversation_removed_owner_session ON conversation(session_id,dataset_id) WHERE record_kind='removed_owner';

CREATE UNIQUE INDEX idx_conversation_session_identity ON conversation(dataset_id,user_id,session_id) WHERE record_kind='session';

CREATE INDEX idx_conversation_session_lookup ON conversation(dataset_id,session_id,sort_ts_desc_key,user_id,agent_id,record_kind) WHERE record_kind='session';

CREATE INDEX idx_conversation_session_page ON conversation(dataset_id,sort_ts_desc_key,user_id,session_id) WHERE record_kind='session';

CREATE INDEX idx_document_provenance_sync_seq ON catalog(sync_seq) WHERE record_kind='document' AND has_provenance=1;

CREATE INDEX idx_operations_attempt_instance ON operations(instance_id,operation_id) WHERE kind='profile_attempt';

CREATE UNIQUE INDEX idx_operations_current_profile ON operations(instance_id) WHERE kind='profile_current';

CREATE UNIQUE INDEX idx_operations_handoff ON operations(operation_id) WHERE kind='handoff';

CREATE UNIQUE INDEX idx_operations_legacy_identity ON operations(kind,namespace,operation_id) WHERE kind='legacy_history';

CREATE UNIQUE INDEX idx_operations_model_receipt ON operations(namespace,operation_id) WHERE kind='model_receipt';

CREATE UNIQUE INDEX idx_operations_discovered_workspace ON operations(operation_id) WHERE kind='discovered_workspace';

CREATE INDEX idx_operations_discovered_workspace_pending ON operations(updated_at DESC,operation_id) WHERE kind='discovered_workspace' AND op_status='pending';

CREATE UNIQUE INDEX idx_operations_profile_attempt ON operations(operation_id) WHERE kind='profile_attempt';

CREATE INDEX idx_operations_recall_children ON operations(agent_id,parent_event) WHERE parent_event IS NOT NULL;

CREATE UNIQUE INDEX idx_operations_recall_hit ON operations(agent_id,event_id,dataset_id,document_id) WHERE kind='hit';

CREATE INDEX idx_operations_recall_hit_by_dataset ON operations(dataset_id,agent_id,event_id) WHERE kind='hit';

CREATE INDEX idx_operations_recall_hit_by_doc ON operations(dataset_id,document_id) WHERE kind='hit';

CREATE UNIQUE INDEX idx_operations_recall_stat ON operations(channel) WHERE kind='recall_stats';

CREATE INDEX idx_operations_recall_time ON operations(event_at DESC,agent_id,event_id) WHERE kind='recall';

CREATE UNIQUE INDEX idx_operations_tool_graph ON operations(namespace,operation_id) WHERE kind='tool_graph';

CREATE INDEX idx_operations_tool_graph_dataset ON operations(dataset_id,op_status) WHERE kind='tool_graph' AND namespace='control';

CREATE UNIQUE INDEX idx_operations_validation ON operations(operation_id) WHERE kind='validation';

CREATE INDEX idx_operations_validation_digest ON operations(digest,registered_revision) WHERE kind='validation';

CREATE INDEX idx_recall_doc_counts_rev ON catalog(rev) WHERE record_kind='document' AND has_recall=1;

CREATE UNIQUE INDEX idx_registry_acl ON registry(target_kind,target_id,agent_id) WHERE record_kind='acl';

CREATE UNIQUE INDEX idx_registry_agent_id ON registry(id) WHERE record_kind='agent';

CREATE UNIQUE INDEX idx_registry_alias ON registry(project_id,alias_path) WHERE record_kind='alias';

CREATE INDEX idx_registry_alias_path ON registry(alias_path) WHERE record_kind='alias';

CREATE UNIQUE INDEX idx_registry_common ON registry(record_kind) WHERE record_kind='common';

CREATE UNIQUE INDEX idx_registry_global ON registry(record_kind) WHERE record_kind='global';

CREATE UNIQUE INDEX idx_registry_model ON registry(profile_id,revision) WHERE record_kind='model';

CREATE INDEX idx_registry_project_alias_fk ON registry(project_id) WHERE project_id IS NOT NULL;

CREATE UNIQUE INDEX idx_registry_project_id ON registry(id) WHERE record_kind='project';

CREATE VIEW agents AS SELECT id, kind, name, principal_id, key_file, control_token_file, default_access,
		host_profile, host_profile_fingerprint, capabilities_json, entrypoints_json, installation_json, archived, retired_at,
		extra_json FROM registry WHERE record_kind='agent';

CREATE VIEW capture_messages AS
 SELECT message_row_id,id,project_id,dataset_id,agent_id,session_id,
message_id,capture_key,user_id,payload_sha256,kind,payload_json,
entry_id,baseline_count,receipt_status,receipt_updated_at,document_id,status,
last_error,last_error_at,attempts,created_at,updated_at,capture_phase,
capture_phase_at,extract_work_phase,extract_phase,extract_work_phase_at,extract_result_unknown,extract_failed_phase,extract_error,extract_error_at,extract_checked_at,
extract_batch_id,extract_attempt_id,extract_attempts,extract_ready_at,extract_first_queued_at,extract_claimed_at,
extract_request_started_at,extract_dispatched_at,extract_engine_waiting_at,extract_engine_started_at,extract_engine_result_at,extract_engine_run_id,
session_end_phase,extract_target,legacy_task_aliases,archive_state,archive_manual_requested_at,archive_cleanup_state,
archive_parent_id,archive_subagent_role,archive_title,archived_at,event_at,delivery_purpose,
delivery_policy_version,archive_auxiliary_kind,auxiliary_turn_id,auxiliary_stop_hash,auxiliary_answer_hash,auxiliary_question_hash,
extract_reminder_ignored_at,extract_reminder_ignored_fingerprint,
extract_queued_at,extract_trigger_reason,extract_slice_index,extract_last_progress_at FROM conversation WHERE record_kind='message';

CREATE VIEW capture_work_messages AS SELECT * FROM capture_messages WHERE NOT (archive_auxiliary_kind<>'' AND (archive_state<>'available' OR
	(delivery_purpose='archive_only' AND archive_manual_requested_at='')));

CREATE VIEW catalog_dataset_states AS SELECT dataset_id, dataset_hex, doc_count, max_rowid, sum_rowid, max_updated_at, id_checksum,
		data_hash, knowledge_count, raw_doc_count, common_count, session_count, session_sig, catalog_version,
		synced_at,has_snapshot,project_id,publish_phase,publish_error,publish_error_at,publish_attempts,publish_updated_at,publish_revision FROM catalog WHERE record_kind='dataset';

CREATE VIEW catalog_doc_redirects AS SELECT dataset_id,doc_id AS old_doc_id,replacement_id AS new_doc_id,redirect_updated_at AS updated_at
 FROM catalog WHERE record_kind='redirect';

CREATE VIEW catalog_docs AS SELECT dataset_id,doc_id,cognee_rowid,kind, is_knowledge, common_category, lesson_type,
		state_key, category, session_id, doc_name, doc_label, raw_data_location, content_hash,
		created_at_raw, created_at_ns, updated_at_ns, effective_date, effective_date_source, day_desc_key,
		sort_ts_desc_key, recall_count, recall_desc_key, pipeline_status, source_updated_at FROM catalog WHERE record_kind='document' AND visible=1;

CREATE VIEW common_config AS SELECT 1 AS singleton,id, name, kind, dataset_id, dataset_name, code_enabled, status,
		desired_revision, operation_id, applied_json, extra_json FROM registry WHERE record_kind='common';

CREATE VIEW defaults AS SELECT 1 AS singleton,access, capture, auto_process, revision, service_namespace, runtime_catalog_imported, reserved_datasets_json,
		tool_graph_json, host_targets_json, extra_json
 FROM registry WHERE record_kind='global' AND defaults_present=1;

CREATE VIEW document_provenance AS SELECT dataset_id,doc_id AS document_id,provenance_type AS lesson_type,provenance_key AS state_key,
 first_source_date,source_date_status,source_qa_ids_json,provenance_updated_at AS updated_at,sync_seq FROM catalog WHERE record_kind='document' AND has_provenance=1;

CREATE VIEW generation_handoffs(operation_id, profile_id, profile_revision, digest, previous_profile_id, previous_revision, status,
		reason, started_at, ended_at, active_committed, cancelled_sessions, pending_sessions, unconfirmed_sessions,
		payload_json, runtime_payload_json) AS SELECT operation_id,profile_id,profile_revision,digest,previous_profile_id,previous_revision,op_status,
	reason,started_epoch,ended_epoch,active_committed,cancelled_sessions,pending_sessions,unconfirmed_sessions,payload_json,runtime_payload_json
 FROM operations WHERE kind='handoff';

CREATE VIEW generation_profiles AS SELECT profile_id,revision,digest,mode,provider,bridge_kind,bridge_provider,model,endpoint,credential_ref,credential_version,temperature,max_output_tokens,max_concurrent_requests,removed,created_at,agent_model_mode,reasoning_effort FROM registry WHERE record_kind='model';

CREATE VIEW generation_state AS SELECT 1 AS singleton,schema_version,generation_revision AS revision,
 active_profile_id,active_revision,next_profile_id,next_revision,startup_error,connected_agent_selections_json,
 CASE WHEN EXISTS (SELECT 1 FROM operations
 WHERE kind='model_receipt' AND namespace='generation' AND op_status='recorded')
 THEN json_patch(COALESCE((SELECT payload_json FROM operations
 WHERE kind='model_receipt' AND namespace='generation_source' AND operation_id=''), (SELECT json_group_object(operation_id,json(payload_json) ORDER BY receipt_order)
 FROM operations WHERE kind='model_receipt' AND namespace='generation' AND op_status IN ('legacy_object','legacy_other'))), (SELECT json_group_object(operation_id,json(payload_json) ORDER BY rid) FROM operations
 WHERE kind='model_receipt' AND namespace='generation' AND op_status='recorded'))
 ELSE COALESCE((SELECT payload_json FROM operations
 WHERE kind='model_receipt' AND namespace='generation_source' AND operation_id=''), (SELECT json_group_object(operation_id,json(payload_json) ORDER BY receipt_order)
 FROM operations WHERE kind='model_receipt' AND namespace='generation' AND op_status IN ('legacy_object','legacy_other'))) END AS operations_json,removed_profiles_json,updated_at
 FROM registry WHERE record_kind='global' AND generation_present=1;

CREATE VIEW generation_validations(operation_id, profile_id, profile_revision, digest, registered_revision,
	status, plain_passed, schema_passed, quality_passed, structured_mode, error_code, payload_json, updated_at) AS SELECT operation_id,profile_id,profile_revision,digest,registered_revision,
	op_status,plain_passed,schema_passed,quality_passed,structured_mode,error_code,payload_json,updated_at
 FROM operations WHERE kind='validation';

CREATE VIEW keyed_provenance AS SELECT dataset_id,provenance_type AS lesson_type,provenance_key AS state_key,
 first_source_date,source_date_status,provenance_updated_at AS updated_at FROM catalog WHERE record_kind='key_evidence';

CREATE VIEW project_acl_overrides AS SELECT target_kind,target_id,agent_id,access,capture,auto_process FROM registry WHERE record_kind='acl';

CREATE VIEW project_aliases AS SELECT project_id,alias_path FROM registry WHERE record_kind='alias';

CREATE VIEW projects AS SELECT id, name, dataset_id, dataset_name, code_dataset_id, code_enabled, code_configured,
		auto_capture, auto_capture_version, auto_capture_updated_at, auto_capture_reason, auto_capture_actor, source, status, desired_revision, operation_id,
		import_acl, tool_graph_json, applied_json, extra_json FROM registry WHERE record_kind='project';

CREATE VIEW recall_doc_counts AS SELECT dataset_id,doc_id AS document_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev
 FROM catalog WHERE record_kind='document' AND has_recall=1;

CREATE VIEW recall_events AS SELECT agent_id,event_id,channel,event_at AS received_at,request_hash AS payload_hash
 FROM operations WHERE kind='recall';

CREATE VIEW recall_hits AS SELECT agent_id,event_id,dataset_id,document_id
 FROM operations WHERE kind='hit';

CREATE VIEW recall_query_stats AS SELECT channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at
 FROM operations WHERE kind='recall_stats';

CREATE VIEW registered_agents AS SELECT id, kind, name, principal_id, key_file, control_token_file, default_access,
		host_profile, host_profile_fingerprint, capabilities_json, entrypoints_json, installation_json, archived, retired_at,
		extra_json FROM registry WHERE record_kind='agent' AND trim(id,char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288))<>'';

CREATE VIEW registered_projects AS SELECT id, name, dataset_id, dataset_name, code_dataset_id, code_enabled, code_configured,
		auto_capture, auto_capture_version, auto_capture_updated_at, auto_capture_reason, auto_capture_actor, source, status, desired_revision, operation_id,
		import_acl, tool_graph_json, applied_json, extra_json FROM registry WHERE record_kind='project' AND trim(id,char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288))<>'';

CREATE VIEW schema_meta AS SELECT 1 AS singleton,27 AS schema_version,
			schema_created_at AS created_at,schema_updated_at AS updated_at FROM registry WHERE record_kind='global';

CREATE VIEW tool_graph_jobs(scope, operation_id, dataset_id, user_id, status, signature, error_code,
		created_at, started_at, ended_at, payload_json) AS SELECT namespace,operation_id,dataset_id,user_id,op_status,signature,error_code,created_at,started_at,ended_at,payload_json
 FROM operations WHERE kind='tool_graph';

CREATE VIEW user_profile_attempts(operation_id, instance_id, kind, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, error_code, exit_code, failure_reason,
		started_at, updated_at, progress_json, extra_json) AS SELECT operation_id,instance_id,profile_kind,method,op_status,dataset_id,document_dataset_id,
	document_data_id,previous_dataset_id,previous_data_id,content_hash,error_code,exit_code,failure_reason,started_epoch,updated_epoch,progress_json,extra_json
 FROM operations WHERE kind='profile_attempt';

CREATE VIEW user_profiles(instance_id, kind, operation_id, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, started_at, updated_at, progress_json,
		extra_json) AS SELECT instance_id,profile_kind,operation_id,method,op_status,dataset_id,document_dataset_id,
	document_data_id,previous_dataset_id,previous_data_id,content_hash,started_epoch,updated_epoch,progress_json,extra_json
 FROM operations WHERE kind='profile_current';

CREATE TRIGGER archive_session_delete AFTER DELETE ON conversation WHEN OLD.record_kind='message' AND OLD.archive_state IN ('available','legacy_missing') AND EXISTS(SELECT 1 FROM conversation WHERE record_kind='archive_session' AND dataset_id=memlane_catalog_identity(OLD.dataset_id)
	AND agent_id=OLD.agent_id AND user_id=OLD.user_id AND session_id=OLD.session_id) BEGIN DELETE FROM conversation WHERE record_kind='archive_session' AND dataset_id=memlane_catalog_identity(OLD.dataset_id)
	AND agent_id=OLD.agent_id AND user_id=OLD.user_id AND session_id=OLD.session_id;
INSERT INTO conversation(message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,
	started_at,last_activity_at,sort_ts_desc_key,archive_message_count,msg_count,tool_calls,
	parent_session_id,subagent_role,archive_min_auxiliary_kind,archive_max_auxiliary_kind,archive_auxiliary_kind,
	archive_title_priority,archive_title_event_at,archive_title_row_id,archive_title)
	SELECT (SELECT min(0,coalesce(min(message_row_id),0)) FROM conversation) - row_number() OVER (), 'archive_session',
		dataset,agent_id,user_id,session_id,min(event_at),max(event_at),
		coalesce(-CAST(unixepoch(max(event_at),'subsec')*1000000000 AS INTEGER),0),
		count(*),sum(qa),sum(trace),max(archive_parent_id),max(archive_subagent_role),
		min(archive_auxiliary_kind),max(archive_auxiliary_kind),
		CASE WHEN min(archive_auxiliary_kind)=max(archive_auxiliary_kind) THEN min(archive_auxiliary_kind) ELSE '' END,
		min(priority),max(CASE WHEN rank=1 AND priority<2 THEN event_at ELSE '' END),
		coalesce(max(CASE WHEN rank=1 AND priority<2 THEN message_row_id END),0),
		max(CASE WHEN rank=1 AND priority<2 THEN archive_title ELSE '' END)
	FROM (
		SELECT candidates.*,row_number() OVER (
			PARTITION BY dataset,agent_id,user_id,session_id ORDER BY priority,event_at,message_row_id
		) AS rank
		FROM (
			SELECT memlane_catalog_identity(m.dataset_id) AS dataset,m.agent_id,m.user_id,m.session_id,m.event_at,
				m.message_row_id,m.archive_parent_id,m.archive_subagent_role,m.archive_auxiliary_kind,m.archive_title,
				(m.kind='capture_qa' AND m.archive_state='available') AS qa,
				(m.kind='capture_trace' AND m.archive_state='available') AS trace,
				CASE WHEN m.kind='capture_qa' AND m.archive_state='available' AND m.archive_title<>''
					THEN (m.archive_auxiliary_kind<>'') ELSE 2 END AS priority
			FROM conversation m WHERE m.record_kind='message' AND m.archive_state IN ('available','legacy_missing') AND m.session_id=OLD.session_id AND m.agent_id=OLD.agent_id
	AND m.user_id=OLD.user_id AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(OLD.dataset_id)
		) candidates
	) ranked GROUP BY dataset,agent_id,user_id,session_id; END;

CREATE TRIGGER archive_session_gain AFTER UPDATE OF record_kind,archive_state,dataset_id,agent_id,user_id,session_id,kind,event_at,message_row_id,archive_parent_id,archive_subagent_role,archive_auxiliary_kind,archive_title ON conversation
		WHEN NEW.record_kind='message' AND NEW.archive_state IN ('available','legacy_missing') AND (NOT (OLD.record_kind='message' AND OLD.archive_state IN ('available','legacy_missing')) OR (memlane_catalog_identity(NEW.dataset_id),NEW.agent_id,NEW.user_id,NEW.session_id)
	IS NOT (memlane_catalog_identity(OLD.dataset_id),OLD.agent_id,OLD.user_id,OLD.session_id))
		BEGIN INSERT INTO conversation(message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,
	started_at,last_activity_at,sort_ts_desc_key,archive_message_count,msg_count,tool_calls,
	parent_session_id,subagent_role,archive_min_auxiliary_kind,archive_max_auxiliary_kind,archive_auxiliary_kind,
	archive_title_priority,archive_title_event_at,archive_title_row_id,archive_title)
	VALUES ((SELECT min(0,coalesce(min(message_row_id),0)) FROM conversation)-1,'archive_session',memlane_catalog_identity(NEW.dataset_id),
		NEW.agent_id,NEW.user_id,NEW.session_id,NEW.event_at,NEW.event_at,
		coalesce(-CAST(unixepoch(NEW.event_at,'subsec')*1000000000 AS INTEGER),0),1,
		(NEW.archive_state='available' AND NEW.kind='capture_qa'),(NEW.archive_state='available' AND NEW.kind='capture_trace'),
		NEW.archive_parent_id,NEW.archive_subagent_role,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN (NEW.archive_auxiliary_kind<>'') ELSE 2 END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.event_at ELSE '' END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.message_row_id ELSE 0 END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.archive_title ELSE '' END)
	ON CONFLICT (dataset_id,agent_id,user_id,session_id) WHERE record_kind='archive_session' DO UPDATE SET
		started_at=min(conversation.started_at,excluded.started_at),
		last_activity_at=max(conversation.last_activity_at,excluded.last_activity_at),
		sort_ts_desc_key=CASE WHEN excluded.last_activity_at>conversation.last_activity_at THEN excluded.sort_ts_desc_key ELSE conversation.sort_ts_desc_key END,
		archive_message_count=conversation.archive_message_count+1,
		msg_count=conversation.msg_count+excluded.msg_count,tool_calls=conversation.tool_calls+excluded.tool_calls,
		parent_session_id=max(conversation.parent_session_id,excluded.parent_session_id),
		subagent_role=max(conversation.subagent_role,excluded.subagent_role),
		archive_min_auxiliary_kind=min(conversation.archive_min_auxiliary_kind,excluded.archive_min_auxiliary_kind),
		archive_max_auxiliary_kind=max(conversation.archive_max_auxiliary_kind,excluded.archive_max_auxiliary_kind),
		archive_auxiliary_kind=CASE WHEN conversation.archive_auxiliary_kind=excluded.archive_auxiliary_kind THEN excluded.archive_auxiliary_kind ELSE '' END,
		archive_title_priority=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_priority ELSE conversation.archive_title_priority END,
		archive_title_event_at=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_event_at ELSE conversation.archive_title_event_at END,
		archive_title_row_id=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_row_id ELSE conversation.archive_title_row_id END,
		archive_title=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title ELSE conversation.archive_title END; END;

CREATE TRIGGER archive_session_insert AFTER INSERT ON conversation WHEN NEW.record_kind='message' AND NEW.archive_state IN ('available','legacy_missing') BEGIN INSERT INTO conversation(message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,
	started_at,last_activity_at,sort_ts_desc_key,archive_message_count,msg_count,tool_calls,
	parent_session_id,subagent_role,archive_min_auxiliary_kind,archive_max_auxiliary_kind,archive_auxiliary_kind,
	archive_title_priority,archive_title_event_at,archive_title_row_id,archive_title)
	VALUES ((SELECT min(0,coalesce(min(message_row_id),0)) FROM conversation)-1,'archive_session',memlane_catalog_identity(NEW.dataset_id),
		NEW.agent_id,NEW.user_id,NEW.session_id,NEW.event_at,NEW.event_at,
		coalesce(-CAST(unixepoch(NEW.event_at,'subsec')*1000000000 AS INTEGER),0),1,
		(NEW.archive_state='available' AND NEW.kind='capture_qa'),(NEW.archive_state='available' AND NEW.kind='capture_trace'),
		NEW.archive_parent_id,NEW.archive_subagent_role,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN (NEW.archive_auxiliary_kind<>'') ELSE 2 END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.event_at ELSE '' END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.message_row_id ELSE 0 END,
		CASE WHEN NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>'' THEN NEW.archive_title ELSE '' END)
	ON CONFLICT (dataset_id,agent_id,user_id,session_id) WHERE record_kind='archive_session' DO UPDATE SET
		started_at=min(conversation.started_at,excluded.started_at),
		last_activity_at=max(conversation.last_activity_at,excluded.last_activity_at),
		sort_ts_desc_key=CASE WHEN excluded.last_activity_at>conversation.last_activity_at THEN excluded.sort_ts_desc_key ELSE conversation.sort_ts_desc_key END,
		archive_message_count=conversation.archive_message_count+1,
		msg_count=conversation.msg_count+excluded.msg_count,tool_calls=conversation.tool_calls+excluded.tool_calls,
		parent_session_id=max(conversation.parent_session_id,excluded.parent_session_id),
		subagent_role=max(conversation.subagent_role,excluded.subagent_role),
		archive_min_auxiliary_kind=min(conversation.archive_min_auxiliary_kind,excluded.archive_min_auxiliary_kind),
		archive_max_auxiliary_kind=max(conversation.archive_max_auxiliary_kind,excluded.archive_max_auxiliary_kind),
		archive_auxiliary_kind=CASE WHEN conversation.archive_auxiliary_kind=excluded.archive_auxiliary_kind THEN excluded.archive_auxiliary_kind ELSE '' END,
		archive_title_priority=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_priority ELSE conversation.archive_title_priority END,
		archive_title_event_at=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_event_at ELSE conversation.archive_title_event_at END,
		archive_title_row_id=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title_row_id ELSE conversation.archive_title_row_id END,
		archive_title=CASE WHEN (excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id) THEN excluded.archive_title ELSE conversation.archive_title END; END;

CREATE TRIGGER archive_session_repair AFTER UPDATE OF record_kind,archive_state,dataset_id,agent_id,user_id,session_id,kind,event_at,message_row_id,archive_parent_id,archive_subagent_role,archive_auxiliary_kind,archive_title ON conversation
		WHEN OLD.record_kind='message' AND OLD.archive_state IN ('available','legacy_missing') AND (NEW.record_kind,NEW.archive_state,NEW.dataset_id,NEW.agent_id,NEW.user_id,NEW.session_id,NEW.kind,NEW.event_at,NEW.message_row_id,NEW.archive_parent_id,NEW.archive_subagent_role,NEW.archive_auxiliary_kind,NEW.archive_title) IS NOT (OLD.record_kind,OLD.archive_state,OLD.dataset_id,OLD.agent_id,OLD.user_id,OLD.session_id,OLD.kind,OLD.event_at,OLD.message_row_id,OLD.archive_parent_id,OLD.archive_subagent_role,OLD.archive_auxiliary_kind,OLD.archive_title) AND EXISTS(SELECT 1 FROM conversation WHERE record_kind='archive_session' AND dataset_id=memlane_catalog_identity(OLD.dataset_id)
	AND agent_id=OLD.agent_id AND user_id=OLD.user_id AND session_id=OLD.session_id) BEGIN DELETE FROM conversation WHERE record_kind='archive_session' AND dataset_id=memlane_catalog_identity(OLD.dataset_id)
	AND agent_id=OLD.agent_id AND user_id=OLD.user_id AND session_id=OLD.session_id;
INSERT INTO conversation(message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,
	started_at,last_activity_at,sort_ts_desc_key,archive_message_count,msg_count,tool_calls,
	parent_session_id,subagent_role,archive_min_auxiliary_kind,archive_max_auxiliary_kind,archive_auxiliary_kind,
	archive_title_priority,archive_title_event_at,archive_title_row_id,archive_title)
	SELECT (SELECT min(0,coalesce(min(message_row_id),0)) FROM conversation) - row_number() OVER (), 'archive_session',
		dataset,agent_id,user_id,session_id,min(event_at),max(event_at),
		coalesce(-CAST(unixepoch(max(event_at),'subsec')*1000000000 AS INTEGER),0),
		count(*),sum(qa),sum(trace),max(archive_parent_id),max(archive_subagent_role),
		min(archive_auxiliary_kind),max(archive_auxiliary_kind),
		CASE WHEN min(archive_auxiliary_kind)=max(archive_auxiliary_kind) THEN min(archive_auxiliary_kind) ELSE '' END,
		min(priority),max(CASE WHEN rank=1 AND priority<2 THEN event_at ELSE '' END),
		coalesce(max(CASE WHEN rank=1 AND priority<2 THEN message_row_id END),0),
		max(CASE WHEN rank=1 AND priority<2 THEN archive_title ELSE '' END)
	FROM (
		SELECT candidates.*,row_number() OVER (
			PARTITION BY dataset,agent_id,user_id,session_id ORDER BY priority,event_at,message_row_id
		) AS rank
		FROM (
			SELECT memlane_catalog_identity(m.dataset_id) AS dataset,m.agent_id,m.user_id,m.session_id,m.event_at,
				m.message_row_id,m.archive_parent_id,m.archive_subagent_role,m.archive_auxiliary_kind,m.archive_title,
				(m.kind='capture_qa' AND m.archive_state='available') AS qa,
				(m.kind='capture_trace' AND m.archive_state='available') AS trace,
				CASE WHEN m.kind='capture_qa' AND m.archive_state='available' AND m.archive_title<>''
					THEN (m.archive_auxiliary_kind<>'') ELSE 2 END AS priority
			FROM conversation m WHERE m.record_kind='message' AND m.archive_state IN ('available','legacy_missing') AND m.session_id=OLD.session_id AND m.agent_id=OLD.agent_id
	AND m.user_id=OLD.user_id AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(OLD.dataset_id)
		) candidates
	) ranked GROUP BY dataset,agent_id,user_id,session_id; END;

CREATE VIEW discovered_workspaces AS
SELECT operation_id AS workspace_path, op_status AS status, agent_id, reason AS last_source,
       created_at AS first_seen_at, updated_at AS last_seen_at, payload_json
FROM operations WHERE kind='discovered_workspace';

DROP VIEW IF EXISTS file_read_index;
CREATE VIEW file_read_index AS
SELECT
 project_id,
 dataset_id,
 session_id,
 agent_id,
 user_id,
 source_message_row_id AS archive_id,
 message_id,
 tool_name,
 file_rel_path AS rel_path,
 event_at
FROM conversation
WHERE record_kind='file_read';

PRAGMA user_version = 27;
