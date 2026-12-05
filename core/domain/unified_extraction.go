package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const unifiedExtractionClaimed = `extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')`
const unifiedExtractionBatch = `extract_batch_id=?1 AND extract_attempt_id=?2 AND project_id=?3 AND dataset_id=?4
	AND archive_state<>'deleted' AND extract_result_unknown=0 AND ` + unifiedExtractionClaimed
const unifiedFlushPending = `extract_batch_id<>'' AND capture_phase='saved' AND archive_state<>'deleted' AND extract_result_unknown=0
	AND extract_phase IN ('queued','debouncing','retry_backoff')
	AND coalesce(json_extract(meta_json,'$.extract_target'),'session') IN ('session','session_end')`

func (s *Store) ScheduleSessionMaterial(ctx context.Context, item CaptureInboxItem, now time.Time, fallback time.Duration, threshold int) (ready bool, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		p, err := getUnifiedProject(ctx, tx, item.ProjectID)
		if err != nil || p.DatasetID != item.DatasetID || p.Status != "active" || isProtectedProject(p) {
			return errors.Join(ErrForbidden, err)
		}
		var batch, readyAt string
		err = tx.QueryRowContext(ctx, `SELECT extract_batch_id,min(extract_ready_at) FROM messages WHERE project_id=? AND dataset_id=? AND session_id=?
			AND `+unifiedFlushPending+` GROUP BY extract_batch_id ORDER BY min(event_at) LIMIT 1`, item.ProjectID, item.DatasetID, item.SessionID).
			Scan(&batch, &readyAt)
		if errors.Is(err, sql.ErrNoRows) {
			batch, readyAt = rand.Text(), FormatUTCMicro(now.Add(fallback))
		} else if err != nil {
			return err
		}
		stamp := FormatUTCMicro(now)
		if err := affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_batch_id=?,extract_phase='debouncing',extract_ready_at=?,
			meta_json=json_set(meta_json,'$.extract_target','session','$.extract_phase_at',?,'$.queued_at',?)
			WHERE task_id=? AND capture_phase='saved' AND archive_state<>'deleted' AND extract_result_unknown=0
			AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=? AND extract_phase IN ('not_required','awaiting_capture','debouncing')`,
			batch, readyAt, stamp, stamp, item.ID, item.Attempts)); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE extract_batch_id=? AND kind='capture_qa' AND `+unifiedFlushPending,
			batch).Scan(&count); err != nil {
			return err
		}
		ready = readyAt == "" || readyAt <= stamp || threshold > 0 && count >= threshold
		if !ready {
			return nil
		}
		return execSQL(ctx, tx, `UPDATE messages SET extract_phase='queued',extract_ready_at=''
			WHERE extract_batch_id=? AND extract_phase='debouncing' AND extract_result_unknown=0`, batch)
	})
	return
}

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
		var batch string
		e := tx.QueryRowContext(ctx, `SELECT extract_batch_id FROM messages WHERE project_id=? AND dataset_id=? AND session_id=?
			AND `+unifiedFlushPending+` ORDER BY event_at,row_id LIMIT 1`, project, dataset, session).Scan(&batch)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if batch == "" {
			batch = rand.Text()
		}
		res, e := tx.ExecContext(ctx, `UPDATE messages SET extract_batch_id=?,extract_phase='queued',extract_ready_at='',
			meta_json=json_set(meta_json,'$.extract_target','session_end','$.extract_phase_at',?,'$.queued_at',?,'$.trigger_reason','session_end')
			WHERE project_id=? AND dataset_id=? AND session_id=? AND capture_phase='saved' AND archive_state<>'deleted'
			AND extract_result_unknown=0 AND entry_id<>'' AND kind IN ('capture_trace','capture_qa')
			AND (delivery_purpose<>'archive_only' OR archive_state='')
			AND ((extract_phase IN ('not_required','awaiting_capture') AND extract_batch_id='') OR (`+unifiedFlushPending+` AND extract_batch_id=?))`,
			batch, stamp, stamp, project, dataset, session, batch)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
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

