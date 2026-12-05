package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
)

const unifiedCaptureReceiptColumns = `capture_key,user_id,dataset_id,session_id,coalesce(json_extract(meta_json,'$.message_id'),''),
	coalesce(json_extract(meta_json,'$.payload_sha256'),''),kind,entry_id,json_extract(meta_json,'$.baseline_count'),
	CASE WHEN capture_phase='saved' THEN 'saved' ELSE 'pending' END,updated_at`

func getUnifiedCaptureReceipt(ctx context.Context, db sqlReader, key string) (r CaptureReceipt, err error) {
	err = db.QueryRowContext(ctx, `SELECT `+unifiedCaptureReceiptColumns+` FROM messages WHERE capture_key=? AND capture_key<>''`, key).
		Scan(&r.CaptureKey, &r.UserID, &r.DatasetID, &r.SessionID, &r.MessageID, &r.PayloadSHA256, &r.EntryType, &r.EntryID, &r.BaselineCount, &r.Status, &r.UpdatedAt)
	return r, rowError(err)
}

func (s *Store) GetCaptureReceipt(ctx context.Context, key string) (CaptureReceipt, error) {
	return getUnifiedCaptureReceipt(ctx, s.Reader(), key)
}

func receiptScopeMatches(a, b CaptureReceipt, legacyDigests ...string) bool {
	return a.UserID == b.UserID && a.DatasetID == b.DatasetID && a.SessionID == b.SessionID &&
		a.MessageID == b.MessageID && a.EntryType == b.EntryType &&
		(a.PayloadSHA256 == b.PayloadSHA256 || slices.Contains(legacyDigests, a.PayloadSHA256))
}

func (s *Store) ReserveCaptureReceipt(ctx context.Context, r CaptureReceipt) (string, CaptureReceipt, error) {
	if err := requireIDs(r.CaptureKey, r.UserID, r.DatasetID, r.SessionID, r.MessageID, r.PayloadSHA256, r.EntryType); err != nil {
		return "", CaptureReceipt{}, err
	}
	var state string
	var out CaptureReceipt
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := getUnifiedCaptureReceipt(ctx, tx, r.CaptureKey)
		if err == nil {
			if !receiptScopeMatches(existing, r) {
				return ErrConflict
			}
			state, out = existing.Status, existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		now := NowUTCMicro()
		if err := execSQL(ctx, tx, `INSERT INTO messages(capture_key,dataset_id,project_id,session_id,user_id,kind,delivery_purpose,
			archive_state,payload_json,meta_json,event_at,updated_at)
			VALUES(?,?,coalesce((SELECT id FROM projects WHERE dataset_id=? AND status='active'),''),?,?,?,'archive_only','',
			'{}',json_object('message_id',?,'payload_sha256',?,'baseline_count',?),?,?)`,
			r.CaptureKey, r.DatasetID, r.DatasetID, r.SessionID, r.UserID, r.EntryType, r.MessageID, r.PayloadSHA256, r.BaselineCount, now, now); err != nil {
			return err
		}
		state = "reserved"
		out, err = getUnifiedCaptureReceipt(ctx, tx, r.CaptureKey)
		return err
	})
	return state, out, err
}

