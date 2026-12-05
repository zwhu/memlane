package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

var ErrToolGraphExtractionSkipped = errors.New("queued tool graph extraction skipped")
var ErrToolGraphScopeRevoked = errors.New("tool graph disabled before engine start")
var ErrCaptureSessionScopeConflict = errors.New("engine_session_scope_requires_review")

type ToolGraphConfig struct {
	Enabled   *bool  `json:"enabled"`
	ChangedAt string `json:"changed_at,omitempty"`
}

func ParseToolGraphConfig(raw string) ToolGraphConfig {
	var settings ToolGraphConfig
	if json.Unmarshal([]byte(raw), &settings) != nil {
		return ToolGraphConfig{}
	}
	return settings
}

func ParseToolGraphEnabled(raw string) *bool {
	return ParseToolGraphConfig(raw).Enabled
}

func ToolGraphEffective(defaultsJSON, projectJSON string) bool {
	if override := ParseToolGraphEnabled(projectJSON); override != nil {
		return *override
	}
	enabled := ParseToolGraphEnabled(defaultsJSON)
	return enabled != nil && *enabled
}

func projectToolGraphEnabledTx(ctx context.Context, tx *sql.Tx, projectID string) (bool, error) {
	var defaultsJSON, projectJSON string
	err := tx.QueryRowContext(ctx, `SELECT d.tool_graph_json,p.tool_graph_json FROM registered_projects p
	 JOIN defaults d ON d.singleton=1 WHERE p.id=?`, projectID).Scan(&defaultsJSON, &projectJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && ToolGraphEffective(defaultsJSON, projectJSON), err
}

func (s *Store) IsProjectToolGraphEnabled(ctx context.Context, projectID string) (enabled bool, err error) {
	err = s.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		enabled, err = projectToolGraphEnabledTx(ctx, tx, projectID)
		return err
	})
	return
}

func (s *Store) UpdateToolGraphSettings(ctx context.Context, projectID string, enabled *bool, changedAt string) error {
	if projectID == "" && enabled == nil {
		return ErrInvalidArgument
	}
	raw, err := json.Marshal(ToolGraphConfig{Enabled: enabled, ChangedAt: changedAt})
	if err != nil {
		return err
	}
	now := NowUTCMicro()
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		var defaultsJSON string
		if err := tx.QueryRowContext(ctx, `SELECT tool_graph_json FROM defaults WHERE singleton=1`).Scan(&defaultsJSON); err != nil {
			return rowError(err)
		}
		if projectID == "" {
			return updateGlobalToolGraphTx(ctx, tx, defaultsJSON, string(raw), *enabled, now)
		}
		var projectJSON string
		if err := tx.QueryRowContext(ctx, `SELECT tool_graph_json FROM registered_projects WHERE id=?`, projectID).Scan(&projectJSON); err != nil {
			return rowError(err)
		}
		wasEnabled := ToolGraphEffective(defaultsJSON, projectJSON)
		if !equalToolGraphOverrides(ParseToolGraphEnabled(projectJSON), enabled) {
			projectJSON = string(raw)
			if err := execSQL(ctx, tx, `UPDATE registry SET tool_graph_json=? WHERE record_kind='project' AND id=?`, projectJSON, projectID); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `UPDATE registry SET revision=revision+1 WHERE record_kind='global' AND defaults_present=1`); err != nil {
				return err
			}
		}
		if !wasEnabled || !ToolGraphEffective(defaultsJSON, projectJSON) {
			return downgradePendingToolEvidenceTx(ctx, tx, projectID, now)
		}
		return nil
	})
}

