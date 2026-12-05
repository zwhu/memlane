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

func (e *Engine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	if req.Mode == engine.ExtractModeToolGraph {
		return e.extractToolGraph(ctx, req)
	}
	return e.v30Extract(ctx, req)
}

func (e *Engine) ConfirmSessionEntryCoverage(ctx context.Context, req engine.ExtractRequest) ([]string, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()

	rows, err := e.store.Reader().QueryContext(ctx, "SELECT DISTINCT entry_id FROM messages WHERE dataset_id=? AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND extract_phase IN ('succeeded','reviewed_empty') AND archive_state='available' AND entry_id IN (SELECT value FROM json_each(?)) ORDER BY entry_id", req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, jsonList(req.ExpectedEntryIDs))
	if err != nil {
		return nil, err
	}
	return sqliteutil.CollectRows(rows, func(r *sql.Rows) (id string, err error) { err = r.Scan(&id); return })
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
	discoveredSplit := false
	if !e.useSplitSchema(run.model.ModelDigest) {
		err := run.call(ctx, prompt, input, "CodingDistillAndGraph", CodingDistillAndGraphSchema, &result)
		if err == nil {
			err = e.validateDistillationWithDiagnostics(ctx, ds, &result, window, sourceTexts, diagnostics)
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
	filtered, _, err := filterSessionLessons(result.Lessons, window, sourceTexts, diagnostics)
	if err != nil {
		return distillOutput{}, discoveredSplit, err
	}
	result.Lessons = filtered
	if len(result.Lessons) == 0 {
		return result, discoveredSplit, nil
	}
	graphInput := "ENTITY GLOSSARY\n\nLESSONS (zero-based)\n" + jsonList(result.Lessons)
	err = run.call(ctx, prompt+"\n本次只根据已提炼的 lessons 输出 entities 和 edges。", graphInput, "GraphExtraction", sessionGraphSchema, &result.graphOutput)
	if err == nil {
		err = e.filterSessionGraph(ctx, ds, &result.graphOutput, nil, len(result.Lessons), diagnostics)
	}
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

func (e *Engine) validateDistillationWithDiagnostics(ctx context.Context, ds string, result *distillOutput, window BudgetWindow, sourceTexts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic) error {
	lessons, remap, err := filterSessionLessons(result.Lessons, window, sourceTexts, diagnostics)
	if err != nil {
		return err
	}
	result.Lessons = lessons
	return e.filterSessionGraph(ctx, ds, &result.graphOutput, remap, len(lessons), diagnostics)
}

type distillOutput struct {
	Lessons []lessonOutput `json:"lessons"`
	graphOutput
}

func extractErrorClass(mode engine.ExtractMode, err error) string {
	var schema *schemaError
	switch {
	case errors.As(err, &schema):
		return schema.code
	case isDefiniteSessionOutputError(err):
		return completionErrorCode(err)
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
