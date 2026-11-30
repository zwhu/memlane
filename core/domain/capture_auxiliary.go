package domain

import "context"

// Archive-only host bookkeeping cannot be retried or counted as processing work.
const captureWorkAllowed = `NOT (archive_auxiliary_kind<>'' AND (archive_state<>'available' OR
	(delivery_purpose='archive_only' AND archive_manual_requested_at='')))`

type AuxiliaryCaptureReceipt struct {
	CaptureKey, ProjectID, DatasetID, AgentID, UserID, SessionID, TurnID, MessageID    string
	Kind, ArchiveState, ArchiveID, DeliveryPurpose, StopHash, AnswerHash, QuestionHash string
	InboxID, Status                                                                    string
}

func (s *Store) GetAuxiliaryCaptureReceipt(ctx context.Context, key string) (AuxiliaryCaptureReceipt, error) {
	var r AuxiliaryCaptureReceipt
	err := s.db.QueryRowContext(ctx, `SELECT capture_key,project_id,dataset_id,agent_id,user_id,session_id,auxiliary_turn_id,message_id,
		archive_auxiliary_kind,archive_state,CASE WHEN archive_state='available' THEN CAST(message_row_id AS TEXT) ELSE '' END,
		delivery_purpose,auxiliary_stop_hash,auxiliary_answer_hash,auxiliary_question_hash,
		id,CASE WHEN id<>'' THEN status ELSE receipt_status END
		FROM capture_messages WHERE capture_key=? AND archive_auxiliary_kind<>''`, key).Scan(
		&r.CaptureKey, &r.ProjectID, &r.DatasetID, &r.AgentID, &r.UserID, &r.SessionID, &r.TurnID, &r.MessageID, &r.Kind, &r.ArchiveState,
		&r.ArchiveID, &r.DeliveryPurpose, &r.StopHash, &r.AnswerHash, &r.QuestionHash, &r.InboxID, &r.Status)
	return r, rowError(err)
}
