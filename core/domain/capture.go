package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const captureInboxV5IndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_capture_inbox_capture_key ON capture_inbox(capture_key);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_dataset_session_status ON capture_inbox(dataset_id,session_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_dataset_session_agent ON capture_inbox(dataset_id,session_id,updated_at DESC,agent_id);
`

const sessionFlushV7IndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_ready ON session_flush_jobs(status,ready_at,updated_at);
`

const sessionFlushDDL = `
CREATE TABLE IF NOT EXISTS session_flush_jobs (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, session_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, rerun_requested INTEGER NOT NULL DEFAULT 0,
 ready_at TEXT NOT NULL DEFAULT '', first_queued_at TEXT NOT NULL DEFAULT '', pending_qa_count INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 UNIQUE(dataset_id,session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_status_updated ON session_flush_jobs(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_project_status ON session_flush_jobs(project_id,status);
CREATE INDEX IF NOT EXISTS idx_session_flush_jobs_claim ON session_flush_jobs(status,created_at);
`

const captureDDL = `
CREATE TABLE IF NOT EXISTS capture_receipts (
 capture_key TEXT PRIMARY KEY, user_id TEXT NOT NULL, dataset_id TEXT NOT NULL, session_id TEXT NOT NULL,
 message_id TEXT NOT NULL, payload_sha256 TEXT NOT NULL, entry_type TEXT NOT NULL, entry_id TEXT DEFAULT '',
 baseline_count INTEGER, status TEXT NOT NULL CHECK(status IN ('pending','saved')), updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_receipts_status_updated ON capture_receipts(status,updated_at);
CREATE TABLE IF NOT EXISTS capture_inbox (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, agent_id TEXT NOT NULL, session_id TEXT NOT NULL,
 message_id TEXT NOT NULL, capture_key TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, payload_json TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed')), last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_status_updated ON capture_inbox(status,updated_at);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_project_status ON capture_inbox(project_id,status);
CREATE INDEX IF NOT EXISTS idx_capture_inbox_claim ON capture_inbox(status,created_at);
` + captureInboxV5IndexesDDL + sessionFlushDDL

type CaptureReceipt struct {
	CaptureKey, UserID, DatasetID, SessionID, MessageID, PayloadSHA256, EntryType, EntryID string
	BaselineCount                                                                          *int
	Status, UpdatedAt                                                                      string
}

const RememberCaptureOrigin = rememberCaptureOrigin

type CaptureInboxItem struct {
	ID, ProjectID, DatasetID, AgentID, SessionID, MessageID, CaptureKey, Kind, PayloadJSON string
	Status, LastError, LastErrorAt                                                         string
	Attempts                                                                               int
	CreatedAt, UpdatedAt                                                                   string
}

type CaptureTaskDetail struct {
	Item                  CaptureInboxItem
	Receipt               CaptureReceipt
	HasReceipt            bool
	DocumentID            string
	ArchiveState          string
	ExtractWorkPhase      string
	ExtractEngineResultAt string
	ExtractResultUnknown  bool
}

type SessionFlushJob struct {
	ID, ProjectID, DatasetID, SessionID string
	AttemptID, PreviousAttemptID        string
	EntryIDs                            []string
	ToolEvidenceIDs                     []string
	Status, LastError, LastErrorAt      string
	Attempts                            int
	RerunRequested                      bool
	ReadyAt, FirstQueuedAt              string
	QueuedAt, TriggerReason             string
	SliceIndex                          int
	LastProgressAt                      string
	PendingQACount                      int
	CreatedAt, UpdatedAt                string
}

type CaptureLimits struct {
	MaxPendingItems int
	MaxPendingBytes int64
}

type CaptureArchiveInput struct {
	EventAt, Title, DeliveryPurpose, PolicyVersion      string
	ParentSessionID, SubagentRole, AuxiliaryKind        string
	AuxiliaryTurnID, StopHash, AnswerHash, QuestionHash string
	ExplicitManual                                      bool
}

type LegacyTraceFallback struct {
	CaptureKey, MessageID, InboxID string
	Digest                         string
}

type EnqueueCaptureInput struct {
	LegacyTraceFallbacks       []LegacyTraceFallback
	PreviousTraceDigests       []string
	PreviousPrimaryTraceDigest string
	LegacyTraceDigest          func(firstEventTime string) string
	Receipt                    CaptureReceipt
	Inbox                      CaptureInboxItem
	SessionBinding             *SessionBinding
	SessionRelation            *SessionRelation
	Archive                    *CaptureArchiveInput
	Limits                     CaptureLimits
}

type EnqueueCaptureResult struct {
	Receipt         CaptureReceipt
	InboxItem       CaptureInboxItem
	HasInboxItem    bool
	DeliveryPurpose string
	ArchiveID       string
	Deleted         bool
	Deduplicated    bool
	ClaimedInline   bool
	NeedsInboxWake  bool
}

const receiptColumns = "capture_key,user_id,dataset_id,session_id,message_id,payload_sha256,kind,entry_id,baseline_count,receipt_status,receipt_updated_at"
const inboxColumns = "id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,attempts,created_at,updated_at"

func getCaptureReceipt(ctx context.Context, db sqlReader, key string) (CaptureReceipt, error) {
	var r CaptureReceipt
	var entryID sql.NullString
	err := db.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM capture_messages WHERE capture_key=? AND capture_key<>'' AND receipt_status<>''`, key).
		Scan(&r.CaptureKey, &r.UserID, &r.DatasetID, &r.SessionID, &r.MessageID, &r.PayloadSHA256, &r.EntryType,
			&entryID, &r.BaselineCount, &r.Status, &r.UpdatedAt)
	r.EntryID = entryID.String
	return r, rowError(err)
}

func (s *Store) GetCaptureReceipt(ctx context.Context, captureKey string) (CaptureReceipt, error) {
	return getCaptureReceipt(ctx, s.db, captureKey)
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
	var result CaptureReceipt
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := getCaptureReceipt(ctx, tx, r.CaptureKey)
		if err == nil {
			if !receiptScopeMatches(existing, r) {
				return fmt.Errorf("capture receipt scope or payload changed: %w", ErrConflict)
			}
			state, result = existing.Status, existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		state = "reserved"
		result, err = insertCaptureReceiptTx(ctx, tx, r, NowUTCMicro())
		return err
	})
	if err != nil {
		return "", CaptureReceipt{}, err
	}
	return state, result, nil
}

func insertCaptureReceiptTx(ctx context.Context, tx *sql.Tx, r CaptureReceipt, now string) (CaptureReceipt, error) {
	r.Status, r.EntryID, r.UpdatedAt = "pending", "", now
	err := execSQL(ctx, tx, `INSERT INTO conversation (`+receiptColumns+`,created_at,updated_at,capture_phase,capture_phase_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'pending',?)`,
		r.CaptureKey, r.UserID, r.DatasetID, r.SessionID, r.MessageID, r.PayloadSHA256, r.EntryType,
		r.EntryID, r.BaselineCount, r.Status, r.UpdatedAt, now, now, now)
	return r, err
}

func checkInboxCapacityTx(ctx context.Context, tx *sql.Tx, limits CaptureLimits, payloadBytes int) error {
	if limits.MaxPendingItems <= 0 && limits.MaxPendingBytes <= 0 {
		return nil
	}
	var pendingCount int
	var pendingBytes int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(payload_json AS BLOB))),0)
		FROM capture_messages WHERE status IN ('pending','processing','failed')`).Scan(&pendingCount, &pendingBytes); err != nil {
		return err
	}
	if (limits.MaxPendingItems > 0 && pendingCount >= limits.MaxPendingItems) ||
		(limits.MaxPendingBytes > 0 && pendingBytes+int64(payloadBytes) > limits.MaxPendingBytes) {
		return fmt.Errorf("capture inbox capacity exceeded: %w", ErrInboxCapacityExceeded)
	}
	return nil
}

