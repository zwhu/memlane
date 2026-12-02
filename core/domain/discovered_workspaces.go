package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	DiscoveredWorkspacePending   = "pending"
	DiscoveredWorkspaceLinked    = "linked"
	DiscoveredWorkspaceDismissed = "dismissed"

	maxPendingDiscoveredWorkspaces = 50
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

type discoveredWorkspacePayload struct {
	Name            string `json:"name,omitempty"`
	AgentKind       string `json:"agent_kind,omitempty"`
	SeenCount       int    `json:"seen_count,omitempty"`
	LastSessionID   string `json:"last_session_id,omitempty"`
	LinkedProjectID string `json:"linked_project_id,omitempty"`
}

const discoveredWorkspaceStatusCheck = `op_status IS NOT NULL AND op_status IN ('pending','linked','dismissed')`

const operationsDiscoveredWorkspaceDDL = operationsTableStart + operationsWorkKinds + `,'model_receipt','discovered_workspace')),` +
	operationsWorkFields + `, receipt_order INTEGER,` + operationsWorkConstraints + `,
 CHECK(kind<>'model_receipt' OR (
  operation_id IS NOT NULL AND namespace IS NOT NULL AND op_status IS NOT NULL AND
  ((namespace='generation' AND op_status IN ('legacy_object','legacy_other','recorded')) OR
   (namespace='generation_source' AND operation_id='' AND op_status='source'))
 )),
 CHECK(kind<>'discovered_workspace' OR (
  operation_id IS NOT NULL AND operation_id<>'' AND
  ` + discoveredWorkspaceStatusCheck + `
 ))
` + operationsWorkIndexes + `
CREATE UNIQUE INDEX idx_operations_model_receipt ON operations(namespace,operation_id) WHERE kind='model_receipt';
CREATE UNIQUE INDEX idx_operations_discovered_workspace ON operations(operation_id) WHERE kind='discovered_workspace';
CREATE INDEX idx_operations_discovered_workspace_pending ON operations(updated_at DESC,operation_id) WHERE kind='discovered_workspace' AND op_status='pending';
`

const discoveredWorkspacesView = `
CREATE VIEW discovered_workspaces AS
SELECT operation_id AS workspace_path, op_status AS status, agent_id, reason AS last_source,
       created_at AS first_seen_at, updated_at AS last_seen_at, payload_json
FROM operations WHERE kind='discovered_workspace';
`

// migrateDiscoveredWorkspaces extends operations.kind with 'discovered_workspace'
// while keeping the four-table invariant and parent-before-child recall FK order.
func migrateDiscoveredWorkspaces(ctx context.Context, tx *sql.Tx) error {
	opsColumns, err := storedMigrationColumns(ctx, tx, "operations", "")
	if err != nil {
		return err
	}
	selectColumns := strings.Split(opsColumns, ",")
	for i, column := range selectColumns {
		if column == `"op_status"` {
			selectColumns[i] = `CASE WHEN kind='discovered_workspace' AND op_status IS NULL THEN 'pending' ELSE op_status END`
			break
		}
	}
	return execSQL(ctx, tx, `
		DROP VIEW IF EXISTS discovered_workspaces;
		DROP VIEW IF EXISTS recall_events;
		DROP VIEW IF EXISTS recall_hits;
		DROP VIEW IF EXISTS recall_query_stats;
		DROP VIEW IF EXISTS generation_validations;
		DROP VIEW IF EXISTS generation_handoffs;
		DROP VIEW IF EXISTS user_profiles;
		DROP VIEW IF EXISTS user_profile_attempts;
		DROP VIEW IF EXISTS tool_graph_jobs;
		CREATE TEMP TABLE saved_operations AS SELECT `+opsColumns+` FROM operations;
		DROP TABLE operations;`+operationsDiscoveredWorkspaceDDL+`
		INSERT INTO operations(`+opsColumns+`)
		SELECT `+strings.Join(selectColumns, ",")+` FROM saved_operations
		ORDER BY (kind='recall') DESC, rid ASC;
		DROP TABLE saved_operations;`+recallViewsDDL+operationsWorkViews+discoveredWorkspacesView)
}

