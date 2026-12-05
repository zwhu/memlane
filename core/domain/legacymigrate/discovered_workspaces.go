package legacymigrate

import (
	"context"
	"database/sql"
	"strings"
)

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