const projectDatasetMatchSQL = `EXISTS(SELECT 1 FROM registered_projects p WHERE p.id=? AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(?))`

func projectMatchesDatasetTx(ctx context.Context, tx *sql.Tx, projectID, datasetID string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT `+projectDatasetMatchSQL, projectID, datasetID).Scan(&exists)
	return exists, err
}

func (s *Store) ReserveAndEnqueueCapture(ctx context.Context, in EnqueueCaptureInput) (EnqueueCaptureResult, error) {
	return s.submitCapture(ctx, in, nil)
}

type rememberCaptureOptions struct {
	legacyDigests []string
	claimInline   bool
	archiveErr    error
}

// SubmitRememberCapture gives explicit saves a pollable task and optionally claims
// a newly submitted task for immediate processing. Replays stay with the inbox worker.
func (s *Store) SubmitRememberCapture(ctx context.Context, in EnqueueCaptureInput, legacyDigests []string, claimInline bool) (EnqueueCaptureResult, error) {
	var archiveErr error
	if isRememberArchiveKind(in.Inbox.Kind) {
		in.Archive, in.Inbox.PayloadJSON, archiveErr = prepareRememberArchive(in.Inbox.Kind, in.Inbox.PayloadJSON)
	}
	return s.submitCapture(ctx, in, &rememberCaptureOptions{
		legacyDigests: legacyDigests,
		claimInline:   claimInline,
		archiveErr:    archiveErr,
	})
}

func (s *Store) submitCapture(ctx context.Context, in EnqueueCaptureInput, remember *rememberCaptureOptions) (EnqueueCaptureResult, error) {
	r := in.Receipt
	item := in.Inbox
	if err := requireIDs(r.CaptureKey, r.UserID, r.DatasetID, r.SessionID, r.MessageID, r.PayloadSHA256, r.EntryType); err != nil {
		return EnqueueCaptureResult{}, err
	}
	if err := requireIDs(item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.Kind); err != nil {
		return EnqueueCaptureResult{}, err
	}
	if item.CaptureKey != r.CaptureKey || item.DatasetID != r.DatasetID || item.SessionID != r.SessionID ||
		item.MessageID != r.MessageID || item.Kind != r.EntryType {
		return EnqueueCaptureResult{}, fmt.Errorf("capture receipt and inbox scope must agree: %w", ErrInvalidArgument)
	}
	if !json.Valid([]byte(item.PayloadJSON)) {
		return EnqueueCaptureResult{}, fmt.Errorf("invalid capture inbox JSON: %w", ErrInvalidArgument)
	}
	writeRelation := in.SessionRelation != nil && (strings.TrimSpace(in.SessionRelation.ParentSessionID) != "" || strings.TrimSpace(in.SessionRelation.SubagentRole) != "")
	if writeRelation && strings.TrimSpace(in.SessionRelation.ParentSessionID) == strings.TrimSpace(in.SessionRelation.SessionID) {
		return EnqueueCaptureResult{}, fmt.Errorf("session cannot be its own parent: %w", ErrInvalidArgument)
	}
	if item.ID == "" {
		item.ID = rand.Text()
	}
	var legacyDigests []string
	if remember != nil {
		legacyDigests = remember.legacyDigests
	}
	var out EnqueueCaptureResult
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		projectExists, err := projectMatchesDatasetTx(ctx, tx, item.ProjectID, item.DatasetID)
		if err != nil {
			return err
		}
		if !projectExists {
			return fmt.Errorf("project %s removed or dataset mismatched: %w", item.ProjectID, ErrNotFound)
		}
		existing, err := getCaptureReceipt(ctx, tx, r.CaptureKey)
		replay := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		matchedLegacy := false
		for _, fallback := range in.LegacyTraceFallbacks {
			if replay {
				break
			}
			prior, err := getCaptureReceipt(ctx, tx, fallback.CaptureKey)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err == nil {
				old := in
				old.Receipt.CaptureKey, old.Receipt.MessageID = fallback.CaptureKey, fallback.MessageID
				old.Inbox.CaptureKey, old.Inbox.MessageID, old.Inbox.ID = fallback.CaptureKey, fallback.MessageID, fallback.InboxID
				match := prior.PayloadSHA256 == fallback.Digest && receiptScopeMatches(prior, old.Receipt, old.PreviousTraceDigests...)
				if !match && prior.PayloadSHA256 == fallback.Digest {
					match, err = bindLegacyTraceReceipt(ctx, tx, old, prior)
					if err != nil {
						return err
					}
				}
				if match {
					in, r, item, existing, replay = old, old.Receipt, old.Inbox, prior, true
					matchedLegacy = true
				}
			}
		}
		legacyDigests = append(legacyDigests, in.PreviousTraceDigests...)
		if replay && !matchedLegacy && !receiptScopeMatches(existing, r, legacyDigests...) {
			match, err := bindLegacyTraceReceipt(ctx, tx, in, existing)
			if err != nil {
				return err
			}
			if !match {
				return fmt.Errorf("capture receipt scope or payload changed: %w", ErrConflict)
			}
		}
		if replay && in.Archive != nil {
			var parent, role, policy string
			if err := tx.QueryRowContext(ctx, `SELECT delivery_purpose,archive_parent_id,archive_subagent_role,delivery_policy_version,CAST(message_row_id AS TEXT) FROM capture_messages WHERE capture_key=?`,
				r.CaptureKey).Scan(&out.DeliveryPurpose, &parent, &role, &policy, &out.ArchiveID); err != nil {
				return err
			}
			if policy != "" && (parent != in.Archive.ParentSessionID || role != in.Archive.SubagentRole) {
				return fmt.Errorf("capture session relation changed: %w", ErrConflict)
			}
		}
		if in.Archive != nil || remember != nil && isRememberArchiveKind(item.Kind) {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation INDEXED BY idx_capture_messages_deleted_session
				WHERE record_kind='message' AND archive_state='deleted' AND `+captureArchiveScopeSQL+`)`,
				item.DatasetID, item.SessionID, item.AgentID, r.UserID).Scan(&out.Deleted); err != nil {
				return err
			}
			if out.Deleted && (!replay || remember != nil) {
				return fmt.Errorf("capture session was deleted: %w", ErrConflict)
			}
		}

		if replay && remember != nil && isRememberArchiveKind(item.Kind) {
			var deleted bool
			if err := tx.QueryRowContext(ctx, `SELECT archive_state='deleted' FROM capture_messages WHERE capture_key=?`, r.CaptureKey).Scan(&deleted); err != nil {
				return err
			}
			if deleted {
				return fmt.Errorf("capture session was deleted: %w", ErrConflict)
			}
		}

		if !replay && in.SessionBinding != nil && strings.TrimSpace(in.SessionBinding.SessionKey) != "" {
			if err := upsertSessionBindingTx(ctx, tx, in.SessionBinding.SessionKey, in.SessionBinding.ProjectID, in.SessionBinding.UpdatedAt); err != nil {
				return err
			}
		}
		if !replay && writeRelation {
			if err := upsertSessionRelationTx(ctx, tx, *in.SessionRelation); err != nil {
				return err
			}
		}
		now := NowUTCMicro()
		if replay {
			out.Receipt = existing
			out.Deduplicated = true
			var found CaptureInboxItem
			if remember != nil {
				found, err = findRememberInboxItemTx(ctx, tx, item, existing.Status == "saved")
			} else {
				found, err = getInboxItemByCaptureKey(ctx, tx, r.CaptureKey, item.ID)
			}
			if err == nil {
				if found.AgentID != item.AgentID || found.CaptureKey != item.CaptureKey {
					return fmt.Errorf("capture inbox owner or key changed: %w", ErrConflict)
				}
				if remember != nil && (found.Status == "failed" || found.Status == "cancelled_project_removed") {
					if found.Status == "cancelled_project_removed" {
						if err := checkInboxCapacityTx(ctx, tx, in.Limits, len(found.PayloadJSON)); err != nil {
							return err
						}
					}
					found, err = transitionInboxItemTx(ctx, tx, found.ID, found.Status, "pending", "", item.ProjectID, now)
					if err != nil {
						return err
					}
					out.NeedsInboxWake = true
				}
				out.InboxItem, out.HasInboxItem = found, true
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			if existing.Status == "saved" {
				// Tool callers need a real task ID even for a pre-inbox saved receipt.
				if remember != nil {
					out.InboxItem, err = addLegacyCaptureTaskTx(ctx, tx, item)
					out.HasInboxItem = err == nil
					return err
				}
				return nil
			}
			// Older pending receipts may predate the inbox.
			out.Deduplicated = remember != nil
		}
		if remember != nil && remember.archiveErr != nil {
			return remember.archiveErr
		}

		archiveOnly := in.Archive != nil && in.Archive.DeliveryPurpose == "archive_only"
		if !archiveOnly {
			if err := checkInboxCapacityTx(ctx, tx, in.Limits, len(item.PayloadJSON)); err != nil {
				return err
			}
		}
		status, attempts := "pending", 0
		out.ClaimedInline = !replay && remember != nil && remember.claimInline
		if out.ClaimedInline {
			status, attempts = "processing", 1
		}
		if replay {
			out.InboxItem, err = insertInboxItemTx(ctx, tx, item, status, attempts, now, remember != nil)
		} else {
			out.Receipt, out.InboxItem, err = insertNewCaptureTx(ctx, tx, r, item, status, attempts, now)
		}
		if err != nil {
			return err
		}
		if in.Archive != nil {
			out.DeliveryPurpose = in.Archive.DeliveryPurpose
			out.ArchiveID, err = recordCaptureArchiveTx(ctx, tx, out.InboxItem.ID, now, *in.Archive)
			if err != nil {
				return err
			}
			if archiveOnly {
				out.InboxItem.Status = "succeeded"
			}
		}

		out.HasInboxItem = true
		out.NeedsInboxWake = !archiveOnly && !out.ClaimedInline
		return nil
	})
	if err != nil {
		return EnqueueCaptureResult{}, err
	}
	return out, nil
}

