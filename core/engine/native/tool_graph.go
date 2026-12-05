package native

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

var (
	_ engine.ToolGraphPreviewer   = (*Engine)(nil)
	_ engine.ToolGraphBatchEngine = (*Engine)(nil)
)

const (
	ToolGraphStatePending = "pending"
	ToolGraphStateIndexed = "indexed"
	ToolGraphStateSkipped = "skipped"

	toolGraphBatchMaxTraces = 25
	toolGraphBatchMaxBytes  = 14 * 1024
)

type toolGraphTrace struct {
	id, hash, state, documentID, sessionID string
}

func (t toolGraphTrace) persisted() bool {
	return t.state == ToolGraphStateIndexed || t.state == ToolGraphStateSkipped
}

const toolGraphReadPrefix = `WITH tool_traces AS (
SELECT entry_id AS id,dataset_id,` + messageUserSQL + ` AS user_id,session_id,'trace' AS kind,` + messageContentSQL + ` AS payload_json,event_at AS created_at,
coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'') AS content_hash,
coalesce(json_extract(meta_json,'$.context_date'),'') AS context_date,
coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') AS tool_graph_state,
coalesce(json_extract(meta_json,'$.tool_graph.doc_id'),'') AS tool_graph_doc_id
FROM messages WHERE kind='capture_trace' AND archive_state='available' AND capture_phase='saved' AND entry_id<>''
) `

func (e *Engine) readToolGraphTraces(ctx context.Context, tx *sql.Tx, scope engine.Scope, sessions, excluded []string) ([]toolGraphTrace, error) {
	return sqliteutil.Query(ctx, tx, func(rows *sql.Rows) (t toolGraphTrace, err error) {
		err = rows.Scan(&t.id, &t.hash, &t.state, &t.documentID, &t.sessionID)
		return
	}, toolGraphReadPrefix+`SELECT id,content_hash,tool_graph_state,tool_graph_doc_id,session_id
 FROM tool_traces WHERE dataset_id=? AND kind='trace' AND (?='' OR user_id=?)
 AND (? OR session_id IN (SELECT value FROM json_each(?)))
 AND (? OR id NOT IN (SELECT value FROM json_each(?)))
 ORDER BY session_id,created_at,id`, scope.DatasetID, scope.UserID, scope.UserID, len(sessions) == 0, jsonList(sessions), len(excluded) == 0, jsonList(excluded))
}

func contiguousPersistedPrefix(traces []toolGraphTrace) int {
	for i, trace := range traces {
		if !trace.persisted() {
			return i
		}
	}
	return len(traces)
}

