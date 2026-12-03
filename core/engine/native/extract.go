// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43.
// See prompts/NOTICE for upstream files and modifications.

package native

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

//go:embed prompts/*.txt
var promptFiles embed.FS

var (
	_ SessionEntryCoverageReader = (*Engine)(nil)
	_ Extractor                  = (*Engine)(nil)
)

type extractTask struct{ cancel context.CancelFunc }

type keyedLocks struct {
	mu    sync.Mutex
	slots map[string]*lockSlot
}
type lockSlot struct {
	token chan struct{}
	refs  int
}

func (locks *keyedLocks) acquire(ctx context.Context, key string) (func(), error) {
	locks.mu.Lock()
	if locks.slots == nil {
		locks.slots = make(map[string]*lockSlot)
	}
	slot := locks.slots[key]
	if slot == nil {
		slot = &lockSlot{token: make(chan struct{}, 1)}
		locks.slots[key] = slot
	}
	slot.refs++
	locks.mu.Unlock()
	releaseRef := func() {
		locks.mu.Lock()
		defer locks.mu.Unlock()
		slot.refs--
		if slot.refs == 0 {
			delete(locks.slots, key)
		}
	}
	select {
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	case slot.token <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-slot.token
			releaseRef()
			return nil, err
		}
		return func() { <-slot.token; releaseRef() }, nil
	}
}

func (e *Engine) admitExtraction(ctx context.Context, expected string) (context.Context, modelSnapshot, func(), error) {
	e.modelMu.Lock()
	defer e.modelMu.Unlock()
	if e.modelClosing {
		return nil, modelSnapshot{}, nil, ErrEngineClosed
	}
	if e.draining {
		return nil, modelSnapshot{}, nil, &engine.EngineError{StatusCode: 409, Code: "generation_handoff_in_progress", Message: "model handoff in progress", Err: engine.ErrConflict}
	}
	if e.model.Mode == "ready" && len(e.model.config) == 0 {
		return nil, modelSnapshot{}, nil, &engine.EngineError{
			StatusCode: 503,
			Code:       "generation_not_configured",
			Message:    "model runtime configuration not hydrated",
			Err:        engine.ErrUnavailable,
		}
	}
	if expected != "" && e.model.ModelDigest != expected {
		return nil, modelSnapshot{}, nil, engine.ErrModelDigestMismatch
	}
	child, cancel := context.WithCancel(ctx)
	task := &extractTask{cancel: cancel}
	e.activeTasks[task] = struct{}{}
	return child, e.model, func() {
		cancel()
		e.modelMu.Lock()
		defer e.modelMu.Unlock()
		delete(e.activeTasks, task)
		e.drainCond.Broadcast()
	}, nil
}

func extractionDigest(req engine.ExtractRequest) string {
	fields := []any{req.Scope.DatasetID, req.Mode}
	for _, ids := range [][]string{req.ExpectedEntryIDs, req.DocIDs, req.SessionIDs} {
		sorted := append([]string{}, ids...)
		slices.Sort(sorted)
		fields = append(fields, sorted)
	}
	return contentHash(jsonList(fields))
}

