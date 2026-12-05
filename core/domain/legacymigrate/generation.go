package legacymigrate

import (
	"strings"
)

const generationDDL = `
CREATE TABLE IF NOT EXISTS generation_profiles (
 profile_id TEXT NOT NULL, revision INTEGER NOT NULL, digest TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('agent_bridge','provider')), provider TEXT NOT NULL DEFAULT '',
 bridge_kind TEXT NOT NULL DEFAULT '', bridge_provider TEXT NOT NULL DEFAULT '', model TEXT NOT NULL,
 endpoint TEXT NOT NULL DEFAULT '', credential_ref TEXT NOT NULL DEFAULT '', credential_version TEXT NOT NULL DEFAULT '',
 temperature REAL, max_output_tokens INTEGER, max_concurrent_requests INTEGER, removed INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL, agent_model_mode TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '', PRIMARY KEY(profile_id,revision)
);
CREATE TABLE IF NOT EXISTS generation_state (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), schema_version INTEGER NOT NULL DEFAULT 2, revision INTEGER NOT NULL DEFAULT 0,
 active_profile_id TEXT NOT NULL DEFAULT '', active_revision INTEGER NOT NULL DEFAULT 0,
 next_profile_id TEXT NOT NULL DEFAULT '', next_revision INTEGER NOT NULL DEFAULT 0, startup_error TEXT NOT NULL DEFAULT '',
 connected_agent_selections_json TEXT NOT NULL DEFAULT '{}', operations_json TEXT NOT NULL DEFAULT '{}',
 removed_profiles_json TEXT NOT NULL DEFAULT '{}', updated_at TEXT NOT NULL
);
`

const generationOperationSourcesDDL = `
CREATE TABLE IF NOT EXISTS generation_validations (
 operation_id TEXT PRIMARY KEY, profile_id TEXT NOT NULL DEFAULT '', profile_revision INTEGER NOT NULL DEFAULT 0,
 digest TEXT NOT NULL, registered_revision INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, plain_passed INTEGER NOT NULL DEFAULT 0,
 schema_passed INTEGER NOT NULL DEFAULT 0, quality_passed INTEGER NOT NULL DEFAULT 0, structured_mode TEXT NOT NULL DEFAULT '',
 error_code TEXT NOT NULL DEFAULT '', payload_json TEXT NOT NULL DEFAULT '{}', updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_generation_validations_digest ON generation_validations(digest,registered_revision);
CREATE TABLE IF NOT EXISTS generation_handoffs (
 operation_id TEXT PRIMARY KEY, profile_id TEXT NOT NULL DEFAULT '', profile_revision INTEGER NOT NULL DEFAULT 0,
 digest TEXT NOT NULL DEFAULT '', previous_profile_id TEXT NOT NULL DEFAULT '', previous_revision INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', started_at REAL NOT NULL DEFAULT 0, ended_at REAL NOT NULL DEFAULT 0,
 active_committed INTEGER NOT NULL DEFAULT 0, cancelled_sessions INTEGER NOT NULL DEFAULT 0,
 pending_sessions INTEGER NOT NULL DEFAULT 0, unconfirmed_sessions INTEGER NOT NULL DEFAULT 0,
 payload_json TEXT NOT NULL DEFAULT '{}', runtime_payload_json TEXT NOT NULL DEFAULT '{}'
);
`

const generationProfileColumns = "profile_id,revision,digest,mode,provider,bridge_kind,bridge_provider,model,endpoint,credential_ref,credential_version,temperature,max_output_tokens,max_concurrent_requests,removed,created_at,agent_model_mode,reasoning_effort"

const generationValidationColumns = `operation_id, profile_id, profile_revision, digest, registered_revision,
	status, plain_passed, schema_passed, quality_passed, structured_mode, error_code, payload_json, updated_at`

func HasOperationID(value string) bool {
	return strings.TrimSpace(value) != ""
}

const generationHandoffColumns = `operation_id, profile_id, profile_revision, digest, previous_profile_id, previous_revision, status,
		reason, started_at, ended_at, active_committed, cancelled_sessions, pending_sessions, unconfirmed_sessions,
		payload_json, runtime_payload_json`
