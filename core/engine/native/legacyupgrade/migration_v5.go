package legacyupgrade

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateV4ToV5 adds verified source phrase index columns to chunks and
// rebuilds chunks_fts with 6 indexed columns.
func migrateV4ToV5(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumnSet(ctx, tx, "chunks")
	if err != nil {
		return fmt.Errorf("inspect chunks columns: %w", err)
	}
	if !cols["phrase_exact_tokens"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE chunks ADD COLUMN phrase_exact_tokens TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add chunks.phrase_exact_tokens: %w", err)
		}
	}
	if !cols["phrase_fts_tokens"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE chunks ADD COLUMN phrase_fts_tokens TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add chunks.phrase_fts_tokens: %w", err)
		}
	}
	const rebuildSQL = `
DROP TABLE IF EXISTS chunks_fts;
CREATE VIRTUAL TABLE chunks_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    phrase_exact_tokens,
    phrase_fts_tokens,
    content='chunks',
    content_rowid='id',
    tokenize='unicode61'
);
INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');
`
	if _, err := tx.ExecContext(ctx, rebuildSQL); err != nil {
		return fmt.Errorf("rebuild 6-column chunks_fts: %w", err)
	}
	return nil
}

func tableColumnSet(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