func equalToolGraphOverrides(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func updateGlobalToolGraphTx(ctx context.Context, tx *sql.Tx, defaultsJSON, raw string, enabled bool, now string) error {
	wasEnabled := ToolGraphEffective(defaultsJSON, "")
	if wasEnabled != enabled {
		if err := execSQL(ctx, tx, `UPDATE registry SET tool_graph_json=?,revision=revision+1
		 WHERE record_kind='global' AND defaults_present=1`, raw); err != nil {
			return err
		}
	}
	if enabled && wasEnabled {
		return nil
	}
	// An older store may already have been disabled without archiving its queue.
	// Sweep projects that were disabled before enabling them as well.
	type projectSetting struct{ id, config string }
	projects, err := queryList(ctx, tx, func(row scanner) (projectSetting, error) {
		var p projectSetting
		err := row.Scan(&p.id, &p.config)
		return p, err
	}, `SELECT id,tool_graph_json FROM registered_projects`)
	if err != nil {
		return err
	}
	for _, p := range projects {
		if !ToolGraphEffective("", p.config) {
			if err := downgradePendingToolEvidenceTx(ctx, tx, p.id, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// Keep the delivery receipt and payload while detaching work from its extraction attempt.
const resetExtractionWork = `extract_work_phase='not_required',extract_work_phase_at=?,
 extract_target='',extract_batch_id='',extract_attempt_id='',extract_ready_at='',extract_first_queued_at='',
 extract_claimed_at='',extract_error='',extract_error_at='',extract_failed_phase=''`

const archiveToolEvidence = `delivery_purpose=CASE WHEN delivery_purpose='tool_evidence' THEN 'archive_only' ELSE delivery_purpose END`

const archiveToolGraphTrace = `delivery_purpose=CASE WHEN kind='capture_trace' THEN 'archive_only' ELSE delivery_purpose END`

const storedCaptureExtractMode = `CASE WHEN json_valid(payload_json)
 THEN LOWER(COALESCE(json_extract(payload_json,'$.extract_mode'),'')) END`

const savedTrace = `(receipt_status='saved' OR (delivery_purpose='' AND capture_phase='saved' AND COALESCE(entry_id,'')<>''))`

const archiveUnsavedTrace = `
 archived_at=CASE WHEN kind='capture_trace' AND NOT ` + savedTrace + ` AND archive_state=''
   THEN COALESCE(NULLIF(archived_at,''),?) ELSE archived_at END,
 event_at=CASE WHEN kind='capture_trace' AND NOT ` + savedTrace + ` AND archive_state=''
   THEN COALESCE(NULLIF(event_at,''),NULLIF(created_at,''),?) ELSE event_at END,
 archive_state=CASE WHEN kind='capture_trace' AND NOT ` + savedTrace + ` AND archive_state='' THEN 'available' ELSE archive_state END,
 capture_phase_at=CASE WHEN kind='capture_trace' AND NOT ` + savedTrace + ` THEN ? ELSE capture_phase_at END`

const archiveHistoricalTracePhase = `capture_phase=CASE WHEN kind='capture_trace' AND NOT ` + savedTrace + ` THEN 'historical_unknown' ELSE capture_phase END`

// Preserve the claim evidence until the worker reaches the dispatch boundary.
const pristineTraceClaim = `attempts=1 AND capture_phase IN ('claimed','pending') AND receipt_status<>'saved'
	AND COALESCE(entry_id,'')='' AND extract_result_unknown=0 AND extract_attempts=0
	AND last_error='' AND extract_work_phase IN ('not_required','awaiting_capture','queued')`

func downgradePendingToolEvidenceTx(ctx context.Context, tx *sql.Tx, projectID, now string) error {
	const eligible = `record_kind='message' AND project_id=? AND archive_state<>'deleted'
	 AND extract_work_phase<>'succeeded' AND extract_result_unknown=0
	 AND ((kind='capture_trace' AND (delivery_purpose='tool_evidence' OR (delivery_purpose='' AND
	   ((` + storedCaptureExtractMode + `)='tool_graph' OR
	    ((` + storedCaptureExtractMode + `) IN ('','default') AND (archive_state<>'' OR ` + savedTrace + `)
	      AND COALESCE(CASE WHEN json_valid(payload_json) THEN json_extract(payload_json,'$.capture_origin') END,'')<>'mcp_remember')))))
	   OR (kind='document' AND (` + storedCaptureExtractMode + `)='tool_graph')
	   OR (kind='capture_trace' AND status='succeeded' AND delivery_purpose='archive_only'
	     AND archive_state='' AND receipt_status<>'saved' AND payload_json<>'' AND payload_json<>'{}'))`
	// Keep active members attached for their in-flight receipts. A claimed member
	// that has not started its request is detached at the dispatch boundary.
	if err := execSQL(ctx, tx, `UPDATE conversation SET delivery_purpose='archive_only'
	 WHERE `+eligible+` AND extract_work_phase IN `+extractionActive, projectID); err != nil {
		return err
	}
	return execSQL(ctx, tx, `UPDATE conversation SET delivery_purpose='archive_only',
	 status=CASE WHEN kind='capture_trace' AND status IN ('pending','failed') THEN 'succeeded' ELSE status END,
	 last_error=CASE WHEN kind='capture_trace' AND status IN ('pending','failed') THEN '' ELSE last_error END,
	 last_error_at=CASE WHEN kind='capture_trace' AND status IN ('pending','failed') THEN '' ELSE last_error_at END,
	 updated_at=CASE WHEN kind='capture_trace' AND status IN ('pending','failed') THEN ? ELSE updated_at END,
	 `+archiveUnsavedTrace+`,
	 capture_phase=CASE WHEN kind='capture_trace' AND NOT `+savedTrace+` AND
	   NOT (status='processing' AND `+pristineTraceClaim+`) THEN 'historical_unknown' ELSE capture_phase END,
	 `+resetExtractionWork+` WHERE `+eligible+` AND extract_work_phase NOT IN `+extractionActive,
		now, now, now, now, now, projectID)
}

const claimedInboxRow = `record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=?`

func (s *Store) InboxToolGraphExtractionAllowed(ctx context.Context, item CaptureInboxItem) (allowed bool, err error) {
	err = s.readTx(ctx, func(tx *sql.Tx) error {
		var revoked bool
		if err := tx.QueryRowContext(ctx, `SELECT delivery_purpose='archive_only' FROM conversation WHERE `+claimedInboxRow,
			item.ID, item.Attempts).Scan(&revoked); err != nil {
			return rowError(err)
		}
		if revoked {
			return nil
		}
		allowed, err = projectToolGraphEnabledTx(ctx, tx, item.ProjectID)
		return err
	})
	return
}

// AuthorizeOrArchiveClaimedCapture makes the archive and owner decisions against
// the same policy and row state.
func (s *Store) AuthorizeOrArchiveClaimedCapture(ctx context.Context, item CaptureInboxItem) (archived bool, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		if item.Kind == "capture_trace" {
			archived, err = archiveDisabledClaimedTraceTx(ctx, tx, item)
			if err != nil || archived {
				return err
			}
		}
		return chooseCaptureSessionOwner(ctx, tx, item)
	})
	return archived && err == nil, err
}

// ArchiveDisabledClaimedTrace applies the same dispatch-boundary decision to
// legacy tool-graph jobs that cannot proceed to Native ingestion.
func (s *Store) ArchiveDisabledClaimedTrace(ctx context.Context, item CaptureInboxItem) (archived bool, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		archived, txErr = archiveDisabledClaimedTraceTx(ctx, tx, item)
		return txErr
	})
	return archived && err == nil, err
}

func archiveDisabledClaimedTraceTx(ctx context.Context, tx *sql.Tx, item CaptureInboxItem) (bool, error) {
	const trace = claimedInboxRow + ` AND kind='capture_trace' AND archive_state<>'deleted'`
	var purpose, mode string
	var savedOrManual bool
	err := tx.QueryRowContext(ctx, `SELECT delivery_purpose,COALESCE(`+storedCaptureExtractMode+`,''),
	 `+savedTrace+` OR archive_manual_requested_at<>'' FROM conversation WHERE `+trace,
		item.ID, item.Attempts).Scan(&purpose, &mode, &savedOrManual)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || savedOrManual || (mode != "" && mode != "default" && mode != "tool_graph") {
		return false, err
	}
	if purpose != "archive_only" {
		if purpose != "tool_evidence" && mode != "tool_graph" {
			return false, nil
		}
		enabled, err := projectToolGraphEnabledTx(ctx, tx, item.ProjectID)
		if err != nil || enabled {
			return false, err
		}
	}
	// The first pristine claim has not crossed the Native dispatch boundary.
	// Pending plus archive_only records that fact without changing the claim ID.
	now := NowUTCMicro()
	err = requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET delivery_purpose='archive_only',
	 status='succeeded',updated_at=?,last_error='',last_error_at='',
	 `+archiveUnsavedTrace+`,
	 capture_phase=CASE WHEN `+pristineTraceClaim+` THEN 'pending' ELSE 'historical_unknown' END,
	 `+resetExtractionWork+` WHERE `+trace, now, now, now, now, now, item.ID, item.Attempts))
	return err == nil, err
}

// chooseCaptureSessionOwner prevents two host identities from writing to one
// official owner/session pair. Existing receipts take priority, followed by the
// first eligible business row. The row order stays stable across retries.
func chooseCaptureSessionOwner(ctx context.Context, tx *sql.Tx, item CaptureInboxItem) error {
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM capture_messages current
		WHERE current.id=? AND current.status='processing' AND current.attempts=?
		AND current.archive_state<>'deleted'
		AND (current.delivery_purpose='' OR EXISTS (
			SELECT 1 FROM (
				SELECT first.dataset_id, first.agent_id, first.user_id
				FROM capture_messages first
				WHERE first.session_id=current.session_id AND first.kind IN ('capture_qa','capture_trace')
				AND (first.receipt_status='saved' OR first.delivery_purpose IN ('qa','tool_evidence') OR first.archive_manual_requested_at<>'')
				ORDER BY (first.receipt_status='saved') DESC,first.message_row_id LIMIT 1
			) owner WHERE owner.dataset_id=current.dataset_id AND owner.agent_id=current.agent_id AND owner.user_id=current.user_id
		)))`, item.ID, item.Attempts).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrCaptureSessionScopeConflict
	}
	return nil
}

