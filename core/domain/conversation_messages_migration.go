package domain

import (
	"context"
	"database/sql"
)

const conversationTableStart = `
CREATE TABLE IF NOT EXISTS conversation (
 message_row_id INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL DEFAULT 'message' CHECK(record_kind IN (`
const conversationKinds = `'message','session','binding','relation','removed_owner','removed_binding','filter'`
const conversationColumns = `)),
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
`
const conversationFilterOwner = `
 filter_owner TEXT GENERATED ALWAYS AS (CASE WHEN record_kind='filter' THEN project_id END) VIRTUAL
    REFERENCES `
const conversationConstraints = `
 CHECK(record_kind <> 'binding' OR binding_updated_at IS NOT NULL),
 CHECK(record_kind <> 'removed_binding' OR (dataset_id<>'' AND session_id<>'' AND session_key IS NOT NULL AND session_key<>'')),
 CHECK (record_kind<>'message' OR capture_key<>'' OR id<>''),
 CHECK (receipt_status<>'saved' OR capture_phase='saved')
);
`

const conversationUnifiedDDL = conversationTableStart + conversationKinds + conversationColumns + conversationFilterOwner + "projects(id) ON DELETE CASCADE," + conversationConstraints

const conversationUnifiedIndexes = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_capture_messages_task ON conversation(id) WHERE id<>'';
CREATE UNIQUE INDEX IF NOT EXISTS idx_capture_messages_key ON conversation(capture_key) WHERE capture_key<>'';
CREATE INDEX IF NOT EXISTS idx_capture_messages_aliases ON conversation(legacy_task_aliases) WHERE legacy_task_aliases<>'[]';
CREATE INDEX IF NOT EXISTS idx_capture_messages_claim ON conversation(status,created_at) WHERE record_kind='message';
CREATE INDEX IF NOT EXISTS idx_capture_messages_project_status ON conversation(project_id,status) WHERE record_kind='message';
CREATE INDEX IF NOT EXISTS idx_capture_messages_dataset_session_agent ON conversation(dataset_id,session_id,updated_at DESC,agent_id,record_kind) WHERE record_kind='message';
CREATE INDEX IF NOT EXISTS idx_capture_messages_extract_ready ON conversation(extract_target,extract_work_phase,extract_ready_at) WHERE record_kind='message';
CREATE INDEX IF NOT EXISTS idx_capture_messages_batch ON conversation(extract_batch_id,extract_attempt_id) WHERE extract_batch_id<>'';
CREATE INDEX IF NOT EXISTS idx_capture_messages_archive ON conversation(dataset_id,session_id,agent_id,user_id,kind,event_at,message_row_id)
 WHERE archive_state IN ('available','legacy_missing');
CREATE INDEX IF NOT EXISTS idx_capture_archive_cleanup ON conversation(updated_at,message_row_id)
 WHERE archive_state='deleted' AND archive_cleanup_state='pending';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_session_identity ON conversation(dataset_id,user_id,session_id) WHERE record_kind='session';
CREATE INDEX IF NOT EXISTS idx_conversation_session_page ON conversation(dataset_id,sort_ts_desc_key,user_id,session_id) WHERE record_kind='session';
CREATE INDEX IF NOT EXISTS idx_conversation_session_lookup ON conversation(dataset_id,session_id,sort_ts_desc_key,user_id,agent_id,record_kind) WHERE record_kind='session';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_binding_identity ON conversation(session_key) WHERE record_kind='binding';
CREATE INDEX IF NOT EXISTS idx_conversation_binding_project ON conversation(project_id,session_key) WHERE record_kind='binding';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_relation_identity ON conversation(dataset_id,session_id) WHERE record_kind='relation';
CREATE INDEX IF NOT EXISTS idx_conversation_relation_parent ON conversation(dataset_id,parent_session_id) WHERE record_kind='relation';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_removed_owner_identity ON conversation(dataset_id,session_id) WHERE record_kind='removed_owner';
CREATE INDEX IF NOT EXISTS idx_conversation_removed_owner_session ON conversation(session_id,dataset_id) WHERE record_kind='removed_owner';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_removed_binding_identity
 ON conversation(dataset_id,session_key,session_id) WHERE record_kind='removed_binding';
