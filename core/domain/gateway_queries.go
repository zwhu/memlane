package domain

import (
	"context"
	"database/sql"
	"errors"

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

type ArchivedExtractionActor struct {
	ID     string
	Manual bool
}

func readStringGatewayRows(ctx context.Context, db sqlReader, query string, args ...any) ([]string, error) {
	return readGatewayRows(ctx, db, query, func(row scanner) (string, error) { var id string; err := row.Scan(&id); return id, err }, args...)
}

type InboxCatalogPublication struct {
	Pending, Failed int
	Error, ErrorAt  string
}

func ReadInboxCatalogPublication(ctx context.Context, db sqlReader, project string) (out InboxCatalogPublication, err error) {
	err = db.QueryRowContext(ctx, `WITH work AS (
		SELECT status,payload_json,updated_at FROM ops_records WHERE `+unifiedCatalogPublish+`
		AND (?1='' OR json_extract(payload_json,'$.project_id')=?1)
	)
	SELECT count(*) FILTER(WHERE status='pending'),count(*) FILTER(WHERE status='failed'),
		coalesce((SELECT json_extract(payload_json,'$.last_error') FROM work WHERE status='failed' ORDER BY updated_at DESC LIMIT 1),''),
		coalesce((SELECT json_extract(payload_json,'$.last_error_at') FROM work WHERE status='failed' ORDER BY updated_at DESC LIMIT 1),'')
	FROM work`, project).Scan(&out.Pending, &out.Failed, &out.Error, &out.ErrorAt)
	return
}

type InboxWorkSnapshot struct {
	Pending, Processing, Succeeded, Failed                    int
	FlushPending, FlushProcessing, FlushFailed                int
	Unconfirmed, Checked, CheckedArchived                     int
	CapturePending, CaptureProcessing, ExtractionPending      int
	ExtractionBatches, ExtractionRecords, ExtractionUnbatched int
}

type InboxFailureRow struct {
	ID, ProjectID, LastError, UpdatedAt, LastErrorAt, ExtractAttemptID, ExtractFailedPhase string
	Attempts                                                                               int
	ArchiveAvailable, Saved                                                                bool
}

func RawSessionDirectory(_ bool) string {
	return unifiedRawSessionDirectory
}

func ArchivedSessionUpper(ctx context.Context, db sqlReader, scope CaptureArchiveScope) (int64, error) {
	return unifiedArchivedSessionUpper(ctx, db, scope)
}

func ArchivedSessionCounts(ctx context.Context, db sqlReader, scope CaptureArchiveScope, upper int64) (int, int, error) {
	return unifiedArchivedSessionCounts(ctx, db, scope, upper)
}

func ReadArchivedSessionPage(ctx context.Context, db sqlReader, scope CaptureArchiveScope, kind string, upper int64, limit, offset int) ([]ArchivedSessionMessage, error) {
	return unifiedArchivedSessionPage(ctx, db, scope, kind, upper, limit, offset)
}

type ArchivedSessionMessage struct{ ID, ArchiveID, Body, ManualState, AuxiliaryKind string }

func (s *UnifiedStore) IsManagedProjectDataset(ctx context.Context, dataset string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE status='active'
		AND is_protected=0 AND ((kind='project' AND (memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)
			OR memlane_catalog_identity(code_dataset_id)=memlane_catalog_identity(?)))
			OR (kind='code' AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?))))`, dataset, dataset, dataset).Scan(&exists)
	return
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

func (s *UnifiedStore) RegisteredProjectDatasets(ctx context.Context) ([]string, error) {
	return readStringGatewayRows(ctx, s.Reader(), `SELECT dataset_id FROM projects WHERE status='active' AND kind IN ('project','code')
		UNION SELECT code_dataset_id FROM projects WHERE status='active' AND kind='project' AND code_dataset_id<>''`)
}

func (s *UnifiedStore) CaptureSessionDatasets(ctx context.Context, session string) ([]string, error) {
	return readStringGatewayRows(ctx, s.Reader(), `SELECT DISTINCT dataset_id FROM messages WHERE session_id=?`, session)
}

func (s *UnifiedStore) HasManagedArchivedSession(ctx context.Context, dataset, session string) (exists bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN projects p ON p.dataset_id=m.dataset_id
		WHERE m.session_id=?2 AND m.archive_state<>'' AND m.dataset_id=?1 AND p.status='active' AND p.kind='project')`, dataset, session).Scan(&exists)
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
	return readGatewayRows(ctx, db, `SELECT id,host_profile FROM agents WHERE kind='codex' AND host_profile<>''`, readGatewayPair)
}

