package domain

import (
	"context"
	"crypto/rand"
	"database/sql"

	"github.com/zwhu/memlane/core/engine"
)

type CaptureArchiveScope struct {
	DatasetID, SessionID, AgentID, UserID string
}

func (a CaptureArchiveScope) args() []any {
	return []any{CatalogIdentityKey(a.DatasetID), a.SessionID, a.AgentID, a.UserID}
}

const unifiedArchiveScope = `memlane_catalog_identity(dataset_id)=? AND session_id=? AND agent_id=? AND user_id=?`
const unifiedArchiveCleanupState = `coalesce(json_extract(meta_json,'$.archive_cleanup_state'),'')`

// unifiedArchiveDeferredQA matches an automatic QA that is already queued for
// extraction but still waits for the session-end fallback (?1 is now). Hosts
// without a SessionEnd hook would otherwise hold it for the whole fallback window,
// so the archive offers a manual "extract now" that releases it in place.
const unifiedArchiveDeferredQA = `(kind='capture_qa' AND auxiliary_kind='' AND delivery_purpose='qa' AND archive_state='available'
	AND extract_result_unknown=0 AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0
	AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')='' AND extract_ready_at<>'' AND extract_ready_at>?1
	AND (capture_phase='saved' AND extract_phase='queued' AND entry_id<>'' OR capture_phase='pending' AND extract_phase='awaiting_capture'))`

func (s *Store) CaptureArchiveCleanupState(ctx context.Context, a CaptureArchiveScope) (string, error) {
	return readUnifiedArchiveCleanupState(ctx, s.Reader(), a)
}

func readUnifiedArchiveCleanupState(ctx context.Context, db sqlReader, a CaptureArchiveScope) (string, error) {
	return queryRequiredScalar[string](ctx, db, `SELECT `+unifiedArchiveCleanupState+` FROM messages WHERE `+unifiedArchiveScope+
		` AND archive_state='deleted' ORDER BY row_id LIMIT 1`, a.args()...)
}

