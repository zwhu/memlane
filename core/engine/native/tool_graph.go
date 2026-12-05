package native

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

var (
	_ engine.ToolGraphPreviewer   = (*Engine)(nil)
	_ engine.ToolGraphBatchEngine = (*Engine)(nil)
)

const (
	ToolGraphStatePending = "pending"
	ToolGraphStateStaged  = "staged"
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

func (e *Engine) readToolGraphTraces(ctx context.Context, tx *sql.Tx, scope engine.Scope, sessions, excluded []string) ([]toolGraphTrace, error) {
	rows, err := tx.QueryContext(ctx, e.toolGraphReadPrefix()+`SELECT id,content_hash,tool_graph_state,tool_graph_doc_id,session_id
 FROM raw_entries WHERE dataset_id=? AND kind='trace' AND (?='' OR user_id=?)
 AND (? OR session_id IN (SELECT value FROM json_each(?)))
 AND (? OR id NOT IN (SELECT value FROM json_each(?)))
 ORDER BY session_id,created_at,id`, scope.DatasetID, scope.UserID, scope.UserID, len(sessions) == 0, jsonList(sessions), len(excluded) == 0, jsonList(excluded))
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (t toolGraphTrace, err error) {
		err = rows.Scan(&t.id, &t.hash, &t.state, &t.documentID, &t.sessionID)
		return
	})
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
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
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
	rows, err := tx.QueryContext(ctx, e.toolGraphReadPrefix()+`SELECT id,tool_graph_state IN ('indexed','skipped') FROM raw_entries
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
	switch req.Action {
	case "prepare":
		err = e.prepareToolGraphBatch(ctx, req, &out)
		return out, err
	case "run":
		ctx, model, done, err := e.admitExtraction(ctx, req.ExpectedModelDigest)
		if err != nil {
			return out, err
		}
		defer done()
		if err := validateToolGraphBatchRequest(req); err != nil {
			return out, err
		}
		unlock, err := e.datasetLocks.acquire(ctx, req.Scope.DatasetID)
		if err != nil {
			return out, err
		}
		defer unlock()
		if req.BeforeStart != nil {
			if err := req.BeforeStart(ctx); err != nil {
				return out, err
			}
		}
		_, err = e.runToolGraphBatch(ctx, req, toolGraphLanguage(model, req.OutputLanguage), &out, false)
		return out, err
	case "cleanup":
		if req.Batch == nil || strings.TrimSpace(req.Batch.DocumentID) == "" {
			return out, engine.ErrInvalidArgument
		}
		unlock, err := e.datasetLocks.acquire(ctx, req.Scope.DatasetID)
		if err != nil {
			return out, err
		}
		defer unlock()
		err = e.cleanupToolGraphBatch(ctx, req, &out)
		return out, err
	default:
		return out, engine.ErrInvalidArgument
	}
}

func toolGraphLanguage(model modelSnapshot, language string) modelSnapshot {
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
	rows, err := tx.QueryContext(ctx, e.toolGraphReadPrefix()+`SELECT id,payload_json,context_date,created_at FROM raw_entries
 WHERE dataset_id=? AND kind='trace' AND id IN (SELECT value FROM json_each(?)) ORDER BY created_at,id`,
		ds, jsonList(toolGraphTraceIDs(traces)))
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (r RawEntryRow, err error) {
		var payload string
		if err = rows.Scan(&r.ID, &payload, &r.ContextDate, &r.CreatedAt); err != nil {
			return r, err
		}
		r.Kind = RawEntryKindTrace
		r.Payload, err = parseTracePayload(payload)
		return
	})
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
	return e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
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

func validateToolGraphBatchPrefix(traces []toolGraphTrace, req engine.ToolGraphBatchRequest) error {
	batch, review := req.Batch, req.Review
	if batch.End > len(traces) ||
		batch.Prefix != "" && tracePrefixDigest(traces[:batch.End]) != batch.Prefix ||
		review.Prefix != "" && !reviewedToolGraphPrefix(traces, review) {
		return toolGraphScopeChanged()
	}
	return nil
}

func toolGraphAttemptID(docID string) string { return "tool_graph:" + docID }

type toolGraphBatchInput struct {
	ids                       []string
	nodeSet                   []string
	text, date, dateSource    string
	indexed, alreadyCompleted bool
}

func (e *Engine) readToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) (input toolGraphBatchInput, err error) {
	batch, ds := req.Batch, req.Scope.DatasetID
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if !e.unified {
			if err := requireDataset(ctx, tx, ds); err != nil {
				return err
			}
		}
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, []string{batch.SessionID}, req.ExcludedEntryIDs)
		if err != nil {
			return err
		}
		if err := validateToolGraphBatchPrefix(traces, req); err != nil {
			return err
		}
		traces = traces[batch.Start:batch.End]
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
		input.date, input.dateSource = e.toolGraphDate(bodies[0])
		input.alreadyCompleted = !slices.ContainsFunc(traces, func(t toolGraphTrace) bool {
			return !t.persisted() || t.documentID != batch.DocumentID
		})
		if !input.alreadyCompleted {
			return nil
		}
		input.indexed = slices.ContainsFunc(traces, func(t toolGraphTrace) bool {
			return t.state == ToolGraphStateIndexed
		})
		if e.unified {
			err = tx.QueryRowContext(ctx, "SELECT id FROM ops_records WHERE kind='tool_graph_job' AND scope_id=? AND ref_id=? AND status='committed'", ds, batch.DocumentID).Scan(&out.PipelineRunID)
			if isMissing(err) {
				return nil
			}
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT pipeline_run_id FROM extract_attempts
 WHERE attempt_id=? AND dataset_id=? AND mode='tool_graph' AND phase='committed'`, toolGraphAttemptID(batch.DocumentID), ds).Scan(&out.PipelineRunID)
		if isMissing(err) {
			return nil
		}
		return err
	})
	return input, err
}

