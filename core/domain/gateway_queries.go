package domain

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type SessionOwner struct {
	DatasetID string
	UserID    string
	AgentID   string
}

type SessionBindingReference struct {
	SessionKey string
	ProjectID  string
}

func (s *Store) KnownCaptureSource(ctx context.Context, dataset, session string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM conversation
		WHERE record_kind IN ('relation','session') AND dataset_id=? AND session_id=?
		AND (parent_session_id<>'' OR subagent_role<>''))`
	return knownCaptureSource(ctx, s.db, query, dataset, session)
}

func (s *UnifiedStore) KnownCaptureSource(ctx context.Context, dataset, session string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM sessions
		WHERE dataset_id=? AND session_id=? AND (parent_session_id<>'' OR subagent_role<>''))`
	return knownCaptureSource(ctx, s.Reader(), query, dataset, session)
}

func knownCaptureSource(ctx context.Context, db sqlReader, query, dataset, session string) (bool, error) {
	var known bool
	err := db.QueryRowContext(ctx, query, dataset, session).Scan(&known)
	return known, err
}

func (s *Store) SessionOwners(ctx context.Context, session string) ([]SessionOwner, error) {
	return sessionOwners(ctx, s.db, `SELECT dataset_id,user_id,agent_id FROM conversation
		WHERE record_kind='session' AND session_id=? ORDER BY sort_ts_desc_key,dataset_id,user_id`, session)
}

func (s *UnifiedStore) SessionOwners(ctx context.Context, session string) ([]SessionOwner, error) {
	return sessionOwners(ctx, s.Reader(), `SELECT dataset_id,user_id,agent_id FROM sessions
		WHERE session_id=? ORDER BY sort_ts_desc_key,dataset_id,user_id,agent_id`, session)
}

func sessionOwners(ctx context.Context, db sqlReader, query, session string) ([]SessionOwner, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (SessionOwner, error) {
		var owner SessionOwner
		err := row.Scan(&owner.DatasetID, &owner.UserID, &owner.AgentID)
		return owner, err
	}, session)
}

func (s *Store) RemovedSessionOwnerDatasets(ctx context.Context, session string) ([]string, error) {
	return removedSessionOwnerDatasets(ctx, s.db, `SELECT dataset_id FROM conversation
		WHERE record_kind IN ('removed_owner','removed_binding') AND session_id=? GROUP BY dataset_id`, session)
}

func (s *UnifiedStore) RemovedSessionOwnerDatasets(ctx context.Context, session string) ([]string, error) {
	return removedSessionOwnerDatasets(ctx, s.Reader(), `SELECT DISTINCT scope_id FROM ops_records
		WHERE kind IN ('removed_owner','removed_binding') AND subject_id=?`, session)
}

func removedSessionOwnerDatasets(ctx context.Context, db sqlReader, query, session string) ([]string, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (string, error) {
		var dataset string
		err := row.Scan(&dataset)
		return dataset, err
	}, session)
}

func (s *Store) SessionBindingReferences(ctx context.Context, session, suffix string) ([]SessionBindingReference, error) {
	return sessionBindingReferences(ctx, s.db, `SELECT session_key,project_id FROM conversation
		WHERE record_kind='binding' AND (session_key=?1 OR substr(session_key,-length(?2))=?2)`, session, suffix)
}

func (s *UnifiedStore) SessionBindingReferences(ctx context.Context, session, suffix string) ([]SessionBindingReference, error) {
	return sessionBindingReferences(ctx, s.Reader(), `SELECT ref_id,coalesce(json_extract(payload_json,'$.project_id'),'')
		FROM ops_records WHERE kind='session_binding' AND (ref_id=?1 OR substr(ref_id,-length(?2))=?2)`, session, suffix)
}

func sessionBindingReferences(ctx context.Context, db sqlReader, query, session, suffix string) ([]SessionBindingReference, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (SessionBindingReference, error) {
		var binding SessionBindingReference
		err := row.Scan(&binding.SessionKey, &binding.ProjectID)
		return binding, err
	}, session, suffix)
}

func readGatewayRows[T any](ctx context.Context, db sqlReader, query string, scan func(scanner) (T, error), args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type UntaggedSession struct {
	DatasetID string
	SessionID string
	UserID    string
}

// UntaggedSessionsForTitles uses the caller's snapshot for title matching.
func UntaggedSessionsForTitles(ctx context.Context, db sqlReader, idsJSON string) ([]UntaggedSession, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	query := `WITH wanted(id) AS (SELECT value FROM json_each(?))
		SELECT dataset_id,session_id,user_id FROM conversation WHERE record_kind='session' AND agent_id='' AND session_id IN wanted
		UNION SELECT memlane_catalog_identity(dataset_id),session_id,user_id FROM conversation
		WHERE record_kind='message' AND archive_state IN ('available','legacy_missing') AND agent_id='' AND session_id IN wanted`
	if version >= UnifiedSchemaVersion {
		query = `WITH wanted(id) AS (SELECT value FROM json_each(?))
			SELECT dataset_id,session_id,user_id FROM sessions WHERE agent_id='' AND session_id IN wanted
			UNION SELECT memlane_catalog_identity(dataset_id),session_id,user_id FROM messages
			WHERE archive_state IN ('available','legacy_missing') AND agent_id='' AND session_id IN wanted`
	}
	return readGatewayRows(ctx, db, query, func(row scanner) (UntaggedSession, error) {
		var item UntaggedSession
		err := row.Scan(&item.DatasetID, &item.SessionID, &item.UserID)
		return item, err
	}, idsJSON)
}

func (s *Store) CountDatedKnowledge(ctx context.Context, date string) (int, error) {
	return countDatedKnowledge(ctx, s.db, `SELECT COUNT(*) FROM catalog_docs d WHERE d.is_knowledge=1
		AND d.effective_date=? AND d.dataset_id IN (
			SELECT dataset_id FROM registered_projects WHERE dataset_id<>'' UNION SELECT dataset_id FROM common_config WHERE dataset_id<>'')`, date)
}

func (s *UnifiedStore) CountDatedKnowledge(ctx context.Context, date string) (int, error) {
	return countDatedKnowledge(ctx, s.Reader(), `SELECT count(*) FROM memories m
		JOIN projects p USING(dataset_id) WHERE p.status='active' AND p.kind IN ('project','common')
		AND m.lifecycle_state='active' AND m.kind IN ('memory','common','direct') AND m.effective_date=?`, date)
}

func countDatedKnowledge(ctx context.Context, db sqlReader, query, date string) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, query, date).Scan(&count)
	return count, err
}

type MonitorProjectQueue struct {
	ProjectID      string `json:"project_id"`
	DatasetID      string `json:"dataset_id"`
	Pending        int    `json:"pending"`
	Processing     int    `json:"processing"`
	Failed         int    `json:"failed"`
	PublishPending int    `json:"publish_pending"`
	PublishFailed  int    `json:"publish_failed"`
}