func tracePrefixDigest(traces []toolGraphTrace) string {
	h := sha256.New()
	for _, trace := range traces {
		fmt.Fprintf(h, "%d:%s%d:%s", len(trace.id), trace.id, len(trace.hash), trace.hash)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func reviewedToolGraphPrefix(traces []toolGraphTrace, review engine.ToolGraphSessionPreview) bool {
	return review.Total > 0 && review.Total <= len(traces) && tracePrefixDigest(traces[:review.Total]) == review.Prefix
}

func previewToolGraphSession(traces []toolGraphTrace) engine.ToolGraphSessionPreview {
	persisted := contiguousPersistedPrefix(traces)
	return engine.ToolGraphSessionPreview{SessionID: traces[0].sessionID, Total: len(traces),
		Persisted: persisted, Pending: len(traces) - persisted, Prefix: tracePrefixDigest(traces)}
}

func groupToolGraphSessions(traces []toolGraphTrace, visit func([]toolGraphTrace)) {
	for len(traces) > 0 {
		n := 1
		for n < len(traces) && traces[n].sessionID == traces[0].sessionID {
			n++
		}
		visit(traces[:n])
		traces = traces[n:]
	}
}

func (e *Engine) PreviewToolGraph(ctx context.Context, req engine.ToolGraphPreviewRequest) (out engine.ToolGraphPreviewResult, err error) {
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	if strings.TrimSpace(req.Scope.DatasetID) == "" {
		return out, engine.ErrInvalidArgument
	}
	out.Sessions = []engine.ToolGraphSessionPreview{}
	err = e.readTx(ctx, func(tx *sql.Tx) error {
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, req.SessionIDs, req.ExcludedEntryIDs)
		if err != nil {
			return err
		}
		bySession := make(map[string][]toolGraphTrace)
		groupToolGraphSessions(traces, func(session []toolGraphTrace) {
			item := previewToolGraphSession(session)
			bySession[item.SessionID] = session
			out.Sessions = append(out.Sessions, item)
			if item.Pending > 0 {
				out.SessionCount++
				out.ToolSteps += item.Pending
			}
		})
		if len(req.ExpectedEntryIDs) > 0 {
			out.EntryCoverage, err = e.readToolGraphEntryCoverage(ctx, tx, req)
			if err != nil {
				return err
			}
		}
		seen := make(map[engine.ToolGraphSessionPreview]bool)
		for _, review := range req.ReviewedScope {
			if review.SessionID == "" || review.Total <= 0 || review.Prefix == "" {
				continue
			}
			session, loaded := bySession[review.SessionID]
			if !loaded {
				session, err = e.readToolGraphTraces(ctx, tx, req.Scope, []string{review.SessionID}, req.ExcludedEntryIDs)
				if err != nil {
					return err
				}
				bySession[review.SessionID] = session
			}
			if contiguousPersistedPrefix(session) >= review.Total && reviewedToolGraphPrefix(session, review) {
				review.Persisted, review.Pending = review.Total, 0
				if !seen[review] {
					out.CoveredReviewed = append(out.CoveredReviewed, review)
					seen[review] = true
				}
			}
		}
		return nil
	})
	out.OK = err == nil
	return out, err
}

func (e *Engine) readToolGraphEntryCoverage(ctx context.Context, tx *sql.Tx, req engine.ToolGraphPreviewRequest) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, toolGraphReadPrefix+`SELECT id,tool_graph_state IN ('indexed','skipped') FROM tool_traces
 WHERE dataset_id=? AND kind='trace' AND (?='' OR user_id=?)
 AND (? OR session_id IN (SELECT value FROM json_each(?))) AND id IN (SELECT value FROM json_each(?))
 AND (? OR id NOT IN (SELECT value FROM json_each(?)))`,
		req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, len(req.SessionIDs) == 0, jsonList(req.SessionIDs), jsonList(req.ExpectedEntryIDs),
		len(req.ExcludedEntryIDs) == 0, jsonList(req.ExcludedEntryIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	coverage := make(map[string]bool)
	for rows.Next() {
		var id string
		var covered bool
		if err := rows.Scan(&id, &covered); err != nil {
			return nil, err
		}
		coverage[id] = covered
	}
	return coverage, rows.Err()
}

func contentMD5(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

func toolGraphScopeChanged() error {
	return &engine.EngineError{StatusCode: 409, Code: "tool_graph_scope_changed", Message: "reviewed trace prefix changed", Err: engine.ErrConflict}
}

func toolGraphBatchResult(req engine.ToolGraphBatchRequest) engine.ToolGraphBatchResult {
	out := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID, Batch: req.Batch}
	if req.Batch != nil {
		out.DocumentID = req.Batch.DocumentID
	}
	return out
}

func (e *Engine) ToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
	out := toolGraphBatchResult(req)
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	if strings.TrimSpace(req.Scope.DatasetID) == "" {
		return out, engine.ErrInvalidArgument
	}
	var model modelSnapshot
	switch req.Action {
	case "prepare":
		err = e.prepareToolGraphBatch(ctx, req, &out)
		return out, err
	case "run":
		var done func()
		ctx, model, done, err = e.admitExtraction(ctx, req.ExpectedModelDigest)
		if err != nil {
			return out, err
		}
		defer done()
		if err := validateToolGraphBatchRequest(req); err != nil {
			return out, err
		}
	case "cleanup":
		if req.Batch == nil || strings.TrimSpace(req.Batch.DocumentID) == "" {
			return out, engine.ErrInvalidArgument
		}
	default:
		return out, engine.ErrInvalidArgument
	}
	unlock, err := e.datasetLocks.acquire(ctx, req.Scope.DatasetID)
	if err != nil {
		return out, err
	}
	defer unlock()
	if req.Action == "cleanup" {
		err = e.cleanupToolGraph(ctx, req, &out)
		return out, err
	}
	if req.BeforeStart != nil {
		if err := req.BeforeStart(ctx); err != nil {
			return out, err
		}
	}
	_, err = e.runToolGraphBatch(ctx, req, extractionLanguage(model, req.OutputLanguage), &out)
	return out, err
}

