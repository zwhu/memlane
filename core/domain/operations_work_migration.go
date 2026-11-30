package domain

import (
	"context"
	"database/sql"
	"strings"
)

const operationsWorkSourcesDDL = generationOperationSourcesDDL + profilesToolgraphDDL

const operationsWorkKinds = operationsRecallKinds + `,'validation','handoff','profile_current','profile_attempt','tool_graph'`

const operationsWorkFields = operationsRecallFields + `,
 profile_id TEXT NOT NULL DEFAULT '', profile_revision INTEGER NOT NULL DEFAULT 0,
 digest TEXT NOT NULL DEFAULT '', registered_revision INTEGER NOT NULL DEFAULT 0,
 plain_passed INTEGER NOT NULL DEFAULT 0, schema_passed INTEGER NOT NULL DEFAULT 0, quality_passed INTEGER NOT NULL DEFAULT 0,
 structured_mode TEXT NOT NULL DEFAULT '', error_code TEXT NOT NULL DEFAULT '',
 previous_profile_id TEXT NOT NULL DEFAULT '', previous_revision INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '',
 started_epoch REAL NOT NULL DEFAULT 0, ended_epoch REAL NOT NULL DEFAULT 0, updated_epoch REAL NOT NULL DEFAULT 0,
 active_committed INTEGER NOT NULL DEFAULT 0, cancelled_sessions INTEGER NOT NULL DEFAULT 0,
 pending_sessions INTEGER NOT NULL DEFAULT 0, unconfirmed_sessions INTEGER NOT NULL DEFAULT 0,
 instance_id TEXT, profile_kind TEXT NOT NULL DEFAULT '', method TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 exit_code INTEGER, failure_reason TEXT NOT NULL DEFAULT '',
 user_id TEXT NOT NULL DEFAULT '', signature TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL DEFAULT '',
 payload_json TEXT NOT NULL DEFAULT '{}', runtime_payload_json TEXT NOT NULL DEFAULT '{}',
 progress_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}'
`

const operationsWorkConstraints = operationsRecallConstraints + `,
 CHECK(kind NOT IN ('validation','handoff','profile_current','profile_attempt','tool_graph') OR op_status IS NOT NULL),
 CHECK(kind NOT IN ('profile_current','profile_attempt','tool_graph') OR dataset_id IS NOT NULL),
 CHECK(kind<>'profile_current' OR operation_id IS NOT NULL),
 CHECK(kind<>'profile_attempt' OR instance_id IS NOT NULL),
 CHECK(kind<>'tool_graph' OR (operation_id IS NOT NULL AND namespace IS NOT NULL AND namespace IN ('control','service')))
`

const operationsWorkDDL = operationsTableStart + operationsWorkKinds + `)),` +
	operationsWorkFields + `,` + operationsWorkConstraints + operationsWorkIndexes

const operationsWorkIndexes = operationsRecallIndexes + `
CREATE UNIQUE INDEX idx_operations_validation ON operations(operation_id) WHERE kind='validation';
CREATE INDEX idx_operations_validation_digest ON operations(digest,registered_revision) WHERE kind='validation';
CREATE UNIQUE INDEX idx_operations_handoff ON operations(operation_id) WHERE kind='handoff';
CREATE UNIQUE INDEX idx_operations_current_profile ON operations(instance_id) WHERE kind='profile_current';
CREATE UNIQUE INDEX idx_operations_profile_attempt ON operations(operation_id) WHERE kind='profile_attempt';
CREATE INDEX idx_operations_attempt_instance ON operations(instance_id,operation_id) WHERE kind='profile_attempt';
CREATE UNIQUE INDEX idx_operations_tool_graph ON operations(namespace,operation_id) WHERE kind='tool_graph';
CREATE INDEX idx_operations_tool_graph_dataset ON operations(dataset_id,op_status) WHERE kind='tool_graph' AND namespace='control';
`

const validationOperationColumns = `operation_id,profile_id,profile_revision,digest,registered_revision,
	op_status,plain_passed,schema_passed,quality_passed,structured_mode,error_code,payload_json,updated_at`
