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
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

//go:embed prompts/*.txt
var promptFiles embed.FS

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

func (e *Engine) Extract(ctx context.Context, req engine.ExtractRequest) (out engine.ExtractResult, err error) {
	if req.Mode == engine.ExtractModeToolGraph {
		return e.extractToolGraph(ctx, req)
	}
	if strings.TrimSpace(req.Scope.DatasetID) == "" || (req.Mode != engine.ExtractModeSessions && req.Mode != engine.ExtractModeDocuments) {
		return out, engine.ErrInvalidArgument
	}
	ctx, model, done, err := e.admitExtraction(ctx, req.ExpectedModelDigest)
	if err != nil {
		return out, err
	}
	defer done()
	model = extractionLanguage(model, req.OutputLanguage)
	out.PipelineRunID = req.AttemptID
	if out.PipelineRunID == "" {
		out.PipelineRunID = uuid.NewString()
	}
	out.ModelDigest = model.ModelDigest
	if err := authorizeExtractWork(ctx, req); err != nil {
		return out, err
	}
	if err := dispatchExtraction(req, "engine_started"); err != nil {
		return out, err
	}
	run := structuredRun{engine: e, model: model, calls: &out.ModelCalls, beforeCall: func(ctx context.Context) error { return authorizeExtractWork(ctx, req) }}
	if req.Mode == engine.ExtractModeDocuments {
		err = e.extractDocuments(ctx, req, run, &out)
	} else {
		err = e.extractSessions(ctx, req, run, &out)
	}
	out.OK = err == nil
	return
}

func (e *Engine) ConfirmSessionEntryCoverage(ctx context.Context, req engine.ExtractRequest) ([]string, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()

	return sqliteutil.Strings(ctx, e.store.Reader(), "SELECT DISTINCT entry_id FROM messages WHERE dataset_id=? AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND extract_phase IN ('succeeded','reviewed_empty') AND archive_state='available' AND entry_id IN (SELECT value FROM json_each(?)) ORDER BY entry_id", req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, jsonList(req.ExpectedEntryIDs))
}

type structuredRun struct {
	engine     *Engine
	model      modelSnapshot
	calls      *int
	beforeCall func(context.Context) error
}

func (r structuredRun) call(ctx context.Context, prompt, input, name string, schema json.RawMessage, target any) error {
	req, err := configuredCompletion(r.model, []CompletionMessage{{Role: "system", Content: prompt}, {Role: "user", Content: input}}, name, schema)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.beforeCall != nil {
		if err := r.beforeCall(ctx); err != nil {
			return err
		}
	}
	(*r.calls)++
	res, err := r.engine.complete(ctx, req)
	if err != nil {
		var located interface{ OutputSchemaLocation() string }
		if errors.As(err, &located) && isDefiniteSessionOutputCode(completionErrorCode(err)) {
			return bridgeOutputError(completionErrorCode(err), located.OutputSchemaLocation())
		}
		return err
	}
	if _, session := target.(*distillOutput); session || name == "GraphExtraction" && slices.Equal(schema, sessionGraphSchema) {
		return decodeSessionOutput(res.Content, target)
	}
	return decodeStructured(res.Content, schema, target)
}

