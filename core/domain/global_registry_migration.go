package domain

import (
	"context"
	"database/sql"
	"strings"
)

const operationsModelReceiptDDL = operationsTableStart + operationsWorkKinds + `,'model_receipt')),` +
	operationsWorkFields + `, receipt_order INTEGER,` + operationsWorkConstraints + `,
 CHECK(kind<>'model_receipt' OR (
  operation_id IS NOT NULL AND namespace IS NOT NULL AND op_status IS NOT NULL AND
  ((namespace='generation' AND op_status IN ('legacy_object','legacy_other','recorded')) OR
   (namespace='generation_source' AND operation_id='' AND op_status='source'))
 ))
` + operationsWorkIndexes + `
CREATE UNIQUE INDEX idx_operations_model_receipt ON operations(namespace,operation_id) WHERE kind='model_receipt';
`

const registryGlobalDDL = registryTableStart + registryEntityKinds + `,'global')),` + registryFields + `,
 defaults_present INTEGER NOT NULL DEFAULT 0 CHECK(defaults_present IN (0,1)),
 generation_present INTEGER NOT NULL DEFAULT 0 CHECK(generation_present IN (0,1)),
 generation_revision INTEGER NOT NULL DEFAULT 0,
 schema_created_at TEXT NOT NULL DEFAULT '', schema_updated_at TEXT NOT NULL DEFAULT '',
` + registryConstraints + `,
 CHECK(record_kind='global' OR (defaults_present=0 AND generation_present=0)),
 CHECK(defaults_present=0 OR (access IS NOT NULL AND capture IS NOT NULL AND auto_process IS NOT NULL))
` + registryIndexes + `
CREATE UNIQUE INDEX idx_registry_global ON registry(record_kind) WHERE record_kind='global';
CREATE UNIQUE INDEX idx_registry_common ON registry(record_kind) WHERE record_kind='common';
`

const archivedReceiptMap = `(SELECT payload_json FROM operations
 WHERE kind='model_receipt' AND namespace='generation_source' AND operation_id='')`

const indexedLegacyReceiptMap = `(SELECT json_group_object(operation_id,json(payload_json) ORDER BY receipt_order)
 FROM operations WHERE kind='model_receipt' AND namespace='generation' AND op_status IN ('legacy_object','legacy_other'))`

const legacyReceiptSource = `COALESCE(` + archivedReceiptMap + `, ` + indexedLegacyReceiptMap + `)`

const generationReceiptCompatibilityJSON = `CASE WHEN EXISTS (SELECT 1 FROM operations
 WHERE kind='model_receipt' AND namespace='generation' AND op_status='recorded')
 THEN json_patch(` + legacyReceiptSource + `, (SELECT json_group_object(operation_id,json(payload_json) ORDER BY rid) FROM operations
 WHERE kind='model_receipt' AND namespace='generation' AND op_status='recorded'))
 ELSE ` + legacyReceiptSource + ` END`

const registryGlobalViews = registryEntityViews + `
CREATE VIEW defaults AS SELECT 1 AS singleton,` + registryDefaultsColumns + `
 FROM registry WHERE record_kind='global' AND defaults_present=1;
CREATE VIEW generation_state AS SELECT 1 AS singleton,schema_version,generation_revision AS revision,
 active_profile_id,active_revision,next_profile_id,next_revision,startup_error,connected_agent_selections_json,
 ` + generationReceiptCompatibilityJSON + ` AS operations_json,removed_profiles_json,updated_at
 FROM registry WHERE record_kind='global' AND generation_present=1;
`

