// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43.
// See prompts/NOTICE for upstream files and modifications.

package native

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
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
	run := structuredRun{provider: e.completionProvider(model.config), model: model, calls: &out.ModelCalls, beforeCall: func(ctx context.Context) error { return authorizeExtractWork(ctx, req) }}
	if req.Mode == engine.ExtractModeDocuments {
		err = e.extractDocuments(ctx, req, run, &out)
	} else {
		err = e.extractSessions(ctx, req, run, sqliteMemoryPublisher{}, &out)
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

	return sqliteutil.Strings(ctx, e.store.Reader(), "SELECT DISTINCT entry_id FROM messages WHERE dataset_id=? AND "+scopedMessageUserSQL+" AND extract_phase IN ('succeeded','reviewed_empty') AND archive_state='available' AND entry_id IN (SELECT value FROM json_each(?)) ORDER BY entry_id", req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, jsonList(req.ExpectedEntryIDs))
}

type structuredRun struct {
	provider   CompletionProvider
	model      modelSnapshot
	calls      *int
	beforeCall func(context.Context) error
}

func (r structuredRun) call(ctx context.Context, prompt, input, name string, schema json.RawMessage, target any) error {
	req, err := configuredCompletion(r.model, []CompletionMessage{{Role: "system", Content: prompt}, {Role: "user", Content: input}}, name, schema)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.beforeCall != nil {
			if err := r.beforeCall(ctx); err != nil {
				return err
			}
		}
		if attempt > 0 {
			resetStructuredTarget(target)
		}
		if r.calls != nil {
			(*r.calls)++
		}
		err := r.callOnce(ctx, req, name, schema, target)
		if err == nil {
			return nil
		}
		if attempt == 0 && ctx.Err() == nil && shouldRetrySchemaInvalid(err) {
			if hint := schemaRepairHint(schema, err); hint != "" {
				// Append constraint hint ONLY to system prompt (Messages[0]); never modify user input (Messages[1]).
				req.Messages = []CompletionMessage{
					{Role: "system", Content: prompt + "\n" + hint},
					{Role: "user", Content: input},
				}
			}
			continue
		}
		return err
	}
	return nil
}

func (r structuredRun) callOnce(ctx context.Context, req CompletionRequest, name string, schema json.RawMessage, target any) error {
	res, err := r.provider.Complete(ctx, req)
	if err != nil {
		if engine.CompletionFault(err) == engine.FaultSchemaInvalid {
			var location, reason, expected string
			var codeSource error
			var located interface {
				error
				OutputSchemaLocation() string
			}
			if errors.As(err, &located) {
				location = located.OutputSchemaLocation()
				codeSource = located
			}
			var reasoned interface {
				error
				OutputSchemaReason() string
			}
			if errors.As(err, &reasoned) {
				reason = reasoned.OutputSchemaReason()
				if codeSource == nil {
					codeSource = reasoned
				}
			}
			var expectedType interface {
				error
				OutputSchemaExpected() string
			}
			if errors.As(err, &expectedType) {
				expected = expectedType.OutputSchemaExpected()
				if codeSource == nil {
					codeSource = expectedType
				}
			}
			if codeSource != nil {
				code := completionErrorCode(err)
				if !isDefiniteSessionOutputCode(code) {
					code = completionErrorCode(codeSource)
				}
				if !isDefiniteSessionOutputCode(code) {
					code = "completion_schema_invalid"
				}
				return bridgeOutputDetailError(code, location, reason, expected)
			}
		}
		return err
	}
	if _, session := target.(*distillOutput); session || name == "GraphExtraction" && slices.Equal(schema, sessionGraphSchema) {
		return decodeSessionOutput(res.Content, target)
	}
	return decodeStructured(res.Content, schema, target)
}

func lookupSchemaNode(schema json.RawMessage, field string) (string, []string) {
	if len(schema) == 0 {
		return "", nil
	}
	var node schemaShape
	if json.Unmarshal(schema, &node) != nil {
		return "", nil
	}
	if field == "" {
		return node.Type, node.Enum
	}
	for _, seg := range strings.Split(field, ".") {
		name := seg
		brackets := 0
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			name = seg[:idx]
			brackets = strings.Count(seg[idx:], "[")
		}
		if name != "" {
			child, ok := node.Properties[name]
			if !ok {
				return "", nil
			}
			node = child
		}
		for range brackets {
			if node.Items == nil {
				return "", nil
			}
			node = *node.Items
		}
	}
	return node.Type, node.Enum
}