func decodeStructured(raw string, schema json.RawMessage, target any) error {
	var data any
	var shape schemaShape
	if json.Unmarshal([]byte(raw), &data) != nil || json.Unmarshal(schema, &shape) != nil {
		return &schemaError{"completion_schema_invalid"}
	}
	if path, invalid := shape.invalidPath(data, ""); invalid {
		return sourceDiagnostic(schemaFailureCode(path), path, 0, 0)
	}
	if json.Unmarshal([]byte(raw), target) != nil {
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

func (s schemaShape) invalidPath(value any, path string) (string, bool) {
	switch s.Type {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok {
			return path, true
		}
		for _, key := range s.Required {
			fieldPath := key
			if path != "" {
				fieldPath = path + "." + key
			}
			field, found := fields[key]
			if !found {
				return fieldPath, true
			}
			if invalidPath, invalid := s.Properties[key].invalidPath(field, fieldPath); invalid {
				return invalidPath, true
			}
		}
		return path, len(fields) != len(s.Required)
	case "array":
		list, ok := value.([]any)
		if !ok || s.Items == nil {
			return path, true
		}
		for i, item := range list {
			if invalidPath, invalid := s.Items.invalidPath(item, fmt.Sprintf("%s[%d]", path, i)); invalid {
				return invalidPath, true
			}
		}
		return "", false
	case "string":
		text, ok := value.(string)
		return path, !ok || len(s.Enum) > 0 && !slices.Contains(s.Enum, text)
	case "number", "integer":
		_, ok := value.(float64)
		return path, !ok // Typed unmarshalling enforces integer ranges and rejects fractions.
	}
	return path, true
}

func getPrompt(name string) string {
	data, err := promptFiles.ReadFile("prompts/" + name + ".txt")
	if err != nil {
		panic(err)
	}
	return string(data)
}

type lessonOutput struct {
	AgentID       string         `json:"-"`
	Title         string         `json:"title"`
	Statement     string         `json:"statement"`
	WhyLearned    string         `json:"why_learned"`
	Type          string         `json:"lesson_type"`
	StateKey      string         `json:"state_key"`
	SourceIndices []int          `json:"source_indices,omitempty"`
	SearchTerms   []string       `json:"search_terms,omitempty"`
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

func isCombinedSchemaRejection(err error) bool {
	switch completionErrorCode(err) {
	case "completion_schema_unsupported", "codex_schema_unsupported", "codex_response_format_unsupported", "pi_provider_schema_unsupported":
		return true
	}
	return false
}

func (e *Engine) distillWindow(ctx context.Context, run structuredRun, ds string, window BudgetWindow, sourceTexts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic) (distillOutput, bool, error) {
	prompt := strings.ReplaceAll(getPrompt("coding_distill_and_graph"), "{{OUTPUT_LANGUAGE}}", run.model.OutputLanguage)
	input := "ENTITY GLOSSARY\n\nSIMILAR EXISTING LESSONS\n\n<background_context>\n" +
		window.LeadInContext + "</background_context>\nSESSION WINDOW\n" + window.FormattedText
	var result distillOutput
	split := e.useSplitSchema(run.model.ModelDigest)
	discoveredSplit := false
	if !split {
		err := run.call(ctx, prompt, input, "CodingDistillAndGraph", CodingDistillAndGraphSchema, &result)
		if err != nil {
			if !isCombinedSchemaRejection(err) {
				return distillOutput{}, false, err
			}
			e.markSplitSchema(run.model.ModelDigest)
			split, discoveredSplit, result = true, true, distillOutput{}
		}
	}
	if split {
		if err := run.call(ctx, prompt+"\n本次只输出 lessons。", input, "CodingDistillOnly", CodingDistillOnlySchema, &result); err != nil {
			return distillOutput{}, discoveredSplit, err
		}
	}
	lessons, remap, err := filterSessionLessons(result.Lessons, window, sourceTexts, diagnostics)
	if err != nil {
		if split {
			return distillOutput{}, discoveredSplit, err
		}
		return result, false, err
	}
	result.Lessons = lessons
	if split {
		if len(lessons) == 0 {
			return result, discoveredSplit, nil
		}
		input := "ENTITY GLOSSARY\n\nLESSONS (zero-based)\n" + jsonList(lessons)
		if err := run.call(ctx, prompt+"\n本次只根据已提炼的 lessons 输出 entities 和 edges。", input, "GraphExtraction", sessionGraphSchema, &result.graphOutput); err != nil {
			return result, discoveredSplit, err
		}
		remap = nil // The second call indexes the filtered lessons.
	}
	err = e.filterSessionGraph(ctx, ds, &result.graphOutput, remap, len(lessons), diagnostics)
	return result, discoveredSplit, err
}

func entityKey(name, kind string) [2]string { return [2]string{NormalizeText(name), kind} }

func completionErrorCode(err error) string {
	var remote *engine.EngineError
	if errors.As(err, &remote) {
		return remote.Code
	}
	return err.Error()
}

type distillOutput struct {
	Lessons []lessonOutput `json:"lessons"`
	graphOutput
}

func scanRawEntry(rows *sql.Rows) (RawEntryRow, error) {
	var row RawEntryRow
	var payload string
	err := rows.Scan(&row.ID, &row.DatasetID, &row.SessionID, &row.UserID, &row.AgentID, &row.Kind, &row.ContentHash, &payload, &row.ContextDate, &row.CreatedAt)
	if err == nil {
		if row.Kind == RawEntryKindTrace {
			row.Payload, err = parseTracePayload(payload)
		} else {
			row.Payload, err = parsePayload(payload)
		}
	}
	return row, err
}

func authorizeExtractWork(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeWork != nil {
		return req.AuthorizeWork(ctx)
	}
	if req.AuthorizeSessionWork != nil {
		return req.AuthorizeSessionWork(ctx)
	}
	return nil
}

func authorizeExtractResult(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeResult != nil {
		return req.AuthorizeResult(ctx)
	}
	if req.AuthorizeSessionResult != nil {
		return req.AuthorizeSessionResult(ctx)
	}
	return authorizeExtractWork(ctx, req)
}

func dispatchExtraction(req engine.ExtractRequest, phase string) error {
	if req.OnDispatched != nil {
		if err := req.OnDispatched(); err != nil {
			return err
		}
	}
	return reportExtractionPhase(req, phase)
}

func reportExtractionPhase(req engine.ExtractRequest, phase string) error {
	if req.OnEnginePhase != nil {
		return req.OnEnginePhase(phase)
	}
	return nil
}

func (e *Engine) publishExtraction(ctx context.Context, req engine.ExtractRequest, fn func(*sql.Tx) error) error {
	if err := authorizeExtractResult(ctx, req); err != nil {
		return err
	}
	guard := req.GuardPublication
	if guard == nil {
		guard = req.GuardSessionPublication
	}
	write := func() error { return e.store.WriteTx(ctx, fn) }
	if guard != nil {
		return guard(ctx, write)
	}
	return write()
}
func (e *Engine) readSessionEntries(ctx context.Context, req engine.ExtractRequest) ([]RawEntryRow, error) {
	return sqliteutil.Query(ctx, e.store.Reader(), scanRawEntry, `SELECT entry_id,dataset_id,session_id,`+messageUserSQL+`,agent_id,
 CASE kind WHEN 'capture_qa' THEN 'qa' ELSE 'trace' END,
 coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),''),`+messageContentSQL+`,
 coalesce(json_extract(meta_json,'$.context_date'),''),event_at
 FROM messages WHERE dataset_id=? AND (? OR session_id IN (SELECT value FROM json_each(?))) AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND archive_state='available'
 AND capture_phase='saved' AND entry_id<>'' AND kind IN ('capture_qa','capture_trace')
 AND (kind<>'capture_trace' OR delivery_purpose<>'archive_only')
AND (?='' OR (agent_id=? AND user_id=? AND extract_result_unknown=0
AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0
AND (entry_id IN (SELECT value FROM json_each(?)) OR extract_phase IN ('succeeded','reviewed_empty'))))
ORDER BY event_at,row_id`,
		req.Scope.DatasetID, len(req.SessionIDs) == 0, jsonList(req.SessionIDs), req.Scope.UserID, req.Scope.UserID,
		req.CaptureAgentID, req.CaptureAgentID, req.CaptureArchiveUserID, jsonList(req.ExpectedEntryIDs))
}

func groupReceipt(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ds, key string) ([]string, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.document_ids'),'[]') FROM ops_records
 WHERE kind='extract_group_run' AND status='committed' AND scope_id=? AND ref_id=?`, ds, key).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var docs []string
	err = json.Unmarshal([]byte(raw), &docs)
	return docs, err
}

func (e *Engine) extractSessions(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	all, err := e.readSessionEntries(ctx, req)
	if err != nil {
		return err
	}
	sessions := map[string][]RawEntryRow{}
	available := map[string]bool{}
	claimed := make(map[string]bool, len(req.ExpectedEntryIDs))
	for _, entry := range all {
		sessions[entry.SessionID] = append(sessions[entry.SessionID], entry)
		available[entry.ID] = true
	}
	for _, id := range req.ExpectedEntryIDs {
		if !available[id] {
			return engine.ErrNotFound
		}
		claimed[id] = true
	}
	order := uniqueStrings(req.SessionIDs)
	if len(order) == 0 {
		for session := range sessions {
			order = append(order, session)
		}
		slices.Sort(order)
	}
	for _, session := range order {
		entries := sessions[session]
		var expected []string
		hashes := make(map[string]string, len(entries))
		for _, entry := range entries {
			hashes[entry.ID] = entry.ContentHash
			if len(claimed) == 0 || claimed[entry.ID] {
				expected = append(expected, entry.ID)
			}
		}

		windows, pending := PackBudgetWindows(BuildTurns(entries), expected, maxWindowsPerRun)
		if len(pending) > 0 {
			out.PendingGroups++
		}
		texts := buildSourceEntryTexts(entries)
		for _, window := range windows {
			key := contentHash(jsonList([]any{ds, session, window.ClaimedEntryIDs}))
			inputHashes := make([]string, 0, len(window.ClaimedEntryIDs))
			for _, id := range window.ClaimedEntryIDs {
				inputHashes = append(inputHashes, hashes[id])
			}
			digest := contentHash(jsonList([]any{key, window.FormattedText, window.LeadInContext, inputHashes}))
			docs, err := groupReceipt(ctx, e.store.Reader(), ds, key)
			if err == nil {
				out.ReusedGroups++
				out.TouchedDocIDs = append(out.TouchedDocIDs, docs...)
				out.CoveredEntryIDs = append(out.CoveredEntryIDs, window.ClaimedEntryIDs...)
				continue
			}
			if !isMissing(err) {
				return err
			}
			result, discoveredSplit, err := e.distillWindow(ctx, run, ds, window, texts, &out.Diagnostics)
			if err != nil {
				if completionErrorCode(err) == "evidence_rejected" {
					detail := sessionErrorDiagnostic(err)
					out.Failure = &detail
					persist := context.WithoutCancel(ctx)
					if recordErr := e.store.WriteTx(persist, func(tx *sql.Tx) error {
						stamp := nowText()
						_, recordErr := tx.ExecContext(persist, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
                         VALUES(?,'extract_group_run',?,?,?,'failed','evidence_rejected',?,?,?)`, uuid.NewString(), ds, out.PipelineRunID, key, jsonList(map[string]any{"discovered_split": discoveredSplit, "diagnostic": detail, "terminated_at": stamp}), stamp, stamp)
						return recordErr
					}); recordErr != nil {
						return errors.Join(err, recordErr)
					}
				}
				return err
			}
			if req.PrepareGroupCommit != nil {
				if err := req.PrepareGroupCommit(key, window.ClaimedEntryIDs); err != nil {
					return err
				}
			}
			reused := false
			err = e.publishExtraction(ctx, req, func(tx *sql.Tx) error {
				docs, err = groupReceipt(ctx, tx, ds, key)
				if err == nil {
					reused = true
					return nil
				}
				if !isMissing(err) {
					return err
				}
				if req.OnGroupCommitTx != nil {
					if err := req.OnGroupCommitTx(ctx, tx, key, digest); err != nil {
						return err
					}
				}
				date := window.SessionDate
				if _, err := time.Parse(time.DateOnly, date); err != nil {
					date = time.Now().In(e.location).Format(time.DateOnly)
				}
				accepted := map[string]bool{}
				for i, lesson := range result.Lessons {
					id, err := v30PublishLesson(ctx, tx, ds, session, date, lesson, result.graphOutput, i)
					if err != nil {
						return err
					}
					docs = append(docs, id)
					for _, source := range lesson.Sources {
						accepted[source] = true
					}
				}
				stamp := nowText()
				payload := jsonList(map[string]any{"document_ids": docs, "entry_ids": window.ClaimedEntryIDs, "group_input_digest": digest})
				receipt, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES(?,'extract_group_run',?,?,?,'committed',?,?,?)
 ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>''
 DO UPDATE SET payload_json=excluded.payload_json,status=excluded.status,error_code='',updated_at=excluded.updated_at
 WHERE ops_records.status IN ('running','failed') OR (
  json_extract(ops_records.payload_json,'$.group_input_digest')=json_extract(excluded.payload_json,'$.group_input_digest')
  AND json_array_length(ops_records.payload_json,'$.entry_ids')=json_array_length(excluded.payload_json,'$.entry_ids')
  AND NOT EXISTS(SELECT value FROM json_each(excluded.payload_json,'$.entry_ids')
   EXCEPT SELECT value FROM json_each(ops_records.payload_json,'$.entry_ids')))`,
					uuid.NewString(), ds, out.PipelineRunID, key, payload, stamp, stamp)
				if err := requireAffectedRows(receipt, err, 1, engine.ErrConflict); err != nil {
					return err
				}
				for _, entry := range window.ClaimedEntryIDs {
					phase := "reviewed_empty"
					if accepted[entry] {
						phase = "succeeded"
					}
					res, err := tx.ExecContext(ctx, `UPDATE messages SET extract_phase=?,extract_result_unknown=0,updated_at=?
 WHERE dataset_id=? AND session_id=? AND entry_id=? AND archive_state='available' AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'')=?`, phase, stamp, ds, session, entry, req.Scope.UserID, req.Scope.UserID, hashes[entry])
					if err := requireAffectedRows(res, err, 1, engine.ErrConflict); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if reused {
				out.ReusedGroups++
			}
			out.TouchedDocIDs = append(out.TouchedDocIDs, docs...)
			out.CoveredEntryIDs = append(out.CoveredEntryIDs, window.ClaimedEntryIDs...)
		}
	}
	return nil
}

func v30PublishLesson(ctx context.Context, tx *sql.Tx, ds, session, date string, lesson lessonOutput, graph graphOutput, index int) (string, error) {
	hash, stamp, id := contentHash(lesson.Statement), nowText(), uuid.NewString()
	sources := jsonList(lesson.Sources)
	var existing string
	err := tx.QueryRowContext(ctx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND content_hash=?
 AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 AND (?='' OR (agent_id=? AND session_id=? AND source_message_ids_json=?)) ORDER BY effective_date DESC,id LIMIT 1`,
		ds, hash, lesson.Type, lesson.StateKey, lesson.AgentID, lesson.AgentID, session, sources).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !isMissing(err) {
		return "", err
	}
	meta := jsonList(map[string]any{"extract_state": "extracted", "why_learned": lesson.WhyLearned, "node_set": []string{"session_learnings"}, "source_entry_ids": lesson.Sources})
	_, err = tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,session_id,agent_id,lesson_type,state_key,effective_date,
 source_message_ids_json,source_phrases_json,search_terms_json,meta_json,created_at,updated_at,sort_ts_desc_key)
 VALUES(?,?,'memory',?,?,?,?,?,?,?,?,coalesce(nullif(?,'null'),'[]'),coalesce(nullif(?,'null'),'[]'),coalesce(nullif(?,'null'),'[]'),?,?,?,?)`,
		id, ds, lesson.Title, lesson.Statement, hash, session, lesson.AgentID, lesson.Type, lesson.StateKey, date, sources, jsonList(lesson.SourcePhrases), jsonList(lesson.SearchTerms), meta, stamp, stamp, v30SortTSDescKey(stamp))
	if err != nil {
		return "", err
	}
	if err := indexMemory(ctx, tx, ds, id, "memory", lesson.Title, lesson.Statement, lesson.SearchTerms, extractPhraseStrings(lesson.SourcePhrases)); err != nil {
		return "", err
	}
	if err := storeGraph(ctx, tx, ds, id, hash, date, graph, index); err != nil {
		return "", err
	}
	if lesson.StateKey == "" {
		return id, nil
	}
	ids, err := sqliteutil.Strings(ctx, tx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 ORDER BY effective_date DESC,(id=?) DESC,id`, ds, lesson.Type, lesson.StateKey, id)
	if err != nil {
		return "", err
	}
	for _, loser := range ids[1:] {
		if err := forgetMemoryIndexes(ctx, tx, ds, []string{loser}); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='superseded',superseded_by_id=?,updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", ids[0], stamp, v30SortTSDescKey(stamp), ds, loser); err != nil {
			return "", err
		}
	}
	return ids[0], nil
}

