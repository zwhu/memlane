package domain

import (
	"context"
	"database/sql"
	"strings"
)

const registryTableStart = `
CREATE TABLE registry (
 rid INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL CHECK(record_kind IN (`

const registryEntityKinds = `'project','alias','agent','acl','common','model'`

const registryFields = `
 id TEXT, name TEXT,
 kind TEXT NOT NULL DEFAULT '',
 dataset_id TEXT NOT NULL DEFAULT '', dataset_name TEXT NOT NULL DEFAULT '',
 code_dataset_id TEXT NOT NULL DEFAULT '', code_enabled INTEGER NOT NULL DEFAULT 0, code_configured INTEGER NOT NULL DEFAULT 0,
 auto_capture INTEGER NOT NULL DEFAULT 1, auto_capture_version INTEGER NOT NULL DEFAULT 1, auto_capture_updated_at TEXT NOT NULL DEFAULT '',
 auto_capture_reason TEXT NOT NULL DEFAULT '', auto_capture_actor TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', desired_revision INTEGER NOT NULL DEFAULT 0,
 operation_id TEXT NOT NULL DEFAULT '', import_acl INTEGER NOT NULL DEFAULT 0, tool_graph_json TEXT NOT NULL DEFAULT '{}',
 applied_json TEXT NOT NULL DEFAULT '{}', extra_json TEXT NOT NULL DEFAULT '{}',
 project_id TEXT, alias_path TEXT,
 project_identity TEXT GENERATED ALWAYS AS (CASE WHEN record_kind='project' THEN id END) VIRTUAL UNIQUE,
 principal_id TEXT NOT NULL DEFAULT '', key_file TEXT NOT NULL DEFAULT '', control_token_file TEXT NOT NULL DEFAULT '',
 default_access TEXT NOT NULL DEFAULT 'none', host_profile TEXT NOT NULL DEFAULT '', host_profile_fingerprint TEXT NOT NULL DEFAULT '',
 capabilities_json TEXT NOT NULL DEFAULT '{}', entrypoints_json TEXT NOT NULL DEFAULT '[]', installation_json TEXT NOT NULL DEFAULT '{}',
 archived INTEGER NOT NULL DEFAULT 0, retired_at TEXT NOT NULL DEFAULT '',
 target_kind TEXT CHECK(target_kind IN ('project','common')), target_id TEXT, agent_id TEXT,
 access TEXT CHECK(access IN ('none','read','maintain')), capture INTEGER CHECK(capture IN (0,1)), auto_process INTEGER CHECK(auto_process IN (0,1)),
 revision INTEGER NOT NULL DEFAULT 0, service_namespace TEXT NOT NULL DEFAULT '', runtime_catalog_imported INTEGER NOT NULL DEFAULT 0,
 reserved_datasets_json TEXT NOT NULL DEFAULT '[]', host_targets_json TEXT NOT NULL DEFAULT '{}',
 profile_id TEXT, digest TEXT NOT NULL DEFAULT '',
 mode TEXT CHECK(mode IN ('agent_bridge','provider')), provider TEXT NOT NULL DEFAULT '',
 bridge_kind TEXT NOT NULL DEFAULT '', bridge_provider TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
 endpoint TEXT NOT NULL DEFAULT '', credential_ref TEXT NOT NULL DEFAULT '', credential_version TEXT NOT NULL DEFAULT '',
 temperature REAL, max_output_tokens INTEGER, max_concurrent_requests INTEGER, removed INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL DEFAULT '', agent_model_mode TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '',
 schema_version INTEGER NOT NULL DEFAULT 2,
 active_profile_id TEXT NOT NULL DEFAULT '', active_revision INTEGER NOT NULL DEFAULT 0,
 next_profile_id TEXT NOT NULL DEFAULT '', next_revision INTEGER NOT NULL DEFAULT 0, startup_error TEXT NOT NULL DEFAULT '',
 connected_agent_selections_json TEXT NOT NULL DEFAULT '{}',
 removed_profiles_json TEXT NOT NULL DEFAULT '{}', updated_at TEXT NOT NULL DEFAULT ''
`