func (s *Store) PromoteDueSessionExtractions(ctx context.Context, now time.Time) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE messages SET extract_phase='queued' WHERE extract_phase='debouncing' AND `+
			unifiedFlushPending+` AND extract_ready_at<=?`, FormatUTCMicro(now))
	})
}

func (s *Store) HasReadySessionFlushJobs(ctx context.Context, now time.Time) (ready bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE `+unifiedFlushPending+
		` AND extract_ready_at<=? AND `+unifiedInboxActiveProject+`)`, FormatUTCMicro(now)).Scan(&ready)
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
	rows, err := db.QueryContext(ctx, `SELECT entry_id,kind FROM messages WHERE `+unifiedExtractionBatch+
		` AND entry_id<>'' ORDER BY event_at,row_id`, p.ID, p.AttemptID, p.ProjectID, p.DatasetID)
	if err != nil {
		return err
	}
	defer rows.Close()
	p.EntryIDs, p.ToolEvidenceIDs = nil, nil
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return err
		}
		p.EntryIDs = append(p.EntryIDs, id)
		if kind == "capture_trace" {
			p.ToolEvidenceIDs = append(p.ToolEvidenceIDs, id)
		}
	}
	return rows.Err()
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
		return beginUnifiedExtractionRequest(ctx, tx, p)
	})
}