func (s *Store) MonitorProjectQueues(ctx context.Context) ([]MonitorProjectQueue, error) {
	return readMonitorProjectQueues(ctx, s.db, `SELECT p.id,p.dataset_id,
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND memlane_catalog_identity(i.dataset_id)=memlane_catalog_identity(p.dataset_id) AND i.status='pending') +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND memlane_catalog_identity(f.dataset_id)=memlane_catalog_identity(p.dataset_id) AND f.extract_target IN ('session','session_end') AND f.extract_work_phase IN ('queued','debouncing')),
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND memlane_catalog_identity(i.dataset_id)=memlane_catalog_identity(p.dataset_id) AND i.status='processing') +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND memlane_catalog_identity(f.dataset_id)=memlane_catalog_identity(p.dataset_id) AND f.extract_target IN ('session','session_end') AND f.extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND f.extract_result_unknown=0),
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND memlane_catalog_identity(i.dataset_id)=memlane_catalog_identity(p.dataset_id) AND i.status='failed' AND i.extract_result_unknown=0) +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND memlane_catalog_identity(f.dataset_id)=memlane_catalog_identity(p.dataset_id) AND f.extract_target IN ('session','session_end') AND f.extract_work_phase='failed'),
		(SELECT count(*) FROM catalog_dataset_states c WHERE c.project_id=p.id AND c.publish_phase='pending'),
		(SELECT count(*) FROM catalog_dataset_states c WHERE c.project_id=p.id AND c.publish_phase='failed')
		FROM registered_projects p ORDER BY p.name,p.id`)
}

func (s *UnifiedStore) MonitorProjectQueues(ctx context.Context) ([]MonitorProjectQueue, error) {
	return readMonitorProjectQueues(ctx, s.Reader(), `SELECT p.id,p.dataset_id,
		count(*) FILTER(WHERE m.capture_phase='pending' OR (`+unifiedWorkKnown+` AND
			(m.extract_phase IN `+unifiedWorkQueued+` OR m.session_end_phase IN `+unifiedWorkQueued+`))),
		count(*) FILTER(WHERE m.capture_phase='claimed' OR (`+unifiedWorkKnown+` AND
			(m.extract_phase IN `+unifiedWorkRunning+` OR m.session_end_phase IN `+unifiedWorkRunning+`))),
		count(*) FILTER(WHERE `+unifiedWorkKnown+` AND
			(m.capture_phase='failed' OR m.extract_phase IN `+unifiedWorkFailed+` OR m.session_end_phase IN `+unifiedWorkFailed+`)),
		0,0 FROM projects p LEFT JOIN messages m ON m.dataset_id=p.dataset_id AND m.project_id=p.id
		WHERE p.kind='project' AND p.status='active' GROUP BY p.dataset_id ORDER BY p.name,p.id`)
}

func readMonitorProjectQueues(ctx context.Context, db sqlReader, query string) ([]MonitorProjectQueue, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (MonitorProjectQueue, error) {
		var queue MonitorProjectQueue
		err := row.Scan(&queue.ProjectID, &queue.DatasetID, &queue.Pending, &queue.Processing, &queue.Failed, &queue.PublishPending, &queue.PublishFailed)
		return queue, err
	})
}

func (s *Store) SessionHasInFlightInbox(ctx context.Context, datasetID, sessionID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM capture_messages WHERE dataset_id=? AND session_id=? AND status IN ('pending','processing','failed'))`,
		datasetID, sessionID).Scan(&exists)
	return exists, err
}

func (s *Store) SessionNeedsConsolidation(ctx context.Context, datasetID, sessionID, agentID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM capture_work_messages WHERE dataset_id=? AND session_id=?
			AND (agent_id='' OR agent_id=?) AND archive_state<>'deleted'
			AND (delivery_purpose<>'archive_only' OR archive_manual_requested_at<>'')
			AND (receipt_status<>'' OR status IN ('pending','processing','succeeded')))`,
		datasetID, sessionID, agentID).Scan(&exists)
	return exists, err
}

func (s *Store) FailPendingUnsupportedToolGraph(ctx context.Context) (bool, error) {
	now := NowUTCMicro()
	res, err := s.db.ExecContext(ctx, `UPDATE conversation SET status='failed',
		attempts=attempts+1,last_error='unsupported_capability',last_error_at=?,updated_at=?,
		capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE 'failed' END,
		capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END
		WHERE record_kind='message' AND id=(
			SELECT ci.id FROM capture_work_messages ci
			WHERE ci.status='pending'
			  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(ci.payload_json)
			    THEN ci.payload_json ELSE '{}' END) WHERE LOWER(key)='extract_mode' AND value='tool_graph')
			  AND EXISTS (SELECT 1 FROM registered_projects p WHERE p.id=ci.project_id
			    AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id))
			ORDER BY ci.created_at,ci.message_row_id LIMIT 1
		)`, now, now, now)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	return count != 0, err
}

func (s *Store) IsManagedProjectDataset(ctx context.Context, datasetID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM registered_projects WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?))`,
		datasetID).Scan(&exists)
	return exists, err
}

func (s *Store) HasClaimableRegularWork(ctx context.Context, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	nowStr := FormatUTCMicro(now)
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT (
		EXISTS (
			SELECT 1 FROM capture_messages ci
			WHERE ci.status='pending'
			  AND (ci.extract_target<>'message' OR NOT (ci.extract_error GLOB 'transient_retry_[123]: *') OR ci.extract_ready_at<=?)
			  AND EXISTS (
				  SELECT 1 FROM registered_projects p
				  WHERE p.id=ci.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id)
			  )
		)
		OR EXISTS (
			SELECT 1 FROM capture_messages sf
			WHERE sf.extract_target IN ('session','session_end') AND sf.extract_work_phase IN ('queued','debouncing')
			  AND (sf.extract_ready_at='' OR sf.extract_ready_at<=?)
			  AND EXISTS (
				  SELECT 1 FROM registered_projects p
				  WHERE p.id=sf.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(sf.dataset_id)
			  )
			  AND NOT EXISTS (
				  SELECT 1 FROM capture_messages ci
				  WHERE ci.dataset_id=sf.dataset_id AND ci.session_id=sf.session_id
					AND ci.status IN ('pending','processing','failed') AND ci.receipt_status<>'saved'
					AND EXISTS (SELECT 1 FROM registered_projects p2 WHERE p2.id=ci.project_id AND memlane_catalog_identity(p2.dataset_id)=memlane_catalog_identity(ci.dataset_id))
			  )
		)
		OR EXISTS (
			SELECT 1 FROM catalog_dataset_states cps
			WHERE cps.publish_phase='pending' AND (
				memlane_catalog_identity(cps.dataset_id) IN (SELECT memlane_catalog_identity(dataset_id) FROM registered_projects WHERE dataset_id<>'')
				OR memlane_catalog_identity(cps.dataset_id) IN (SELECT memlane_catalog_identity(dataset_id) FROM common_config WHERE dataset_id<>'')
			)
		)
	)`, nowStr, nowStr).Scan(&exists)
	return exists, err
}

