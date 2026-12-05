package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"

	"time"
)

const unifiedExtractionClaimed = `extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')`
const unifiedExtractionBatch = `extract_batch_id=?1 AND extract_attempt_id=?2 AND project_id=?3 AND dataset_id=?4
	AND archive_state<>'deleted' AND extract_result_unknown=0 AND ` + unifiedExtractionClaimed
const unifiedFlushPending = `extract_batch_id<>'' AND capture_phase='saved' AND archive_state<>'deleted' AND extract_result_unknown=0
	AND extract_phase IN ('queued','debouncing','retry_backoff')
	AND coalesce(json_extract(meta_json,'$.extract_target'),'session') IN ('session','session_end')`

func (s *Store) EnqueueSessionFlushJob(ctx context.Context, project, dataset, session string) (p SessionFlushJob, queued bool, err error) {
	if err = requireIDs(dataset, session); err != nil {
		return
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if e := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE dataset_id=?1 AND status='active' AND kind='project'
			AND is_protected=0 AND (?2='' OR id=?2)`, dataset, project).Scan(&project); e != nil {
			return rowError(e)
		}
		stamp := NowUTCMicro()
		batch, e := queryScalar[string](ctx, tx, `SELECT extract_batch_id FROM messages WHERE project_id=? AND dataset_id=? AND session_id=?
			AND `+unifiedFlushPending+` ORDER BY event_at,row_id LIMIT 1`, project, dataset, session)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if batch == "" {
			batch = rand.Text()
		}
		n, e := execAffected(ctx, tx, `UPDATE messages SET extract_batch_id=?,extract_phase='queued',extract_ready_at='',
			meta_json=json_set(meta_json,'$.extract_target','session_end','$.extract_phase_at',?,'$.queued_at',?,'$.trigger_reason','session_end')
			WHERE project_id=? AND dataset_id=? AND session_id=? AND capture_phase='saved' AND archive_state<>'deleted'
			AND extract_result_unknown=0 AND entry_id<>'' AND kind IN ('capture_trace','capture_qa')
			AND (delivery_purpose<>'archive_only' OR archive_state='')
			AND ((extract_phase IN ('not_required','awaiting_capture') AND extract_batch_id='') OR (`+unifiedFlushPending+` AND extract_batch_id=?))`,
			batch, stamp, stamp, project, dataset, session, batch)
		if e != nil {
			return e
		}
		queued = n > 0
		if queued {
			p = SessionFlushJob{ID: batch, ProjectID: project, DatasetID: dataset, SessionID: session, Status: "pending", QueuedAt: stamp, TriggerReason: "session_end"}
		}
		return nil
	})
	return
}

func (s *Store) ClaimNextSessionFlushInDatasets(ctx context.Context, datasets []string) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushInDatasetsWithQuantum(ctx, datasets, time.Now(), SessionFlushQuantum{})
}

func (s *Store) ClaimNextSessionFlushInDatasetsWithQuantum(ctx context.Context, datasets []string, now time.Time, q SessionFlushQuantum) (SessionFlushJob, error) {
	return s.claimUnifiedSessionFlush(ctx, datasets, true, now, q)
}

func (s *Store) ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx context.Context, datasets []string, now time.Time, q SessionFlushQuantum) (SessionFlushJob, error) {
	return s.claimUnifiedSessionFlush(ctx, datasets, false, now, q)
}

func (s *Store) claimUnifiedSessionFlush(ctx context.Context, datasets []string, include bool, now time.Time, q SessionFlushQuantum) (p SessionFlushJob, err error) {
	ids, err := json.Marshal(datasets)
	if err != nil {
		return p, err
	}
	stamp := FormatUTCMicro(now)
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT extract_batch_id,project_id,dataset_id,session_id,extract_attempt_id,
			coalesce(json_extract(meta_json,'$.trigger_reason'),''),coalesce(json_extract(meta_json,'$.queued_at'),''),
			coalesce(json_extract(meta_json,'$.extract_error'),''),coalesce(json_extract(meta_json,'$.extract_attempts'),0)
			FROM messages WHERE `+unifiedFlushPending+` AND extract_ready_at<=? AND `+unifiedInboxActiveProject+`
			AND ?=EXISTS(SELECT 1 FROM json_each(?) WHERE memlane_catalog_identity(value)=memlane_catalog_identity(messages.dataset_id))
			ORDER BY extract_ready_at,event_at,row_id LIMIT 1`, stamp, include, string(ids)).
			Scan(&p.ID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.PreviousAttemptID, &p.TriggerReason, &p.QueuedAt, &p.LastError, &p.Attempts); err != nil {
			return rowError(err)
		}
		p.AttemptID, p.Status, p.UpdatedAt = rand.Text(), "processing", stamp
		p.Attempts++
		limit := q.MaxEntries
		if limit <= 0 {
			limit = -1
		}
		qaLimit, sizeLimit := q.MaxQAs, q.MaxBytes
		if qaLimit <= 0 {
			qaLimit = 1 << 30
		}
		if sizeLimit <= 0 {
			sizeLimit = 1 << 30
		}
		if err := requireAffected(tx.ExecContext(ctx, `WITH ordered AS (
			SELECT row_id,row_number() OVER candidates AS n,sum(kind='capture_qa') OVER candidates AS qa_count,
				sum(length(cast(payload_json AS BLOB))) OVER candidates AS bytes
			FROM messages WHERE extract_batch_id=? AND project_id=? AND dataset_id=? AND session_id=? AND extract_ready_at<=?
			AND `+unifiedFlushPending+` WINDOW candidates AS (ORDER BY event_at,row_id ROWS UNBOUNDED PRECEDING)
			)
			UPDATE messages SET extract_attempt_id=?,extract_phase='claimed',updated_at=?,
			meta_json=json_set(json_remove(meta_json,'$.extract_request_started_at'),'$.extract_phase_at',?,
				'$.extract_attempts',coalesce(json_extract(meta_json,'$.extract_attempts'),0)+1)
			WHERE row_id IN (SELECT row_id FROM ordered WHERE n=1 OR (qa_count<=? AND bytes<=?) ORDER BY n LIMIT ?)`,
			p.ID, p.ProjectID, p.DatasetID, p.SessionID, stamp, p.AttemptID, stamp, stamp, qaLimit, sizeLimit, limit)); err != nil {
			return err
		}
		return loadUnifiedExtractionMembers(ctx, tx, &p)
	})
	return
}

