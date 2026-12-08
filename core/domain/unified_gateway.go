package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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
	ExtractMode                           string
	Automatic, ExplicitRemember           bool
}

const unifiedGatewayExtractable = `extract_phase IN ('queued','retry_backoff')`

// NextGatewayWork returns either one delivery or the queued entries of one session
// owned by the same capture actor. The worker serializes this selection.
func (s *UnifiedStore) NextGatewayWork(ctx context.Context) ([]UnifiedGatewayWork, error) {
	return s.nextGatewayWork(ctx, 0, "")
}

func (s *UnifiedStore) GatewayExtractionForDelivery(ctx context.Context, rowID int64) ([]UnifiedGatewayWork, error) {
	return s.nextGatewayWork(ctx, rowID, "")
}

func (s *UnifiedStore) GatewayDeliveryForTask(ctx context.Context, task string) ([]UnifiedGatewayWork, error) {
	return s.nextGatewayWork(ctx, 0, task)
}

func (s *UnifiedStore) nextGatewayWork(ctx context.Context, deliveredRow int64, task string) ([]UnifiedGatewayWork, error) {
	return queryOptionalList(ctx, s.Reader(), `WITH eligible AS NOT MATERIALIZED (
		SELECT m.*, (`+unifiedGatewayExtractable+`) AS ready_to_extract,
			coalesce(json_extract(m.meta_json,'$.engine_user_id'),json_extract(m.payload_json,'$.engine_user_id'),'') AS engine_user,
			coalesce(json_extract(m.meta_json,'$.extract_mode'),json_extract(m.payload_json,'$.extract_mode'),'') AS extract_mode,
			coalesce(json_extract(m.meta_json,'$.automatic'),1) AS automatic,
			coalesce(json_extract(m.meta_json,'$.explicit_remember'),0) AS explicit_remember
		FROM messages m WHERE `+unifiedWorkKnown+`
		AND (m.capture_phase='pending' OR m.extract_ready_at='' OR m.extract_ready_at<=?)
		AND NOT EXISTS (SELECT 1 FROM messages u WHERE u.dataset_id=m.dataset_id AND u.session_id=m.session_id AND u.agent_id=m.agent_id AND u.user_id=m.user_id AND u.archive_state<>'deleted'
			AND (u.extract_result_unknown=1 OR coalesce(json_extract(u.meta_json,'$.session_end_result_unknown'),0)=1))
	), first AS (
		SELECT * FROM eligible WHERE archive_state<>'deleted' AND task_id IS NOT NULL
		AND (?3='' OR (task_id=?3 AND capture_phase='pending'))
		AND ((?2=0 AND capture_phase='pending' AND entry_id='') OR (capture_phase='saved' AND ready_to_extract AND (?2=0 OR row_id=?2)
			AND (kind<>'capture_trace' OR extract_mode='tool_graph')))
		ORDER BY (capture_phase='pending') DESC,row_id LIMIT 1)
		SELECT m.row_id,m.updated_at,m.task_id,m.dataset_id,m.project_id,m.session_id,m.agent_id,m.user_id,
		m.kind,m.native_idem_key,m.capture_phase,m.delivery_purpose,m.payload_json,m.entry_id,
		coalesce(json_extract(m.meta_json,'$.document_id'),''),coalesce(json_extract(m.meta_json,'$.content_hash'),''),
		m.automatic,m.explicit_remember,m.engine_user,m.extract_mode
		FROM eligible m JOIN first f ON m.row_id=f.row_id OR
		(f.capture_phase='saved' AND f.kind IN ('capture_qa','capture_trace') AND m.dataset_id=f.dataset_id
				AND m.session_id=f.session_id AND m.agent_id=f.agent_id AND m.user_id=f.user_id
		AND (m.engine_user,m.explicit_remember,m.extract_mode,m.automatic)=(f.engine_user,f.explicit_remember,f.extract_mode,f.automatic)
		AND m.archive_state='available' AND m.task_id IS NOT NULL AND m.capture_phase='saved'
		AND ((m.kind='capture_qa' OR m.kind='capture_trace' AND m.extract_mode='tool_graph') AND m.ready_to_extract OR
			f.kind='capture_qa' AND m.kind='capture_trace' AND m.delivery_purpose='tool_evidence'
			AND (m.ready_to_extract OR (m.extract_phase IN ('not_required','reviewed_empty') AND m.extract_attempt_id=''))
			AND m.event_at<=(SELECT max(q.event_at) FROM eligible q
				WHERE q.dataset_id=f.dataset_id AND q.session_id=f.session_id AND q.agent_id=f.agent_id AND q.user_id=f.user_id
				AND q.kind='capture_qa' AND q.capture_phase='saved' AND q.ready_to_extract AND q.archive_state='available'
				AND (q.engine_user,q.explicit_remember,q.extract_mode,q.automatic)=(f.engine_user,f.explicit_remember,f.extract_mode,f.automatic))))
		ORDER BY m.event_at,m.row_id`, func(row scanner) (w UnifiedGatewayWork, err error) {
		err = row.Scan(&w.RowID, &w.UpdatedAt, &w.TaskID, &w.DatasetID, &w.ProjectID, &w.SessionID, &w.AgentID, &w.UserID,
			&w.Kind, &w.NativeIdempotencyKey, &w.CapturePhase, &w.DeliveryPurpose, &w.PayloadJSON, &w.EntryID, &w.DocumentID, &w.ContentHash, &w.Automatic, &w.ExplicitRemember, &w.EngineUserID, &w.ExtractMode)
		return
	}, NowUTCMicro(), deliveredRow, task)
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
		return execOne(ctx, tx, `UPDATE messages SET capture_phase='saved',entry_id=?,
      extract_phase=CASE WHEN kind='capture_trace' AND coalesce(json_extract(meta_json,'$.extract_mode'),json_extract(payload_json,'$.extract_mode'),'')<>'tool_graph'
        THEN 'reviewed_empty'
        WHEN kind='document' AND coalesce(json_extract(meta_json,'$.extract_mode'),json_extract(payload_json,'$.extract_mode'),'')='tool_graph'
        THEN 'not_required' ELSE 'queued' END,
      meta_json=json_patch(meta_json,json_object('document_id',?,'content_hash',?,'capture_phase_at',?)),updated_at=?
      WHERE row_id=? AND capture_phase='pending' AND extract_phase='awaiting_capture' AND archive_state<>'deleted'
      AND `+unifiedInboxActiveProject, entry, doc, hash, stamp, stamp, w.RowID)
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
			if err := execOne(ctx, tx, `UPDATE messages SET extract_phase='claimed',extract_attempt_id=?,extract_batch_id=?,updated_at=?
				WHERE row_id=? AND updated_at=? AND archive_state<>'deleted' AND (`+unifiedGatewayExtractable+`
					OR kind='capture_trace' AND delivery_purpose='tool_evidence' AND extract_phase IN ('not_required','reviewed_empty') AND extract_attempt_id='') AND `+unifiedWorkKnown,
				attempt, attempt, stamp, work[i].RowID, work[i].UpdatedAt); err != nil {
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
	case "engine_waiting":
		previous, stampKey = "dispatched", "$.extract_engine_waiting_at"
	case "engine_started":
		previous, stampKey = "dispatched", "$.extract_engine_started_at"
	default:
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		// updated_at is the lease version used by the engine commit hook.
		return execSQL(ctx, tx, `UPDATE messages SET extract_phase=?,meta_json=json_set(meta_json,?,?)
			WHERE extract_attempt_id=? AND (extract_phase=? OR (?='engine_started' AND extract_phase='engine_waiting')) AND extract_result_unknown=0`, phase, stampKey, NowUTCMicro(), attempt, previous, phase)
	})
}

