package domain

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

const operationsHistoryDDL = `
CREATE TABLE IF NOT EXISTS operations (
 rid INTEGER PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind='legacy_history'),
 namespace TEXT NOT NULL CHECK(namespace IN (
  'registry_connection_operations','registry_connection_receipts','session_project_hits',
  'session_drift_seen','session_drift_disposition','tool_graph_watermarks'
 )),
 operation_id TEXT NOT NULL CHECK(json_valid(operation_id) AND json_type(operation_id)='array'),
 legacy_updated_at REAL,
 op_status TEXT,
 op_details_json TEXT NOT NULL CHECK(json_valid(op_details_json) AND json_type(op_details_json)='object'),
 UNIQUE(kind,namespace,operation_id)
);
`

// The old tables are staging sources only. Existing business SQLite databases
// retain their previous rows until the copies and drops commit together. The
// legacy multi-file import stages its already-reconciled rows in TEMP tables.
const retiredHistorySourceDDL = `
CREATE TABLE IF NOT EXISTS registry_connection_operations (
 operation_id TEXT PRIMARY KEY, payload_json TEXT NOT NULL, updated_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS registry_connection_receipts (
 agent_id TEXT PRIMARY KEY, payload_json TEXT NOT NULL, updated_at REAL NOT NULL
);
` + retiredDriftDDL + `
CREATE TABLE IF NOT EXISTS tool_graph_watermarks (
 user_id TEXT NOT NULL, session_id TEXT NOT NULL, count INTEGER NOT NULL DEFAULT 0, min_seq INTEGER NOT NULL DEFAULT 0,
 max_seq INTEGER NOT NULL DEFAULT 0, persisted_max_seq INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(user_id,session_id)
);
`

const retiredDriftDDL = `
CREATE TABLE IF NOT EXISTS session_project_hits (
 bound_dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, target_project_id TEXT NOT NULL,
 read_count INTEGER NOT NULL DEFAULT 0, write_count INTEGER NOT NULL DEFAULT 0,
 command_count INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL,
 PRIMARY KEY(bound_dataset_id, session_id, target_project_id)
);
CREATE TABLE IF NOT EXISTS session_drift_seen (
 bound_dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, message_id TEXT NOT NULL,
 recorded_at TEXT NOT NULL, PRIMARY KEY(bound_dataset_id, session_id, message_id)
);
CREATE TABLE IF NOT EXISTS session_drift_disposition (
 bound_dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('dismissed')),
 target_project_id TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY(bound_dataset_id, session_id)
);
`

var retiredHistorySources = []string{
	"registry_connection_operations", "registry_connection_receipts",
	"session_project_hits", "session_drift_seen", "session_drift_disposition", "tool_graph_watermarks",
}

func retiredHistoryCountSQL(name string) string {
	if !slices.Contains(retiredHistorySources, name) {
		return ""
	}
	return "SELECT count(*) FROM operations WHERE kind='legacy_history' AND namespace='" + name + "'"
}

func stageRetiredHistoryImport(ctx context.Context, tx *sql.Tx) error {
	ddl := strings.ReplaceAll(retiredHistorySourceDDL, "CREATE TABLE", "CREATE TEMP TABLE")
	return execSQL(ctx, tx, ddl)
}

func archiveRetiredHistory(ctx context.Context, tx *sql.Tx) error {
	err := execSQL(ctx, tx, `
		INSERT INTO operations (kind,namespace,operation_id,legacy_updated_at,op_details_json)
		SELECT 'legacy_history','registry_connection_operations',json_array(operation_id),updated_at,
		       json_object('payload_json',payload_json)
		FROM registry_connection_operations;

		INSERT INTO operations (kind,namespace,operation_id,legacy_updated_at,op_details_json)
		SELECT 'legacy_history','registry_connection_receipts',json_array(agent_id),updated_at,
		       json_object('payload_json',payload_json)
		FROM registry_connection_receipts;

		INSERT INTO operations (kind,namespace,operation_id,op_details_json)
		SELECT 'legacy_history','session_project_hits',json_array(bound_dataset_id,session_id,target_project_id),
		       json_object('read_count',read_count,'write_count',write_count,'command_count',command_count,'updated_at',updated_at)
		FROM session_project_hits;

		INSERT INTO operations (kind,namespace,operation_id,op_details_json)
		SELECT 'legacy_history','session_drift_seen',json_array(bound_dataset_id,session_id,message_id),
		       json_object('recorded_at',recorded_at)
		FROM session_drift_seen;

		INSERT INTO operations (kind,namespace,operation_id,op_status,op_details_json)
		SELECT 'legacy_history','session_drift_disposition',json_array(bound_dataset_id,session_id),status,
		       json_object('target_project_id',target_project_id,'updated_at',updated_at)
		FROM session_drift_disposition;

		INSERT INTO operations (kind,namespace,operation_id,op_details_json)
		SELECT 'legacy_history','tool_graph_watermarks',json_array(user_id,session_id),
		       json_object('count',count,'min_seq',min_seq,'max_seq',max_seq,'persisted_max_seq',persisted_max_seq,'updated_at',updated_at)
		FROM tool_graph_watermarks;
	`)
	if err != nil {
		return err
	}
	for _, table := range retiredHistorySources {
		if err := execSQL(ctx, tx, "DROP TABLE "+table); err != nil {
			return err
		}
	}
	return nil
}