// schemaRepairHint builds a dry imperative system-prompt constraint from
// allowlisted diagnostic metadata and static JSON Schema lookup only.
// Raw model text and untrusted keys never enter this string.
func schemaRepairHint(schema json.RawMessage, err error) string {
	var field, reason, expected string
	var detail *outputDiagnosticError
	if errors.As(err, &detail) {
		if sessionOutputPosition.MatchString(detail.diagnostic.Field) && engine.ValidExtractionDiagnosticField(detail.diagnostic.Field) {
			field = detail.diagnostic.Field
		}
		if validSchemaReason(detail.schemaReason) {
			reason = detail.schemaReason
		}
		if validSchemaExpected(detail.schemaExpected) {
			expected = detail.schemaExpected
		}
	}
	var enum []string
	if field != "" {
		staticType, staticEnum := lookupSchemaNode(schema, field)
		if expected == "" && validSchemaExpected(staticType) {
			expected = staticType
		}
		enum = staticEnum
	}
	switch reason {
	case "invalid_json":
		return "格式硬约束补充：仅输出合法纯 JSON 对象，禁止 Markdown 代码块围栏、注释或任何额外说明文字。"
	case "output_too_large":
		return "格式硬约束补充：精简输出长度并严格按 JSON Schema 输出合法纯 JSON，不要使用 Markdown 代码块。"
	case "missing_required":
		if field != "" && len(enum) > 0 {
			return fmt.Sprintf("格式硬约束补充：必须包含必填字段 %s（类型 %s，取值限定 %s），不可省略；仅严格按 JSON Schema 输出合法纯 JSON。", field, cmp.Or(expected, "string"), jsonList(enum))
		}
		if field != "" && expected != "" {
			return fmt.Sprintf("格式硬约束补充：必须包含必填字段 %s（类型 %s），不可省略或为 null；仅严格按 JSON Schema 输出合法纯 JSON。", field, expected)
		}
		if field != "" {
			return fmt.Sprintf("格式硬约束补充：必须包含必填字段 %s，不可省略；仅严格按 JSON Schema 输出合法纯 JSON。", field)
		}
		return "格式硬约束补充：必须包含 JSON Schema 声明的全部必填字段，不可省略；仅严格按 JSON Schema 输出合法纯 JSON。"
	case "additional_property":
		if field != "" {
			return fmt.Sprintf("格式硬约束补充：%s 禁止包含 JSON Schema 未声明的额外字段；仅严格按 JSON Schema 输出合法纯 JSON。", field)
		}
		return "格式硬约束补充：根对象及子对象均禁止包含 JSON Schema 未声明的额外字段；仅严格按 JSON Schema 输出合法纯 JSON。"
	}
	if field != "" && len(enum) > 0 {
		return fmt.Sprintf("格式硬约束补充：字段 %s 必须为类型 %s 且取值严格限定在 %s 内；仅严格按 JSON Schema 输出合法纯 JSON。", field, cmp.Or(expected, "string"), jsonList(enum))
	}
	if reason == "type_mismatch" {
		if field != "" && expected != "" {
			return fmt.Sprintf("格式硬约束补充：字段 %s 必须为 JSON %s 类型；仅严格按 JSON Schema 输出合法纯 JSON。", field, expected)
		}
		if field == "" && expected != "" {
			return fmt.Sprintf("格式硬约束补充：根输出必须为 JSON %s 类型；仅严格按 JSON Schema 输出合法纯 JSON。", expected)
		}
		if field != "" {
			return fmt.Sprintf("格式硬约束补充：字段 %s 必须严格符合 JSON Schema 定义的类型；仅严格按 JSON Schema 输出合法纯 JSON。", field)
		}
		return "格式硬约束补充：所有字段必须严格符合 JSON Schema 定义的类型；仅严格按 JSON Schema 输出合法纯 JSON。"
	}
	if field != "" && expected != "" {
		return fmt.Sprintf("格式硬约束补充：字段 %s 必须严格符合 JSON Schema 约束（类型 %s）；仅严格按 JSON Schema 输出合法纯 JSON。", field, expected)
	}
	if field != "" {
		return fmt.Sprintf("格式硬约束补充：字段 %s 必须严格符合 JSON Schema 约束；仅严格按 JSON Schema 输出合法纯 JSON。", field)
	}
	return "格式硬约束补充：严格按 JSON Schema 输出合法纯 JSON 对象，不要使用 Markdown 代码块围栏或额外说明。"
}