func CodexTitleAliases(ctx context.Context, db sqlReader) ([][2]string, error) {
	return readGatewayRows(ctx, db, `SELECT a.value,p.dataset_id FROM projects p,json_each(p.aliases_json) a
		WHERE p.kind='project' AND p.status='active' ORDER BY p.id DESC`, readGatewayPair)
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

func (s *Store) ReadInboxCatalogPublication(ctx context.Context, project string) (InboxCatalogPublication, error) {
	return ReadInboxCatalogPublication(ctx, s.Reader(), project)
}

func (s *UnifiedStore) ReadInboxWorkSnapshot(ctx context.Context, project string) (InboxWorkSnapshot, error) {
	return unifiedInboxWorkSnapshot(ctx, s.Reader(), project)
}

func ReadInboxWorkSnapshot(ctx context.Context, db sqlReader, project string) (InboxWorkSnapshot, error) {
	return unifiedInboxWorkSnapshot(ctx, db, project)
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

func ReadInboxFailures(ctx context.Context, db sqlReader, project string) ([]InboxFailureRow, error) {
	return unifiedInboxFailures(ctx, db, project)
}

func unifiedInboxFailures(ctx context.Context, db sqlReader, project string) ([]InboxFailureRow, error) {
	return readGatewayRows(ctx, db, `SELECT coalesce(task_id,nullif(extract_batch_id,''),CAST(row_id AS TEXT)),project_id,
		coalesce(nullif(json_extract(meta_json,'$.extract_error_code'),''),json_extract(meta_json,'$.extract_error'),'processing_failed'),
		max(coalesce(json_extract(meta_json,'$.extract_attempts'),0),coalesce(json_extract(meta_json,'$.capture_attempts'),0),1),
		updated_at,coalesce(json_extract(meta_json,'$.extract_error_at'),updated_at),
		archive_state='available',capture_phase='saved' AND archive_state<>'deleted',extract_attempt_id,extract_phase
		FROM messages m WHERE (?1='' OR project_id=?1) AND `+unifiedWorkKnown+` AND `+unifiedWorkActive+`
		AND (capture_phase='failed' OR extract_phase IN `+unifiedWorkFailed+` OR session_end_phase IN `+unifiedWorkFailed+`)
		ORDER BY updated_at DESC,row_id LIMIT 20`, func(row scanner) (f InboxFailureRow, err error) {
		err = row.Scan(&f.ID, &f.ProjectID, &f.LastError, &f.Attempts, &f.UpdatedAt, &f.LastErrorAt, &f.ArchiveAvailable, &f.Saved, &f.ExtractAttemptID, &f.ExtractFailedPhase)
		return
	}, project)
}

func (s *UnifiedStore) RawSessionDirectory() string { return unifiedRawSessionDirectory }

const unifiedRawSessionDirectory = `(SELECT s.dataset_id,s.session_id,s.agent_id,s.user_id,s.started_at,s.last_activity_at,s.sort_ts_desc_key,
		s.parent_session_id,s.root_session_id,s.subagent_role,s.nesting_depth,s.is_top_level,s.child_count,
		s.status,s.qa_count AS msg_count,s.trace_count AS tool_calls,s.archive_msg_count>0 AS archived,
		s.title AS archive_title,s.auxiliary_kind FROM sessions s JOIN projects p ON p.dataset_id=s.dataset_id
		WHERE s.status<>'deleted' AND p.kind='project' AND p.status='active')`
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

func GatewayArchiveSource(_ bool) string {
	return ` FROM (SELECT row_id AS message_row_id,project_id,dataset_id,entry_id,session_id,agent_id,user_id,
		kind,event_at,payload_json FROM messages WHERE archive_state='available' AND kind IN ('capture_qa','capture_trace')) WHERE 1=1`
}

func UntaggedSessionsForTitles(ctx context.Context, db sqlReader, idsJSON string) ([]UntaggedSession, error) {
	return readGatewayRows(ctx, db, `WITH wanted(id) AS (SELECT value FROM json_each(?))
		SELECT dataset_id,session_id,user_id FROM sessions WHERE agent_id='' AND status<>'deleted' AND session_id IN wanted
		UNION SELECT memlane_catalog_identity(dataset_id),session_id,user_id FROM messages
		WHERE archive_state IN ('available','legacy_missing') AND agent_id='' AND session_id IN wanted`,
		func(row scanner) (item UntaggedSession, err error) {
			err = row.Scan(&item.DatasetID, &item.SessionID, &item.UserID)
			return
		}, idsJSON)
}
