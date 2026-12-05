package legacymigrate

import (
	"context"
	"database/sql"
)

const legacyCatalogStatesDDL = `
CREATE TABLE IF NOT EXISTS catalog_sync_state (
 dataset_id TEXT PRIMARY KEY, dataset_hex TEXT NOT NULL DEFAULT '', doc_count INTEGER NOT NULL DEFAULT 0,
 max_rowid INTEGER NOT NULL DEFAULT 0, sum_rowid INTEGER NOT NULL DEFAULT 0, max_updated_at TEXT NOT NULL DEFAULT '',
 id_checksum INTEGER NOT NULL DEFAULT 0, data_hash TEXT NOT NULL DEFAULT '', knowledge_count INTEGER NOT NULL DEFAULT 0,
 raw_doc_count INTEGER NOT NULL DEFAULT 0, common_count INTEGER NOT NULL DEFAULT 0, session_count INTEGER NOT NULL DEFAULT 0,
 session_sig TEXT NOT NULL DEFAULT '', catalog_version TEXT NOT NULL DEFAULT '', synced_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS catalog_publish_state (
 dataset_id TEXT PRIMARY KEY, project_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL CHECK(status IN ('ok','pending','failed')),
 last_error TEXT NOT NULL DEFAULT '', last_error_at TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL DEFAULT ''
);
`

func migrateCatalogStates(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, legacyCatalogStatesDDL+`
		INSERT INTO catalog(has_snapshot, `+catalogSyncColumns+`)
		SELECT 1, `+catalogSyncColumns+` FROM catalog_sync_state WHERE 1
		ON CONFLICT(dataset_id) DO UPDATE SET
			has_snapshot=1,
			dataset_hex=excluded.dataset_hex, doc_count=excluded.doc_count, max_rowid=excluded.max_rowid,
			sum_rowid=excluded.sum_rowid, max_updated_at=excluded.max_updated_at, id_checksum=excluded.id_checksum,
			data_hash=excluded.data_hash, knowledge_count=excluded.knowledge_count, raw_doc_count=excluded.raw_doc_count,
			common_count=excluded.common_count, session_count=excluded.session_count, session_sig=excluded.session_sig,
			catalog_version=excluded.catalog_version, synced_at=excluded.synced_at;

		INSERT INTO catalog(`+catalogPublishStateColumns+`)
		SELECT dataset_id, project_id, status, last_error, last_error_at, attempts, updated_at
		FROM catalog_publish_state WHERE 1
		ON CONFLICT(dataset_id) DO UPDATE SET
			project_id=excluded.project_id, publish_phase=excluded.publish_phase,
			publish_error=excluded.publish_error, publish_error_at=excluded.publish_error_at,
			publish_attempts=excluded.publish_attempts, publish_updated_at=excluded.publish_updated_at;

		DROP TABLE catalog_sync_state;
		DROP TABLE catalog_publish_state;
	`)
}

const catalogPublishStateColumns = `dataset_id, project_id, publish_phase, publish_error, publish_error_at, publish_attempts, publish_updated_at`
