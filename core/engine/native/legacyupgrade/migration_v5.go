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
	for _, col := range []string{"phrase_exact_tokens", "phrase_fts_tokens"} {
		if !cols[col] {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE chunks ADD COLUMN "+col+" TEXT NOT NULL DEFAULT ''"); err != nil {
				return fmt.Errorf("add chunks.%s: %w", col, err)
			}
		}
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE IF EXISTS chunks_fts;`+
		schemaStatement("CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts")+
		`INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');`)
	if err != nil {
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
