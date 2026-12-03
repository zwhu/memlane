package native

import (
	"context"
	"database/sql"

	"github.com/zwhu/memlane/core/engine"
)

func documentSourceEntryIDs(ctx context.Context, tx *sql.Tx, datasetID, documentID string, metadata map[string]any) ([]string, error) {
	return engine.ResolveSourceEntryIDs(metadata, func() ([]string, error) {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT raw_entry_id FROM extract_attempt_entries
			WHERE dataset_id=? AND output_doc_id=? AND outcome='accepted' ORDER BY raw_entry_id`, datasetID, documentID)
		if err != nil {
			return nil, err
		}
		return collectRows(rows, func(row *sql.Rows) (string, error) {
			var id string
			err := row.Scan(&id)
			return id, err
		})
	})
}
