package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

func resolveSessionFlushProjectTx(ctx context.Context, tx *sql.Tx, projectID, datasetID string) (string, error) {
	if projectID == "" {
		var resolved string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM registered_projects WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) ORDER BY (dataset_id=?) DESC,id LIMIT 1`, datasetID, datasetID).Scan(&resolved); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("project for dataset %s not found: %w", datasetID, ErrNotFound)
			}
			return "", err
		}
		return resolved, nil
	}
	projectExists, err := projectMatchesDatasetTx(ctx, tx, projectID, datasetID)
	if err != nil {
		return "", err
	}
	if !projectExists {
		return "", fmt.Errorf("project %s removed or dataset mismatched: %w", projectID, ErrNotFound)
	}
	return projectID, nil
}

const SessionFlushAgingThreshold = 15 * time.Minute
const SessionFlushContinuationAgingThreshold = 5 * time.Minute

// SessionFlushQuantum bounds the size of a single claimed slice and configures
// anti-starvation aging thresholds for new vs. in-progress batches.
type SessionFlushQuantum struct {
	MaxQAs                     int
	MaxEntries                 int
	MaxBytes                   int
	AgingThreshold             time.Duration
	ContinuationAgingThreshold time.Duration
}

func DefaultSessionFlushQuantum() SessionFlushQuantum {
	return SessionFlushQuantum{
		MaxQAs:                     16,
		MaxEntries:                 48,
		MaxBytes:                   48 * 1024,
		AgingThreshold:             SessionFlushAgingThreshold,
		ContinuationAgingThreshold: SessionFlushContinuationAgingThreshold,
	}
}

func normalizeSessionFlushQuantum(q SessionFlushQuantum) SessionFlushQuantum {
	def := DefaultSessionFlushQuantum()
	if q.MaxQAs <= 0 {
		q.MaxQAs = def.MaxQAs
	}
	if q.MaxEntries <= 0 {
		q.MaxEntries = def.MaxEntries
	}
	if q.MaxBytes <= 0 {
		q.MaxBytes = def.MaxBytes
	}
	if q.AgingThreshold <= 0 {
		q.AgingThreshold = def.AgingThreshold
	}
	if q.ContinuationAgingThreshold <= 0 {
		q.ContinuationAgingThreshold = def.ContinuationAgingThreshold
	}
	return q
}

// Successful automatic, manual and final session extractions all start this cooldown.
const SessionImproveCooldown = 24 * time.Hour

func (s *Store) ClaimNextSessionFlushExcludingDatasets(ctx context.Context, excludedDatasets []string) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, excludedDatasets, time.Now())
}

func (s *Store) ClaimNextSessionFlushExcludingDatasetsAt(ctx context.Context, excludedDatasets []string, now time.Time) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, excludedDatasets, now, DefaultSessionFlushQuantum())
}

func (s *Store) ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx context.Context, excludedDatasets []string, now time.Time, quantum SessionFlushQuantum) (SessionFlushJob, error) {
	if len(excludedDatasets) == 0 {
		return s.claimSessionFlushWhere(ctx, now, quantum, "", nil)
	}
	placeholders := make([]string, len(excludedDatasets))
	args := make([]any, len(excludedDatasets))
	for i, ds := range excludedDatasets {
		placeholders[i] = "?"
		args[i] = CatalogIdentityKey(ds)
	}
	return s.claimSessionFlushWhere(ctx, now, quantum, " AND memlane_catalog_identity(sf.dataset_id) NOT IN ("+strings.Join(placeholders, ",")+")", args)
}

func (s *Store) ClaimNextSessionFlushInDatasets(ctx context.Context, datasets []string) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushInDatasetsAt(ctx, datasets, time.Now())
}

func (s *Store) ClaimNextSessionFlushInDatasetsAt(ctx context.Context, datasets []string, now time.Time) (SessionFlushJob, error) {
	return s.ClaimNextSessionFlushInDatasetsWithQuantum(ctx, datasets, now, DefaultSessionFlushQuantum())
}

func (s *Store) ClaimNextSessionFlushInDatasetsWithQuantum(ctx context.Context, datasets []string, now time.Time, quantum SessionFlushQuantum) (SessionFlushJob, error) {
	if len(datasets) == 0 {
		return SessionFlushJob{}, ErrNotFound
	}
	placeholders := make([]string, len(datasets))
	args := make([]any, len(datasets))
	for i, ds := range datasets {
		placeholders[i] = "?"
		args[i] = CatalogIdentityKey(ds)
	}
	return s.claimSessionFlushWhere(ctx, now, quantum, " AND memlane_catalog_identity(sf.dataset_id) IN ("+strings.Join(placeholders, ",")+")", args)
}

const unresolvedSessionBatchPhases = `('queued','debouncing','claimed','dispatched','engine_waiting','engine_started')`

const extractionActive = `('claimed','dispatched','engine_waiting','engine_started')`
const batchMaxSliceSQL = `SELECT MAX(x.extract_slice_index) FROM capture_messages x
 WHERE x.extract_batch_id<>'' AND x.extract_batch_id=`

const transientSessionRetry = `extract_error GLOB 'transient_retry_[123]: *'`

const extractionWaiting = `('queued','debouncing')`
const batchStatus = `CASE WHEN extract_result_unknown<>0 THEN 'unknown'
 WHEN extract_work_phase IN ` + extractionActive + ` THEN 'processing'
 WHEN extract_work_phase IN ` + extractionWaiting + ` THEN 'pending' ELSE extract_work_phase END`
const batchRows = `SELECT extract_batch_id AS id,project_id,dataset_id,session_id,` + batchStatus + ` AS status,
 MAX(extract_error) AS last_error,MAX(extract_error_at) AS last_error_at,MAX(extract_attempts) AS attempts,
 0 AS rerun_requested,COALESCE(MAX(CASE WHEN ` + transientSessionRetry + ` THEN extract_ready_at END),MIN(extract_ready_at)) AS ready_at,COALESCE(MIN(NULLIF(extract_first_queued_at,'')),'') AS first_queued_at,
 SUM(extract_target='session' AND kind='capture_qa') AS pending_qa_count,MIN(created_at) AS created_at,MAX(extract_work_phase_at) AS updated_at,
 MAX(extract_attempt_id) AS attempt_id,
 COALESCE(MIN(NULLIF(extract_queued_at,'')),'') AS queued_at,
 MAX(extract_trigger_reason) AS trigger_reason,
 MAX(extract_slice_index) AS slice_index,
 MAX(extract_last_progress_at) AS last_progress_at
 FROM capture_work_messages WHERE extract_batch_id<>'' AND extract_target IN ('session','session_end')
 GROUP BY extract_batch_id,project_id,dataset_id,session_id,` + batchStatus

func scanSessionFlushJob(row scanner) (SessionFlushJob, error) {
	var job SessionFlushJob
	var rerun int
	err := row.Scan(&job.ID, &job.ProjectID, &job.DatasetID, &job.SessionID, &job.Status,
		&job.LastError, &job.LastErrorAt, &job.Attempts, &rerun, &job.ReadyAt, &job.FirstQueuedAt,
		&job.PendingQACount, &job.CreatedAt, &job.UpdatedAt, &job.AttemptID,
		&job.QueuedAt, &job.TriggerReason, &job.SliceIndex, &job.LastProgressAt)
	job.RerunRequested = rerun != 0
	return job, rowError(err)
}

func getSessionFlushJobByID(ctx context.Context, db sqlReader, id string) (SessionFlushJob, error) {
	return scanSessionFlushJob(db.QueryRowContext(ctx, `SELECT * FROM (`+batchRows+`) WHERE id=?
	 ORDER BY status='processing' DESC,status='pending' DESC,status='unknown' DESC,updated_at DESC LIMIT 1`, id))
}

func getSessionFlushJobByAttempt(ctx context.Context, db sqlReader, batchID, attemptID string) (SessionFlushJob, error) {
	return scanSessionFlushJob(db.QueryRowContext(ctx, `SELECT extract_batch_id AS id,project_id,dataset_id,session_id,`+batchStatus+` AS status,
	 MAX(extract_error) AS last_error,MAX(extract_error_at) AS last_error_at,MAX(extract_attempts) AS attempts,
	 0 AS rerun_requested,COALESCE(MAX(CASE WHEN `+transientSessionRetry+` THEN extract_ready_at END),MIN(extract_ready_at)) AS ready_at,COALESCE(MIN(NULLIF(extract_first_queued_at,'')),'') AS first_queued_at,
	 SUM(extract_target='session' AND kind='capture_qa') AS pending_qa_count,MIN(created_at) AS created_at,MAX(extract_work_phase_at) AS updated_at,
	 extract_attempt_id AS attempt_id,
	 COALESCE(MIN(NULLIF(extract_queued_at,'')),'') AS queued_at,
	 MAX(extract_trigger_reason) AS trigger_reason,
	 MAX(extract_slice_index) AS slice_index,
	 MAX(extract_last_progress_at) AS last_progress_at
	 FROM capture_work_messages
	 WHERE extract_batch_id=? AND extract_attempt_id=? AND extract_target IN ('session','session_end')
	 GROUP BY extract_batch_id,project_id,dataset_id,session_id,extract_attempt_id,`+batchStatus+`
	 ORDER BY status='processing' DESC,status='pending' DESC,status='unknown' DESC,updated_at DESC LIMIT 1`, batchID, attemptID))
}

func (s *Store) GetSessionFlushJob(ctx context.Context, datasetID, sessionID string) (SessionFlushJob, error) {
	return scanSessionFlushJob(s.db.QueryRowContext(ctx, `SELECT * FROM (`+batchRows+`) WHERE dataset_id=? AND session_id=?
	 ORDER BY status='processing' DESC,status='pending' DESC,status='unknown' DESC,updated_at DESC,id DESC LIMIT 1`, datasetID, sessionID))
}

// ScheduleSessionMaterial coalesces confirmed captures. Non-empty ready times identify
// automatic batches; an empty ready time records an explicit flush or retry.
func (s *Store) ScheduleSessionMaterial(ctx context.Context, item CaptureInboxItem, now time.Time, fallback time.Duration, threshold int) (ready bool, err error) {
	if now.IsZero() {
		now = time.Now()
	}
	stamp := FormatUTCMicro(now)
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		var attempts int
		var status, phase, target, eventAt, userID, purpose string
		var manual bool
		err := tx.QueryRowContext(ctx, `SELECT attempts,status,extract_work_phase,extract_target,event_at,user_id,delivery_purpose,archive_manual_requested_at<>''
		 FROM capture_work_messages WHERE id=? AND id<>'' AND capture_phase='saved' AND COALESCE(entry_id,'')<>''
		 AND `+projectDatasetMatchSQL, item.ID, item.ProjectID, item.DatasetID).Scan(&attempts, &status, &phase, &target, &eventAt, &userID, &purpose, &manual)
		if err != nil {
			return rowError(err)
		}
		if attempts != item.Attempts || status != "processing" {
			return ErrConflict
		}
		toolGraphEnabled, err := projectToolGraphEnabledTx(ctx, tx, item.ProjectID)
		if err != nil {
			return err
		}
		isQA := item.Kind == "capture_qa"
		if !isQA {
			if purpose != "tool_evidence" || !toolGraphEnabled {
				return nil
			}
			// Most tools belong to an unfinished turn. Only late delivery for an
			// already closed turn can change the number of eligible entries.
			var hasAnswer bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages
			 WHERE dataset_id=? AND session_id=? AND project_id=? AND agent_id=? AND user_id=?
			 AND kind='capture_qa' AND event_at>=? AND extract_target='session'
			 AND extract_work_phase IN `+extractionWaiting+`)`,
				item.DatasetID, item.SessionID, item.ProjectID, item.AgentID, userID, eventAt).Scan(&hasAnswer)
			if err != nil || !hasAnswer {
				return err
			}
		}
		// An early SessionEnd already queued this QA. Expose its real extraction
		// phase once saved, without reopening a previously claimed attempt.
		if isQA && target == "session_end" {
			res, err := tx.ExecContext(ctx, `UPDATE conversation SET extract_target='session'
			 WHERE record_kind='message' AND id=? AND id<>'' AND session_end_phase='awaiting_capture'
			 AND extract_work_phase IN `+extractionWaiting, item.ID)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			ready = n > 0
			return err
		}
		if isQA && (target != "" || phase != "awaiting_capture" && phase != "queued" && phase != "historical_unknown") {
			return nil
		}
		// A retry or recovery can clear the slice number. Attempts still seal the batch.
		batch, err := scanSessionFlushJob(tx.QueryRowContext(ctx, `SELECT sf.* FROM (`+batchRows+`) sf
		 WHERE sf.dataset_id=? AND sf.session_id=? AND sf.project_id=? AND sf.status='pending'
		 AND NOT EXISTS (
		   SELECT 1 FROM capture_work_messages x
		   WHERE x.extract_batch_id=sf.id
		     AND (x.extract_slice_index>0 OR x.extract_attempts>0 OR x.extract_work_phase NOT IN `+extractionWaiting+`)
		 )
		 ORDER BY sf.first_queued_at,sf.id LIMIT 1`, item.DatasetID, item.SessionID, item.ProjectID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if batch.ID == "" {
			if !isQA {
				return nil
			}
			batch = SessionFlushJob{ID: "flush:" + rand.Text(), FirstQueuedAt: stamp, ReadyAt: FormatUTCMicro(now.Add(fallback))}
		}
		if isQA {
			if err := execSQL(ctx, tx, `UPDATE conversation SET extract_work_phase='debouncing',extract_work_phase_at=?,
			 extract_ready_at=?,extract_first_queued_at=?,extract_batch_id=?,extract_target='session',
			 extract_trigger_reason=CASE WHEN extract_trigger_reason='' THEN 'debouncing' ELSE extract_trigger_reason END
			 WHERE record_kind='message' AND id=?`,
				stamp, batch.ReadyAt, batch.FirstQueuedAt, batch.ID, item.ID); err != nil {
				return err
			}
			batch.PendingQACount++
		}
		deadline := batch.ReadyAt
		reason := "debouncing"
		if manual {
			deadline = ""
			reason = "manual"
		} else if deadline != "" {
			deadline, reason, err = automaticSessionReadyAt(ctx, tx, item, batch, stamp, threshold, toolGraphEnabled)
			if err != nil {
				return err
			}
		} else {
			reason = batch.TriggerReason
			if reason == "" {
				reason = "manual"
			}
		}
		ready = deadline == "" || deadline <= stamp
		phase = "debouncing"
		if ready {
			phase = "queued"
			if reason == "debouncing" || reason == "" {
				if deadline == "" {
					reason = "manual"
				} else {
					reason = "fallback_24h"
				}
			}
			return execSQL(ctx, tx, `UPDATE conversation SET extract_work_phase=?,extract_work_phase_at=?,extract_ready_at=?,
			 extract_queued_at=CASE WHEN extract_queued_at='' THEN ? ELSE extract_queued_at END,
			 extract_trigger_reason=?
			 WHERE record_kind='message' AND extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
			 AND NOT (`+transientSessionRetry+`)
		 AND (extract_work_phase<>? OR extract_ready_at<>? OR extract_queued_at='' OR extract_trigger_reason<>?)`,
				phase, stamp, deadline, stamp, reason, batch.ID, phase, deadline, reason)
		}
		return execSQL(ctx, tx, `UPDATE conversation SET extract_work_phase=?,extract_work_phase_at=?,extract_ready_at=?,
		 extract_trigger_reason=?
		 WHERE record_kind='message' AND extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
		 AND NOT (`+transientSessionRetry+`)
		 AND (extract_work_phase<>? OR extract_ready_at<>? OR extract_trigger_reason<>?)`,
			phase, stamp, deadline, reason, batch.ID, phase, deadline, reason)
	})
	return
}