func (s *UnifiedStore) SettleGatewayExtraction(ctx context.Context, work []UnifiedGatewayWork, attempt, phase, code, detail string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		stamp := FormatUTCMicro(now)
		for _, w := range work {
			// A rejected QA attempt must not strand its supporting traces in
			// the failed queue. Preserve unknown leases for reconciliation.
			if w.Kind == "capture_trace" && w.ExtractMode != "tool_graph" && attempt != "" &&
				phase != "unknown" && phase != "succeeded" && phase != "reviewed_empty" {
				enabled, err := unifiedProjectToolGraphEnabled(ctx, tx, w.ProjectID)
				if err != nil {
					return err
				}
				purpose, tracePhase := "tool_evidence", "reviewed_empty"
				if !enabled {
					purpose, tracePhase = "archive_only", "not_required"
				}
				if err := execSQL(ctx, tx, `UPDATE messages SET delivery_purpose=?,extract_phase=?,
					extract_attempt_id='',extract_batch_id='',updated_at=? WHERE row_id=? AND extract_attempt_id=?
					AND extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')`,
					purpose, tracePhase, stamp, w.RowID, attempt); err != nil {
					return err
				}
				continue
			}
			tries := 0
			next, ready := phase, ""
			if phase == "retry_backoff" {
				var err error
				tries, err = queryScalar[int](ctx, tx, `SELECT coalesce(json_extract(meta_json,'$.extract_attempts'),0)
					FROM messages WHERE row_id=?`, w.RowID)
				if err != nil {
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
			if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase=CASE WHEN ?='unknown' THEN extract_phase ELSE ? END,
				extract_result_unknown=(?='unknown'), extract_ready_at=?, updated_at=?,
				meta_json=json_patch(meta_json,json_object('extract_error_code',?,'extract_error',nullif(?,''),'extract_error_at',CASE WHEN ?<>'' THEN ? ELSE NULL END,
					'extract_attempts', CASE WHEN ? THEN ? ELSE json_extract(meta_json,'$.extract_attempts') END))
				WHERE row_id=? AND ((extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND extract_attempt_id=?)
					OR (?='' AND extract_phase IN ('queued','retry_backoff') AND updated_at=?))`,
				next, next, next, ready, stamp, code, detail, code, stamp, phase == "retry_backoff", tries, w.RowID, attempt, attempt, w.UpdatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// SessionExtractPolicy controls automatic per-session extraction batching:
// idle debounce slides deferred automatic QAs forward while the session is
// active (capped by Fallback from the batch's first deferred QA), and BatchQAs
// releases all deferred automatic QAs once enough QA turns accumulate.
type SessionExtractPolicy struct {
	Idle     time.Duration
	Fallback time.Duration
	BatchQAs int
}

const unifiedDeferredAutoQA = `archive_state='available' AND kind='capture_qa' AND delivery_purpose='qa'
	AND extract_phase IN ('awaiting_capture','queued') AND extract_result_unknown=0
	AND extract_ready_at<>''
	AND coalesce(json_extract(meta_json,'$.automatic'),1)=1
	AND coalesce(json_extract(meta_json,'$.explicit_remember'),0)=0
	AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')=''`

func parseScheduleTime(s string) (time.Time, bool) {
	if t, ok := ParseUTCMicro(s); ok {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s)); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func (p SessionExtractPolicy) enabled() bool {
	return p.Idle > 0 || p.Fallback > 0 || p.BatchQAs > 0
}

func (p SessionExtractPolicy) InitialReadyAt(now time.Time) string {
	var d time.Duration
	switch {
	case p.Idle > 0 && p.Fallback > 0:
		d = min(p.Idle, p.Fallback)
	case p.Idle > 0:
		d = p.Idle
	case p.Fallback > 0:
		d = p.Fallback
	default:
		return ""
	}
	return FormatUTCMicro(now.Add(d))
}

func (s *UnifiedStore) EnqueueGatewayCaptureWithPurpose(ctx context.Context, m UnifiedMessage, automatic bool, binding ...string) (string, string, error) {
	return s.EnqueueGatewayCaptureWithSchedule(ctx, m, automatic, SessionExtractPolicy{}, binding...)
}

func archiveSubagentRelationFromMeta(metaJSON, sessionID string) (parentID, role string) {
	if strings.TrimSpace(metaJSON) == "" {
		return "", ""
	}
	var meta struct {
		ParentID string `json:"archive_parent_id"`
		Role     string `json:"archive_subagent_role"`
	}
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		return "", ""
	}
	parentID = strings.TrimSpace(meta.ParentID)
	role = strings.TrimSpace(meta.Role)
	if parentID != "" && parentID == strings.TrimSpace(sessionID) {
		parentID, role = "", ""
	}
	return parentID, role
}

func sessionSubagentRelationTx(ctx context.Context, db sqlReader, datasetID, sessionID, agentID, userID string) (parentID, role string, err error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", "", nil
	}
	err = db.QueryRowContext(ctx, `SELECT parent_session_id, subagent_role FROM sessions
		WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND status<>'deleted'`,
		datasetID, sessionID, agentID, userID).Scan(&parentID, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	parentID = strings.TrimSpace(parentID)
	role = strings.TrimSpace(role)
	if parentID != "" && parentID == sessionID {
		parentID, role = "", ""
	}
	return parentID, role, nil
}

func (s *UnifiedStore) SessionSubagentRelation(ctx context.Context, datasetID, sessionID, agentID, userID string) (parentID, role string, err error) {
	return sessionSubagentRelationTx(ctx, s.Reader(), datasetID, sessionID, agentID, userID)
}

func (s *UnifiedStore) EnqueueGatewayCaptureWithSchedule(ctx context.Context, m UnifiedMessage, automatic bool, policy SessionExtractPolicy, binding ...string) (string, string, error) {
	task := m.TaskID
	now := time.Now().UTC()
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		acl, _, err := unifiedGatewayAccess(ctx, tx, m.ProjectID, m.DatasetID, m.AgentID)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || automatic && !acl.CanCapture {
			return ErrForbidden
		}
		var same bool
		var archiveState string
		err = tx.QueryRowContext(ctx, `SELECT task_id, delivery_purpose, archive_state, dataset_id=? AND kind=? AND json_extract(payload_json,'$.content')=json_extract(?,'$.content')
			FROM messages WHERE capture_key=?`, m.DatasetID, m.Kind, m.PayloadJSON, m.CaptureKey).Scan(&task, &m.DeliveryPurpose, &archiveState, &same)
		if err == nil {
			if !same || archiveState == "deleted" {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if m.AuxiliaryKind != "" || automatic && !acl.CanAutoProcess && (m.DeliveryPurpose == "qa" || m.DeliveryPurpose == "tool_evidence") {
			m.DeliveryPurpose, m.ExtractPhase = "archive_only", "not_required"
		}
		if automatic && m.AuxiliaryKind == "" && (m.DeliveryPurpose == "qa" || m.DeliveryPurpose == "tool_evidence") {
			incomingParent, incomingRole := archiveSubagentRelationFromMeta(m.MetaJSON, m.SessionID)
			var storedParent, storedRole string
			if m.SessionID != "" && (incomingParent == "" || incomingRole == "") {
				storedParent, storedRole, err = sessionSubagentRelationTx(ctx, tx, m.DatasetID, m.SessionID, m.AgentID, m.UserID)
				if err != nil {
					return err
				}
			}
			effectiveParent := defaultText(incomingParent, storedParent)
			effectiveRole := defaultText(incomingRole, storedRole)
			if (effectiveParent != "" || effectiveRole != "") && !strings.EqualFold(effectiveRole, "btw") {
				m.DeliveryPurpose, m.ExtractPhase, m.ReadyAt = "archive_only", "not_required", ""
			}
		}
		m.CapturePhase = "pending"
		if m.DeliveryPurpose == "archive_only" {
			m.CapturePhase = "saved"
			m.ExtractPhase = "not_required"
			m.ReadyAt = ""
		}
		if _, err := insertUnifiedMessage(ctx, tx, m); err != nil {
			return err
		}
		if automatic && m.DeliveryPurpose != "archive_only" && (m.Kind == "capture_qa" || m.Kind == "capture_trace") && policy.enabled() {
			if _, err := applySessionExtractScheduleTx(ctx, tx, m.DatasetID, m.SessionID, m.AgentID, m.UserID, policy, now); err != nil {
				return err
			}
		}
		if len(binding) > 0 && binding[0] != "" {
			return upsertUnifiedBinding(ctx, tx, binding[0], m.ProjectID, float64(now.Unix()))
		}
		return nil
	})
	return task, m.DeliveryPurpose, err
}

func applySessionExtractScheduleTx(ctx context.Context, tx *sql.Tx, dataset, session, agent, user string, policy SessionExtractPolicy, now time.Time) (bool, error) {
	if !policy.enabled() || dataset == "" || session == "" {
		return false, nil
	}
	var count int
	var firstRaw string
	err := tx.QueryRowContext(ctx, `SELECT count(*), coalesce(min(coalesce(nullif(json_extract(meta_json,'$.deferred_since'),''), event_at)), '')
		FROM messages WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND `+unifiedDeferredAutoQA,
		dataset, session, agent, user).Scan(&count, &firstRaw)
	if err != nil || count == 0 {
		return false, err
	}
	stamp := FormatUTCMicro(now)
	if policy.BatchQAs > 0 && count >= policy.BatchQAs {
		return true, execSQL(ctx, tx, `UPDATE messages SET extract_ready_at='', updated_at=?
			WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND `+unifiedDeferredAutoQA,
			stamp, dataset, session, agent, user)
	}
	if policy.Idle <= 0 {
		return false, nil
	}
	target := now.Add(policy.Idle)
	if policy.Fallback > 0 {
		if firstAt, ok := parseScheduleTime(firstRaw); ok {
			if capAt := firstAt.Add(policy.Fallback); capAt.Before(target) {
				target = capAt
			}
		}
	}
	if !target.After(now) {
		return true, execSQL(ctx, tx, `UPDATE messages SET extract_ready_at='', updated_at=?
			WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND `+unifiedDeferredAutoQA,
			stamp, dataset, session, agent, user)
	}
	readyAt := FormatUTCMicro(target)
	return false, execSQL(ctx, tx, `UPDATE messages SET extract_ready_at=?, updated_at=?
		WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND `+unifiedDeferredAutoQA,
		readyAt, stamp, dataset, session, agent, user)
}

// ClampDeferredExtractions tightens any pre-existing deferred automatic QA
// deadlines that exceed the active idle/fallback/batch policy (e.g. after
// upgrading from a 24h fallback) without ever touching retry_backoff or manual rows.
func (s *UnifiedStore) ClampDeferredExtractions(ctx context.Context, policy SessionExtractPolicy, now time.Time) (clamped, released int, err error) {
	if !policy.enabled() {
		return 0, 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	type group struct {
		dataset, session, agent, user string
		qaCount                       int
		firstQA, lastActivity         string
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		groups, err := queryOptionalList(ctx, tx, `SELECT m.dataset_id, m.session_id, m.agent_id, m.user_id,
			count(*),
			coalesce(min(coalesce(nullif(json_extract(m.meta_json,'$.deferred_since'),''), m.event_at)), ''),
			coalesce((SELECT max(coalesce(nullif(json_extract(a.meta_json,'$.deferred_since'),''), a.event_at))
				FROM messages a
				WHERE a.dataset_id=m.dataset_id AND a.session_id=m.session_id AND a.agent_id=m.agent_id AND a.user_id=m.user_id
				AND a.archive_state='available' AND a.kind IN ('capture_qa','capture_trace')), '')
			FROM messages m
			WHERE `+unifiedDeferredAutoQA+`
			GROUP BY m.dataset_id, m.session_id, m.agent_id, m.user_id`, func(row scanner) (g group, err error) {
			err = row.Scan(&g.dataset, &g.session, &g.agent, &g.user, &g.qaCount, &g.firstQA, &g.lastActivity)
			return
		})
		if err != nil {
			return err
		}
		stamp := FormatUTCMicro(now)
		for _, g := range groups {
			release := policy.BatchQAs > 0 && g.qaCount >= policy.BatchQAs
			var target time.Time
			hasTarget := false
			if !release {
				if policy.Idle > 0 {
					if lastAt, ok := parseScheduleTime(g.lastActivity); ok {
						target, hasTarget = lastAt.Add(policy.Idle), true
					}
				}
				if policy.Fallback > 0 {
					if firstAt, ok := parseScheduleTime(g.firstQA); ok {
						capAt := firstAt.Add(policy.Fallback)
						if !hasTarget || capAt.Before(target) {
							target, hasTarget = capAt, true
						}
					}
				}
				if hasTarget && !target.After(now) {
					release = true
				}
			}
			if release {
				n, err := execAffected(ctx, tx, `UPDATE messages SET extract_ready_at='', updated_at=?
					WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND `+unifiedDeferredAutoQA,
					stamp, g.dataset, g.session, g.agent, g.user)
				if err != nil {
					return err
				}
				released += int(n)
				continue
			}
			if !hasTarget {
				continue
			}
			targetStr := FormatUTCMicro(target)
			n, err := execAffected(ctx, tx, `UPDATE messages SET extract_ready_at=?, updated_at=?
				WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND extract_ready_at>? AND `+unifiedDeferredAutoQA,
				targetStr, stamp, g.dataset, g.session, g.agent, g.user, targetStr)
			if err != nil {
				return err
			}
			clamped += int(n)
		}
		return nil
	})
	return clamped, released, err
}

func (s *Store) CaptureArchiveID(ctx context.Context, task, agent string) (string, error) {
	return queryRequiredScalar[string](ctx, s.Reader(), `SELECT cast(row_id AS TEXT) FROM messages
		WHERE task_id=? AND agent_id=? AND archive_state='available'`, task, agent)
}

// RetryGatewayExtractionBatch requeues the latest known failed attempt in a batch.
func (s *UnifiedStore) RetryGatewayExtractionBatch(ctx context.Context, batch string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		attempt, err := queryRequiredScalar[string](ctx, tx, `SELECT extract_attempt_id FROM messages
      WHERE extract_batch_id=? AND extract_phase='failed_permanent' AND archive_state<>'deleted'
      AND `+unifiedWorkKnown+` AND `+unifiedInboxActiveProject+` ORDER BY updated_at DESC,row_id DESC LIMIT 1`, batch)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		return execRequired(ctx, tx, `UPDATE messages SET extract_phase='queued',extract_ready_at='',updated_at=?,
      meta_json=json_set(json_remove(meta_json,'$.extract_error_code','$.extract_error','$.extract_error_at','$.extract_attempts'),
        '$.queued_at',?,'$.trigger_reason','retry')
      WHERE extract_batch_id=? AND extract_attempt_id=? AND archive_state<>'deleted'
      AND extract_phase='failed_permanent' AND `+unifiedWorkKnown+` AND `+unifiedInboxActiveProject, now, now, batch, attempt)
	})
}

const keepGatewayDeliveryLocalSQL = `UPDATE messages SET delivery_purpose='archive_only',capture_phase='saved',
	extract_phase='not_required',updated_at=? WHERE row_id=? AND capture_phase='pending' AND archive_state='available'`

// KeepGatewayDeliveryLocal applies the current delivery policy and preserves the archive.
func (s *UnifiedStore) KeepGatewayDeliveryLocal(ctx context.Context, w UnifiedGatewayWork, revoked bool) (bool, error) {
	if w.DeliveryPurpose != "qa" && w.DeliveryPurpose != "tool_evidence" {
		return false, nil
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (bool, error) {
		if revoked {
			err := execOne(ctx, tx, keepGatewayDeliveryLocalSQL, NowUTCMicro(), w.RowID)
			return err == nil, err
		}
		if w.ExplicitRemember || w.EngineUserID != "" {
			return false, nil
		}
		collision, err := queryScalar[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM messages
			WHERE dataset_id=? AND session_id=? AND capture_phase='saved' AND entry_id<>''
			AND kind IN ('capture_qa','capture_trace') AND archive_state<>'deleted'
			AND (agent_id<>? OR user_id<>?)
			AND coalesce(json_extract(meta_json,'$.engine_user_id'),json_extract(payload_json,'$.engine_user_id'),'')=?)`,
			w.DatasetID, w.SessionID, w.AgentID, w.UserID, w.EngineUserID)
		if err != nil || !collision {
			return false, err
		}
		err = execOne(ctx, tx, keepGatewayDeliveryLocalSQL, NowUTCMicro(), w.RowID)
		return err == nil, err
	})
}

// AbortGatewayDelivery removes a newly admitted archive after a definitive client rejection.
func (s *UnifiedStore) AbortGatewayDelivery(ctx context.Context, w UnifiedGatewayWork) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execOne(ctx, tx, `DELETE FROM messages WHERE row_id=? AND capture_phase='pending' AND entry_id=''`, w.RowID); err != nil {
			return err
		}
		if err := RecomputeSessionSummaryTx(ctx, tx, w.DatasetID, w.SessionID); err != nil {
			return err
		}
		return execSQL(ctx, tx, `DELETE FROM sessions WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
			AND status='deleted' AND NOT EXISTS (SELECT 1 FROM messages WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?)`,
			w.DatasetID, w.SessionID, w.AgentID, w.UserID, w.DatasetID, w.SessionID, w.AgentID, w.UserID)
	})
}

func (s *UnifiedStore) FailGatewayDelivery(ctx context.Context, w UnifiedGatewayWork, code string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execOne(ctx, tx, `UPDATE messages SET capture_phase='failed',extract_phase='failed_permanent',updated_at=? ,
			meta_json=json_set(meta_json,'$.extract_error_code',?,'$.extract_error_at',?)
			WHERE row_id=? AND capture_phase='pending'`, NowUTCMicro(), code, NowUTCMicro(), w.RowID)
	})
}

func (s *UnifiedStore) ResolveGatewayProject(ctx context.Context, id, workspace, binding, session string) (Project, error) {
	id = strings.TrimSpace(id)
	if id != "" {
		return s.GetProject(ctx, id)
	}
	if ws := strings.TrimSpace(workspace); ws != "" {
		return s.matchActiveProjectByPath(ctx, ws)
	}
	if strings.TrimSpace(session) == "" {
		return Project{}, ErrNotFound
	}
	matchedID, err := queryRequiredScalar[string](ctx, s.Reader(), `SELECT json_extract(payload_json,'$.project_id') FROM ops_records
		WHERE kind='session_binding' AND scope_id='' AND subject_id='' AND status='active' AND ref_id IN (?,?)
		ORDER BY (ref_id=?) DESC LIMIT 1`, binding, session, binding)
	if err != nil {
		return Project{}, rowError(err)
	}
	return s.GetProject(ctx, matchedID)
}

func (s *UnifiedStore) matchActiveProjectByPath(ctx context.Context, workspace string) (Project, error) {
	canon := CanonicalWorkspacePath(workspace)
	if canon == "" {
		return Project{}, ErrNotFound
	}
	type projectRow struct {
		id          string
		rootPath    string
		aliasesJSON string
	}
	rows, err := queryOptionalList(ctx, s.Reader(), `SELECT id, root_path, aliases_json FROM projects
		WHERE status='active' AND kind='project' ORDER BY id`, func(row scanner) (p projectRow, err error) {
		err = row.Scan(&p.id, &p.rootPath, &p.aliasesJSON)
		return
	})
	if err != nil {
		return Project{}, err
	}
	byPath := make(map[string]string, len(rows))
	register := func(raw, projectID string) {
		if c := CanonicalWorkspacePath(raw); c != "" {
			if _, exists := byPath[c]; !exists {
				byPath[c] = projectID
			}
		}
	}
	for _, row := range rows {
		register(row.rootPath, row.id)
		var aliases []string
		if err := json.Unmarshal([]byte(row.aliasesJSON), &aliases); err != nil {
			return Project{}, fmt.Errorf("decode project aliases: %w", err)
		}
		for _, alias := range aliases {
			register(alias, row.id)
		}
	}
	if len(byPath) == 0 {
		return Project{}, ErrNotFound
	}
	matchByPath := func(target, stopAt string) (string, bool) {
		for path := target; filepath.IsAbs(path); path = filepath.Dir(path) {
			if matchedID := byPath[path]; matchedID != "" {
				return matchedID, true
			}
			if stopAt != "" && path == stopAt {
				break
			}
			if filepath.Dir(path) == path {
				break
			}
		}
		return "", false
	}
	if mappedMainPath, _, wtRootCanon, ok := resolveGitWorktree(canon); ok {
		// Inside a verified linked worktree: prefer projects explicitly
		// registered inside [canon .. wtRootCanon] without climbing past the
		// worktree root into an enclosing parent repository, then fall back
		// to the mapped main repository path.
		if matchedID, ok := matchByPath(canon, wtRootCanon); ok {
			return s.GetProject(ctx, matchedID)
		}
		if matchedID, ok := matchByPath(mappedMainPath, ""); ok {
			return s.GetProject(ctx, matchedID)
		}
		return Project{}, ErrNotFound
	}
	if matchedID, ok := matchByPath(canon, ""); ok {
		return s.GetProject(ctx, matchedID)
	}
	return Project{}, ErrNotFound
}

func (s *UnifiedStore) RecoverGatewayWork(ctx context.Context) error {
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := normalizeRetiredPushMessages(ctx, tx); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase='queued',updated_at=?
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
	rows, err := queryOptionalList(ctx, s.Reader(), `SELECT dataset_id,row_id FROM messages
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
	raw, err := queryScalar[string](ctx, s.Reader(), `SELECT coalesce(json_extract(v.payload_json,'$.payload.ollama_schema_evidence'),
		json_extract(v.payload_json,'$.payload.native_schema_evidence'),'{}')
		FROM ops_records v JOIN model_profiles p ON p.profile_id=v.subject_id AND p.revision=json_extract(v.payload_json,'$.profile_revision')
		WHERE v.kind='model_validation' AND v.status='passed' AND p.digest=?
		ORDER BY v.updated_at DESC LIMIT 1`, digest)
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

func (s *UnifiedStore) ListUserProfiles(ctx context.Context) ([]UserProfile, error) {
	return queryOptionalList(ctx, s.Reader(), `SELECT `+unifiedUserProfileColumns+` FROM ops_records
		WHERE kind='user_profile' ORDER BY json_extract(payload_json,'$.instance_id')`, scanUserProfile)
}

const userProfileData = `coalesce(json_extract(payload_json,'$.legacy_status'),status),scope_id,
	coalesce(json_extract(payload_json,'$.document_dataset_id'),''),coalesce(json_extract(payload_json,'$.document_data_id'),''),
	coalesce(json_extract(payload_json,'$.previous_dataset_id'),''),coalesce(json_extract(payload_json,'$.previous_data_id'),''),
	coalesce(json_extract(payload_json,'$.content_hash'),''),coalesce(json_extract(payload_json,'$.started_epoch'),0),
	coalesce(json_extract(payload_json,'$.updated_epoch'),0),coalesce(json_extract(payload_json,'$.progress'),'{}'),
	coalesce(json_extract(payload_json,'$.extra'),'{}')`

const unifiedUserProfileColumns = `coalesce(json_extract(payload_json,'$.instance_id'),''),
	coalesce(json_extract(payload_json,'$.profile_kind'),''),
	coalesce(json_extract(payload_json,'$.operation_id'),''),coalesce(json_extract(payload_json,'$.method'),''),
	` + userProfileData

func (s *UnifiedStore) GetUserProfile(ctx context.Context, id string) (UserProfile, error) {
	return queryRow(ctx, s.Reader(), scanUserProfile, `SELECT `+unifiedUserProfileColumns+` FROM ops_records
		WHERE kind='user_profile' AND ref_id='current:'||?`, id)
}

func (s *UnifiedStore) DeleteUserProfile(ctx context.Context, id string) error {
	return s.writeRequired(ctx, `DELETE FROM ops_records WHERE kind='user_profile' AND ref_id='current:'||?`, id)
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

func (s *UnifiedStore) GetUserProfileAttempt(ctx context.Context, id string) (UserProfileAttempt, error) {
	return queryRow(ctx, s.Reader(), scanProfileAttempt, `SELECT ref_id,coalesce(json_extract(payload_json,'$.instance_id'),''),
    `+profileAttemptColumns+`,coalesce(json_extract(payload_json,'$.error_code'),'')
    FROM ops_records WHERE kind='profile_attempt' AND ref_id=?`, id)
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
		if err := execSQL(ctx, tx, `UPDATE messages SET extract_ready_at='',updated_at=?
   WHERE dataset_id=? AND session_id=? AND agent_id=? AND archive_state='available'
   AND kind='capture_qa' AND delivery_purpose='qa' AND extract_phase IN ('awaiting_capture','queued')
   AND extract_ready_at<>'' AND `+unifiedWorkKnown, stamp, p.DatasetID, session, agent); err != nil {
			return err
		}
		// Record session end once without scheduling a second extraction.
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
	return queryOptionalList(ctx, db, `SELECT id,created_at,payload_json FROM ops_records WHERE kind='filter_event'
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
	return queryScalar[int](ctx, db, `SELECT count(*) FROM ops_records WHERE kind='filter_event'
		AND (?1='' OR json_extract(payload_json,'$.project_id')=?1)`, project)
}

type UnifiedGatewayTask struct {
	TaskID, ProjectID, DatasetID, CapturePhase, ExtractPhase, EntryID, DocumentID, Key, UpdatedAt, ErrorCode string
	Unknown                                                                                                  bool
}

func (s *UnifiedStore) GatewayTask(ctx context.Context, agent, task string) (out UnifiedGatewayTask, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT task_id,project_id,dataset_id,capture_phase,extract_phase,entry_id,
		coalesce(json_extract(meta_json,'$.document_id'),''),native_idem_key,updated_at,
		coalesce(json_extract(meta_json,'$.extract_error_code'),''),extract_result_unknown
		FROM messages WHERE task_id=? AND agent_id=? AND archive_state<>'deleted'`, task, agent).
		Scan(&out.TaskID, &out.ProjectID, &out.DatasetID, &out.CapturePhase, &out.ExtractPhase, &out.EntryID, &out.DocumentID, &out.Key, &out.UpdatedAt, &out.ErrorCode, &out.Unknown)
	if err != nil {
		return out, rowError(err)
	}
	acl, _, err := s.GatewayAccess(ctx, out.ProjectID, out.DatasetID, agent)
	if err == nil && acl.Access != AccessMaintain && acl.Access != AccessRead {
		err = ErrForbidden
	}
	return out, err
}

const profileAttemptColumns = `coalesce(json_extract(payload_json,'$.profile_kind'),''),coalesce(json_extract(payload_json,'$.method'),''),
  ` + userProfileData + `,json_extract(payload_json,'$.exit_code'),
  coalesce(json_extract(payload_json,'$.failure_reason'),'')`

func scanProfileAttempt(row scanner) (p UserProfileAttempt, err error) {
	err = row.Scan(&p.OperationID, &p.InstanceID, &p.Kind, &p.Method, &p.Status, &p.DatasetID,
		&p.Document.DatasetID, &p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash,
		&p.StartedAt, &p.UpdatedAt, &p.ProgressJSON, &p.ExtraJSON, &p.ExitCode, &p.FailureReason, &p.ErrorCode)
	return p, rowError(err)
}

type DocumentRef struct{ DatasetID, DataID string }

type UserProfile struct {
	InstanceID, Kind, OperationID, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash                                              string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

type UserProfileAttempt struct {
	OperationID, InstanceID, Kind, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash, ErrorCode                                   string
	ExitCode                                                 *int
	FailureReason                                            string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

func scanUserProfile(row scanner) (UserProfile, error) {
	var p UserProfile
	err := row.Scan(&p.InstanceID, &p.Kind, &p.OperationID, &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID,
		&p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.StartedAt, &p.UpdatedAt, &p.ProgressJSON,
		&p.ExtraJSON)
	return p, rowError(err)
}

const unifiedToolGraphColumns = `subject_id,ref_id,scope_id,coalesce(json_extract(payload_json,'$.user_id'),''),
	coalesce(json_extract(payload_json,'$.legacy_status'),status),coalesce(json_extract(payload_json,'$.signature'),''),
	coalesce(json_extract(payload_json,'$.error_code'),error_code),created_at,coalesce(json_extract(payload_json,'$.started_at'),''),
	coalesce(json_extract(payload_json,'$.ended_at'),''),coalesce(json_extract(payload_json,'$.payload'),'{}')`

type ToolGraphJob struct {
	Scope, OperationID, DatasetID, UserID string
	Status, Signature, ErrorCode          string
	CreatedAt, StartedAt, EndedAt         string
	PayloadJSON                           string
}

func scanUnifiedToolGraphJob(row scanner) (p ToolGraphJob, err error) {
	err = row.Scan(&p.Scope, &p.OperationID, &p.DatasetID, &p.UserID, &p.Status, &p.Signature, &p.ErrorCode,
		&p.CreatedAt, &p.StartedAt, &p.EndedAt, &p.PayloadJSON)
	return p, rowError(err)
}

func (s *Store) UpsertToolGraphJob(ctx context.Context, p ToolGraphJob) error {
	if requireIDs(p.OperationID) != nil || p.Scope != "control" && p.Scope != "service" {
		return ErrInvalidArgument
	}
	status := p.Status
	switch status {
	case "queued":
		status = "pending"
	case "stopping":
		status = "running"
	case "completed":
		status = "succeeded"
	case "", "pending", "running", "succeeded", "failed", "result_unknown", "cancelled", "interrupted", "partial_failed":
	default:
		status = "archived"
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
			VALUES('tool-graph:'||json_array(?,?),'tool_graph_job',?,?,?,?,?,json_object('legacy_status',?,'user_id',?,'signature',?,
			'started_at',?,'ended_at',?,'payload',json(?)),?,?)`+upsertOpStatusAndError,
			p.Scope, p.OperationID, p.DatasetID, p.Scope, p.OperationID, status, p.ErrorCode, p.Status, p.UserID, p.Signature,
			p.StartedAt, p.EndedAt, defaultText(p.PayloadJSON, "{}"), defaultText(p.CreatedAt, now), now)
	})
}

func (s *Store) GetToolGraphJob(ctx context.Context, scope, operation string) (ToolGraphJob, error) {
	return queryRow(ctx, s.Reader(), scanUnifiedToolGraphJob, `SELECT `+unifiedToolGraphColumns+
		` FROM ops_records WHERE kind='tool_graph_job' AND subject_id=? AND ref_id=? ORDER BY updated_at DESC LIMIT 1`, scope, operation)
}

func (s *Store) ListToolGraphJobs(ctx context.Context, scope string) ([]ToolGraphJob, error) {
	return queryList(ctx, s.Reader(), scanUnifiedToolGraphJob, `SELECT `+unifiedToolGraphColumns+
		` FROM ops_records WHERE kind='tool_graph_job' AND (?1='' OR subject_id=?1) ORDER BY subject_id,ref_id`, scope)
}
