package legacymigrate

import (
	"context"
	"database/sql"
	"fmt"
)

const captureReceiptFields = `
 receipt_status TEXT NOT NULL DEFAULT '' CHECK(receipt_status IN ('','pending','saved')),
 receipt_updated_at TEXT NOT NULL DEFAULT '', document_id TEXT NOT NULL DEFAULT '',
`

const captureExtractionFields = `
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
`

const captureMessagesDDL = `
CREATE TABLE IF NOT EXISTS capture_messages (
 message_row_id INTEGER PRIMARY KEY,
 id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL,
 agent_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL, message_id TEXT NOT NULL,
 capture_key TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '', payload_sha256 TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL, payload_json TEXT NOT NULL DEFAULT '{}', entry_id TEXT DEFAULT '', baseline_count INTEGER,
` + captureReceiptFields + `
 status TEXT NOT NULL DEFAULT '' CHECK(status IN ('','pending','processing','succeeded','failed','unconfirmed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
` + captureExtractionFields + `
 CHECK (capture_key<>'' OR id<>''),
 CHECK (receipt_status<>'saved' OR capture_phase='saved')
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_capture_messages_key ON capture_messages(capture_key) WHERE capture_key<>'';
CREATE UNIQUE INDEX IF NOT EXISTS idx_capture_messages_task ON capture_messages(id) WHERE id<>'';
CREATE INDEX IF NOT EXISTS idx_capture_messages_aliases ON capture_messages(legacy_task_aliases) WHERE legacy_task_aliases<>'[]';
CREATE INDEX IF NOT EXISTS idx_capture_messages_claim ON capture_messages(status,created_at);
CREATE INDEX IF NOT EXISTS idx_capture_messages_project_status ON capture_messages(project_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_messages_dataset_session_agent ON capture_messages(dataset_id,session_id,updated_at DESC,agent_id);
CREATE INDEX IF NOT EXISTS idx_capture_messages_extract_ready ON capture_messages(extract_target,extract_work_phase,extract_ready_at);
CREATE INDEX IF NOT EXISTS idx_capture_messages_batch ON capture_messages(extract_batch_id,extract_attempt_id) WHERE extract_batch_id<>'';
`