func automaticSessionReadyAt(ctx context.Context, tx *sql.Tx, item CaptureInboxItem, batch SessionFlushJob, stamp string, threshold int, toolGraphEnabled bool) (string, string, error) {
	deadline := batch.ReadyAt
	reason := "debouncing"
	if threshold > 0 && deadline > stamp {
		needed := threshold - batch.PendingQACount
		if needed > 0 && toolGraphEnabled {
			var count int
			err := tx.QueryRowContext(ctx, `WITH closed_turns AS (`+closedTurnScope+` GROUP BY agent_id,user_id)
			 SELECT COUNT(*) FROM (SELECT 1 FROM conversation t JOIN closed_turns qa ON `+eligibleToolEvidence+` LIMIT ?)`,
				batch.ID, item.DatasetID, item.ProjectID, item.SessionID, batch.ID, needed).Scan(&count)
			if err != nil {
				return "", "", err
			}
			needed -= count
		}
		if needed <= 0 {
			deadline = stamp
			reason = "threshold_150"
		}
	}
	var last string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(extract_engine_result_at),'') FROM capture_messages
	 WHERE dataset_id=? AND project_id=? AND session_id=? AND kind='capture_qa' AND extract_work_phase='succeeded'
	 AND extract_target IN ('message','session','session_end')`, item.DatasetID, item.ProjectID, item.SessionID).Scan(&last)
	if err != nil {
		return "", "", err
	}
	if success, ok := ParseUTCMicro(last); ok {
		cooldownUntil := FormatUTCMicro(success.Add(SessionImproveCooldown))
		if cooldownUntil > deadline {
			deadline = cooldownUntil
			if deadline > stamp {
				reason = "cooldown_24h"
			}
		}
	}
	return deadline, reason, nil
}

func (s *Store) EnqueueSessionFlushJob(ctx context.Context, projectID, datasetID, sessionID string) (out SessionFlushJob, queued bool, err error) {
	if err = requireIDs(datasetID, sessionID); err != nil {
		return
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		project, err := resolveSessionFlushProjectTx(ctx, tx, projectID, datasetID)
		if err != nil {
			return err
		}
		toolGraphEnabled, err := projectToolGraphEnabledTx(ctx, tx, project)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		j, err := scanSessionFlushJob(tx.QueryRowContext(ctx, `SELECT * FROM (`+batchRows+`)
		 WHERE dataset_id=? AND session_id=? AND project_id=? AND status IN ('pending','processing','unknown')
		 ORDER BY status='pending' DESC,status='processing' DESC,updated_at DESC LIMIT 1`, datasetID, sessionID, project))
		if err == nil {
			out = j
			res, updErr := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages
			 SET extract_work_phase='queued',extract_work_phase_at=?,extract_ready_at='',
			 extract_queued_at=CASE WHEN extract_queued_at='' THEN ? ELSE extract_queued_at END,
			 extract_trigger_reason='session_end'
			 WHERE capture_messages.record_kind='message'
			 AND dataset_id=? AND session_id=? AND project_id=?
			 AND extract_batch_id<>'' AND extract_target IN ('session','session_end')
			 AND extract_work_phase IN `+extractionWaiting+` AND extract_result_unknown=0
			 AND NOT (`+transientSessionRetry+`)
			 AND (extract_work_phase<>'queued' OR extract_ready_at<>'' OR extract_queued_at='')
			 AND `+captureWorkAllowed, now, now, datasetID, sessionID, project)
			if updErr != nil {
				return updErr
			}
			n, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			if n > 0 {
				out.ReadyAt = ""
				if out.QueuedAt == "" {
					out.QueuedAt = now
				}
				out.TriggerReason = "session_end"
				queued = true
				return nil
			}
			if j.Status == "pending" && j.ReadyAt == "" {
				return nil
			}
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		id := "flush:" + rand.Text()
		res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET project_id=?,extract_target='session_end',session_end_phase=extract_work_phase,
		 extract_batch_id=?,extract_work_phase='queued',extract_work_phase_at=?,extract_first_queued_at=?,extract_queued_at=?,extract_trigger_reason='session_end',extract_ready_at='',
		 extract_attempt_id='',extract_attempts=0
		 WHERE capture_messages.record_kind='message' AND rowid=(SELECT m.message_row_id FROM capture_messages m WHERE dataset_id=? AND session_id=? AND (m.delivery_purpose<>'archive_only' OR m.archive_manual_requested_at<>'') AND m.archive_state<>'deleted'
		   AND `+captureWorkAllowed+`
		   AND (m.kind<>'capture_trace' OR (? AND m.delivery_purpose<>'archive_only'))
		   AND m.delivery_purpose<>'tool_evidence' AND project_id IN ('',?) AND (receipt_status<>'' OR status IN ('pending','processing','succeeded'))
		   AND extract_target='' AND extract_work_phase IN ('not_required','historical_unknown','awaiting_capture')
		   AND NOT EXISTS (SELECT 1 FROM capture_messages a WHERE a.dataset_id=m.dataset_id AND a.session_id=m.session_id
		    AND a.project_id=? AND a.extract_target='session_end' AND a.message_row_id>=m.message_row_id)
		   ORDER BY (kind='capture_qa') DESC,updated_at DESC,message_row_id DESC LIMIT 1)`,
			project, id, now, now, now, datasetID, sessionID, toolGraphEnabled, project, project)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		out, err = getSessionFlushJobByID(ctx, tx, id)
		queued = err == nil
		return err
	})
	return
}

const closedTurnScope = `SELECT agent_id,user_id,MAX(event_at) AS last_answer FROM capture_messages
	 WHERE extract_batch_id<>'' AND extract_batch_id=? AND kind='capture_qa' AND archive_state='available'
	 AND COALESCE(entry_id,'')<>'' AND TRIM(COALESCE(json_extract(payload_json,'$.content.answer'),''))<>''`

const eligibleToolEvidence = `t.record_kind='message' AND t.dataset_id=? AND t.project_id=? AND t.session_id=? AND t.agent_id=qa.agent_id AND t.user_id=qa.user_id
	 AND t.kind='capture_trace' AND t.delivery_purpose='tool_evidence' AND t.archive_state='available'
	 AND t.receipt_status='saved' AND COALESCE(t.entry_id,'')<>'' AND t.extract_result_unknown=0
	 AND (t.extract_work_phase IN ('not_required','failed') OR
	      t.extract_target='message' AND t.extract_work_phase='queued')
	 AND (t.extract_batch_id='' OR t.extract_batch_id=?)
	 AND t.event_at<=qa.last_answer
	 AND NOT EXISTS(SELECT 1 FROM capture_messages late WHERE late.dataset_id=t.dataset_id
	  AND late.session_id=t.session_id AND late.agent_id=t.agent_id AND late.user_id=t.user_id
	  AND late.kind='capture_trace' AND late.delivery_purpose='tool_evidence' AND late.archive_state='available'
	  AND late.receipt_status='saved' AND late.extract_work_phase<>'succeeded' AND late.event_at>qa.last_answer
	  AND (late.receipt_updated_at,late.message_row_id)<(t.receipt_updated_at,t.message_row_id))`

// pinToolEvidenceTx attaches confirmed tool evidence to the current QA attempt.
// Evidence is limited to the leading trace prefix through the last final answer.
func pinToolEvidenceTx(ctx context.Context, tx *sql.Tx, job SessionFlushJob, target, now string, sliceIndex int) error {
	enabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
	if err != nil || !enabled {
		return err
	}
	return execSQL(ctx, tx, `WITH closed_turns AS (`+closedTurnScope+` AND extract_attempt_id=? GROUP BY agent_id,user_id)
	UPDATE conversation AS t SET extract_work_phase='claimed',extract_work_phase_at=?,extract_claimed_at=?,
	 extract_target=?,extract_batch_id=?,extract_attempt_id=?,extract_ready_at=?,extract_slice_index=?,extract_attempts=extract_attempts+1,
	 extract_request_started_at='',extract_dispatched_at='',extract_checked_at='',extract_engine_waiting_at='',
	 extract_engine_started_at='',extract_engine_result_at='',extract_engine_run_id='',extract_error='',extract_error_at=''
	FROM closed_turns qa WHERE `+eligibleToolEvidence,
		job.ID, job.AttemptID, now, now, target, job.ID, job.AttemptID, job.ReadyAt, sliceIndex, job.DatasetID, job.ProjectID, job.SessionID, job.ID)
}

func loadExtractionEntryIDs(ctx context.Context, tx *sql.Tx, job *SessionFlushJob) error {
	job.EntryIDs = job.EntryIDs[:0]
	job.ToolEvidenceIDs = job.ToolEvidenceIDs[:0]
	toolGraphEnabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
	if err != nil {
		return err
	}
	type member struct {
		id                           string
		trace, evidence, archiveOnly bool
	}
	rows, err := queryList(ctx, tx, func(row scanner) (member, error) {
		var m member
		err := row.Scan(&m.id, &m.trace, &m.evidence, &m.archiveOnly)
		return m, err
	}, `SELECT entry_id,kind='capture_trace',delivery_purpose='tool_evidence',delivery_purpose='archive_only'
	 FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?
	 AND extract_work_phase='claimed' AND extract_result_unknown=0
	 AND COALESCE(entry_id,'')<>'' ORDER BY message_row_id`, job.ID, job.AttemptID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.trace && (!toolGraphEnabled || row.archiveOnly) {
			continue
		}
		job.EntryIDs = append(job.EntryIDs, row.id)
		if row.trace && row.evidence {
			job.ToolEvidenceIDs = append(job.ToolEvidenceIDs, row.id)
		}
	}
	return nil
}

const blockedToolTrace = `(kind='capture_trace' AND (? OR delivery_purpose='archive_only'))`

func detachBlockedToolTracesTx(ctx context.Context, tx *sql.Tx, now string, enabled bool, where string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, `UPDATE conversation SET `+archiveToolEvidence+`, `+resetExtractionWork+`
	 WHERE record_kind='message' AND extract_result_unknown=0 AND `+blockedToolTrace+` AND `+where,
		append([]any{now, !enabled}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type flushCandidate struct {
	Job                SessionFlushJob
	BatchMaxSliceIndex int
	QACount            int
	QABytes            int
	EligibleTraceCount int
	EligibleTraceBytes int
}

type quantumRow struct {
	RowID        int64
	Kind         string
	AgentID      string
	UserID       string
	EventAt      string
	PayloadBytes int
}

type quantumTrace struct {
	AgentID      string
	UserID       string
	EventAt      string
	PayloadBytes int
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func candidateWaitSince(c flushCandidate) string {
	base := firstNonEmpty(c.Job.QueuedAt, c.Job.ReadyAt, c.Job.FirstQueuedAt, c.Job.CreatedAt)
	if c.Job.LastProgressAt > base {
		return c.Job.LastProgressAt
	}
	return base
}

func candidateStarvationClass(c flushCandidate, now time.Time, policy SessionFlushQuantum) int {
	policy = normalizeSessionFlushQuantum(policy)
	threshold := policy.AgingThreshold
	if c.BatchMaxSliceIndex > 0 {
		threshold = policy.ContinuationAgingThreshold
	}
	waitSince := candidateWaitSince(c)
	if waitSince == "" {
		return 1
	}
	cutoff := FormatUTCMicro(now.Add(-threshold))
	if waitSince <= cutoff {
		return 0
	}
	return 1
}

func candidateSizeTier(c flushCandidate, policy SessionFlushQuantum) int {
	policy = normalizeSessionFlushQuantum(policy)
	totalEntries := c.QACount + c.EligibleTraceCount
	totalBytes := c.QABytes + c.EligibleTraceBytes
	if c.QACount <= 4 && totalEntries <= 20 && totalBytes <= 24*1024 {
		return 0
	}
	if c.QACount <= policy.MaxQAs && totalEntries <= policy.MaxEntries && totalBytes <= policy.MaxBytes {
		return 1
	}
	return 2
}

func candidateWorkUnits(c flushCandidate) int {
	totalBytes := c.QABytes + c.EligibleTraceBytes
	return c.QACount + c.EligibleTraceCount/4 + totalBytes/6000
}

func compareFlushCandidates(a, b flushCandidate, now time.Time, policy SessionFlushQuantum) int {
	sa := candidateStarvationClass(a, now, policy)
	sb := candidateStarvationClass(b, now, policy)
	if sa != sb {
		if sa < sb {
			return -1
		}
		return 1
	}
	wa := candidateWaitSince(a)
	wb := candidateWaitSince(b)
	if sa == 0 {
		if wa != wb {
			if wa < wb {
				return -1
			}
			return 1
		}
		if a.Job.CreatedAt != b.Job.CreatedAt {
			if a.Job.CreatedAt < b.Job.CreatedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Job.ID, b.Job.ID)
	}
	ta := candidateSizeTier(a, policy)
	tb := candidateSizeTier(b, policy)
	if ta != tb {
		if ta < tb {
			return -1
		}
		return 1
	}
	ua := candidateWorkUnits(a)
	ub := candidateWorkUnits(b)
	if ua != ub {
		if ua < ub {
			return -1
		}
		return 1
	}
	if wa != wb {
		if wa < wb {
			return -1
		}
		return 1
	}
	if a.Job.CreatedAt != b.Job.CreatedAt {
		if a.Job.CreatedAt < b.Job.CreatedAt {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Job.ID, b.Job.ID)
}

func selectBestFlushCandidate(candidates []flushCandidate, now time.Time, policy SessionFlushQuantum) (flushCandidate, bool) {
	if len(candidates) == 0 {
		return flushCandidate{}, false
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if compareFlushCandidates(c, best, now, policy) < 0 {
			best = c
		}
	}
	return best, true
}

func selectQuantumRows(rows []quantumRow, traces []quantumTrace, policy SessionFlushQuantum) []quantumRow {
	if len(rows) == 0 {
		return nil
	}
	policy = normalizeSessionFlushQuantum(policy)
	type ownerKey struct {
		agentID, userID string
	}
	// Both trace lists are ordered by event time. Keep a per-owner cursor so
	// each trace is budgeted once, with the first QA that closes its turn.
	type turnTrace struct {
		eventAt string
		bytes   int
		bound   *quantumRow
	}
	boundByOwner := make(map[ownerKey][]turnTrace)
	newByOwner := make(map[ownerKey][]turnTrace)
	for i := range rows {
		r := &rows[i]
		if r.Kind == "capture_trace" {
			key := ownerKey{r.AgentID, r.UserID}
			boundByOwner[key] = append(boundByOwner[key], turnTrace{r.EventAt, r.PayloadBytes, r})
		}
	}
	for _, tr := range traces {
		key := ownerKey{tr.AgentID, tr.UserID}
		newByOwner[key] = append(newByOwner[key], turnTrace{tr.EventAt, tr.PayloadBytes, nil})
	}
	var selected []quantumRow
	qaCount, entryCount, totalBytes := 0, 0, 0
	for _, r := range rows {
		if r.Kind != "capture_qa" {
			continue
		}
		key := ownerKey{r.AgentID, r.UserID}
		addEntries, addBytes := 1, r.PayloadBytes
		var attached []quantumRow
		for _, byOwner := range []map[ownerKey][]turnTrace{boundByOwner, newByOwner} {
			pending := byOwner[key]
			for len(pending) > 0 && pending[0].eventAt <= r.EventAt {
				tr := pending[0]
				addEntries++
				addBytes += tr.bytes
				if tr.bound != nil {
					attached = append(attached, *tr.bound)
				}
				pending = pending[1:]
			}
			byOwner[key] = pending
		}
		if qaCount > 0 && (qaCount+1 > policy.MaxQAs || entryCount+addEntries > policy.MaxEntries || totalBytes+addBytes > policy.MaxBytes) {
			return selected
		}
		selected = append(selected, r)
		selected = append(selected, attached...)
		qaCount++
		entryCount += addEntries
		totalBytes += addBytes
	}
	if qaCount > 0 {
		// Once all QAs fit, use remaining capacity for unmatched bound traces.
		selectedIDs := make(map[int64]bool, len(selected))
		for _, r := range selected {
			selectedIDs[r.RowID] = true
		}
		for _, r := range rows {
			if r.Kind != "capture_trace" || selectedIDs[r.RowID] {
				continue
			}
			if entryCount+1 <= policy.MaxEntries && totalBytes+r.PayloadBytes <= policy.MaxBytes {
				selected = append(selected, r)
				entryCount++
				totalBytes += r.PayloadBytes
			}
		}
		return selected
	}
	// Legacy or partially reconciled batches can have only evidence left.
	for _, r := range rows {
		if len(selected) > 0 && (len(selected)+1 > policy.MaxEntries || totalBytes+r.PayloadBytes > policy.MaxBytes) {
			break
		}
		selected = append(selected, r)
		totalBytes += r.PayloadBytes
	}
	return selected
}

const candidateEligibleTraces = `WITH closed_turns AS (
	  SELECT agent_id,user_id,MAX(event_at) AS last_answer FROM capture_work_messages
	  WHERE extract_batch_id=? AND extract_work_phase IN ` + extractionWaiting + ` AND extract_result_unknown=0
	    AND kind='capture_qa' AND archive_state='available' AND COALESCE(entry_id,'')<>''
	    AND TRIM(COALESCE(json_extract(payload_json,'$.content.answer'),''))<>''
	  GROUP BY agent_id,user_id
	)
	SELECT t.agent_id,t.user_id,t.event_at,LENGTH(CAST(t.payload_json AS BLOB)) AS payload_bytes
	FROM conversation t JOIN closed_turns qa ON ` + eligibleToolEvidence

func loadCandidateEligibleTracesTx(ctx context.Context, tx *sql.Tx, c flushCandidate) ([]quantumTrace, error) {
	return queryList(ctx, tx, func(row scanner) (quantumTrace, error) {
		var tr quantumTrace
		err := row.Scan(&tr.AgentID, &tr.UserID, &tr.EventAt, &tr.PayloadBytes)
		return tr, err
	}, candidateEligibleTraces+` ORDER BY t.event_at ASC,t.message_row_id ASC`,
		c.Job.ID, c.Job.DatasetID, c.Job.ProjectID, c.Job.SessionID, c.Job.ID)
}

func (s *Store) claimSessionFlushWhere(ctx context.Context, nowTime time.Time, quantum SessionFlushQuantum, extraWhere string, extraArgs []any) (job SessionFlushJob, err error) {
	if nowTime.IsZero() {
		nowTime = time.Now()
	}
	quantum = normalizeSessionFlushQuantum(quantum)
	now := FormatUTCMicro(nowTime)
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		args := append(append([]any{}, extraArgs...), now)
		// FIFO is based on the start of the whole batch, including completed
		// slices. Its ordering must survive retry and crash requeue.
		for {
			candidates, err := queryList(ctx, tx, func(row scanner) (flushCandidate, error) {
				var c flushCandidate
				var rerun int
				err := row.Scan(
					&c.Job.ID, &c.Job.ProjectID, &c.Job.DatasetID, &c.Job.SessionID, &c.Job.Status,
					&c.Job.LastError, &c.Job.LastErrorAt, &c.Job.Attempts, &rerun, &c.Job.ReadyAt, &c.Job.FirstQueuedAt,
					&c.Job.PendingQACount, &c.Job.CreatedAt, &c.Job.UpdatedAt, &c.Job.AttemptID,
					&c.Job.QueuedAt, &c.Job.TriggerReason, &c.Job.SliceIndex, &c.Job.LastProgressAt,
					&c.BatchMaxSliceIndex, &c.QACount, &c.QABytes, &c.EligibleTraceCount, &c.EligibleTraceBytes,
				)
				c.Job.RerunRequested = rerun != 0
				return c, err
			}, `WITH open_batches AS (
			 SELECT DISTINCT extract_batch_id AS id FROM capture_messages
			 WHERE extract_batch_id<>'' AND extract_target IN ('session','session_end')
			  AND ((extract_result_unknown=0 AND extract_work_phase IN `+unresolvedSessionBatchPhases+`) OR (extract_result_unknown<>0 AND extract_checked_at='' AND extract_reminder_ignored_at=''))
			 ), batch_summary AS (
			 SELECT x.extract_batch_id AS id,
			  COALESCE(MIN(NULLIF(extract_first_queued_at,'')),MIN(created_at)) AS batch_start,
			  COALESCE(MIN(CASE WHEN kind='capture_qa' THEN message_row_id END),MIN(message_row_id)) AS first_row,
			  COUNT(*) FILTER (WHERE extract_work_phase IN `+extractionWaiting+` AND extract_result_unknown=0 AND kind='capture_qa') AS qa_count,
			  COALESCE(SUM(LENGTH(CAST(payload_json AS BLOB))) FILTER (WHERE extract_work_phase IN `+extractionWaiting+` AND extract_result_unknown=0 AND kind='capture_qa'),0) AS qa_bytes,
			  COUNT(*) FILTER (WHERE extract_work_phase IN `+extractionWaiting+` AND extract_result_unknown=0 AND kind='capture_trace') AS trace_count,
			  COALESCE(SUM(LENGTH(CAST(payload_json AS BLOB))) FILTER (WHERE extract_work_phase IN `+extractionWaiting+` AND extract_result_unknown=0 AND kind='capture_trace'),0) AS trace_bytes
			 FROM open_batches b CROSS JOIN capture_messages x
			 WHERE x.extract_batch_id<>'' AND x.extract_batch_id=b.id
			 GROUP BY x.extract_batch_id
			 )
			 SELECT sf.*, COALESCE((`+batchMaxSliceSQL+`sf.id),0), bs.qa_count, bs.qa_bytes, bs.trace_count, bs.trace_bytes
			 FROM (`+batchRows+`) sf JOIN batch_summary bs ON bs.id=sf.id
			 WHERE sf.status='pending'`+extraWhere+` AND (sf.ready_at='' OR sf.ready_at<=?)
			 AND NOT EXISTS(SELECT 1 FROM tool_graph_jobs WHERE dataset_id=sf.dataset_id AND `+unresolvedToolGraphBatches+`)
			 AND EXISTS (SELECT 1 FROM registered_projects p WHERE p.id=sf.project_id
			  AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(sf.dataset_id))
			 AND NOT EXISTS(SELECT 1 FROM capture_messages m WHERE m.dataset_id=sf.dataset_id AND m.session_id=sf.session_id
			  AND m.project_id=sf.project_id AND m.status IN ('pending','processing','failed') AND m.receipt_status<>'saved'
			  AND m.last_error NOT LIKE '%engine_session_scope_requires_review%')
			 AND NOT EXISTS(SELECT 1 FROM capture_messages m WHERE m.dataset_id=sf.dataset_id
			  AND m.extract_work_phase IN `+extractionActive+` AND m.extract_result_unknown=0)
			 AND NOT EXISTS(SELECT 1 FROM capture_messages m WHERE m.dataset_id=sf.dataset_id AND m.session_id=sf.session_id
			  AND m.extract_result_unknown<>0 AND m.extract_checked_at='' AND m.extract_reminder_ignored_at=''
			  AND m.extract_target IN ('session','session_end') AND m.extract_work_phase IN `+extractionActive+`)
			 AND NOT EXISTS(SELECT 1 FROM capture_messages m WHERE m.extract_batch_id<>'' AND m.extract_batch_id=sf.id
			  AND (m.extract_work_phase='failed' OR (m.extract_result_unknown<>0 AND m.extract_checked_at='' AND m.extract_reminder_ignored_at='')))
			 AND NOT EXISTS(SELECT 1 FROM capture_messages m JOIN batch_summary earlier ON earlier.id=m.extract_batch_id
			  WHERE m.dataset_id=sf.dataset_id AND m.project_id=sf.project_id AND m.session_id=sf.session_id
			  AND m.extract_batch_id<>'' AND m.extract_batch_id<>sf.id AND m.extract_target IN ('session','session_end')
			  AND (earlier.batch_start,earlier.first_row)<(bs.batch_start,bs.first_row)
			  AND ((m.extract_result_unknown=0 AND m.extract_work_phase IN `+unresolvedSessionBatchPhases+`) OR (m.extract_result_unknown<>0 AND m.extract_checked_at='' AND m.extract_reminder_ignored_at='')))`, args...)
			if err != nil {
				return err
			}
			if len(candidates) == 0 {
				return nil
			}
			toolGraphCache := make(map[string]bool, len(candidates))
			for i := range candidates {
				enabled, ok := toolGraphCache[candidates[i].Job.ProjectID]
				if !ok {
					enabled, err = projectToolGraphEnabledTx(ctx, tx, candidates[i].Job.ProjectID)
					if err != nil {
						return err
					}
					toolGraphCache[candidates[i].Job.ProjectID] = enabled
				}
				if enabled {
					c := &candidates[i]
					var count, bytes int
					err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(payload_bytes),0) FROM (`+candidateEligibleTraces+`)`,
						c.Job.ID, c.Job.DatasetID, c.Job.ProjectID, c.Job.SessionID, c.Job.ID).Scan(&count, &bytes)
					if err != nil {
						return err
					}
					c.EligibleTraceCount += count
					c.EligibleTraceBytes += bytes
				}
			}
			candidate, ok := selectBestFlushCandidate(candidates, nowTime, quantum)
			if !ok {
				return nil
			}
			enabled := toolGraphCache[candidate.Job.ProjectID]
			removed, err := detachBlockedToolTracesTx(ctx, tx, now, enabled,
				`extract_batch_id=? AND extract_work_phase IN `+extractionWaiting, candidate.Job.ID)
			if err != nil {
				return err
			}
			var retryAttempt string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(NULLIF(extract_attempt_id,'')),'')
			 FROM capture_work_messages WHERE extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
			 AND extract_result_unknown=0`, candidate.Job.ID).Scan(&retryAttempt); err != nil {
				return err
			}
			waitingRows, err := queryList(ctx, tx, func(row scanner) (quantumRow, error) {
				var qr quantumRow
				err := row.Scan(&qr.RowID, &qr.Kind, &qr.AgentID, &qr.UserID, &qr.EventAt, &qr.PayloadBytes)
				return qr, err
			}, `SELECT message_row_id,kind,agent_id,user_id,event_at,LENGTH(CAST(payload_json AS BLOB))
			 FROM capture_work_messages
			 WHERE extract_batch_id<>'' AND extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
			 AND extract_result_unknown=0 AND NOT `+blockedToolTrace+`
			 AND (?='' OR extract_attempt_id=?)
			 ORDER BY (kind='capture_qa') DESC,event_at ASC,message_row_id ASC`, candidate.Job.ID, !enabled, retryAttempt, retryAttempt)
			if err != nil {
				return err
			}
			if len(waitingRows) == 0 {
				if removed > 0 {
					continue
				}
				return nil
			}
			var traces []quantumTrace
			if enabled {
				traces, err = loadCandidateEligibleTracesTx(ctx, tx, candidate)
				if err != nil {
					return err
				}
			}
			selected := waitingRows
			if retryAttempt == "" {
				selected = selectQuantumRows(waitingRows, traces, quantum)
			}
			if len(selected) == 0 {
				return nil
			}
			sliceIndex := candidate.BatchMaxSliceIndex + 1
			attempt := rand.Text()
			placeholders := make([]string, len(selected))
			updateArgs := make([]any, 0, len(selected)+6)
			updateArgs = append(updateArgs, now, now, attempt, sliceIndex, now, candidate.Job.ID)
			for i, r := range selected {
				placeholders[i] = "?"
				updateArgs = append(updateArgs, r.RowID)
			}
			res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase='claimed',extract_work_phase_at=?,
			 extract_claimed_at=?,extract_request_started_at='',extract_dispatched_at='',extract_checked_at='',extract_engine_waiting_at='',extract_engine_started_at='',extract_engine_result_at='',extract_engine_run_id='',
			 extract_attempt_id=?,extract_slice_index=?,extract_attempts=extract_attempts+1,
			 extract_queued_at=CASE WHEN extract_queued_at='' THEN COALESCE(NULLIF(extract_ready_at,''),?) ELSE extract_queued_at END,
			 extract_trigger_reason=CASE WHEN extract_trigger_reason IN ('','debouncing') THEN CASE WHEN extract_ready_at='' THEN 'manual' ELSE 'fallback_24h' END ELSE extract_trigger_reason END
			 WHERE capture_messages.record_kind='message' AND extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
			 AND extract_result_unknown=0 AND message_row_id IN (`+strings.Join(placeholders, ",")+`) AND `+captureWorkAllowed, updateArgs...)
			if err != nil {
				return err
			}
			claimed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if claimed == 0 {
				if removed > 0 {
					continue
				}
				return nil
			}
			job, err = getSessionFlushJobByAttempt(ctx, tx, candidate.Job.ID, attempt)
			if err != nil {
				return err
			}
			if retryAttempt == "" {
				if err := pinToolEvidenceTx(ctx, tx, job, "session", now, sliceIndex); err != nil {
					return err
				}
			}
			return loadExtractionEntryIDs(ctx, tx, &job)
		}
	})
	if err == nil && job.ID == "" {
		err = ErrNotFound
	}
	return
}