func (s *Store) MarkCaptureReceiptSaved(ctx context.Context, key, entry string) error {
	if err := requireIDs(key, entry); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		r, err := getUnifiedCaptureReceipt(ctx, tx, key)
		if err != nil {
			return err
		}
		if r.Status == "saved" {
			if r.EntryID != entry {
				return ErrConflict
			}
			return nil
		}
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET capture_phase='saved',entry_id=?,updated_at=?
			WHERE capture_key=? AND archive_state<>'deleted' AND capture_phase<>'cancelled_project_removed'`, entry, NowUTCMicro(), key))
	})
}

const unifiedInboxStatus = `CASE
	WHEN capture_phase='cancelled_project_removed' OR extract_phase='cancelled_project_removed' THEN 'cancelled_project_removed'
	WHEN extract_result_unknown=1 OR capture_phase='historical_unknown' THEN 'unconfirmed'
	WHEN capture_phase='claimed' OR extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') THEN 'processing'
	WHEN capture_phase='pending' OR extract_phase IN ('queued','retry_backoff') THEN 'pending'
	WHEN capture_phase='failed' OR extract_phase='failed_permanent' THEN 'failed'
	WHEN capture_phase='saved' THEN 'succeeded' ELSE '' END`

const unifiedInboxCols = `coalesce(task_id,''),project_id,dataset_id,agent_id,session_id,
	coalesce(json_extract(meta_json,'$.message_id'),''),capture_key,kind,payload_json,` + unifiedInboxStatus + `,
	coalesce(json_extract(meta_json,'$.extract_error'),''),coalesce(json_extract(meta_json,'$.extract_error_at'),''),
	coalesce(json_extract(meta_json,'$.capture_attempts'),0),
	coalesce(json_extract(meta_json,'$.capture_created_at'),event_at),updated_at`

func scanUnifiedInboxItem(row scanner) (p CaptureInboxItem, err error) {
	err = row.Scan(&p.ID, &p.ProjectID, &p.DatasetID, &p.AgentID, &p.SessionID, &p.MessageID, &p.CaptureKey, &p.Kind, &p.PayloadJSON,
		&p.Status, &p.LastError, &p.LastErrorAt, &p.Attempts, &p.CreatedAt, &p.UpdatedAt)
	return p, rowError(err)
}

func (s *Store) GetInboxItem(ctx context.Context, id string) (CaptureInboxItem, error) {
	return scanUnifiedInboxItem(s.Reader().QueryRowContext(ctx, `SELECT `+unifiedInboxCols+` FROM messages WHERE task_id=?`, id))
}

func (s *Store) ListInboxItems(ctx context.Context, project, status string, limit int) ([]CaptureInboxItem, error) {
	return queryList(ctx, s.Reader(), scanUnifiedInboxItem, `SELECT `+unifiedInboxCols+` FROM messages
		WHERE task_id IS NOT NULL AND (?1='' OR project_id=?1) AND (?2='' OR (`+unifiedInboxStatus+`)=?2)
		ORDER BY event_at DESC,task_id LIMIT ?3`, project, status, pageLimit(limit))
}

func (s *Store) EnqueueInboxItem(ctx context.Context, item CaptureInboxItem) (CaptureInboxItem, error) {
	if err := requireIDs(item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.Kind); err != nil || !json.Valid([]byte(item.PayloadJSON)) {
		return CaptureInboxItem{}, ErrInvalidArgument
	}
	var out CaptureInboxItem
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, p, err := enqueueUnifiedInboxItem(ctx, tx, EnqueueCaptureInput{Inbox: item})
		out = p
		return err
	})
	return out, err
}

func enqueueUnifiedInboxItem(ctx context.Context, tx *sql.Tx, in EnqueueCaptureInput) (int64, CaptureInboxItem, error) {
	item, r := in.Inbox, in.Receipt
	if item.ID == "" {
		item.ID = rand.Text()
	}
	now := NowUTCMicro()
	m := UnifiedMessage{TaskID: item.ID, CaptureKey: item.CaptureKey, DatasetID: item.DatasetID, ProjectID: item.ProjectID,
		SessionID: item.SessionID, AgentID: item.AgentID, UserID: r.UserID, Kind: item.Kind, PayloadJSON: item.PayloadJSON,
		EventAt: now, CapturePhase: "pending", ExtractPhase: "awaiting_capture", DeliveryPurpose: "qa"}
	if item.Kind == "capture_trace" {
		m.DeliveryPurpose = "tool_evidence"
	}
	meta := map[string]any{"message_id": item.MessageID, "payload_sha256": r.PayloadSHA256, "baseline_count": r.BaselineCount, "capture_created_at": now}
	if a := in.Archive; a != nil {
		m.ArchiveState, m.AuxiliaryKind = "available", a.AuxiliaryKind
		m.EventAt, m.DeliveryPurpose = defaultText(a.EventAt, m.EventAt), defaultText(a.DeliveryPurpose, m.DeliveryPurpose)
		meta["archive_title"], meta["policy_version"] = a.Title, a.PolicyVersion
		meta["archive_parent_id"], meta["archive_subagent_role"] = a.ParentSessionID, a.SubagentRole
		meta["auxiliary_turn_id"], meta["auxiliary_stop_hash"] = a.AuxiliaryTurnID, a.StopHash
		meta["auxiliary_answer_hash"], meta["auxiliary_question_hash"] = a.AnswerHash, a.QuestionHash
		if a.ExplicitManual {
			meta["manual_requested_at"] = now
		}
		if m.DeliveryPurpose == "archive_only" && !a.ExplicitManual {
			m.CapturePhase, m.ExtractPhase = "saved", "not_required"
			m.TaskID = ""
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return 0, CaptureInboxItem{}, err
	}
	m.MetaJSON = string(raw)
	var rowID int64
	if err := insertUnifiedMessage(ctx, tx, m, &rowID); err != nil {
		return 0, CaptureInboxItem{}, insertError(err)
	}
	p, err := scanUnifiedInboxItem(tx.QueryRowContext(ctx, `SELECT `+unifiedInboxCols+` FROM messages WHERE row_id=?`, rowID))
	return rowID, p, err
}

func (s *Store) ReserveAndEnqueueCapture(ctx context.Context, in EnqueueCaptureInput) (EnqueueCaptureResult, error) {
	return s.reserveAndEnqueueUnifiedCapture(ctx, in, false)
}

func (s *Store) reserveAndEnqueueUnifiedCapture(ctx context.Context, in EnqueueCaptureInput, claimInline bool) (EnqueueCaptureResult, error) {
	var out EnqueueCaptureResult
	r, item := in.Receipt, in.Inbox
	if err := requireIDs(r.CaptureKey, r.UserID, r.DatasetID, r.SessionID, r.MessageID, r.PayloadSHA256, r.EntryType, item.ProjectID, item.AgentID); err != nil ||
		r.CaptureKey != item.CaptureKey || r.DatasetID != item.DatasetID || r.SessionID != item.SessionID || r.EntryType != item.Kind ||
		r.MessageID != item.MessageID || !json.Valid([]byte(item.PayloadJSON)) {
		return out, ErrInvalidArgument
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		current, err := getUnifiedCaptureReceipt(ctx, tx, r.CaptureKey)
		if err == nil {
			if !receiptScopeMatches(current, r, in.PreviousTraceDigests...) {
				return ErrConflict
			}
			out.Receipt, out.Deduplicated = current, true
			var rowID int64
			var archive string
			if err := tx.QueryRowContext(ctx, `SELECT row_id,archive_state,delivery_purpose FROM messages WHERE capture_key=?`, r.CaptureKey).
				Scan(&rowID, &archive, &out.DeliveryPurpose); err != nil {
				return err
			}
			out.Deleted = archive == "deleted"
			if archive == "available" {
				out.ArchiveID = strconv.FormatInt(rowID, 10)
			}
			out.InboxItem, err = scanUnifiedInboxItem(tx.QueryRowContext(ctx, `SELECT `+unifiedInboxCols+` FROM messages WHERE row_id=?`, rowID))
			out.HasInboxItem = out.InboxItem.ID != ""
			return err
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := checkUnifiedInboxCapacity(ctx, tx, in.Limits, len(item.PayloadJSON)); err != nil {
			return err
		}
		rowID, p, err := enqueueUnifiedInboxItem(ctx, tx, in)
		if err != nil {
			return err
		}
		if claimInline && p.ID != "" && p.Status == "pending" {
			p, err = scanUnifiedInboxItem(tx.QueryRowContext(ctx, `UPDATE messages SET capture_phase='claimed',
				meta_json=json_set(meta_json,'$.capture_attempts',1) WHERE row_id=? AND capture_phase='pending'
				RETURNING `+unifiedInboxCols, rowID))
			if err != nil {
				return err
			}
			out.ClaimedInline = true
		}
		if in.SessionBinding != nil {
			b := in.SessionBinding
			if b.ProjectID != item.ProjectID {
				return ErrConflict
			}
			if err := upsertUnifiedBinding(ctx, tx, b.SessionKey, b.ProjectID, b.UpdatedAt); err != nil {
				return err
			}
		}
		if in.Archive != nil {
			out.ArchiveID = strconv.FormatInt(rowID, 10)
		}
		if err := tx.QueryRowContext(ctx, `SELECT delivery_purpose FROM messages WHERE row_id=?`, rowID).Scan(&out.DeliveryPurpose); err != nil {
			return err
		}
		out.InboxItem, out.HasInboxItem, out.NeedsInboxWake = p, p.ID != "", p.Status == "pending" && p.ID != ""
		out.Receipt, err = getUnifiedCaptureReceipt(ctx, tx, r.CaptureKey)
		return err
	})
	if err != nil {
		return EnqueueCaptureResult{}, err
	}
	return out, nil
}

func checkUnifiedInboxCapacity(ctx context.Context, tx *sql.Tx, limits CaptureLimits, payloadBytes int) error {
	if limits.MaxPendingItems <= 0 && limits.MaxPendingBytes <= 0 {
		return nil
	}
	var count int
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(cast(payload_json AS BLOB))),0)
		FROM messages WHERE task_id IS NOT NULL AND capture_phase IN ('pending','claimed','failed')`).Scan(&count, &size); err != nil {
		return err
	}
	if limits.MaxPendingItems > 0 && count >= limits.MaxPendingItems ||
		limits.MaxPendingBytes > 0 && size+int64(payloadBytes) > limits.MaxPendingBytes {
		return ErrInboxCapacityExceeded
	}
	return nil
}

