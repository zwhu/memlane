package legacymigrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type legacyAuxiliaryRecord struct {
	CaptureKey, ProjectID, DatasetID, AgentID, UserID, SessionID, TurnID, MessageID                               string
	Kind, Status, CreatedAt, ArchiveID, PayloadJSON, PayloadHash, ReceiptHash, StopHash, AnswerHash, QuestionHash string
}

func migrateAuxiliaryArchiveSchema(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
DROP VIEW IF EXISTS capture_work_messages;
DROP VIEW IF EXISTS held_historical_sessions;
ALTER TABLE capture_messages ADD COLUMN archive_auxiliary_kind TEXT NOT NULL DEFAULT ''
 CHECK(archive_auxiliary_kind IN ('','codex_title','codex_summary'));
ALTER TABLE capture_messages ADD COLUMN auxiliary_turn_id TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN auxiliary_stop_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN auxiliary_answer_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_messages ADD COLUMN auxiliary_question_hash TEXT NOT NULL DEFAULT '';
CREATE VIEW capture_work_messages AS SELECT * FROM capture_messages WHERE `+captureWorkAllowed+`;
`)
}

func migrateAuxiliaryArchiveRows(ctx context.Context, tx *sql.Tx) error {
	var legacy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='capture_candidates')`).Scan(&legacy); err != nil || !legacy {
		return err
	}
	legacyRows, err := queryList(ctx, tx, func(row scanner) (legacyAuxiliaryRecord, error) {
		var c legacyAuxiliaryRecord
		err := row.Scan(&c.CaptureKey, &c.ProjectID, &c.DatasetID, &c.AgentID, &c.UserID, &c.SessionID, &c.TurnID, &c.MessageID,
			&c.Kind, &c.Status, &c.CreatedAt, &c.ArchiveID, &c.PayloadJSON, &c.PayloadHash, &c.ReceiptHash, &c.StopHash, &c.AnswerHash, &c.QuestionHash)
		return c, err
	}, `SELECT capture_key,project_id,dataset_id,agent_id,user_id,session_id,turn_id,message_id,rule_id,status,created_at,
		archive_id,payload_json,payload_hash,receipt_hash,stop_hash,answer_hash,question_hash FROM capture_candidates`)
	if err != nil {
		return err
	}
	for _, c := range legacyRows {
		if err := migrateAuxiliaryRecord(ctx, tx, c); err != nil {
			return fmt.Errorf("migrate auxiliary session %s: %w", c.SessionID, err)
		}
	}
	return execSQL(ctx, tx, `DROP TABLE capture_candidates`)
}