func shouldRetrySchemaInvalid(err error) bool {
	if err == nil {
		return false
	}
	if engine.CompletionFault(err) == engine.FaultSchemaInvalid {
		return true
	}
	switch completionErrorCode(err) {
	case "completion_schema_invalid", "completion_response_invalid":
		return true
	}
	return false
}

func resetStructuredTarget(target any) {
	switch dst := target.(type) {
	case *distillOutput:
		*dst = distillOutput{}
	case *graphOutput:
		*dst = graphOutput{}
	case *adjudicationOutput:
		*dst = adjudicationOutput{}
	}
}

func decodeStructured(raw string, schema json.RawMessage, target any) error {
	if !json.Valid([]byte(raw)) {
		return bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
	}
	var data any
	var shape schemaShape
	if json.Unmarshal([]byte(raw), &data) != nil || json.Unmarshal(schema, &shape) != nil {
		return bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
	}
	if err := shape.validate(data, ""); err != nil {
		return err
	}
	if json.Unmarshal([]byte(raw), target) != nil {
		return bridgeOutputDetailError("completion_schema_invalid", "", "schema_mismatch", "")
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

func (s schemaShape) validate(value any, path string) error {
	switch s.Type {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", "object")
		}
		for _, key := range s.Required {
			childPath := strings.TrimPrefix(path+"."+key, ".")
			childVal, present := fields[key]
			if !present {
				return bridgeOutputDetailError(schemaFailureCode(childPath), childPath, "missing_required", s.Properties[key].Type)
			}
			if err := s.Properties[key].validate(childVal, childPath); err != nil {
				return err
			}
		}
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			childSchema, known := s.Properties[key]
			if !known {
				return bridgeOutputDetailError(schemaFailureCode(path), path, "additional_property", "")
			}
			if !slices.Contains(s.Required, key) {
				childPath := strings.TrimPrefix(path+"."+key, ".")
				if err := childSchema.validate(fields[key], childPath); err != nil {
					return err
				}
			}
		}
		return nil
	case "array":
		items, ok := value.([]any)
		if !ok {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", "array")
		}
		if s.Items != nil {
			for i, item := range items {
				if err := s.Items.validate(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
		return nil
	case "string":
		text, ok := value.(string)
		if !ok {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", "string")
		}
		if len(s.Enum) > 0 && !slices.Contains(s.Enum, text) {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "schema_mismatch", "string")
		}
		return nil
	case "number", "integer":
		num, ok := value.(float64)
		if !ok || (s.Type == "integer" && (math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num)) {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", s.Type)
		}
		return nil
	case "boolean":
		if _, ok := value.(bool); !ok {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", "boolean")
		}
		return nil
	case "null":
		if value != nil {
			return bridgeOutputDetailError(schemaFailureCode(path), path, "type_mismatch", "null")
		}
		return nil
	}
	return bridgeOutputDetailError(schemaFailureCode(path), path, "schema_mismatch", s.Type)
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
	SupersedeIDs  []string       `json:"-"`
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
	return engine.CompletionFault(err) == engine.FaultSchemaUnsupported
}

func (e *Engine) resolveSessionDate(raw string) string {
	if date := normalizeISODate(raw); date != "" {
		return date
	}
	return time.Now().In(e.location).Format(time.DateOnly)
}

func (e *Engine) distillWindow(ctx context.Context, run structuredRun, ds string, window BudgetWindow, windowDate string, sourceTexts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic) (distillOutput, bool, error) {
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
	if split {
		if len(lessons) == 0 {
			result.Lessons = lessons
			return result, discoveredSplit, nil
		}
		lessons, _, err = e.adjudicateLessons(ctx, run, ds, windowDate, lessons, diagnostics)
		if err != nil {
			return distillOutput{}, discoveredSplit, err
		}
		result.Lessons = lessons
		if len(lessons) == 0 {
			result.Entities, result.Edges = nil, nil
			return result, discoveredSplit, nil
		}
		input := "ENTITY GLOSSARY\n\nLESSONS (zero-based)\n" + jsonList(lessons)
		if err := run.call(ctx, prompt+"\n本次只根据已提炼的 lessons 输出 entities 和 edges。", input, "GraphExtraction", sessionGraphSchema, &result.graphOutput); err != nil {
			return result, discoveredSplit, err
		}
		err = e.filterSessionGraph(ctx, ds, &result.graphOutput, nil, len(lessons), diagnostics)
		return result, discoveredSplit, err
	}
	result.Lessons = lessons
	if err := e.filterSessionGraph(ctx, ds, &result.graphOutput, remap, len(lessons), diagnostics); err != nil {
		return result, discoveredSplit, err
	}
	if len(lessons) == 0 {
		return result, discoveredSplit, nil
	}
	keptLessons, adjRemap, err := e.adjudicateLessons(ctx, run, ds, windowDate, lessons, diagnostics)
	if err != nil {
		return result, discoveredSplit, err
	}
	result.Lessons = keptLessons
	if adjRemap != nil {
		remapGraphAfterAdjudication(&result.graphOutput, adjRemap, len(keptLessons))
	}
	return result, discoveredSplit, nil
}

func entityKey(name, kind string) [2]string { return [2]string{NormalizeText(name), kind} }

func completionErrorCode(err error) string {
	var remote *engine.EngineError
	if errors.As(err, &remote) {
		return remote.Code
	}
	var schema *schemaError
	if errors.As(err, &schema) {
		return schema.code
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
	err := rows.Scan(&row.ID, &row.DatasetID, &row.SessionID, &row.UserID, &row.AgentID, &row.Kind, &row.DeliveryPurpose, &row.ContentHash, &payload, &row.ContextDate, &row.CreatedAt)
	if err == nil {
		row.Payload, err = parseEntryPayload(row.Kind, payload)
	}
	return row, err
}

func authorizeFirst(ctx context.Context, checks ...func(context.Context) error) error {
	for _, check := range checks {
		if check != nil {
			return check(ctx)
		}
	}
	return nil
}

func authorizeExtractWork(ctx context.Context, req engine.ExtractRequest) error {
	return authorizeFirst(ctx, req.AuthorizeWork, req.AuthorizeSessionWork)
}

func authorizeExtractResult(ctx context.Context, req engine.ExtractRequest) error {
	return authorizeFirst(ctx, req.AuthorizeResult, req.AuthorizeSessionResult, req.AuthorizeWork, req.AuthorizeSessionWork)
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
 CASE kind WHEN 'capture_qa' THEN 'qa' ELSE 'trace' END,delivery_purpose,
 `+messageHashSQL+`,`+messageContentSQL+`,
 coalesce(json_extract(meta_json,'$.context_date'),''),event_at
 FROM messages WHERE dataset_id=? AND (? OR session_id IN (SELECT value FROM json_each(?))) AND `+scopedMessageUserSQL+` AND archive_state='available'
 AND capture_phase='saved' AND entry_id<>'' AND kind IN ('capture_qa','capture_trace')
 AND (kind<>'capture_trace' OR delivery_purpose<>'archive_only')
AND (?='' OR (agent_id=? AND user_id=? AND extract_result_unknown=0
AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0
AND (entry_id IN (SELECT value FROM json_each(?)) OR extract_phase IN ('succeeded','reviewed_empty'))))
ORDER BY event_at,row_id`,
		req.Scope.DatasetID, len(req.SessionIDs) == 0, jsonList(req.SessionIDs), req.Scope.UserID, req.Scope.UserID,
		req.CaptureAgentID, req.CaptureAgentID, req.CaptureArchiveUserID, jsonList(req.ExpectedEntryIDs))
}

func groupReceipt(ctx context.Context, db sqliteutil.RowQueryer, ds, key string) ([]string, error) {
	raw, err := sqliteutil.Value[string](ctx, db, `SELECT coalesce(json_extract(payload_json,'$.document_ids'),'[]') FROM ops_records
 WHERE kind='extract_group_run' AND status='committed' AND scope_id=? AND ref_id=?`, ds, key)
	if err != nil {
		return nil, err
	}
	var docs []string
	err = json.Unmarshal([]byte(raw), &docs)
	return docs, err
}

func (e *Engine) extractSessions(ctx context.Context, req engine.ExtractRequest, run structuredRun, publisher MemoryPublisher, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	all, err := e.readSessionEntries(ctx, req)
	if err != nil {
		return err
	}
	sessions := map[string][]RawEntryRow{}
	available := make(map[string]bool, len(all))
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
		order = slices.Sorted(maps.Keys(sessions))
	}
	groupIndex := 0
	for _, session := range order {
		entries := sessions[session]
		var expected []string
		hashes := make(map[string]string, len(entries))
		hasClaimedQA := false
		hasSupportingTrace := false
		for _, entry := range entries {
			hashes[entry.ID] = entry.ContentHash
			if len(claimed) == 0 || claimed[entry.ID] {
				expected = append(expected, entry.ID)
				if entry.Kind == RawEntryKindQA {
					hasClaimedQA = true
				} else if entry.DeliveryPurpose == "tool_evidence" {
					hasSupportingTrace = true
				}
			}
		}

		turns := BuildTurns(entries)
		var windows []BudgetWindow
		var skipped, pending []string
		if hasClaimedQA || hasSupportingTrace {
			windows, skipped, pending = PackSessionWindows(turns, expected, maxWindowsPerRun)
		} else {
			windows, pending = PackBudgetWindows(turns, expected, maxWindowsPerRun)
		}
		if len(pending) > 0 {
			out.PendingGroups++
		}
		texts := buildSourceEntryTexts(entries)
		for i, window := range windows {
			groupIndex++
			key := contentHash(jsonList([]any{ds, session, window.ClaimedEntryIDs}))
			inputHashes := make([]string, 0, len(window.ClaimedEntryIDs))
			for _, id := range window.ClaimedEntryIDs {
				inputHashes = append(inputHashes, hashes[id])
			}
			digest := contentHash(jsonList([]any{key, window.FormattedText, window.LeadInContext, inputHashes}))
			var companions []sessionCommitGroup
			if len(window.TrimmedEntryIDs) > 0 {
				companions = append(companions, newReviewedEmptyGroup(ds, session, window.TrimmedEntryIDs, hashes))
			}
			if i == 0 && len(skipped) > 0 {
				companions = append(companions, newReviewedEmptyGroup(ds, session, skipped, hashes))
			}
			docs, err := groupReceipt(ctx, e.store.Reader(), ds, key)
			if err == nil {
				recordGroupResult(out, window.ClaimedEntryIDs, docs, true)
				if err := e.commitSessionGroups(ctx, req, ds, session, companions, hashes, out); err != nil {
					return err
				}
				continue
			}
			if !isMissing(err) {
				return err
			}
			windowDate := e.resolveSessionDate(window.SessionDate)
			diagStart := len(out.Diagnostics)
			result, discoveredSplit, err := e.distillWindow(ctx, run, ds, window, windowDate, texts, &out.Diagnostics)
			for j := diagStart; j < len(out.Diagnostics); j++ {
				if out.Diagnostics[j].Group == 0 {
					out.Diagnostics[j].Group = groupIndex
				}
			}
			if err != nil {
				detail := sessionErrorDiagnostic(err)
				detail.Group = groupIndex
				if detail.Code != "" {
					out.Failure = &detail
				}
				if completionErrorCode(err) == "evidence_rejected" {
					persist := context.WithoutCancel(ctx)
					if recordErr := e.store.WriteTx(persist, func(tx *sql.Tx) error {
						stamp := nowText()
						return sqliteutil.Exec(persist, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
                         VALUES(?,'extract_group_run',?,?,?,'failed','evidence_rejected',?,?,?)`, uuid.NewString(), ds, out.PipelineRunID, key, jsonList(map[string]any{"discovered_split": discoveredSplit, "diagnostic": detail, "terminated_at": stamp}), stamp, stamp)
					}); recordErr != nil {
						return errors.Join(err, recordErr)
					}
				}
				return err
			}
			groups := make([]sessionCommitGroup, 0, 1+len(companions))
			groups = append(groups, sessionCommitGroup{
				key:         key,
				digest:      digest,
				entryIDs:    window.ClaimedEntryIDs,
				sessionDate: windowDate,
				result:      result,
				publisher:   publisher,
			})
			groups = append(groups, companions...)
			if err := e.commitSessionGroups(ctx, req, ds, session, groups, hashes, out); err != nil {
				return err
			}
		}
		if len(windows) == 0 && len(skipped) > 0 {
			if err := e.commitSessionGroups(ctx, req, ds, session, []sessionCommitGroup{newReviewedEmptyGroup(ds, session, skipped, hashes)}, hashes, out); err != nil {
				return err
			}
		}
	}
	return nil
}

