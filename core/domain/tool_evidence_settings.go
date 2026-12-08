package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type ToolEvidenceConfig struct {
	Enabled   *bool  `json:"enabled"`
	ChangedAt string `json:"changed_at,omitempty"`
}

func ParseToolEvidenceConfig(raw string) ToolEvidenceConfig {
	var settings ToolEvidenceConfig
	if json.Unmarshal([]byte(raw), &settings) != nil {
		return ToolEvidenceConfig{}
	}
	return settings
}

func ParseToolEvidenceEnabled(raw string) *bool {
	return ParseToolEvidenceConfig(raw).Enabled
}

func ToolEvidenceEffective(defaultsJSON, projectJSON string) bool {
	if override := ParseToolEvidenceEnabled(projectJSON); override != nil {
		return *override
	}
	enabled := ParseToolEvidenceEnabled(defaultsJSON)
	return enabled == nil || *enabled
}

func unifiedProjectToolEvidenceEnabled(ctx context.Context, db sqlReader, project string) (bool, error) {
	var global, local string
	err := db.QueryRowContext(ctx, `SELECT coalesce((SELECT json_extract(payload_json,'$.tool_evidence') FROM ops_records WHERE `+
		unifiedDefaults+`),'{}'),tool_evidence_json FROM projects WHERE kind='project' AND status='active' AND id=?`, project).
		Scan(&global, &local)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ToolEvidenceEffective(global, local), err
}

func (s *Store) UpdateToolEvidenceSettings(ctx context.Context, project string, enabled *bool, changedAt string) error {
	if project == "" && enabled == nil {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		raw, err := json.Marshal(ToolEvidenceConfig{Enabled: enabled, ChangedAt: defaultText(changedAt, stamp)})
		if err != nil {
			return err
		}
		if err := advanceUnifiedRevision(ctx, tx, stamp); err != nil {
			return err
		}
		if project == "" {
			if err := execSQL(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.tool_evidence',json(?)) WHERE `+unifiedDefaults, string(raw)); err != nil {
				return err
			}
		} else if err := execRequired(ctx, tx, `UPDATE projects SET tool_evidence_json=?,updated_at=?
			WHERE kind='project' AND id=? AND status='active'`, string(raw), stamp, project); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE messages SET delivery_purpose='archive_only',extract_phase='not_required',
			capture_phase=CASE WHEN capture_phase='pending' THEN 'saved' ELSE capture_phase END,updated_at=?
			WHERE kind='capture_trace' AND delivery_purpose='tool_evidence' AND archive_state='available'
			AND capture_phase IN ('pending','saved') AND extract_result_unknown=0
			AND extract_phase IN ('awaiting_capture','queued','debouncing','retry_backoff','not_required','reviewed_empty','succeeded')
			AND EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=messages.dataset_id AND p.id=messages.project_id AND (?='' OR p.id=?)
				AND NOT coalesce(json_extract(p.tool_evidence_json,'$.enabled'),
					(SELECT json_extract(payload_json,'$.tool_evidence.enabled') FROM ops_records WHERE `+unifiedDefaults+`),1))`, stamp, project, project)
	})
}