func recordCaptureArchiveTx(ctx context.Context, tx *sql.Tx, id, now string, archive CaptureArchiveInput) (string, error) {
	var manualRequestedAt string
	if archive.ExplicitManual && archive.DeliveryPurpose != "archive_only" {
		manualRequestedAt = now
	}
	var archiveID string
	err := tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages SET archive_state='available',archived_at=?,event_at=?,archive_title=?,archive_parent_id=?,archive_subagent_role=?,archive_auxiliary_kind=?,auxiliary_turn_id=?,auxiliary_stop_hash=?,auxiliary_answer_hash=?,auxiliary_question_hash=?,
		delivery_purpose=?,delivery_policy_version=?,archive_manual_requested_at=?,
		status=CASE WHEN ?='archive_only' THEN 'succeeded' ELSE status END,
		capture_phase=CASE WHEN ?='archive_only' THEN 'historical_unknown' ELSE capture_phase END,
		extract_work_phase=CASE WHEN ?='archive_only' THEN 'not_required' ELSE extract_work_phase END WHERE capture_messages.record_kind='message' AND id=? AND id<>'' RETURNING CAST(message_row_id AS TEXT)`,
		now, defaultText(archive.EventAt, now), archive.Title, archive.ParentSessionID, archive.SubagentRole, archive.AuxiliaryKind, archive.AuxiliaryTurnID, archive.StopHash, archive.AnswerHash, archive.QuestionHash, archive.DeliveryPurpose, archive.PolicyVersion, manualRequestedAt,
		archive.DeliveryPurpose, archive.DeliveryPurpose, archive.DeliveryPurpose, id).Scan(&archiveID)
	return archiveID, rowError(err)
}

func findRememberInboxItemTx(ctx context.Context, tx *sql.Tx, item CaptureInboxItem, saved bool) (CaptureInboxItem, error) {
	found, err := getInboxItem(ctx, tx, item.ID)
	if !errors.Is(err, ErrNotFound) {
		return found, err
	}
	found, err = scanInboxItem(tx.QueryRowContext(ctx, `SELECT `+inboxColumns+` FROM capture_messages
		WHERE capture_key=? AND capture_key<>'' AND id<>''`, item.CaptureKey))
	if err != nil || found.AgentID == item.AgentID {
		return found, err
	}
	if saved && found.Status == "succeeded" && found.Attempts == 0 {
		return CaptureInboxItem{}, ErrNotFound
	}
	return CaptureInboxItem{}, ErrConflict
}

func addLegacyCaptureTaskTx(ctx context.Context, tx *sql.Tx, item CaptureInboxItem) (CaptureInboxItem, error) {
	result, err := tx.ExecContext(ctx, `UPDATE conversation AS capture_messages
		SET legacy_task_aliases=json_insert(legacy_task_aliases,'$[#]',json_object('id',?,'agent_id',?)),
		    project_id=COALESCE(NULLIF(project_id,''),?)
		WHERE capture_messages.record_kind='message' AND capture_key=? AND capture_key<>'' AND receipt_status='saved'`, item.ID, item.AgentID, item.ProjectID, item.CaptureKey)
	if err := requireAffected(result, err); err != nil {
		return CaptureInboxItem{}, err
	}
	return getInboxItem(ctx, tx, item.ID)
}

func (s *Store) MarkCaptureReceiptSaved(ctx context.Context, captureKey, entryID string) error {
	if err := requireIDs(captureKey, entryID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		r, err := getCaptureReceipt(ctx, tx, captureKey)
		if err != nil {
			return err
		}
		if r.Status == "saved" {
			if r.EntryID != entryID {
				return fmt.Errorf("capture receipt already saved with another entry: %w", ErrConflict)
			}
			return nil
		}
		now := NowUTCMicro()
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET receipt_status='saved',entry_id=?,receipt_updated_at=?,capture_phase='saved',capture_phase_at=? WHERE capture_messages.record_kind='message' AND capture_key=? AND capture_key<>''`, entryID, now, now, captureKey)
	})
}

