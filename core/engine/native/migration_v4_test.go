package native

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestMigrateV3ToV4RetiresStaticCodePreservesKnowledgeAndSessions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), NativeDBFilename)

	// Build a v3 SQLite fixture containing both ordinary project data and
	// static code graph derived data (both in a dedicated code dataset and
	// mixed into a project dataset).
	rawDB, err := sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = rawDB.ExecContext(t.Context(), testV5SchemaSQL)
	must(t, err)
	_, err = rawDB.ExecContext(t.Context(), `
INSERT INTO datasets(id, name, kind, created_at) VALUES
  ('ds-proj', 'Project Alpha', 'project', '2026-12-01T00:00:00Z'),
  ('ds-mixed', 'Mixed Legacy Data', 'code', '2026-12-01T00:00:00Z'),
  ('ds-code', 'Project Alpha Code', 'code', '2026-12-01T00:00:00Z');

INSERT INTO project_content_roots(root_id, dataset_id, canonical_path, updated_at) VALUES
  ('root-proj', 'ds-proj', '/tmp/proj', '2026-12-01T00:00:00Z'),
  ('root-code', 'ds-code', '/tmp/proj', '2026-12-01T00:00:00Z');

INSERT INTO documents(id, dataset_id, kind, title, content, content_hash, root_id, source_path, created_at, updated_at) VALUES
  ('doc-mem', 'ds-proj', 'memory', 'Keep Memory', 'keepmemorytoken ordinary lesson', 'h-mem', NULL, '', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
  ('doc-file', 'ds-proj', 'file', 'README.md', 'keepfiletoken workspace doc', 'h-file', 'root-proj', 'README.md', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
  ('doc-code-proj', 'ds-proj', 'code', 'mixed.go', 'retiredcodetoken func Mixed()', 'h-cp', 'root-proj', 'mixed.go', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
  ('doc-code-ds', 'ds-code', 'code', 'main.go', 'retiredcodetoken func Main()', 'h-cd', 'root-code', 'main.go', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z');

INSERT INTO raw_entries(id, dataset_id, session_id, user_id, agent_id, kind, idempotency_key, content_hash, payload_json, created_at) VALUES
  ('trace-mixed', 'ds-mixed', 'sess-2', 'u1', 'codex', 'trace', 'idem-2', 'h-trace', '{"tool_name":"read_file"}', '2026-12-01T00:00:00Z'),
  ('qa-1', 'ds-proj', 'sess-1', 'u1', 'codex', 'qa', 'idem-1', 'h-qa', '{"question":"q","answer":"a"}', '2026-12-01T00:00:00Z');

INSERT INTO chunks(id, dataset_id, document_id, kind, chunk_index, title, heading_path, text, exact_tokens, fts_tokens, content_hash, created_at) VALUES
  (1, 'ds-proj', 'doc-mem', 'memory', 0, 'Keep Memory', '', 'keepmemorytoken ordinary lesson', 'keepmemorytoken', 'keepmemorytoken ordinary lesson', 'hc1', '2026-12-01T00:00:00Z'),
  (2, 'ds-proj', 'doc-file', 'file', 0, 'README.md', '', 'keepfiletoken workspace doc', 'keepfiletoken', 'keepfiletoken workspace doc', 'hc2', '2026-12-01T00:00:00Z'),
  (3, 'ds-proj', 'doc-code-proj', 'code', 0, 'mixed.go', '', 'retiredcodetoken func Mixed()', 'retiredcodetoken', 'retiredcodetoken func mixed', 'hc3', '2026-12-01T00:00:00Z'),
  (4, 'ds-code', 'doc-code-ds', 'code', 0, 'main.go', '', 'retiredcodetoken func Main()', 'retiredcodetoken', 'retiredcodetoken func main', 'hc4', '2026-12-01T00:00:00Z');

INSERT INTO chunks_fts(rowid, exact_tokens, fts_tokens, title, heading_path) VALUES
  (1, 'keepmemorytoken', 'keepmemorytoken ordinary lesson', 'Keep Memory', ''),
  (2, 'keepfiletoken', 'keepfiletoken workspace doc', 'README.md', ''),
  (3, 'retiredcodetoken', 'retiredcodetoken func mixed', 'mixed.go', ''),
  (4, 'retiredcodetoken', 'retiredcodetoken func main', 'main.go', '');

INSERT INTO entities(id, dataset_id, name, entity_type, norm_name, summary, updated_at) VALUES
  ('ent-a', 'ds-proj', 'ServiceA', 'component', 'servicea', 'keepgraphtoken service', '2026-12-01T00:00:00Z'),
  ('ent-b', 'ds-proj', 'ServiceB', 'component', 'serviceb', 'downstream service', '2026-12-01T00:00:00Z'),
  ('ent-ordinary-symbol', 'ds-proj', 'Ordinary Symbol', 'Symbol', 'ordinary symbol', '', '2026-12-01T00:00:00Z'),
  ('ent-contract', 'ds-proj', 'Contract', 'concept', 'contract', '', '2026-12-01T00:00:00Z'),
('ent-permission', 'ds-proj', 'Permission', 'concept', 'permission', '', '2026-12-01T00:00:00Z'),
  ('ent-cf', 'ds-proj', 'mixed.go', 'CodeFile', 'mixed.go', 'retiredgraphtoken file', '2026-12-01T00:00:00Z'),
  ('ent-sym', 'ds-proj', 'Mixed', 'Symbol', 'mixed', 'retiredgraphtoken sym', '2026-12-01T00:00:00Z'),
  ('ent-cd', 'ds-code', 'main.go', 'CodeFile', 'main.go', 'retiredgraphtoken codefile', '2026-12-01T00:00:00Z');

INSERT INTO entity_aliases(dataset_id, norm_alias, entity_id) VALUES
  ('ds-proj', 'servicea', 'ent-a'),
  ('ds-proj', 'symbol alias', 'ent-ordinary-symbol'),
  ('ds-proj', 'permission alias', 'ent-permission'),
  ('ds-proj', 'mixed', 'ent-sym');

INSERT INTO edges(id, dataset_id, src_id, dst_id, rel, fact_text, created_at) VALUES
  ('edge-keep', 'ds-proj', 'ent-a', 'ent-b', 'uses', 'ServiceA uses ServiceB', '2026-12-01T00:00:00Z'),
  ('edge-ordinary-symbol', 'ds-proj', 'ent-ordinary-symbol', 'ent-permission', 'explains', 'Ordinary Symbol explains Permission via symbolaxiom', '2026-12-01T00:00:00Z'),
  ('edge-ordinary-defines', 'ds-proj', 'ent-contract', 'ent-permission', 'defines', 'Contract defines Permission by policyaxiom', '2026-12-01T00:00:00Z'),
('edge-code-source-only', 'ds-proj', 'ent-contract', 'ent-permission', 'mentions', 'Code-only provenance', '2026-12-01T00:00:00Z'),
  ('edge-def', 'ds-proj', 'ent-cf', 'ent-sym', 'defines', 'mixed.go defines Mixed', '2026-12-01T00:00:00Z');

INSERT INTO edge_sources(dataset_id, edge_id, document_id, content_hash) VALUES
  ('ds-proj', 'edge-keep', 'doc-mem', 'h-mem'),
  ('ds-proj', 'edge-ordinary-symbol', 'doc-mem', 'h-mem'),
  ('ds-proj', 'edge-ordinary-defines', 'doc-mem', 'h-mem'),
('ds-proj', 'edge-ordinary-defines', 'doc-file', 'h-file'),
('ds-proj', 'edge-ordinary-defines', 'doc-code-proj', 'h-cp'),
('ds-proj', 'edge-code-source-only', 'doc-code-proj', 'h-cp'),
  ('ds-proj', 'edge-def', 'doc-code-proj', 'h-cp');

INSERT INTO graph_vectors(id, dataset_id, target_kind, target_id, text, exact_tokens, fts_tokens, content_hash, updated_at) VALUES
  (1, 'ds-proj', 'entity', 'ent-a', 'ServiceA keepgraphtoken', 'keepgraphtoken', 'servicea keepgraphtoken', 'gv1', '2026-12-01T00:00:00Z'),
  (2, 'ds-proj', 'entity', 'ent-sym', 'Mixed retiredgraphtoken', 'retiredgraphtoken', 'mixed retiredgraphtoken', 'gv2', '2026-12-01T00:00:00Z'),
  (3, 'ds-proj', 'edge', 'edge-def', 'mixed.go defines Mixed', 'retiredgraphtoken', 'mixed defines retiredgraphtoken', 'gv3', '2026-12-01T00:00:00Z'),
  (4, 'ds-code', 'entity', 'ent-cd', 'main.go retiredgraphtoken', 'retiredgraphtoken', 'main retiredgraphtoken', 'gv4', '2026-12-01T00:00:00Z');

INSERT INTO graph_fts(rowid, exact_tokens, fts_tokens) VALUES
  (1, 'keepgraphtoken', 'servicea keepgraphtoken'),
  (2, 'retiredgraphtoken', 'mixed retiredgraphtoken'),
  (3, 'retiredgraphtoken', 'mixed defines retiredgraphtoken'),
  (4, 'retiredgraphtoken', 'main retiredgraphtoken');

INSERT INTO file_scan_runs(scan_id, dataset_id, root_id, generation, phase, started_at, scan_kind) VALUES
  ('scan-file', 'ds-proj', 'root-proj', 1, 'completed', '2026-12-01T00:00:00Z', 'file_sync'),
  ('scan-code-proj', 'ds-proj', 'root-proj', 2, 'completed', '2026-12-01T00:00:00Z', 'code_index'),
  ('scan-code-ds', 'ds-code', 'root-code', 1, 'completed', '2026-12-01T00:00:00Z', 'code_index');

PRAGMA user_version = 3;
`)
	must(t, err)
	assertMigrationValue(t, rawDB, "SELECT count(*) FROM graph_vectors WHERE target_id='edge-ordinary-defines'", 0)
	must(t, rawDB.Close())

	// Open with native engine to trigger the complete v3 -> v6 upgrade.
	e, err := Open(t.Context(), Config{DBPath: dbPath})
	must(t, err)
	t.Cleanup(func() { _ = e.Close() })

	reader := e.store.Reader()
	assertMigrationValue(t, reader, "PRAGMA user_version", NativeSchemaVersion)
	assertMigrationValue(t, reader, "PRAGMA integrity_check", "ok")

	var fkViolations int
	rows, err := reader.QueryContext(t.Context(), "PRAGMA foreign_key_check")
	must(t, err)
	for rows.Next() {
		fkViolations++
	}
	must(t, rows.Err())
	must(t, rows.Close())
	if fkViolations != 0 {
		t.Fatalf("PRAGMA foreign_key_check reported %d violations", fkViolations)
	}

	// All static code derived rows must be gone.
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets WHERE kind='code'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM documents WHERE kind='code'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM chunks WHERE kind='code'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM entities WHERE id IN ('ent-cf','ent-sym','ent-cd')", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE id IN ('edge-def','edge-code-source-only')", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edge_sources WHERE edge_id IN ('edge-def','edge-code-source-only')", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets WHERE id='ds-code'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets WHERE id='ds-mixed' AND kind='project'", 1)
	assertMigrationValue(t, reader, "SELECT payload_json FROM raw_entries WHERE dataset_id='ds-mixed' AND id='trace-mixed'", `{"tool_name":"read_file"}`)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE id='edge-ordinary-symbol' AND src_id='ent-ordinary-symbol' AND dst_id='ent-permission' AND superseded_by IS NULL", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edge_sources WHERE edge_id='edge-ordinary-symbol' AND document_id='doc-mem' AND content_hash='h-mem'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE id='edge-ordinary-defines' AND src_id='ent-contract' AND dst_id='ent-permission' AND rel='defines' AND superseded_by IS NULL", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM entities WHERE (id='ent-ordinary-symbol' AND entity_type='Symbol') OR (id='ent-permission' AND entity_type='concept')", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM entity_aliases WHERE (entity_id='ent-ordinary-symbol' AND norm_alias='symbol alias') OR (entity_id='ent-permission' AND norm_alias='permission alias')", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edge_sources WHERE edge_id='edge-ordinary-defines'", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edge_sources WHERE edge_id='edge-ordinary-defines' AND ((document_id='doc-mem' AND content_hash='h-mem') OR (document_id='doc-file' AND content_hash='h-file'))", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM file_scan_runs WHERE scan_kind='code_index'", 0)
	assertMigrationValue(t, reader, `SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH '"retiredcodetoken"'`, 0)
	assertMigrationValue(t, reader, `SELECT count(*) FROM graph_fts WHERE graph_fts MATCH '"retiredgraphtoken"'`, 0)

	// Ordinary project data, raw_entries, file_sync runs, and non-code graph must be preserved.
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets WHERE id='ds-proj' AND kind='project'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM documents WHERE dataset_id='ds-proj'", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM raw_entries WHERE dataset_id='ds-proj'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM entities WHERE dataset_id='ds-proj'", 5)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE dataset_id='ds-proj' AND rel='uses'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM file_scan_runs WHERE scan_id='scan-file' AND scan_kind='file_sync'", 1)
	assertMigrationValue(t, reader, `SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH '"keepmemorytoken"'`, 1)
	assertMigrationValue(t, reader, `SELECT count(*) FROM graph_fts WHERE graph_fts MATCH '"keepgraphtoken"'`, 1)

	// Search must still find ordinary knowledge (and 1-hop linked doc-file via the preserved ordinary defines edge) and return nothing for retired code.
	res := search(t, e, engine.SearchModeHybrid, "keepmemorytoken", []engine.Scope{{DatasetID: "ds-proj"}}, engine.SearchFilters{})
	if len(res.Hits) != 2 || res.Hits[0].DocumentID != "doc-mem" || !res.Hits[0].DirectMatch || res.Hits[1].DocumentID != "doc-file" || res.Hits[1].DirectMatch {
		t.Fatalf("ordinary memory search after v4 migration = %+v", res.Hits)
	}
	graph := search(t, e, engine.SearchModeGraph, "policyaxiom", []engine.Scope{{DatasetID: "ds-proj"}}, engine.SearchFilters{})
	if graph.GraphContext == nil || !slices.Contains(graph.GraphContext.Facts, engine.GraphSearchFact{
		DatasetID: "ds-proj", Text: "Contract defines Permission by policyaxiom",
	}) {
		t.Fatalf("ordinary defines relation missing from lexical graph recall: %+v", graph.GraphContext)
	}
	if !slices.ContainsFunc(graph.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == "doc-mem" }) {
		t.Fatalf("ordinary defines relation did not return its supporting memory: %+v", graph.Hits)
	}

	symbol := search(t, e, engine.SearchModeGraph, "symbolaxiom", []engine.Scope{{DatasetID: "ds-proj"}}, engine.SearchFilters{})
	if symbol.GraphContext == nil || !slices.Contains(symbol.GraphContext.Facts, engine.GraphSearchFact{
		DatasetID: "ds-proj", Text: "Ordinary Symbol explains Permission via symbolaxiom",
	}) {
		t.Fatalf("ordinary Symbol relation missing from graph recall: %+v", symbol.GraphContext)
	}

	retired := search(t, e, engine.SearchModeHybrid, "retiredcodetoken", []engine.Scope{{DatasetID: "ds-proj"}}, engine.SearchFilters{})
	if len(retired.Hits) != 0 {
		t.Fatalf("retired code still searchable after v4 migration = %+v", retired.Hits)
	}
}