type ArchivedExtractionActor struct {
	ID     string
	Manual bool
}

func (s *Store) ArchivedExtractionActors(ctx context.Context, batchID, attemptID string) ([]ArchivedExtractionActor, error) {
	return readGatewayRows(ctx, s.db, `SELECT DISTINCT agent_id,archive_manual_requested_at<>''
		FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=? AND delivery_policy_version<>''
		AND archive_state='available'`, func(row scanner) (ArchivedExtractionActor, error) {
		var item ArchivedExtractionActor
		err := row.Scan(&item.ID, &item.Manual)
		return item, err
	}, batchID, attemptID)
}

func (s *Store) ArchiveDeliveryFlags(ctx context.Context, id string) (archived, manual bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT delivery_policy_version<>'',archive_manual_requested_at<>''
			FROM capture_messages WHERE id=?`, id).Scan(&archived, &manual)
	return
}

func (s *Store) RetryableInboxWork(ctx context.Context, projectID string) ([]string, []string, error) {
	// 2. Retry failed capture_messages and session_flush_jobs entries.
	query := `SELECT id FROM capture_work_messages m WHERE status='failed' AND extract_result_unknown=0
	 AND last_error <> 'unsupported_capability'
	 AND last_error NOT LIKE '%engine_session_scope_requires_review%' AND ` + activeCaptureProject
	var args []any
	if projectID != "" {
		query += ` AND project_id=?`
		args = append(args, projectID)
	}
	ids, err := readStringGatewayRows(ctx, s.db, query+` ORDER BY created_at,id`, args...)
	if err != nil {
		return nil, nil, err
	}
	flushQuery := `SELECT DISTINCT extract_batch_id FROM capture_work_messages m WHERE extract_work_phase='failed' AND extract_result_unknown=0
	 AND extract_batch_id<>'' AND extract_target IN ('session','session_end') AND ` + activeCaptureProject
	var flushArgs []any
	if projectID != "" {
		flushQuery += ` AND project_id=?`
		flushArgs = append(flushArgs, projectID)
	}
	flushIDs, err := readStringGatewayRows(ctx, s.db, flushQuery+` ORDER BY extract_batch_id`, flushArgs...)
	if err != nil {
		return nil, nil, err
	}
	return ids, flushIDs, nil
}

func readStringGatewayRows(ctx context.Context, db sqlReader, query string, args ...any) ([]string, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (string, error) { var id string; err := row.Scan(&id); return id, err }, args...)
}

const activeCaptureProject = `EXISTS (SELECT 1 FROM registered_projects p WHERE p.id=m.project_id
	AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id))`

type InboxCatalogPublication struct {
	Pending, Failed int
	Error, ErrorAt  string
}

func ReadInboxCatalogPublication(ctx context.Context, db sqlReader, projectID string) (InboxCatalogPublication, error) {
	unified, versionErr := unifiedGatewayReader(ctx, db)
	if versionErr != nil {
		return InboxCatalogPublication{}, versionErr
	}
	if unified {
		return InboxCatalogPublication{}, nil
	}
	var out InboxCatalogPublication
	var pubWhere string
	var pubArgs []any
	if projectID != "" {
		pubWhere = " WHERE (project_id=? OR dataset_id IN (SELECT dataset_id FROM registered_projects WHERE id=? AND dataset_id<>''))"
		pubArgs = []any{projectID, projectID}
	} else {
		pubWhere = " WHERE (dataset_id IN (SELECT dataset_id FROM registered_projects WHERE dataset_id<>''))"
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER(WHERE publish_phase='pending'),COUNT(*) FILTER(WHERE publish_phase='failed')
		FROM catalog_dataset_states`+pubWhere, pubArgs...).Scan(&out.Pending, &out.Failed); err != nil {
		return out, err
	}
	if out.Failed > 0 {
		var pubErr, pubErrAt string
		q := `SELECT publish_error,publish_error_at FROM catalog_dataset_states` + pubWhere + ` AND publish_phase='failed' ORDER BY publish_updated_at DESC,dataset_id LIMIT 1`
		if err := db.QueryRowContext(ctx, q, pubArgs...).Scan(&pubErr, &pubErrAt); err == nil {
			out.Error = pubErr
			out.ErrorAt = pubErrAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}

	return out, nil
}

type InboxWorkSnapshot struct {
	Pending, Processing, Succeeded, Failed                    int
	FlushPending, FlushProcessing, FlushFailed                int
	Unconfirmed, Checked, CheckedArchived                     int
	CapturePending, CaptureProcessing, ExtractionPending      int
	ExtractionBatches, ExtractionRecords, ExtractionUnbatched int
}

func ReadInboxWorkSnapshot(ctx context.Context, db sqlReader, projectID string) (InboxWorkSnapshot, error) {
	unified, versionErr := unifiedGatewayReader(ctx, db)
	if versionErr != nil {
		return InboxWorkSnapshot{}, versionErr
	}
	if unified {
		return unifiedInboxWorkSnapshot(ctx, db, projectID)
	}
	where := " AND " + activeCaptureProject
	var args []any
	if projectID != "" {
		where += " AND project_id=?"
		args = append(args, projectID)
	}
	var out InboxWorkSnapshot
	err := db.QueryRowContext(ctx, `WITH work AS (
		SELECT m.*,
			extract_result_unknown=0 AND extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started') AS extracting,
			extract_result_unknown=0 AND capture_phase='saved' AND (
				extract_work_phase IN ('queued','debouncing') OR
				(status IN ('pending','processing') AND extract_work_phase IN ('awaiting_capture','historical_unknown')
				 AND delivery_purpose<>'tool_evidence')
			) AS waiting_extract
		FROM capture_work_messages m WHERE 1=1`+where+`
	)
	SELECT COUNT(*) FILTER(WHERE status='pending'),
		COUNT(*) FILTER(WHERE status='processing'),
		COUNT(*) FILTER(WHERE status='succeeded'),
		COUNT(*) FILTER(WHERE status='failed' AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_target IN ('session','session_end') AND extract_work_phase IN ('queued','debouncing') AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_target IN ('session','session_end') AND extracting),
		COUNT(*) FILTER(WHERE extract_work_phase='failed' AND status<>'failed' AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0 AND extract_checked_at<>''),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0 AND extract_checked_at<>'' AND archive_state='available'),
		COUNT(*) FILTER(WHERE status='pending' AND capture_phase<>'saved' AND extract_result_unknown=0 AND NOT extracting),
		COUNT(*) FILTER(WHERE status='processing' AND capture_phase<>'saved' AND extract_result_unknown=0 AND NOT extracting),
		COUNT(*) FILTER(WHERE waiting_extract),
		COUNT(DISTINCT extract_batch_id) FILTER(WHERE extracting AND extract_batch_id<>''),
		COUNT(*) FILTER(WHERE extracting AND extract_batch_id<>''),
		COUNT(*) FILTER(WHERE extracting AND extract_batch_id='')
	FROM work`, args...).Scan(&out.Pending, &out.Processing, &out.Succeeded, &out.Failed,
		&out.FlushPending, &out.FlushProcessing, &out.FlushFailed, &out.Unconfirmed, &out.Checked,
		&out.CheckedArchived, &out.CapturePending, &out.CaptureProcessing, &out.ExtractionPending,
		&out.ExtractionBatches, &out.ExtractionRecords, &out.ExtractionUnbatched)
	return out, err
}