// ConfirmCaptureStored records the engine receipt only for the still-current write claim.
func (s *Store) ConfirmCaptureStored(ctx context.Context, item CaptureInboxItem, entryID, documentID string) error {
	if err := requireIDs(item.ID, entryID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET
		 receipt_status=CASE WHEN receipt_status='' THEN '' ELSE 'saved' END,
		 receipt_updated_at=?,entry_id=?,document_id=?,capture_phase='saved',capture_phase_at=?
		 WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=?
		 AND (COALESCE(entry_id,'')='' OR entry_id=?) AND `+projectDatasetMatchSQL,
			now, entryID, documentID, now, item.ID, item.Attempts, entryID, item.ProjectID, item.DatasetID))
	})
}

func (s *Store) CaptureDocumentID(ctx context.Context, id string) (string, error) {
	var doc string
	err := s.db.QueryRowContext(ctx, `SELECT document_id FROM capture_messages WHERE id=? AND id<>''`, id).Scan(&doc)
	return doc, rowError(err)
}

// ConfirmCaptureAndHandoff saves the inline receipt and releases the same
// attempt to the worker without a window between the two state changes.
func (s *Store) ConfirmCaptureAndHandoff(ctx context.Context, item CaptureInboxItem, entryID, documentID string) error {
	if item.ID == "" || entryID == "" {
		return ErrInvalidArgument
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		active, err := projectMatchesDatasetTx(ctx, tx, item.ProjectID, item.DatasetID)
		if err != nil {
			return err
		}
		if !active {
			return ErrForbidden
		}
		if isRememberArchiveKind(item.Kind) {
			var deleted bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM conversation AS m
				JOIN conversation AS tombstone INDEXED BY idx_capture_messages_deleted_session
				ON tombstone.session_id=m.session_id AND tombstone.agent_id=m.agent_id AND tombstone.user_id=m.user_id
				AND memlane_catalog_identity(tombstone.dataset_id)=memlane_catalog_identity(m.dataset_id)
				WHERE m.record_kind='message' AND m.id=? AND tombstone.record_kind='message' AND tombstone.archive_state='deleted'
			)`, item.ID).Scan(&deleted)
			if err != nil {
				return err
			}
			if deleted {
				return ErrConflict
			}
		}
		now := NowUTCMicro()
		return requireCaptureAttemptAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET
			receipt_status=CASE WHEN receipt_status='' THEN '' ELSE 'saved' END,
			receipt_updated_at=?,entry_id=?,document_id=?,capture_phase='saved',capture_phase_at=?,status='pending',updated_at=?
			WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=?
			AND agent_id=? AND archive_state<>'deleted' AND (COALESCE(entry_id,'')='' OR entry_id=?)
			AND extract_request_started_at='' AND extract_result_unknown=0
			AND extract_work_phase IN ('awaiting_capture','not_required','queued')
			AND project_id=? AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)
			AND `+projectDatasetMatchSQL,
			now, entryID, documentID, now, now, item.ID, item.Attempts, item.AgentID, entryID,
			item.ProjectID, item.DatasetID, item.ProjectID, item.DatasetID))
	})
}

func requireCaptureAttemptAffected(result sql.Result, err error) error {
	err = requireAffected(result, err)
	if errors.Is(err, ErrNotFound) {
		return ErrConflict
	}
	return err
}

func (s *Store) AbortPendingCaptureReceipt(ctx context.Context, captureKey string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `DELETE FROM conversation AS capture_messages WHERE capture_messages.record_kind='message' AND capture_key=? AND capture_key<>'' AND receipt_status='pending' AND id=''`, captureKey)
	})
}

// AbortInlineCapture drops a rejected in-flight capture and its pending receipt.
func (s *Store) AbortInlineCapture(ctx context.Context, taskID, captureKey string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `DELETE FROM conversation AS capture_messages
			WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND capture_key=? AND status='processing' AND receipt_status='pending'`, taskID, captureKey)
	})
}

// AbortInlineCaptureAttempt drops only the pending receipt owned by this attempt.
func (s *Store) AbortInlineCaptureAttempt(ctx context.Context, item CaptureInboxItem) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireCaptureAttemptAffected(tx.ExecContext(ctx, `DELETE FROM conversation AS capture_messages
			WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND capture_key=? AND status='processing'
			AND attempts=? AND agent_id=? AND receipt_status='pending' AND archive_state<>'deleted'
			AND extract_request_started_at=''`, item.ID, item.CaptureKey, item.Attempts, item.AgentID))
	})
}

func inboxItemScanFields(item *CaptureInboxItem) []any {
	return []any{&item.ID, &item.ProjectID, &item.DatasetID, &item.AgentID, &item.SessionID, &item.MessageID, &item.CaptureKey,
		&item.Kind, &item.PayloadJSON, &item.Status, &item.LastError, &item.LastErrorAt, &item.Attempts, &item.CreatedAt, &item.UpdatedAt}
}

func scanInboxItem(row scanner) (CaptureInboxItem, error) {
	var item CaptureInboxItem
	err := row.Scan(inboxItemScanFields(&item)...)
	return item, rowError(err)
}

func getInboxItem(ctx context.Context, db sqlReader, id string) (CaptureInboxItem, error) {
	if id == "" {
		return CaptureInboxItem{}, ErrNotFound
	}
	item, err := scanInboxItem(db.QueryRowContext(ctx, `SELECT `+inboxColumns+` FROM capture_work_messages WHERE id=? AND id<>''`, id))
	if !errors.Is(err, ErrNotFound) {
		return item, err
	}
	return scanInboxItem(db.QueryRowContext(ctx, `SELECT ?,m.project_id,m.dataset_id,json_extract(a.value,'$.agent_id'),
		m.session_id,m.message_id,m.capture_key,m.kind,'{}','succeeded','','',0,m.created_at,m.updated_at
		FROM capture_work_messages m,json_each(m.legacy_task_aliases) a WHERE m.legacy_task_aliases<>'[]' AND json_extract(a.value,'$.id')=?`, id, id))
}

func getInboxItemByCaptureKey(ctx context.Context, db sqlReader, captureKey, preferredID string) (CaptureInboxItem, error) {
	if preferredID != "" {
		if item, err := getInboxItem(ctx, db, preferredID); err == nil {
			return item, nil
		} else if !errors.Is(err, ErrNotFound) {
			return CaptureInboxItem{}, err
		}
	}
	return scanInboxItem(db.QueryRowContext(ctx,
		`SELECT `+inboxColumns+` FROM capture_work_messages WHERE capture_key=? AND capture_key<>'' AND id<>''`, captureKey))
}

func (s *Store) GetInboxItem(ctx context.Context, id string) (CaptureInboxItem, error) {
	return getInboxItem(ctx, s.db, id)
}

// GetCaptureTaskDetail reads task and publication state from one snapshot.
func (s *Store) GetCaptureTaskDetail(ctx context.Context, id string) (CaptureTaskDetail, error) {
	var detail CaptureTaskDetail
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		const columns = inboxColumns + `,` + receiptColumns + `,document_id,archive_state,extract_work_phase,extract_engine_result_at,extract_result_unknown`
		scan := func(row scanner) error {
			r := &detail.Receipt
			var entryID sql.NullString
			err := row.Scan(append(inboxItemScanFields(&detail.Item),
				&r.CaptureKey, &r.UserID, &r.DatasetID, &r.SessionID, &r.MessageID, &r.PayloadSHA256, &r.EntryType,
				&entryID, &r.BaselineCount, &r.Status, &r.UpdatedAt, &detail.DocumentID, &detail.ArchiveState,
				&detail.ExtractWorkPhase, &detail.ExtractEngineResultAt, &detail.ExtractResultUnknown)...)
			r.EntryID = entryID.String
			detail.HasReceipt = r.CaptureKey != "" && r.Status != ""
			if !detail.HasReceipt {
				detail.Receipt = CaptureReceipt{}
			}
			return rowError(err)
		}
		err := scan(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM capture_work_messages WHERE id=? AND id<>''`, id))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		alias, err := getInboxItem(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := scan(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM capture_work_messages
			WHERE capture_key=? AND legacy_task_aliases<>'[]'
			AND EXISTS(SELECT 1 FROM json_each(legacy_task_aliases) a WHERE json_extract(a.value,'$.id')=?)`, alias.CaptureKey, id)); err != nil {
			return err
		}
		detail.Item = alias
		return nil
	})
	return detail, err
}

func enqueueInboxItemTx(ctx context.Context, tx *sql.Tx, item CaptureInboxItem, now string) (CaptureInboxItem, error) {
	return insertInboxItemTx(ctx, tx, item, "pending", 0, now, false)
}

func initialCapturePhases(item CaptureInboxItem, status string) (phase, extractPhase string) {
	phase = status
	if phase == "processing" {
		phase = "claimed"
	}
	extractPhase = "awaiting_capture"
	var payload struct {
		ExtractMode string `json:"extract_mode"`
	}
	if json.Unmarshal([]byte(item.PayloadJSON), &payload) == nil && item.Kind == "capture_trace" && (payload.ExtractMode == "" || payload.ExtractMode == "default") {
		extractPhase = "not_required"
	}
	return
}

func insertNewCaptureTx(ctx context.Context, tx *sql.Tx, r CaptureReceipt, item CaptureInboxItem, status string, attempts int, now string) (CaptureReceipt, CaptureInboxItem, error) {
	capturePhase, extractPhase := initialCapturePhases(item, status)
	r.Status, r.EntryID, r.UpdatedAt = "pending", "", now
	item.Status, item.Attempts, item.CreatedAt, item.UpdatedAt = status, attempts, defaultText(item.CreatedAt, now), now
	err := execSQL(ctx, tx, `INSERT INTO conversation (`+inboxColumns+`,
	 user_id,payload_sha256,baseline_count,receipt_status,receipt_updated_at,
	 capture_phase,capture_phase_at,extract_work_phase,extract_work_phase_at)
	 VALUES(?,?,?,?,?,?,?,?,?,?,'','',?,?,?,?,?,?,'pending',?,?,?,?,?)`,
		item.ID, item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.CaptureKey,
		item.Kind, item.PayloadJSON, item.Status, item.Attempts, item.CreatedAt, item.UpdatedAt, r.UserID, r.PayloadSHA256,
		r.BaselineCount, now, capturePhase, now, extractPhase, now)
	return r, item, insertError(err)
}

func insertInboxItemTx(ctx context.Context, tx *sql.Tx, item CaptureInboxItem, status string, attempts int, now string, mustInsert bool) (CaptureInboxItem, error) {
	phase, extractPhase := initialCapturePhases(item, status)
	var res sql.Result
	var err error
	if item.CaptureKey != "" {
		res, err = tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET
			id=?,project_id=?,agent_id=?,payload_json=?,status=?,attempts=?,created_at=?,updated_at=?,
			capture_phase=CASE WHEN receipt_status='saved' THEN capture_phase ELSE ? END,
			capture_phase_at=CASE WHEN receipt_status='saved' THEN capture_phase_at ELSE ? END,
			extract_work_phase=?,extract_work_phase_at=?
			WHERE capture_messages.record_kind='message' AND capture_key=? AND capture_key<>'' AND id=''`, item.ID, item.ProjectID, item.AgentID, item.PayloadJSON, status, attempts,
			defaultText(item.CreatedAt, now), now, phase, now, extractPhase, now, item.CaptureKey)
		if err != nil {
			return CaptureInboxItem{}, insertError(err)
		}
	}
	var updated int64
	if res != nil {
		updated, err = res.RowsAffected()
		if err != nil {
			return CaptureInboxItem{}, err
		}
	}
	if updated == 0 {
		res, err = tx.ExecContext(ctx, `INSERT INTO conversation (`+inboxColumns+`,
			capture_phase,capture_phase_at,extract_work_phase,extract_work_phase_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,'','',?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			item.ID, item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.CaptureKey,
			item.Kind, item.PayloadJSON, status, attempts, defaultText(item.CreatedAt, now), now, phase, now, extractPhase, now)
		if err != nil {
			return CaptureInboxItem{}, err
		}
	}
	if mustInsert {
		n, err := res.RowsAffected()
		if err != nil {
			return CaptureInboxItem{}, err
		}
		if n == 0 {
			return CaptureInboxItem{}, fmt.Errorf("capture inbox task ID already in use: %w", ErrConflict)
		}
	}
	queued, err := getInboxItem(ctx, tx, item.ID)
	if err != nil {
		return CaptureInboxItem{}, err
	}
	if queued.ProjectID != item.ProjectID || queued.DatasetID != item.DatasetID || queued.AgentID != item.AgentID ||
		queued.SessionID != item.SessionID || queued.MessageID != item.MessageID || queued.CaptureKey != item.CaptureKey ||
		queued.Kind != item.Kind || queued.PayloadJSON != item.PayloadJSON {
		return CaptureInboxItem{}, fmt.Errorf("capture inbox payload changed: %w", ErrConflict)
	}
	return queued, nil
}

func (s *Store) EnqueueInboxItem(ctx context.Context, item CaptureInboxItem) (CaptureInboxItem, error) {
	if err := requireIDs(item.ProjectID, item.DatasetID, item.AgentID, item.SessionID, item.MessageID, item.Kind); err != nil {
		return CaptureInboxItem{}, err
	}
	if !json.Valid([]byte(item.PayloadJSON)) {
		return CaptureInboxItem{}, fmt.Errorf("invalid capture inbox JSON: %w", ErrInvalidArgument)
	}
	if item.ID == "" {
		item.ID = rand.Text()
	}
	var queued CaptureInboxItem
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		queued, err = enqueueInboxItemTx(ctx, tx, item, NowUTCMicro())
		return err
	})
	if err != nil {
		return CaptureInboxItem{}, err
	}
	return queued, nil
}

func (s *Store) ClaimNextInboxItem(ctx context.Context) (CaptureInboxItem, error) {
	return s.ClaimNextInboxItemExcludingDatasets(ctx, nil)
}

func (s *Store) ClaimNextInboxItemExcludingDatasets(ctx context.Context, excludedDatasets []string) (CaptureInboxItem, error) {
	var item CaptureInboxItem
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		args := make([]any, 0, len(excludedDatasets)+1)
		args = append(args, now)
		excludeClause := ""
		if len(excludedDatasets) > 0 {
			placeholders := make([]string, len(excludedDatasets))
			for i, ds := range excludedDatasets {
				placeholders[i] = "?"
				args = append(args, CatalogIdentityKey(ds))
			}
			excludeClause = " AND memlane_catalog_identity(dataset_id) NOT IN (" + strings.Join(placeholders, ",") + ")"
		}
		var err error
		item, err = scanInboxItem(tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages SET status='processing',attempts=attempts+1,updated_at=?,
			capture_phase=CASE WHEN capture_phase='saved' OR kind='capture_trace' AND capture_phase='failed' THEN capture_phase ELSE 'claimed' END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE strftime('%Y-%m-%dT%H:%M:%f000+00:00','now') END
			WHERE capture_messages.record_kind='message' AND id=(
				SELECT ci.id FROM capture_work_messages ci
				WHERE ci.status='pending' AND ci.archive_state<>'deleted'`+excludeClause+`
				  AND (ci.extract_target<>'message' OR NOT (ci.`+transientSessionRetry+`)
				    OR ci.extract_ready_at<=strftime('%Y-%m-%dT%H:%M:%f000+00:00','now'))
				  AND EXISTS (
				      SELECT 1 FROM registered_projects p
				      WHERE p.id=ci.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id)
				  )
				ORDER BY ci.created_at,ci.message_row_id LIMIT 1
			)
			RETURNING `+inboxColumns, args...))
		return err
	})
	if err != nil {
		return CaptureInboxItem{}, err
	}
	return item, nil
}

