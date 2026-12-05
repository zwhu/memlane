package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"
)

func (s *UnifiedStore) GatewayAccess(ctx context.Context, project, dataset, agent string) (EffectiveACL, int, error) {
	return unifiedGatewayAccess(ctx, s.Reader(), project, dataset, agent)
}

func unifiedGatewayAccess(ctx context.Context, db sqlReader, project, dataset, agent string) (acl EffectiveACL, revision int, err error) {
	return evaluateUnifiedACL(ctx, db, "project", project, dataset, agent, true)
}

type UnifiedGatewayWork struct {
	UnifiedMessage
	UnifiedMessageVersion
	DocumentID, ContentHash, EngineUserID string
	Automatic                             bool
}

const unifiedGatewayFallback = `EXISTS(SELECT 1 FROM model_profiles WHERE is_active=1 AND removed=0 AND mode='in_session' AND provider<>'')`
const unifiedGatewayHostOnly = `EXISTS(SELECT 1 FROM model_profiles WHERE is_active=1 AND removed=0 AND mode='in_session' AND provider='')`
const unifiedGatewayExtractable = `((extract_phase IN ('queued','retry_backoff') AND NOT ` + unifiedGatewayHostOnly + `)
	OR (extract_phase IN ('in_session_waiting','in_session_failed') AND extract_ready_at<>'' AND ` + unifiedGatewayFallback + `))`

// NextGatewayWork returns either one delivery or the queued entries of one session
// owned by the same capture actor. The worker serializes this selection.
func (s *UnifiedStore) NextGatewayWork(ctx context.Context) ([]UnifiedGatewayWork, error) {
	return s.nextGatewayWork(ctx, 0)
}

func (s *UnifiedStore) GatewayExtractionForDelivery(ctx context.Context, rowID int64) ([]UnifiedGatewayWork, error) {
	return s.nextGatewayWork(ctx, rowID)
}

