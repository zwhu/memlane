package domain

import (
	"context"
	"database/sql"
)

const archiveSessionColumns = `
 msg_count INTEGER NOT NULL DEFAULT 0 CHECK(msg_count>=0),
 tool_calls INTEGER NOT NULL DEFAULT 0 CHECK(tool_calls>=0),
 archive_message_count INTEGER NOT NULL DEFAULT 0 CHECK(archive_message_count>=0),
 archive_title_row_id INTEGER NOT NULL DEFAULT 0,
 archive_title_event_at TEXT NOT NULL DEFAULT '',
 archive_title_priority INTEGER NOT NULL DEFAULT 2 CHECK(archive_title_priority IN (0,1,2)),
 archive_min_auxiliary_kind TEXT NOT NULL DEFAULT '',
 archive_max_auxiliary_kind TEXT NOT NULL DEFAULT '',
`

const archiveSessionIndexes = `
CREATE UNIQUE INDEX idx_archive_session_identity ON conversation(dataset_id,agent_id,user_id,session_id)
 WHERE record_kind='archive_session';
CREATE INDEX idx_archive_session_page ON conversation(dataset_id,sort_ts_desc_key,user_id,agent_id,session_id)
 WHERE record_kind='archive_session';
CREATE INDEX idx_archive_session_parent ON conversation(dataset_id,agent_id,user_id,parent_session_id,sort_ts_desc_key,session_id)
 WHERE record_kind='archive_session';
CREATE INDEX idx_capture_messages_deleted_session ON conversation(session_id,dataset_id)
 WHERE record_kind='message' AND archive_state='deleted';
`

const archiveSessionConstraint = `
 CHECK(record_kind<>'archive_session' OR
   (archive_state='' AND id='' AND capture_key='' AND payload_json='{}' AND status=''
    AND receipt_status='' AND delivery_purpose='' AND extract_target='')),
`

// The v23 record_kind CHECK is part of the physical table. Replace it in the
// migration transaction, keeping every row's original INTEGER PRIMARY KEY.
func migrateArchiveSessions(ctx context.Context, tx *sql.Tx) error {
	const ddl = conversationTableStart + conversationKinds + ",'archive_session'" + conversationColumns + archiveSessionColumns +
		conversationFilterOwner + "registry(project_identity) ON DELETE CASCADE," + archiveSessionConstraint + conversationConstraints
	if err := execSQL(ctx, tx, `
		DROP VIEW capture_work_messages;
		DROP VIEW capture_messages;
		ALTER TABLE conversation RENAME TO conversation_before_archive_sessions;`+ddl+`
		INSERT INTO conversation(`+registryConversationColumns+`) SELECT `+registryConversationColumns+` FROM conversation_before_archive_sessions;
		DROP TABLE conversation_before_archive_sessions;`+registryConversationIndexes+archiveSessionIndexes+captureConversationViews); err != nil {
		return err
	}
	return installArchiveSessionSummaries(ctx, tx)
}