func loadUnifiedExtractionMembers(ctx context.Context, db sqlReader, p *SessionFlushJob) error {
	return queryEach(ctx, db, func(row scanner) error {
		var id, kind string
		if err := row.Scan(&id, &kind); err != nil {
			return err
		}
		p.EntryIDs = append(p.EntryIDs, id)
		if kind == "capture_trace" {
			p.ToolEvidenceIDs = append(p.ToolEvidenceIDs, id)
		}
		return nil
	}, `SELECT entry_id,kind FROM messages WHERE `+unifiedExtractionBatch+
		` AND entry_id<>'' ORDER BY event_at,row_id`, p.ID, p.AttemptID, p.ProjectID, p.DatasetID)
}

func (s *Store) ClaimMessageExtraction(ctx context.Context, items []CaptureInboxItem) (p SessionFlushJob, err error) {
	if len(items) == 0 {
		return p, ErrInvalidArgument
	}
	head := items[0]
	p = SessionFlushJob{ID: "extract:" + rand.Text(), AttemptID: rand.Text(), ProjectID: head.ProjectID, DatasetID: head.DatasetID, SessionID: head.SessionID, Status: "processing"}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		for _, item := range items {
			if item.ProjectID != p.ProjectID || item.DatasetID != p.DatasetID || item.SessionID != p.SessionID {
				return ErrInvalidArgument
			}
			if err := affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_batch_id=?,extract_attempt_id=?,extract_phase='claimed',
				meta_json=json_set(json_remove(meta_json,'$.extract_request_started_at'),'$.extract_target','message','$.extract_phase_at',?),
				updated_at=? WHERE task_id=? AND project_id=? AND dataset_id=? AND session_id=? AND agent_id=? AND capture_phase='saved'
				AND extract_phase IN ('awaiting_capture','not_required','queued','retry_backoff')
				AND extract_result_unknown=0 AND archive_state<>'deleted' AND `+unifiedInboxActiveProject+`
				AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`,
				p.ID, p.AttemptID, now, now, item.ID, item.ProjectID, item.DatasetID, item.SessionID, item.AgentID, item.Attempts)); err != nil {
				return err
			}
		}
		return loadUnifiedExtractionMembers(ctx, tx, &p)
	})
	return
}

func (s *Store) BeginSessionExtractionRequest(ctx context.Context, p SessionFlushJob) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkUnifiedExtraction(ctx, tx, p, true); err != nil {
			return err
		}
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_set(meta_json,'$.extract_request_started_at',?5)
			WHERE `+unifiedExtractionBatch+` AND extract_phase='claimed'`, p.ID, p.AttemptID, p.ProjectID, p.DatasetID, NowUTCMicro()))
	})
}