func (e *Engine) replayExtraction(ctx context.Context, id, digest string) (out engine.ExtractResult, err error) {
	var phase, previous, covered, touched string
	err = e.store.Reader().QueryRowContext(ctx, `SELECT phase,input_digest,covered_entry_ids_json,touched_doc_ids_json,model_digest,pipeline_run_id
 FROM extract_attempts WHERE attempt_id=?`, id).Scan(&phase, &previous, &covered, &touched, &out.ModelDigest, &out.PipelineRunID)
	if isMissing(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if previous != digest {
		return out, engine.ErrConflict
	}
	if phase != "committed" {
		return engine.ExtractResult{}, nil
	}
	out.OK = true
	err = errors.Join(json.Unmarshal([]byte(covered), &out.CoveredEntryIDs), json.Unmarshal([]byte(touched), &out.TouchedDocIDs))
	return out, err
}

func (e *Engine) Extract(ctx context.Context, req engine.ExtractRequest) (out engine.ExtractResult, err error) {
	switch req.Mode {
	case engine.ExtractModeToolGraph:
		return e.extractToolGraph(ctx, req)
	case engine.ExtractModeSessions, engine.ExtractModeDocuments, engine.ExtractModeConflictReview:
	default:
		return out, engine.ErrInvalidArgument
	}
	if strings.TrimSpace(req.Scope.DatasetID) == "" {
		return out, engine.ErrInvalidArgument
	}
	ctx, model, done, err := e.admitExtraction(ctx, req.ExpectedModelDigest)
	if err != nil {
		return out, err
	}
	defer done()
	if req.OutputLanguage != "" {
		model.OutputLanguage = req.OutputLanguage
	}
	if model.OutputLanguage == "" {
		model.OutputLanguage = "简体中文"
	}

	ds := req.Scope.DatasetID
	id := req.AttemptID
	if id == "" {
		id = uuid.NewString()
	}
	digest := extractionDigest(req)
	unlockAttempt, err := e.attemptLocks.acquire(ctx, id)
	if err != nil {
		return out, err
	}
	defer unlockAttempt()
	if out, err = e.replayExtraction(ctx, id, digest); err != nil || out.OK {
		return out, err
	}
	// Load the persisted preference before a retry can reset its own receipt.
	if req.Mode == engine.ExtractModeSessions {
		if _, err := e.prefersSplitSchema(ctx, model.ModelDigest); err != nil {
			return out, err
		}
	}
	if req.OnDispatched != nil {
		if err = req.OnDispatched(); err != nil {
			return out, err
		}
	}
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			if req.Mode == engine.ExtractModeDocuments && len(req.DocIDs) > 0 && errors.Is(err, engine.ErrDatasetNotProvisioned) {
				return engine.ErrNotFound
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,model_digest,started_at)
  VALUES(?,?,?,?,?,'engine_waiting',?,?) ON CONFLICT(attempt_id) DO UPDATE SET phase='engine_waiting',started_at=excluded.started_at,
  model_digest=excluded.model_digest,pipeline_run_id='',finished_at='',error_class='',error_message='',llm_calls=0`,
			id, ds, req.Mode, digest, jsonList(req.ExpectedEntryIDs), model.ModelDigest, nowText())
		return err
	})
	if err != nil {
		return out, err
	}
	calls := 0
	var discoveredSplit bool
	defer func() {
		if err == nil {
			return
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		class := extractErrorClass(req.Mode, err)
		_, persistErr := e.store.Writer().ExecContext(persist, `UPDATE extract_attempts SET phase='failed',error_class=?,error_message=?,llm_calls=?,finished_at=? WHERE attempt_id=? AND phase IN ('engine_waiting','engine_started')`, class, class, calls, nowText(), id)
		if discoveredSplit {
			persistErr = errors.Join(persistErr, persistSplitSchema(persist, e.store.Writer(), ds, model.ModelDigest))
		}
		err = errors.Join(err, persistErr)
	}()
	phase := func(value string) error {
		if req.OnEnginePhase != nil {
			return req.OnEnginePhase(value)
		}
		return nil
	}
	if err = phase("engine_waiting"); err != nil {
		return out, err
	}
	unlockDataset, err := e.datasetLocks.acquire(ctx, ds)
	if err != nil {
		return out, err
	}
	defer unlockDataset()
	if out, err = e.replayExtraction(ctx, id, digest); err != nil || out.OK {
		return out, err
	}
	out = engine.ExtractResult{ModelDigest: model.ModelDigest, PipelineRunID: uuid.NewString(), TouchedDocIDs: []string{}}
	if _, err = e.store.Writer().ExecContext(ctx, `UPDATE extract_attempts SET phase='engine_started',pipeline_run_id=? WHERE attempt_id=?`, out.PipelineRunID, id); err != nil {
		return out, err
	}
	if err = phase("engine_started"); err != nil {
		return out, err
	}

	run := structuredRun{engine: e, model: model, calls: &calls}
	var modelErr error
	var sessions []sessionOutput
	var docs []documentOutput
	var review conflictReviewPlan
	switch req.Mode {
	case engine.ExtractModeSessions:
		sessions, discoveredSplit, modelErr, err = e.distillSessions(ctx, req, run)
	case engine.ExtractModeDocuments:
		docs, err = e.extractDocuments(ctx, req, run)
	case engine.ExtractModeConflictReview:
		review, err = e.planConflictReview(ctx, ds, run)
		modelErr = review.err
	}
	if err != nil {
		return out, err
	}
	if err = ctx.Err(); err != nil {
		return out, err
	}

	var nextRetries int
	var exhausted bool
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if review.write {
			var err error
			nextRetries, exhausted, err = applyConflictReviewTx(ctx, tx, ds, review)
			if err != nil {
				return err
			}
		}
		for _, result := range sessions {
			if err := e.commitSessionWindow(ctx, tx, ds, id, result, &out); err != nil {
				return err
			}
		}
		for _, doc := range docs {
			var currentHash string
			err := tx.QueryRowContext(ctx, `SELECT content_hash FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active'`, ds, doc.id).Scan(&currentHash)
			if isMissing(err) {
				return engine.ErrNotFound
			}
			if err != nil {
				return err
			}
			if currentHash != doc.hash {
				return &engine.EngineError{StatusCode: 409, Code: "content_hash_mismatch", Message: "file content changed during extraction", Err: engine.ErrConflict}
			}
			for _, result := range doc.graphs {
				if err := storeGraph(ctx, tx, ds, doc.id, doc.hash, doc.date, result, 0); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET extract_state='extracted' WHERE dataset_id=? AND id=? AND content_hash=? AND lifecycle_state='active'`, ds, doc.id, doc.hash); err != nil {
				return err
			}
			if err := markGraphDirty(ctx, tx, ds); err != nil {
				return err
			}
			out.TouchedDocIDs = append(out.TouchedDocIDs, doc.id)
		}
		if discoveredSplit {
			if err := persistSplitSchema(ctx, tx, ds, model.ModelDigest); err != nil {
				return err
			}
		}
		if modelErr != nil {
			class := extractErrorClass(req.Mode, modelErr)
			_, err := tx.ExecContext(ctx, `UPDATE extract_attempts SET phase='failed',error_class=?,error_message=?,llm_calls=?,finished_at=? WHERE attempt_id=?`,
				class, class, calls, nowText(), id)
			return err
		}
		slices.Sort(out.CoveredEntryIDs)
		_, err := tx.ExecContext(ctx, `UPDATE extract_attempts SET phase='committed',covered_entry_ids_json=?,touched_doc_ids_json=?,llm_calls=?,finished_at=? WHERE attempt_id=?`,
			jsonList(out.CoveredEntryIDs), jsonList(out.TouchedDocIDs), calls, nowText(), id)
		return err
	})
	if err != nil {
		return engine.ExtractResult{}, err
	}
	discoveredSplit = false // The transaction persisted the marker.
	if review.write {
		e.setConflictRetryCount(ds, nextRetries)
	}
	if (req.Mode == engine.ExtractModeConflictReview && modelErr != nil && !exhausted) ||
		(req.Mode == engine.ExtractModeDocuments && len(docs) > 0) {
		e.wakeConflictRecovery()
	}
	if modelErr != nil {
		return engine.ExtractResult{}, modelErr
	}
	out.OK = true
	if e.embedder != nil && len(out.TouchedDocIDs) > 0 && (req.Mode == engine.ExtractModeSessions || req.Mode == engine.ExtractModeDocuments) {
		e.scheduleBackfill(ds)
	}
	return out, nil
}

func extractErrorClass(mode engine.ExtractMode, err error) string {
	var schema *schemaError
	switch {
	case errors.As(err, &schema):
		return schema.code
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, engine.ErrNotFound):
		if mode == engine.ExtractModeDocuments {
			return "missing_documents"
		}
		return "missing_raw_entries"
	case errors.Is(err, ErrCompleterUnavailable):
		return "model_unavailable"
	default:
		return "extract_failed"
	}
}

func (e *Engine) ConfirmSessionEntryCoverage(ctx context.Context, req engine.ExtractRequest) ([]string, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	ds := req.Scope.DatasetID
	rows, err := e.store.Reader().QueryContext(ctx, `SELECT raw_entry_id FROM extract_attempt_entries ee JOIN extract_attempts a USING(attempt_id)
 WHERE a.dataset_id=? AND ee.dataset_id=a.dataset_id AND a.phase='committed' AND ee.outcome IN ('accepted','reviewed_empty')
 AND ee.raw_entry_id IN (SELECT value FROM json_each(?))
 UNION SELECT id FROM raw_entries WHERE dataset_id=? AND distill_state IN ('accepted','reviewed_empty') AND id IN (SELECT value FROM json_each(?)) ORDER BY 1`,
		ds, jsonList(req.ExpectedEntryIDs), ds, jsonList(req.ExpectedEntryIDs))
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err })
}

type structuredRun struct {
	engine *Engine
	model  modelSnapshot
	calls  *int
}

func (r structuredRun) call(ctx context.Context, prompt, input, name string, schema json.RawMessage, target any) error {
	req, err := configuredCompletion(r.model, []CompletionMessage{{Role: "system", Content: prompt}, {Role: "user", Content: input}}, name, schema)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	(*r.calls)++
	res, err := r.engine.complete(ctx, req)
	if err != nil {
		return err
	}
	return decodeStructured(res.Content, schema, target)
}

func decodeStructured(raw string, schema json.RawMessage, target any) error {
	var data any
	var shape schemaShape
	if json.Unmarshal([]byte(raw), &data) != nil || json.Unmarshal(schema, &shape) != nil || !shape.valid(data) || json.Unmarshal([]byte(raw), target) != nil {
		return &schemaError{"completion_schema_invalid"}
	}
	return nil
}

type schemaShape struct {
	Type       string
	Properties map[string]schemaShape
	Items      *schemaShape
	Required   []string
	Enum       []string
}

func (s schemaShape) valid(value any) bool {
	switch s.Type {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok || len(fields) != len(s.Required) {
			return false
		}
		for _, key := range s.Required {
			field, found := fields[key]
			if !found || !s.Properties[key].valid(field) {
				return false
			}
		}
		return true
	case "array":
		list, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range list {
			if !s.Items.valid(item) {
				return false
			}
		}
		return true
	case "string":
		text, ok := value.(string)
		return ok && (len(s.Enum) == 0 || slices.Contains(s.Enum, text))
	case "number", "integer":
		_, ok := value.(float64)
		return ok // Typed unmarshalling enforces integer ranges and rejects fractions.
	}
	return false
}

func getPrompt(name string) string {
	data, err := promptFiles.ReadFile("prompts/" + name + ".txt")
	if err != nil {
		panic(err)
	}
	return string(data)
}

type lessonOutput struct {
	Title         string         `json:"title"`
	Statement     string         `json:"statement"`
	WhyLearned    string         `json:"why_learned"`
	Type          string         `json:"lesson_type"`
	StateKey      string         `json:"state_key"`
	Sources       []string       `json:"source_entry_ids"`
	SourcePhrases []SourcePhrase `json:"source_phrases,omitempty"`
}
type entityOutput struct {
	Name    string   `json:"name"`
	Type    string   `json:"entity_type"`
	Summary string   `json:"summary"`
	Aliases []string `json:"aliases"`
}
type edgeOutput struct {
	LessonIndex int    `json:"lesson_index"`
	SrcName     string `json:"src_name"`
	SrcType     string `json:"src_type"`
	DstName     string `json:"dst_name"`
	DstType     string `json:"dst_type"`
	Rel         string `json:"rel"`
	Fact        string `json:"fact_text"`
}
type graphOutput struct {
	Entities []entityOutput `json:"entities"`
	Edges    []edgeOutput   `json:"edges"`
}
type distillOutput struct {
	Lessons []lessonOutput `json:"lessons"`
	graphOutput
}
type sessionOutput struct {
	session string
	window  BudgetWindow
	qaIDs   map[string]string
	result  distillOutput
	outcome DistillState
}
type documentOutput struct {
	id, hash, date string
	graphs         []graphOutput
}

func (e *Engine) readSessionEntries(ctx context.Context, req engine.ExtractRequest) ([]RawEntryRow, []RawEntryRow, error) {
	expected := make(map[string]struct{}, len(req.ExpectedEntryIDs))
	for _, id := range req.ExpectedEntryIDs {
		expected[id] = struct{}{}
	}
	var claimed, qa []RawEntryRow
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,dataset_id,session_id,user_id,agent_id,kind,content_hash,payload_json,context_date,distill_state,created_at
  FROM raw_entries WHERE dataset_id=? AND (?='' OR user_id=?)
  AND (? OR session_id IN (SELECT value FROM json_each(?))) AND (
  (? AND id IN (SELECT value FROM json_each(?))) OR (NOT ? AND kind='qa' AND distill_state IN ('pending','deferred_overflow','model_failed')))`,
			req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, len(req.SessionIDs) == 0, jsonList(req.SessionIDs), len(req.ExpectedEntryIDs) > 0, jsonList(req.ExpectedEntryIDs), len(req.ExpectedEntryIDs) > 0)
		if err != nil {
			return err
		}
		claimed, err = collectRows(rows, scanRawEntry)
		if err != nil {
			return err
		}
		for _, entry := range claimed {
			delete(expected, entry.ID)
		}
		if len(expected) > 0 {
			return fmt.Errorf("%w: missing expected raw entries", engine.ErrNotFound)
		}
		if len(claimed) == 0 {
			return nil
		}
		var sessions []string
		for _, entry := range claimed {
			sessions = append(sessions, entry.SessionID)
		}
		rows, err = tx.QueryContext(ctx, `SELECT id,dataset_id,session_id,user_id,agent_id,kind,content_hash,payload_json,context_date,distill_state,created_at
  FROM raw_entries WHERE dataset_id=? AND kind='qa' AND (?='' OR user_id=?) AND session_id IN (SELECT value FROM json_each(?))`,
			req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, jsonList(sessions))
		if err != nil {
			return err
		}
		qa, err = collectRows(rows, scanRawEntry)
		return err
	})
	return claimed, qa, err
}
func scanRawEntry(rows *sql.Rows) (RawEntryRow, error) {
	var row RawEntryRow
	var payload string
	err := rows.Scan(&row.ID, &row.DatasetID, &row.SessionID, &row.UserID, &row.AgentID, &row.Kind, &row.ContentHash, &payload, &row.ContextDate, &row.DistillState, &row.CreatedAt)
	if err == nil {
		row.Payload, err = parsePayload(payload)
	}
	return row, err
}

