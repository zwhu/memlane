package legacymigrate

import (
	"context"
	"database/sql"
)

const catalogDocumentsDDL = `
CREATE TABLE catalog (
 rid INTEGER PRIMARY KEY,
 record_kind TEXT NOT NULL DEFAULT 'dataset' CHECK(record_kind IN ('dataset','document','key_evidence','redirect')),
 dataset_id TEXT,
 has_snapshot INTEGER NOT NULL DEFAULT 0 CHECK(has_snapshot IN (0,1)), dataset_hex TEXT NOT NULL DEFAULT '', doc_count INTEGER NOT NULL DEFAULT 0,
 max_rowid INTEGER NOT NULL DEFAULT 0, sum_rowid INTEGER NOT NULL DEFAULT 0, max_updated_at TEXT NOT NULL DEFAULT '',
 id_checksum INTEGER NOT NULL DEFAULT 0, data_hash TEXT NOT NULL DEFAULT '', knowledge_count INTEGER NOT NULL DEFAULT 0,
 raw_doc_count INTEGER NOT NULL DEFAULT 0, common_count INTEGER NOT NULL DEFAULT 0, session_count INTEGER NOT NULL DEFAULT 0,
 session_sig TEXT NOT NULL DEFAULT '', catalog_version TEXT NOT NULL DEFAULT '', synced_at TEXT NOT NULL DEFAULT '',
 project_id TEXT NOT NULL DEFAULT '',
 publish_phase TEXT CHECK(publish_phase IN ('ok','pending','failed')),
 publish_error TEXT NOT NULL DEFAULT '', publish_error_at TEXT NOT NULL DEFAULT '',
 publish_attempts INTEGER NOT NULL DEFAULT 0, publish_updated_at TEXT NOT NULL DEFAULT '',
 publish_revision TEXT NOT NULL DEFAULT '',
 doc_id TEXT NOT NULL DEFAULT '',
 cognee_rowid INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL DEFAULT '' CHECK(kind IN ('','knowledge','common','raw_doc')),
 is_knowledge INTEGER NOT NULL DEFAULT 0 CHECK(is_knowledge IN (0,1)),
 common_category TEXT NOT NULL DEFAULT '' CHECK(common_category IN ('','preference','experience')),
 lesson_type TEXT NOT NULL DEFAULT '', state_key TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '', doc_name TEXT NOT NULL DEFAULT '', doc_label TEXT NOT NULL DEFAULT '',
 raw_data_location TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '', created_at_raw TEXT NOT NULL DEFAULT '',
 created_at_ns TEXT NOT NULL DEFAULT '',
 updated_at_ns TEXT NOT NULL DEFAULT '', effective_date TEXT NOT NULL DEFAULT '', effective_date_source TEXT NOT NULL DEFAULT '',
 day_desc_key INTEGER NOT NULL DEFAULT 0, sort_ts_desc_key INTEGER NOT NULL DEFAULT 0, recall_count INTEGER NOT NULL DEFAULT 0,
 recall_desc_key INTEGER NOT NULL DEFAULT 0, pipeline_status TEXT NOT NULL DEFAULT '', source_updated_at TEXT NOT NULL DEFAULT '',
 visible INTEGER NOT NULL DEFAULT 0 CHECK(visible IN (0,1)),
 has_provenance INTEGER NOT NULL DEFAULT 0 CHECK(has_provenance IN (0,1)),
 provenance_type TEXT NOT NULL DEFAULT '', provenance_key TEXT NOT NULL DEFAULT '',
 first_source_date TEXT NOT NULL DEFAULT '', source_date_status TEXT NOT NULL DEFAULT '',
 source_qa_ids_json TEXT NOT NULL DEFAULT '[]', provenance_updated_at TEXT NOT NULL DEFAULT '', sync_seq INTEGER NOT NULL DEFAULT 0,
 has_recall INTEGER NOT NULL DEFAULT 0 CHECK(has_recall IN (0,1)),
 total_hits INTEGER NOT NULL DEFAULT 0, auto_hits INTEGER NOT NULL DEFAULT 0,
 explicit_hits INTEGER NOT NULL DEFAULT 0, last_recalled_at TEXT DEFAULT '', rev INTEGER NOT NULL DEFAULT 0,
 replacement_id TEXT NOT NULL DEFAULT '', redirect_updated_at TEXT NOT NULL DEFAULT '',
 CHECK(record_kind='dataset' OR dataset_id IS NOT NULL),
 CHECK(visible=0 OR (record_kind='document' AND kind<>'')),
 CHECK(has_recall=0 OR record_kind='document'),
 CHECK(has_provenance=0 OR record_kind='document')
);
CREATE UNIQUE INDEX idx_catalog_dataset_identity ON catalog(dataset_id) WHERE record_kind='dataset';
CREATE UNIQUE INDEX idx_catalog_document_identity ON catalog(dataset_id,doc_id) WHERE record_kind='document';
CREATE UNIQUE INDEX idx_catalog_key_identity ON catalog(dataset_id,provenance_type,provenance_key) WHERE record_kind='key_evidence';
CREATE UNIQUE INDEX idx_catalog_redirect_identity ON catalog(dataset_id,doc_id) WHERE record_kind='redirect';
`

