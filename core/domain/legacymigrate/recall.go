package legacymigrate

const recallDDL = `
CREATE TABLE IF NOT EXISTS recall_events (
 agent_id TEXT NOT NULL, event_id TEXT NOT NULL, channel TEXT NOT NULL CHECK(channel IN ('automatic','explicit')),
 received_at TEXT NOT NULL, payload_hash TEXT NOT NULL, PRIMARY KEY(agent_id,event_id)
);
CREATE INDEX IF NOT EXISTS idx_recall_events_received ON recall_events(received_at DESC,agent_id,event_id);
CREATE TABLE IF NOT EXISTS recall_hits (
 agent_id TEXT NOT NULL, event_id TEXT NOT NULL, dataset_id TEXT NOT NULL, document_id TEXT NOT NULL,
 PRIMARY KEY(agent_id,event_id,dataset_id,document_id),
 FOREIGN KEY(agent_id,event_id) REFERENCES recall_events(agent_id,event_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_recall_hits_document ON recall_hits(dataset_id,document_id);
CREATE INDEX IF NOT EXISTS idx_recall_hits_dataset_event ON recall_hits(dataset_id,agent_id,event_id);
CREATE TABLE IF NOT EXISTS recall_query_stats (
 channel TEXT PRIMARY KEY CHECK(channel IN ('automatic','explicit')), total_queries INTEGER NOT NULL DEFAULT 0,
 hit_queries INTEGER NOT NULL DEFAULT 0, empty_queries INTEGER NOT NULL DEFAULT 0, total_hits INTEGER NOT NULL DEFAULT 0,
 last_query_at TEXT DEFAULT ''
);
`

const recallDocCountsDDL = `
CREATE TABLE IF NOT EXISTS recall_doc_counts (
 dataset_id TEXT NOT NULL, document_id TEXT NOT NULL, total_hits INTEGER NOT NULL DEFAULT 0,
 auto_hits INTEGER NOT NULL DEFAULT 0, explicit_hits INTEGER NOT NULL DEFAULT 0, last_recalled_at TEXT DEFAULT '',
 rev INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(dataset_id,document_id)
);
CREATE INDEX IF NOT EXISTS idx_recall_doc_counts_rev ON recall_doc_counts(rev);
`