func checkUnifiedExtraction(ctx context.Context, db sqlReader, p SessionFlushJob, checkTool bool) error {
	active, err := queryScalar[bool](ctx, db, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND dataset_id=? AND kind='project'
		AND status='active' AND is_protected=0)`, p.ProjectID, p.DatasetID)
	if err != nil {
		return err
	}
	if !active {
		return ErrForbidden
	}
	type member struct {
		agent, kind, purpose string
		automatic            bool
	}
	members, err := queryList(ctx, db, func(row scanner) (m member, err error) {
		err = row.Scan(&m.agent, &m.kind, &m.purpose, &m.automatic)
		return
	}, `SELECT agent_id,kind,delivery_purpose,
		coalesce(json_extract(meta_json,'$.policy_version'),'')<>'' AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')=''
		FROM messages WHERE `+unifiedExtractionBatch, p.ID, p.AttemptID, p.ProjectID, p.DatasetID)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		return ErrForbidden
	}
	actors := map[string]bool{}
	toolEvidence := false
	for _, m := range members {
		if m.agent != "" {
			actors[m.agent] = actors[m.agent] || m.automatic
		}
		if checkTool && m.kind == "capture_trace" && m.purpose != "archive_only" {
			toolEvidence = true
		}
		if checkTool && m.kind == "capture_trace" && m.purpose == "archive_only" && m.automatic {
			return ErrToolGraphScopeRevoked
		}
	}
	if toolEvidence {
		enabled, err := unifiedProjectToolGraphEnabled(ctx, db, p.ProjectID)
		if err != nil {
			return err
		}
		if !enabled {
			return ErrToolGraphScopeRevoked
		}
	}
	for agent, automatic := range actors {
		acl, _, err := unifiedGatewayAccess(ctx, db, p.ProjectID, p.DatasetID, agent)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || automatic && !acl.CanAutoProcess {
			return ErrForbidden
		}
	}
	return nil
}

func (s *Store) MarkSessionExtractionDispatched(ctx context.Context, p SessionFlushJob) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkUnifiedExtraction(ctx, tx, p, false); err != nil {
			return err
		}
		stamp := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='dispatched',
			meta_json=json_set(meta_json,'$.extract_dispatched_at',?5,'$.extract_phase_at',?5) WHERE `+unifiedExtractionBatch+
			` AND extract_phase='claimed'`,
			p.ID, p.AttemptID, p.ProjectID, p.DatasetID, stamp))
	})
}