func beginUnifiedExtractionRequest(ctx context.Context, tx *sql.Tx, p SessionFlushJob) error {
	if err := checkUnifiedExtraction(ctx, tx, p, nil, false, true); err != nil {
		return err
	}
	return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_set(meta_json,'$.extract_request_started_at',?5)
		WHERE `+unifiedExtractionBatch+` AND extract_phase='claimed'`, p.ID, p.AttemptID, p.ProjectID, p.DatasetID, NowUTCMicro()))
}

func (s *Store) BeginSessionExtractionAttempt(ctx context.Context, p *SessionFlushJob) (bool, error) {
	if p == nil {
		return false, ErrInvalidArgument
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := loadUnifiedExtractionMembers(ctx, tx, p); err != nil || len(p.EntryIDs) == 0 {
			return err
		}
		return beginUnifiedExtractionRequest(ctx, tx, *p)
	})
	return len(p.EntryIDs) > 0 && err == nil, err
}

func (s *Store) CheckSessionExtractionWork(ctx context.Context, p SessionFlushJob) error {
	return s.checkUnifiedExtraction(ctx, p, p.EntryIDs, false, true)
}

func (s *Store) CheckSessionExtractionResult(ctx context.Context, p SessionFlushJob) error {
	return s.checkUnifiedExtraction(ctx, p, p.EntryIDs, false, false)
}

func (s *Store) CheckDocumentExtractionWork(ctx context.Context, p SessionFlushJob, docs []string) error {
	if len(docs) == 0 {
		return ErrForbidden
	}
	return s.checkUnifiedExtraction(ctx, p, docs, true, false)
}

func (s *Store) checkUnifiedExtraction(ctx context.Context, p SessionFlushJob, ids []string, documents, checkTool bool) error {
	return transact(ctx, s.Reader(), &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		return checkUnifiedExtraction(ctx, tx, p, ids, documents, checkTool)
	})
}

func checkUnifiedExtraction(ctx context.Context, db sqlReader, p SessionFlushJob, ids []string, documents, checkTool bool) error {
	var active bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND dataset_id=? AND kind='project'
		AND status='active' AND is_protected=0)`, p.ProjectID, p.DatasetID).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrForbidden
	}
	type member struct {
		entry, doc, agent, kind, purpose string
		automatic                        bool
	}
	members, err := queryList(ctx, db, func(row scanner) (m member, err error) {
		err = row.Scan(&m.entry, &m.doc, &m.agent, &m.kind, &m.purpose, &m.automatic)
		return
	}, `SELECT entry_id,coalesce(nullif(json_extract(meta_json,'$.document_id'),''),entry_id),agent_id,kind,delivery_purpose,
		coalesce(json_extract(meta_json,'$.policy_version'),'')<>'' AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')=''
		FROM messages WHERE `+unifiedExtractionBatch, p.ID, p.AttemptID, p.ProjectID, p.DatasetID)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		return ErrForbidden
	}
	checked := map[string]bool{}
	actors := map[string]bool{}
	toolEvidence := false
	for _, m := range members {
		if documents {
			checked[m.doc] = true
		} else {
			checked[m.entry] = true
		}
		if m.agent != "" {
			actors[m.agent] = actors[m.agent] || m.automatic
		} else if documents {
			return ErrForbidden
		}
		if checkTool && m.kind == "capture_trace" && m.purpose != "archive_only" {
			toolEvidence = true
		}
		if checkTool && m.kind == "capture_trace" && m.purpose == "archive_only" && m.automatic {
			return ErrToolGraphScopeRevoked
		}
	}
	for _, id := range ids {
		if id == "" || !checked[id] {
			return ErrForbidden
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

func (s *Store) WithSessionPublicationAuthorization(ctx context.Context, p SessionFlushJob, publish func() error) error {
	return s.withPublicationGuard(ctx, func() error { return s.CheckSessionExtractionResult(ctx, p) }, publish)
}

func (s *Store) WithDocumentPublicationAuthorization(ctx context.Context, p SessionFlushJob, ids []string, publish func() error) error {
	return s.withPublicationGuard(ctx, func() error { return s.CheckDocumentExtractionWork(ctx, p, ids) }, publish)
}

func (s *Store) MarkSessionExtractionDispatched(ctx context.Context, p SessionFlushJob) error {
	return s.markUnifiedExtractionPhase(ctx, p, "dispatched", "claimed", "$.extract_dispatched_at")
}

func (s *Store) MarkSessionExtractionEnginePhase(ctx context.Context, p SessionFlushJob, phase string) error {
	switch phase {
	case "engine_waiting":
		return s.markUnifiedExtractionPhase(ctx, p, phase, "dispatched", "$.extract_engine_waiting_at")
	case "engine_started":
		return s.markUnifiedExtractionPhase(ctx, p, phase, "engine_waiting", "$.extract_engine_started_at")
	default:
		return ErrInvalidArgument
	}
}

func (s *Store) markUnifiedExtractionPhase(ctx context.Context, p SessionFlushJob, phase, from, key string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkUnifiedExtraction(ctx, tx, p, nil, false, phase == "engine_started"); err != nil {
			return err
		}
		stamp := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET extract_phase=?5,
			meta_json=json_set(meta_json,?6,?7,'$.extract_phase_at',?7) WHERE `+unifiedExtractionBatch+
			` AND (extract_phase=?8 OR (extract_phase='dispatched' AND ?5='engine_started'))`,
			p.ID, p.AttemptID, p.ProjectID, p.DatasetID, phase, key, stamp, from))
	})
}

func (s *Store) SkipClaimedToolGraphExtraction(ctx context.Context, p SessionFlushJob) error {
	_, err := s.CompleteExtractionWithCatalog(ctx, p, "not_required", "", "", nil, false)
	return err
}

func (s *Store) DeferToolGraphBlockedExtraction(ctx context.Context, p SessionFlushJob) error {
	_, err := s.CompleteExtractionWithCatalog(ctx, p, "queued", "", "", nil, false)
	return err
}

func (s *Store) DeferTransientSessionExtraction(ctx context.Context, p SessionFlushJob, now time.Time, reason, run string) (bool, error) {
	retries := [...]time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}
	index := 0
	marker, _, _ := strings.Cut(p.LastError, ":")
	switch marker {
	case "transient_retry_1":
		index = 1
	case "transient_retry_2":
		index = 2
	case "transient_retry_3":
		return false, nil
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		codes := [...]string{"transient_retry_1", "transient_retry_2", "transient_retry_3"}
		return requireAffected(tx.ExecContext(ctx, `UPDATE messages SET extract_phase=CASE WHEN `+unifiedInboxActiveProject+
			` THEN 'retry_backoff' ELSE 'cancelled_project_removed' END,extract_ready_at=?5,
			meta_json=json_set(meta_json,'$.extract_error',?6,'$.extract_engine_run_id',?7),
			updated_at=?8 WHERE `+unifiedExtractionBatch,
			p.ID, p.AttemptID, p.ProjectID, p.DatasetID, FormatUTCMicro(now.Add(retries[index])), codes[index]+": "+reason, run, FormatUTCMicro(now)))
	})
	return err == nil, err
}

func (s *Store) CompleteExtractionWithCatalog(ctx context.Context, p SessionFlushJob, result, message, run string, covered []string, publish bool) (all bool, err error) {
	phase := result
	switch result {
	case "succeeded", "queued", "not_required":
	case "failed":
		phase = "failed_permanent"
	case "unknown":
		phase = "engine_started"
	default:
		return false, ErrInvalidArgument
	}
	raw, err := json.Marshal(covered)
	if err != nil {
		return false, err
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		if err := requireAffected(tx.ExecContext(ctx, `UPDATE messages SET
			extract_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
				WHEN ?5='succeeded' OR (?5='unknown' AND entry_id IN (SELECT value FROM json_each(?6))) THEN 'succeeded'
				WHEN ?5='unknown' THEN extract_phase ELSE ?7 END,
			extract_result_unknown=(?5='unknown' AND entry_id NOT IN (SELECT value FROM json_each(?6) WHERE value IS NOT NULL)
				AND `+unifiedInboxActiveProject+`),updated_at=?8,
			meta_json=json_set(meta_json,'$.extract_phase_at',?8,'$.extract_error',?9,
				'$.extract_error_at',CASE WHEN ?9<>'' THEN ?8 ELSE '' END,'$.extract_engine_run_id',?10,
				'$.extract_engine_result_at',CASE WHEN ?5='succeeded' OR entry_id IN (SELECT value FROM json_each(?6)) THEN ?8 ELSE '' END)
			WHERE `+unifiedExtractionBatch, p.ID, p.AttemptID, p.ProjectID, p.DatasetID, result, string(raw), phase, stamp, message, run)); err != nil {
			return err
		}
		var total, confirmed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE extract_phase='succeeded') FROM messages
			WHERE extract_batch_id=? AND extract_attempt_id=? AND project_id=? AND dataset_id=?`,
			p.ID, p.AttemptID, p.ProjectID, p.DatasetID).Scan(&total, &confirmed); err != nil {
			return err
		}
		all = confirmed > 0 && total == confirmed
		if publish && confirmed > 0 {
			return writeUnifiedCatalogPublish(ctx, tx, CanonicalUUID(p.DatasetID), p.ProjectID, "pending", "")
		}
		return nil
	})
	return all && err == nil, err
}