func (e *Engine) distillSessions(ctx context.Context, req engine.ExtractRequest, run structuredRun) ([]sessionOutput, bool, error, error) {
	var discoveredSplit bool
	claimed, qa, err := e.readSessionEntries(ctx, req)
	if err != nil {
		return nil, discoveredSplit, nil, err
	}
	bySession := map[string][]RawEntryRow{}
	var sessionIDs []string
	for _, row := range sortedEntries(claimed) {
		if len(bySession[row.SessionID]) == 0 {
			sessionIDs = append(sessionIDs, row.SessionID)
		}
		bySession[row.SessionID] = append(bySession[row.SessionID], row)
	}
	var results []sessionOutput
	var lastFailure error
	windowsRun := 0
	ds := req.Scope.DatasetID
	glossary, err := e.glossaryText(ctx, ds)
	if err != nil {
		return nil, discoveredSplit, nil, err
	}
	for _, session := range sessionIDs {
		rows := bySession[session]
		var ids []string
		hasQA := false
		for _, entry := range rows {
			ids = append(ids, entry.ID)
			hasQA = hasQA || entry.Kind == RawEntryKindQA
		}
		first := eventTime(rows[0])
		var leadIn *RawEntryRow
		for _, entry := range sortedEntries(qa) {
			if entry.SessionID != session {
				continue
			}
			if !hasQA {
				rows = append(rows, entry)
				continue
			}
			if (entry.DistillState == DistillAccepted || entry.DistillState == DistillReviewedEmpty) && eventTime(entry).Before(first) && !slices.Contains(ids, entry.ID) {
				leadIn = &entry
			}
		}
		turns := BuildTurns(rows)
		if leadIn != nil {
			turns = append(BuildTurns([]RawEntryRow{*leadIn}), turns...)
		}
		maxWindows := 0
		if len(req.ExpectedEntryIDs) == 0 {
			maxWindows = maxWindowsPerRun - windowsRun
			if maxWindows == 0 {
				results = append(results, sessionOutput{session: session, window: BudgetWindow{ClaimedEntryIDs: ids}, outcome: DistillDeferredOverflow})
				continue
			}
		}
		windows, deferred := PackBudgetWindows(turns, ids, maxWindows)
		qaIDs := map[string]string{}
		for _, turn := range turns {
			qaIDs[turn.QAEntryID] = turn.QAID
			for _, trace := range turn.Traces {
				qaIDs[trace.ID] = turn.QAID
			}
		}
		sourceTexts := buildSourceEntryTexts(rows)
		for _, window := range windows {
			windowsRun++
			similar, err := e.similarLessons(ctx, ds, window.FormattedText)
			if err != nil {
				return nil, discoveredSplit, nil, err
			}
			result := sessionOutput{session: session, window: window, qaIDs: qaIDs}
			var discovered bool
			result.result, discovered, err = e.distillWindow(ctx, run, ds, glossary, similar, window, sourceTexts)
			discoveredSplit = discoveredSplit || discovered
			if err != nil {
				if ctx.Err() != nil {
					return nil, discoveredSplit, nil, ctx.Err()
				}
				if lastFailure == nil {
					lastFailure = err
				}
				continue
			}
			results = append(results, result)
		}
		if len(deferred) > 0 {
			results = append(results, sessionOutput{session: session, window: BudgetWindow{ClaimedEntryIDs: deferred}, outcome: DistillDeferredOverflow})
		}
	}
	if lastFailure != nil {
		return nil, discoveredSplit, lastFailure, nil
	}
	return results, discoveredSplit, lastFailure, nil
}