func (s *Store) CompleteSessionExtraction(ctx context.Context, p SessionFlushJob, result, message, run string, covered []string) error {
	phase := result
	switch result {
	case "succeeded", "queued", "not_required":
	case "failed":
		phase = "failed_permanent"
	case "unknown":
		phase = "engine_started"
	default:
		return ErrInvalidArgument
	}
	raw, err := json.Marshal(covered)
	if err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET
			extract_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
				WHEN ?5='succeeded' OR (?5='unknown' AND entry_id IN (SELECT value FROM json_each(?6))) THEN 'succeeded'
				WHEN ?5='unknown' THEN extract_phase ELSE ?7 END,
			extract_result_unknown=(?5='unknown' AND entry_id NOT IN (SELECT value FROM json_each(?6) WHERE value IS NOT NULL)
				AND `+unifiedInboxActiveProject+`),updated_at=?8,
			meta_json=json_set(meta_json,'$.extract_phase_at',?8,'$.extract_error',?9,
				'$.extract_error_at',CASE WHEN ?9<>'' THEN ?8 ELSE '' END,'$.extract_engine_run_id',?10,
				'$.extract_engine_result_at',CASE WHEN ?5='succeeded' OR entry_id IN (SELECT value FROM json_each(?6)) THEN ?8 ELSE '' END)
			WHERE `+unifiedExtractionBatch, p.ID, p.AttemptID, p.ProjectID, p.DatasetID, result, string(raw), phase, stamp, message, run))
	})
}

func (s *Store) MessageExtractionOutcome(ctx context.Context, item CaptureInboxItem) (string, error) {
	return queryRequiredScalar[string](ctx, s.Reader(), `SELECT CASE WHEN extract_result_unknown=1 THEN 'unknown'
		WHEN extract_phase='failed_permanent' THEN 'failed' ELSE extract_phase END FROM messages
		WHERE task_id=? AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`, item.ID, item.Attempts)
}

func (s *Store) RetrySessionFlushJob(ctx context.Context, id string) (p SessionFlushJob, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT extract_batch_id,project_id,dataset_id,session_id,extract_attempt_id
			FROM messages WHERE extract_batch_id=? AND extract_phase='failed_permanent' AND extract_result_unknown=0
			AND archive_state<>'deleted' AND `+unifiedInboxActiveProject+` ORDER BY updated_at DESC LIMIT 1`, id).
			Scan(&p.ID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.PreviousAttemptID); err != nil {
			return rowError(err)
		}
		p.QueuedAt, p.Status, p.TriggerReason = NowUTCMicro(), "pending", "retry"
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='queued',extract_ready_at='',updated_at=?,
			meta_json=json_set(meta_json,'$.queued_at',?,'$.trigger_reason','retry','$.extract_error','','$.extract_error_at','')
			WHERE extract_batch_id=? AND extract_attempt_id=? AND extract_result_unknown=0 AND archive_state<>'deleted'
			AND extract_phase='failed_permanent' AND `+unifiedInboxActiveProject, p.QueuedAt, p.QueuedAt, p.ID, p.PreviousAttemptID))
	})
	return
}

func (s *Store) ListUnknownSessionExtractions(ctx context.Context, project string) ([]UnknownExtraction, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p UnknownExtraction, err error) {
		err = row.Scan(&p.RowID, &p.BatchID, &p.AttemptID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID,
			&p.EntryID, &p.Kind, &p.Target, &p.Mode)
		return
	}, `SELECT row_id,extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,
		coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),json_extract(payload_json,'$.engine_user_id'),''),
		entry_id,kind,coalesce(json_extract(meta_json,'$.extract_target'),''),coalesce(json_extract(payload_json,'$.extract_mode'),'')
		FROM messages WHERE extract_result_unknown=1 AND archive_state<>'deleted' AND extract_batch_id<>'' AND extract_attempt_id<>''
		AND (?1='' OR project_id=?1) AND `+unifiedInboxActiveProject+` ORDER BY updated_at,row_id`, project)
}

func (s *Store) ReconcileUnknownSessionExtraction(ctx context.Context, item UnknownExtraction, covered bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET
			extract_phase=CASE WHEN ?1 THEN 'succeeded' ELSE extract_phase END,extract_result_unknown=NOT ?1,
			meta_json=json_set(meta_json,'$.extract_checked_at',?2),updated_at=?2
			WHERE row_id=?3 AND extract_batch_id=?4 AND extract_attempt_id=?5 AND project_id=?6 AND dataset_id=?7
			AND archive_state<>'deleted' AND extract_result_unknown=1 AND `+unifiedInboxActiveProject,
			covered, stamp, item.RowID, item.BatchID, item.AttemptID, item.ProjectID, item.DatasetID))
	})
}

func (s *Store) ClaimNextSessionFlushExcludingDatasets(ctx context.Context, excluded []string) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, excluded, time.Now())
}

func (s *Store) ClaimNextSessionFlushExcludingDatasetsAt(ctx context.Context, excluded []string, now time.Time) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, excluded, now, SessionFlushQuantum{})
}