func migrateCaptureMessages(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `
INSERT INTO capture_messages
 (id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,user_id,payload_sha256,kind,payload_json,
  entry_id,baseline_count,receipt_status,receipt_updated_at,status,last_error,last_error_at,attempts,created_at,
  updated_at,capture_phase,capture_phase_at,extract_work_phase,legacy_task_aliases)
SELECT COALESCE(i.id,''),COALESCE(i.project_id,''),r.dataset_id,COALESCE(i.agent_id,''),r.session_id,r.message_id,
 r.capture_key,r.user_id,r.payload_sha256,r.entry_type,COALESCE(i.payload_json,'{}'),r.entry_id,r.baseline_count,
 r.status,r.updated_at,COALESCE(i.status,''),COALESCE(i.last_error,''),COALESCE(i.last_error_at,''),COALESCE(i.attempts,0),
 COALESCE(i.created_at,r.updated_at),COALESCE(i.updated_at,r.updated_at),
 CASE WHEN r.status='saved' THEN 'saved' WHEN i.status='processing' THEN 'claimed'
      WHEN i.status IN ('pending','failed','cancelled_project_removed') THEN i.status ELSE 'historical_unknown' END,
 CASE WHEN r.status='saved' THEN r.updated_at ELSE COALESCE(i.updated_at,r.updated_at) END,
 'historical_unknown',
 COALESCE((SELECT json_group_array(json_object('id',a.id,'agent_id',a.agent_id)) FROM capture_inbox a
           WHERE a.capture_key=r.capture_key AND a.id<>i.id),'[]')
FROM capture_receipts r
LEFT JOIN capture_inbox i ON i.id=(SELECT p.id FROM capture_inbox p WHERE p.capture_key=r.capture_key
 ORDER BY (p.status='succeeded' AND p.attempts=0),p.created_at,p.id LIMIT 1);

INSERT INTO capture_messages
 (id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,
  attempts,created_at,updated_at,capture_phase,capture_phase_at)
SELECT i.id,i.project_id,i.dataset_id,i.agent_id,i.session_id,i.message_id,i.capture_key,i.kind,i.payload_json,i.status,i.last_error,
 i.last_error_at,i.attempts,i.created_at,i.updated_at,
 CASE i.status WHEN 'processing' THEN 'claimed' WHEN 'succeeded' THEN 'historical_unknown' ELSE i.status END,i.updated_at
FROM capture_inbox i
WHERE NOT EXISTS(SELECT 1 FROM capture_receipts r WHERE r.capture_key=i.capture_key);

WITH anchors AS (
 SELECT f.*, (SELECT m.rowid FROM capture_messages m WHERE m.dataset_id=f.dataset_id AND m.session_id=f.session_id
  AND (m.project_id=f.project_id OR m.project_id='') AND (m.receipt_status='saved' OR m.status<>'')
  ORDER BY (m.kind='capture_qa') DESC,m.updated_at DESC,m.rowid DESC LIMIT 1) AS message_row
 FROM session_flush_jobs f WHERE f.status IN ('pending','processing','failed')
)
UPDATE capture_messages AS m SET
 project_id=CASE WHEN m.project_id='' THEN a.project_id ELSE m.project_id END,
 extract_target='session_end', extract_batch_id=a.id, extract_attempt_id=CASE WHEN a.status='processing' THEN 'legacy:'||a.id ELSE '' END, extract_attempts=a.attempts,
 extract_work_phase=CASE a.status WHEN 'processing' THEN 'claimed' WHEN 'failed' THEN 'failed'
                    ELSE CASE WHEN a.ready_at='' THEN 'queued' ELSE 'debouncing' END END,
 extract_work_phase_at=a.updated_at,extract_result_unknown=(a.status='processing'),
 extract_ready_at=a.ready_at,extract_first_queued_at=COALESCE(NULLIF(a.first_queued_at,''),a.created_at),
 extract_error=a.last_error,extract_error_at=a.last_error_at
FROM anchors a WHERE a.message_row=m.rowid;
`); err != nil {
		return fmt.Errorf("merge capture records: %w", err)
	}
	var orphaned int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_flush_jobs f
		WHERE f.status IN ('pending','processing','failed')
		AND EXISTS(SELECT 1 FROM projects p WHERE p.id=f.project_id)
		AND NOT EXISTS(SELECT 1 FROM capture_messages m WHERE m.extract_batch_id=f.id)`).Scan(&orphaned); err != nil {
		return err
	}
	if orphaned != 0 {
		return fmt.Errorf("cannot migrate %d active legacy extraction jobs without retained messages", orphaned)
	}
	return execSQL(ctx, tx, `DROP TABLE capture_inbox; DROP TABLE capture_receipts; DROP TABLE session_flush_jobs;`)
}

func migrateCaptureArchive(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
ALTER TABLE capture_messages ADD COLUMN archive_state TEXT NOT NULL DEFAULT '' CHECK(archive_state IN ('','available','legacy_missing','deleted'));
ALTER TABLE capture_messages ADD COLUMN archive_manual_requested_at TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN archive_cleanup_state TEXT NOT NULL DEFAULT '' CHECK(archive_cleanup_state IN ('','pending','needs_review','complete'));
ALTER TABLE capture_messages ADD COLUMN archive_parent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN archive_subagent_role TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN archive_title TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN archived_at TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN event_at TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN delivery_purpose TEXT NOT NULL DEFAULT '' CHECK(delivery_purpose IN ('','qa','tool_evidence','archive_only'));
ALTER TABLE capture_messages ADD COLUMN delivery_policy_version TEXT NOT NULL DEFAULT '';
UPDATE capture_messages SET
 archive_state=CASE WHEN CASE WHEN json_valid(payload_json) THEN json_type(payload_json,'$.content') END='object' THEN 'available' ELSE 'legacy_missing' END,
 archive_title=CASE WHEN kind='capture_qa' AND json_valid(payload_json)
  THEN substr(COALESCE(json_extract(payload_json,'$.content.question'),''),1,160) ELSE '' END,
 archive_parent_id=COALESCE((SELECT r.parent_session_id FROM conversation r WHERE r.record_kind='relation' AND r.dataset_id=capture_messages.dataset_id AND r.session_id=capture_messages.session_id),''),
 archive_subagent_role=COALESCE((SELECT r.subagent_role FROM conversation r WHERE r.record_kind='relation' AND r.dataset_id=capture_messages.dataset_id AND r.session_id=capture_messages.session_id),''),
 archived_at=created_at,event_at=created_at
WHERE kind IN ('capture_qa','capture_trace') AND agent_id<>'' AND project_id<>'' AND user_id<>'';
CREATE INDEX idx_capture_messages_archive ON capture_messages(dataset_id,session_id,agent_id,user_id,kind,event_at,message_row_id)
 WHERE archive_state IN ('available','legacy_missing');
CREATE INDEX idx_capture_archive_cleanup ON capture_messages(updated_at,message_row_id)
 WHERE archive_state='deleted' AND archive_cleanup_state='pending';
`)
}