const catalogDocumentIndexes = `
CREATE INDEX idx_catalog_publish_queue ON catalog(publish_phase,publish_updated_at,dataset_id) WHERE record_kind='dataset';
CREATE INDEX idx_catalog_publish_project ON catalog(project_id,publish_phase) WHERE record_kind='dataset';
CREATE INDEX idx_catalog_docs_knowledge_page ON catalog(dataset_id,kind,day_desc_key,doc_id) WHERE record_kind='document' AND visible=1;
CREATE INDEX idx_catalog_docs_knowledge_page_ts ON catalog(dataset_id,kind,day_desc_key,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;
CREATE INDEX idx_catalog_docs_knowledge_recall ON catalog(dataset_id,kind,recall_desc_key,day_desc_key,doc_id) WHERE record_kind='document' AND visible=1;
CREATE INDEX idx_catalog_docs_common_page ON catalog(dataset_id,kind,common_category,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;
CREATE INDEX idx_catalog_docs_raw_page ON catalog(dataset_id,kind,sort_ts_desc_key,doc_id) WHERE record_kind='document' AND visible=1;
CREATE INDEX idx_catalog_doc_redirects_new ON catalog(dataset_id,replacement_id) WHERE record_kind='redirect';
CREATE INDEX idx_document_provenance_sync_seq ON catalog(sync_seq) WHERE record_kind='document' AND has_provenance=1;
CREATE INDEX idx_recall_doc_counts_rev ON catalog(rev) WHERE record_kind='document' AND has_recall=1;
`

const datasetStateColumns = catalogSyncColumns + `,has_snapshot,project_id,publish_phase,publish_error,publish_error_at,publish_attempts,publish_updated_at,publish_revision`

const catalogDocumentViews = `
CREATE VIEW catalog_dataset_states AS SELECT ` + datasetStateColumns + ` FROM catalog WHERE record_kind='dataset';
CREATE VIEW catalog_docs AS SELECT dataset_id,doc_id,cognee_rowid,` + catalogDocProjectionColumns + ` FROM catalog WHERE record_kind='document' AND visible=1;
CREATE VIEW catalog_doc_redirects AS SELECT dataset_id,doc_id AS old_doc_id,replacement_id AS new_doc_id,redirect_updated_at AS updated_at
 FROM catalog WHERE record_kind='redirect';
CREATE VIEW keyed_provenance AS SELECT dataset_id,provenance_type AS lesson_type,provenance_key AS state_key,
 first_source_date,source_date_status,provenance_updated_at AS updated_at FROM catalog WHERE record_kind='key_evidence';
CREATE VIEW document_provenance AS SELECT dataset_id,doc_id AS document_id,provenance_type AS lesson_type,provenance_key AS state_key,
 first_source_date,source_date_status,source_qa_ids_json,provenance_updated_at AS updated_at,sync_seq FROM catalog WHERE record_kind='document' AND has_provenance=1;
CREATE VIEW recall_doc_counts AS SELECT dataset_id,doc_id AS document_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev
 FROM catalog WHERE record_kind='document' AND has_recall=1;
`

