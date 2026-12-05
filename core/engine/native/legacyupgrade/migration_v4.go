package legacyupgrade

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// migrateV3ToV4 retires all static code graph derived data (code datasets,
// code documents/chunks, code-derived entities and edges, code_index
// scan runs, and their FTS/vec index entries) while preserving all ordinary
// project/common/profile datasets, raw_entries, memories, and non-code graph
// entities and edges.
func migrateV3ToV4(ctx context.Context, tx *sql.Tx) error {
	if err := retireCodeChunksTx(ctx, tx); err != nil {
		return fmt.Errorf("retire code chunks: %w", err)
	}
	// Classify edges before removing their source records.
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE retiring_code_edges AS
	SELECT g.dataset_id, g.id FROM edges g
	WHERE (
	       (EXISTS (SELECT 1 FROM datasets ds WHERE ds.id=g.dataset_id AND ds.kind='code')
	        OR EXISTS (SELECT 1 FROM edge_sources s JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id
	                   WHERE s.dataset_id=g.dataset_id AND s.edge_id=g.id AND d.kind='code'))
	       AND NOT EXISTS (SELECT 1 FROM edge_sources s JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id
	                       WHERE s.dataset_id=g.dataset_id AND s.edge_id=g.id AND d.kind<>'code')
	   )`); err != nil {
		return fmt.Errorf("classify retiring code edges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX temp.retiring_code_edges_key ON retiring_code_edges(dataset_id,id);
	CREATE TEMP TABLE retiring_code_entities AS
	WITH code_endpoints(dataset_id,id) AS MATERIALIZED (
	    SELECT g.dataset_id,g.src_id FROM retiring_code_edges r JOIN edges g ON g.dataset_id=r.dataset_id AND g.id=r.id
	    UNION
	    SELECT g.dataset_id,g.dst_id FROM retiring_code_edges r JOIN edges g ON g.dataset_id=r.dataset_id AND g.id=r.id
	),
	document_entities(dataset_id,kind,id) AS MATERIALIZED (
	    SELECT d.dataset_id,d.kind,ids.value FROM documents d JOIN json_each(`+graphEntityIDs+`) ids
	)
	SELECT e.dataset_id,e.id FROM entities e
	WHERE (
	    EXISTS (SELECT 1 FROM datasets ds WHERE ds.id=e.dataset_id AND ds.kind='code')
	    OR EXISTS (SELECT 1 FROM code_endpoints c WHERE c.dataset_id=e.dataset_id AND c.id=e.id)
	    OR EXISTS (SELECT 1 FROM document_entities d WHERE d.dataset_id=e.dataset_id AND d.kind='code' AND d.id=e.id)
	)
	AND NOT EXISTS (
	    SELECT 1 FROM edges g WHERE g.dataset_id=e.dataset_id AND (g.src_id=e.id OR g.dst_id=e.id)
	    AND NOT EXISTS (SELECT 1 FROM retiring_code_edges r WHERE r.dataset_id=g.dataset_id AND r.id=g.id)
	)
	AND NOT EXISTS (SELECT 1 FROM document_entities d WHERE d.dataset_id=e.dataset_id AND d.kind<>'code' AND d.id=e.id)`); err != nil {
		return fmt.Errorf("classify retiring code entities: %w", err)
	}
	if err := retireCodeGraphVectorsTx(ctx, tx); err != nil {
		return fmt.Errorf("retire code graph vectors: %w", err)
	}
	if err := retireCodeGraphAndDocsTx(ctx, tx); err != nil {
		return fmt.Errorf("retire code graph and documents: %w", err)
	}
	return nil
}

func retireCodeChunksTx(ctx context.Context, tx *sql.Tx) error {
	type chunkRow struct {
		id          int64
		exactTokens string
		ftsTokens   string
		title       string
		headingPath string
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, exact_tokens, fts_tokens, title, heading_path
FROM chunks
WHERE kind = 'code'
   OR (dataset_id, document_id) IN (SELECT dataset_id, id FROM documents WHERE kind = 'code')`)
	if err != nil {
		return err
	}
	chunks, err := collectRows(rows, func(r *sql.Rows) (chunkRow, error) {
		var c chunkRow
		err := r.Scan(&c.id, &c.exactTokens, &c.ftsTokens, &c.title, &c.headingPath)
		return c, err
	})
	if err != nil {
		return err
	}
	if len(chunks) == 0 {
		return nil
	}
	vecTables, err := dimensionVecTables(ctx, tx, "chunks_vec_")
	if err != nil {
		return err
	}
	for _, c := range chunks {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO chunks_fts(chunks_fts, rowid, exact_tokens, fts_tokens, title, heading_path) VALUES('delete', ?, ?, ?, ?, ?)`,
			c.id, c.exactTokens, c.ftsTokens, c.title, c.headingPath,
		); err != nil {
			return err
		}
		for _, table := range vecTables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE chunk_id = ?", c.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM chunks WHERE id = ?", c.id); err != nil {
			return err
		}
	}
	return nil
}

