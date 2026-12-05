package domain

import (
	"context"
	"database/sql"
	"encoding/json"
)

type CaptureArchiveScope struct {
	DatasetID, SessionID, AgentID, UserID string
}

const captureArchiveScopeSQL = `memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND agent_id=? AND user_id=?`
const captureArchiveCleanupStateSQL = `SELECT archive_cleanup_state FROM capture_messages
	WHERE ` + captureArchiveScopeSQL + ` AND archive_state='deleted' LIMIT 1`
const captureArchiveHasPayloadSQL = `CASE WHEN json_valid(payload_json)
	THEN COALESCE(json_type(payload_json,'$.content') IN ('object','text'),0) ELSE 0 END`

// A pristine first claim revoked at the dispatch boundary retains pending.
// A terminal cancellation with the original pending capture phase records
// that delivery never started. Older cancellation writers replaced that
// phase, so their terminal rows remain uncertain without other evidence.
const neverDispatchedRevokedTrace = `kind='capture_trace' AND delivery_purpose='archive_only'
	AND capture_phase='pending' AND attempts=1 AND receipt_status<>'saved' AND COALESCE(entry_id,'')=''
	AND extract_result_unknown=0 AND extract_attempts=0 AND last_error=''
	AND extract_work_phase='not_required' AND archive_manual_requested_at=''`

const captureArchiveDispatchSQL = `CASE
	WHEN status IN ('processing','succeeded','cancelled_project_removed') AND (` + neverDispatchedRevokedTrace + `) THEN 'never_dispatched'
	WHEN attempts>0 OR receipt_status='saved' OR COALESCE(entry_id,'')<>''
		OR capture_phase IN ('claimed','saved','failed') OR extract_result_unknown<>0 OR extract_attempts>0
		OR extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started')
		OR status IN ('processing','failed','unconfirmed') THEN 'dispatched'
	WHEN status='cancelled_project_removed' AND capture_phase='pending' THEN 'never_dispatched'
	WHEN archive_state<>'deleted' AND (` + captureArchiveHasPayloadSQL + `)
		AND capture_phase IN ('pending','historical_unknown')
		AND (status IN ('','pending') OR status='succeeded' AND delivery_purpose='archive_only'
			AND archive_manual_requested_at='') THEN 'never_dispatched'
	ELSE 'unknown' END`

const captureArchiveTombstoneSetSQL = `SET archive_state='deleted',archive_cleanup_state=?,updated_at=?,payload_json='{}',archive_title='',
	status=CASE WHEN (` + captureArchiveDispatchSQL + `)='never_dispatched' THEN 'cancelled_project_removed' ELSE 'succeeded' END,
	capture_phase=CASE WHEN (` + captureArchiveDispatchSQL + `)='never_dispatched' THEN 'pending'
		WHEN capture_phase IN ('claimed','saved','failed') THEN capture_phase
		WHEN (` + captureArchiveDispatchSQL + `)='dispatched' THEN 'claimed'
		ELSE 'historical_unknown' END,
	last_error='',last_error_at='',extract_error='',extract_error_at='',
	extract_target='',extract_batch_id='',extract_attempt_id='',
	extract_result_unknown=0,extract_work_phase='not_required',extract_ready_at=''`

func (a CaptureArchiveScope) args() []any {
	return []any{a.DatasetID, a.SessionID, a.AgentID, a.UserID}
}

func (s *Store) CaptureArchiveCleanupState(ctx context.Context, a CaptureArchiveScope) (string, error) {
	var state string
	err := s.db.QueryRowContext(ctx, captureArchiveCleanupStateSQL, a.args()...).Scan(&state)
	return state, rowError(err)
}

// EraseCaptureArchive retains the stable identity as a tombstone. A retry can
// conclude cache cleanup independently of the already hidden local history.
func (s *Store) EraseCaptureArchive(ctx context.Context, a CaptureArchiveScope) (string, error) {
	var cleanup string
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var available, pending, alternativeOwner bool
		if err := tx.QueryRowContext(ctx, `SELECT
			COALESCE(MAX(archive_state IN ('available','legacy_missing')),0),
			COALESCE(MAX(archive_cleanup_state IN ('pending','needs_review') OR archive_state IN ('available','legacy_missing')
			 AND (`+captureArchiveDispatchSQL+`)<>'never_dispatched'),0),
			COALESCE(MAX(archive_cleanup_state='needs_review' OR archive_state IN ('available','legacy_missing')
			 AND CASE (`+captureArchiveDispatchSQL+`)
				WHEN 'never_dispatched' THEN 0
				WHEN 'unknown' THEN 1
				ELSE CASE WHEN (`+captureArchiveHasPayloadSQL+`)
					THEN COALESCE(json_extract(payload_json,'$.engine_user_id'),'')<>'' ELSE 1 END
			 END),0)
			FROM capture_messages WHERE `+captureArchiveScopeSQL, a.args()...).Scan(&available, &pending, &alternativeOwner); err != nil {
			return err
		}
		if !available {
			return rowError(tx.QueryRowContext(ctx, captureArchiveCleanupStateSQL, a.args()...).Scan(&cleanup))
		}
		cleanup = "complete"
		if pending {
			cleanup = "pending"
			ambiguous, err := captureArchiveCleanupAmbiguous(ctx, tx, a)
			if err != nil {
				return err
			}
			if alternativeOwner || ambiguous {
				cleanup = "needs_review"
			}
		}
		// The full subject is about to be hidden in this transaction. Removing
		// its summary once skips per-message repairs during the bulk update.
		if err := execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind='archive_session'
			AND dataset_id=memlane_catalog_identity(?) AND session_id=? AND agent_id=? AND user_id=?`, a.args()...); err != nil {
			return err
		}
		args := append([]any{cleanup, NowUTCMicro()}, a.args()...)
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages `+captureArchiveTombstoneSetSQL+`
			WHERE capture_messages.record_kind='message' AND `+captureArchiveScopeSQL+` AND archive_state IN ('available','legacy_missing','deleted')`, args...)
	})
	return cleanup, err
}