func fastInboxPredicateSQL(allowDeferredQA bool) string {
	validDefaultMode := `json_valid(ci.payload_json)=1 AND json_type(ci.payload_json)='object'
		AND NOT EXISTS (
			SELECT 1 FROM json_each(ci.payload_json)
			WHERE LOWER(key)='extract_mode' AND COALESCE(CAST(value AS TEXT),'') NOT IN ('','default')
		)`
	tracePred := `(ci.kind='capture_trace' AND ` + validDefaultMode + `)`
	if !allowDeferredQA {
		return tracePred
	}
	qaPred := `(ci.kind='capture_qa' AND ci.session_id<>'' AND ` + validDefaultMode + `
		AND NOT EXISTS (
			SELECT 1 FROM json_each(ci.payload_json)
			WHERE (LOWER(key)='engine_user_id' AND COALESCE(CAST(value AS TEXT),'')<>'')
			   OR (LOWER(key)='capture_origin' AND value='` + RememberCaptureOrigin + `')
		))`
	return `(` + tracePred + ` OR ` + qaPred + `)`
}

func (s *Store) claimNextFastInboxWhere(ctx context.Context, allowDeferredQA bool, extraWhere string, extraArgs []any) (CaptureInboxItem, error) {
	var item CaptureInboxItem
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		args := make([]any, 0, len(extraArgs)+1)
		args = append(args, now)
		args = append(args, extraArgs...)
		var err error
		item, err = scanInboxItem(tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages SET status='processing',attempts=attempts+1,updated_at=?,
			capture_phase=CASE WHEN capture_phase='saved' OR kind='capture_trace' AND capture_phase='failed' THEN capture_phase ELSE 'claimed' END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE strftime('%Y-%m-%dT%H:%M:%f000+00:00','now') END
			WHERE capture_messages.record_kind='message' AND id=(
				SELECT ci.id FROM capture_work_messages ci
				WHERE ci.status='pending' AND ci.archive_state<>'deleted'`+extraWhere+`
				  AND NOT (ci.extract_target='message' AND ci.`+transientSessionRetry+`)
				  AND `+fastInboxPredicateSQL(allowDeferredQA)+`
				  AND EXISTS (
				      SELECT 1 FROM registered_projects p
				      WHERE p.id=ci.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id)
				  )
				ORDER BY ci.created_at,ci.message_row_id LIMIT 1
			)
			RETURNING `+inboxColumns, args...))
		return err
	})
	if err != nil {
		return CaptureInboxItem{}, err
	}
	return item, nil
}

func (s *Store) ClaimNextFastInboxItemInDatasets(ctx context.Context, datasets []string, allowDeferredQA bool) (CaptureInboxItem, error) {
	if len(datasets) == 0 {
		return CaptureInboxItem{}, ErrNotFound
	}
	placeholders := make([]string, len(datasets))
	args := make([]any, len(datasets))
	for i, ds := range datasets {
		placeholders[i] = "?"
		args[i] = CatalogIdentityKey(ds)
	}
	return s.claimNextFastInboxWhere(ctx, allowDeferredQA, ` AND memlane_catalog_identity(ci.dataset_id) IN (`+strings.Join(placeholders, ",")+`)`, args)
}

func (s *Store) ClaimNextFastInboxItemExcludingDatasets(ctx context.Context, excludedDatasets []string, allowDeferredQA bool) (CaptureInboxItem, error) {
	if len(excludedDatasets) == 0 {
		return s.claimNextFastInboxWhere(ctx, allowDeferredQA, "", nil)
	}
	placeholders := make([]string, len(excludedDatasets))
	args := make([]any, len(excludedDatasets))
	for i, ds := range excludedDatasets {
		placeholders[i] = "?"
		args[i] = CatalogIdentityKey(ds)
	}
	return s.claimNextFastInboxWhere(ctx, allowDeferredQA, ` AND memlane_catalog_identity(ci.dataset_id) NOT IN (`+strings.Join(placeholders, ",")+`)`, args)
}

func (s *Store) ClaimPendingSessionQAItems(ctx context.Context, head CaptureInboxItem, limit int) ([]CaptureInboxItem, error) {
	datasetID := strings.TrimSpace(head.DatasetID)
	sessionID := strings.TrimSpace(head.SessionID)
	if datasetID == "" || sessionID == "" || limit <= 0 {
		return nil, nil
	}
	var items []CaptureInboxItem
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var pinnedBatch string
		if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+retryableMessageExtraction+` THEN extract_batch_id ELSE '' END
			FROM capture_work_messages WHERE id=?`, head.ID).Scan(&pinnedBatch); err != nil {
			return rowError(err)
		}
		ids, err := queryList(ctx, tx, func(row scanner) (string, error) {
			var id string
			err := row.Scan(&id)
			return id, err
		}, `SELECT ci.id FROM capture_work_messages ci
			WHERE ci.status='pending' AND ci.archive_state<>'deleted' AND ci.dataset_id=? AND ci.session_id=? AND ci.kind='capture_qa' AND ci.project_id=?
			  AND ((?<>'' AND ci.extract_batch_id=?) OR (?='' AND NOT (`+retryableMessageExtraction+`)))
			  AND EXISTS (
			      SELECT 1 FROM registered_projects p
			      WHERE p.id=ci.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id)
			  )
			ORDER BY ci.created_at,ci.message_row_id LIMIT ?`, datasetID, sessionID, head.ProjectID, pinnedBatch, pinnedBatch, pinnedBatch, limit)
		if err != nil || len(ids) == 0 {
			return err
		}
		now := NowUTCMicro()
		items = make([]CaptureInboxItem, 0, len(ids))
		for _, id := range ids {
			item, err := scanInboxItem(tx.QueryRowContext(ctx,
				`UPDATE conversation AS capture_messages SET status='processing',attempts=attempts+1,updated_at=?,
			capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE 'claimed' END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE strftime('%Y-%m-%dT%H:%M:%f000+00:00','now') END
				 WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='pending' AND archive_state<>'deleted' RETURNING `+inboxColumns, now, id))
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func transitionInboxItemTx(ctx context.Context, tx *sql.Tx, id, from, to, lastError, projectID, now string) (CaptureInboxItem, error) {
	lastErrorAt := ""
	if to == "failed" {
		lastErrorAt = now
	} else {
		lastError = ""
	}
	item, err := scanInboxItem(tx.QueryRowContext(ctx, `UPDATE conversation AS capture_messages
		SET project_id=COALESCE(NULLIF(?,''),project_id),status=?,last_error=?,last_error_at=?,updated_at=?,
		capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' WHEN ?='pending' THEN 'pending' ELSE capture_phase END,
		capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END
		WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status=? AND `+captureWorkAllowed+`
		AND (?<>'pending' OR EXISTS(SELECT 1 FROM registered_projects p
		  WHERE p.id=COALESCE(NULLIF(?,''),capture_messages.project_id)
		    AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(capture_messages.dataset_id)))
		RETURNING `+inboxColumns, projectID, to, lastError, lastErrorAt, now, to, now, id, from, to, projectID))
	if !errors.Is(err, ErrNotFound) {
		return item, err
	}
	if _, err := getInboxItem(ctx, tx, id); err != nil {
		return CaptureInboxItem{}, err
	}
	return CaptureInboxItem{}, fmt.Errorf("capture inbox item is not %s: %w", from, ErrConflict)
}

func (s *Store) transitionInboxItem(ctx context.Context, id, from, to, lastError string) (CaptureInboxItem, error) {
	var item CaptureInboxItem
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		item, err = transitionInboxItemTx(ctx, tx, id, from, to, lastError, "", NowUTCMicro())
		return err
	})
	if err != nil {
		return CaptureInboxItem{}, err
	}
	return item, nil
}

func (s *Store) MarkInboxSucceeded(ctx context.Context, id string) error {
	_, err := s.transitionInboxItem(ctx, id, "processing", "succeeded", "")
	return err
}

func (s *Store) MarkArchiveDeliveryUnconfirmed(ctx context.Context, item CaptureInboxItem) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages
			SET status='unconfirmed',capture_phase='historical_unknown',capture_phase_at=?,
			    last_error='capture_delivery_result_unknown',last_error_at=?,updated_at=?
			WHERE capture_messages.record_kind='message' AND id=? AND status='processing' AND attempts=? AND archive_state='available' AND receipt_status<>'saved'`,
			now, now, now, item.ID, item.Attempts))
	})
}