func (s *Store) BeginSessionExtractionRequest(ctx context.Context, job SessionFlushJob) error {
	var skipped bool
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		enabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
		if err != nil {
			return err
		}
		// A historical /ingest job can be claimed before its policy changes.
		res, err := tx.ExecContext(ctx, `UPDATE conversation SET `+archiveToolGraphTrace+`, `+resetExtractionWork+`
		 WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND extract_work_phase='claimed'
		 AND extract_request_started_at='' AND extract_result_unknown=0
		 AND (`+storedCaptureExtractMode+`)='tool_graph' AND (? OR delivery_purpose='archive_only')`, now, job.ID, job.AttemptID, !enabled)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		skipped = n > 0
		if err != nil || skipped {
			return err
		}
		return beginSessionExtractionRequestTx(ctx, tx, job, now)
	})
	if err == nil && skipped {
		return ErrToolGraphExtractionSkipped
	}
	return err
}

func beginSessionExtractionRequestTx(ctx context.Context, tx *sql.Tx, job SessionFlushJob, now string) error {
	return requireAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_request_started_at=?
	 WHERE capture_messages.record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND extract_result_unknown=0 AND extract_work_phase='claimed'
	 AND `+projectDatasetMatchSQL, now, job.ID, job.AttemptID, job.ProjectID, job.DatasetID))
}

// BeginSessionExtractionAttempt fixes the member list at the request boundary.
func (s *Store) BeginSessionExtractionAttempt(ctx context.Context, job *SessionFlushJob) (bool, error) {
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		enabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
		if err != nil {
			return err
		}
		const unstarted = `extract_batch_id=? AND extract_attempt_id=? AND extract_work_phase='claimed' AND extract_request_started_at=''`
		if _, err := detachBlockedToolTracesTx(ctx, tx, now, enabled, unstarted, job.ID, job.AttemptID); err != nil {
			return err
		}
		if err := loadExtractionEntryIDs(ctx, tx, job); err != nil {
			return err
		}
		if len(job.EntryIDs) == 0 {
			return execSQL(ctx, tx, `UPDATE conversation SET `+resetExtractionWork+` WHERE record_kind='message'
			 AND extract_result_unknown=0 AND COALESCE(entry_id,'')='' AND `+unstarted, now, job.ID, job.AttemptID)
		}
		return beginSessionExtractionRequestTx(ctx, tx, *job, now)
	})
	return err == nil && len(job.EntryIDs) > 0, err
}

// CheckSessionExtractionWork rechecks the still-active lease without advancing its phase.
func (s *Store) CheckSessionExtractionWork(ctx context.Context, job SessionFlushJob) error {
	return s.checkSessionExtractionWork(ctx, job, true)
}

// CheckSessionExtractionResult rechecks the lease and ACL for an issued model
// request. Changing the tool setting applies to future outbound requests.
func (s *Store) CheckSessionExtractionResult(ctx context.Context, job SessionFlushJob) error {
	return s.checkSessionExtractionWork(ctx, job, false)
}

func (s *Store) checkSessionExtractionWork(ctx context.Context, job SessionFlushJob, checkToolEgress bool) error {
	return s.readTx(ctx, func(tx *sql.Tx) error {
		project, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM registered_projects
			WHERE id=? AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)`, job.ProjectID, job.DatasetID))
		if errors.Is(err, ErrNotFound) {
			return ErrForbidden
		}
		if err != nil {
			return err
		}
		enabled := true
		if checkToolEgress {
			enabled, err = projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
			if err != nil {
				return err
			}
		}
		type member struct {
			entry, agent       string
			blocked, automatic bool
		}
		data, err := json.Marshal(job.EntryIDs)
		if err != nil {
			return err
		}
		members, err := queryList(ctx, tx, func(row scanner) (m member, err error) {
			err = row.Scan(&m.entry, &m.agent, &m.blocked, &m.automatic)
			return
		}, `SELECT entry_id,agent_id,`+blockedToolTrace+`,delivery_policy_version<>'' AND archive_manual_requested_at=''
			FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?
			AND extract_work_phase IN `+extractionActive+` AND extract_result_unknown=0 AND archive_state<>'deleted'
			AND project_id=? AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)
			AND entry_id IN (SELECT value FROM json_each(?))`, !enabled, job.ID, job.AttemptID, job.ProjectID, job.DatasetID, string(data))
		if err != nil {
			return err
		}
		entries := make(map[string]bool, len(members))
		actors := make(map[string]bool)
		for _, m := range members {
			if checkToolEgress && m.blocked {
				return ErrToolGraphScopeRevoked
			}
			entries[m.entry] = true
			if m.agent != "" {
				actors[m.agent] = actors[m.agent] || m.automatic
			}
		}
		for _, id := range job.EntryIDs {
			if !entries[id] {
				return ErrForbidden
			}
		}
		for actor, automatic := range actors {
			acl, err := evaluateACL(ctx, tx, "project", job.ProjectID, actor, project)
			if err != nil {
				return err
			}
			if acl.Access != AccessMaintain || automatic && !acl.CanAutoProcess {
				return ErrForbidden
			}
		}
		return nil
	})
}