func (e *Engine) extractDocuments(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	for _, id := range uniqueStrings(req.DocIDs) {
		item, err := e.GetItem(ctx, req.Scope, id)
		if err != nil {
			return err
		}
		var graphs []graphOutput
		body := item.Content
		for {
			count := min(len(body), DefaultWindowMaxChars)
			for count < len(body) && !utf8.RuneStart(body[count]) {
				count--
			}
			var graph graphOutput
			input := "DOC_ID: " + id + "\nTITLE: " + item.Label + "\nCONTENT\n" + body[:count]
			if err := run.call(ctx, getPrompt("document_distill_and_graph"), input, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
				return err
			}
			if err := e.filterSessionGraph(ctx, ds, &graph, nil, 1, &out.Diagnostics); err != nil {
				return err
			}
			graphs = append(graphs, graph)
			body = body[count:]
			if body == "" {
				break
			}
		}
		err = e.publishExtraction(ctx, req, func(tx *sql.Tx) error {
			current, err := getItemTx(ctx, tx, req.Scope, id)
			if err != nil {
				return err
			}
			if current.ContentHash != item.ContentHash {
				return engine.ErrConflict
			}
			if req.OnDocCommitTx != nil {
				if err := req.OnDocCommitTx(ctx, tx, id, item.ContentHash); err != nil {
					return err
				}
			}
			if err := (GraphEdgeRepo{}).PruneDocumentTx(ctx, tx, ds, id); err != nil {
				return err
			}
			for _, graph := range graphs {
				if err := storeGraph(ctx, tx, ds, id, item.ContentHash, "", graph, 0); err != nil {
					return err
				}
			}
			stamp := nowText()
			_, err = tx.ExecContext(ctx, "UPDATE memories SET meta_json=json_set(meta_json,'$.extract_state','extracted'),updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), ds, id)
			return err
		})
		if err != nil {
			return err
		}
		out.TouchedDocIDs = append(out.TouchedDocIDs, id)
	}
	return nil
}

func storeGraph(ctx context.Context, tx *sql.Tx, ds, doc, hash, date string, g graphOutput, index int) error {
	entities := map[[2]string]entityOutput{}
	for _, entity := range g.Entities {
		entities[entityKey(entity.Name, entity.Type)] = entity
	}
	repo := GraphEdgeRepo{}
	for _, edge := range g.Edges {
		if edge.LessonIndex != index {
			continue
		}
		ids := [2]string{}
		for i, key := range [][2]string{entityKey(edge.SrcName, edge.SrcType), entityKey(edge.DstName, edge.DstType)} {
			entity, ok := entities[key]
			if ok {
				id, err := repo.upsertEntityTx(ctx, tx, ds, entity)
				if err != nil {
					return err
				}
				ids[i] = id
			} else {
				err := tx.QueryRowContext(ctx, "SELECT id FROM graph_entities WHERE dataset_id=? AND norm_name=? AND entity_type=?", ds, key[0], key[1]).Scan(&ids[i])
				if err != nil {
					return err
				}
			}
		}
		if ids[0] == ids[1] {
			continue
		}
		record := GraphEdgeRecord{DatasetID: ds, SourceID: ids[0], TargetID: ids[1], Relation: edge.Rel, Fact: edge.Fact, SourceDate: date}
		if err := loadActiveEdge(ctx, tx, &record); err != nil {
			return err
		}
		source := GraphSource{DocumentID: doc, ContentHash: hash}
		if !slices.Contains(record.Sources, source) {
			record.Sources = append(record.Sources, source)
		}
		if err := repo.UpsertEdgeSourcesTx(ctx, tx, record); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) PublishSessionMemoryTx(ctx context.Context, tx *sql.Tx, dataset, session, agent string, input engine.SessionMemory) (string, error) {
	end, err := e.begin()
	if err != nil {
		return "", err
	}
	defer end()
	lesson := lessonOutput{
		AgentID: agent,
		Title:   strings.TrimSpace(input.Title), Statement: strings.TrimSpace(input.Statement), WhyLearned: strings.TrimSpace(input.WhyLearned),
		Type: input.LessonType, StateKey: strings.ToLower(strings.TrimSpace(input.StateKey)),
		Sources: input.SourceMessageIDs, SearchTerms: normalizedSearchTerms(input.SearchTerms),
	}
	if lesson.Title == "" || lesson.Statement == "" || lesson.WhyLearned == "" || len(lesson.Sources) == 0 {
		return "", engine.ErrInvalidArgument
	}
	switch lesson.Type {
	case "state":
		if lesson.StateKey == "" {
			return "", engine.ErrInvalidArgument
		}
	case "pitfall":
	case "convention", "location", "change", "constraint", "other":
		lesson.StateKey = ""
	default:
		return "", engine.ErrInvalidArgument
	}
	return v30PublishLesson(ctx, tx, dataset, session, time.Now().In(e.location).Format(time.DateOnly), lesson, graphOutput{}, 0)
}