func (e *Engine) glossaryText(ctx context.Context, ds string) (string, error) {
	var text strings.Builder
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		entries, err := queryGlossary(ctx, tx, ds, "", 20)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			fmt.Fprintf(&text, "[%s] %s (%s)\n", entry.ID, entry.Name, entry.Type)
		}
		return nil
	})
	return text.String(), err
}

func (e *Engine) similarLessons(ctx context.Context, ds, text string) (string, error) {
	query := CompileFTSQuery(clipped(text, 2000))
	if query.Match == "" {
		return "", nil
	}
	rows, err := e.store.Reader().QueryContext(ctx, `WITH matches AS MATERIALIZED (
 SELECT d.id,d.lesson_type,d.state_key,substr(d.content,1,800) AS body,rank
 FROM chunks_fts JOIN chunks c ON c.id=chunks_fts.rowid JOIN documents d ON d.dataset_id=c.dataset_id AND d.id=c.document_id
 WHERE chunks_fts MATCH ? AND c.dataset_id=? AND d.kind='memory' AND d.lifecycle_state='active'
 ) SELECT id,lesson_type,state_key,body FROM matches GROUP BY id ORDER BY MIN(rank),id LIMIT 5`, query.Match, ds)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var result strings.Builder
	for rows.Next() {
		var id, kind, key, body string
		if err := rows.Scan(&id, &kind, &key, &body); err != nil {
			return "", err
		}
		fmt.Fprintf(&result, "[%s] %s %s %s\n", id, kind, key, body)
	}
	return result.String(), rows.Err()
}

