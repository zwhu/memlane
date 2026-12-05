package legacymigrate

import (
	"context"
	"database/sql"
	"encoding/json"
)

const captureInboxV5IndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_capture_inbox_capture_key ON capture_inbox(capture_key);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_dataset_session_status ON capture_inbox(dataset_id,session_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_dataset_session_agent ON capture_inbox(dataset_id,session_id,updated_at DESC,agent_id);
`

const sessionFlushDDL = `
CREATE TABLE IF NOT EXISTS session_flush_jobs (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, session_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, rerun_requested INTEGER NOT NULL DEFAULT 0,
 ready_at TEXT NOT NULL DEFAULT '', first_queued_at TEXT NOT NULL DEFAULT '', pending_qa_count INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 UNIQUE(dataset_id,session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_status_updated ON session_flush_jobs(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_project_status ON session_flush_jobs(project_id,status);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_claim ON session_flush_jobs(status,created_at);
`

const captureDDL = `
CREATE TABLE IF NOT EXISTS capture_receipts (
 capture_key TEXT PRIMARY KEY, user_id TEXT NOT NULL, dataset_id TEXT NOT NULL, session_id TEXT NOT NULL,
 message_id TEXT NOT NULL, payload_sha256 TEXT NOT NULL, entry_type TEXT NOT NULL, entry_id TEXT DEFAULT '',
 baseline_count INTEGER, status TEXT NOT NULL CHECK(status IN ('pending','saved')), updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_receipts_status_updated ON capture_receipts(status,updated_at);
CREATE TABLE IF NOT EXISTS capture_inbox (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, agent_id TEXT NOT NULL, session_id TEXT NOT NULL,
 message_id TEXT NOT NULL, capture_key TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, payload_json TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')), last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_status_updated ON capture_inbox(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_project_status ON capture_inbox(project_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_claim ON capture_inbox(status,created_at);
` + captureInboxV5IndexesDDL + sessionFlushDDL

type CaptureReceipt struct {
	CaptureKey, UserID, DatasetID, SessionID, MessageID, PayloadSHA256, EntryType, EntryID string
	BaselineCount                                                                          *int
	Status, UpdatedAt                                                                      string
}

type CaptureInboxItem struct {
	ID, ProjectID, DatasetID, AgentID, SessionID, MessageID, CaptureKey, Kind, PayloadJSON string
	Status, LastError, LastErrorAt                                                         string
	Attempts                                                                               int
	CreatedAt, UpdatedAt                                                                   string
}

type CaptureArchiveInput struct {
	EventAt, Title, DeliveryPurpose, PolicyVersion      string
	ParentSessionID, SubagentRole, AuxiliaryKind        string
	AuxiliaryTurnID, StopHash, AnswerHash, QuestionHash string
	ExplicitManual                                      bool
}

const inboxColumns = "id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,attempts,created_at,updated_at"

func recordCaptureArchiveTx(ctx context.Context, tx *sql.Tx, id, now string, archive CaptureArchiveInput) (string, error) {
	var manualRequestedAt string
	if archive.ExplicitManual && archive.DeliveryPurpose != "archive_only" {
		manualRequestedAt = now
	}
	var archiveID string
	err := tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages SET archive_state='available',archived_at=?,event_at=?,archive_title=?,archive_parent_id=?,archive_subagent_role=?,archive_auxiliary_kind=?,auxiliary_turn_id=?,auxiliary_stop_hash=?,auxiliary_answer_hash=?,auxiliary_question_hash=?,
		delivery_purpose=?,delivery_policy_version=?,archive_manual_requested_at=?,
		status=CASE WHEN ?='archive_only' THEN 'succeeded' ELSE status END,
		capture_phase=CASE WHEN ?='archive_only' THEN 'historical_unknown' ELSE capture_phase END,
		extract_work_phase=CASE WHEN ?='archive_only' THEN 'not_required' ELSE extract_work_phase END WHERE capture_messages.record_kind='message' AND id=? AND id<>'' RETURNING CAST(message_row_id AS TEXT)`,
		now, defaultText(archive.EventAt, now), archive.Title, archive.ParentSessionID, archive.SubagentRole, archive.AuxiliaryKind, archive.AuxiliaryTurnID, archive.StopHash, archive.AnswerHash, archive.QuestionHash, archive.DeliveryPurpose, archive.PolicyVersion, manualRequestedAt,
		archive.DeliveryPurpose, archive.DeliveryPurpose, archive.DeliveryPurpose, id).Scan(&archiveID)
	return archiveID, rowError(err)
}

func initialCapturePhases(item CaptureInboxItem, status string) (phase, extractPhase string) {
	phase = status
	if phase == "processing" {
		phase = "claimed"
	}
	extractPhase = "awaiting_capture"
	var payload struct {
		ExtractMode string `json:"extract_mode"`
	}
	if json.Unmarshal([]byte(item.PayloadJSON), &payload) == nil && item.Kind == "capture_trace" && (payload.ExtractMode == "" || payload.ExtractMode == "default") {
		extractPhase = "not_required"
	}
	return
}

func insertNewCaptureTx(ctx context.Context, tx *sql.Tx, r CaptureReceipt, item CaptureInboxItem, status string, attempts int, now string) (CaptureReceipt, CaptureInboxItem, error) {
	capturePhase, extractPhase := initialCapturePhases(item, status)
	r.Status, r.EntryID, r.UpdatedAt = "pending", "", now
	item.Status, item.Attempts, item.CreatedAt, item.UpdatedAt = status, attempts, defaultText(item.CreatedAt, now), now
	err := execSQL(ctx, tx, `INSERT INTO conversation (`+inboxColumns+`,
	 user_id,payload_sha256,baseline_count,receipt_status,receipt_updated_at,
	 capture_phase,capture_phase_at,extract_work_phase,extract_work_phase_at)
	 VALUES(?,?,?,?,?,?,?,?,?,?,'','',?,?,?,?,?,?,'pending',?,?,?,?,?)`,
		item.ID, item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.CaptureKey,
		item.Kind, item.PayloadJSON, item.Status, item.Attempts, item.CreatedAt, item.UpdatedAt, r.UserID, r.PayloadSHA256,
		r.BaselineCount, now, capturePhase, now, extractPhase, now)
	return r, item, insertError(err)
}
