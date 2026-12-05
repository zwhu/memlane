package legacymigrate

import (
	"context"
	"database/sql"
)

type CaptureArchiveScope struct {
	DatasetID, SessionID, AgentID, UserID string
}

func (a CaptureArchiveScope) args() []any {
	return []any{a.DatasetID, a.SessionID, a.AgentID, a.UserID}
}

const captureArchiveScopeSQL = `memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND agent_id=? AND user_id=?`

const captureArchiveCleanupStateSQL = `SELECT archive_cleanup_state FROM capture_messages
	WHERE ` + captureArchiveScopeSQL + ` AND archive_state='deleted' LIMIT 1`

const captureArchiveHasPayloadSQL = `CASE WHEN json_valid(payload_json)
	THEN COALESCE(json_type(payload_json,'$.content') IN ('object','text'),0) ELSE 0 END`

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