func extractionLanguage(model modelSnapshot, language string) modelSnapshot {
	if language != "" {
		model.OutputLanguage = language
	}
	if model.OutputLanguage == "" {
		model.OutputLanguage = "简体中文"
	}
	return model
}

func toolGraphTraceIDs(traces []toolGraphTrace) []string {
	ids := make([]string, len(traces))
	for i, trace := range traces {
		ids[i] = trace.id
	}
	return ids
}

func (e *Engine) loadToolGraphBodies(ctx context.Context, tx *sql.Tx, ds string, traces []toolGraphTrace) ([]RawEntryRow, error) {
	return sqliteutil.Query(ctx, tx, func(rows *sql.Rows) (r RawEntryRow, err error) {
		var payload string
		if err = rows.Scan(&r.ID, &payload, &r.ContextDate, &r.CreatedAt); err != nil {
			return r, err
		}
		r.Kind = RawEntryKindTrace
		r.Payload, err = parseTracePayload(payload)
		return
	}, toolGraphReadPrefix+`SELECT id,payload_json,context_date,created_at FROM tool_traces
 WHERE dataset_id=? AND kind='trace' AND id IN (SELECT value FROM json_each(?)) ORDER BY created_at,id`,
		ds, jsonList(toolGraphTraceIDs(traces)))
}

func formatToolGraphBatchText(session string, start int, traces []RawEntryRow) string {
	return fmt.Sprintf("Session %q · tool steps %d–%d\n\n%s", clipped(session, 120), start+1, start+len(traces), SummarizeTraces(traces))
}

func toolGraphNodeSets(bodies []RawEntryRow, extra []string) []string {
	sets := []string{"tool_graph"}
	for _, body := range bodies {
		sets = append(sets, listField(body.Payload, "node_set")...)
		sets = append(sets, listField(body.Payload, "node_sets")...)
	}
	sets = append(sets, extra...)
	trimmed := sets[:0]
	for _, set := range sets {
		if set = strings.TrimSpace(set); set != "" && !strings.EqualFold(set, "uncategorized") {
			trimmed = append(trimmed, set)
		}
	}
	return uniqueStrings(trimmed)
}

