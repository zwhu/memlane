package legacymigrate

import (
	"context"
	"database/sql"
	"fmt"
)

const fileReadColumns = `
 file_rel_path TEXT NOT NULL DEFAULT '',
 source_message_row_id INTEGER NOT NULL DEFAULT 0,
`

const fileReadConstraint = `
 CHECK(record_kind<>'file_read' OR (
   dataset_id<>'' AND project_id<>'' AND session_id<>''
   AND file_rel_path<>'' AND source_message_row_id>0
   AND archive_state='' AND id='' AND capture_key=''
   AND payload_json='{}' AND status='' AND receipt_status=''
   AND delivery_purpose='' AND extract_target=''
 )),
`

const fileReadIndexes = `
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
`

const fileReadIndexView = `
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
`

func migrateFileReadIndex(ctx context.Context, tx *sql.Tx) error {
	cols, err := storedMigrationColumns(ctx, tx, "conversation", "")
	if err != nil {
		return err
	}
	const ddl = conversationTableStart + conversationKinds + ",'archive_session','file_read'" +
		conversationColumns + archiveSessionColumns + sessionSchedulerConversationColumns + fileReadColumns +
		conversationFilterOwner + "registry(project_identity) ON DELETE CASCADE," +
		archiveSessionConstraint + fileReadConstraint + conversationConstraints
	return execSQL(ctx, tx, `
		DROP VIEW IF EXISTS file_read_index;
		DROP VIEW IF EXISTS capture_work_messages;
		DROP VIEW IF EXISTS capture_messages;
		ALTER TABLE conversation RENAME TO conversation_before_file_reads;`+ddl+`
		INSERT INTO conversation(`+cols+`) SELECT `+cols+` FROM conversation_before_file_reads;
		DROP TABLE conversation_before_file_reads;`+
		registryConversationIndexes+archiveSessionIndexes+fileReadIndexes+
		captureConversationViewsV26+fileReadIndexView+archiveSummaryTriggers())
}

func migrateRetireFileReads(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `
		DROP VIEW IF EXISTS file_read_index;
		DELETE FROM conversation WHERE record_kind = 'file_read';
		DROP INDEX IF EXISTS idx_file_read_identity;
		DROP INDEX IF EXISTS idx_file_read_by_path;
		DROP INDEX IF EXISTS idx_file_read_by_session;
		DROP INDEX IF EXISTS idx_file_read_by_message;
	`); err != nil {
		return fmt.Errorf("retire file reads: %w", err)
	}
	return nil
}