func (s *Store) MarkInboxFailed(ctx context.Context, id, lastError string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := getInboxItem(ctx, tx, id)
		if err != nil {
			return err
		}
		if existing.Status != "processing" {
			return fmt.Errorf("capture inbox item is not processing: %w", ErrConflict)
		}
		active, err := projectMatchesDatasetTx(ctx, tx, existing.ProjectID, existing.DatasetID)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		nextStatus := "failed"
		if !active {
			nextStatus = "cancelled_project_removed"
		}
		return execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET status=?,last_error=?,last_error_at=?,updated_at=?,
			capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE ? END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END
			WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing'`, nextStatus, lastError, now, now, nextStatus, now, id)
	})
}

func (s *Store) RequeueInboxItem(ctx context.Context, id string) error {
	_, err := s.RequeueInboxItemWithStatus(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// RequeueInboxItemWithStatus reports the task state observed or set by the transaction.
func (s *Store) RequeueInboxItemWithStatus(ctx context.Context, id string) (string, error) {
	return s.requeueInboxItem(ctx, id, false)
}

// RequeueInboxItemAttemptWithStatus releases only the attempt the caller owns.
func (s *Store) RequeueInboxItemAttemptWithStatus(ctx context.Context, item CaptureInboxItem) (string, error) {
	var status string
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := getInboxItem(ctx, tx, item.ID)
		if err != nil {
			return err
		}
		status = existing.Status
		if status != "processing" || existing.Attempts != item.Attempts || existing.AgentID != item.AgentID {
			return ErrConflict
		}
		active, err := projectMatchesDatasetTx(ctx, tx, existing.ProjectID, existing.DatasetID)
		if err != nil {
			return err
		}
		next := "pending"
		if !active {
			next = "cancelled_project_removed"
		}
		now := NowUTCMicro()
		if err := requireCaptureAttemptAffected(tx.ExecContext(ctx, `UPDATE conversation AS capture_messages SET status=?,updated_at=?,
			capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE ? END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END
			WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=?
			AND agent_id=? AND archive_state<>'deleted' AND extract_request_started_at=''`,
			next, now, next, now, item.ID, item.Attempts, item.AgentID)); err != nil {
			return err
		}
		status = next
		return nil
	})
	return status, err
}