const registryConstraints = `
 FOREIGN KEY(project_id) REFERENCES registry(project_identity) ON DELETE CASCADE,
 CHECK(record_kind NOT IN ('project','agent','common') OR name IS NOT NULL),
 CHECK(record_kind<>'common' OR id IS NOT NULL),
 CHECK(record_kind<>'alias' OR (project_id IS NOT NULL AND alias_path IS NOT NULL)),
 CHECK(record_kind='alias' OR project_id IS NULL),
 CHECK(record_kind<>'acl' OR (target_kind IS NOT NULL AND target_id IS NOT NULL AND agent_id IS NOT NULL)),
 CHECK(record_kind<>'model' OR (profile_id IS NOT NULL AND mode IS NOT NULL))
`

const registryRowsDDL = registryTableStart + registryEntityKinds + `,'defaults','generation_state')),` + registryFields + `,
 operations_json TEXT NOT NULL DEFAULT '{}',
` + registryConstraints + `,
 CHECK(record_kind<>'defaults' OR (access IS NOT NULL AND capture IS NOT NULL AND auto_process IS NOT NULL))
` + registryIndexes + `
CREATE UNIQUE INDEX idx_registry_singleton ON registry(record_kind) WHERE record_kind IN ('defaults','common','generation_state');
`

const registryIndexes = `
);
CREATE UNIQUE INDEX idx_registry_project_id ON registry(id) WHERE record_kind='project';
CREATE UNIQUE INDEX idx_registry_agent_id ON registry(id) WHERE record_kind='agent';
CREATE UNIQUE INDEX idx_registry_alias ON registry(project_id,alias_path) WHERE record_kind='alias';
CREATE INDEX idx_registry_alias_path ON registry(alias_path) WHERE record_kind='alias';
CREATE INDEX idx_registry_project_alias_fk ON registry(project_id) WHERE project_id IS NOT NULL;
CREATE UNIQUE INDEX idx_registry_acl ON registry(target_kind,target_id,agent_id) WHERE record_kind='acl';
CREATE UNIQUE INDEX idx_registry_model ON registry(profile_id,revision) WHERE record_kind='model';
`

const registryModelStateColumns = `schema_version,revision,active_profile_id,active_revision,next_profile_id,next_revision,startup_error,
	connected_agent_selections_json,operations_json,removed_profiles_json,updated_at`

// Use SQLite built-ins so this equals TrimSpace without requiring an application driver to inspect the views.
const registeredIdentitySQL = `trim(id,char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288))<>''`

const registryEntityViews = `
CREATE VIEW projects AS SELECT ` + projectColumns + ` FROM registry WHERE record_kind='project';
CREATE VIEW project_aliases AS SELECT project_id,alias_path FROM registry WHERE record_kind='alias';
CREATE VIEW agents AS SELECT ` + agentColumns + ` FROM registry WHERE record_kind='agent';
CREATE VIEW registered_projects AS SELECT ` + projectColumns + ` FROM registry WHERE record_kind='project' AND ` + registeredIdentitySQL + `;
CREATE VIEW registered_agents AS SELECT ` + agentColumns + ` FROM registry WHERE record_kind='agent' AND ` + registeredIdentitySQL + `;
CREATE VIEW project_acl_overrides AS SELECT ` + aclColumns + ` FROM registry WHERE record_kind='acl';
CREATE VIEW common_config AS SELECT 1 AS singleton,` + commonConfigColumns + ` FROM registry WHERE record_kind='common';
CREATE VIEW generation_profiles AS SELECT ` + generationProfileColumns + ` FROM registry WHERE record_kind='model';
`

const registryViews = registryEntityViews + `
CREATE VIEW defaults AS SELECT 1 AS singleton,` + registryDefaultsColumns + ` FROM registry WHERE record_kind='defaults';
CREATE VIEW generation_state AS SELECT 1 AS singleton,` + registryModelStateColumns + ` FROM registry WHERE record_kind='generation_state';
`