// WithSessionPublicationAuthorization serializes the final lease and ACL
// check with gateway mutations until the native publication transaction returns.
func (s *Store) WithSessionPublicationAuthorization(ctx context.Context, job SessionFlushJob, publish func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.CheckSessionExtractionResult(ctx, job); err != nil {
		return err
	}
	return publish()
}

// CheckDocumentExtractionWork checks the active document lease and current ACLs.
func (s *Store) CheckDocumentExtractionWork(ctx context.Context, job SessionFlushJob, docIDs []string) error {
	if len(docIDs) == 0 {
		return ErrForbidden
	}
	return s.readTx(ctx, func(tx *sql.Tx) error {
		project, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM registered_projects
			WHERE id=? AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)`, job.ProjectID, job.DatasetID))
		if errors.Is(err, ErrNotFound) {
			return ErrForbidden
		}
		if err != nil {
			return err
		}
		if IsProtectedProject(project.Name, project.DatasetName) || IsProtectedProject(project.ID, project.DatasetID) {
			return ErrForbidden
		}
		type member struct {
			doc, agent string
			automatic  bool
		}
		members, err := queryList(ctx, tx, func(row scanner) (m member, err error) {
			err = row.Scan(&m.doc, &m.agent, &m.automatic)
			return
		}, `SELECT COALESCE(NULLIF(document_id,''),entry_id,''),agent_id,delivery_policy_version<>'' AND archive_manual_requested_at=''
			FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?
			AND extract_work_phase IN `+extractionActive+` AND extract_result_unknown=0 AND archive_state<>'deleted'
			AND project_id=? AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)`,
			job.ID, job.AttemptID, job.ProjectID, job.DatasetID)
		if err != nil {
			return err
		}
		docs := make(map[string]bool, len(members))
		actors := make(map[string]bool)
		for _, m := range members {
			if m.agent == "" {
				return ErrForbidden
			}
			docs[m.doc] = true
			actors[m.agent] = actors[m.agent] || m.automatic
		}
		for _, id := range docIDs {
			if id == "" || !docs[id] {
				return ErrForbidden
			}
		}
		for actor, automatic := range actors {
			acl, err := evaluateACL(ctx, tx, "project", job.ProjectID, actor, project)
			if err != nil {
				return err
			}
			if acl.Access != AccessMaintain || automatic && !acl.CanAutoProcess {
				return ErrForbidden
			}
		}
		return nil
	})
}

// WithDocumentPublicationAuthorization serializes the final ACL and lease
// check with mutations until publication returns.
func (s *Store) WithDocumentPublicationAuthorization(ctx context.Context, job SessionFlushJob, docIDs []string, publish func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.CheckDocumentExtractionWork(ctx, job, docIDs); err != nil {
		return err
	}
	return publish()
}

func (s *Store) MarkSessionExtractionDispatched(ctx context.Context, job SessionFlushJob) error {
	now := NowUTCMicro()
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase='dispatched',
		 extract_work_phase_at=?,extract_dispatched_at=? WHERE capture_messages.record_kind='message' AND extract_batch_id=? AND extract_attempt_id=?
		 AND extract_result_unknown=0 AND extract_work_phase='claimed'
		 AND `+projectDatasetMatchSQL, now, now, job.ID, job.AttemptID, job.ProjectID, job.DatasetID))
	})
}