func (s *Store) SkipInboxToolGraphExtraction(ctx context.Context, item CaptureInboxItem) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		var phase string
		var unknown, deleted bool
		if err := tx.QueryRowContext(ctx, `SELECT extract_work_phase,extract_result_unknown<>0,archive_state='deleted'
		 FROM conversation WHERE `+claimedInboxRow, item.ID, item.Attempts).Scan(&phase, &unknown, &deleted); err != nil {
			return rowError(err)
		}
		if deleted || phase == "succeeded" && !unknown {
			return nil
		}
		now := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET delivery_purpose='archive_only',
		 `+archiveUnsavedTrace+`, `+archiveHistoricalTracePhase+`, `+resetExtractionWork+` WHERE `+claimedInboxRow+`
		 AND archive_state<>'deleted' AND extract_result_unknown=0 AND extract_work_phase<>'succeeded'
		 AND extract_work_phase NOT IN `+extractionActive,
			now, now, now, now, item.ID, item.Attempts))
	})
}

func (s *Store) SkipClaimedToolGraphExtraction(ctx context.Context, job SessionFlushJob) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET delivery_purpose='archive_only',
		 `+archiveUnsavedTrace+`, `+archiveHistoricalTracePhase+`, `+resetExtractionWork+` WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=?
		 AND extract_work_phase='claimed' AND extract_result_unknown=0 AND (`+storedCaptureExtractMode+`)='tool_graph'`,
			now, now, now, now, job.ID, job.AttemptID))
	})
}

