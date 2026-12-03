package native

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateV3ToV4 retires all static code graph derived data (code datasets,
// code documents/chunks, CodeFile/Symbol entities, defines edges, code_index
// scan runs, and their FTS/vec index entries) while preserving all ordinary
// project/common/profile datasets, raw_entries, memories, and non-code graph
// entities and edges.
func migrateV3ToV4(ctx context.Context, tx *sql.Tx) error {
	if err := retireCodeChunksTx(ctx, tx); err != nil {
		return fmt.Errorf("retire code chunks: %w", err)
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
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
   OR document_id IN (SELECT id FROM documents WHERE kind = 'code')`)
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
WHERE dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
   OR (target_kind = 'entity' AND target_id IN (
       SELECT id FROM entities
       WHERE entity_type IN ('CodeFile', 'Symbol')
          OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
   ))
   OR (target_kind = 'edge' AND target_id IN (
       SELECT id FROM edges
       WHERE rel = 'defines'
          OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
          OR src_id IN (
              SELECT id FROM entities
              WHERE entity_type IN ('CodeFile', 'Symbol')
                 OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
          )
          OR dst_id IN (
              SELECT id FROM entities
              WHERE entity_type IN ('CodeFile', 'Symbol')
                 OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
          )
   ))`)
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
WHERE document_id IN (
    SELECT id FROM documents
    WHERE kind = 'code' OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
)
   OR edge_id IN (
    SELECT id FROM edges
    WHERE rel = 'defines'
       OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
       OR src_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
       OR dst_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
)`,
		`UPDATE edges SET superseded_by = NULL
WHERE superseded_by IN (
    SELECT id FROM edges
    WHERE rel = 'defines'
       OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
       OR src_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
       OR dst_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
)
   OR id IN (
    SELECT id FROM edges
    WHERE rel = 'defines'
       OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
       OR src_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
       OR dst_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
)`,
		`DELETE FROM edges
WHERE rel = 'defines'
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
   OR src_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))
   OR dst_id IN (SELECT id FROM entities WHERE entity_type IN ('CodeFile', 'Symbol') OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code'))`,
		`DELETE FROM entity_aliases
WHERE entity_id IN (
    SELECT id FROM entities
    WHERE entity_type IN ('CodeFile', 'Symbol')
       OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
)`,
		`DELETE FROM entities
WHERE entity_type IN ('CodeFile', 'Symbol')
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')`,
		`UPDATE documents SET superseded_by_doc = NULL
WHERE superseded_by_doc IN (
    SELECT id FROM documents
    WHERE kind = 'code' OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')
)
   OR kind = 'code'
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')`,
		`DELETE FROM documents
WHERE kind = 'code'
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')`,
		`DELETE FROM file_scan_runs
WHERE scan_kind = 'code_index'
   OR dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')`,
		`DELETE FROM project_content_roots
WHERE dataset_id IN (SELECT id FROM datasets WHERE kind = 'code')`,
		`DELETE FROM datasets WHERE kind = 'code'`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