const schemaSplitFallbackClass = "schema_split_fallback"

const splitSchemaAttemptPrefix = "internal:split_schema:"

func isCombinedSchemaRejection(err error) bool {
	var schema *schemaError
	if errors.As(err, &schema) {
		switch schema.code {
		case "completion_schema_unsupported", "completion_schema_invalid", "completion_response_invalid":
			return true
		}
		return false
	}
	return isSchemaRejection(completionErrorCode(err))
}

func persistSplitSchema(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, ds, modelDigest string) error {
	stamp := nowText()
	_, err := exec.ExecContext(ctx, `INSERT OR IGNORE INTO extract_attempts(
		attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,model_digest,error_class,started_at,finished_at
	) VALUES(?,?,'sessions',?,'[]','committed',?,?,?,?)`,
		splitSchemaAttemptPrefix+modelDigest, ds, schemaSplitFallbackClass, modelDigest, schemaSplitFallbackClass, stamp, stamp)
	return err
}

func (e *Engine) prefersSplitSchema(ctx context.Context, modelDigest string) (bool, error) {
	if e.useSplitSchema(modelDigest) {
		return true, nil
	}
	var split bool
	err := e.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM extract_attempts WHERE attempt_id=? OR (model_digest=? AND error_class=?))", splitSchemaAttemptPrefix+modelDigest, modelDigest, schemaSplitFallbackClass).Scan(&split)
	if err == nil && split {
		e.markSplitSchema(modelDigest)
	}
	return split, err
}