func (e *Engine) prepareToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) error {
	review := req.Review
	if review.SessionID == "" || review.Total <= 0 || review.Prefix == "" || req.Start < 0 || req.Offset < 0 {
		return engine.ErrInvalidArgument
	}
	return e.readTx(ctx, func(tx *sql.Tx) error {
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, []string{review.SessionID}, req.ExcludedEntryIDs)
		if err != nil {
			return err
		}
		if !reviewedToolGraphPrefix(traces, review) {
			return toolGraphScopeChanged()
		}
		start := max(req.Start, contiguousPersistedPrefix(traces[:review.Total]), review.Persisted)
		if start >= review.Total {
			out.Outcome, out.Batch = "exhausted", nil
			return nil
		}
		end := start + min(toolGraphBatchMaxTraces, review.Total-start)
		if i := slices.IndexFunc(traces[start+1:end], toolGraphTrace.persisted); i >= 0 {
			end = start + 1 + i
		}
		bodies, err := e.loadToolGraphBodies(ctx, tx, req.Scope.DatasetID, traces[start:end])
		if err != nil {
			return err
		}
		for {
			out.Text = formatToolGraphBatchText(review.SessionID, start, bodies[:end-start])
			if len(out.Text) <= toolGraphBatchMaxBytes || end-start == 1 {
				break
			}
			end--
		}
		sha := contentHash(out.Text)
		doc := uuid.NewSHA1(uuid.NameSpaceURL, fmt.Appendf(nil, "memlane:tool_graph:%s:%s:%d:%d:%s", req.Scope.DatasetID, review.SessionID, start, end, sha)).String()
		out.Outcome, out.DocumentID = "prepared", doc
		out.NodeSet = toolGraphNodeSets(bodies[:end-start], nil)
		out.Batch = &engine.ToolGraphBatch{SessionID: review.SessionID, Start: start, End: end, Offset: req.Offset,
			Prefix: tracePrefixDigest(traces[:end]), DocumentID: doc, ContentSHA256: sha, ContentMD5: contentMD5(out.Text)}
		return nil
	})
}

func (e *Engine) readReviewedToolGraphBatch(ctx context.Context, tx *sql.Tx, req engine.ToolGraphBatchRequest) ([]toolGraphTrace, error) {
	batch, review := req.Batch, req.Review
	traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, []string{batch.SessionID}, req.ExcludedEntryIDs)
	if err != nil {
		return nil, err
	}
	if batch.End > len(traces) ||
		batch.Prefix != "" && tracePrefixDigest(traces[:batch.End]) != batch.Prefix ||
		review.Prefix != "" && !reviewedToolGraphPrefix(traces, review) {
		return nil, toolGraphScopeChanged()
	}
	return traces[batch.Start:batch.End], nil
}

type toolGraphBatchInput struct {
	ids                       []string
	nodeSet                   []string
	text, date                string
	indexed, alreadyCompleted bool
}

func (e *Engine) readToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) (input toolGraphBatchInput, err error) {
	batch, ds := req.Batch, req.Scope.DatasetID
	err = e.readTx(ctx, func(tx *sql.Tx) error {
		traces, err := e.readReviewedToolGraphBatch(ctx, tx, req)
		if err != nil {
			return err
		}
		input.ids = toolGraphTraceIDs(traces)
		bodies, err := e.loadToolGraphBodies(ctx, tx, ds, traces)
		if err != nil {
			return err
		}
		input.text = req.Text
		if input.text == "" {
			input.text = formatToolGraphBatchText(batch.SessionID, batch.Start, bodies)
		}
		if (batch.ContentSHA256 != "" && contentHash(input.text) != batch.ContentSHA256) ||
			(batch.ContentMD5 != "" && contentMD5(input.text) != batch.ContentMD5) {
			return &engine.EngineError{StatusCode: 409, Code: "content_hash_mismatch", Message: "tool graph batch text changed", Err: engine.ErrConflict}
		}
		input.nodeSet = toolGraphNodeSets(bodies, req.NodeSet)
		input.date = e.toolGraphDate(bodies[0])
		input.alreadyCompleted = !slices.ContainsFunc(traces, func(t toolGraphTrace) bool {
			return !t.persisted() || t.documentID != batch.DocumentID
		})
		if !input.alreadyCompleted {
			return nil
		}
		input.indexed = slices.ContainsFunc(traces, func(t toolGraphTrace) bool {
			return t.state == ToolGraphStateIndexed
		})

		err = tx.QueryRowContext(ctx, "SELECT id FROM ops_records WHERE kind='tool_graph_job' AND scope_id=? AND ref_id=? AND status='committed'", ds, batch.DocumentID).Scan(&out.PipelineRunID)
		if isMissing(err) {
			return nil
		}
		return err
	})
	return input, err
}