func (s *UnifiedStore) nextGatewayWork(ctx context.Context, deliveredRow int64) ([]UnifiedGatewayWork, error) {
	rows, err := s.Reader().QueryContext(ctx, `WITH eligible AS NOT MATERIALIZED (
		SELECT m.*, (`+unifiedGatewayExtractable+`) AS ready_to_extract FROM messages m WHERE `+unifiedWorkKnown+`
		AND (m.capture_phase='pending' OR m.extract_ready_at='' OR m.extract_ready_at<=?)
		AND NOT EXISTS (SELECT 1 FROM messages u WHERE u.dataset_id=m.dataset_id AND u.session_id=m.session_id AND u.archive_state<>'deleted'
			AND (u.extract_result_unknown=1 OR coalesce(json_extract(u.meta_json,'$.session_end_result_unknown'),0)=1))
	), first AS (
		SELECT * FROM eligible WHERE archive_state='available' AND task_id IS NOT NULL
		AND ((?2=0 AND capture_phase='pending' AND entry_id='') OR (capture_phase='saved' AND ready_to_extract AND (?2=0 OR row_id=?2)))
		ORDER BY (capture_phase='pending') DESC,row_id LIMIT 1)
		SELECT m.row_id,m.updated_at,m.task_id,m.dataset_id,m.project_id,m.session_id,m.agent_id,m.user_id,
		m.kind,m.native_idem_key,m.capture_phase,m.delivery_purpose,m.payload_json,m.entry_id,
		coalesce(json_extract(m.meta_json,'$.document_id'),''),coalesce(json_extract(m.meta_json,'$.content_hash'),''),
		coalesce(json_extract(m.meta_json,'$.automatic'),1),coalesce(json_extract(m.meta_json,'$.engine_user_id'),'')
		FROM eligible m JOIN first f ON m.row_id=f.row_id OR
		(f.capture_phase='saved' AND f.kind IN ('capture_qa','capture_trace') AND m.dataset_id=f.dataset_id
		AND coalesce(json_extract(m.meta_json,'$.engine_user_id'),'')=coalesce(json_extract(f.meta_json,'$.engine_user_id'),'')
		AND m.session_id=f.session_id AND m.agent_id=f.agent_id AND m.user_id=f.user_id
		AND (m.delivery_purpose='in_session_pending')=(f.delivery_purpose='in_session_pending')
		AND coalesce(json_extract(m.meta_json,'$.automatic'),1)=coalesce(json_extract(f.meta_json,'$.automatic'),1)
		AND m.kind IN ('capture_qa','capture_trace') AND m.archive_state='available' AND m.task_id IS NOT NULL
		AND m.capture_phase='saved' AND m.ready_to_extract)
		ORDER BY m.event_at,m.row_id`, NowUTCMicro(), deliveredRow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnifiedGatewayWork
	for rows.Next() {
		var w UnifiedGatewayWork
		if err := rows.Scan(&w.RowID, &w.UpdatedAt, &w.TaskID, &w.DatasetID, &w.ProjectID, &w.SessionID, &w.AgentID, &w.UserID,
			&w.Kind, &w.NativeIdempotencyKey, &w.CapturePhase, &w.DeliveryPurpose, &w.PayloadJSON, &w.EntryID, &w.DocumentID, &w.ContentHash, &w.Automatic, &w.EngineUserID); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *UnifiedStore) FinishGatewayDelivery(ctx context.Context, w UnifiedGatewayWork, entry, doc, hash string) error {
	if w.Kind == "document" && doc == "" || w.Kind != "document" && entry == "" {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var phase, savedEntry string
		if err := tx.QueryRowContext(ctx, `SELECT capture_phase,entry_id FROM messages WHERE row_id=?`, w.RowID).Scan(&phase, &savedEntry); err != nil {
			return rowError(err)
		}
		// Engines sharing this store can commit the receipt atomically with ingest.
		if phase == "saved" && savedEntry != "" && savedEntry == entry {
			return nil
		}
		stamp := NowUTCMicro()
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET capture_phase='saved',entry_id=?,
      extract_phase=CASE WHEN delivery_purpose='in_session_pending' THEN 'in_session_waiting' ELSE 'queued' END,
      meta_json=json_patch(meta_json,json_object('document_id',?,'content_hash',?,'capture_phase_at',?)),updated_at=?
      WHERE row_id=? AND capture_phase='pending' AND extract_phase='awaiting_capture' AND archive_state='available'
      AND `+unifiedInboxActiveProject, entry, doc, hash, stamp, stamp, w.RowID))
	})
}

func (s *UnifiedStore) ClaimGatewayExtraction(ctx context.Context, work []UnifiedGatewayWork, attempt string) (lease UnifiedCommitLease, err error) {
	w := work[0]
	lease = UnifiedCommitLease{ProjectID: w.ProjectID, DatasetID: w.DatasetID, AgentID: w.AgentID, Automatic: w.Automatic, AttemptID: attempt, BatchID: attempt}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		acl, revision, err := unifiedGatewayAccess(ctx, tx, w.ProjectID, w.DatasetID, w.AgentID)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || w.Automatic && !acl.CanAutoProcess {
			return ErrForbidden
		}
		lease.RegistryRevision, lease.AutoCaptureVersion = revision, acl.AutoCaptureVersion
		stamp := NowUTCMicro()
		for i := range work {
			if err := affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='claimed',extract_attempt_id=?,extract_batch_id=?,updated_at=?,
				meta_json=CASE WHEN delivery_purpose='in_session_pending' THEN json_set(meta_json,'$.in_session_fallback_attempt_id',?) ELSE meta_json END
				WHERE row_id=? AND updated_at=? AND archive_state='available' AND `+unifiedGatewayExtractable+` AND `+unifiedWorkKnown,
				attempt, attempt, stamp, attempt, work[i].RowID, work[i].UpdatedAt)); err != nil {
				return err
			}
			work[i].UpdatedAt = stamp
		}
		return nil
	})
	return
}

func (s *UnifiedStore) AdvanceGatewayExtraction(ctx context.Context, attempt, phase string) error {
	var previous, stampKey string
	switch phase {
	case "dispatched":
		previous, stampKey = "claimed", "$.extract_dispatched_at"
	case "engine_started":
		previous, stampKey = "dispatched", "$.extract_engine_started_at"
	default:
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		// updated_at is the lease version used by the engine commit hook.
		return execSQL(ctx, tx, `UPDATE messages SET extract_phase=?,meta_json=json_set(meta_json,?,?)
			WHERE extract_attempt_id=? AND extract_phase=? AND extract_result_unknown=0`, phase, stampKey, NowUTCMicro(), attempt, previous)
	})
}