func (s *Store) MarkSessionExtractionEnginePhase(ctx context.Context, job SessionFlushJob, phase string) error {
	if phase != "engine_waiting" && phase != "engine_started" {
		return ErrInvalidArgument
	}
	now := NowUTCMicro()
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if phase == "engine_started" {
			var hasTrace, hasArchivedTrace bool
			if err := tx.QueryRowContext(ctx, `SELECT count(*)>0,count(*) FILTER (WHERE delivery_purpose='archive_only')>0
			 FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=? AND kind='capture_trace'
			 AND extract_work_phase IN `+extractionActive+` AND extract_result_unknown=0`,
				job.ID, job.AttemptID).Scan(&hasTrace, &hasArchivedTrace); err != nil {
				return err
			}
			if hasTrace || len(job.ToolEvidenceIDs) > 0 {
				enabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
				if err != nil {
					return err
				}
				if !enabled || hasArchivedTrace {
					return ErrToolGraphScopeRevoked
				}
			}
		}
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase=?,extract_work_phase_at=?,
		 extract_engine_waiting_at=CASE WHEN ?='engine_waiting' THEN ? ELSE extract_engine_waiting_at END,
		 extract_engine_started_at=CASE WHEN ?='engine_started' THEN ? ELSE extract_engine_started_at END
		 WHERE capture_messages.record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND extract_result_unknown=0
		 AND (extract_work_phase='dispatched' OR (extract_work_phase='engine_waiting' AND ?='engine_started'))
		 AND `+projectDatasetMatchSQL, phase, now, phase, now, phase, now, job.ID, job.AttemptID, phase, job.ProjectID, job.DatasetID))
	})
}

func completeSessionExtractionTx(ctx context.Context, tx *sql.Tx, job SessionFlushJob, result, errText, runID string, covered []string) error {
	now := NowUTCMicro()
	toolGraphEnabled := true
	if result == "queued" {
		var err error
		toolGraphEnabled, err = projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
		if err != nil {
			return err
		}
	}
	coveredJSON := "[]"
	if len(covered) > 0 {
		data, err := json.Marshal(covered)
		if err != nil {
			return err
		}
		coveredJSON = string(data)
	}
	// SQLite evaluates the old phase for every assignment. Uncovered members stay
	// attached to this attempt and retain their last confirmed execution phase.
	// A fully covered immediate batch continues through normal inbox finalization.
	// For a partial receipt with an error, this transaction closes the confirmed
	// inbox members because the caller stops at the unconfirmed result.
	if err := requireAffected(tx.ExecContext(ctx, `WITH members AS (
	  SELECT message_row_id AS rowid, CASE WHEN EXISTS
	    (SELECT 1 FROM json_each(?) WHERE value=CASE WHEN capture_messages.kind='document'
	      THEN COALESCE(NULLIF(capture_messages.document_id,''),capture_messages.entry_id)
	      ELSE capture_messages.entry_id END) THEN 'succeeded'
	    WHEN ? IN ('failed','queued') AND `+blockedToolTrace+` THEN 'not_required'
	    WHEN ?='succeeded' AND (extract_target<>'session_end' OR kind='capture_qa' AND COALESCE(entry_id,'')<>'') THEN 'unknown'
	    ELSE ? END AS result
	  FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?
	    AND extract_work_phase IN `+extractionActive+` AND extract_result_unknown=0
	 )
	 UPDATE conversation AS m SET
	 extract_work_phase=CASE WHEN NOT (`+projectDatasetMatchSQL+`) THEN 'cancelled_project_removed'
	    WHEN members.result='unknown' THEN m.extract_work_phase ELSE members.result END,
	 extract_result_unknown=CASE WHEN (`+projectDatasetMatchSQL+`) AND members.result='unknown' THEN 1 ELSE 0 END,
	 extract_reminder_ignored_at='',extract_reminder_ignored_fingerprint='',
	 status=CASE WHEN m.extract_target='message' AND (`+projectDatasetMatchSQL+`) THEN
	   CASE WHEN members.result='unknown' THEN 'unconfirmed'
	     WHEN members.result='succeeded' AND ?='unknown' AND EXISTS(SELECT 1 FROM members unresolved WHERE unresolved.result<>'succeeded')
	       THEN 'succeeded' ELSE m.status END
	   ELSE m.status END,
	 extract_failed_phase=CASE WHEN members.result='failed' THEN m.extract_work_phase ELSE '' END,
	 extract_work_phase_at=?,extract_error=CASE WHEN members.result='succeeded' THEN ''
	   WHEN members.result='unknown' AND ?='' THEN 'engine coverage unconfirmed'
	   WHEN members.result='queued' AND m.`+transientSessionRetry+` THEN m.extract_error ELSE ? END,
	 extract_error_at=CASE WHEN members.result IN ('unknown','failed') THEN ? ELSE '' END,
	 extract_engine_result_at=CASE WHEN members.result='succeeded' OR ?='succeeded' THEN ? ELSE m.extract_engine_result_at END,
	 extract_engine_run_id=?,
	 extract_attempt_id=CASE WHEN members.result='queued' AND
	   NOT (m.`+transientSessionRetry+`) AND
	   (?='' OR EXISTS(SELECT 1 FROM members detached WHERE detached.result='not_required')) THEN '' ELSE m.extract_attempt_id END,
	 extract_slice_index=CASE WHEN members.result='queued' THEN 0 ELSE m.extract_slice_index END
	 FROM members WHERE m.record_kind='message' AND m.rowid=members.rowid`,
		coveredJSON, result, !toolGraphEnabled, result, result, job.ID, job.AttemptID,
		job.ProjectID, job.DatasetID, job.ProjectID, job.DatasetID, job.ProjectID, job.DatasetID, result, now, errText, errText, now, result, now, runID, runID)); err != nil {
		return err
	}
	if result == "failed" || result == "queued" {
		_, err := detachBlockedToolTracesTx(ctx, tx, now, toolGraphEnabled,
			`extract_batch_id=? AND extract_attempt_id=? AND extract_work_phase='not_required'`, job.ID, job.AttemptID)
		return err
	}
	return nil
}

// DeferTransientSessionExtraction records a retry with the same pinned members.
// The existing error and readiness fields retain the retry budget across claims and restarts.
func (s *Store) DeferTransientSessionExtraction(ctx context.Context, job SessionFlushJob, now time.Time, reason, runID string) (bool, error) {
	var trigger string
	var delay time.Duration
	switch marker, _, _ := strings.Cut(job.LastError, ":"); marker {
	case "transient_retry_1":
		trigger, delay = "transient_retry_2", 2*time.Minute
	case "transient_retry_2":
		trigger, delay = "transient_retry_3", 10*time.Minute
	case "transient_retry_3":
		// An exhausted attempt still has to settle project removal.
	default:
		trigger, delay = "transient_retry_1", 30*time.Second
	}
	deferred := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		matches, err := projectMatchesDatasetTx(ctx, tx, job.ProjectID, job.DatasetID)
		if err != nil {
			return err
		}
		if !matches {
			deferred = true
			return execSQL(ctx, tx, `UPDATE conversation SET
				status=CASE WHEN extract_target='message' AND status='processing' THEN 'cancelled_project_removed' ELSE status END,
				updated_at=?,
				extract_work_phase='cancelled_project_removed',extract_work_phase_at=?,extract_ready_at=''
				WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=?
				AND extract_target IN ('session','session_end','message') AND extract_result_unknown=0
				AND (extract_work_phase='cancelled_project_removed' OR extract_work_phase IN `+extractionActive+`)`,
				FormatUTCMicro(now), FormatUTCMicro(now), job.ID, job.AttemptID)
		}
		if trigger == "" {
			return nil
		}
		deferred = true
		if err := requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET extract_ready_at=?,extract_error=?
			WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=?
			AND extract_target IN ('session','session_end','message') AND extract_result_unknown=0
			AND extract_work_phase IN `+extractionActive, FormatUTCMicro(now.Add(delay)), trigger+": "+reason, job.ID, job.AttemptID)); err != nil {
			return err
		}
		if err := completeSessionExtractionTx(ctx, tx, job, "queued", reason, runID, nil); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE conversation SET status='pending',updated_at=?
			WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND extract_target='message' AND id<>''
			AND status='processing' AND extract_work_phase='queued' AND extract_result_unknown=0
			AND extract_ready_at=? AND `+transientSessionRetry,
			FormatUTCMicro(now), job.ID, job.AttemptID, FormatUTCMicro(now.Add(delay)))
	})
	return deferred && err == nil, err
}

func (s *Store) CompleteSessionExtraction(ctx context.Context, job SessionFlushJob, result, errText, runID string, covered []string) error {
	_, err := s.CompleteExtractionWithCatalog(ctx, job, result, errText, runID, covered, false)
	return err
}

// CompleteExtractionWithCatalog reports whether the committed attempt confirmed every pinned member.
func (s *Store) CompleteExtractionWithCatalog(ctx context.Context, job SessionFlushJob, result, errText, runID string, covered []string, publish bool) (allConfirmed bool, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := completeSessionExtractionTx(ctx, tx, job, result, errText, runID, covered); err != nil {
			return err
		}
		if result != "succeeded" && (result != "unknown" || len(covered) == 0) {
			return nil
		}
		var total, confirmed int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN extract_work_phase='succeeded' THEN 1 END)
		 FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?`, job.ID, job.AttemptID).Scan(&total, &confirmed); err != nil {
			return err
		}
		allConfirmed = confirmed > 0 && confirmed == total
		// New material may have crossed the threshold while this improve was running.
		// Keep explicitly requested batches (empty ready_at) eligible immediately.
		if result == "succeeded" || allConfirmed {
			if err := applySessionCooldownTx(ctx, tx, job); err != nil {
				return err
			}
		}
		if !publish || confirmed == 0 {
			return nil
		}
		active, err := projectMatchesDatasetTx(ctx, tx, job.ProjectID, job.DatasetID)
		if err != nil || !active {
			return err
		}
		return upsertCatalogPublishStateTx(ctx, tx, job.DatasetID, job.ProjectID, "pending", "")
	})
	return err == nil && allConfirmed, err
}