type InboxFailureRow struct {
	ID, ProjectID, LastError, UpdatedAt, LastErrorAt, ExtractAttemptID, ExtractFailedPhase string
	Attempts                                                                               int
	ArchiveAvailable, Saved                                                                bool
}

func ReadInboxFailures(ctx context.Context, db sqlReader, projectID string) ([]InboxFailureRow, error) {
	unified, versionErr := unifiedGatewayReader(ctx, db)
	if versionErr != nil {
		return nil, versionErr
	}
	if unified {
		return unifiedInboxFailures(ctx, db, projectID)
	}
	where := " AND " + activeCaptureProject
	var args []any
	if projectID != "" {
		where += " AND project_id=?"
		args = append(args, projectID)
	}
	return readGatewayRows(ctx, db, `SELECT id,project_id,last_error,attempts,updated_at,last_error_at,archive_available,saved,extract_attempt_id,extract_failed_phase FROM (
		SELECT id,project_id,last_error,attempts,updated_at,last_error_at,archive_state='available' AS archive_available, capture_phase='saved' AND archive_state<>'deleted' AND COALESCE(entry_id,'')<>'' AS saved,extract_attempt_id,extract_failed_phase
		 FROM capture_work_messages m WHERE status='failed' AND extract_result_unknown=0`+where+`
		UNION ALL
		SELECT extract_batch_id,project_id,extract_error,extract_attempts,extract_work_phase_at,extract_error_at,archive_state='available',capture_phase='saved' AND archive_state<>'deleted' AND COALESCE(entry_id,'')<>'',extract_attempt_id,extract_failed_phase
		 FROM capture_work_messages m WHERE extract_work_phase='failed' AND status<>'failed' AND extract_result_unknown=0`+where+`
	) ORDER BY updated_at DESC,id LIMIT 20`, func(row scanner) (InboxFailureRow, error) {
		var f InboxFailureRow
		err := row.Scan(&f.ID, &f.ProjectID, &f.LastError, &f.Attempts, &f.UpdatedAt, &f.LastErrorAt, &f.ArchiveAvailable, &f.Saved, &f.ExtractAttemptID, &f.ExtractFailedPhase)
		return f, err
	}, append(args, args...)...)
}

// Both readers use the same hierarchy, catalog fallback and tombstone rules.
const archiveSessionSummaries = `archived AS MATERIALIZED (
	SELECT dataset_id,session_id,agent_id,user_id,started_at,last_activity_at,sort_ts_desc_key,
		parent_session_id,subagent_role,msg_count,tool_calls,archive_title,archive_auxiliary_kind AS auxiliary_kind
	FROM conversation WHERE record_kind='archive_session'
	 AND dataset_id IN (SELECT memlane_catalog_identity(dataset_id) FROM registered_projects WHERE dataset_id<>'')
)`

// Retained for read-path rollback and row-for-row comparison across migrations.
const archiveSessionMessages = `archive_messages AS NOT MATERIALIZED (
		SELECT dataset_id,session_id,agent_id,user_id,kind,event_at,message_row_id,archive_state,
			archive_parent_id,archive_subagent_role,archive_auxiliary_kind,archive_title
		FROM conversation INDEXED BY idx_capture_messages_archive
		WHERE record_kind='message' AND archive_state IN ('available','legacy_missing')
	), managed_datasets AS MATERIALIZED (
		SELECT DISTINCT memlane_catalog_identity(dataset_id) AS identity FROM registered_projects WHERE dataset_id<>''
	), raw_datasets(dataset_id) AS (
		-- The first column of the message index can find the next dataset without visiting every message.
		SELECT MIN(dataset_id) FROM archive_messages
		UNION ALL
		SELECT (SELECT MIN(m.dataset_id) FROM archive_messages m WHERE m.dataset_id>d.dataset_id)
		FROM raw_datasets d WHERE d.dataset_id IS NOT NULL
	), archive_datasets AS MATERIALIZED (
		SELECT d.dataset_id,memlane_catalog_identity(d.dataset_id) AS identity
		FROM raw_datasets d
		WHERE memlane_catalog_identity(d.dataset_id) IN (SELECT identity FROM managed_datasets)
	), sessions_by_dataset_key AS (
		-- Aggregate messages in archive-index order, then merge the small set of
		-- session rows whose stored dataset keys refer to the same UUID.
		SELECT m.dataset_id,m.session_id,m.agent_id,m.user_id,
			MIN(m.event_at) AS started_at,MAX(m.event_at) AS last_activity_at,
			COUNT(*) FILTER (WHERE m.kind='capture_qa' AND m.archive_state='available') AS msg_count,
			COUNT(*) FILTER (WHERE m.kind='capture_trace' AND m.archive_state='available') AS tool_calls,
			MAX(m.archive_parent_id) AS parent_session_id,MAX(m.archive_subagent_role) AS subagent_role,
			MIN(m.archive_auxiliary_kind) AS min_kind,MAX(m.archive_auxiliary_kind) AS max_kind
		FROM archive_messages m
		WHERE m.dataset_id IN (SELECT dataset_id FROM archive_datasets)
		GROUP BY m.dataset_id,m.session_id,m.agent_id,m.user_id
	), archived AS (
		SELECT d.identity AS dataset_id,g.session_id,g.agent_id,g.user_id,
			MIN(g.started_at) AS started_at,MAX(g.last_activity_at) AS last_activity_at,
			-CAST(unixepoch(MAX(g.last_activity_at),'subsec')*1000000000 AS INTEGER) AS sort_ts_desc_key,
			SUM(g.msg_count) AS msg_count,SUM(g.tool_calls) AS tool_calls,
			MAX(g.parent_session_id) AS parent_session_id,MAX(g.subagent_role) AS subagent_role,
			CASE WHEN MIN(g.min_kind)=MAX(g.max_kind) THEN MAX(g.max_kind) ELSE '' END AS auxiliary_kind
		FROM sessions_by_dataset_key g JOIN archive_datasets d ON d.dataset_id=g.dataset_id
		GROUP BY d.identity,g.session_id,g.agent_id,g.user_id
	)`

