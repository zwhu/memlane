package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

var ErrToolGraphScopeRevoked = errors.New("tool graph disabled before engine start")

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
	return enabled == nil || *enabled
}

func unifiedProjectToolGraphEnabled(ctx context.Context, db sqlReader, project string) (bool, error) {
	var global, local string
	err := db.QueryRowContext(ctx, `SELECT coalesce((SELECT json_extract(payload_json,'$.tool_graph') FROM ops_records WHERE `+
		unifiedDefaults+`),'{}'),tool_graph_json FROM projects WHERE kind='project' AND status='active' AND id=?`, project).
		Scan(&global, &local)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ToolGraphEffective(global, local), err
}

func (s *Store) UpdateToolGraphSettings(ctx context.Context, project string, enabled *bool, changedAt string) error {
	if project == "" && enabled == nil {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		raw, err := json.Marshal(ToolGraphConfig{Enabled: enabled, ChangedAt: defaultText(changedAt, stamp)})
		if err != nil {
			return err
		}
		if err := advanceUnifiedRevision(ctx, tx, stamp); err != nil {
			return err
		}
		if project == "" {
			if err := execSQL(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.tool_graph',json(?)) WHERE `+unifiedDefaults, string(raw)); err != nil {
				return err
			}
		} else if err := execRequired(ctx, tx, `UPDATE projects SET tool_graph_json=?,updated_at=?
			WHERE kind='project' AND id=? AND status='active'`, string(raw), stamp, project); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE messages SET delivery_purpose='archive_only',extract_phase='not_required',
			capture_phase=CASE WHEN capture_phase='pending' THEN 'saved' ELSE capture_phase END,updated_at=?
			WHERE kind='capture_trace' AND delivery_purpose='tool_evidence' AND archive_state='available'
			AND capture_phase IN ('pending','saved') AND extract_result_unknown=0
			AND (extract_phase IN ('awaiting_capture','queued','debouncing','retry_backoff','not_required','reviewed_empty')
				OR extract_phase='succeeded' AND coalesce(json_extract(meta_json,'$.extract_mode'),json_extract(payload_json,'$.extract_mode'),'')<>'tool_graph')
			AND EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=messages.dataset_id AND p.id=messages.project_id AND (?='' OR p.id=?)
				AND NOT coalesce(json_extract(p.tool_graph_json,'$.enabled'),
					(SELECT json_extract(payload_json,'$.tool_graph.enabled') FROM ops_records WHERE `+unifiedDefaults+`),1))`, stamp, project, project)
	})
}