const sessionFlushStatus = `CASE WHEN extract_result_unknown=1 THEN 'unknown'
			WHEN extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') THEN 'processing'
			WHEN extract_phase IN ('queued','debouncing','retry_backoff') THEN 'pending'
			WHEN extract_phase='failed_permanent' THEN 'failed' ELSE extract_phase END`

func (s *Store) GetSessionFlushJob(ctx context.Context, dataset, session string) (p SessionFlushJob, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,
		`+sessionFlushStatus+`,
		coalesce(json_extract(meta_json,'$.extract_error'),''),coalesce(json_extract(meta_json,'$.extract_error_at'),''),
		coalesce(json_extract(meta_json,'$.extract_attempts'),0),extract_ready_at,
		coalesce(json_extract(meta_json,'$.queued_at'),''),coalesce(json_extract(meta_json,'$.trigger_reason'),''),updated_at
		FROM messages WHERE dataset_id=? AND session_id=? AND extract_batch_id<>'' AND
		coalesce(json_extract(meta_json,'$.extract_target'),'session') IN ('session','session_end')
		ORDER BY updated_at DESC,row_id LIMIT 1`, dataset, session).
		Scan(&p.ID, &p.AttemptID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.Status, &p.LastError, &p.LastErrorAt,
			&p.Attempts, &p.ReadyAt, &p.QueuedAt, &p.TriggerReason, &p.UpdatedAt)
	return p, rowError(err)
}

func (s *Store) ListSessionFlushJobs(ctx context.Context, project, status string, limit int) ([]SessionFlushJob, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p SessionFlushJob, err error) {
		err = row.Scan(&p.ID, &p.AttemptID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.Status, &p.UpdatedAt)
		return
	}, `WITH batches AS (
		SELECT *,row_number() OVER (PARTITION BY extract_batch_id ORDER BY updated_at DESC,row_id DESC) AS rank,
		`+sessionFlushStatus+` AS job_status
		FROM messages WHERE extract_batch_id<>'' AND coalesce(json_extract(meta_json,'$.extract_target'),'session') IN ('session','session_end')
		AND (?1='' OR project_id=?1))
		SELECT extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,job_status,updated_at FROM batches
		WHERE rank=1 AND (?2='' OR job_status=?2) ORDER BY updated_at DESC,extract_batch_id LIMIT ?3`, project, status, pageLimit(limit))
}

type UnifiedUnknownResolution struct {
	Extraction, SessionEnd string
}

// ReconcileUnknownAttempt resolves each lease from its own receipts and only
// requeues uncommitted work after positively establishing termination.
func (s *UnifiedStore) ReconcileUnknownAttempt(ctx context.Context, dataset string, rowID int64) (UnifiedUnknownResolution, error) {
	var out UnifiedUnknownResolution
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var extractUnknown, endUnknown, deleted, fallback bool
		var entry, session, extractAttempt, endAttempt string
		var extractPhase, endPhase string
		err := tx.QueryRowContext(ctx, `SELECT entry_id,session_id,extract_attempt_id,coalesce(json_extract(meta_json,'$.session_end_attempt_id'),''),
			extract_result_unknown,coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0),extract_phase,session_end_phase,
			archive_state='deleted',delivery_purpose='in_session_pending'
			FROM messages WHERE dataset_id=? AND row_id=?`, dataset, rowID).Scan(&entry, &session, &extractAttempt, &endAttempt,
			&extractUnknown, &endUnknown, &extractPhase, &endPhase, &deleted, &fallback)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if deleted {
			return ErrConflict
		}
		if extractUnknown {
			out.Extraction, err = resolveUnifiedAttempt(ctx, tx, dataset, session, entry, extractAttempt, extractPhase, false)
			if err != nil {
				return err
			}
		}
		if endUnknown {
			out.SessionEnd, err = resolveUnifiedAttempt(ctx, tx, dataset, session, entry, endAttempt, endPhase, true)
			if err != nil {
				return err
			}
		}
		// Either unresolved stage can still be in flight on this same row.
		if out.Extraction == "queued" && out.SessionEnd == "unknown" {
			out.Extraction = "unknown"
		}
		if out.SessionEnd == "queued" && out.Extraction == "unknown" {
			out.SessionEnd = "unknown"
		}
		now := NowUTCMicro()
		if out.Extraction != "" && out.Extraction != "unknown" {
			requeue := out.Extraction == "queued"
			if fallback && (requeue || out.Extraction == "evidence_rejected") {
				out.Extraction = "in_session_failed"
			}
			if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase=?,extract_result_unknown=0,updated_at=?,
				extract_ready_at=CASE WHEN ? THEN CASE WHEN ? THEN ? ELSE '' END ELSE extract_ready_at END,
				extract_attempt_id=CASE WHEN ? THEN '' ELSE extract_attempt_id END,
				extract_batch_id=CASE WHEN ? AND session_end_phase='' THEN '' ELSE extract_batch_id END,
				meta_json=json_set(meta_json,'$.extract_checked_at',?) WHERE row_id=?`, out.Extraction, now,
				out.Extraction == "in_session_failed", requeue, now, requeue, requeue, now, rowID); err != nil {
				return err
			}
		}
		if out.SessionEnd != "" && out.SessionEnd != "unknown" {
			return execSQL(ctx, tx, `UPDATE messages SET session_end_phase=?,updated_at=?,
				meta_json=json_set(meta_json,'$.session_end_result_unknown',0,'$.session_end_checked_at',?,
					'$.session_end_attempt_id',CASE WHEN ?='queued' THEN '' ELSE json_extract(meta_json,'$.session_end_attempt_id') END)
				WHERE row_id=?`, out.SessionEnd, now, now, out.SessionEnd, rowID)
		}
		return nil
	})
	if err != nil {
		return UnifiedUnknownResolution{}, err
	}
	return out, nil
}