func (e *Engine) toolGraphDate(trace RawEntryRow) string {
	if _, err := time.Parse(time.DateOnly, trace.ContextDate); err == nil {
		return trace.ContextDate
	}
	stamp, err := time.Parse(time.RFC3339Nano, trace.CreatedAt)
	if err != nil {
		stamp = time.Now()
	}
	return stamp.In(e.location).Format(time.DateOnly)
}

func validateToolGraphBatchRequest(req engine.ToolGraphBatchRequest) error {
	batch, review := req.Batch, req.Review
	if batch == nil || batch.SessionID == "" || strings.TrimSpace(batch.DocumentID) == "" || batch.Start < 0 || batch.End <= batch.Start ||
		(review.SessionID != "" && (review.SessionID != batch.SessionID || batch.Start < review.Persisted)) ||
		(review.Total != 0 && batch.End > review.Total) {
		return engine.ErrInvalidArgument
	}
	return nil
}

func requireAffectedRows(res sql.Result, err error, want int, mismatch error) error {
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err == nil && count != int64(want) {
		return mismatch
	}
	return err
}

func setToolGraphCleanupReceipt(out *engine.ToolGraphBatchResult, dataRemaining bool) error {
	data, err := json.Marshal(map[string]any{"status": out.Outcome, "data_id": out.DocumentID, "dataset_id": out.DatasetID,
		"data_remaining": dataRemaining, "reverted_traces": 0, "deleted_document": false})
	out.CleanupReceipt = data
	return err
}

func (e *Engine) extractToolGraph(ctx context.Context, req engine.ExtractRequest) (out engine.ExtractResult, err error) {
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	ds := req.Scope.DatasetID
	if strings.TrimSpace(ds) == "" {
		return out, engine.ErrInvalidArgument
	}
	ctx, model, done, err := e.admitExtraction(ctx, req.ExpectedModelDigest)
	if err != nil {
		return out, err
	}
	defer done()
	model = extractionLanguage(model, req.OutputLanguage)

	if err := e.readTx(ctx, func(tx *sql.Tx) error {
		_, err := activeProjectID(ctx, tx, ds)
		return err
	}); err != nil {
		return out, err
	}
	if err := authorizeExtractWork(ctx, req); err != nil {
		return out, err
	}
	if err := dispatchExtraction(req, "engine_waiting"); err != nil {
		return out, err
	}
	unlock, err := e.datasetLocks.acquire(ctx, ds)
	if err != nil {
		return out, err
	}
	defer unlock()
	if err := authorizeExtractWork(ctx, req); err != nil {
		return out, err
	}
	reviews, covered, err := e.planToolGraphExtraction(ctx, req)
	if err != nil {
		return out, err
	}
	if err := reportExtractionPhase(req, "engine_started"); err != nil {
		return out, err
	}

	out = engine.ExtractResult{ModelDigest: model.ModelDigest, TouchedDocIDs: []string{}}
	for _, review := range reviews {
		if err := authorizeExtractWork(ctx, req); err != nil {
			return out, err
		}
		if err := e.extractToolGraphSession(ctx, req.Scope, req.AttemptID, review, model, &out); err != nil {
			return out, err
		}
	}
	out.OK, out.CoveredEntryIDs = true, covered
	return out, nil
}

