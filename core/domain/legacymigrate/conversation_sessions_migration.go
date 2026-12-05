package legacymigrate

import (
	"context"
	"database/sql"
)

const conversationSessionsDDL = `
CREATE TABLE IF NOT EXISTS conversation (
 rid INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL CHECK(record_kind IN ('session','binding','relation','removed_owner','removed_binding','filter')),
 dataset_id TEXT NOT NULL DEFAULT '',
 user_id TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '',
 agent_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL DEFAULT '',
 last_activity_at TEXT NOT NULL DEFAULT '',
 sort_ts_desc_key INTEGER NOT NULL DEFAULT 0,
 parent_session_id TEXT NOT NULL DEFAULT '',
 root_session_id TEXT NOT NULL DEFAULT '',
 subagent_role TEXT NOT NULL DEFAULT '',
 nesting_depth INTEGER NOT NULL DEFAULT 0,
 is_top_level INTEGER NOT NULL DEFAULT 1 CHECK(is_top_level IN (0,1)),
 child_count INTEGER NOT NULL DEFAULT 0,
 session_key TEXT,
 project_id TEXT NOT NULL DEFAULT '',
 binding_updated_at REAL,
 updated_at TEXT NOT NULL DEFAULT '',
 removed_at TEXT NOT NULL DEFAULT '',
 filter_id TEXT,
 host_kind TEXT NOT NULL DEFAULT '',
 tool_name TEXT NOT NULL DEFAULT '',
 rule TEXT NOT NULL DEFAULT '',
 category TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL DEFAULT '',
 next_action TEXT NOT NULL DEFAULT '',
 occurred_at TEXT NOT NULL DEFAULT '',
 filter_owner TEXT GENERATED ALWAYS AS (CASE WHEN record_kind='filter' THEN project_id END) VIRTUAL
    REFERENCES projects(id) ON DELETE CASCADE,
 CHECK(record_kind <> 'binding' OR binding_updated_at IS NOT NULL),
 CHECK(record_kind <> 'removed_binding' OR (dataset_id<>'' AND session_id<>'' AND session_key IS NOT NULL AND session_key<>''))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_session_identity ON conversation(dataset_id,user_id,session_id) WHERE record_kind='session';
CREATE INDEX IF NOT EXISTS idx_conversation_session_page ON conversation(dataset_id,sort_ts_desc_key,user_id,session_id) WHERE record_kind='session';
CREATE INDEX IF NOT EXISTS idx_conversation_session_lookup ON conversation(dataset_id,session_id,sort_ts_desc_key,user_id,agent_id) WHERE record_kind='session';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_binding_identity ON conversation(session_key) WHERE record_kind='binding';
CREATE INDEX IF NOT EXISTS idx_conversation_binding_project ON conversation(project_id,session_key) WHERE record_kind='binding';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_relation_identity ON conversation(dataset_id,session_id) WHERE record_kind='relation';
CREATE INDEX IF NOT EXISTS idx_conversation_relation_parent ON conversation(dataset_id,parent_session_id) WHERE record_kind='relation';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_removed_owner_identity ON conversation(dataset_id,session_id) WHERE record_kind='removed_owner';
CREATE INDEX IF NOT EXISTS idx_conversation_removed_owner_session ON conversation(session_id,dataset_id) WHERE record_kind='removed_owner';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_removed_binding_identity
 ON conversation(dataset_id,session_key,session_id) WHERE record_kind='removed_binding';
CREATE INDEX IF NOT EXISTS idx_conversation_removed_binding_session
 ON conversation(session_id,dataset_id) WHERE record_kind='removed_binding';
CREATE UNIQUE INDEX IF NOT EXISTS idx_conversation_filter_id ON conversation(filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_project_time ON conversation(project_id,occurred_at DESC,filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_time ON conversation(occurred_at DESC,filter_id) WHERE record_kind='filter';
CREATE INDEX IF NOT EXISTS idx_conversation_filter_owner ON conversation(filter_owner) WHERE filter_owner IS NOT NULL;
`

const legacySessionDDL = sessionRelationsDDL + captureFilterDDL + `
CREATE TABLE IF NOT EXISTS catalog_sessions (
 dataset_id TEXT NOT NULL, user_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL,
 agent_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '',
 last_activity_at TEXT NOT NULL DEFAULT '', sort_ts_desc_key INTEGER NOT NULL DEFAULT 0,
 parent_session_id TEXT NOT NULL DEFAULT '', root_session_id TEXT NOT NULL DEFAULT '', subagent_role TEXT NOT NULL DEFAULT '',
 nesting_depth INTEGER NOT NULL DEFAULT 0, is_top_level INTEGER NOT NULL DEFAULT 1 CHECK(is_top_level IN (0,1)),
 child_count INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(dataset_id,user_id,session_id)
);
CREATE INDEX IF NOT EXISTS idx_catalog_sessions_page ON catalog_sessions(dataset_id,sort_ts_desc_key,user_id,session_id);
CREATE INDEX IF NOT EXISTS idx_catalog_sessions_dataset_session ON catalog_sessions(dataset_id,session_id,sort_ts_desc_key,user_id,agent_id);
CREATE TABLE IF NOT EXISTS session_bindings (
 session_key TEXT PRIMARY KEY, project_id TEXT NOT NULL, updated_at REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_session_bindings_project ON session_bindings(project_id);
CREATE TABLE IF NOT EXISTS removed_session_owners (
 dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, removed_at TEXT NOT NULL,
 PRIMARY KEY(dataset_id, session_id)
);
CREATE INDEX IF NOT EXISTS idx_removed_session_owners_session ON removed_session_owners(session_id);
`

func migrateConversationSessions(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
		INSERT INTO conversation(record_kind,`+catalogSessionColumns+`)
		SELECT 'session',`+catalogSessionColumns+` FROM catalog_sessions;
		INSERT INTO conversation(record_kind,`+sessionRelationColumns+`)
		SELECT 'relation',`+sessionRelationColumns+` FROM session_relations;
		INSERT INTO conversation(record_kind,session_key,project_id,binding_updated_at)
		SELECT 'binding',session_key,project_id,updated_at FROM session_bindings;
		INSERT INTO conversation(record_kind,dataset_id,session_id,removed_at)
		SELECT 'removed_owner',dataset_id,session_id,removed_at FROM removed_session_owners;

		INSERT INTO conversation(record_kind,`+captureFilterColumns+`)
		SELECT 'filter',id,project_id,agent_id,host_kind,session_id,tool_name,rule,category,source,reason,next_action,occurred_at
		FROM capture_filter_events;

		DROP TABLE capture_filter_events;
		DROP TABLE catalog_sessions;
		DROP TABLE session_relations;
		DROP TABLE session_bindings;
		DROP TABLE removed_session_owners;
	`)
}

const captureFilterDDL = `
CREATE TABLE IF NOT EXISTS capture_filter_events (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id TEXT NOT NULL, host_kind TEXT NOT NULL, session_id TEXT NOT NULL,
 tool_name TEXT NOT NULL, rule TEXT NOT NULL, category TEXT NOT NULL, source TEXT NOT NULL,
 reason TEXT NOT NULL, next_action TEXT NOT NULL, occurred_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_filter_project_time ON capture_filter_events(project_id,occurred_at DESC,id);
CREATE INDEX IF NOT EXISTS idx_capture_filter_time ON capture_filter_events(occurred_at DESC,id);
`

const captureFilterColumns = "filter_id,project_id,agent_id,host_kind,session_id,tool_name,rule,category,source,reason,next_action,occurred_at"