const archiveMessageTitle = `COALESCE((SELECT m.archive_title FROM archive_messages m
		  WHERE m.dataset_id IN (SELECT d.dataset_id FROM archive_datasets d WHERE d.identity=a.dataset_id)
		  AND m.session_id=a.session_id AND m.agent_id=a.agent_id AND m.user_id=a.user_id
		  AND m.kind='capture_qa' AND m.archive_state='available' AND m.archive_title<>''
		  ORDER BY (m.archive_auxiliary_kind<>'') ASC,m.event_at,m.message_row_id LIMIT 1),'')`

const rawHierarchy = `, child_counts AS (
		SELECT dataset_id,agent_id,user_id,parent_session_id,COUNT(*) FILTER (WHERE auxiliary_kind<>'codex_title') AS children
		FROM archived
		GROUP BY dataset_id,agent_id,user_id,parent_session_id
	), ancestors AS (
		SELECT a.dataset_id,a.agent_id,a.user_id,a.session_id,a.session_id AS root_id,a.parent_session_id,
			0 AS depth,json_array(a.session_id) AS visited
		FROM archived a
		UNION ALL
		SELECT a.dataset_id,a.agent_id,a.user_id,a.session_id,p.session_id,p.parent_session_id,
			a.depth+1,json_insert(a.visited,'$[#]',p.session_id)
		FROM ancestors a JOIN archived p ON p.dataset_id=a.dataset_id AND p.agent_id=a.agent_id AND p.user_id=a.user_id
		 AND p.session_id=a.parent_session_id
		WHERE a.depth<32 AND NOT EXISTS(SELECT 1 FROM json_each(a.visited) WHERE value=p.session_id)
	), roots AS (
		SELECT dataset_id,agent_id,user_id,session_id,root_id,depth,
			ROW_NUMBER() OVER (PARTITION BY dataset_id,agent_id,user_id,session_id ORDER BY depth DESC) AS rank
		FROM ancestors
	)
	SELECT a.dataset_id,a.session_id,a.agent_id,a.user_id,a.started_at,a.last_activity_at,a.sort_ts_desc_key,
		a.parent_session_id,r.root_id AS root_session_id,a.subagent_role,
		r.depth AS nesting_depth,(r.depth=0) AS is_top_level,
		COALESCE(c.children,0) AS child_count,
		'' AS status, a.msg_count,a.tool_calls,1 AS archived,
`

const rawDirectoryTail = ` AS archive_title, a.auxiliary_kind
	FROM archived a JOIN roots r ON r.dataset_id=a.dataset_id AND r.agent_id=a.agent_id AND r.user_id=a.user_id
	 AND r.session_id=a.session_id AND r.rank=1
	LEFT JOIN child_counts c ON c.dataset_id=a.dataset_id AND c.agent_id=a.agent_id AND c.user_id=a.user_id
	 AND c.parent_session_id=a.session_id
	UNION ALL
	SELECT c.dataset_id,c.session_id,c.agent_id,c.user_id,c.started_at,c.last_activity_at,c.sort_ts_desc_key,
		c.parent_session_id,c.root_session_id,c.subagent_role,c.nesting_depth,c.is_top_level,c.child_count,c.status,0,0,0,'',''
	FROM conversation c
	WHERE c.record_kind='session' AND NOT EXISTS (SELECT 1 FROM archived a WHERE a.dataset_id=memlane_catalog_identity(c.dataset_id) AND a.session_id=c.session_id)
	AND NOT EXISTS (SELECT 1 FROM capture_messages m WHERE m.session_id=c.session_id AND m.archive_state='deleted' AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(c.dataset_id))
)`

const rawSessionSource = `(WITH RECURSIVE ` + archiveSessionSummaries + rawHierarchy + `a.archive_title` + rawDirectoryTail

const rawSessionSourceFromMessages = `(WITH RECURSIVE ` + archiveSessionMessages + rawHierarchy + archiveMessageTitle + rawDirectoryTail

func RawSessionDirectory(fromMessages bool) string {
	if fromMessages {
		return rawSessionSourceFromMessages
	}
	return rawSessionSource
}

const archivedSessionRows = ` FROM capture_messages m
	WHERE memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?)
	AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)) AND m.session_id=? AND m.agent_id=? AND m.user_id=?
	AND m.archive_state='available'`

func ArchivedSessionUpper(ctx context.Context, db sqlReader, scope CaptureArchiveScope) (int64, error) {
	unified, err := unifiedGatewayReader(ctx, db)
	if err != nil {
		return 0, err
	}
	if unified {
		return unifiedArchivedSessionUpper(ctx, db, scope)
	}
	var upper int64
	err = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(m.message_row_id),0)"+archivedSessionRows,
		scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID).Scan(&upper)
	return upper, err
}

const boundedArchivedSessionRows = archivedSessionRows + " AND m.message_row_id<=?"

func ArchivedSessionCounts(ctx context.Context, db sqlReader, scope CaptureArchiveScope, upper int64) (messages, tools int, err error) {
	unified, err := unifiedGatewayReader(ctx, db)
	if err != nil {
		return 0, 0, err
	}
	if unified {
		return unifiedArchivedSessionCounts(ctx, db, scope, upper)
	}
	err = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(m.kind='capture_qa'),0),
			COALESCE(SUM(m.kind='capture_trace'),0)`+boundedArchivedSessionRows,
		scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, upper).Scan(&messages, &tools)
	return
}

func ReadArchivedSessionPage(ctx context.Context, db sqlReader, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	unified, err := unifiedGatewayReader(ctx, db)
	if err != nil {
		return nil, err
	}
	if unified {
		return unifiedArchivedSessionPage(ctx, db, scope, kind, upper, limit, offset)
	}
	pageQuery := `SELECT m.message_id,CAST(m.message_row_id AS TEXT),json_extract(m.payload_json,'$.content')` + boundedArchivedSessionRows +
		" AND m.kind=? ORDER BY m.event_at,m.message_row_id LIMIT ? OFFSET ?"
	qa := kind == "capture_qa"
	if qa {
		pageQuery = strings.Replace(pageQuery, "SELECT ", `SELECT CASE
			WHEN m.archive_auxiliary_kind<>'' THEN ''
			WHEN m.archive_manual_requested_at<>'' THEN 'queued'
			WHEN m.delivery_purpose='archive_only' THEN 'available'
			ELSE '' END,m.archive_auxiliary_kind,`, 1)
	}
	return readGatewayRows(ctx, db, pageQuery, func(row scanner) (ArchivedSessionMessage, error) {
		var m ArchivedSessionMessage
		fields := []any{&m.ID, &m.ArchiveID, &m.Body}
		if qa {
			fields = append([]any{&m.ManualState, &m.AuxiliaryKind}, fields...)
		}
		err := row.Scan(fields...)
		return m, err
	}, scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, upper, kind, limit, offset)
}

type ArchivedSessionMessage struct{ ID, ArchiveID, Body, ManualState, AuxiliaryKind string }

func (s *Store) RecentArchivedQA(ctx context.Context, dataset, session, agent, user string) ([]ArchivedSessionMessage, error) {
	return readGatewayRows(ctx, s.db, `SELECT COALESCE(m.entry_id,''), COALESCE(json_extract(m.payload_json,'$.content'),'') FROM capture_work_messages m
		WHERE memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?)
		AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)) AND m.session_id=? AND m.agent_id=? AND m.user_id=? AND m.kind='capture_qa' AND m.archive_state='available' AND m.archive_auxiliary_kind=''
		ORDER BY m.event_at DESC,m.message_row_id DESC LIMIT 6`, func(row scanner) (ArchivedSessionMessage, error) {
		var m ArchivedSessionMessage
		err := row.Scan(&m.ID, &m.Body)
		return m, err
	}, dataset, session, agent, user)
}

func (s *Store) ArchivedSessionMessage(ctx context.Context, ds, sid, agent, subject, kind, archiveID string) (id, content string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT m.message_id,json_extract(m.payload_json,'$.content')"+
		archivedSessionRows+" AND m.kind=? AND m.message_row_id=?", ds, sid, agent, subject, kind, archiveID).Scan(&id, &content)
	return
}

func (s *UnifiedStore) IsManagedProjectDataset(ctx context.Context, dataset string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE status='active'
		AND is_protected=0 AND ((kind='project' AND (dataset_id=? OR code_dataset_id=?)) OR (kind='code' AND dataset_id=?)))`, dataset, dataset, dataset).Scan(&exists)
	return
}