func (e *Engine) toolGraphDate(trace RawEntryRow) (string, string) {
	if _, err := time.Parse(time.DateOnly, trace.ContextDate); err == nil {
		return trace.ContextDate, "session_date"
	}
	stamp, err := time.Parse(time.RFC3339Nano, trace.CreatedAt)
	if err != nil {
		stamp = time.Now()
	}
	return stamp.In(e.location).Format(time.DateOnly), "created_at"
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

// The caller holds the dataset lock. Model work runs between the staging and commit transactions.
func (e *Engine) runToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, model modelSnapshot, out *engine.ToolGraphBatchResult, cleanupOnFailure bool) (input toolGraphBatchInput, err error) {
	if e.unified {
		return e.v30RunToolGraphBatch(ctx, req, model, out)
	}
	input, err = e.readToolGraphBatch(ctx, req, out)
	if err != nil {
		return input, err
	}
	if input.alreadyCompleted {
		out.Outcome, out.WatermarkConfirmed, out.Skipped = "completed", true, !input.indexed
		return input, nil
	}

	runID := uuid.NewString()
	if err := e.stageToolGraphBatch(ctx, req, model, input, runID); err != nil {
		return input, err
	}
	calls := 0
	defer func() {
		if err != nil {
			err = errors.Join(err, e.failToolGraphBatch(ctx, req, calls, err, cleanupOnFailure))
		}
	}()
	graph, err := e.extractToolGraphFacts(ctx, req, model, input.text, &calls)
	if err != nil {
		return input, err
	}
	input.indexed = len(graph.Entities) > 0 || len(graph.Edges) > 0
	if err = e.commitToolGraphBatch(ctx, req, input, graph, calls); err != nil {
		return input, err
	}
	out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, runID, !input.indexed
	if input.indexed {
		e.wakeConflictRecovery()
	}
	return input, nil
}

