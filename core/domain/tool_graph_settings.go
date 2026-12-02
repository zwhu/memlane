package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

var ErrToolGraphExtractionSkipped = errors.New("queued tool graph extraction skipped")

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

func downgradePendingToolEvidenceTx(ctx context.Context, tx *sql.Tx, projectID, now string) error {
	const eligible = `record_kind='message' AND project_id=? AND kind='capture_trace' AND archive_state<>'deleted'
	 AND extract_work_phase<>'succeeded' AND extract_result_unknown=0
	 AND (delivery_purpose='tool_evidence' OR (delivery_purpose='' AND (` + storedCaptureExtractMode + `) IN ('','default','tool_graph')))`
	const saved = `(receipt_status='saved' OR (delivery_purpose='' AND capture_phase='saved' AND COALESCE(entry_id,'')<>''))`
	// Keep active members attached for their in-flight receipts. A claimed member
	// that has not started its request is detached at the dispatch boundary.
	if err := execSQL(ctx, tx, `UPDATE conversation SET delivery_purpose='archive_only'
	 WHERE `+eligible+` AND extract_work_phase IN `+extractionActive, projectID); err != nil {
		return err
	}
	return execSQL(ctx, tx, `UPDATE conversation SET delivery_purpose='archive_only',
	 status=CASE WHEN status IN ('pending','failed') THEN 'succeeded' ELSE status END,
	 last_error=CASE WHEN status IN ('pending','failed') THEN '' ELSE last_error END,
	 last_error_at=CASE WHEN status IN ('pending','failed') THEN '' ELSE last_error_at END,
	 capture_phase=CASE WHEN `+saved+` THEN 'saved'
	   WHEN status IN ('pending','failed') THEN 'historical_unknown' ELSE capture_phase END,
	 capture_phase_at=CASE WHEN NOT `+saved+` AND status IN ('pending','failed') THEN ? ELSE capture_phase_at END,
	 updated_at=CASE WHEN status IN ('pending','failed') THEN ? ELSE updated_at END,
	 `+resetExtractionWork+` WHERE `+eligible+` AND extract_work_phase NOT IN `+extractionActive,
		now, now, now, projectID)
}

func (s *Store) SkipInboxToolGraphExtraction(ctx context.Context, item CaptureInboxItem) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `UPDATE conversation SET `+archiveToolGraphTrace+`, `+resetExtractionWork+`
		 WHERE record_kind='message' AND id=? AND id<>'' AND status='processing' AND attempts=?
		 AND extract_result_unknown=0 AND extract_work_phase<>'succeeded' AND extract_work_phase NOT IN `+extractionActive,
			NowUTCMicro(), item.ID, item.Attempts))
	})
}