func (s *UnifiedStore) SettleGatewayExtraction(ctx context.Context, work []UnifiedGatewayWork, attempt, phase, code string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		stamp := FormatUTCMicro(now)
		for _, w := range work {
			var tries int
			next, ready := phase, ""
			if phase == "retry_backoff" {
				if err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.extract_attempts'),0)
					FROM messages WHERE row_id=?`, w.RowID).Scan(&tries); err != nil {
					return err
				}
				backoff := [...]time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}
				if tries >= len(backoff) {
					next = "failed_permanent"
				} else {
					ready = FormatUTCMicro(now.Add(backoff[tries]))
					tries++
				}
			}
			if w.DeliveryPurpose == "in_session_pending" {
				switch next {
				case "queued":
					ready = stamp
					next = "in_session_failed"
				case "failed_permanent", "retry_backoff":
					next = "in_session_failed"
				}
			}
			if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase=CASE WHEN ?='unknown' THEN extract_phase ELSE ? END,
				extract_result_unknown=(?='unknown'), extract_ready_at=?, updated_at=?,
				meta_json=json_patch(meta_json,json_object('extract_error_code',?,'extract_error_at',CASE WHEN ?<>'' THEN ? ELSE NULL END,
					'extract_attempts', CASE WHEN ? THEN ? ELSE json_extract(meta_json,'$.extract_attempts') END))
				WHERE row_id=? AND ((extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND extract_attempt_id=?)
					OR (?='' AND extract_phase IN ('queued','retry_backoff','in_session_waiting','in_session_failed') AND updated_at=?))`,
				next, next, next, ready, stamp, code, code, stamp, phase == "retry_backoff", tries, w.RowID, attempt, attempt, w.UpdatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *UnifiedStore) EnqueueGatewayCapture(ctx context.Context, m UnifiedMessage, automatic bool) (string, error) {
	task, _, err := s.EnqueueGatewayCaptureWithPurpose(ctx, m, automatic)
	return task, err
}

func (s *UnifiedStore) EnqueueGatewayCaptureWithPurpose(ctx context.Context, m UnifiedMessage, automatic bool) (string, string, error) {
	task := m.TaskID
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		acl, _, err := unifiedGatewayAccess(ctx, tx, m.ProjectID, m.DatasetID, m.AgentID)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || automatic && !acl.CanCapture {
			return ErrForbidden
		}
		var same bool
		err = tx.QueryRowContext(ctx, `SELECT task_id, delivery_purpose, dataset_id=? AND kind=? AND json_extract(payload_json,'$.content')=json_extract(?,'$.content')
			FROM messages WHERE capture_key=?`, m.DatasetID, m.Kind, m.PayloadJSON, m.CaptureKey).Scan(&task, &m.DeliveryPurpose, &same)
		if err == nil {
			if !same {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case m.AuxiliaryKind != "", automatic && !acl.CanAutoProcess && (m.DeliveryPurpose == "qa" || m.DeliveryPurpose == "tool_evidence"):
			m.DeliveryPurpose, m.ExtractPhase = "archive_only", "not_required"
		case m.DeliveryPurpose == "qa" && acl.CanAutoProcess:
			var inSession bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM model_profiles WHERE is_active=1 AND removed=0 AND mode='in_session')").Scan(&inSession); err != nil {
				return err
			}
			if inSession {
				m.DeliveryPurpose = "in_session_pending"
				m.ReadyAt = FormatUTCMicro(time.Now().Add(time.Hour))
			}
		}
		m.CapturePhase = "pending"
		if m.DeliveryPurpose == "archive_only" {
			m.CapturePhase = "saved"
		}
		return insertUnifiedMessage(ctx, tx, m, new(int64))
	})
	return task, m.DeliveryPurpose, err
}