func (s *Store) DeferToolGraphBlockedInboxItem(ctx context.Context, id string) error {
	_, err := s.requeueInboxItem(ctx, id, true)
	return err
}

func (s *Store) requeueInboxItem(ctx context.Context, id string, restoreAttempt bool) (string, error) {
	var status string
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := getInboxItem(ctx, tx, id)
		if err != nil {
			return err
		}
		status = existing.Status
		if status != "processing" {
			return nil
		}
		active, err := projectMatchesDatasetTx(ctx, tx, existing.ProjectID, existing.DatasetID)
		if err != nil {
			return err
		}
		status = "pending"
		if !active {
			status = "cancelled_project_removed"
		}
		return execSQL(ctx, tx,
			`UPDATE conversation AS capture_messages SET status=?,updated_at=?,attempts=MAX(attempts-?,0),
			capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE ? END,
			capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END WHERE capture_messages.record_kind='message' AND id=? AND id<>'' AND status='processing'`,
			status, NowUTCMicro(), boolToInt(restoreAttempt), status, NowUTCMicro(), id)
	})
	if err != nil {
		return "", err
	}
	return status, nil
}

const retryableMessageExtraction = `extract_target='message' AND extract_batch_id<>'' AND (extract_attempt_id<>'' OR ` + transientSessionRetry + `)
 AND extract_result_unknown=0 AND extract_work_phase IN ('failed','queued')`