func migrateAuxiliaryRecord(ctx context.Context, tx *sql.Tx, c legacyAuxiliaryRecord) error {
	scope := CaptureArchiveScope{DatasetID: c.DatasetID, SessionID: c.SessionID, AgentID: c.AgentID, UserID: c.UserID}
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages WHERE `+captureArchiveScopeSQL+`
		AND archive_state='deleted')`, scope.args()...).Scan(&deleted); err != nil {
		return err
	}
	if deleted || c.Status == "cleared" {
		return migrateAuxiliaryTombstone(ctx, tx, c)
	}
	body := c.PayloadJSON
	if c.ArchiveID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM capture_messages WHERE capture_key=? AND message_row_id=? AND `+
			captureArchiveScopeSQL+` AND project_id=? AND message_id=? AND kind='capture_qa'`,
			c.CaptureKey, c.ArchiveID, c.DatasetID, c.SessionID, c.AgentID, c.UserID, c.ProjectID, c.MessageID).Scan(&body); err != nil {
			return rowError(err)
		}
	}
	if c.Status == "pending" && (body != c.PayloadJSON || auxiliaryArchiveDigest(body) != c.PayloadHash) {
		return ErrConflict
	}
	var payload struct {
		Content struct{ Question, Answer, Time string }
	}
	if json.Unmarshal([]byte(body), &payload) != nil || payload.Content.Question == "" || payload.Content.Answer == "" ||
		auxiliaryArchiveDigest(payload.Content.Question) != c.QuestionHash || auxiliaryArchiveDigest(payload.Content.Answer) != c.AnswerHash {
		return ErrConflict
	}

	title := []rune(strings.TrimSpace(payload.Content.Question))
	if c.ArchiveID != "" {
		// An explicit restore already granted its original delivery policy.
		// A pending historical row keeps its evidence and becomes archive-only.
		pending := c.Status == "pending"
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET archive_auxiliary_kind=?,auxiliary_turn_id=?,
			auxiliary_stop_hash=?,auxiliary_answer_hash=?,auxiliary_question_hash=?,
			archive_state='available',
			delivery_purpose=CASE WHEN ? THEN 'archive_only' ELSE delivery_purpose END
			WHERE record_kind='message' AND capture_key=? AND message_row_id=? AND archive_state=CASE WHEN ? THEN '' ELSE 'available' END`,
			c.Kind, c.TurnID, c.StopHash, c.AnswerHash, c.QuestionHash, pending, c.CaptureKey, c.ArchiveID, pending))
	}
	if c.Status != "pending" {
		return ErrConflict
	}
	eventAt := c.CreatedAt
	if event, err := time.Parse(time.RFC3339Nano, payload.Content.Time); err == nil {
		eventAt = FormatUTCMicro(event)
	}
	return insertError(execSQL(ctx, tx, `INSERT INTO conversation(
  id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,user_id,payload_sha256,
  kind,payload_json,status,receipt_status,receipt_updated_at,created_at,updated_at,
  capture_phase,capture_phase_at,extract_work_phase,extract_work_phase_at,
  archive_state,archived_at,event_at,archive_title,delivery_purpose,delivery_policy_version,
  archive_auxiliary_kind,auxiliary_turn_id,auxiliary_stop_hash,auxiliary_answer_hash,auxiliary_question_hash)
  VALUES(?,?,?,?,?,?,?,?,?,'capture_qa',?,'succeeded','pending',?,?,?,
    'historical_unknown',?,'not_required',?,'available',?,?,?,'archive_only','legacy_codex_auxiliary',?,?,?,?,?)`,
		"auxiliary:"+c.CaptureKey, c.ProjectID, c.DatasetID, c.AgentID, c.SessionID, c.MessageID, c.CaptureKey, c.UserID, c.ReceiptHash,
		c.PayloadJSON, c.CreatedAt, c.CreatedAt, c.CreatedAt, c.CreatedAt, c.CreatedAt,
		c.CreatedAt, defaultText(eventAt, c.CreatedAt), string(title[:min(len(title), 160)]), c.Kind, c.TurnID, c.StopHash, c.AnswerHash, c.QuestionHash))
}

func migrateAuxiliaryTombstone(ctx context.Context, tx *sql.Tx, c legacyAuxiliaryRecord) error {
	// A cleared candidate without an archive leaves only its turn-level
	// replay identity. It does not create a session-wide deletion.
	if c.ArchiveID != "" && c.PayloadJSON != "" && auxiliaryArchiveDigest(c.PayloadJSON) != c.PayloadHash {
		return ErrConflict
	}
	res, err := tx.ExecContext(ctx, `UPDATE conversation SET archive_auxiliary_kind=?,auxiliary_turn_id=?,
		auxiliary_stop_hash=?,auxiliary_answer_hash=?,auxiliary_question_hash=?,archive_state='deleted',
		archive_cleanup_state=CASE WHEN archive_state='' THEN 'needs_review' ELSE archive_cleanup_state END,payload_json='{}',archive_title=''
		WHERE record_kind='message' AND capture_key=? AND project_id=? AND `+captureArchiveScopeSQL+` AND message_id=? AND kind='capture_qa'
		AND ((archive_state='deleted' AND (?='' OR message_row_id=?)) OR (archive_state='' AND message_row_id=? AND payload_json=?))`,
		c.Kind, c.TurnID, c.StopHash, c.AnswerHash, c.QuestionHash, c.CaptureKey, c.ProjectID, c.DatasetID, c.SessionID, c.AgentID, c.UserID, c.MessageID, c.ArchiveID, c.ArchiveID, c.ArchiveID, c.PayloadJSON)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 0 {
		return err
	}
	if c.ArchiveID != "" {
		return ErrConflict
	}
	return execSQL(ctx, tx, `INSERT INTO conversation(capture_key,project_id,dataset_id,agent_id,user_id,session_id,message_id,kind,
		archive_auxiliary_kind,auxiliary_turn_id,auxiliary_stop_hash,auxiliary_answer_hash,auxiliary_question_hash,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,'capture_qa',?,?,?,?,?,?,?)`, c.CaptureKey, c.ProjectID, c.DatasetID, c.AgentID, c.UserID, c.SessionID, c.MessageID,
		c.Kind, c.TurnID, c.StopHash, c.AnswerHash, c.QuestionHash, c.CreatedAt, c.CreatedAt)
}

func auxiliaryArchiveDigest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

const captureWorkAllowed = `NOT (archive_auxiliary_kind<>'' AND (archive_state<>'available' OR
	(delivery_purpose='archive_only' AND archive_manual_requested_at='')))`