func (s *Store) CaptureArchiveID(ctx context.Context, task, agent string) (id string, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT cast(row_id AS TEXT) FROM messages
		WHERE task_id=? AND agent_id=? AND archive_state='available'`, task, agent).Scan(&id)
	return id, rowError(err)
}

type UnifiedGatewaySession struct {
	UnifiedSessionPageRow
	ProjectID               string
	MessageCount, ToolCount int
}

func (s *UnifiedStore) ListGatewaySessions(ctx context.Context, project string) ([]UnifiedGatewaySession, error) {
	rows, err := s.Reader().QueryContext(ctx, `SELECT s.project_id,s.dataset_id,s.session_id,s.user_id,s.agent_id,
		coalesce(nullif(s.title,''),s.session_id),s.qa_count,s.trace_count,s.child_count
		FROM sessions s JOIN projects p ON p.dataset_id=s.dataset_id
		WHERE p.status='active' AND (?='' OR p.id=?) AND s.status<>'deleted' AND s.is_top_level=1
		AND s.auxiliary_kind<>'codex_title' ORDER BY s.sort_ts_desc_key,s.dataset_id,s.user_id,s.agent_id,s.session_id LIMIT 100`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnifiedGatewaySession
	for rows.Next() {
		var s UnifiedGatewaySession
		if err := rows.Scan(&s.ProjectID, &s.DatasetID, &s.ID, &s.UserID, &s.AgentID, &s.Title, &s.MessageCount, &s.ToolCount, &s.ChildCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s *UnifiedStore) FailGatewayDelivery(ctx context.Context, w UnifiedGatewayWork) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET capture_phase='failed',extract_phase='failed_permanent',updated_at=?
			WHERE row_id=? AND capture_phase='pending'`, NowUTCMicro(), w.RowID))
	})
}

func (s *UnifiedStore) ResolveGatewayProject(ctx context.Context, id, workspace, binding, session string) (Project, error) {
	if id != "" {
		return s.GetProject(ctx, id)
	}
	for path := filepath.Clean(workspace); filepath.IsAbs(path); path = filepath.Dir(path) {
		err := s.Reader().QueryRowContext(ctx, `SELECT p.id FROM projects p
			WHERE p.status='active' AND p.kind='project' AND (p.root_path=? OR EXISTS
			(SELECT 1 FROM json_each(p.aliases_json) WHERE value=?)) ORDER BY p.id LIMIT 1`, path, path).Scan(&id)
		if err == nil {
			return s.GetProject(ctx, id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Project{}, err
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	if session == "" {
		return Project{}, ErrNotFound
	}
	err := s.Reader().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.project_id') FROM ops_records
		WHERE kind='session_binding' AND scope_id='' AND subject_id='' AND status='active' AND ref_id IN (?,?)
		ORDER BY (ref_id=?) DESC LIMIT 1`, binding, session, binding).Scan(&id)
	if err != nil {
		return Project{}, rowError(err)
	}
	return s.GetProject(ctx, id)
}

func (s *UnifiedStore) RecoverGatewayWork(ctx context.Context) error {
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase=CASE WHEN delivery_purpose='in_session_pending' THEN 'in_session_failed' ELSE 'queued' END,updated_at=?
			WHERE extract_phase='claimed' AND `+unifiedWorkKnown, NowUTCMicro()); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE messages SET session_end_phase='queued',updated_at=?
	WHERE session_end_phase='claimed' AND `+unifiedWorkKnown, NowUTCMicro()); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE messages SET
	extract_result_unknown=extract_result_unknown OR extract_phase IN ('dispatched','engine_waiting','engine_started'),
	meta_json=CASE WHEN session_end_phase IN ('dispatched','engine_waiting','engine_started')
		THEN json_set(meta_json,'$.session_end_result_unknown',1) ELSE meta_json END,updated_at=?
	WHERE extract_phase IN ('dispatched','engine_waiting','engine_started')
		OR session_end_phase IN ('dispatched','engine_waiting','engine_started')`, NowUTCMicro())
	}); err != nil {
		return err
	}
	type attemptRow struct {
		dataset string
		id      int64
	}
	rows, err := readGatewayRows(ctx, s.Reader(), `SELECT dataset_id,row_id FROM messages
		WHERE archive_state<>'deleted' AND NOT (`+unifiedWorkKnown+`)`, func(row scanner) (r attemptRow, err error) {
		err = row.Scan(&r.dataset, &r.id)
		return
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := s.ReconcileUnknownAttempt(ctx, row.dataset, row.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *UnifiedStore) OllamaSchemaEvidence(ctx context.Context, digest string) (map[string]string, error) {
	var raw string
	err := s.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(v.payload_json,'$.payload.ollama_schema_evidence'),
		json_extract(v.payload_json,'$.payload.native_schema_evidence'),'{}')
		FROM ops_records v JOIN model_profiles p ON p.profile_id=v.subject_id AND p.revision=json_extract(v.payload_json,'$.profile_revision')
		WHERE v.kind='model_validation' AND v.status='passed' AND p.digest=?
		ORDER BY v.updated_at DESC LIMIT 1`, digest).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var evidence map[string]string
	err = json.Unmarshal([]byte(raw), &evidence)
	return evidence, err
}

type UnifiedGatewayInboxCounts struct {
	Pending, Processing, Succeeded, Failed int
}

func (s *UnifiedStore) GatewayInboxCounts(ctx context.Context, project string) (out UnifiedGatewayInboxCounts, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE capture_phase='pending'),
		count(*) FILTER (WHERE capture_phase='claimed'),
		count(*) FILTER (WHERE capture_phase='saved'),
		count(*) FILTER (WHERE capture_phase='failed')
		FROM messages WHERE task_id IS NOT NULL AND (?='' OR project_id=?)`, project, project).
		Scan(&out.Pending, &out.Processing, &out.Succeeded, &out.Failed)
	return
}

