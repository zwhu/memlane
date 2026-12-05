package native

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func isoText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 19 && raw[10] == ' ' {
		return raw[:10] + "T" + raw[11:]
	}
	return raw
}
func parseTimestamp(raw string) time.Time {
	raw = isoText(raw)
	if len(raw) < 19 || raw[10] != 'T' || strings.Contains(raw, ",") {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
		stamp, err := time.Parse(layout, raw)
		if err == nil && stamp.Year() > 0 {
			return stamp
		}
	}
	return time.Time{}
}

func listField(meta map[string]any, key string) []string {
	switch values := meta[key].(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return values
	case string:
		if values != "" {
			return []string{values}
		}
	}
	return []string{}
}

func (e *Engine) ProjectCodeActivity(ctx context.Context, datasetID string) (engine.CodeActivitySnapshot, error) {
	return engine.CodeActivitySnapshot{}, engine.ErrUnsupportedCapability
}
func (e *Engine) ListPipelineRuns(ctx context.Context, q engine.PipelineRunsQuery) ([]engine.PipelineRun, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	var runs []engine.PipelineRun
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		const source = `SELECT id,coalesce(nullif(subject_id,''),id) AS pipeline_run_id,scope_id AS dataset_id,kind,kind AS pipeline,status,error_code AS error_class,created_at AS started_at,updated_at AS finished_at FROM ops_records WHERE kind IN ('extract_attempt','extract_group_run','tool_graph_job','file_scan_run')`
		rows, err := tx.QueryContext(ctx, "SELECT * FROM ("+source+") AS activity "+` WHERE (?='' OR dataset_id=?) AND (? OR dataset_id IN (SELECT value FROM json_each(?)))
   ORDER BY started_at DESC,id,kind LIMIT ? OFFSET ?`, q.DatasetID, q.DatasetID, q.AllowedDatasetIDs == nil, jsonList(q.AllowedDatasetIDs), pageLimit(q.Limit, 20), max(0, q.Offset))
		if err != nil {
			return err
		}
		runs, err = collectRows(rows, func(rows *sql.Rows) (engine.PipelineRun, error) {
			var r engine.PipelineRun
			err := rows.Scan(&r.ID, &r.PipelineRunID, &r.DatasetID, &r.Kind, &r.PipelineName, &r.Status, &r.ErrorClass, &r.StartedAt, &r.EndedAt)
			r.CreatedAt, r.OperationName, r.Origin = r.StartedAt, r.Kind, EngineName
			switch r.Status {
			case string(AttemptPhaseCommitted), string(AttemptPhaseFailed),
				string(FileScanCompleted), string(FileScanPartialError), string(FileScanCancelled), string(FileScanAbortedUnbind):
				r.Outcome = r.Status
			}
			return r, err
		})
		return err
	})
	return runs, err
}