func (s *Store) RetryInboxItem(ctx context.Context, id string) (out CaptureInboxItem, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		var err error
		out, err = transitionInboxItemTx(ctx, tx, id, "failed", "pending", "", "", now)
		if err != nil {
			return err
		}
		var batchID, attemptID string
		err = tx.QueryRowContext(ctx, `SELECT extract_batch_id,extract_attempt_id FROM capture_work_messages
			WHERE id=? AND `+retryableMessageExtraction, id).Scan(&batchID, &attemptID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// An immediate extraction can have several inbox members and saved trace
		// evidence. Stamp the single explicit action and requeue its failed inbox
		// members together so a running worker cannot claim a partial retry.
		return execSQL(ctx, tx, `UPDATE conversation AS m SET extract_trigger_reason='retry',extract_queued_at=?,
			status=CASE WHEN status='failed' AND id<>'' THEN 'pending' ELSE status END,
			last_error='',last_error_at='',updated_at=?
			WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND `+retryableMessageExtraction+`
			AND `+projectDatasetMatchSQL, now, now, batchID, attemptID, out.ProjectID, out.DatasetID)
	})
	return out, err
}

func (s *Store) ListInboxItems(ctx context.Context, projectID, status string, limit int) ([]CaptureInboxItem, error) {
	query := `SELECT ` + inboxColumns + ` FROM capture_work_messages WHERE id<>''`
	var args []any
	if projectID != "" {
		query += " AND project_id=?"
		args = append(args, projectID)
	}
	if status != "" {
		query += " AND status=?"
		args = append(args, status)
	}
	args = append(args, pageLimit(limit))
	return queryList(ctx, s.db, scanInboxItem, query+" ORDER BY created_at DESC,id LIMIT ?", args...)
}

func (s *Store) PruneSucceededInboxPayloads(ctx context.Context, olderThan string) (int64, error) {
	var pruned int64
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		query := `UPDATE conversation SET payload_json='{}',updated_at=?
		 WHERE record_kind='message' AND status='succeeded' AND archive_state<>'available'
		 AND extract_result_unknown=0 AND payload_json<>'{}'
		 AND (kind<>'capture_trace' OR receipt_status='saved' OR COALESCE(entry_id,'')<>'')`
		args := []any{now}
		if strings.TrimSpace(olderThan) != "" {
			query += " AND updated_at<?"
			args = append(args, olderThan)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		pruned, err = res.RowsAffected()
		return err
	})
	return pruned, err
}