func (s *UnifiedStore) GetRegistryDefaults(ctx context.Context) (p RegistryDefaults, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.access'),'maintain'),
		coalesce(json_extract(payload_json,'$.capture'),1),coalesce(json_extract(payload_json,'$.auto_process'),1),
		coalesce(json_extract(payload_json,'$.registry_revision'),0),coalesce(json_extract(payload_json,'$.tool_graph'),'{}'),
		coalesce(json_extract(payload_json,'$.service_namespace'),''),coalesce(json_extract(payload_json,'$.runtime_catalog_imported'),0),
		coalesce(json_extract(payload_json,'$.reserved_datasets'),'[]'),
		coalesce(json_extract(payload_json,'$.host_targets'),'{}'),coalesce(json_extract(payload_json,'$.extra'),'{}')
		FROM (SELECT coalesce((SELECT payload_json FROM ops_records WHERE `+unifiedDefaults+`),'{}') payload_json)`).
		Scan(&p.Access, &p.Capture, &p.AutoProcess, &p.Revision, &p.ToolGraphJSON, &p.ServiceNamespace,
			&p.RuntimeCatalogImported, &p.ReservedDatasetsJSON, &p.HostTargetsJSON, &p.ExtraJSON)
	return
}

func (s *UnifiedStore) RecordCaptureFilterEvent(ctx context.Context, event CaptureFilterEvent) (CaptureFilterEvent, error) {
	event.ID, event.OccurredAt = rand.Text(), NowUTCMicro()
	payload, err := json.Marshal(event)
	if err != nil {
		return CaptureFilterEvent{}, err
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,status,payload_json,created_at,updated_at)
			VALUES(?,'filter_event','committed',?,?,?)`, event.ID, string(payload), event.OccurredAt, event.OccurredAt); err != nil {
			return err
		}
		return execSQL(ctx, tx, `DELETE FROM ops_records WHERE id IN (
			SELECT id FROM ops_records WHERE kind='filter_event' AND json_extract(payload_json,'$.project_id')=?
			ORDER BY created_at DESC,id LIMIT -1 OFFSET ?)`, event.ProjectID, captureFilterRetention)
	})
	return event, err
}

func (s *UnifiedStore) ListProjects(ctx context.Context) ([]Project, error) {
	return queryList(ctx, s.Reader(), scanUnifiedProject, `SELECT `+unifiedProjectColumns+
		` FROM projects WHERE kind='project' AND status='active' ORDER BY id`)
}

