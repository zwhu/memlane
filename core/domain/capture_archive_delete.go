package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
)

type CaptureArchiveScope struct {
	DatasetID, SessionID, AgentID, UserID string
}

func (a CaptureArchiveScope) args() []any {
	return []any{CatalogIdentityKey(a.DatasetID), a.SessionID, a.AgentID, a.UserID}
}

const unifiedArchiveScope = `memlane_catalog_identity(dataset_id)=? AND session_id=? AND agent_id=? AND user_id=?`
const unifiedArchiveCleanupState = `coalesce(json_extract(meta_json,'$.archive_cleanup_state'),'')`

func (s *Store) CaptureArchiveCleanupState(ctx context.Context, a CaptureArchiveScope) (string, error) {
	return readUnifiedArchiveCleanupState(ctx, s.Reader(), a)
}

func readUnifiedArchiveCleanupState(ctx context.Context, db sqlReader, a CaptureArchiveScope) (state string, err error) {
	err = db.QueryRowContext(ctx, `SELECT `+unifiedArchiveCleanupState+` FROM messages WHERE `+unifiedArchiveScope+
		` AND archive_state='deleted' ORDER BY row_id LIMIT 1`, a.args()...).Scan(&state)
	return state, rowError(err)
}

func (s *Store) EraseCaptureArchive(ctx context.Context, a CaptureArchiveScope) (state string, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		var existing, delivered, alternativeOwner bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*)>0,
			coalesce(max(entry_id<>'' OR capture_phase IN ('claimed','failed','historical_unknown')
				OR native_idem_key<>'' AND capture_phase='saved' AND delivery_purpose<>'archive_only'
				OR archive_state='legacy_missing'),0),
			coalesce(max(coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),json_extract(payload_json,'$.engine_user_id'),'')<>''),0)
			FROM messages WHERE `+unifiedArchiveScope+` AND archive_state IN ('available','legacy_missing')`, a.args()...).
			Scan(&existing, &delivered, &alternativeOwner); err != nil {
			return err
		}
		if !existing {
			state, err = readUnifiedArchiveCleanupState(ctx, tx, a)
			return err
		}
		state = "complete"
		if delivered {
			state = "pending"
			ambiguous, err := unifiedArchiveCleanupAmbiguous(ctx, tx, a)
			if err != nil {
				return err
			}
			if alternativeOwner || ambiguous {
				state = "needs_review"
			}
		}
		datasets, err := readStringGatewayRows(ctx, tx, `SELECT DISTINCT dataset_id FROM messages WHERE `+unifiedArchiveScope+
			` AND archive_state IN ('available','legacy_missing')`, a.args()...)
		if err != nil {
			return err
		}
		args := append([]any{state, NowUTCMicro()}, a.args()...)
		if err := execSQL(ctx, tx, `UPDATE messages SET archive_state='deleted',payload_json='{}',updated_at=?2,
			capture_phase=CASE WHEN capture_phase='saved' THEN capture_phase ELSE 'cancelled_project_removed' END,
			extract_phase='cancelled_project_removed',session_end_phase=CASE WHEN session_end_phase='' THEN '' ELSE 'cancelled_project_removed' END,
			meta_json=json_set(json_remove(meta_json,'$.archive_title','$.auxiliary_stop_hash','$.auxiliary_answer_hash',
				'$.auxiliary_question_hash'),'$.archive_cleanup_state',?1)
			WHERE memlane_catalog_identity(dataset_id)=?3 AND session_id=?4 AND agent_id=?5 AND user_id=?6
			AND archive_state IN ('available','legacy_missing','deleted')`, args...); err != nil {
			return err
		}
		for _, dataset := range datasets {
			if err := RecomputeSessionSummaryTx(ctx, tx, dataset, a.SessionID); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

func unifiedArchiveCleanupAmbiguous(ctx context.Context, db sqlReader, a CaptureArchiveScope) (ambiguous bool, err error) {
	args := append([]any{a.SessionID}, a.args()...)
	args = append(args, a.SessionID, CatalogIdentityKey(a.DatasetID), a.AgentID, a.UserID)
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE session_id=? AND NOT (`+unifiedArchiveScope+`)
		AND (entry_id<>'' OR capture_phase IN ('claimed','historical_unknown','saved') OR archive_state='legacy_missing'))
		OR EXISTS(SELECT 1 FROM sessions WHERE session_id=? AND status<>'deleted'
			AND (memlane_catalog_identity(dataset_id)<>? OR agent_id<>? OR user_id<>?))`, args...).Scan(&ambiguous)
	return
}