func resolveUnifiedAttempt(ctx context.Context, tx *sql.Tx, dataset, session, entry, attempt, phase string, end bool) (string, error) {
	switch phase {
	case "succeeded", "reviewed_empty", "in_session_committed", "cancelled_project_removed":
		return phase, nil
	}
	if attempt == "" || entry == "" {
		return "unknown", nil
	}
	var state string
	err := tx.QueryRowContext(ctx, `WITH receipts AS (
		SELECT json_extract(j.value,'$.outcome') AS outcome
		FROM ops_records a,json_each(a.payload_json,'$.entries') j
		WHERE a.kind='extract_attempt' AND a.scope_id=?1 AND a.ref_id=?4 AND a.subject_id IN ('',?2)
		AND a.status='committed' AND json_extract(j.value,'$.entry_id')=?3
	) SELECT CASE
		WHEN EXISTS(SELECT 1 FROM receipts WHERE outcome IN ('reviewed_empty','processed_no_lesson')) THEN 'reviewed_empty'
		WHEN EXISTS(SELECT 1 FROM receipts WHERE outcome IN ('succeeded','lesson_committed','accepted')) THEN 'succeeded'
		WHEN EXISTS(SELECT 1 FROM ops_records g,json_each(g.payload_json,'$.entry_ids') j
			WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1 AND g.status='committed' AND j.value=?3
			AND json_array_length(g.payload_json,'$.document_ids')>0) THEN 'succeeded'
		WHEN EXISTS(SELECT 1 FROM ops_records g,json_each(g.payload_json,'$.entry_ids') j
			WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1 AND g.status='committed' AND j.value=?3
			AND (json_type(g.payload_json,'$.document_ids')='null' OR
				(json_type(g.payload_json,'$.document_ids')='array' AND json_array_length(g.payload_json,'$.document_ids')=0)))
			THEN 'reviewed_empty'
		WHEN EXISTS(SELECT 1 FROM ops_records g WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1
			AND g.subject_id=?4 AND g.status='failed' AND g.error_code='evidence_rejected'
			AND coalesce(json_extract(g.payload_json,'$.terminated_at'),'')<>'') THEN 'evidence_rejected'
		WHEN EXISTS(SELECT 1 FROM ops_records a WHERE a.kind='extract_attempt' AND a.scope_id=?1 AND a.ref_id=?4 AND a.subject_id IN ('',?2)
			AND (a.status='failed' OR (a.status='committed' AND json_type(a.payload_json,'$.entries')='array'))
			AND coalesce(json_extract(a.payload_json,'$.terminated_at'),'')<>'') THEN 'queued'
		ELSE 'unknown' END`, dataset, session, entry, attempt, end).Scan(&state)
	return state, err
}
