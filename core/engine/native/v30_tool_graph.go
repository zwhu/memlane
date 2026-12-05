package native

import (
	"context"
	"database/sql"
	"slices"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

func (e *Engine) toolGraphReadPrefix() string {
	if !e.unified {
		return ""
	}
	return `WITH raw_entries AS (
SELECT entry_id AS id,dataset_id,` + v30MessageUser + ` AS user_id,session_id,'trace' AS kind,` + v30MessageContent + ` AS payload_json,event_at AS created_at,
coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'') AS content_hash,
coalesce(json_extract(meta_json,'$.context_date'),'') AS context_date,
coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') AS tool_graph_state,
coalesce(json_extract(meta_json,'$.tool_graph.doc_id'),'') AS tool_graph_doc_id
FROM messages WHERE kind='capture_trace' AND archive_state='available' AND capture_phase='saved' AND entry_id<>''
) `
}

func (e *Engine) v30RunToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, model modelSnapshot, out *engine.ToolGraphBatchResult) (toolGraphBatchInput, error) {
	input, err := e.readToolGraphBatch(ctx, req, out)
	if err != nil {
		return input, err
	}
	if input.alreadyCompleted {
		out.Outcome, out.WatermarkConfirmed, out.Skipped = "completed", true, !input.indexed
		return input, nil
	}
	ds, doc := req.Scope.DatasetID, req.Batch.DocumentID
	runID, stamp := uuid.NewString(), nowText()
	calls := 0
	run := structuredRun{engine: e, model: model, calls: &calls}
	var graph graphOutput
	if err := run.call(ctx, getPrompt("document_distill_and_graph"), input.text, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
		return input, err
	}
	var diagnostics []engine.ExtractionDiagnostic
	if err := e.filterSessionGraph(ctx, ds, &graph, nil, 1, &diagnostics); err != nil {
		return input, err
	}
	input.indexed = len(graph.Edges) > 0
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, []string{req.Batch.SessionID}, req.ExcludedEntryIDs)
		if err != nil {
			return err
		}
		if err := validateToolGraphBatchPrefix(traces, req); err != nil {
			return err
		}
		selected := traces[req.Batch.Start:req.Batch.End]
		if !slices.Equal(toolGraphTraceIDs(selected), input.ids) || slices.ContainsFunc(selected, toolGraphTrace.persisted) {
			return toolGraphScopeChanged()
		}
		state := ToolGraphStateSkipped
		if input.indexed {
			state = ToolGraphStateIndexed
			hash := contentHash(input.text)
			meta := jsonList(map[string]any{"node_set": input.nodeSet, "extract_state": "extracted", "origin_channel": "tool_graph"})
			_, err := tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,session_id,effective_date,source_message_ids_json,meta_json,created_at,updated_at,sort_ts_desc_key)
VALUES(?,?,'memory','Tool graph',?,?,?,?,?,?,?,?,?)`, doc, ds, input.text, hash, req.Batch.SessionID, input.date, jsonList(input.ids), meta, stamp, stamp, v30SortTSDescKey(stamp))
			if err != nil {
				return err
			}
			if err := v30IndexMemory(ctx, tx, ds, doc, "memory", "Tool graph", input.text, nil, nil); err != nil {
				return err
			}
			if err := v30StoreGraph(ctx, tx, ds, doc, hash, input.date, graph, 0); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
VALUES(?,'tool_graph_job',?,?,?,'committed',json_object('indexed',?,'model_calls',?),?,?)`, runID, ds, req.Batch.SessionID, doc, input.indexed, calls, stamp, stamp); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_set(meta_json,'$.tool_graph',json_object('state',?,'doc_id',?,'op_id',?,'updated_at',?)),updated_at=?
WHERE dataset_id=? AND session_id=? AND kind='capture_trace' AND archive_state='available' AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND entry_id IN (SELECT value FROM json_each(?))`,
			state, doc, req.OperationID, stamp, stamp, ds, req.Batch.SessionID, req.Scope.UserID, req.Scope.UserID, jsonList(input.ids))
		return requireToolGraphRows(res, err, len(input.ids))
	})
	if err != nil {
		return input, err
	}
	out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, runID, !input.indexed
	return input, nil
}

func (e *Engine) v30CleanupToolGraph(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) error {
	var run string
	var indexed bool
	err := e.store.Reader().QueryRowContext(ctx, `SELECT id,coalesce(json_extract(payload_json,'$.indexed'),0) FROM ops_records
WHERE kind='tool_graph_job' AND scope_id=? AND ref_id=? AND status='committed'`, req.Scope.DatasetID, req.Batch.DocumentID).Scan(&run, &indexed)
	if isMissing(err) {
		out.Outcome = "absent"
		return setToolGraphCleanupReceipt(out, 0, false, false)
	}
	if err != nil {
		return err
	}
	out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, run, !indexed
	return setToolGraphCleanupReceipt(out, 0, false, indexed)
}

func (e *Engine) requireToolGraphDataset(ctx context.Context, tx *sql.Tx, ds string) error {
	if !e.unified {
		return requireDataset(ctx, tx, ds)
	}
	var id string
	err := tx.QueryRowContext(ctx, "SELECT dataset_id FROM projects WHERE dataset_id=? AND status='active'", ds).Scan(&id)
	if isMissing(err) {
		return engine.ErrDatasetNotProvisioned
	}
	return err
}