func (s *UnifiedStore) GatewayProjectCounts(ctx context.Context, dataset string) (knowledge, raw, sessions int, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM memories WHERE dataset_id=?1 AND kind IN ('memory','direct') AND lifecycle_state IN ('active','stale')),
		(SELECT count(*) FROM memories WHERE dataset_id=?1 AND kind='file' AND lifecycle_state='active'),
		(SELECT count(*) FROM sessions WHERE dataset_id=?1 AND is_top_level=1 AND status<>'deleted' AND auxiliary_kind<>'codex_title')`,
		dataset).Scan(&knowledge, &raw, &sessions)
	return
}

func (s *UnifiedStore) ListUserProfiles(ctx context.Context) ([]UserProfile, error) {
	return readGatewayRows(ctx, s.Reader(), `SELECT `+unifiedUserProfileColumns+` FROM ops_records
		WHERE kind='user_profile' ORDER BY json_extract(payload_json,'$.instance_id')`, scanUserProfile)
}

const unifiedUserProfileColumns = `coalesce(json_extract(payload_json,'$.instance_id'),''),
	coalesce(json_extract(payload_json,'$.profile_kind'),''),
	coalesce(json_extract(payload_json,'$.operation_id'),''),coalesce(json_extract(payload_json,'$.method'),''),
	coalesce(json_extract(payload_json,'$.legacy_status'),status),scope_id,
	coalesce(json_extract(payload_json,'$.document_dataset_id'),''),coalesce(json_extract(payload_json,'$.document_data_id'),''),
	coalesce(json_extract(payload_json,'$.previous_dataset_id'),''),coalesce(json_extract(payload_json,'$.previous_data_id'),''),
	coalesce(json_extract(payload_json,'$.content_hash'),''),coalesce(json_extract(payload_json,'$.started_epoch'),0),
	coalesce(json_extract(payload_json,'$.updated_epoch'),0),coalesce(json_extract(payload_json,'$.progress'),'{}'),
	coalesce(json_extract(payload_json,'$.extra'),'{}')`

func (s *UnifiedStore) GetUserProfile(ctx context.Context, id string) (UserProfile, error) {
	return scanUserProfile(s.Reader().QueryRowContext(ctx, `SELECT `+unifiedUserProfileColumns+` FROM ops_records
		WHERE kind='user_profile' AND ref_id='current:'||?`, id))
}

func (s *UnifiedStore) DeleteUserProfile(ctx context.Context, id string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `DELETE FROM ops_records WHERE kind='user_profile' AND ref_id='current:'||?`, id))
	})
}

func (s *UnifiedStore) UpsertUserProfile(ctx context.Context, p UserProfile) error {
	return s.upsertProfileOperation(ctx, "user_profile", "current:"+p.InstanceID, UserProfileAttempt{
		OperationID: p.OperationID, InstanceID: p.InstanceID, Kind: p.Kind, Method: p.Method, Status: p.Status, DatasetID: p.DatasetID,
		Document: p.Document, Previous: p.Previous, ContentHash: p.ContentHash, StartedAt: p.StartedAt, UpdatedAt: p.UpdatedAt,
		ProgressJSON: p.ProgressJSON, ExtraJSON: p.ExtraJSON})
}

func (s *UnifiedStore) UpsertUserProfileAttempt(ctx context.Context, p UserProfileAttempt) error {
	return s.upsertProfileOperation(ctx, "profile_attempt", p.OperationID, p)
}

func (s *UnifiedStore) upsertProfileOperation(ctx context.Context, kind, ref string, p UserProfileAttempt) error {
	if err := requireIDs(ref, p.InstanceID); err != nil {
		return err
	}
	stamp := NowUTCMicro()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `DELETE FROM ops_records WHERE kind=? AND ref_id=?`, kind, ref); err != nil {
			return err
		}
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES(?,?,?,?,'active',json_object('instance_id',?,'profile_kind',?,'operation_id',?,'method',?,
			'legacy_status',?,'document_dataset_id',?,'document_data_id',?,'previous_dataset_id',?,'previous_data_id',?,
			'content_hash',?,'started_epoch',?,'updated_epoch',?,'progress',json(?),'extra',json(?),
			'error_code',?,'exit_code',?,'failure_reason',?),?,?)`, rand.Text(), kind, p.DatasetID, ref, p.InstanceID, p.Kind,
			p.OperationID, p.Method, p.Status, p.Document.DatasetID, p.Document.DataID, p.Previous.DatasetID, p.Previous.DataID,
			p.ContentHash, p.StartedAt, p.UpdatedAt, defaultText(p.ProgressJSON, "{}"), defaultText(p.ExtraJSON, "{}"),
			p.ErrorCode, p.ExitCode, p.FailureReason, stamp, stamp)
	})
}

