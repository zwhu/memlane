package native

import (
	"context"
	"database/sql"

	"github.com/zwhu/memlane/core/engine"
)

func documentSourceEntryIDs(ctx context.Context, tx *sql.Tx, datasetID, documentID, sessionID string, metadata map[string]any) ([]string, error) {
	return engine.ResolveSourceEntryIDs(metadata, func() ([]string, error) {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT raw_entry_id FROM extract_attempt_entries
			WHERE dataset_id=? AND output_doc_id=? AND outcome='accepted' ORDER BY raw_entry_id`, datasetID, documentID)
		if err != nil {
			return nil, err
		}
		ids, err := collectRows(rows, func(row *sql.Rows) (string, error) {
			var id string
			err := row.Scan(&id)
			return id, err
		})
		if err != nil || len(ids) > 0 {
			return ids, err
		}
		legacyIDs, err := engine.ResolveSourceEntryIDs(metadata, nil)
		if err != nil || len(legacyIDs) == 0 {
			return legacyIDs, err
		}
		if sessionID == "" {
			sessionID = field(metadata, "session_id")
		}
		sessionFilter := ""
		args := []any{datasetID, jsonList(legacyIDs)}
		if sessionID != "" {
			sessionFilter = " AND session_id=?3"
			args = append(args, sessionID)
		}
		rows, err = tx.QueryContext(ctx, `SELECT COALESCE(
			(SELECT id FROM raw_entries WHERE dataset_id=?1 AND id=legacy.value),
			(SELECT id FROM raw_entries WHERE dataset_id=?1 AND kind='qa'
			 AND CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '$.qa_id') END=legacy.value`+sessionFilter+`
			 ORDER BY id LIMIT 1),
			legacy.value) AS resolved_id
			FROM json_each(?2) AS legacy
			GROUP BY resolved_id ORDER BY min(legacy.key)`, args...)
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