func (s *Store) ArchivedToolGraphEntryIDs(ctx context.Context, projectID, datasetID string, sessions []string) ([]string, error) {
	return archivedToolGraphEntryIDs(ctx, s.db, projectID, datasetID, sessions)
}

func archivedToolGraphEntryIDs(ctx context.Context, db sqlReader, projectID, datasetID string, sessions []string) ([]string, error) {
	scope, err := json.Marshal(sessions)
	if err != nil {
		return nil, err
	}
	return queryList(ctx, db, func(row scanner) (id string, err error) {
		err = row.Scan(&id)
		return
	}, `SELECT DISTINCT entry_id FROM capture_messages WHERE project_id=? AND dataset_id=?
	 AND session_id IN (SELECT value FROM json_each(?)) AND kind='capture_trace'
	 AND delivery_purpose='archive_only' AND COALESCE(entry_id,'')<>'' ORDER BY entry_id`, projectID, datasetID, string(scope))
}

// CheckQueuedToolGraphScope reads policy, attempt membership and exclusions
// from one snapshot before an automatic batch starts.
func (s *Store) CheckQueuedToolGraphScope(ctx context.Context, projectID, datasetID, attemptID string, sessions, excluded []string) error {
	return s.readTx(ctx, func(tx *sql.Tx) error {
		enabled, err := projectToolGraphEnabledTx(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if !enabled {
			return ErrToolGraphScopeRevoked
		}
		if attemptID != "" {
			var archived bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capture_messages
			 WHERE project_id=? AND dataset_id=? AND extract_attempt_id=? AND delivery_purpose='archive_only')`,
				projectID, datasetID, attemptID).Scan(&archived); err != nil {
				return err
			}
			if archived {
				return ErrToolGraphScopeRevoked
			}
		}
		current, err := archivedToolGraphEntryIDs(ctx, tx, projectID, datasetID, sessions)
		if err != nil {
			return err
		}
		if !slices.Equal(current, excluded) {
			return ErrToolGraphScopeRevoked
		}
		return nil
	})
}