func (e *Engine) stageToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, model modelSnapshot, input toolGraphBatchInput, runID string) error {
	ds, batch, stamp := req.Scope.DatasetID, req.Batch, nowText()
	ids := jsonList(input.ids)
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE raw_entries SET tool_graph_state='staged',tool_graph_doc_id=?,tool_graph_op_id=?,tool_graph_updated_at=?
 WHERE dataset_id=? AND kind='trace' AND id IN (SELECT value FROM json_each(?))
 AND (tool_graph_state='pending' OR (tool_graph_state='staged' AND tool_graph_doc_id=? AND tool_graph_op_id=?))`,
			batch.DocumentID, req.OperationID, stamp, ds, ids, batch.DocumentID, req.OperationID)
		if err := requireToolGraphRows(res, err, len(input.ids)); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,model_digest,pipeline_run_id,started_at)
 VALUES(?,?,'tool_graph',?,?,'engine_started',?,?,?)
 ON CONFLICT(attempt_id) DO UPDATE SET input_digest=excluded.input_digest,claimed_ids_json=excluded.claimed_ids_json,
 phase=excluded.phase,model_digest=excluded.model_digest,pipeline_run_id=excluded.pipeline_run_id,started_at=excluded.started_at,
 finished_at='',error_class='',error_message='',llm_calls=0,covered_entry_ids_json='[]',touched_doc_ids_json='[]'
 WHERE extract_attempts.dataset_id=excluded.dataset_id AND extract_attempts.mode=excluded.mode`,
			toolGraphAttemptID(batch.DocumentID), ds, contentHash(input.text), ids, model.ModelDigest, runID, stamp)
		return requireToolGraphRows(res, err, 1)
	})
}

func requireToolGraphRows(res sql.Result, err error, want int) error {
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err == nil && count != int64(want) {
		return toolGraphScopeChanged()
	}
	return err
}

func (e *Engine) failToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, calls int, cause error, cleanup bool) error {
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	class := extractErrorClass(engine.ExtractModeToolGraph, cause)
	_, err := e.store.Writer().ExecContext(finish, `UPDATE extract_attempts SET phase='failed',error_class=?,error_message=?,llm_calls=?,finished_at=?
 WHERE attempt_id=? AND dataset_id=? AND mode='tool_graph' AND phase='engine_started'`,
		class, class, calls, nowText(), toolGraphAttemptID(req.Batch.DocumentID), req.Scope.DatasetID)
	if cleanup {
		out := toolGraphBatchResult(req)
		err = errors.Join(err, e.cleanupToolGraphBatch(finish, req, &out))
	}
	return err
}

func (e *Engine) extractToolGraphFacts(ctx context.Context, req engine.ToolGraphBatchRequest, model modelSnapshot, text string, calls *int) (graph graphOutput, err error) {
	ds := req.Scope.DatasetID
	glossary, err := e.glossaryText(ctx, ds)
	if err != nil {
		return graph, err
	}
	input := fmt.Sprintf("ENTITY GLOSSARY\n%s\nDOC_ID: %s\nOUTPUT LANGUAGE: %s\nCONTENT\n%s", glossary, req.Batch.DocumentID, model.OutputLanguage, text)
	run := structuredRun{engine: e, model: model, calls: calls}
	if err := run.call(ctx, getPrompt("document_distill_and_graph"), input, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
		return graph, err
	}
	return graph, e.validateGraph(ctx, ds, graph, 1)
}

func (e *Engine) commitToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, input toolGraphBatchInput, graph graphOutput, calls int) error {
	ds, batch, stamp := req.Scope.DatasetID, req.Batch, nowText()
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		traces, err := e.readToolGraphTraces(ctx, tx, req.Scope, []string{batch.SessionID}, req.ExcludedEntryIDs)
		if err != nil {
			return err
		}
		if err := validateToolGraphBatchPrefix(traces, req); err != nil {
			return err
		}
		if !slices.Equal(input.ids, toolGraphTraceIDs(traces[batch.Start:batch.End])) {
			return toolGraphScopeChanged()
		}
		state, touched := ToolGraphStateSkipped, []string{}
		if input.indexed {
			if err := e.storeToolGraphDocument(ctx, tx, req, input, graph, stamp); err != nil {
				return err
			}
			state, touched = ToolGraphStateIndexed, []string{batch.DocumentID}
		}
		ids := jsonList(input.ids)
		res, err := tx.ExecContext(ctx, `UPDATE raw_entries SET tool_graph_state=?,tool_graph_updated_at=?
 WHERE dataset_id=? AND kind='trace' AND tool_graph_state='staged' AND tool_graph_doc_id=? AND tool_graph_op_id=?
 AND id IN (SELECT value FROM json_each(?))`, state, stamp, ds, batch.DocumentID, req.OperationID, ids)
		if err := requireToolGraphRows(res, err, len(input.ids)); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `UPDATE extract_attempts SET phase='committed',covered_entry_ids_json=?,touched_doc_ids_json=?,llm_calls=?,finished_at=?
 WHERE attempt_id=? AND dataset_id=? AND mode='tool_graph' AND phase='engine_started'`,
			ids, jsonList(touched), calls, stamp, toolGraphAttemptID(batch.DocumentID), ds)
		return requireToolGraphRows(res, err, 1)
	})
}