func (s *UnifiedStore) GetUserProfileAttempt(ctx context.Context, id string) (p UserProfileAttempt, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT ref_id,`+unifiedUserProfileColumns+`,
		coalesce(json_extract(payload_json,'$.error_code'),''),json_extract(payload_json,'$.exit_code'),
		coalesce(json_extract(payload_json,'$.failure_reason'),'') FROM ops_records WHERE kind='profile_attempt' AND ref_id=?`, id).
		Scan(&p.OperationID, &p.InstanceID, &p.Kind, new(string), &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID,
			&p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.StartedAt, &p.UpdatedAt, &p.ProgressJSON,
			&p.ExtraJSON, &p.ErrorCode, &p.ExitCode, &p.FailureReason)
	return p, rowError(err)
}

func (s *UnifiedStore) MatchProjectByPath(ctx context.Context, path string) (Project, error) {
	return s.ResolveGatewayProject(ctx, "", path, "", "")
}

func (s *UnifiedStore) EndGatewaySession(ctx context.Context, p Project, agent, principal, session string, automatic bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		acl, _, err := unifiedGatewayAccess(ctx, tx, p.ID, p.DatasetID, agent)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || automatic && !acl.CanCapture {
			return ErrForbidden
		}
		stamp := NowUTCMicro()
		if err := execSQL(ctx, tx, `UPDATE sessions SET status='ended',updated_at=?
	WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND status='active'`,
			stamp, p.DatasetID, session, agent, principal); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE messages SET extract_ready_at=?,updated_at=?,
	extract_phase=CASE WHEN extract_phase='in_session_waiting' THEN 'in_session_failed' ELSE extract_phase END
	WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND archive_state='available'
	AND delivery_purpose='in_session_pending' AND extract_phase IN ('awaiting_capture','in_session_waiting','in_session_failed')
	AND extract_result_unknown=0`, stamp, stamp, p.DatasetID, session, agent, principal); err != nil {
			return err
		}
		// The capture worker already queues extraction per message. Record
		// session end without scheduling a second model call on the same source.
		return execSQL(ctx, tx, `UPDATE messages SET session_end_phase='not_required',meta_json=json_set(meta_json,'$.session_ended_at',?),
	updated_at=? WHERE row_id=(SELECT row_id FROM messages
	WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND archive_state='available'
	AND kind IN ('capture_qa','capture_trace') ORDER BY event_at DESC,row_id DESC LIMIT 1)
	AND session_end_phase='' AND extract_phase NOT IN ('claimed','dispatched','engine_waiting','engine_started')
	AND `+unifiedWorkKnown, stamp, stamp, p.DatasetID, session, agent, principal)
	})
}

func (s *UnifiedStore) ListCaptureFilterEvents(ctx context.Context, project string, limit int) ([]CaptureFilterEvent, error) {
	return ReadCaptureFilterEvents(ctx, s.Reader(), project, limit)
}

func ReadCaptureFilterEvents(ctx context.Context, db sqlReader, project string, limit int) ([]CaptureFilterEvent, error) {
	return readGatewayRows(ctx, db, `SELECT id,created_at,payload_json FROM ops_records WHERE kind='filter_event'
		AND (?1='' OR json_extract(payload_json,'$.project_id')=?1) ORDER BY created_at DESC,id LIMIT ?2`, func(row scanner) (event CaptureFilterEvent, err error) {
		var id, stamp, payload string
		if err = row.Scan(&id, &stamp, &payload); err != nil {
			return
		}
		err = json.Unmarshal([]byte(payload), &event)
		event.ID, event.OccurredAt = id, stamp
		return
	}, project, pageLimit(limit))
}

func (s *UnifiedStore) CountCaptureFilterEvents(ctx context.Context, project string) (count int, err error) {
	return ReadCaptureFilterCount(ctx, s.Reader(), project)
}

