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

func (s *Store) IsProjectToolGraphEnabled(ctx context.Context, project string) (bool, error) {
	return unifiedProjectToolGraphEnabled(ctx, s.Reader(), project)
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
		} else if err := requireAffected(tx.ExecContext(ctx, `UPDATE projects SET tool_graph_json=?,updated_at=?
			WHERE kind='project' AND id=? AND status='active'`, string(raw), stamp, project)); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE messages SET delivery_purpose='archive_only',extract_phase='not_required',
			capture_phase=CASE WHEN capture_phase='pending' THEN 'saved' ELSE capture_phase END,updated_at=?
			WHERE kind='capture_trace' AND delivery_purpose='tool_evidence' AND archive_state='available'
			AND capture_phase IN ('pending','saved') AND extract_result_unknown=0
			AND extract_phase IN ('awaiting_capture','queued','debouncing','retry_backoff','not_required')
			AND EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=messages.dataset_id AND p.id=messages.project_id AND (?='' OR p.id=?)
				AND NOT coalesce(json_extract(p.tool_graph_json,'$.enabled'),
					(SELECT json_extract(payload_json,'$.tool_graph.enabled') FROM ops_records WHERE `+unifiedDefaults+`),0))`, stamp, project, project)
	})
}

func (s *Store) ArchivedToolGraphEntryIDs(ctx context.Context, project, dataset string, sessions []string) ([]string, error) {
	return archivedUnifiedToolGraphEntryIDs(ctx, s.Reader(), project, dataset, sessions)
}

func archivedUnifiedToolGraphEntryIDs(ctx context.Context, db sqlReader, project, dataset string, sessions []string) ([]string, error) {
	scope, err := json.Marshal(sessions)
	if err != nil {
		return nil, err
	}
	return readStringGatewayRows(ctx, db, `SELECT DISTINCT entry_id FROM messages WHERE project_id=? AND dataset_id=?
		AND session_id IN (SELECT value FROM json_each(?)) AND kind='capture_trace' AND delivery_purpose='archive_only'
		AND entry_id<>'' ORDER BY entry_id`, project, dataset, string(scope))
}

func (s *Store) CheckQueuedToolGraphScope(ctx context.Context, project, dataset, attempt string, sessions, excluded []string) error {
	return transact(ctx, s.Reader(), &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		on, err := unifiedProjectToolGraphEnabled(ctx, tx, project)
		if err != nil {
			return err
		}
		if !on {
			return ErrToolGraphScopeRevoked
		}
		if attempt != "" {
			var archived bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE project_id=? AND dataset_id=?
				AND extract_attempt_id=? AND delivery_purpose='archive_only')`, project, dataset, attempt).Scan(&archived); err != nil {
				return err
			}
			if archived {
				return ErrToolGraphScopeRevoked
			}
		}
		current, err := archivedUnifiedToolGraphEntryIDs(ctx, tx, project, dataset, sessions)
		if err != nil {
			return err
		}
		if !slices.Equal(current, excluded) {
			return ErrToolGraphScopeRevoked
		}
		return nil
	})
}

func (s *Store) InboxToolGraphExtractionAllowed(ctx context.Context, item CaptureInboxItem) (bool, error) {
	return s.IsProjectToolGraphEnabled(ctx, item.ProjectID)
}

func (s *Store) ArchiveDisabledClaimedTrace(ctx context.Context, item CaptureInboxItem) (bool, error) {
	if item.Kind != "capture_trace" {
		return false, nil
	}
	var archived bool
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		enabled, err := unifiedProjectToolGraphEnabled(ctx, tx, item.ProjectID)
		if err != nil || enabled {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE messages SET capture_phase='saved',extract_phase='not_required',
			delivery_purpose='archive_only',updated_at=? WHERE task_id=? AND kind='capture_trace' AND archive_state='available'
			AND capture_phase IN ('claimed','saved') AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`,
			NowUTCMicro(), item.ID, item.Attempts)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		archived = n == 1
		return err
	})
	return archived, err
}

func (s *Store) AuthorizeOrArchiveClaimedCapture(ctx context.Context, item CaptureInboxItem) (bool, error) {
	archived, err := s.ArchiveDisabledClaimedTrace(ctx, item)
	if err != nil || archived {
		return archived, err
	}
	current, err := s.GetInboxItem(ctx, item.ID)
	if err != nil {
		return false, err
	}
	if current.Attempts != item.Attempts || current.Status != "processing" {
		return false, ErrConflict
	}
	return false, nil
}

func (s *Store) SkipInboxToolGraphExtraction(ctx context.Context, item CaptureInboxItem) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='not_required',updated_at=? WHERE task_id=?
			AND capture_phase='saved' AND extract_result_unknown=0 AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`,
			NowUTCMicro(), item.ID, item.Attempts))
	})
}