func (s *Store) RecordDiscoveredWorkspace(ctx context.Context, in DiscoveredWorkspaceInput) error {
	rawPath := strings.TrimSpace(in.WorkspacePath)
	if rawPath == "" || !filepath.IsAbs(rawPath) || strings.ContainsRune(rawPath, 0) {
		return ErrInvalidArgument
	}
	cleanPath := filepath.Clean(rawPath)
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = filepath.Base(cleanPath)
	}
	agentID := strings.TrimSpace(in.AgentID)
	agentKind := strings.TrimSpace(in.AgentKind)
	source := strings.TrimSpace(in.Source)
	sessionID := strings.TrimSpace(in.SessionID)
	now := NowUTCNS()

	return s.WithTx(ctx, func(tx *sql.Tx) error {
		var existingCreated, existingPayloadJSON, existingAgentID, existingSource string
		err := tx.QueryRowContext(ctx, `SELECT created_at, payload_json, COALESCE(agent_id,''), reason
			FROM operations WHERE kind='discovered_workspace' AND operation_id=?`, cleanPath).
			Scan(&existingCreated, &existingPayloadJSON, &existingAgentID, &existingSource)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var payload discoveredWorkspacePayload
		if existingPayloadJSON != "" {
			_ = json.Unmarshal([]byte(existingPayloadJSON), &payload)
		}
		firstSeen := existingCreated
		if firstSeen == "" {
			firstSeen = now
		}
		if name != "" {
			payload.Name = name
		}
		if agentID != "" && agentID != existingAgentID {
			payload.AgentKind = agentKind
		} else if agentKind != "" {
			payload.AgentKind = agentKind
		}
		if sessionID != "" {
			payload.LastSessionID = sessionID
		}
		payload.LinkedProjectID = ""
		payload.SeenCount++
		if agentID == "" {
			agentID = existingAgentID
		}
		if source == "" {
			source = existingSource
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `
			INSERT INTO operations(kind,operation_id,op_status,agent_id,reason,event_at,created_at,updated_at,payload_json)
			VALUES('discovered_workspace',?,'pending',?,?,?,?,?,?)
			ON CONFLICT(operation_id) WHERE kind='discovered_workspace' DO UPDATE SET
				op_status='pending',
				agent_id=excluded.agent_id,
				reason=excluded.reason,
				event_at=excluded.event_at,
				updated_at=excluded.updated_at,
				payload_json=excluded.payload_json`,
			cleanPath, agentID, source, now, firstSeen, now, string(encoded)); err != nil {
			return err
		}
		return execSQL(ctx, tx, `
			DELETE FROM operations
			WHERE kind='discovered_workspace' AND op_status='pending'
			  AND rid NOT IN (
				SELECT rid FROM operations
				WHERE kind='discovered_workspace' AND op_status='pending'
				ORDER BY updated_at DESC, operation_id ASC
				LIMIT ?
			  )`, maxPendingDiscoveredWorkspaces)
	})
}

func (s *Store) ListPendingDiscoveredWorkspaces(ctx context.Context, limit int) ([]DiscoveredWorkspace, error) {
	if limit <= 0 || limit > maxPendingDiscoveredWorkspaces {
		limit = maxPendingDiscoveredWorkspaces
	}
	return queryList(ctx, s.db, scanDiscoveredWorkspace, `
		SELECT operation_id, op_status, COALESCE(agent_id,''), reason, created_at, updated_at, payload_json
		FROM operations
		WHERE kind='discovered_workspace' AND op_status='pending'
		ORDER BY updated_at DESC, operation_id ASC
		LIMIT ?`, limit)
}