func applySessionCooldownTx(ctx context.Context, tx *sql.Tx, job SessionFlushJob) error {
	var last string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(extract_engine_result_at),'') FROM capture_messages
	 WHERE extract_batch_id<>'' AND extract_batch_id=? AND extract_attempt_id=? AND kind='capture_qa' AND extract_work_phase='succeeded'`, job.ID, job.AttemptID).Scan(&last)
	if err != nil || last == "" {
		return err
	}
	success, ok := ParseUTCMicro(last)
	if !ok {
		return ErrInvalidArgument
	}
	// Record progress on any remaining un-claimed slices of the same batch so
	// they yield to shorter sessions and start the continuation aging clock.
	if err := execSQL(ctx, tx, `UPDATE conversation SET extract_last_progress_at=?
	 WHERE record_kind='message' AND extract_batch_id=? AND extract_work_phase IN `+extractionWaiting+`
	 AND extract_attempt_id=''`, last, job.ID); err != nil {
		return err
	}
	until := FormatUTCMicro(success.Add(SessionImproveCooldown))
	return execSQL(ctx, tx, `UPDATE conversation SET extract_work_phase='debouncing',extract_work_phase_at=?,extract_ready_at=?,extract_trigger_reason='cooldown_24h'
	 WHERE record_kind='message' AND project_id=? AND dataset_id=? AND session_id=? AND extract_batch_id<>?
	 AND extract_work_phase IN `+extractionWaiting+`
	 AND extract_target='session' AND NOT (`+transientSessionRetry+`)
	 AND extract_ready_at<>'' AND extract_ready_at<?`, last, until, job.ProjectID, job.DatasetID, job.SessionID, job.ID, until)
}

// MessageExtractionOutcome returns the durable outcome for the caller's write claim.
func (s *Store) MessageExtractionOutcome(ctx context.Context, item CaptureInboxItem) (string, error) {
	var phase string
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN extract_result_unknown<>0 THEN 'unknown' ELSE extract_work_phase END
	 FROM capture_messages WHERE id=? AND id<>'' AND attempts=?`, item.ID, item.Attempts).Scan(&phase)
	return phase, rowError(err)
}