const registrySingletonConflict = `ON CONFLICT(record_kind) WHERE record_kind IN ('defaults','common','generation_state')`

func migrateRegistryRows(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, registryRowsDDL); err != nil {
		return err
	}
	if err := copyRegistryRows(ctx, tx); err != nil {
		return err
	}
	if err := moveConversationProjectForeignKey(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, dropRegistrySources+registryViews)
}

func stageRegistryImport(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, strings.ReplaceAll(registryDDL+generationDDL, "CREATE TABLE", "CREATE TEMP TABLE"))
}

func copyRegistryEntities(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
		INSERT INTO registry(record_kind,`+projectColumns+`) SELECT 'project',`+projectColumns+` FROM projects;
		INSERT INTO registry(record_kind,project_id,alias_path) SELECT 'alias',project_id,alias_path FROM project_aliases;
		INSERT INTO registry(record_kind,`+agentColumns+`) SELECT 'agent',`+agentColumns+` FROM agents;
		INSERT INTO registry(record_kind,`+aclColumns+`) SELECT 'acl',`+aclColumns+` FROM project_acl_overrides;
		INSERT INTO registry(record_kind,`+commonConfigColumns+`) SELECT 'common',`+commonConfigColumns+` FROM common_config;
		INSERT INTO registry(record_kind,`+generationProfileColumns+`) SELECT 'model',`+generationProfileColumns+` FROM generation_profiles;
	`)
}

func copyRegistryRows(ctx context.Context, tx *sql.Tx) error {
	if err := copyRegistryEntities(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, `

		DELETE FROM registry WHERE record_kind='defaults' AND EXISTS(SELECT 1 FROM defaults);
		INSERT INTO registry(record_kind,`+registryDefaultsColumns+`) SELECT 'defaults',`+registryDefaultsColumns+` FROM defaults;

		DELETE FROM registry WHERE record_kind='generation_state' AND EXISTS(SELECT 1 FROM generation_state);
		INSERT INTO registry(record_kind,`+registryModelStateColumns+`) SELECT 'generation_state',`+registryModelStateColumns+` FROM generation_state;
	`)
}

const dropRegistrySources = `
		DROP TABLE project_aliases;
		DROP TABLE project_acl_overrides;
		DROP TABLE projects;
		DROP TABLE agents;
		DROP TABLE defaults;
		DROP TABLE common_config;
		DROP TABLE generation_profiles;
		DROP TABLE generation_state;
`

const registryConversationColumns = captureConversationLeadingColumns + "," + captureConversationTrailingColumns + `,
		record_kind,started_at,last_activity_at,sort_ts_desc_key,parent_session_id,root_session_id,subagent_role,nesting_depth,
		is_top_level,child_count,session_key,binding_updated_at,removed_at,filter_id,host_kind,tool_name,rule,category,source,
		reason,next_action,occurred_at`

var registryConversationDDL = strings.Replace(conversationUnifiedDDL, "REFERENCES projects(id)", "REFERENCES registry(project_identity)", 1)

const registryConversationIndexes = conversationUnifiedIndexes + `
CREATE INDEX idx_capture_messages_archive_subject ON conversation(session_id,agent_id,user_id,dataset_id)
	WHERE record_kind='message';
`

func moveConversationProjectForeignKey(ctx context.Context, tx *sql.Tx) error {
	// Copy the filter rows before removing their old project table, which has a cascading foreign key.
	return execSQL(ctx, tx, `
		DROP VIEW IF EXISTS capture_work_messages;
		DROP VIEW IF EXISTS capture_messages;
		ALTER TABLE conversation RENAME TO conversation_before_registry;`+registryConversationDDL+`
		INSERT INTO conversation(`+registryConversationColumns+`) SELECT `+registryConversationColumns+` FROM conversation_before_registry;
		DROP TABLE conversation_before_registry;`+registryConversationIndexes+captureConversationViews)
}