func scanDiscoveredWorkspace(row scanner) (DiscoveredWorkspace, error) {
	var item DiscoveredWorkspace
	var rawPayload string
	if err := row.Scan(&item.WorkspacePath, &item.Status, &item.AgentID, &item.LastSource,
		&item.FirstSeenAt, &item.LastSeenAt, &rawPayload); err != nil {
		return item, rowError(err)
	}
	var payload discoveredWorkspacePayload
	if rawPayload != "" {
		_ = json.Unmarshal([]byte(rawPayload), &payload)
	}
	item.Name = strings.TrimSpace(payload.Name)
	if item.Name == "" {
		item.Name = filepath.Base(item.WorkspacePath)
	}
	item.AgentKind = strings.TrimSpace(payload.AgentKind)
	item.SeenCount = payload.SeenCount
	item.LastSessionID = strings.TrimSpace(payload.LastSessionID)
	item.LinkedProjectID = strings.TrimSpace(payload.LinkedProjectID)
	return item, nil
}

// MarkDiscoveredWorkspacesLinked transitions any pending discovered workspace
// covered by one of aliasPaths (equal or descendant, comparing both cleaned and
// symlink-resolved paths) to op_status='linked'.
func (s *Store) MarkDiscoveredWorkspacesLinked(ctx context.Context, projectID string, aliasPaths []string) error {
	roots := canonicalAliasRoots(aliasPaths)
	if len(roots) == 0 {
		return nil
	}
	now := NowUTCNS()
	projectID = strings.TrimSpace(projectID)
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		pending, err := queryList(ctx, tx, scanDiscoveredWorkspace, `
			SELECT operation_id, op_status, COALESCE(agent_id,''), reason, created_at, updated_at, payload_json
			FROM operations
			WHERE kind='discovered_workspace' AND op_status='pending'`)
		if err != nil {
			return err
		}
		for _, item := range pending {
			if !workspaceCoveredByRoots(item.WorkspacePath, roots) {
				continue
			}
			payload := discoveredWorkspacePayload{
				Name:            item.Name,
				AgentKind:       item.AgentKind,
				SeenCount:       item.SeenCount,
				LastSessionID:   item.LastSessionID,
				LinkedProjectID: projectID,
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `
				UPDATE operations
				SET op_status='linked', reason='project_linked', updated_at=?, event_at=?, payload_json=?
				WHERE kind='discovered_workspace' AND operation_id=?`,
				now, now, string(encoded), item.WorkspacePath); err != nil {
				return err
			}
		}
		return nil
	})
}

func canonicalAliasRoots(paths []string) []string {
	seen := make(map[string]struct{}, len(paths)*2)
	out := make([]string, 0, len(paths)*2)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && filepath.IsAbs(resolved) {
			resolved = filepath.Clean(resolved)
			if _, ok := seen[resolved]; !ok {
				seen[resolved] = struct{}{}
				out = append(out, resolved)
			}
		}
	}
	for _, p := range paths {
		add(p)
	}
	return out
}

func workspaceCoveredByRoots(candidate string, roots []string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	variants := []string{filepath.Clean(candidate)}
	if resolved, err := filepath.EvalSymlinks(variants[0]); err == nil && filepath.IsAbs(resolved) {
		resolved = filepath.Clean(resolved)
		if resolved != variants[0] {
			variants = append(variants, resolved)
		}
	}
	for _, c := range variants {
		for _, root := range roots {
			if pathEqualOrDescendant(c, root) {
				return true
			}
		}
	}
	return false
}

func pathEqualOrDescendant(candidate, root string) bool {
	candidate = filepath.Clean(candidate)
	root = filepath.Clean(root)
	if candidate == root {
		return true
	}
	if root == string(os.PathSeparator) {
		return strings.HasPrefix(candidate, root)
	}
	return strings.HasPrefix(candidate, root+string(os.PathSeparator))
}