func (s *Store) RetrySessionFlushJob(ctx context.Context, id string) (out SessionFlushJob, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM capture_work_messages
		 WHERE extract_batch_id=? AND extract_work_phase='failed' AND extract_result_unknown=0 LIMIT 1`, id).Scan(&projectID); err != nil {
			return rowError(err)
		}
		enabled, err := projectToolGraphEnabledTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		removed, err := detachBlockedToolTracesTx(ctx, tx, now, enabled, `extract_batch_id=? AND extract_work_phase='failed'`, id)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase='queued',extract_work_phase_at=?,
		 extract_ready_at='',extract_queued_at=?,extract_trigger_reason='retry',extract_slice_index=0,
		 extract_attempt_id=CASE WHEN ? THEN '' ELSE extract_attempt_id END,extract_error='',extract_error_at='',extract_failed_phase=''
		 WHERE capture_messages.record_kind='message' AND extract_batch_id=? AND extract_work_phase='failed' AND extract_result_unknown=0 AND `+captureWorkAllowed+`
		 AND EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=capture_messages.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(capture_messages.dataset_id))`, now, now, removed > 0, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 && removed > 0 {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		out, err = getSessionFlushJobByID(ctx, tx, id)
		return err
	})
	if err == nil && out.ID == "" {
		err = ErrNotFound
	}
	return
}

func (s *Store) ListSessionFlushJobs(ctx context.Context, projectID, status string, limit int) ([]SessionFlushJob, error) {
	query := `SELECT * FROM (` + batchRows + `) WHERE 1=1`
	var args []any
	if projectID != "" {
		query += " AND project_id=?"
		args = append(args, projectID)
	}
	if status != "" {
		query += " AND status=?"
		args = append(args, status)
	}
	return queryList(ctx, s.db, scanSessionFlushJob, query+" ORDER BY created_at DESC,id LIMIT ?", append(args, pageLimit(limit))...)
}

// PromoteDueSessionExtractions exposes eligible automatic batches even while a worker slot is busy.
func (s *Store) PromoteDueSessionExtractions(ctx context.Context, now time.Time) error {
	stamp := FormatUTCMicro(now)
	const due = `extract_target IN ('session','session_end') AND extract_work_phase='debouncing'
	 AND extract_ready_at<>'' AND extract_ready_at<=? AND ` + captureWorkAllowed
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages WHERE `+due+`)`, stamp).Scan(&exists); err != nil || !exists {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET extract_work_phase='queued',extract_work_phase_at=?,
		 extract_queued_at=CASE WHEN extract_queued_at='' THEN COALESCE(NULLIF(extract_ready_at,''),?) ELSE extract_queued_at END,
		 extract_trigger_reason=CASE WHEN extract_trigger_reason IN ('','debouncing') THEN 'fallback_24h' ELSE extract_trigger_reason END
		 WHERE capture_messages.record_kind='message' AND `+due, stamp, stamp, stamp)
	})
}

func (s *Store) HasPendingSessionFlushJobs(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_work_messages m WHERE extract_target IN ('session','session_end') AND extract_work_phase IN `+extractionWaiting+`
	 AND EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=m.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)))`).Scan(&exists)
	return exists, err
}

func (s *Store) HasReadySessionFlushJobs(ctx context.Context, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_work_messages m WHERE extract_target IN ('session','session_end') AND extract_work_phase IN `+extractionWaiting+`
	 AND (extract_ready_at='' OR extract_ready_at<=?)
	 AND EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=m.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)))`, FormatUTCMicro(now)).Scan(&exists)
	return exists, err
}

func (s *Store) RecoverStaleProcessing(ctx context.Context) (int, int, error) {
	return s.RecoverStaleProcessingBefore(ctx, "")
}

