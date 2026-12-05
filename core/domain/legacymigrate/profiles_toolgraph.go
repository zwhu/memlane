package legacymigrate

const profilesToolgraphDDL = `
CREATE TABLE IF NOT EXISTS user_profiles (
 instance_id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT '', operation_id TEXT NOT NULL DEFAULT '',
 method TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 started_at REAL NOT NULL DEFAULT 0, updated_at REAL NOT NULL DEFAULT 0, progress_json TEXT NOT NULL DEFAULT '{}',
 extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS user_profile_attempts (
 operation_id TEXT PRIMARY KEY, instance_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
 method TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 error_code TEXT NOT NULL DEFAULT '', exit_code INTEGER, failure_reason TEXT NOT NULL DEFAULT '',
 started_at REAL NOT NULL DEFAULT 0, updated_at REAL NOT NULL DEFAULT 0, progress_json TEXT NOT NULL DEFAULT '{}',
 extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_user_profile_attempts_instance ON user_profile_attempts(instance_id,operation_id);
CREATE TABLE IF NOT EXISTS tool_graph_jobs (
 scope TEXT NOT NULL CHECK(scope IN ('control','service')), operation_id TEXT NOT NULL,
 dataset_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
 signature TEXT NOT NULL DEFAULT '', error_code TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '', payload_json TEXT NOT NULL DEFAULT '{}',
 PRIMARY KEY(scope,operation_id)
);
`

const userProfileColumns = `instance_id, kind, operation_id, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, started_at, updated_at, progress_json,
		extra_json`

const userProfileAttemptColumns = `operation_id, instance_id, kind, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, error_code, exit_code, failure_reason,
		started_at, updated_at, progress_json, extra_json`

const toolGraphJobColumns = `scope, operation_id, dataset_id, user_id, status, signature, error_code,
		created_at, started_at, ended_at, payload_json`