type sessionCommitGroup struct {
	key         string
	digest      string
	entryIDs    []string
	sessionDate string
	result      distillOutput
	publisher   MemoryPublisher
}

func newReviewedEmptyGroup(ds, session string, entryIDs []string, hashes map[string]string) sessionCommitGroup {
	key := contentHash(jsonList([]any{ds, session, entryIDs}))
	inputHashes := make([]string, 0, len(entryIDs))
	for _, id := range entryIDs {
		inputHashes = append(inputHashes, hashes[id])
	}
	digest := contentHash(jsonList([]any{key, "trimmed_supporting_traces", inputHashes}))
	return sessionCommitGroup{
		key:      key,
		digest:   digest,
		entryIDs: entryIDs,
	}
}

func (e *Engine) commitSessionGroups(ctx context.Context, req engine.ExtractRequest, ds, session string, groups []sessionCommitGroup, hashes map[string]string, out *engine.ExtractResult) error {
	if len(groups) == 0 {
		return nil
	}
	preReused := make([]bool, len(groups))
	preDocs := make([][]string, len(groups))
	needCommit := false
	for i, g := range groups {
		if len(g.entryIDs) == 0 {
			continue
		}
		docs, err := groupReceipt(ctx, e.store.Reader(), ds, g.key)
		if err == nil {
			preReused[i] = true
			preDocs[i] = docs
			continue
		}
		if !isMissing(err) {
			return err
		}
		needCommit = true
		if req.PrepareGroupCommit != nil {
			if err := req.PrepareGroupCommit(g.key, g.entryIDs); err != nil {
				return err
			}
		}
	}
	if !needCommit {
		for i, g := range groups {
			if len(g.entryIDs) == 0 {
				continue
			}
			recordGroupResult(out, g.entryIDs, preDocs[i], true)
		}
		return nil
	}
	var committedDocs [][]string
	var committedReused []bool
	err := e.publishExtraction(ctx, req, func(tx *sql.Tx) error {
		committedDocs = make([][]string, len(groups))
		committedReused = make([]bool, len(groups))
		for i, g := range groups {
			if len(g.entryIDs) == 0 {
				continue
			}
			if preReused[i] {
				committedDocs[i] = preDocs[i]
				committedReused[i] = true
				continue
			}
			docs, err := groupReceipt(ctx, tx, ds, g.key)
			if err == nil {
				committedDocs[i] = docs
				committedReused[i] = true
				continue
			}
			if !isMissing(err) {
				return err
			}
			if req.OnGroupCommitTx != nil {
				if err := req.OnGroupCommitTx(ctx, tx, g.key, g.digest); err != nil {
					return err
				}
			}
			date := e.resolveSessionDate(g.sessionDate)
			accepted := map[string]bool{}
			if len(g.result.Lessons) == 0 {
				docs = []string{}
			}
			for lessonIdx, lesson := range g.result.Lessons {
				id, err := g.publisher.PublishLessonTx(ctx, tx, ds, session, date, lesson, g.result.graphOutput, lessonIdx)
				if err != nil {
					return err
				}
				docs = append(docs, id)
				for _, source := range lesson.Sources {
					accepted[source] = true
				}
			}
			stamp := nowText()
			payload := jsonList(map[string]any{"document_ids": docs, "entry_ids": g.entryIDs, "group_input_digest": g.digest})
			receipt, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES(?,'extract_group_run',?,?,?,'committed',?,?,?)
 ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>''
 DO UPDATE SET payload_json=excluded.payload_json,status=excluded.status,error_code='',updated_at=excluded.updated_at
 WHERE ops_records.status IN ('running','failed') OR (
  json_extract(ops_records.payload_json,'$.group_input_digest')=json_extract(excluded.payload_json,'$.group_input_digest')
  AND json_array_length(ops_records.payload_json,'$.entry_ids')=json_array_length(excluded.payload_json,'$.entry_ids')
  AND NOT EXISTS(SELECT value FROM json_each(excluded.payload_json,'$.entry_ids')
   EXCEPT SELECT value FROM json_each(ops_records.payload_json,'$.entry_ids')))`,
				uuid.NewString(), ds, out.PipelineRunID, g.key, payload, stamp, stamp)
			if err := requireAffectedRows(receipt, err, 1, engine.ErrConflict); err != nil {
				return err
			}
			for _, entry := range g.entryIDs {
				phase := "reviewed_empty"
				if accepted[entry] {
					phase = "succeeded"
				}
				res, err := tx.ExecContext(ctx, `UPDATE messages SET extract_phase=?,extract_result_unknown=0,updated_at=?
 WHERE dataset_id=? AND session_id=? AND entry_id=? AND archive_state='available' AND `+scopedMessageUserSQL+` AND `+messageHashSQL+`=?`, phase, stamp, ds, session, entry, req.Scope.UserID, req.Scope.UserID, hashes[entry])
				if err := requireAffectedRows(res, err, 1, engine.ErrConflict); err != nil {
					return err
				}
			}
			committedDocs[i] = docs
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, g := range groups {
		if len(g.entryIDs) == 0 {
			continue
		}
		recordGroupResult(out, g.entryIDs, committedDocs[i], committedReused[i])
	}
	return nil
}

func recordGroupResult(out *engine.ExtractResult, entries, docs []string, reused bool) {
	if reused {
		out.ReusedGroups++
	}
	out.TouchedDocIDs = append(out.TouchedDocIDs, docs...)
	out.CoveredEntryIDs = append(out.CoveredEntryIDs, entries...)
}

// MemoryPublisher writes a validated lesson and its graph inside the group transaction.
type MemoryPublisher interface {
	PublishLessonTx(ctx context.Context, tx *sql.Tx, dataset, session, date string, lesson lessonOutput, graph graphOutput, index int) (string, error)
}

type sqliteMemoryPublisher struct{}

func (sqliteMemoryPublisher) PublishLessonTx(ctx context.Context, tx *sql.Tx, ds, session, date string, lesson lessonOutput, graph graphOutput, index int) (string, error) {
	hash, stamp, id := contentHash(lesson.Statement), nowText(), uuid.NewString()
	sources := jsonList(lesson.Sources)
	existing, err := sqliteutil.Value[string](ctx, tx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND content_hash=?
 AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 AND (?='' OR (agent_id=? AND session_id=? AND source_message_ids_json=?)) ORDER BY effective_date DESC,id LIMIT 1`,
		ds, hash, lesson.Type, lesson.StateKey, lesson.AgentID, lesson.AgentID, session, sources)
	if err == nil {
		if err := applyExplicitSupersedesTx(ctx, tx, ds, existing, date, stamp, lesson.SupersedeIDs); err != nil {
			return "", err
		}
		return existing, nil
	}
	if !isMissing(err) {
		return "", err
	}
	meta := jsonList(map[string]any{"extract_state": "extracted", "why_learned": lesson.WhyLearned, "node_set": []string{"session_learnings"}, "source_entry_ids": lesson.Sources})
	memory := memoryWrite{
		id: id, dataset: ds, kind: "memory", title: lesson.Title, content: lesson.Statement,
		hash: hash, session: session, agent: lesson.AgentID, date: date, stamp: stamp,
		lessonType: lesson.Type, stateKey: lesson.StateKey, metadata: meta,
		sources: lesson.Sources, terms: lesson.SearchTerms, phrases: lesson.SourcePhrases,
	}
	if err := memory.insert(ctx, tx); err != nil {
		return "", err
	}
	if err := storeGraph(ctx, tx, ds, id, hash, date, graph, index); err != nil {
		return "", err
	}
	winnerID := id
	if lesson.StateKey != "" {
		ids, err := sqliteutil.Strings(ctx, tx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 ORDER BY effective_date DESC,(id=?) DESC,id`, ds, lesson.Type, lesson.StateKey, id)
		if err != nil {
			return "", err
		}
		winnerID = ids[0]
		for _, loser := range ids[1:] {
			if err := forgetMemoryIndexes(ctx, tx, ds, []string{loser}); err != nil {
				return "", err
			}
			if err := sqliteutil.Exec(ctx, tx, "UPDATE memories SET lifecycle_state='superseded',superseded_by_id=?,updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", winnerID, stamp, v30SortTSDescKey(stamp), ds, loser); err != nil {
				return "", err
			}
		}
	}
	if winnerID == id {
		if err := applyExplicitSupersedesTx(ctx, tx, ds, winnerID, date, stamp, lesson.SupersedeIDs); err != nil {
			return "", err
		}
	}
	return winnerID, nil
}

func (e *Engine) extractDocuments(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	groupIndex := 0
	for _, id := range uniqueStrings(req.DocIDs) {
		item, err := e.GetItem(ctx, req.Scope, id)
		if err != nil {
			return err
		}
		var graphs []graphOutput
		body := item.Content
		for {
			groupIndex++
			count := min(len(body), DefaultWindowMaxChars)
			for count < len(body) && !utf8.RuneStart(body[count]) {
				count--
			}
			input := "DOC_ID: " + id + "\nTITLE: " + item.Label + "\nCONTENT\n" + body[:count]
			diagStart := len(out.Diagnostics)
			graph, err := e.extractDocumentGraph(ctx, run, ds, input, &out.Diagnostics)
			for j := diagStart; j < len(out.Diagnostics); j++ {
				if out.Diagnostics[j].Group == 0 {
					out.Diagnostics[j].Group = groupIndex
				}
			}
			if err != nil {
				detail := sessionErrorDiagnostic(err)
				detail.Group = groupIndex
				if detail.Code != "" {
					out.Failure = &detail
				}
				return err
			}
			graphs = append(graphs, graph)
			body = body[count:]
			if body == "" {
				break
			}
		}
		err = e.publishExtraction(ctx, req, func(tx *sql.Tx) error {
			current, err := readItem(ctx, tx, req.Scope, id)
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
			return sqliteutil.Exec(ctx, tx, "UPDATE memories SET meta_json=json_set(meta_json,'$.extract_state','extracted'),updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), ds, id)
		})
		if err != nil {
			return err
		}
		out.TouchedDocIDs = append(out.TouchedDocIDs, id)
	}
	return nil
}

func (e *Engine) extractDocumentGraph(ctx context.Context, run structuredRun, dataset, input string, diagnostics *[]engine.ExtractionDiagnostic) (graphOutput, error) {
	var graph graphOutput
	if err := run.call(ctx, getPrompt("document_distill_and_graph"), input, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
		return graph, err
	}
	err := e.filterSessionGraph(ctx, dataset, &graph, nil, 1, diagnostics)
	return graph, err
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
			var err error
			if entity, ok := entities[key]; ok {
				ids[i], err = repo.upsertEntityTx(ctx, tx, ds, entity)
			} else {
				ids[i], err = sqliteutil.Value[string](ctx, tx, "SELECT id FROM graph_entities WHERE dataset_id=? AND norm_name=? AND entity_type=?", ds, key[0], key[1])
			}
			if err != nil {
				return err
			}
		}
		if ids[0] == ids[1] {
			continue
		}
		record := GraphEdgeRecord{DatasetID: ds, SourceID: ids[0], TargetID: ids[1], Relation: edge.Rel, Fact: edge.Fact, SourceDate: date}
		source := GraphSource{DocumentID: doc, ContentHash: hash}
		if err := repo.addSourceTx(ctx, tx, record, source); err != nil {
			return err
		}
	}
	return nil
}