CREATE INDEX IF NOT EXISTS idx_conversation_removed_binding_session
 ON conversation(session_id,dataset_id) WHERE record_kind='removed_binding';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_filter_id ON conversation(filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_project_time ON conversation(project_id,occurred_at DESC,filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_time ON conversation(occurred_at DESC,filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_owner ON conversation(filter_owner) WHERE filter_owner IS NOT NULL;
`

const captureConversationLeadingColumns = `message_row_id,id,project_id,dataset_id,agent_id,session_id,
message_id,capture_key,user_id,payload_sha256,kind,payload_json,
entry_id,baseline_count,receipt_status,receipt_updated_at,document_id,status,
last_error,last_error_at,attempts,created_at,updated_at,capture_phase,
capture_phase_at,extract_work_phase`
const captureConversationTrailingColumns = `extract_work_phase_at,extract_result_unknown,extract_failed_phase,extract_error,extract_error_at,extract_checked_at,
extract_batch_id,extract_attempt_id,extract_attempts,extract_ready_at,extract_first_queued_at,extract_claimed_at,
extract_request_started_at,extract_dispatched_at,extract_engine_waiting_at,extract_engine_started_at,extract_engine_result_at,extract_engine_run_id,
session_end_phase,extract_target,legacy_task_aliases,archive_state,archive_manual_requested_at,archive_cleanup_state,
archive_parent_id,archive_subagent_role,archive_title,archived_at,event_at,delivery_purpose,
delivery_policy_version,archive_auxiliary_kind,auxiliary_turn_id,auxiliary_stop_hash,auxiliary_answer_hash,auxiliary_question_hash,
extract_reminder_ignored_at,extract_reminder_ignored_fingerprint`

// Keep the original projected column order and SQL read semantics. All
// mutations target conversation explicitly and only messages reach the queue.
const captureConversationViews = `
CREATE VIEW IF NOT EXISTS capture_messages AS
 SELECT ` + captureConversationLeadingColumns + `,extract_phase,` + captureConversationTrailingColumns + ` FROM conversation WHERE record_kind='message';
CREATE VIEW IF NOT EXISTS capture_work_messages AS SELECT * FROM capture_messages WHERE ` + captureWorkAllowed + `;
`

const previousConversationColumns = `record_kind,dataset_id,user_id,session_id,agent_id,status,
 started_at,last_activity_at,sort_ts_desc_key,parent_session_id,root_session_id,subagent_role,nesting_depth,
 is_top_level,child_count,session_key,project_id,binding_updated_at,updated_at,removed_at,filter_id,
 host_kind,tool_name,rule,category,source,reason,next_action,occurred_at`

func migrateConversationMessages(ctx context.Context, tx *sql.Tx) error {
	// Copy messages first with explicit archive IDs. The other conversation
	// rows are allocated afterward and remain invisible to archive pagination.
	return execSQL(ctx, tx, `
		DROP VIEW IF EXISTS capture_work_messages;
		ALTER TABLE conversation RENAME TO conversation_before_messages;
	`+conversationUnifiedDDL+`
		INSERT INTO conversation (`+captureConversationLeadingColumns+`,`+captureConversationTrailingColumns+`)
		SELECT `+captureConversationLeadingColumns+`,`+captureConversationTrailingColumns+` FROM capture_messages;
		INSERT INTO conversation (`+previousConversationColumns+`)
		SELECT `+previousConversationColumns+` FROM conversation_before_messages;
		DROP TABLE capture_messages;
		DROP TABLE conversation_before_messages;
	`+conversationUnifiedIndexes+captureConversationViews)
}