const handoffOperationColumns = `operation_id,profile_id,profile_revision,digest,previous_profile_id,previous_revision,op_status,
	reason,started_epoch,ended_epoch,active_committed,cancelled_sessions,pending_sessions,unconfirmed_sessions,payload_json,runtime_payload_json`
const currentProfileOperationColumns = `instance_id,profile_kind,operation_id,method,op_status,dataset_id,document_dataset_id,
	document_data_id,previous_dataset_id,previous_data_id,content_hash,started_epoch,updated_epoch,progress_json,extra_json`
const profileAttemptOperationColumns = `operation_id,instance_id,profile_kind,method,op_status,dataset_id,document_dataset_id,
	document_data_id,previous_dataset_id,previous_data_id,content_hash,error_code,exit_code,failure_reason,started_epoch,updated_epoch,progress_json,extra_json`
const toolGraphOperationColumns = `namespace,operation_id,dataset_id,user_id,op_status,signature,error_code,created_at,started_at,ended_at,payload_json`

const operationsWorkViews = `
CREATE VIEW generation_validations(` + generationValidationColumns + `) AS SELECT ` + validationOperationColumns + `
 FROM operations WHERE kind='validation';
CREATE VIEW generation_handoffs(` + generationHandoffColumns + `) AS SELECT ` + handoffOperationColumns + `
 FROM operations WHERE kind='handoff';
CREATE VIEW user_profiles(` + userProfileColumns + `) AS SELECT ` + currentProfileOperationColumns + `
 FROM operations WHERE kind='profile_current';
CREATE VIEW user_profile_attempts(` + userProfileAttemptColumns + `) AS SELECT ` + profileAttemptOperationColumns + `
 FROM operations WHERE kind='profile_attempt';
CREATE VIEW tool_graph_jobs(` + toolGraphJobColumns + `) AS SELECT ` + toolGraphOperationColumns + `
 FROM operations WHERE kind='tool_graph';
`

func migrateOperationsWork(ctx context.Context, tx *sql.Tx) error {
	const keptColumns = `rid,kind,namespace,operation_id,legacy_updated_at,op_status,op_details_json,agent_id,event_id,dataset_id,document_id,
		channel,event_at,request_hash,query_hit_count,total_queries,hit_queries,empty_queries,total_hits,last_query_at`
	// Drop the legacy indexes with their table before re-creating them on operations.
	// The staging table prevents SQLite's ALTER TABLE from following renamed types in a view.
	if err := execSQL(ctx, tx, `
		DROP VIEW recall_events;
		DROP VIEW recall_hits;
		DROP VIEW recall_query_stats;
		CREATE TEMP TABLE saved_operations AS SELECT `+keptColumns+` FROM operations;
		DROP TABLE operations;`+operationsWorkDDL+`
		INSERT INTO operations(`+keptColumns+`) SELECT `+keptColumns+` FROM saved_operations;
		DROP TABLE saved_operations;`+recallViewsDDL); err != nil {
		return err
	}
	if err := mergeOperationsWork(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, operationsWorkViews)
}

func stageOperationsWorkImport(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, strings.ReplaceAll(operationsWorkSourcesDDL, "CREATE TABLE", "CREATE TEMP TABLE"))
}

func mergeOperationsWork(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
		INSERT INTO operations(kind,`+validationOperationColumns+`)
		SELECT 'validation',`+generationValidationColumns+` FROM generation_validations;
		INSERT INTO operations(kind,`+handoffOperationColumns+`)
		SELECT 'handoff',`+generationHandoffColumns+` FROM generation_handoffs;
		INSERT INTO operations(kind,`+currentProfileOperationColumns+`)
		SELECT 'profile_current',`+userProfileColumns+` FROM user_profiles;
		INSERT INTO operations(kind,`+profileAttemptOperationColumns+`)
		SELECT 'profile_attempt',`+userProfileAttemptColumns+` FROM user_profile_attempts;
		INSERT INTO operations(kind,`+toolGraphOperationColumns+`)
		SELECT 'tool_graph',`+toolGraphJobColumns+` FROM tool_graph_jobs;

		DROP TABLE generation_validations;
		DROP TABLE generation_handoffs;
		DROP TABLE user_profiles;
		DROP TABLE user_profile_attempts;
		DROP TABLE tool_graph_jobs;
	`)
}