func (s *Store) SetCaptureArchiveCleanupOutcome(ctx context.Context, a CaptureArchiveScope, state string) error {
	if state != "complete" && state != "needs_review" {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return setUnifiedCleanupOutcome(ctx, tx, a, state, NowUTCMicro()) })
}

func setUnifiedCleanupOutcome(ctx context.Context, tx *sql.Tx, a CaptureArchiveScope, state, stamp string) error {
	return execSQL(ctx, tx, `UPDATE messages SET meta_json=json_set(meta_json,'$.archive_cleanup_state',?),updated_at=?
		WHERE `+unifiedArchiveScope+` AND archive_state='deleted' AND `+unifiedArchiveCleanupState+`='pending'`,
		append([]any{state, stamp}, a.args()...)...)
}

func (s *Store) ClaimDueCaptureArchiveCleanup(ctx context.Context, before, stamp string, excluded []string) (a CaptureArchiveScope, ready bool, err error) {
	ids, err := json.Marshal(excluded)
	if err != nil {
		return a, false, err
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT dataset_id,session_id,agent_id,user_id FROM messages WHERE archive_state='deleted'
			AND `+unifiedArchiveCleanupState+`='pending' AND updated_at<=? AND `+unifiedInboxActiveProject+`
			AND NOT EXISTS(SELECT 1 FROM json_each(?) WHERE memlane_catalog_identity(value)=memlane_catalog_identity(messages.dataset_id))
			ORDER BY updated_at,row_id LIMIT 1`, before, string(ids)).Scan(&a.DatasetID, &a.SessionID, &a.AgentID, &a.UserID); err != nil {
			return rowError(err)
		}
		ambiguous, err := unifiedArchiveCleanupAmbiguous(ctx, tx, a)
		if err != nil {
			return err
		}
		ready = !ambiguous
		state := "pending"
		if ambiguous {
			state = "needs_review"
		}
		return setUnifiedCleanupOutcome(ctx, tx, a, state, stamp)
	})
	return
}

func (s *Store) QueueArchivedQA(ctx context.Context, project string, a CaptureArchiveScope, ids []string, limits CaptureLimits) (int, error) {
	queued := 0
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND memlane_catalog_identity(dataset_id)=?
			AND kind='project' AND status='active')`, project, CatalogIdentityKey(a.DatasetID)).Scan(&active); err != nil {
			return err
		}
		if !active {
			return ErrNotFound
		}
		for _, id := range ids {
			var size int
			var eligible bool
			if err := tx.QueryRowContext(ctx, `SELECT length(cast(payload_json AS BLOB)),delivery_purpose='archive_only' AND auxiliary_kind=''
				AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')='' AND entry_id=''
				FROM messages WHERE `+unifiedArchiveScope+` AND row_id=? AND project_id=? AND archive_state='available' AND kind='capture_qa'`,
				append(a.args(), id, project)...).Scan(&size, &eligible); err != nil {
				return rowError(err)
			}
			if !eligible {
				continue
			}
			if err := checkUnifiedInboxCapacity(ctx, tx, limits, size); err != nil {
				return err
			}
			stamp := NowUTCMicro()
			if err := affectedOne(tx.ExecContext(ctx, `UPDATE messages SET task_id=coalesce(task_id,?),capture_phase='pending',
				extract_phase='awaiting_capture',delivery_purpose='qa',updated_at=?,
				meta_json=json_set(meta_json,'$.manual_requested_at',?) WHERE row_id=?`, rand.Text(), stamp, stamp, id)); err != nil {
				return err
			}
			queued++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return queued, nil
}