func upsertUnifiedBinding(ctx context.Context, tx *sql.Tx, key, project string, updated float64) error {
	if err := requireIDs(key, project); err != nil {
		return err
	}
	now := NowUTCMicro()
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,ref_id,status,payload_json,created_at,updated_at)
		VALUES('binding:'||?,'session_binding',?,'active',json_object('project_id',?,'session_id',?,'binding_updated_at',?),?,?)
		ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
		payload_json=excluded.payload_json,updated_at=excluded.updated_at`, key, key, project, SessionIDForBindingKey(key), updated, now, now)
}

func (s *Store) UpsertSessionBinding(ctx context.Context, key, project string, updated float64) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return upsertUnifiedBinding(ctx, tx, key, project, updated) })
}

type AuxiliaryCaptureReceipt struct {
	CaptureKey, ProjectID, DatasetID, AgentID, UserID, SessionID, TurnID, MessageID    string
	Kind, ArchiveState, ArchiveID, DeliveryPurpose, StopHash, AnswerHash, QuestionHash string
	InboxID, Status                                                                    string
}

func (s *Store) GetAuxiliaryCaptureReceipt(ctx context.Context, key string) (r AuxiliaryCaptureReceipt, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT capture_key,project_id,dataset_id,agent_id,user_id,session_id,
		coalesce(json_extract(meta_json,'$.auxiliary_turn_id'),''),coalesce(json_extract(meta_json,'$.message_id'),''),
		auxiliary_kind,archive_state,CASE WHEN archive_state='available' THEN cast(row_id AS TEXT) ELSE '' END,delivery_purpose,
		coalesce(json_extract(meta_json,'$.auxiliary_stop_hash'),''),coalesce(json_extract(meta_json,'$.auxiliary_answer_hash'),''),
		coalesce(json_extract(meta_json,'$.auxiliary_question_hash'),''),coalesce(task_id,''),
		CASE WHEN task_id IS NOT NULL THEN `+unifiedInboxStatus+` WHEN capture_phase='saved' THEN 'saved' ELSE 'pending' END
		FROM messages WHERE capture_key=? AND auxiliary_kind<>''`, key).
		Scan(&r.CaptureKey, &r.ProjectID, &r.DatasetID, &r.AgentID, &r.UserID, &r.SessionID, &r.TurnID, &r.MessageID,
			&r.Kind, &r.ArchiveState, &r.ArchiveID, &r.DeliveryPurpose, &r.StopHash, &r.AnswerHash, &r.QuestionHash, &r.InboxID, &r.Status)
	return r, rowError(err)
}