func (e *Engine) distillWindow(ctx context.Context, run structuredRun, ds, glossary, similar string, window BudgetWindow, sourceTexts map[string]sourceEntryTexts) (distillOutput, bool, error) {
	prompt := strings.ReplaceAll(getPrompt("coding_distill_and_graph"), "{{OUTPUT_LANGUAGE}}", run.model.OutputLanguage)
	input := fmt.Sprintf("ENTITY GLOSSARY\n%s\nSIMILAR EXISTING LESSONS\n%s\nLEAD-IN CONTEXT (READ-ONLY)\n%s\nSESSION WINDOW\n%s\nCLAIMED ENTRY IDS\n%s",
		glossary, similar, window.LeadInContext, window.FormattedText, jsonList(window.ClaimedEntryIDs))
	var result distillOutput
	var discoveredSplit bool
	split, err := e.prefersSplitSchema(ctx, run.model.ModelDigest)
	if err != nil {
		return distillOutput{}, discoveredSplit, err
	}
	if !split {
		err := run.call(ctx, prompt, input, "CodingDistillAndGraph", CodingDistillAndGraphSchema, &result)
		if err == nil {
			err = e.validateDistillation(ctx, ds, &result, window, sourceTexts)
			return result, false, err
		}
		if !isCombinedSchemaRejection(err) {
			return distillOutput{}, false, err
		}
		e.markSplitSchema(run.model.ModelDigest)
		discoveredSplit = true
		result = distillOutput{}
	}
	if err := run.call(ctx, prompt+"\n本次只输出 lessons。", input, "CodingDistillOnly", CodingDistillOnlySchema, &result); err != nil {
		return distillOutput{}, discoveredSplit, err
	}
	if err := validateLessons(result.Lessons, window.ClaimedEntryIDs, sourceTexts); err != nil {
		return distillOutput{}, discoveredSplit, err
	}
	if len(result.Lessons) == 0 {
		return result, discoveredSplit, nil
	}
	graphInput := "ENTITY GLOSSARY\n" + glossary + "\nLESSONS (zero-based)\n" + jsonList(result.Lessons)
	err = run.call(ctx, prompt+"\n本次只根据已提炼的 lessons 输出 entities 和 edges。", graphInput, "GraphExtraction", sessionGraphSchema, &result.graphOutput)
	if err == nil {
		err = e.validateDistillation(ctx, ds, &result, window, sourceTexts)
	}
	return result, discoveredSplit, err
}

func isSchemaRejection(code string) bool {
	return strings.HasSuffix(code, "_schema_failed") ||
		strings.HasSuffix(code, "_schema_invalid") ||
		strings.HasSuffix(code, "_schema_unsupported")
}

func completionErrorCode(err error) string {
	var remote *engine.EngineError
	if errors.As(err, &remote) {
		return remote.Code
	}
	return err.Error()
}
func validateLessons(lessons []lessonOutput, claimed []string, sourceTexts map[string]sourceEntryTexts) error {
	for i := range lessons {
		l := &lessons[i]
		if strings.TrimSpace(l.Title) == "" || strings.TrimSpace(l.Statement) == "" || len(l.Sources) == 0 {
			return &schemaError{"lesson_invalid"}
		}
		for _, id := range l.Sources {
			if !slices.Contains(claimed, id) {
				return &schemaError{"lesson_source_invalid"}
			}
		}
		switch l.Type {
		case "state", "pitfall":
			l.StateKey = strings.ToLower(strings.TrimSpace(l.StateKey))
			if l.Type == "state" && l.StateKey == "" {
				return &schemaError{"lesson_state_key_required"}
			}
		case "convention", "location", "change", "constraint", "other":
			l.StateKey = ""
		default:
			return &schemaError{"lesson_type_invalid"}
		}
		l.SourcePhrases, _ = verifySourcePhrases(l.SourcePhrases, claimed, l.Sources, sourceTexts)
	}
	return nil
}
func (e *Engine) validateDistillation(ctx context.Context, ds string, result *distillOutput, window BudgetWindow, sourceTexts map[string]sourceEntryTexts) error {
	if err := validateLessons(result.Lessons, window.ClaimedEntryIDs, sourceTexts); err != nil {
		return err
	}
	return e.validateGraph(ctx, ds, result.graphOutput, len(result.Lessons))
}
func entityKey(name, kind string) [2]string { return [2]string{NormalizeText(name), kind} }

