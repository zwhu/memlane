package legacymigrate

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