func (s *Store) ArchivedCapturePrompt(ctx context.Context, key, dataset, agent, user, session string) (question, stamp string, err error) {
	return archivedCapturePrompt(ctx, s.db, "capture_messages", key, dataset, agent, user, session)
}

func (s *UnifiedStore) ArchivedCapturePrompt(ctx context.Context, key, dataset, agent, user, session string) (question, stamp string, err error) {
	return archivedCapturePrompt(ctx, s.Reader(), "messages", key, dataset, agent, user, session)
}

func archivedCapturePrompt(ctx context.Context, db sqlReader, table, key, dataset, agent, user, session string) (question, stamp string, err error) {
	err = db.QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.content.question'),''),
		coalesce(json_extract(payload_json,'$.content.prompt_time'),'') FROM `+table+`
		WHERE capture_key=? AND dataset_id=? AND agent_id=? AND user_id=? AND session_id=?
		AND archive_state='available' AND kind='capture_qa'`, key, dataset, agent, user, session).Scan(&question, &stamp)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (s *Store) RegisteredProjectDatasets(ctx context.Context) ([]string, error) {
	return readStringGatewayRows(ctx, s.db, `SELECT dataset_id FROM registered_projects WHERE dataset_id<>'' UNION
		SELECT code_dataset_id FROM registered_projects WHERE code_dataset_id<>''`)
}

func (s *UnifiedStore) RegisteredProjectDatasets(ctx context.Context) ([]string, error) {
	return readStringGatewayRows(ctx, s.Reader(), `SELECT dataset_id FROM projects WHERE status='active' AND kind IN ('project','code')
		UNION SELECT code_dataset_id FROM projects WHERE status='active' AND kind='project' AND code_dataset_id<>''`)
}

func (s *Store) CaptureSessionDatasets(ctx context.Context, session string) ([]string, error) {
	return readStringGatewayRows(ctx, s.db, `SELECT DISTINCT dataset_id FROM capture_messages WHERE session_id=?`, session)
}

func (s *UnifiedStore) CaptureSessionDatasets(ctx context.Context, session string) ([]string, error) {
	return readStringGatewayRows(ctx, s.Reader(), `SELECT DISTINCT dataset_id FROM messages WHERE session_id=?`, session)
}

func (s *Store) HasManagedArchivedSession(ctx context.Context, dataset, session string) (exists bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages m
		WHERE m.session_id=?2 AND m.archive_state<>'' AND memlane_catalog_identity(m.dataset_id)=?1
		AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=?1))`, dataset, session).Scan(&exists)
	return
}

func (s *UnifiedStore) HasManagedArchivedSession(ctx context.Context, dataset, session string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN projects p ON p.dataset_id=m.dataset_id
		WHERE m.session_id=?2 AND m.archive_state<>'' AND m.dataset_id=?1 AND p.status='active' AND p.kind='project')`, dataset, session).Scan(&exists)
	return
}

func (s *Store) CountRegisteredProjects(ctx context.Context) (count int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM registered_projects`).Scan(&count)
	return
}

func (s *UnifiedStore) CountRegisteredProjects(ctx context.Context) (count int, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM projects WHERE kind='project' AND status='active'`).Scan(&count)
	return
}

func readGatewayPair(row scanner) (pair [2]string, err error) {
	err = row.Scan(&pair[0], &pair[1])
	return
}

func CodexTitleProfiles(ctx context.Context, db sqlReader) ([][2]string, error) {
	unified, err := unifiedGatewayReader(ctx, db)
	if err != nil {
		return nil, err
	}
	table := "registered_agents"
	if unified {
		table = "agents"
	}
	return readGatewayRows(ctx, db, `SELECT id,host_profile FROM `+table+` WHERE kind='codex' AND host_profile<>''`, readGatewayPair)
}

func CodexTitleAliases(ctx context.Context, db sqlReader) ([][2]string, error) {
	unified, err := unifiedGatewayReader(ctx, db)
	if err != nil {
		return nil, err
	}
	q := `SELECT a.alias_path,p.dataset_id FROM project_aliases a JOIN registered_projects p ON p.id=a.project_id ORDER BY a.project_id DESC`
	if unified {
		q = `SELECT a.value,p.dataset_id FROM projects p,json_each(p.aliases_json) a
			WHERE p.kind='project' AND p.status='active' ORDER BY p.id DESC`
	}
	return readGatewayRows(ctx, db, q, readGatewayPair)
}

func unifiedGatewayReader(ctx context.Context, db sqlReader) (bool, error) {
	var version int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version >= UnifiedSchemaVersion, err
}

const unifiedWorkKnown = `extract_result_unknown=0 AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0`
const unifiedWorkActive = `EXISTS(SELECT 1 FROM projects p WHERE p.id=m.project_id AND p.dataset_id=m.dataset_id AND p.status='active')`
const unifiedWorkRunning = `('claimed','dispatched','engine_waiting','engine_started')`
const unifiedWorkQueued = `('queued','debouncing','retry_backoff')`
const unifiedWorkFailed = `('failed_permanent','paused_config_error','evidence_rejected','in_session_failed')`

func (s *UnifiedStore) SessionHasInFlightInbox(ctx context.Context, dataset, session string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE dataset_id=? AND session_id=?
		AND task_id IS NOT NULL AND capture_phase IN ('pending','claimed','failed'))`, dataset, session).Scan(&exists)
	return
}