func (e *Engine) validateGraph(ctx context.Context, ds string, g graphOutput, lessonCount int) error {
	emitted := map[[2]string]bool{}
	for _, entity := range g.Entities {
		key := entityKey(entity.Name, entity.Type)
		if key[0] == "" || strings.TrimSpace(key[1]) == "" {
			return &schemaError{"graph_entity_invalid"}
		}
		emitted[key] = true
	}
	for _, edge := range g.Edges {
		src, dst := entityKey(edge.SrcName, edge.SrcType), entityKey(edge.DstName, edge.DstType)
		if edge.LessonIndex < 0 || edge.LessonIndex >= lessonCount || src == dst || strings.TrimSpace(edge.Rel) == "" || strings.TrimSpace(edge.Fact) == "" {
			return &schemaError{"graph_edge_invalid"}
		}
		for _, key := range [][2]string{src, dst} {
			if emitted[key] {
				continue
			}
			var present bool
			if err := e.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entities WHERE dataset_id=? AND norm_name=? AND entity_type=?)", ds, key[0], key[1]).Scan(&present); err != nil {
				return err
			}
			if !present {
				return &schemaError{"graph_endpoint_invalid"}
			}
			emitted[key] = true
		}
	}
	return nil
}

func storeGraph(ctx context.Context, tx *sql.Tx, ds, id, hash, date string, g graphOutput, lessonIndex int) error {
	usedByAnyEdge := map[[2]string]bool{}
	usedByLesson := map[[2]string]bool{}
	for _, edge := range g.Edges {
		src, dst := entityKey(edge.SrcName, edge.SrcType), entityKey(edge.DstName, edge.DstType)
		usedByAnyEdge[src], usedByAnyEdge[dst] = true, true
		if edge.LessonIndex == lessonIndex {
			usedByLesson[src], usedByLesson[dst] = true, true
		}
	}

	entities := make([]EntityInput, 0, len(g.Entities))
	indices := map[[2]string]int{}
	for _, entity := range g.Entities {
		key := entityKey(entity.Name, entity.Type)
		if _, ok := indices[key]; ok || (!usedByLesson[key] && (usedByAnyEdge[key] || lessonIndex != 0)) {
			continue
		}
		indices[key] = len(entities)
		entities = append(entities, EntityInput{Name: entity.Name, Type: entity.Type, Summary: entity.Summary, Aliases: entity.Aliases})
	}
	index := func(name, kind string) (int, error) {
		key := entityKey(name, kind)
		if i, ok := indices[key]; ok {
			return i, nil
		}
		var canonical string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM entities WHERE dataset_id=? AND norm_name=? AND entity_type=?", ds, key[0], key[1]).Scan(&canonical); err != nil {
			return 0, err
		}
		i := len(entities)
		indices[key] = i
		entities = append(entities, EntityInput{Name: canonical, Type: kind})
		return i, nil
	}
	var edges []EdgeInput
	for _, edge := range g.Edges {
		if edge.LessonIndex != lessonIndex {
			continue
		}
		src, err := index(edge.SrcName, edge.SrcType)
		if err != nil {
			return err
		}
		dst, err := index(edge.DstName, edge.DstType)
		if err != nil {
			return err
		}
		edges = append(edges, EdgeInput{Source: src, Target: dst, Relationship: edge.Rel, FactText: edge.Fact, SourceDate: date})
	}
	if len(entities) == 0 && len(edges) == 0 {
		return nil
	}
	return UpsertEntitiesAndEdgesTx(ctx, tx, ds, id, hash, entities, edges)
}

