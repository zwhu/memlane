package native

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

var _ engine.ToolGraphPreviewer = (*Engine)(nil)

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
` + messageHashSQL + ` AS content_hash,delivery_purpose,
coalesce(json_extract(meta_json,'$.context_date'),'') AS context_date,
coalesce(json_extract(meta_json,'$.manual_requested_at'),'') AS manual_requested_at,
coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') AS tool_graph_state,
coalesce(json_extract(meta_json,'$.tool_graph.doc_id'),'') AS tool_graph_doc_id
FROM messages WHERE kind='capture_trace' AND archive_state='available' AND capture_phase='saved' AND entry_id<>''
) `
const scopedToolTraces = ` FROM tool_traces WHERE dataset_id=? AND (?='' OR user_id=?)
 AND (? OR session_id IN (SELECT value FROM json_each(?)))
 AND (? OR id NOT IN (SELECT value FROM json_each(?)))`

func toolTraceScopeArgs(scope engine.Scope, sessions, excluded []string) []any {
	return []any{scope.DatasetID, scope.UserID, scope.UserID, len(sessions) == 0, jsonList(sessions), len(excluded) == 0, jsonList(excluded)}
}

func readToolGraphTraces(ctx context.Context, tx *sql.Tx, scope engine.Scope, sessions, excluded []string, excludeArchiveOnly bool) ([]toolGraphTrace, error) {
	query := toolGraphReadPrefix + `SELECT id,content_hash,tool_graph_state,tool_graph_doc_id,session_id` + scopedToolTraces
	if excludeArchiveOnly {
		query += ` AND (delivery_purpose<>'archive_only' OR manual_requested_at<>'')`
	}
	return sqliteutil.Query(ctx, tx, func(rows *sql.Rows) (t toolGraphTrace, err error) {
		err = rows.Scan(&t.id, &t.hash, &t.state, &t.documentID, &t.sessionID)
		return
	}, query+` ORDER BY session_id,created_at,id`, toolTraceScopeArgs(scope, sessions, excluded)...)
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

func toolGraphSessions(traces []toolGraphTrace) iter.Seq[[]toolGraphTrace] {
	return func(yield func([]toolGraphTrace) bool) {
		for len(traces) > 0 {
			count := 1
			for count < len(traces) && traces[count].sessionID == traces[0].sessionID {
				count++
			}
			if !yield(traces[:count]) {
				return
			}
			traces = traces[count:]
		}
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
		traces, err := readToolGraphTraces(ctx, tx, req.Scope, req.SessionIDs, req.ExcludedEntryIDs, false)
		if err != nil {
			return err
		}
		bySession := make(map[string][]toolGraphTrace)
		for session := range toolGraphSessions(traces) {
			item := previewToolGraphSession(session)
			bySession[item.SessionID] = session
			out.Sessions = append(out.Sessions, item)
			if item.Pending > 0 {
				out.SessionCount++
				out.ToolSteps += item.Pending
			}
		}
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
				session, err = readToolGraphTraces(ctx, tx, req.Scope, []string{review.SessionID}, req.ExcludedEntryIDs, false)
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
	args := append(toolTraceScopeArgs(req.Scope, req.SessionIDs, req.ExcludedEntryIDs), jsonList(req.ExpectedEntryIDs))
	rows, err := tx.QueryContext(ctx, toolGraphReadPrefix+`SELECT id,tool_graph_state IN ('indexed','skipped')`+
		scopedToolTraces+` AND id IN (SELECT value FROM json_each(?))`, args...)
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

func toolGraphScopeChanged() error {
	return &engine.EngineError{StatusCode: 409, Code: "tool_graph_scope_changed", Message: "reviewed trace prefix changed", Err: engine.ErrConflict}
}

func extractionLanguage(model modelSnapshot, language string) modelSnapshot {
	model.OutputLanguage = cmp.Or(language, model.OutputLanguage, "简体中文")
	return model
}

func toolGraphTraceIDs(traces []toolGraphTrace) []string {
	ids := make([]string, len(traces))
	for i, trace := range traces {
		ids[i] = trace.id
	}
	return ids
}

func loadToolGraphBodies(ctx context.Context, tx *sql.Tx, ds string, traces []toolGraphTrace) ([]RawEntryRow, error) {
	return sqliteutil.Query(ctx, tx, func(rows *sql.Rows) (r RawEntryRow, err error) {
		var payload string
		if err = rows.Scan(&r.ID, &payload, &r.ContextDate, &r.CreatedAt); err != nil {
			return r, err
		}
		r.Kind = RawEntryKindTrace
		r.Payload, err = parseEntryPayload(r.Kind, payload)
		return
	}, toolGraphReadPrefix+`SELECT id,payload_json,context_date,created_at FROM tool_traces
 WHERE dataset_id=? AND kind='trace' AND id IN (SELECT value FROM json_each(?)) ORDER BY created_at,id`,
		ds, jsonList(toolGraphTraceIDs(traces)))
}

func formatToolGraphBatchText(session string, start int, traces []RawEntryRow) string {
	return fmt.Sprintf("Session %q · tool steps %d–%d\n\n%s", clipped(session, 120), start+1, start+len(traces), SummarizeTraces(traces))
}

func toolGraphNodeSets(bodies []RawEntryRow) []string {
	sets := []string{"tool_graph"}
	for _, body := range bodies {
		sets = append(sets, listField(body.Payload, "node_set")...)
		sets = append(sets, listField(body.Payload, "node_sets")...)
	}
	trimmed := sets[:0]
	for _, set := range sets {
		if set = strings.TrimSpace(set); set != "" && !strings.EqualFold(set, "uncategorized") {
			trimmed = append(trimmed, set)
		}
	}
	return uniqueStrings(trimmed)
}

type toolGraphSlice struct {
	sessionID        string
	start, end       int
	prefix, docID    string
	ids, nodeSet     []string
	text, date       string
	alreadyCompleted bool
}

func (e *Engine) nextToolGraphSlice(ctx context.Context, scope engine.Scope, review engine.ToolGraphSessionPreview, start int, excludeArchiveOnly bool) (s toolGraphSlice, ok bool, err error) {
	err = e.readTx(ctx, func(tx *sql.Tx) error {
		traces, err := readToolGraphTraces(ctx, tx, scope, []string{review.SessionID}, nil, excludeArchiveOnly)
		if err != nil {
			return err
		}
		if !reviewedToolGraphPrefix(traces, review) {
			return toolGraphScopeChanged()
		}
		start = max(start, contiguousPersistedPrefix(traces[:review.Total]), review.Persisted)
		if start >= review.Total {
			return nil
		}
		end := start + min(toolGraphBatchMaxTraces, review.Total-start)
		if i := slices.IndexFunc(traces[start+1:end], toolGraphTrace.persisted); i >= 0 {
			end = start + 1 + i
		}
		selected := traces[start:end]
		bodies, err := loadToolGraphBodies(ctx, tx, scope.DatasetID, selected)
		if err != nil {
			return err
		}
		var text string
		for {
			text = formatToolGraphBatchText(review.SessionID, start, bodies[:end-start])
			if len(text) <= toolGraphBatchMaxBytes || end-start == 1 {
				break
			}
			end--
		}
		selected, bodies = traces[start:end], bodies[:end-start]
		doc := uuid.NewSHA1(uuid.NameSpaceURL, fmt.Appendf(nil, "memlane:tool_graph:%s:%s:%d:%d:%s",
			scope.DatasetID, review.SessionID, start, end, contentHash(text))).String()
		s = toolGraphSlice{
			sessionID: review.SessionID, start: start, end: end,
			prefix: tracePrefixDigest(traces[:end]), docID: doc,
			ids: toolGraphTraceIDs(selected), nodeSet: toolGraphNodeSets(bodies),
			text: text, date: e.toolGraphDate(bodies[0]),
			alreadyCompleted: !slices.ContainsFunc(selected, func(t toolGraphTrace) bool {
				return !t.persisted() || t.documentID != doc
			}),
		}
		ok = true
		return nil
	})
	return s, ok, err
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

	if _, err := activeProjectID(ctx, e.store.Reader(), ds); err != nil {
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

	excludeArchiveOnly := len(req.ToolGraphScope) == 0
	out = engine.ExtractResult{ModelDigest: model.ModelDigest, TouchedDocIDs: []string{}}
	for _, review := range reviews {
		if err := authorizeExtractWork(ctx, req); err != nil {
			return out, err
		}
		if err := e.extractToolGraphSession(ctx, req.Scope, req.AttemptID, review, model, excludeArchiveOnly, &out); err != nil {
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
		traces, err := readToolGraphTraces(ctx, tx, req.Scope, sessions, nil, len(req.ToolGraphScope) == 0)
		if err != nil {
			return err
		}
		bySession := make(map[string][]toolGraphTrace)
		for session := range toolGraphSessions(traces) {
			bySession[session[0].sessionID] = session
			if len(req.ToolGraphScope) == 0 {
				reviews = append(reviews, previewToolGraphSession(session))
			}
		}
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

func (e *Engine) extractToolGraphSession(ctx context.Context, scope engine.Scope, operationID string, review engine.ToolGraphSessionPreview, model modelSnapshot, excludeArchiveOnly bool, out *engine.ExtractResult) error {
	for start := review.Persisted; start < review.Total; {
		slice, ok, err := e.nextToolGraphSlice(ctx, scope, review, start, excludeArchiveOnly)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		opID := cmp.Or(operationID, "direct:"+slice.docID)
		runID, indexed, err := e.commitToolGraphSlice(ctx, scope, review, opID, slice, model, excludeArchiveOnly)
		if err != nil {
			return err
		}
		if runID != "" {
			out.PipelineRunID = runID
		}
		if indexed {
			out.TouchedDocIDs = append(out.TouchedDocIDs, slice.docID)
		}
		start = slice.end
	}
	return nil
}

func (e *Engine) commitToolGraphSlice(ctx context.Context, scope engine.Scope, review engine.ToolGraphSessionPreview, operationID string, slice toolGraphSlice, model modelSnapshot, excludeArchiveOnly bool) (string, bool, error) {
	if slice.alreadyCompleted {
		return "", false, nil
	}
	ds, doc := scope.DatasetID, slice.docID
	runID, stamp := uuid.NewString(), nowText()
	calls := 0
	run := structuredRun{provider: e.completionProvider(model.config), model: model, calls: &calls}
	graph, err := e.extractDocumentGraph(ctx, run, ds, slice.text, nil)
	if err != nil {
		return "", false, err
	}
	indexed := len(graph.Edges) > 0
	err = e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		traces, err := readToolGraphTraces(ctx, tx, scope, []string{slice.sessionID}, nil, excludeArchiveOnly)
		if err != nil {
			return err
		}
		if slice.end > len(traces) || tracePrefixDigest(traces[:slice.end]) != slice.prefix || !reviewedToolGraphPrefix(traces, review) {
			return toolGraphScopeChanged()
		}
		selected := traces[slice.start:slice.end]
		if !slices.Equal(toolGraphTraceIDs(selected), slice.ids) || slices.ContainsFunc(selected, toolGraphTrace.persisted) {
			return toolGraphScopeChanged()
		}
		state := ToolGraphStateSkipped
		if indexed {
			state = ToolGraphStateIndexed
			hash := contentHash(slice.text)
			meta := jsonList(map[string]any{"node_set": slice.nodeSet, "extract_state": "extracted", "origin_channel": "tool_graph"})
			memory := memoryWrite{
				id: doc, dataset: ds, kind: "memory", title: "Tool graph", content: slice.text,
				hash: hash, session: slice.sessionID, date: slice.date, sources: slice.ids,
				metadata: meta, stamp: stamp,
			}
			if err := memory.insert(ctx, tx); err != nil {
				return err
			}
			if err := storeGraph(ctx, tx, ds, doc, hash, slice.date, graph, 0); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
VALUES(?,'tool_graph_job',?,?,?,'committed',json_object('indexed',?,'model_calls',?),?,?)`, runID, ds, slice.sessionID, doc, indexed, calls, stamp, stamp); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_set(meta_json,'$.tool_graph',json_object('state',?,'doc_id',?,'op_id',?,'updated_at',?)),updated_at=?
WHERE dataset_id=? AND session_id=? AND kind='capture_trace' AND archive_state='available' AND `+scopedMessageUserSQL+` AND entry_id IN (SELECT value FROM json_each(?))`,
			state, doc, operationID, stamp, stamp, ds, slice.sessionID, scope.UserID, scope.UserID, jsonList(slice.ids))
		return requireAffectedRows(res, err, len(slice.ids), toolGraphScopeChanged())
	})
	return runID, indexed, err
}
