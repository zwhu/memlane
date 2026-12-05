-- Frozen v27/v28 derived file-read objects for migration tests.
CREATE UNIQUE INDEX idx_file_read_identity ON conversation(dataset_id,source_message_row_id,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_path ON conversation(dataset_id,file_rel_path,event_at DESC,session_id)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_session ON conversation(dataset_id,session_id,event_at DESC,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_message ON conversation(source_message_row_id)
 WHERE record_kind='file_read';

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