func (s *UnifiedStore) SessionNeedsConsolidation(ctx context.Context, dataset, session, agent string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE dataset_id=? AND session_id=?
		AND agent_id IN ('',?) AND archive_state<>'deleted' AND capture_phase IN ('pending','claimed','saved')
		AND (delivery_purpose<>'archive_only' OR coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>''))`, dataset, session, agent).Scan(&exists)
	return
}

func (s *UnifiedStore) FailPendingUnsupportedToolGraph(ctx context.Context) (changed bool, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		result, err := tx.ExecContext(ctx, `UPDATE messages SET capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE 'failed' END,
			extract_phase='failed_permanent',meta_json=json_set(meta_json,'$.extract_error_code','unsupported_capability','$.extract_error_at',?),updated_at=?
			WHERE row_id=(SELECT row_id FROM messages m WHERE task_id IS NOT NULL AND capture_phase IN ('pending','saved')
				AND extract_phase IN ('awaiting_capture','queued','retry_backoff') AND json_extract(payload_json,'$.extract_mode')='tool_graph'
				AND `+unifiedWorkKnown+` AND `+unifiedWorkActive+` ORDER BY event_at,row_id LIMIT 1)`, stamp, stamp)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	return
}

func (s *UnifiedStore) HasClaimableRegularWork(ctx context.Context, now time.Time) (exists bool, err error) {
	if now.IsZero() {
		now = time.Now()
	}
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE task_id IS NOT NULL AND archive_state='available'
		AND `+unifiedWorkActive+` AND `+unifiedWorkKnown+` AND (extract_ready_at='' OR extract_ready_at<=?)
		AND (capture_phase='pending' OR (capture_phase='saved' AND extract_phase IN ('queued','retry_backoff')))
		AND NOT EXISTS(SELECT 1 FROM messages u WHERE u.dataset_id=m.dataset_id AND u.session_id=m.session_id
			AND (u.extract_result_unknown=1 OR coalesce(json_extract(u.meta_json,'$.session_end_result_unknown'),0)=1)))`, FormatUTCMicro(now)).Scan(&exists)
	return
}

func (s *UnifiedStore) ArchivedExtractionActors(ctx context.Context, batch, attempt string) ([]ArchivedExtractionActor, error) {
	return readGatewayRows(ctx, s.Reader(), `SELECT DISTINCT agent_id,coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>''
		FROM messages WHERE extract_batch_id=? AND extract_attempt_id=? AND archive_state='available'
		AND coalesce(json_extract(meta_json,'$.policy_version'),'')<>''`, func(row scanner) (a ArchivedExtractionActor, err error) {
		err = row.Scan(&a.ID, &a.Manual)
		return
	}, batch, attempt)
}

func (s *UnifiedStore) ArchiveDeliveryFlags(ctx context.Context, id string) (archived, manual bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.policy_version'),'')<>'',
		coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>'' FROM messages WHERE task_id=?`, id).Scan(&archived, &manual)
	return
}

func (s *UnifiedStore) RetryableInboxWork(ctx context.Context, project string) ([]string, []string, error) {
	where := ` FROM messages m WHERE (?1='' OR project_id=?1) AND ` + unifiedWorkKnown + ` AND ` + unifiedWorkActive + `
		AND coalesce(json_extract(meta_json,'$.extract_error_code'),'') NOT IN ('unsupported_capability','engine_session_scope_requires_review','evidence_rejected')`
	tasks, err := readStringGatewayRows(ctx, s.Reader(), `SELECT task_id`+where+` AND task_id IS NOT NULL AND
		(capture_phase='failed' OR (kind='document' AND extract_phase IN `+unifiedWorkFailed+`)) ORDER BY event_at,row_id`, project)
	if err != nil {
		return nil, nil, err
	}
	batches, err := readStringGatewayRows(ctx, s.Reader(), `SELECT DISTINCT extract_batch_id`+where+` AND extract_batch_id<>''
		AND kind<>'document' AND (extract_phase IN `+unifiedWorkFailed+` OR session_end_phase IN `+unifiedWorkFailed+`) ORDER BY extract_batch_id`, project)
	return tasks, batches, err
}

func (s *UnifiedStore) ReadInboxCatalogPublication(context.Context, string) (InboxCatalogPublication, error) {
	// Publication shares the extraction transaction in v30.
	return InboxCatalogPublication{}, nil
}

func (s *UnifiedStore) ReadInboxWorkSnapshot(ctx context.Context, project string) (InboxWorkSnapshot, error) {
	return unifiedInboxWorkSnapshot(ctx, s.Reader(), project)
}

func unifiedInboxWorkSnapshot(ctx context.Context, db sqlReader, project string) (out InboxWorkSnapshot, err error) {
	err = db.QueryRowContext(ctx, `WITH work AS(
		SELECT m.*, `+unifiedWorkKnown+` AS known, extract_phase IN `+unifiedWorkRunning+` AS running,
		session_end_phase IN `+unifiedWorkQueued+` AS end_pending,session_end_phase IN `+unifiedWorkRunning+` AS end_running
		FROM messages m WHERE (?1='' OR project_id=?1) AND `+unifiedWorkActive+`
	) SELECT
		count(*) FILTER(WHERE known AND (capture_phase='pending' OR extract_phase IN `+unifiedWorkQueued+` OR end_pending)),
		count(*) FILTER(WHERE known AND (capture_phase='claimed' OR running OR end_running)),
		count(*) FILTER(WHERE capture_phase='saved'),
		count(*) FILTER(WHERE known AND (capture_phase='failed' OR extract_phase IN `+unifiedWorkFailed+` OR session_end_phase IN `+unifiedWorkFailed+`)),
		count(*) FILTER(WHERE known AND end_pending),
		count(*) FILTER(WHERE known AND end_running),
		count(*) FILTER(WHERE known AND session_end_phase IN `+unifiedWorkFailed+`),
		count(*) FILTER(WHERE NOT known),
		count(*) FILTER(WHERE NOT known AND coalesce(json_extract(meta_json,'$.extract_checked_at'),'')<>''),
		count(*) FILTER(WHERE NOT known AND coalesce(json_extract(meta_json,'$.extract_checked_at'),'')<>'' AND archive_state='available'),
		count(*) FILTER(WHERE known AND capture_phase='pending'),
		count(*) FILTER(WHERE known AND capture_phase='claimed'),
		count(*) FILTER(WHERE known AND capture_phase='saved' AND extract_phase IN `+unifiedWorkQueued+`),
		count(DISTINCT extract_batch_id) FILTER(WHERE known AND running AND extract_batch_id<>''),
		count(*) FILTER(WHERE known AND running AND extract_batch_id<>''),
		count(*) FILTER(WHERE known AND running AND extract_batch_id='')
		FROM work`, project).Scan(&out.Pending, &out.Processing, &out.Succeeded, &out.Failed,
		&out.FlushPending, &out.FlushProcessing, &out.FlushFailed, &out.Unconfirmed, &out.Checked, &out.CheckedArchived,
		&out.CapturePending, &out.CaptureProcessing, &out.ExtractionPending, &out.ExtractionBatches, &out.ExtractionRecords, &out.ExtractionUnbatched)
	return
}

func (s *UnifiedStore) ReadInboxFailures(ctx context.Context, project string) ([]InboxFailureRow, error) {
	return unifiedInboxFailures(ctx, s.Reader(), project)
}

func unifiedInboxFailures(ctx context.Context, db sqlReader, project string) ([]InboxFailureRow, error) {
	return readGatewayRows(ctx, db, `SELECT coalesce(task_id,nullif(extract_batch_id,''),CAST(row_id AS TEXT)),project_id,
		coalesce(nullif(json_extract(meta_json,'$.extract_error_code'),''),json_extract(meta_json,'$.extract_error'),'processing_failed'),
		coalesce(json_extract(meta_json,'$.extract_attempts'),0),updated_at,coalesce(json_extract(meta_json,'$.extract_error_at'),updated_at),
		archive_state='available',capture_phase='saved' AND archive_state<>'deleted',extract_attempt_id,extract_phase
		FROM messages m WHERE (?1='' OR project_id=?1) AND `+unifiedWorkKnown+` AND `+unifiedWorkActive+`
		AND (capture_phase='failed' OR extract_phase IN `+unifiedWorkFailed+` OR session_end_phase IN `+unifiedWorkFailed+`)
		ORDER BY updated_at DESC,row_id LIMIT 20`, func(row scanner) (f InboxFailureRow, err error) {
		err = row.Scan(&f.ID, &f.ProjectID, &f.LastError, &f.Attempts, &f.UpdatedAt, &f.LastErrorAt, &f.ArchiveAvailable, &f.Saved, &f.ExtractAttemptID, &f.ExtractFailedPhase)
		return
	}, project)
}

func (s *UnifiedStore) RawSessionDirectory() string {
	return `(SELECT s.dataset_id,s.session_id,s.agent_id,s.user_id,s.started_at,s.last_activity_at,s.sort_ts_desc_key,
		s.parent_session_id,s.root_session_id,s.subagent_role,s.nesting_depth,s.is_top_level,s.child_count,
		s.status,s.qa_count AS msg_count,s.trace_count AS tool_calls,s.archive_msg_count>0 AS archived,
		s.title AS archive_title,s.auxiliary_kind FROM sessions s JOIN projects p ON p.dataset_id=s.dataset_id
		WHERE s.status<>'deleted' AND p.kind='project' AND p.status='active')`
}

const unifiedArchiveRows = ` FROM messages m WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
	AND archive_state='available' AND EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=m.dataset_id AND p.kind='project' AND p.status='active')`
const unifiedArchiveMessageID = `coalesce(nullif(json_extract(m.meta_json,'$.message_id'),''),nullif(m.entry_id,''),m.task_id,'')`
const unifiedArchiveBody = `coalesce(json_extract(m.payload_json,'$.content'),m.payload_json)`

func (s *UnifiedStore) ArchivedSessionUpper(ctx context.Context, scope CaptureArchiveScope) (upper int64, err error) {
	return unifiedArchivedSessionUpper(ctx, s.Reader(), scope)
}

func unifiedArchivedSessionUpper(ctx context.Context, db sqlReader, scope CaptureArchiveScope) (upper int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT coalesce(max(row_id),0)`+unifiedArchiveRows,
		scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID).Scan(&upper)
	return
}