const catalogProvenanceFields = `provenance_type=excluded.provenance_type,provenance_key=excluded.provenance_key,
 first_source_date=excluded.first_source_date,source_date_status=excluded.source_date_status,source_qa_ids_json=excluded.source_qa_ids_json,
 provenance_updated_at=excluded.provenance_updated_at,sync_seq=excluded.sync_seq,has_provenance=1`

func mergeCatalogEvidenceTx(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `
		INSERT INTO catalog(record_kind,dataset_id,provenance_type,provenance_key,first_source_date,source_date_status,provenance_updated_at)
		SELECT 'key_evidence',dataset_id,lesson_type,state_key,first_source_date,source_date_status,updated_at FROM keyed_provenance;
		INSERT INTO catalog(record_kind,has_provenance,dataset_id,doc_id,provenance_type,provenance_key,first_source_date,source_date_status,
			source_qa_ids_json,provenance_updated_at,sync_seq)
		SELECT 'document',1,dataset_id,document_id,lesson_type,state_key,first_source_date,source_date_status,source_qa_ids_json,updated_at,sync_seq
		FROM document_provenance WHERE 1 ON CONFLICT(dataset_id,doc_id) WHERE record_kind='document' DO UPDATE SET `+catalogProvenanceFields+`;
		INSERT INTO catalog(record_kind,has_recall,dataset_id,doc_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev)
		SELECT 'document',1,dataset_id,document_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev
		FROM recall_doc_counts WHERE 1 ON CONFLICT(dataset_id,doc_id) WHERE record_kind='document' DO UPDATE SET
			has_recall=1,total_hits=excluded.total_hits,auto_hits=excluded.auto_hits,explicit_hits=excluded.explicit_hits,
			last_recalled_at=excluded.last_recalled_at,rev=excluded.rev;
		DROP TABLE keyed_provenance;
		DROP TABLE document_provenance;
		DROP TABLE recall_doc_counts;
	`)
}

func migrateCatalogDocuments(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `ALTER TABLE catalog RENAME TO catalog_before_documents;`+catalogDocumentsDDL+`
		INSERT INTO catalog(`+datasetStateColumns+`) SELECT `+datasetStateColumns+` FROM catalog_before_documents;
		INSERT INTO catalog(record_kind,visible,cognee_rowid,`+catalogDocColumns+`)
		SELECT 'document',1,cognee_rowid,`+catalogDocColumns+` FROM catalog_docs;
		INSERT INTO catalog(record_kind,dataset_id,doc_id,replacement_id,redirect_updated_at)
		SELECT 'redirect',dataset_id,old_doc_id,new_doc_id,updated_at FROM catalog_doc_redirects;
		DROP TABLE catalog_before_documents;
		DROP TABLE catalog_docs;
		DROP TABLE catalog_doc_redirects;
	`); err != nil {
		return err
	}
	if err := mergeCatalogEvidenceTx(ctx, tx); err != nil {
		return err
	}
	return execSQL(ctx, tx, catalogDocumentIndexes+catalogDocumentViews)
}

const provenanceDDL = `
CREATE TABLE IF NOT EXISTS keyed_provenance (
 dataset_id TEXT NOT NULL, lesson_type TEXT NOT NULL, state_key TEXT NOT NULL, first_source_date TEXT NOT NULL,
 source_date_status TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY(dataset_id,lesson_type,state_key)
);
CREATE TABLE IF NOT EXISTS document_provenance (
 dataset_id TEXT NOT NULL, document_id TEXT NOT NULL, lesson_type TEXT NOT NULL, state_key TEXT NOT NULL,
 first_source_date TEXT NOT NULL, source_date_status TEXT NOT NULL, source_qa_ids_json TEXT NOT NULL,
 updated_at TEXT NOT NULL, sync_seq INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(dataset_id,document_id)
);
CREATE INDEX IF NOT EXISTS idx_document_provenance_sync_seq ON document_provenance(sync_seq);
`