func migrateRegistryGlobal(ctx context.Context, tx *sql.Tx) error {
	// Keep stored column names from the old tables. An unexpected stored column
	// causes the copy to fail instead of silently dropping it.
	opsColumns, err := storedMigrationColumns(ctx, tx, "operations", "")
	if err != nil {
		return err
	}
	registryColumns, err := storedMigrationColumns(ctx, tx, "registry", "operations_json")
	if err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `
		DROP VIEW recall_events;
		DROP VIEW recall_hits;
		DROP VIEW recall_query_stats;
		DROP VIEW generation_validations;
		DROP VIEW generation_handoffs;
		DROP VIEW user_profiles;
		DROP VIEW user_profile_attempts;
		DROP VIEW tool_graph_jobs;
		CREATE TEMP TABLE saved_operations AS SELECT `+opsColumns+` FROM operations;
		DROP TABLE operations;`+operationsModelReceiptDDL+`
		INSERT INTO operations(`+opsColumns+`) SELECT `+opsColumns+` FROM saved_operations;
		DROP TABLE saved_operations;`+recallViewsDDL+operationsWorkViews); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `
		CREATE TEMP TABLE defaults AS SELECT * FROM main.defaults;
		CREATE TEMP TABLE generation_state AS SELECT * FROM main.generation_state;
		CREATE TEMP TABLE saved_registry AS SELECT `+registryColumns+` FROM registry WHERE record_kind NOT IN ('defaults','generation_state');
		CREATE TEMP TABLE saved_conversation AS SELECT `+registryConversationColumns+` FROM conversation;

		DROP VIEW main.defaults;
		DROP VIEW main.generation_state;
		DROP VIEW capture_work_messages;
		DROP VIEW capture_messages;
		DROP VIEW projects;
		DROP VIEW project_aliases;
		DROP VIEW agents;
		DROP VIEW registered_projects;
		DROP VIEW registered_agents;
		DROP VIEW project_acl_overrides;
		DROP VIEW common_config;
		DROP VIEW generation_profiles;
		DROP TABLE conversation;
		DROP TABLE registry;`+registryGlobalDDL+`
		INSERT INTO registry(`+registryColumns+`) SELECT `+registryColumns+` FROM saved_registry;
		INSERT INTO registry(record_kind,schema_created_at,schema_updated_at)
			VALUES('global',COALESCE((SELECT created_at FROM schema_meta WHERE singleton=1),''),
			                COALESCE((SELECT updated_at FROM schema_meta WHERE singleton=1),''));
		DROP TABLE saved_registry;
	`+registryConversationDDL+`
		INSERT INTO conversation(`+registryConversationColumns+`) SELECT `+registryConversationColumns+` FROM saved_conversation;
		DROP TABLE saved_conversation;`+registryConversationIndexes+captureConversationViews); err != nil {
		return err
	}
	if err := mergeRegistryGlobal(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, `DROP TABLE temp.defaults; DROP TABLE temp.generation_state;`+registryGlobalViews)
}

func storedMigrationColumns(ctx context.Context, tx *sql.Tx, table, excluded string) (string, error) {
	columns, err := queryList(ctx, tx, func(row scanner) (string, error) {
		var name string
		err := row.Scan(&name)
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`, err
	}, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden=0 AND name<>? ORDER BY cid`, table, excluded)
	return strings.Join(columns, ","), err
}

func mergeRegistryRows(ctx context.Context, tx *sql.Tx) error {
	if err := copyRegistryEntities(ctx, tx); err != nil {
		return err
	}
	if err := mergeRegistryGlobal(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, dropRegistrySources)
}

func mergeRegistryGlobal(ctx context.Context, tx *sql.Tx) error {
	const stateColumns = `schema_version,active_profile_id,active_revision,next_profile_id,next_revision,startup_error,
		connected_agent_selections_json,removed_profiles_json,updated_at`
	return execSQL(ctx, tx, `
		UPDATE registry SET defaults_present=1, (`+registryDefaultsColumns+`) = (SELECT `+registryDefaultsColumns+` FROM defaults)
			WHERE record_kind='global' AND EXISTS(SELECT 1 FROM defaults);
		UPDATE registry SET generation_present=1, (generation_revision,`+stateColumns+`) = (SELECT revision,`+stateColumns+` FROM generation_state)
			WHERE record_kind='global' AND EXISTS(SELECT 1 FROM generation_state);

		INSERT INTO operations(kind,namespace,operation_id,op_status,payload_json,receipt_order)
		SELECT 'model_receipt','generation',entry.key,
			CASE WHEN entry.type='object' THEN 'legacy_object' ELSE 'legacy_other' END,
			CASE WHEN entry.type IN ('object','array') THEN entry.value
			     WHEN entry.type IN ('true','false','null') THEN entry.type ELSE json_quote(entry.value) END,entry.id
		FROM generation_state s,json_each(
			CASE WHEN json_valid(s.operations_json,10) THEN
				CASE WHEN json_type(s.operations_json)='object' THEN s.operations_json ELSE '{}' END
			ELSE '{}' END
		) entry
		ORDER BY (entry.type='object') DESC,entry.id
		ON CONFLICT(namespace,operation_id) WHERE kind='model_receipt' DO NOTHING;

		INSERT INTO operations(kind,namespace,operation_id,op_status,payload_json)
		SELECT 'model_receipt','generation_source','','source',operations_json
		FROM generation_state WHERE operations_json IS NOT `+indexedLegacyReceiptMap+`;

	`)
}
