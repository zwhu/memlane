package domain

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
)

type DiscoveredWorkspace struct {
	WorkspacePath   string `json:"workspace_path"`
	Name            string `json:"name"`
	Status          string `json:"status"`
	AgentID         string `json:"agent_id,omitempty"`
	AgentKind       string `json:"agent_kind,omitempty"`
	LastSource      string `json:"last_source,omitempty"`
	LastSessionID   string `json:"last_session_id,omitempty"`
	LinkedProjectID string `json:"linked_project_id,omitempty"`
	SeenCount       int    `json:"seen_count"`
	FirstSeenAt     string `json:"first_seen_at,omitempty"`
	LastSeenAt      string `json:"last_seen_at,omitempty"`
}

type DiscoveredWorkspaceInput struct {
	WorkspacePath string
	Name          string
	AgentID       string
	AgentKind     string
	Source        string
	SessionID     string
}

func workspacePaths(path string) []string {
	if !filepath.IsAbs(path) {
		return nil
	}
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && filepath.IsAbs(resolved) {
		if resolved = filepath.Clean(resolved); resolved != clean {
			return []string{clean, resolved}
		}
	}
	return []string{clean}
}

func canonicalAliasRoots(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	roots := make([]string, 0, len(paths))
	for _, path := range paths {
		for _, root := range workspacePaths(strings.TrimSpace(path)) {
			if !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	return roots
}

func workspaceCoveredByRoots(candidate string, roots []string) bool {
	for _, path := range workspacePaths(candidate) {
		for _, root := range roots {
			if pathEqualOrDescendant(path, root) {
				return true
			}
		}
	}
	return false
}

func pathEqualOrDescendant(candidate, root string) bool {
	candidate, root = filepath.Clean(candidate), filepath.Clean(root)
	prefix := root
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return candidate == root || strings.HasPrefix(candidate, prefix)
}

const (
	DiscoveredWorkspaceLinked      = "linked"
	maxPendingDiscoveredWorkspaces = 50
)

const pendingDiscoveredWorkspaceRows = `FROM ops_records WHERE kind='discovered_workspace' AND status='pending'`

const discoveredWorkspaceData = `ref_id,status,coalesce(json_extract(payload_json,'$.agent_id'),''),
	coalesce(json_extract(payload_json,'$.reason'),''),created_at,updated_at,
	coalesce(nullif(json_extract(payload_json,'$.payload.name'),''),ref_id),
	coalesce(json_extract(payload_json,'$.payload.agent_kind'),''),
	coalesce(json_extract(payload_json,'$.payload.last_session_id'),''),
	coalesce(json_extract(payload_json,'$.payload.linked_project_id'),''),
	coalesce(json_extract(payload_json,'$.payload.seen_count'),0)`

func (s *Store) RecordDiscoveredWorkspace(ctx context.Context, in DiscoveredWorkspaceInput) error {
	path := strings.TrimSpace(in.WorkspacePath)
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return ErrInvalidArgument
	}
	path = filepath.Clean(path)
	in.Name = defaultText(strings.TrimSpace(in.Name), filepath.Base(path))
	in.AgentID = strings.TrimSpace(in.AgentID)
	in.AgentKind = strings.TrimSpace(in.AgentKind)
	in.Source = strings.TrimSpace(in.Source)
	in.SessionID = strings.TrimSpace(in.SessionID)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,ref_id,status,payload_json,created_at,updated_at)
			VALUES('discovered:'||?,'discovered_workspace',?,'pending',
				json_object('agent_id',?,'reason',?,'payload',json_object('name',?,'agent_kind',?,'last_session_id',?,'seen_count',1)),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET status='pending',updated_at=excluded.updated_at,
			payload_json=json_set(ops_records.payload_json,
				'$.agent_id',coalesce(nullif(json_extract(excluded.payload_json,'$.agent_id'),''),json_extract(ops_records.payload_json,'$.agent_id'),''),
				'$.reason',coalesce(nullif(json_extract(excluded.payload_json,'$.reason'),''),json_extract(ops_records.payload_json,'$.reason'),''),
				'$.payload.name',json_extract(excluded.payload_json,'$.payload.name'),
				'$.payload.agent_kind',CASE WHEN json_extract(excluded.payload_json,'$.agent_id')<>'' AND
					json_extract(excluded.payload_json,'$.agent_id')<>coalesce(json_extract(ops_records.payload_json,'$.agent_id'),'')
					THEN json_extract(excluded.payload_json,'$.payload.agent_kind')
					ELSE coalesce(nullif(json_extract(excluded.payload_json,'$.payload.agent_kind'),''),json_extract(ops_records.payload_json,'$.payload.agent_kind'),'') END,
				'$.payload.last_session_id',coalesce(nullif(json_extract(excluded.payload_json,'$.payload.last_session_id'),''),json_extract(ops_records.payload_json,'$.payload.last_session_id'),''),
				'$.payload.linked_project_id','',
				'$.payload.seen_count',coalesce(json_extract(ops_records.payload_json,'$.payload.seen_count'),0)+1)`,
			path, path, in.AgentID, in.Source, in.Name, in.AgentKind, in.SessionID, now, now); err != nil {
			return err
		}
		return execSQL(ctx, tx, `DELETE FROM ops_records WHERE id IN (SELECT id `+pendingDiscoveredWorkspaceRows+
			` ORDER BY updated_at DESC,ref_id LIMIT -1 OFFSET ?)`, maxPendingDiscoveredWorkspaces)
	})
}

func (s *Store) ListPendingDiscoveredWorkspaces(ctx context.Context, limit int) ([]DiscoveredWorkspace, error) {
	if limit <= 0 || limit > maxPendingDiscoveredWorkspaces {
		limit = maxPendingDiscoveredWorkspaces
	}
	return queryList(ctx, s.Reader(), func(row scanner) (w DiscoveredWorkspace, err error) {
		err = row.Scan(&w.WorkspacePath, &w.Status, &w.AgentID, &w.LastSource, &w.FirstSeenAt, &w.LastSeenAt,
			&w.Name, &w.AgentKind, &w.LastSessionID, &w.LinkedProjectID, &w.SeenCount)
		return
	}, `SELECT `+discoveredWorkspaceData+` `+pendingDiscoveredWorkspaceRows+` ORDER BY updated_at DESC,ref_id LIMIT ?`, limit)
}

func (s *Store) MarkDiscoveredWorkspacesLinked(ctx context.Context, projectID string, paths []string) error {
	roots := canonicalAliasRoots(paths)
	if len(roots) == 0 {
		return nil
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		pending, err := queryStrings(ctx, tx, `SELECT ref_id `+pendingDiscoveredWorkspaceRows)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		for _, path := range pending {
			if !workspaceCoveredByRoots(path, roots) {
				continue
			}
			if err := execSQL(ctx, tx, `UPDATE ops_records SET status='linked',updated_at=?,
				payload_json=json_set(payload_json,'$.reason','project_linked','$.payload.linked_project_id',?)
				WHERE kind='discovered_workspace' AND ref_id=? AND status='pending'`, now, projectID, path); err != nil {
				return err
			}
		}
		return nil
	})
}