func (e *Engine) planToolGraphExtraction(ctx context.Context, req engine.ExtractRequest) (reviews []engine.ToolGraphSessionPreview, covered []string, err error) {
	err = e.readTx(ctx, func(tx *sql.Tx) error {
		if _, err := activeProjectID(ctx, tx, req.Scope.DatasetID); err != nil {
			return err
		}
		sessions := req.SessionIDs
		if len(req.ToolGraphScope) > 0 {
			sessions = make([]string, 0, len(req.ToolGraphScope))
			for _, review := range req.ToolGraphScope {
				if review.SessionID == "" || len(req.SessionIDs) > 0 && !slices.Contains(req.SessionIDs, review.SessionID) {
					return engine.ErrInvalidArgument
				}
				sessions = append(sessions, review.SessionID)
			}
		}
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, sessions, nil)
		if err != nil {
			return err
		}
		bySession := make(map[string][]toolGraphTrace)
		groupToolGraphSessions(traces, func(session []toolGraphTrace) {
			bySession[session[0].sessionID] = session
			if len(req.ToolGraphScope) == 0 {
				reviews = append(reviews, previewToolGraphSession(session))
			}
		})
		if len(req.ToolGraphScope) > 0 {
			reviews = req.ToolGraphScope
		}
		selected := make(map[string]bool)
		for _, review := range reviews {
			session := bySession[review.SessionID]
			if !reviewedToolGraphPrefix(session, review) || review.Persisted > contiguousPersistedPrefix(session) {
				return toolGraphScopeChanged()
			}
			for _, trace := range session[:review.Total] {
				if !selected[trace.id] {
					selected[trace.id] = true
					covered = append(covered, trace.id)
				}
			}
		}
		for _, id := range req.ExpectedEntryIDs {
			if !selected[id] {
				return engine.ErrNotFound
			}
		}
		slices.Sort(covered)
		return nil
	})
	return reviews, covered, err
}

func (e *Engine) extractToolGraphSession(ctx context.Context, scope engine.Scope, operationID string, review engine.ToolGraphSessionPreview, model modelSnapshot, out *engine.ExtractResult) error {
	req := engine.ToolGraphBatchRequest{Scope: scope, OperationID: operationID, Review: review, Start: review.Persisted}
	for req.Start < review.Total {
		prepared := toolGraphBatchResult(req)
		if err := e.prepareToolGraphBatch(ctx, req, &prepared); err != nil {
			return err
		}
		if prepared.Batch == nil {
			break
		}
		run := req
		run.Batch, run.Text, run.NodeSet = prepared.Batch, prepared.Text, prepared.NodeSet
		if run.OperationID == "" {
			run.OperationID = "direct:" + run.Batch.DocumentID
		}
		receipt := toolGraphBatchResult(run)
		input, err := e.runToolGraphBatch(ctx, run, model, &receipt)
		if err != nil {
			return err
		}
		out.PipelineRunID = receipt.PipelineRunID
		if input.indexed {
			out.TouchedDocIDs = append(out.TouchedDocIDs, receipt.DocumentID)
		}
		req.Start = prepared.Batch.End
	}
	return nil
}

func (e *Engine) runToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, model modelSnapshot, out *engine.ToolGraphBatchResult) (toolGraphBatchInput, error) {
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
	err = e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		selected, err := e.readReviewedToolGraphBatch(ctx, tx, req)
		if err != nil {
			return err
		}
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
			if err := indexMemory(ctx, tx, ds, doc, "memory", "Tool graph", input.text, nil, nil); err != nil {
				return err
			}
			if err := storeGraph(ctx, tx, ds, doc, hash, input.date, graph, 0); err != nil {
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
		return requireAffectedRows(res, err, len(input.ids), toolGraphScopeChanged())
	})
	if err != nil {
		return input, err
	}
	out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, runID, !input.indexed
	return input, nil
}

func (e *Engine) cleanupToolGraph(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) error {
	var run string
	var indexed bool
	err := e.store.Reader().QueryRowContext(ctx, `SELECT id,coalesce(json_extract(payload_json,'$.indexed'),0) FROM ops_records
WHERE kind='tool_graph_job' AND scope_id=? AND ref_id=? AND status='committed'`, req.Scope.DatasetID, req.Batch.DocumentID).Scan(&run, &indexed)
	if isMissing(err) {
		out.Outcome = "absent"
		return setToolGraphCleanupReceipt(out, false)
	}
	if err != nil {
		return err
	}
	out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, run, !indexed
	return setToolGraphCleanupReceipt(out, indexed)
}