func retireCodeGraphVectorsTx(ctx context.Context, tx *sql.Tx) error {
	exists, err := migrationTableExists(ctx, tx, "graph_vectors")
	if err != nil || !exists {
		return err
	}
	type gvRow struct {
		id          int64
		exactTokens string
		ftsTokens   string
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, exact_tokens, fts_tokens
FROM graph_vectors
WHERE (target_kind = 'entity' AND (dataset_id, target_id) IN (SELECT dataset_id,id FROM retiring_code_entities))
   OR (target_kind = 'edge' AND (dataset_id, target_id) IN (SELECT dataset_id, id FROM retiring_code_edges))`)
	if err != nil {
		return err
	}
	gvs, err := collectRows(rows, func(r *sql.Rows) (gvRow, error) {
		var g gvRow
		err := r.Scan(&g.id, &g.exactTokens, &g.ftsTokens)
		return g, err
	})
	if err != nil {
		return err
	}
	if len(gvs) == 0 {
		return nil
	}
	vecTables, err := dimensionVecTables(ctx, tx, "graph_vec_")
	if err != nil {
		return err
	}
	for _, g := range gvs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO graph_fts(graph_fts, rowid, exact_tokens, fts_tokens) VALUES('delete', ?, ?, ?)`,
			g.id, g.exactTokens, g.ftsTokens,
		); err != nil {
			return err
		}
		for _, table := range vecTables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE graph_vec_id = ?", g.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM graph_vectors WHERE id = ?", g.id); err != nil {
			return err
		}
	}
	return nil
}

func retireCodeGraphAndDocsTx(ctx context.Context, tx *sql.Tx) error {
	stmts := []string{
		`DELETE FROM edge_sources
	WHERE (dataset_id, document_id) IN (SELECT dataset_id, id FROM documents WHERE kind='code')
	   OR (dataset_id, edge_id) IN (SELECT dataset_id, id FROM retiring_code_edges)`,
		`UPDATE edges SET superseded_by=NULL
	WHERE (dataset_id, superseded_by) IN (SELECT dataset_id, id FROM retiring_code_edges)`,
		`DELETE FROM edges WHERE (dataset_id, id) IN (SELECT dataset_id, id FROM retiring_code_edges)`,
		`DROP TABLE retiring_code_edges`,
		`DELETE FROM entity_aliases
	WHERE (dataset_id, entity_id) IN (SELECT dataset_id,id FROM retiring_code_entities)`,
		`DELETE FROM entities WHERE (dataset_id,id) IN (SELECT dataset_id,id FROM retiring_code_entities)`,
		`DROP TABLE retiring_code_entities`,
		`UPDATE documents SET superseded_by_doc=NULL
	WHERE (dataset_id, superseded_by_doc) IN (SELECT dataset_id, id FROM documents WHERE kind='code')`,
		`DELETE FROM documents WHERE kind='code'`,
		`DELETE FROM file_scan_runs WHERE scan_kind='code_index'`,
		`DELETE FROM project_content_roots AS r
	WHERE dataset_id IN (SELECT id FROM datasets WHERE kind='code')
	  AND NOT EXISTS (SELECT 1 FROM documents d WHERE d.dataset_id=r.dataset_id AND d.root_id=r.root_id)
	  AND NOT EXISTS (SELECT 1 FROM file_scan_runs f WHERE f.dataset_id=r.dataset_id AND f.root_id=r.root_id)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	// Legacy migrations run with foreign keys disabled. Check every direct
	// dataset reference, including any tables present only in older layouts.
	rows, err := tx.QueryContext(ctx, `SELECT m.name, f."from" FROM sqlite_schema m
      JOIN pragma_foreign_key_list(m.name) f
      WHERE m.type='table' AND f."table"='datasets' AND (f."to"='id' OR f."to" IS NULL)`)
	if err != nil {
		return err
	}
	type reference struct{ table, column string }
	refs, err := collectRows(rows, func(row *sql.Rows) (reference, error) {
		var ref reference
		err := row.Scan(&ref.table, &ref.column)
		return ref, err
	})
	if err != nil {
		return err
	}
	stmt := "DELETE FROM datasets WHERE kind='code'"
	for _, ref := range refs {
		stmt += " AND NOT EXISTS (SELECT 1 FROM " + quoteMigrationIdentifier(ref.table) +
			" AS child WHERE child." + quoteMigrationIdentifier(ref.column) + "=datasets.id)"
	}
	_, err = tx.ExecContext(ctx, stmt)
	return err
}

func quoteMigrationIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

const graphMetadata = `(CASE WHEN json_valid(metadata_json) THEN metadata_json ELSE '{}' END)`
const graphEntityIDs = `(CASE WHEN json_type(` + graphMetadata + `,'$.graph_entity_ids')='array'
 THEN json_extract(` + graphMetadata + `,'$.graph_entity_ids') ELSE '[]' END)`