func (s *Store) EraseCaptureArchive(ctx context.Context, a CaptureArchiveScope) (state string, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		var existing, delivered, alternativeOwner bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*)>0,
			coalesce(max(
				(coalesce(json_extract(meta_json,'$.capture_origin'),'')<>'history_import' AND (
					entry_id<>'' OR native_idem_key<>'' AND capture_phase='saved' AND delivery_purpose<>'archive_only'
				))
				OR (coalesce(json_extract(meta_json,'$.capture_origin'),'')='history_import' AND (
					delivery_purpose<>'archive_only' OR extract_phase<>'not_required'
					OR (entry_id<>'' AND EXISTS(
						SELECT 1 FROM memories mem
						WHERE mem.dataset_id=messages.dataset_id AND mem.lifecycle_state<>'deleted'
						  AND EXISTS(SELECT 1 FROM json_each(mem.source_message_ids_json) je WHERE je.value=messages.entry_id)
					))
				))
				OR capture_phase IN ('claimed','failed','historical_unknown')
				OR archive_state<>'available'
			),0),
			coalesce(max(coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),json_extract(payload_json,'$.engine_user_id'),'')<>''),0)
			FROM messages WHERE `+unifiedArchiveScope+` AND archive_state NOT IN ('','deleted')`, a.args()...).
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
		rowsByDataset := make(map[string][]int64)
		var datasets []string
		if err := queryEach(ctx, tx, func(row scanner) error {
			var ds string
			var rowID int64
			if scanErr := row.Scan(&ds, &rowID); scanErr != nil {
				return scanErr
			}
			if _, seen := rowsByDataset[ds]; !seen {
				datasets = append(datasets, ds)
			}
			rowsByDataset[ds] = append(rowsByDataset[ds], rowID)
			return nil
		}, `SELECT dataset_id,row_id FROM messages WHERE `+unifiedArchiveScope+
			` AND archive_state<>'' ORDER BY row_id`, a.args()...); err != nil {
			return err
		}
		for _, dataset := range datasets {
			if err := engine.DeleteQASearchChunksTx(ctx, tx, dataset, rowsByDataset[dataset]); err != nil {
				return err
			}
		}
		args := append([]any{state, NowUTCMicro()}, a.args()...)
		if err := execSQL(ctx, tx, `UPDATE messages SET archive_state='deleted',payload_json='{}',updated_at=?2,
			capture_phase=CASE WHEN capture_phase='saved' THEN capture_phase ELSE 'cancelled_project_removed' END,
			extract_phase='cancelled_project_removed',session_end_phase=CASE WHEN session_end_phase='' THEN '' ELSE 'cancelled_project_removed' END,
			meta_json=json_set(json_remove(meta_json,'$.archive_title','$.auxiliary_stop_hash','$.auxiliary_answer_hash',
				'$.auxiliary_question_hash','$.read_paths','$.post_error_read_paths','$.subagent_read_paths','$.read_paths_truncated'),'$.archive_cleanup_state',?1)
			WHERE memlane_catalog_identity(dataset_id)=?3 AND session_id=?4 AND agent_id=?5 AND user_id=?6
			AND archive_state<>''`, args...); err != nil {
			return err
		}
		for _, dataset := range datasets {
			if err := RecomputeSessionSummaryTx(ctx, tx, dataset, a.SessionID); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `UPDATE sessions SET cache_cleanup_state=?
				WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?`,
				state, dataset, a.SessionID, a.AgentID, a.UserID); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

func unifiedArchiveCleanupAmbiguous(ctx context.Context, db sqlReader, a CaptureArchiveScope) (bool, error) {
	args := append([]any{a.SessionID}, a.args()...)
	args = append(args, a.SessionID, CatalogIdentityKey(a.DatasetID), a.AgentID, a.UserID)
	return queryScalar[bool](ctx, db, `SELECT EXISTS(SELECT 1 FROM messages WHERE session_id=? AND NOT (`+unifiedArchiveScope+`)
		AND (entry_id<>'' OR capture_phase IN ('claimed','historical_unknown','saved') OR archive_state NOT IN ('','available','deleted')))
		OR EXISTS(SELECT 1 FROM sessions WHERE session_id=? AND status<>'deleted'
			AND (memlane_catalog_identity(dataset_id)<>? OR agent_id<>? OR user_id<>?))`, args...)
}

func (s *Store) QueueArchivedQA(ctx context.Context, project string, a CaptureArchiveScope, ids []string, limits CaptureLimits) (int, error) {
	queued := 0
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		active, err := queryScalar[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND memlane_catalog_identity(dataset_id)=?
			AND kind='project' AND status='active')`, project, CatalogIdentityKey(a.DatasetID))
		if err != nil {
			return err
		}
		if !active {
			return ErrNotFound
		}
		for _, id := range ids {
			var size int
			var eligible, deferred bool
			stamp := NowUTCMicro()
			if err := tx.QueryRowContext(ctx, `SELECT length(cast(payload_json AS BLOB)),delivery_purpose='archive_only' AND auxiliary_kind=''
				AND coalesce(json_extract(meta_json,'$.capture_origin'),'')<>'history_import'
				AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')='' AND entry_id='',
				`+unifiedArchiveDeferredQA+`
				FROM messages WHERE `+unifiedArchiveScope+` AND row_id=? AND project_id=? AND archive_state='available' AND kind='capture_qa'`,
				append([]any{stamp}, append(a.args(), id, project)...)...).Scan(&size, &eligible, &deferred); err != nil {
				return rowError(err)
			}
			if deferred {
				// The QA is already in the inbox and only waits for the session-end
				// fallback. Release it in place as a manual request so the worker can
				// extract it now even if automatic processing was later paused.
				if err := execOne(ctx, tx, `UPDATE messages SET extract_ready_at='',updated_at=?1,
					meta_json=json_set(meta_json,'$.manual_requested_at',?1,'$.trigger_reason','manual','$.automatic',0)
					WHERE row_id=?2 AND `+unifiedArchiveDeferredQA, stamp, id); err != nil {
					return err
				}
				queued++
				continue
			}
			if !eligible {
				continue
			}
			if err := checkUnifiedInboxCapacity(ctx, tx, limits, size); err != nil {
				return err
			}
			if err := execOne(ctx, tx, `UPDATE messages SET task_id=coalesce(task_id,?),capture_phase='pending',
				extract_phase='awaiting_capture',delivery_purpose='qa',updated_at=?,
				meta_json=json_set(meta_json,'$.manual_requested_at',?) WHERE row_id=?`, rand.Text(), stamp, stamp, id); err != nil {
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

type ArchivedSessionMessage struct{ ID, ArchiveID, EntryID, Body, ManualState, AuxiliaryKind string }

const unifiedArchiveRows = ` FROM messages m WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
	AND archive_state='available' AND EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=m.dataset_id AND p.kind='project' AND p.status='active')`

const unifiedArchiveMessageID = `coalesce(nullif(json_extract(m.meta_json,'$.message_id'),''),nullif(m.entry_id,''),m.task_id,'')`

const unifiedArchiveBody = `coalesce(json_extract(m.payload_json,'$.content'),m.payload_json)`

func (s *UnifiedStore) ArchivedSessionUpper(ctx context.Context, scope CaptureArchiveScope) (upper int64, err error) {
	return ArchivedSessionUpper(ctx, s.Reader(), scope)
}

func ArchivedSessionUpper(ctx context.Context, db sqlReader, scope CaptureArchiveScope) (upper int64, err error) {
	return queryScalar[int64](ctx, db, `SELECT coalesce(max(row_id),0)`+unifiedArchiveRows,
		scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID)
}

func (s *UnifiedStore) ArchivedSessionCounts(ctx context.Context, scope CaptureArchiveScope, upper int64) (messages, tools int, err error) {
	return ArchivedSessionCounts(ctx, s.Reader(), scope, upper)
}

func ArchivedSessionCounts(ctx context.Context, db sqlReader, scope CaptureArchiveScope, upper int64) (messages, tools int, err error) {
	err = db.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE kind='capture_qa'),count(*) FILTER(WHERE kind='capture_trace')`+
		unifiedArchiveRows+` AND row_id<=?`, scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, upper).Scan(&messages, &tools)
	return
}

func (s *UnifiedStore) ReadArchivedSessionPage(ctx context.Context, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	return ReadArchivedSessionPage(ctx, s.Reader(), scope, kind, upper, limit, offset)
}

func ReadArchivedSessionPage(ctx context.Context, db sqlReader, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	return queryOptionalList(ctx, db, `SELECT `+unifiedArchiveMessageID+`,CAST(row_id AS TEXT),coalesce(entry_id,''),`+unifiedArchiveBody+`,
		CASE WHEN kind<>'capture_qa' OR auxiliary_kind<>'' OR coalesce(json_extract(meta_json,'$.capture_origin'),'')='history_import' THEN ''
			WHEN coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>'' THEN
				CASE WHEN extract_phase IN ('awaiting_capture','debouncing','queued','retry_backoff','claimed','dispatched','engine_waiting','engine_started') THEN 'queued' ELSE '' END
			WHEN delivery_purpose='archive_only' OR `+unifiedArchiveDeferredQA+` THEN 'available' ELSE '' END,auxiliary_kind`+unifiedArchiveRows+
		` AND kind=? AND row_id<=? ORDER BY event_at,row_id LIMIT ? OFFSET ?`, scanUnifiedArchiveMessage,
		NowUTCMicro(), scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, kind, upper, limit, offset)
}

func scanUnifiedArchiveMessage(row scanner) (m ArchivedSessionMessage, err error) {
	err = row.Scan(&m.ID, &m.ArchiveID, &m.EntryID, &m.Body, &m.ManualState, &m.AuxiliaryKind)
	return
}

func (s *UnifiedStore) RecentArchivedQA(ctx context.Context, dataset, session, agent, user string) ([]ArchivedSessionMessage, error) {
	return queryOptionalList(ctx, s.Reader(), `SELECT entry_id,CAST(row_id AS TEXT),coalesce(entry_id,''),`+unifiedArchiveBody+`,'',auxiliary_kind`+
		unifiedArchiveRows+` AND kind='capture_qa' AND auxiliary_kind='' ORDER BY event_at DESC,row_id DESC LIMIT 6`,
		scanUnifiedArchiveMessage, dataset, session, agent, user)
}

func (s *UnifiedStore) ArchivedSessionMessage(ctx context.Context, dataset, session, agent, user, kind, id string) (message, body string, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT `+unifiedArchiveMessageID+`,`+unifiedArchiveBody+` `+
		unifiedArchiveRows+` AND kind=? AND row_id=?`, dataset, session, agent, user, kind, id).Scan(&message, &body)
	return
}