func (e *Engine) storeToolGraphDocument(ctx context.Context, tx *sql.Tx, req engine.ToolGraphBatchRequest, input toolGraphBatchInput, graph graphOutput, stamp string) error {
	ds, batch := req.Scope.DatasetID, req.Batch
	title := "Tool graph · " + clipped(batch.SessionID, 120)
	var body strings.Builder
	body.WriteString("## Tool graph\n\n")
	for _, entity := range graph.Entities {
		fmt.Fprintf(&body, "- %s (%s)", entity.Name, entity.Type)
		if entity.Summary != "" {
			fmt.Fprintf(&body, " — %s", entity.Summary)
		}
		body.WriteByte('\n')
	}
	for _, edge := range graph.Edges {
		fmt.Fprintf(&body, "- %s\n", edge.Fact)
	}
	body.WriteString("\n## Tool trace summary\n\n")
	body.WriteString(input.text)
	text := body.String()
	hash := contentHash(text)
	nodeSet := input.nodeSet
	if len(nodeSet) == 0 {
		nodeSet = toolGraphNodeSets(nil, req.NodeSet)
	}
	meta, err := marshalJSON(map[string]any{"node_set": nodeSet, "session_id": batch.SessionID})
	if err != nil {
		return err
	}
	if err := e.clearToolGraphDocumentIndex(ctx, tx, ds, batch.DocumentID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,session_id,effective_date,effective_date_src,
 extract_state,lifecycle_state,metadata_json,created_at,updated_at)
 VALUES(?,?,'memory',?,?,?,?,?,?,'extracted','active',?,?,?)
 ON CONFLICT(id) DO UPDATE SET title=excluded.title,content=excluded.content,content_hash=excluded.content_hash,
 session_id=excluded.session_id,effective_date=excluded.effective_date,effective_date_src=excluded.effective_date_src,
 extract_state='extracted',lifecycle_state='active',superseded_by_doc=NULL,index_revoked_at='',
 metadata_json=excluded.metadata_json,updated_at=excluded.updated_at
 WHERE documents.dataset_id=excluded.dataset_id AND documents.kind='memory'`,
		batch.DocumentID, ds, title, text, hash, batch.SessionID, input.date, input.dateSource, meta, stamp, stamp)
	if err := requireToolGraphRows(res, err, 1); err != nil {
		return err
	}
	for _, chunk := range SplitChunks(text) {
		chunk.DatasetID, chunk.DocumentID, chunk.Kind, chunk.Title = ds, batch.DocumentID, ChunkKindMemory, title
		if _, err := e.chunks.InsertTx(ctx, tx, chunk); err != nil {
			return err
		}
	}
	return storeGraph(ctx, tx, ds, batch.DocumentID, hash, input.date, graph, 0)
}

func (e *Engine) clearToolGraphDocumentIndex(ctx context.Context, tx *sql.Tx, ds, doc string) error {
	if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, doc); err != nil {
		return err
	}
	_, err := deleteGraphDocumentSources(ctx, tx, ds, doc)
	return err
}

func (e *Engine) cleanupToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest, out *engine.ToolGraphBatchResult) error {
	if e.unified {
		return e.v30CleanupToolGraph(ctx, req, out)
	}
	ds, batch, stamp := req.Scope.DatasetID, req.Batch, nowText()
	doc := batch.DocumentID
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			if errors.Is(err, engine.ErrDatasetNotProvisioned) {
				out.Outcome = "absent"
				return setToolGraphCleanupReceipt(out, 0, false, false)
			}
			return err
		}
		var confirmed, staged int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE tool_graph_state IN ('indexed','skipped')),
 count(*) FILTER (WHERE tool_graph_state='staged') FROM raw_entries WHERE dataset_id=? AND kind='trace' AND tool_graph_doc_id=?`,
			ds, doc).Scan(&confirmed, &staged); err != nil {
			return err
		}
		if staged == 0 {
			// The committed attempt survives deletion of the raw traces.
			var runID string
			err := tx.QueryRowContext(ctx, `SELECT pipeline_run_id FROM extract_attempts
 WHERE attempt_id=? AND dataset_id=? AND mode='tool_graph' AND phase='committed'`, toolGraphAttemptID(doc), ds).Scan(&runID)
			if err != nil && !isMissing(err) {
				return err
			}
			if err == nil || (confirmed > 0 && confirmed >= batch.End-batch.Start) {
				var docExists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM documents
 WHERE dataset_id=? AND id=? AND kind='memory' AND lifecycle_state='active')`, ds, doc).Scan(&docExists); err != nil {
					return err
				}
				out.Outcome, out.WatermarkConfirmed, out.PipelineRunID, out.Skipped = "completed", true, runID, !docExists
				return setToolGraphCleanupReceipt(out, 0, false, docExists)
			}
		}
		reverted, deleted, err := e.revertToolGraphBatch(ctx, tx, ds, doc, stamp)
		if err != nil {
			return err
		}
		out.Outcome = "absent"
		if reverted > 0 || deleted {
			out.Outcome = "deleted"
		}
		return setToolGraphCleanupReceipt(out, reverted, deleted, false)
	})
}

func (e *Engine) revertToolGraphBatch(ctx context.Context, tx *sql.Tx, ds, doc, stamp string) (int64, bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE raw_entries SET tool_graph_state='pending',tool_graph_doc_id='',tool_graph_op_id='',tool_graph_updated_at=?
 WHERE dataset_id=? AND kind='trace' AND tool_graph_doc_id=? AND tool_graph_state='staged'`, stamp, ds, doc)
	if err != nil {
		return 0, false, err
	}
	reverted, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM documents WHERE dataset_id=? AND id=? AND kind='memory')`, ds, doc).Scan(&found); err != nil {
		return 0, false, err
	}
	if found {
		if err := e.clearToolGraphDocumentIndex(ctx, tx, ds, doc); err != nil {
			return 0, false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET superseded_by_doc=NULL WHERE dataset_id=? AND superseded_by_doc=?`, ds, doc); err != nil {
			return 0, false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM documents WHERE dataset_id=? AND id=? AND kind='memory'`, ds, doc); err != nil {
			return 0, false, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE extract_attempts SET phase='failed',error_class='cancelled',finished_at=?
 WHERE dataset_id=? AND mode='tool_graph' AND phase IN ('engine_waiting','engine_started') AND attempt_id=?`,
		stamp, ds, toolGraphAttemptID(doc))
	return reverted, found, err
}