func (s *UnifiedStore) ArchivedSessionCounts(ctx context.Context, scope CaptureArchiveScope, upper int64) (messages, tools int, err error) {
	return unifiedArchivedSessionCounts(ctx, s.Reader(), scope, upper)
}

func unifiedArchivedSessionCounts(ctx context.Context, db sqlReader, scope CaptureArchiveScope, upper int64) (messages, tools int, err error) {
	err = db.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE kind='capture_qa'),count(*) FILTER(WHERE kind='capture_trace')`+
		unifiedArchiveRows+` AND row_id<=?`, scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, upper).Scan(&messages, &tools)
	return
}

func (s *UnifiedStore) ReadArchivedSessionPage(ctx context.Context, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	return unifiedArchivedSessionPage(ctx, s.Reader(), scope, kind, upper, limit, offset)
}

func unifiedArchivedSessionPage(ctx context.Context, db sqlReader, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	return readGatewayRows(ctx, db, `SELECT `+unifiedArchiveMessageID+`,CAST(row_id AS TEXT),`+unifiedArchiveBody+`,
		CASE WHEN kind<>'capture_qa' OR auxiliary_kind<>'' THEN '' WHEN coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>'' THEN 'queued'
			WHEN delivery_purpose='archive_only' THEN 'available' ELSE '' END,auxiliary_kind`+unifiedArchiveRows+
		` AND kind=? AND row_id<=? ORDER BY event_at,row_id LIMIT ? OFFSET ?`, scanUnifiedArchiveMessage,
		scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID, kind, upper, limit, offset)
}

func scanUnifiedArchiveMessage(row scanner) (m ArchivedSessionMessage, err error) {
	err = row.Scan(&m.ID, &m.ArchiveID, &m.Body, &m.ManualState, &m.AuxiliaryKind)
	return
}

func (s *UnifiedStore) RecentArchivedQA(ctx context.Context, dataset, session, agent, user string) ([]ArchivedSessionMessage, error) {
	return readGatewayRows(ctx, s.Reader(), `SELECT entry_id,CAST(row_id AS TEXT),`+unifiedArchiveBody+`,'',auxiliary_kind`+
		unifiedArchiveRows+` AND kind='capture_qa' AND auxiliary_kind='' ORDER BY event_at DESC,row_id DESC LIMIT 6`,
		scanUnifiedArchiveMessage, dataset, session, agent, user)
}

func (s *UnifiedStore) ArchivedSessionMessage(ctx context.Context, dataset, session, agent, user, kind, id string) (message, body string, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT `+unifiedArchiveMessageID+`,`+unifiedArchiveBody+` `+
		unifiedArchiveRows+` AND kind=? AND row_id=?`, dataset, session, agent, user, kind, id).Scan(&message, &body)
	return
}

// GatewayArchiveSource exposes the archive receipt columns shared by MCP
// paging and anchor lookup.
func GatewayArchiveSource(unified bool) string {
	if !unified {
		return ` FROM conversation WHERE record_kind='message' AND archive_state='available'`
	}
	return ` FROM (SELECT row_id AS message_row_id,project_id,dataset_id,entry_id,session_id,agent_id,user_id,
		kind,event_at,payload_json FROM messages WHERE archive_state='available' AND kind IN ('capture_qa','capture_trace')) WHERE 1=1`
}