func (s *Store) MessageExtractionOutcome(ctx context.Context, item CaptureInboxItem) (phase string, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT CASE WHEN extract_result_unknown=1 THEN 'unknown'
		WHEN extract_phase='failed_permanent' THEN 'failed' ELSE extract_phase END FROM messages
		WHERE task_id=? AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`, item.ID, item.Attempts).Scan(&phase)
	return phase, rowError(err)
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

func (s *Store) ReconcileUnknownSessionExtraction(ctx context.Context, item UnknownExtraction, covered, publish bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		if err := requireAffected(tx.ExecContext(ctx, `UPDATE messages SET
			extract_phase=CASE WHEN ?1 THEN 'succeeded' ELSE extract_phase END,extract_result_unknown=NOT ?1,
			meta_json=json_set(meta_json,'$.extract_checked_at',?2),updated_at=?2
			WHERE row_id=?3 AND extract_batch_id=?4 AND extract_attempt_id=?5 AND project_id=?6 AND dataset_id=?7
			AND archive_state<>'deleted' AND extract_result_unknown=1 AND `+unifiedInboxActiveProject,
			covered, stamp, item.RowID, item.BatchID, item.AttemptID, item.ProjectID, item.DatasetID)); err != nil {
			return err
		}
		if covered && publish {
			return writeUnifiedCatalogPublish(ctx, tx, CanonicalUUID(item.DatasetID), item.ProjectID, "pending", "")
		}
		return nil
	})
}

func (s *Store) ConfirmInterruptedSessionExtraction(ctx context.Context, head UnknownExtraction, rows []int64) error {
	ids, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		res, err := tx.ExecContext(ctx, `UPDATE messages SET extract_phase='failed_permanent',extract_result_unknown=0,updated_at=?1,
			meta_json=json_set(json_remove(meta_json,'$.reminder_ignored_at','$.reminder_fingerprint'),'$.extract_checked_at',?1,
				'$.extract_error','interrupted_by_restart','$.extract_error_at',?1,'$.extract_failed_phase',extract_phase)
			WHERE extract_batch_id=?2 AND extract_attempt_id=?3 AND project_id=?4 AND dataset_id=?5 AND extract_result_unknown=1
			AND row_id IN (SELECT value FROM json_each(?6)) AND archive_state<>'deleted' AND `+unifiedInboxActiveProject,
			stamp, head.BatchID, head.AttemptID, head.ProjectID, head.DatasetID, string(ids))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != int64(len(rows)) {
			return ErrConflict
		}
		return err
	})
}

func (s *Store) ClaimNextSessionFlushExcludingDatasets(ctx context.Context, excluded []string) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, excluded, time.Now())
}

func (s *Store) ClaimNextSessionFlushExcludingDatasetsAt(ctx context.Context, excluded []string, now time.Time) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, excluded, now, SessionFlushQuantum{})
}

func (s *Store) GetSessionFlushJob(ctx context.Context, dataset, session string) (p SessionFlushJob, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,
		CASE WHEN extract_result_unknown=1 THEN 'unknown'
			WHEN extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') THEN 'processing'
			WHEN extract_phase IN ('queued','debouncing','retry_backoff') THEN 'pending'
			WHEN extract_phase='failed_permanent' THEN 'failed' ELSE extract_phase END,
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

func (s *Store) CompleteSessionExtraction(ctx context.Context, p SessionFlushJob, result, message, run string, covered []string) error {
	_, err := s.CompleteExtractionWithCatalog(ctx, p, result, message, run, covered, false)
	return err
}

func (s *Store) ListSessionFlushJobs(ctx context.Context, project, status string, limit int) ([]SessionFlushJob, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p SessionFlushJob, err error) {
		err = row.Scan(&p.ID, &p.AttemptID, &p.ProjectID, &p.DatasetID, &p.SessionID, &p.Status, &p.UpdatedAt)
		return
	}, `WITH batches AS (
		SELECT *,row_number() OVER (PARTITION BY extract_batch_id ORDER BY updated_at DESC,row_id DESC) AS rank,
		CASE WHEN extract_result_unknown=1 THEN 'unknown'
			WHEN extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') THEN 'processing'
			WHEN extract_phase IN ('queued','debouncing','retry_backoff') THEN 'pending'
			WHEN extract_phase='failed_permanent' THEN 'failed' ELSE extract_phase END AS job_status
		FROM messages WHERE extract_batch_id<>'' AND coalesce(json_extract(meta_json,'$.extract_target'),'session') IN ('session','session_end')
		AND (?1='' OR project_id=?1))
		SELECT extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,job_status,updated_at FROM batches
		WHERE rank=1 AND (?2='' OR job_status=?2) ORDER BY updated_at DESC,extract_batch_id LIMIT ?3`, project, status, pageLimit(limit))
}