func (s *Store) RecoverStaleProcessingBefore(ctx context.Context, cutoff string) (inbox, extract int, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		active := `EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=capture_messages.project_id
		 AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(capture_messages.dataset_id))`
		now := NowUTCMicro()
		res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET status=CASE WHEN `+neverDispatchedRevokedTrace+` THEN 'succeeded'
		  WHEN `+active+` THEN 'pending' ELSE 'cancelled_project_removed' END,
		 capture_phase=CASE WHEN receipt_status='saved' THEN 'saved'
		  WHEN (`+neverDispatchedRevokedTrace+`) OR `+active+` THEN 'pending' ELSE 'cancelled_project_removed' END,
		 capture_phase_at=CASE WHEN receipt_status='saved' THEN capture_phase_at ELSE ? END,updated_at=?
		 WHERE capture_messages.record_kind='message' AND status='processing' AND (?='' OR updated_at<=?)`, now, now, cutoff, cutoff)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		inbox = int(n)
		res, err = tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET
		 extract_work_phase=CASE WHEN NOT `+active+` THEN 'cancelled_project_removed'
		 WHEN extract_work_phase='claimed' AND extract_request_started_at='' THEN 'queued' ELSE extract_work_phase END,
		 extract_result_unknown=((extract_work_phase<>'claimed' OR extract_request_started_at<>'') AND `+active+`),extract_work_phase_at=?,
		 extract_reminder_ignored_at='',extract_reminder_ignored_fingerprint='',
		 extract_attempt_id=CASE WHEN extract_work_phase='claimed' AND extract_request_started_at=''
		 AND extract_trigger_reason<>'retry' AND NOT (`+transientSessionRetry+`) THEN '' ELSE extract_attempt_id END,
		 extract_slice_index=CASE WHEN extract_work_phase='claimed' AND extract_request_started_at='' THEN 0 ELSE extract_slice_index END
		 WHERE capture_messages.record_kind='message' AND extract_work_phase IN `+extractionActive+` AND extract_result_unknown=0
		 AND (?='' OR extract_work_phase_at<=?)`, now, cutoff, cutoff)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		extract = int(n)
		if err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET status='unconfirmed'
		 WHERE capture_messages.record_kind='message' AND extract_target='message' AND extract_result_unknown<>0 AND status IN ('pending','processing')`)
	})
	return
}

// ClaimMessageExtraction pins the members of an immediate extraction to one attempt.
func (s *Store) ClaimMessageExtraction(ctx context.Context, items []CaptureInboxItem) (job SessionFlushJob, err error) {
	if len(items) == 0 {
		return job, ErrInvalidArgument
	}
	head := items[0]
	job = SessionFlushJob{
		ID: "extract:" + rand.Text(), AttemptID: rand.Text(),
		ProjectID: head.ProjectID, DatasetID: head.DatasetID, SessionID: head.SessionID,
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		toolGraphEnabled, err := projectToolGraphEnabledTx(ctx, tx, job.ProjectID)
		if err != nil {
			return err
		}
		var priorBatch, priorAttempt string
		err = tx.QueryRowContext(ctx, `SELECT extract_batch_id,extract_attempt_id,extract_trigger_reason,extract_queued_at,extract_error
			FROM capture_work_messages WHERE id=? AND `+retryableMessageExtraction, head.ID).
			Scan(&priorBatch, &priorAttempt, &job.TriggerReason, &job.QueuedAt, &job.LastError)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if priorBatch != "" {
			job.ID = priorBatch
			if strings.HasPrefix(job.LastError, "transient_retry_") {
				job.PreviousAttemptID = priorAttempt
			}
		}
		for _, item := range items {
			if item.ProjectID != job.ProjectID || item.DatasetID != job.DatasetID || item.SessionID != job.SessionID {
				return ErrInvalidArgument
			}
			if !toolGraphEnabled && item.Kind == "capture_trace" {
				continue
			}
			var entryID string
			err := tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase=
			 'claimed',extract_work_phase_at=?,extract_target='message',extract_batch_id=?,extract_attempt_id=?,
			 extract_claimed_at=?,extract_request_started_at='',extract_dispatched_at='',extract_checked_at='',extract_engine_waiting_at='',extract_engine_started_at='',
			 extract_error=CASE WHEN `+transientSessionRetry+` THEN extract_error ELSE '' END,extract_error_at='',
			 extract_attempts=extract_attempts+1
			 WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=? AND extract_result_unknown=0
			 AND extract_work_phase IN ('awaiting_capture','historical_unknown','queued','failed') AND extract_target<>'session_end'
			 AND extract_engine_result_at='' AND (?='' OR extract_batch_id=?) AND NOT `+blockedToolTrace+` AND `+projectDatasetMatchSQL+`
			 RETURNING COALESCE(entry_id,'')`, now, job.ID, job.AttemptID, now, item.ID, item.Attempts, priorBatch, priorBatch, !toolGraphEnabled, job.ProjectID, job.DatasetID).Scan(&entryID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			job.PendingQACount++
			if entryID != "" {
				job.EntryIDs = append(job.EntryIDs, entryID)
			}
		}
		if job.PendingQACount == 0 {
			return ErrNotFound
		}
		if head.Kind == "capture_qa" {
			if priorBatch == "" {
				if err := pinToolEvidenceTx(ctx, tx, job, "message", now, 0); err != nil {
					return err
				}
			} else if toolGraphEnabled {
				if err := execSQL(ctx, tx, `UPDATE conversation SET extract_work_phase='claimed',extract_work_phase_at=?,
					extract_claimed_at=?,extract_attempt_id=?,extract_attempts=extract_attempts+1,
					extract_request_started_at='',extract_dispatched_at='',extract_checked_at='',extract_engine_waiting_at='',
					extract_engine_started_at='',extract_engine_result_at='',extract_engine_run_id='',extract_error='',extract_error_at=''
					WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND kind='capture_trace'
					AND delivery_purpose='tool_evidence' AND archive_state='available' AND `+retryableMessageExtraction,
					now, now, job.AttemptID, priorBatch, priorAttempt); err != nil {
					return err
				}
			}
			return loadExtractionEntryIDs(ctx, tx, &job)
		}
		return nil
	})
	return
}

type UnknownExtraction struct {
	RowID                                                       int64
	BatchID, AttemptID, ProjectID, DatasetID, SessionID, UserID string
	EntryID, Kind, Target, Mode                                 string
}

func (s *Store) ListUnknownSessionExtractions(ctx context.Context, projectID string) ([]UnknownExtraction, error) {
	return queryList(ctx, s.db, func(row scanner) (item UnknownExtraction, err error) {
		err = row.Scan(&item.RowID, &item.BatchID, &item.AttemptID, &item.ProjectID, &item.DatasetID, &item.SessionID,
			&item.UserID, &item.EntryID, &item.Kind, &item.Target, &item.Mode)
		return
	}, `SELECT message_row_id,extract_batch_id,extract_attempt_id,project_id,dataset_id,session_id,
	 CASE WHEN json_valid(payload_json) THEN COALESCE(json_extract(payload_json,'$.engine_user_id'),'') ELSE '' END,
	 COALESCE(entry_id,''),kind,extract_target,
	 CASE WHEN json_valid(payload_json) THEN COALESCE(json_extract(payload_json,'$.extract_mode'),'') ELSE '' END AS extract_mode FROM capture_work_messages m
	 WHERE extract_result_unknown<>0 AND extract_batch_id<>'' AND extract_attempt_id<>''
	 AND (extract_target IN ('session','session_end') OR kind IN ('capture_qa','capture_trace'))
	 AND (?='' OR project_id=?) AND EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=m.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id))
	 ORDER BY extract_work_phase_at,message_row_id`, projectID, projectID)
}

func (s *Store) ReconcileUnknownSessionExtraction(ctx context.Context, item UnknownExtraction, covered, publish bool) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_checked_at=?,
		 extract_work_phase=CASE WHEN ? THEN 'succeeded' ELSE extract_work_phase END,
		 extract_work_phase_at=CASE WHEN ? THEN ? ELSE extract_work_phase_at END,
		 extract_engine_result_at=CASE WHEN ? THEN ? ELSE extract_engine_result_at END,
		 extract_result_unknown=NOT ?,extract_error=CASE WHEN ? THEN '' ELSE extract_error END,
		 extract_error_at=CASE WHEN ? THEN '' ELSE extract_error_at END,
		 status=CASE WHEN ? AND extract_target='message' THEN 'succeeded' ELSE status END
		 WHERE capture_messages.record_kind='message' AND rowid=? AND `+captureWorkAllowed+` AND extract_result_unknown<>0 AND extract_batch_id=? AND extract_attempt_id=?
		 AND `+projectDatasetMatchSQL, now, covered, covered, now, covered, now, covered, covered, covered, covered,
			item.RowID, item.BatchID, item.AttemptID, item.ProjectID, item.DatasetID)
		if err := requireAffected(res, err); err != nil {
			return err
		}
		if covered && item.Kind == "capture_qa" {
			job := SessionFlushJob{ID: item.BatchID, AttemptID: item.AttemptID, ProjectID: item.ProjectID, DatasetID: item.DatasetID, SessionID: item.SessionID}
			if err := applySessionCooldownTx(ctx, tx, job); err != nil {
				return err
			}
		}
		if !publish || !covered {
			return nil
		}
		return upsertCatalogPublishStateTx(ctx, tx, item.DatasetID, item.ProjectID, "pending", "")
	})
}

// ConfirmInterruptedSessionExtraction exposes a proven never-published attempt
// as a known failure. Its prior attempt ID keeps the original members pinned.
func (s *Store) ConfirmInterruptedSessionExtraction(ctx context.Context, head UnknownExtraction, rowIDs []int64) error {
	data, err := json.Marshal(rowIDs)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		res, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET extract_work_phase='failed',
			extract_result_unknown=0,extract_work_phase_at=?,extract_checked_at=?,
			extract_error='interrupted_by_restart',extract_error_at=?,extract_failed_phase=extract_work_phase,
			extract_reminder_ignored_at='',extract_reminder_ignored_fingerprint='',
			status=CASE WHEN extract_target='message' AND status='unconfirmed' THEN 'failed' ELSE status END
			WHERE record_kind='message' AND extract_result_unknown<>0 AND extract_batch_id=? AND extract_attempt_id=?
			AND rowid IN (SELECT value FROM json_each(?)) AND `+captureWorkAllowed+` AND `+projectDatasetMatchSQL,
			stamp, stamp, stamp, head.BatchID, head.AttemptID, string(data), head.ProjectID, head.DatasetID)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err == nil && count != int64(len(rowIDs)) {
			return ErrConflict
		}
		return err
	})
}