func ReadCaptureFilterCount(ctx context.Context, db sqlReader, project string) (count int, err error) {
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM ops_records WHERE kind='filter_event'
		AND (?1='' OR json_extract(payload_json,'$.project_id')=?1)`, project).Scan(&count)
	return
}

type UnifiedGatewayTask struct {
	TaskID, ProjectID, DatasetID, CapturePhase, ExtractPhase, EntryID, DocumentID, Key, UpdatedAt, ErrorCode string
}

func (s *UnifiedStore) GatewayTask(ctx context.Context, agent, task string) (out UnifiedGatewayTask, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT task_id,project_id,dataset_id,capture_phase,extract_phase,entry_id,
		coalesce(json_extract(meta_json,'$.document_id'),''),native_idem_key,updated_at,
		coalesce(json_extract(meta_json,'$.extract_error_code'),'') FROM messages WHERE task_id=? AND agent_id=?`, task, agent).
		Scan(&out.TaskID, &out.ProjectID, &out.DatasetID, &out.CapturePhase, &out.ExtractPhase, &out.EntryID, &out.DocumentID, &out.Key, &out.UpdatedAt, &out.ErrorCode)
	if err != nil {
		return out, rowError(err)
	}
	acl, _, err := s.GatewayAccess(ctx, out.ProjectID, out.DatasetID, agent)
	if err == nil && acl.Access != AccessMaintain && acl.Access != AccessRead {
		err = ErrForbidden
	}
	return out, err
}

func (s *UnifiedStore) GatewaySession(ctx context.Context, dataset, session, agent, user string) (out UnifiedGatewaySession, err error) {
	where := ` FROM sessions WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?1)
		AND session_id=?2 AND (?3='' OR agent_id=?3) AND (?4='' OR user_id=?4) AND status<>'deleted'`
	rows, err := readGatewayRows(ctx, s.Reader(), `SELECT project_id,dataset_id,session_id,agent_id,user_id,title,qa_count,trace_count,child_count`+
		where+` LIMIT 2`, func(row scanner) (session UnifiedGatewaySession, err error) {
		err = row.Scan(&session.ProjectID, &session.DatasetID, &session.ID, &session.AgentID, &session.UserID, &session.Title, &session.MessageCount, &session.ToolCount, &session.ChildCount)
		return
	}, dataset, session, agent, user)
	if err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, ErrNotFound
	}
	if len(rows) > 1 {
		return out, ErrConflict
	}
	return rows[0], nil
}

func (s *Store) ListUserProfileAttempts(ctx context.Context, instance string) ([]UserProfileAttempt, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p UserProfileAttempt, err error) {
		err = row.Scan(&p.OperationID, &p.InstanceID, &p.Kind, &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID, &p.Document.DataID,
			&p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.ErrorCode, &p.ExitCode, &p.FailureReason,
			&p.StartedAt, &p.UpdatedAt, &p.ProgressJSON, &p.ExtraJSON)
		return
	}, `SELECT ref_id,subject_id,coalesce(json_extract(payload_json,'$.profile_kind'),''),coalesce(json_extract(payload_json,'$.method'),''),
		coalesce(json_extract(payload_json,'$.legacy_status'),status),scope_id,
		coalesce(json_extract(payload_json,'$.document_dataset_id'),''),coalesce(json_extract(payload_json,'$.document_data_id'),''),
		coalesce(json_extract(payload_json,'$.previous_dataset_id'),''),coalesce(json_extract(payload_json,'$.previous_data_id'),''),
		coalesce(json_extract(payload_json,'$.content_hash'),''),coalesce(json_extract(payload_json,'$.error_code'),error_code),
		json_extract(payload_json,'$.exit_code'),coalesce(json_extract(payload_json,'$.failure_reason'),''),
		coalesce(json_extract(payload_json,'$.started_epoch'),0),coalesce(json_extract(payload_json,'$.updated_epoch'),0),
		coalesce(json_extract(payload_json,'$.progress'),'{}'),coalesce(json_extract(payload_json,'$.extra'),'{}')
		FROM ops_records WHERE kind='profile_attempt' AND (?1='' OR subject_id=?1) ORDER BY ref_id`, instance)
}