func (e *Engine) commitSessionWindow(ctx context.Context, tx *sql.Tx, ds, attempt string, result sessionOutput, out *engine.ExtractResult) error {
	stamp := nowText()
	accepted := map[string]string{}
	date, origin := result.window.SessionDate, "session_date"
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		date, origin = time.Now().In(e.location).Format(time.DateOnly), "created_at"
	}
	for i, lesson := range result.result.Lessons {
		doc := uuid.NewString()
		sourceQA := []string{}
		for _, id := range lesson.Sources {
			if accepted[id] == "" {
				accepted[id] = doc
			}
			if qaID := result.qaIDs[id]; qaID != "" && !slices.Contains(sourceQA, qaID) {
				sourceQA = append(sourceQA, qaID)
			}
		}
		body := lesson.Statement
		hash := contentHash(body)
		metaMap := map[string]any{
			"lesson_type":   lesson.Type,
			"state_key":     lesson.StateKey,
			"session_id":    result.session,
			"source_qa_ids": sourceQA,
			"why_learned":   lesson.WhyLearned,
			"node_set":      []string{"session_learnings"},
		}
		if len(lesson.SourcePhrases) > 0 {
			metaMap["source_phrases"] = lesson.SourcePhrases
		}
		meta, err := marshalJSON(metaMap)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,session_id,lesson_type,state_key,effective_date,effective_date_src,extract_state,metadata_json,created_at,updated_at)
  VALUES(?,?,'memory',?,?,?,?,?,?,?,?,'extracted',?,?,?)`, doc, ds, lesson.Title, body, hash, result.session, lesson.Type, lesson.StateKey, date, origin, meta, stamp, stamp); err != nil {
			return err
		}
		phraseStrings := extractPhraseStrings(lesson.SourcePhrases)
		for _, chunk := range SplitChunks(body) {
			chunk.DatasetID, chunk.DocumentID, chunk.Kind, chunk.Title = ds, doc, ChunkKindMemory, lesson.Title
			if chunk.ChunkIndex == 0 && len(phraseStrings) > 0 {
				chunk.SourcePhrases = phraseStrings
			}
			if _, err := e.chunks.InsertTx(ctx, tx, chunk); err != nil {
				return err
			}
		}
		if err := storeGraph(ctx, tx, ds, doc, hash, date, result.result.graphOutput, i); err != nil {
			return err
		}
		if lesson.StateKey != "" {
			if err := e.supersedeMemory(ctx, tx, ds, doc, lesson.Type, lesson.StateKey, date, stamp); err != nil {
				return err
			}
		}
		out.TouchedDocIDs = append(out.TouchedDocIDs, doc)
	}
	for _, id := range result.window.ClaimedEntryIDs {
		state, finished := result.outcome, ""
		if state == "" {
			state, finished = DistillReviewedEmpty, stamp
			if accepted[id] != "" {
				state = DistillAccepted
			}
			out.CoveredEntryIDs = append(out.CoveredEntryIDs, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE raw_entries SET distill_state=?,last_attempt_id=?,distilled_at=? WHERE dataset_id=? AND id=?`, state, attempt, finished, ds, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO extract_attempt_entries(attempt_id,dataset_id,raw_entry_id,outcome,output_doc_id) VALUES(?,?,?,?,?)
  ON CONFLICT(attempt_id,raw_entry_id) DO UPDATE SET outcome=excluded.outcome,output_doc_id=excluded.output_doc_id`, attempt, ds, id, state, accepted[id]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) supersedeMemory(ctx context.Context, tx *sql.Tx, ds, newDoc, lessonType, key, date, stamp string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,effective_date FROM documents WHERE dataset_id=? AND id<>? AND kind='memory'
 AND lifecycle_state='active' AND lesson_type=? AND state_key=? ORDER BY effective_date DESC,id`, ds, newDoc, lessonType, key)
	if err != nil {
		return err
	}
	old, err := collectRows(rows, func(r *sql.Rows) (pair [2]string, err error) { err = r.Scan(&pair[0], &pair[1]); return })
	if err != nil {
		return err
	}
	winner := newDoc
	losers := old
	for i, candidate := range old {
		if _, err := time.Parse(time.DateOnly, candidate[1]); err == nil && candidate[1] > date {
			winner = candidate[0]
			losers = append(slices.Delete(old, i, i+1), [2]string{newDoc, date})
			break
		}
	}
	for _, entry := range losers {
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, entry[0]); err != nil {
			return err
		}
		if _, err := deleteGraphDocumentSources(ctx, tx, ds, entry[0]); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET lifecycle_state='superseded',superseded_by_doc=?,index_revoked_at=?,updated_at=? WHERE dataset_id=? AND id=?`, winner, stamp, stamp, ds, entry[0]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) extractDocuments(ctx context.Context, req engine.ExtractRequest, run structuredRun) ([]documentOutput, error) {
	ds := req.Scope.DatasetID
	rows, err := e.store.Reader().QueryContext(ctx, `SELECT id,title,source_path,content,content_hash,effective_date FROM documents
 WHERE dataset_id=? AND lifecycle_state='active' AND id IN (SELECT value FROM json_each(?)) ORDER BY id`, ds, jsonList(req.DocIDs))
	if err != nil {
		return nil, err
	}
	type sourceDocument struct {
		documentOutput
		title, path, body string
	}
	docs, err := collectRows(rows, func(rows *sql.Rows) (d sourceDocument, err error) {
		err = rows.Scan(&d.id, &d.title, &d.path, &d.body, &d.hash, &d.date)
		return
	})
	if err != nil {
		return nil, err
	}
	requested := make(map[string]struct{}, len(req.DocIDs))
	for _, id := range req.DocIDs {
		requested[id] = struct{}{}
	}
	if len(docs) != len(requested) {
		return nil, engine.ErrNotFound
	}
	glossary, err := e.glossaryText(ctx, ds)
	if err != nil {
		return nil, err
	}
	out := make([]documentOutput, 0, len(docs))
	for _, doc := range docs {
		body := doc.body
		for {
			count := min(len(body), DefaultWindowMaxChars)
			for count < len(body) && !utf8.RuneStart(body[count]) {
				count--
			}
			input := fmt.Sprintf("ENTITY GLOSSARY\n%s\nDOC_ID: %s\nTITLE: %s\nPATH: %s\nCONTENT\n%s", glossary, doc.id, doc.title, doc.path, body[:count])
			var graph graphOutput
			if err := run.call(ctx, getPrompt("document_distill_and_graph"), input, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
				return nil, err
			}
			if err := e.validateGraph(ctx, ds, graph, 1); err != nil {
				return nil, err
			}
			doc.graphs = append(doc.graphs, graph)
			body = body[count:]
			if body == "" {
				break
			}
		}
		out = append(out, doc.documentOutput)
	}
	return out, nil
}