func setToolGraphCleanupReceipt(out *engine.ToolGraphBatchResult, reverted int64, deleted, dataRemaining bool) error {
	data, err := json.Marshal(map[string]any{"status": out.Outcome, "data_id": out.DocumentID, "dataset_id": out.DatasetID,
		"data_remaining": dataRemaining, "reverted_traces": reverted, "deleted_document": deleted})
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
	model = toolGraphLanguage(model, req.OutputLanguage)

	if err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error { return e.requireToolGraphDataset(ctx, tx, ds) }); err != nil {
		return out, err
	}
	if req.OnDispatched != nil {
		if err := req.OnDispatched(); err != nil {
			return out, err
		}
	}
	if req.OnEnginePhase != nil {
		if err := req.OnEnginePhase("engine_waiting"); err != nil {
			return out, err
		}
	}
	unlock, err := e.datasetLocks.acquire(ctx, ds)
	if err != nil {
		return out, err
	}
	defer unlock()
	reviews, covered, err := e.planToolGraphExtraction(ctx, req)
	if err != nil {
		return out, err
	}
	if req.OnEnginePhase != nil {
		if err := req.OnEnginePhase("engine_started"); err != nil {
			return out, err
		}
	}

	out = engine.ExtractResult{ModelDigest: model.ModelDigest, TouchedDocIDs: []string{}}
	for _, review := range reviews {
		if err := e.extractToolGraphSession(ctx, req.Scope, req.AttemptID, review, model, &out); err != nil {
			return out, err
		}
	}
	out.OK, out.CoveredEntryIDs = true, covered
	return out, nil
}

func (e *Engine) planToolGraphExtraction(ctx context.Context, req engine.ExtractRequest) (reviews []engine.ToolGraphSessionPreview, covered []string, err error) {
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := e.requireToolGraphDataset(ctx, tx, req.Scope.DatasetID); err != nil {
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
		input, err := e.runToolGraphBatch(ctx, run, model, &receipt, true)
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