func captureArchiveCleanupAmbiguous(ctx context.Context, tx *sql.Tx, a CaptureArchiveScope) (bool, error) {
	var ambiguous bool
	args := append([]any{a.SessionID}, a.args()...)
	args = append(args, a.SessionID, a.DatasetID, a.DatasetID, a.SessionID)
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages WHERE session_id=?
		AND NOT (`+captureArchiveScopeSQL+`) AND CASE (`+captureArchiveDispatchSQL+`)
			WHEN 'dispatched' THEN 1
			WHEN 'unknown' THEN kind IN ('capture_qa','capture_trace')
			ELSE 0 END)
		OR EXISTS(SELECT 1 FROM conversation WHERE record_kind='session' AND session_id=? AND memlane_catalog_identity(dataset_id)<>memlane_catalog_identity(?))
		OR (SELECT COUNT(*) FROM conversation WHERE record_kind='session' AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=?)>1`, args...).Scan(&ambiguous)
	return ambiguous, err
}

func (s *Store) SetCaptureArchiveCleanupOutcome(ctx context.Context, a CaptureArchiveScope, state string) error {
	if state != "complete" && state != "needs_review" {
		return ErrInvalidArgument
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET archive_cleanup_state=?
			WHERE capture_messages.record_kind='message' AND `+captureArchiveScopeSQL+` AND archive_state='deleted' AND archive_cleanup_state='pending'`, append([]any{state}, a.args()...)...)
	})
}

// ClaimDueCaptureArchiveCleanup records the attempt before engine I/O so
// shutdown and connection loss return to the same bounded retry schedule.
// It moves an ambiguous claim to needs_review and reports it as not ready.
func (s *Store) ClaimDueCaptureArchiveCleanup(ctx context.Context, before, now string, activeDatasets []string) (CaptureArchiveScope, bool, error) {
	var scope CaptureArchiveScope
	var ready bool
	excluded, err := json.Marshal(activeDatasets)
	if err != nil {
		return scope, false, err
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT memlane_catalog_identity(dataset_id),session_id,agent_id,user_id FROM capture_messages m
			WHERE archive_state='deleted' AND archive_cleanup_state='pending' AND updated_at<=?
			AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id))
			AND NOT EXISTS(SELECT 1 FROM json_each(?) WHERE memlane_catalog_identity(value)=memlane_catalog_identity(m.dataset_id))
			ORDER BY updated_at,message_row_id LIMIT 1`, before, string(excluded)).Scan(&scope.DatasetID, &scope.SessionID, &scope.AgentID, &scope.UserID); err != nil {
			return rowError(err)
		}
		ambiguous, err := captureArchiveCleanupAmbiguous(ctx, tx, scope)
		if err != nil {
			return err
		}
		ready = !ambiguous
		state := "pending"
		if ambiguous {
			state = "needs_review"
		}
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET updated_at=?,archive_cleanup_state=? WHERE capture_messages.record_kind='message' AND `+captureArchiveScopeSQL+
			` AND archive_state='deleted' AND archive_cleanup_state='pending'`, append([]any{now, state}, scope.args()...)...)
	})
	return scope, ready, err
}

func (s *Store) QueueArchivedQA(ctx context.Context, projectID string, scope CaptureArchiveScope, archiveIDs []string, limits CaptureLimits) (int, error) {
	var queued int
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		matches, err := projectMatchesDatasetTx(ctx, tx, projectID, scope.DatasetID)
		if err != nil {
			return err
		}
		if !matches {
			return ErrNotFound
		}
		for _, id := range archiveIDs {
			var payloadBytes int
			var alreadyQueued, activeOwner bool
			var owner string
			args := append(scope.args(), id)
			if err := tx.QueryRowContext(ctx, `SELECT LENGTH(CAST(payload_json AS BLOB)),
			  archive_manual_requested_at<>'' OR delivery_purpose<>'archive_only' OR archive_auxiliary_kind<>'',
			  project_id, EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=m.project_id
			    AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id))
			  FROM capture_messages m WHERE `+captureArchiveScopeSQL+` AND message_row_id=?
			  AND archive_state='available' AND kind='capture_qa' AND id<>''
			  ORDER BY message_row_id LIMIT 1`, args...).Scan(&payloadBytes, &alreadyQueued, &owner, &activeOwner); err != nil {
				return rowError(err)
			}
			if activeOwner && owner != projectID {
				return ErrForbidden
			}
			if alreadyQueued {
				continue
			}
			if err := checkInboxCapacityTx(ctx, tx, limits, payloadBytes); err != nil {
				return err
			}
			now := NowUTCMicro()
			args = append([]any{now, now, now, projectID}, args...)
			result, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET archive_manual_requested_at=?,status='pending',
			  capture_phase='pending',capture_phase_at=?,extract_work_phase='awaiting_capture',updated_at=?,
			  project_id=?
			  WHERE capture_messages.record_kind='message' AND `+captureArchiveScopeSQL+` AND message_row_id=? AND archive_state='available' AND kind='capture_qa'
			  AND archive_manual_requested_at='' AND delivery_purpose='archive_only' AND receipt_status<>'saved'`, args...)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			queued += int(n)
		}
		return nil
	})
	return queued, err
}
