package domain

import (
	"context"
	"database/sql"
	"strings"
)

const operationsRecallKinds = `'legacy_history','recall','hit','recall_stats'`

const operationsTableStart = `
CREATE TABLE operations (
 rid INTEGER PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind IN (`

const operationsRecallFields = `
 namespace TEXT,
 operation_id TEXT,
 legacy_updated_at REAL,
 op_status TEXT,
 op_details_json TEXT,
 agent_id TEXT, event_id TEXT, dataset_id TEXT, document_id TEXT,
 channel TEXT CHECK(channel IN ('automatic','explicit')),
 event_at TEXT, request_hash TEXT, query_hit_count INTEGER CHECK(query_hit_count>=0),
 parent_event TEXT GENERATED ALWAYS AS (CASE WHEN kind='hit' THEN event_id END) VIRTUAL,
 header_agent TEXT GENERATED ALWAYS AS (CASE WHEN kind='recall' THEN agent_id END) VIRTUAL,
 header_event TEXT GENERATED ALWAYS AS (CASE WHEN kind='recall' THEN event_id END) VIRTUAL,
 total_queries INTEGER NOT NULL DEFAULT 0, hit_queries INTEGER NOT NULL DEFAULT 0,
 empty_queries INTEGER NOT NULL DEFAULT 0, total_hits INTEGER NOT NULL DEFAULT 0, last_query_at TEXT DEFAULT ''
`

const operationsRecallConstraints = `
 UNIQUE(header_agent,header_event),
 FOREIGN KEY(agent_id,parent_event) REFERENCES operations(header_agent,header_event) ON DELETE CASCADE,
 CHECK(kind<>'legacy_history' OR (
  namespace IS NOT NULL AND namespace IN (
   'registry_connection_operations','registry_connection_receipts','session_project_hits',
   'session_drift_seen','session_drift_disposition','tool_graph_watermarks'
  ) AND operation_id IS NOT NULL AND json_valid(operation_id) AND json_type(operation_id)='array'
  AND op_details_json IS NOT NULL AND json_valid(op_details_json) AND json_type(op_details_json)='object'
 )),
 CHECK(kind<>'recall' OR (agent_id IS NOT NULL AND event_id IS NOT NULL AND channel IS NOT NULL
  AND event_at IS NOT NULL AND request_hash IS NOT NULL)),
 CHECK(kind<>'hit' OR (agent_id IS NOT NULL AND event_id IS NOT NULL AND dataset_id IS NOT NULL AND document_id IS NOT NULL)),
 CHECK(kind IN ('recall','hit') OR event_id IS NULL),
 CHECK(kind='recall' OR query_hit_count IS NULL)
`

const operationsRecallDDL = operationsTableStart + operationsRecallKinds + `)),` +
	operationsRecallFields + `,` + operationsRecallConstraints + operationsRecallIndexes

const operationsRecallIndexes = `
);
CREATE UNIQUE INDEX idx_operations_legacy_identity ON operations(kind,namespace,operation_id) WHERE kind='legacy_history';
CREATE UNIQUE INDEX idx_operations_recall_hit ON operations(agent_id,event_id,dataset_id,document_id) WHERE kind='hit';
CREATE UNIQUE INDEX idx_operations_recall_stat ON operations(channel) WHERE kind='recall_stats';
CREATE INDEX idx_operations_recall_time ON operations(event_at DESC,agent_id,event_id) WHERE kind='recall';
CREATE INDEX idx_operations_recall_hit_by_doc ON operations(dataset_id,document_id) WHERE kind='hit';
CREATE INDEX idx_operations_recall_hit_by_dataset ON operations(dataset_id,agent_id,event_id) WHERE kind='hit';
CREATE INDEX idx_operations_recall_children ON operations(agent_id,parent_event) WHERE parent_event IS NOT NULL;
`

const recallViewsDDL = `
CREATE VIEW recall_events AS SELECT agent_id,event_id,channel,event_at AS received_at,request_hash AS payload_hash
 FROM operations WHERE kind='recall';
CREATE VIEW recall_hits AS SELECT agent_id,event_id,dataset_id,document_id
 FROM operations WHERE kind='hit';
CREATE VIEW recall_query_stats AS SELECT channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at
 FROM operations WHERE kind='recall_stats';
`

func migrateOperationsRecall(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `ALTER TABLE operations RENAME TO legacy_operations;`+operationsRecallDDL+`
		INSERT INTO operations(rid,kind,namespace,operation_id,legacy_updated_at,op_status,op_details_json)
		SELECT rid,kind,namespace,operation_id,legacy_updated_at,op_status,op_details_json FROM legacy_operations;
		DROP TABLE legacy_operations;`); err != nil {
		return err
	}
	if err := mergeRecallOperations(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, recallViewsDDL)
}

func stageRecallOperationsImport(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, strings.ReplaceAll(recallDDL, "CREATE TABLE", "CREATE TEMP TABLE"))
}

func mergeRecallOperations(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
		INSERT INTO operations(kind,agent_id,event_id,channel,event_at,request_hash)
		SELECT 'recall',agent_id,event_id,channel,received_at,payload_hash FROM recall_events;

		INSERT INTO operations(kind,agent_id,event_id,dataset_id,document_id)
		SELECT 'hit',agent_id,event_id,dataset_id,document_id FROM recall_hits;

		INSERT INTO operations(kind,channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at)
		SELECT 'recall_stats',channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at FROM recall_query_stats;

		DROP TABLE recall_hits;
		DROP TABLE recall_events;
		DROP TABLE recall_query_stats;
	`)
}
