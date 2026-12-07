package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

func parseSourceIndex(raw json.RawMessage) int {
	var value int
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value, _ = strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(text), "#"))
	}
	return value
}

func (l *lessonOutput) UnmarshalJSON(raw []byte) error {
	type lesson lessonOutput
	var fields struct {
		*lesson
		Indices json.RawMessage `json:"source_indices"`
		Terms   json.RawMessage `json:"search_terms"`
		Phrases json.RawMessage `json:"source_phrases"`
	}
	fields.lesson = (*lesson)(l)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields.Indices != nil {
		var indices []json.RawMessage
		if json.Unmarshal(fields.Indices, &indices) != nil {
			indices = []json.RawMessage{fields.Indices}
		}
		l.SourceIndices = make([]int, len(indices))
		for i, index := range indices {
			l.SourceIndices[i] = parseSourceIndex(index)
		}
	}
	var terms []json.RawMessage
	if json.Unmarshal(fields.Terms, &terms) == nil {
		for _, raw := range terms {
			var term string
			if json.Unmarshal(raw, &term) == nil {
				l.SearchTerms = append(l.SearchTerms, term)
			}
		}
	}
	if fields.Phrases != nil && json.Unmarshal(fields.Phrases, &l.SourcePhrases) != nil {
		l.SourcePhrases = []SourcePhrase{{SourceIndex: -1}}
	}
	return nil
}

func decodeSessionOutput(raw string, target any) error {
	if !json.Valid([]byte(raw)) {
		return bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return bridgeOutputDetailError("completion_schema_invalid", "", "type_mismatch", "object")
	}
	var graph *graphOutput
	if result, ok := target.(*distillOutput); ok {
		var lessons []json.RawMessage
		field, present := fields["lessons"]
		if !present {
			return bridgeOutputDetailError("completion_schema_invalid", "lessons", "missing_required", "array")
		}
		if len(field) == 0 || bytes.Equal(bytes.TrimSpace(field), []byte("null")) || json.Unmarshal(field, &lessons) != nil {
			return bridgeOutputDetailError("completion_schema_invalid", "lessons", "type_mismatch", "array")
		}
		result.Lessons = appendDecodedItems(result.Lessons, lessons, lessonOutput{})
		graph = &result.graphOutput
	} else {
		graph = target.(*graphOutput)
	}
	graph.Entities = decodeGraphItems(graph.Entities, fields["entities"], entityOutput{})
	graph.Edges = decodeGraphItems(graph.Edges, fields["edges"], edgeOutput{LessonIndex: -1})
	return nil
}

func decodeGraphItems[T any](items []T, raw json.RawMessage, fallback T) []T {
	var fields []json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	return appendDecodedItems(items, fields, fallback)
}

// Keep invalid array slots so evidence diagnostics and lesson indexes still
// refer to the original model response positions.
func appendDecodedItems[T any](items []T, fields []json.RawMessage, fallback T) []T {
	for _, raw := range fields {
		item := fallback
		if json.Unmarshal(raw, &item) != nil {
			item = fallback
		}
		items = append(items, item)
	}
	return items
}

func normalizedSearchTerms(terms []string) []string {
	var result []string
	seen := map[string]bool{}
	for _, term := range terms {
		term = strings.Join(strings.Fields(term), " ")
		key := NormalizeText(term)
		if key == "" || seen[key] || len([]rune(term)) > 80 || strings.ContainsFunc(term, unicode.IsControl) ||
			isOpaqueOrSensitiveTraceValue("", term) {
			continue
		}
		seen[key] = true
		result = append(result, term)
		if len(result) == 6 {
			break
		}
	}
	return result
}

func (lesson *lessonOutput) normalizeType() (code, fieldSuffix string) {
	switch lesson.Type {
	case "state", "pitfall":
		lesson.StateKey = strings.ToLower(strings.TrimSpace(lesson.StateKey))
		if lesson.Type == "state" && lesson.StateKey == "" {
			return "lesson_state_key_required", ".state_key"
		}
	case "convention", "location", "change", "constraint", "other":
		lesson.StateKey = ""
	default:
		return "lesson_type_invalid", ".lesson_type"
	}
	return "", ""
}

func filterSessionLessons(lessons []lessonOutput, window BudgetWindow, texts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic) ([]lessonOutput, map[int]int, error) {
	var kept []lessonOutput
	remap := make(map[int]int, len(lessons))
	claimed := window.ClaimedEntryIDs
	for i, lesson := range lessons {
		path := fmt.Sprintf("lessons[%d]", i)
		record := func(code, field string) {
			recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{Code: code, Field: field})
		}
		if strings.TrimSpace(lesson.Title) == "" || strings.TrimSpace(lesson.Statement) == "" || strings.TrimSpace(lesson.WhyLearned) == "" {
			record("lesson_invalid", path)
			continue
		}
		if code, suffix := lesson.normalizeType(); code != "" {
			record(code, path+suffix)
			continue
		}
		indices := lesson.SourceIndices
		if indices == nil {
			for _, id := range lesson.Sources {
				indices = append(indices, slices.Index(claimed, id)+1)
			}
		}
		lesson.Sources, lesson.SourceIndices = nil, nil
		for j, index := range indices {
			if index <= 0 || index > len(claimed) {
				record("source_index_stripped", fmt.Sprintf("%s.source_indices[%d]", path, j))
				continue
			}
			id := claimed[index-1]
			if !slices.Contains(lesson.Sources, id) {
				lesson.Sources = append(lesson.Sources, id)
			}
		}
		if len(lesson.Sources) == 0 {
			record("lesson_rejected_no_valid_source", path)
			continue
		}
		if err := resolveLessonSourcePhrases(&lesson, i, claimed, texts, window.ReadOnlyQATexts, diagnostics); err != nil {
			record("lesson_rejected_falsified_evidence", path)
			continue
		}
		lesson.SearchTerms = normalizedSearchTerms(lesson.SearchTerms)
		remap[i] = len(kept)
		kept = append(kept, lesson)
	}
	if len(lessons) > 0 && len(kept) == 0 {
		return nil, nil, &schemaError{"evidence_rejected"}
	}
	return kept, remap, nil
}

func (e *Engine) filterSessionGraph(ctx context.Context, ds string, graph *graphOutput, remap map[int]int, lessonCount int, diagnostics *[]engine.ExtractionDiagnostic) error {
	if lessonCount == 0 {
		graph.Entities, graph.Edges = nil, nil
		return nil
	}
	kinds := map[string][]string{}
	var entities []entityOutput
	record := func(code, field string, index int) {
		recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{Code: code, Field: fmt.Sprintf("%s[%d]", field, index)})
	}
	for i, entity := range graph.Entities {
		entity.Type = strings.TrimSpace(entity.Type)
		key := entityKey(entity.Name, entity.Type)
		if key[0] == "" || key[1] == "" {
			record("graph_entity_invalid", "entities", i)
			continue
		}
		if slices.Contains(kinds[key[0]], key[1]) {
			continue
		}
		kinds[key[0]] = append(kinds[key[0]], key[1])
		entities = append(entities, entity)
	}
	loaded := map[string]bool{}
	resolve := func(name, kind string) (string, bool, error) {
		norm := NormalizeText(name)
		if norm == "" {
			return "", false, nil
		}
		if !loaded[norm] {
			stored, err := sqliteutil.Strings(ctx, e.store.Reader(), "SELECT entity_type FROM graph_entities WHERE dataset_id=? AND norm_name=?", ds, norm)
			if err != nil {
				return "", false, err
			}
			for _, t := range stored {
				if !slices.Contains(kinds[norm], t) {
					kinds[norm] = append(kinds[norm], t)
				}
			}
			loaded[norm] = true
		}
		if slices.Contains(kinds[norm], kind) {
			return kind, true, nil
		}
		if len(kinds[norm]) == 1 {
			return kinds[norm][0], true, nil
		}
		return "", false, nil
	}
	var edges []edgeOutput
	rejected, kept := map[[2]string]bool{}, map[[2]string]bool{}
	markRejected := func(name, kind string, resolved bool) {
		key := entityKey(name, kind)
		if resolved {
			rejected[key] = true
			return
		}
		for _, candidate := range kinds[key[0]] {
			rejected[entityKey(name, candidate)] = true
		}
	}
	for i, edge := range graph.Edges {
		validLesson := true
		if remap != nil {
			edge.LessonIndex, validLesson = remap[edge.LessonIndex]
		}
		src, srcOK, err := resolve(edge.SrcName, strings.TrimSpace(edge.SrcType))
		if err != nil {
			return err
		}
		dst, dstOK, err := resolve(edge.DstName, strings.TrimSpace(edge.DstType))
		if err != nil {
			return err
		}
		srcKey, dstKey := entityKey(edge.SrcName, src), entityKey(edge.DstName, dst)
		switch {
		case !validLesson || edge.LessonIndex < 0 || edge.LessonIndex >= lessonCount ||
			strings.TrimSpace(edge.Rel) == "" || strings.TrimSpace(edge.Fact) == "":
			record("graph_edge_invalid", "edges", i)
		case !srcOK || !dstOK:
			record("graph_endpoint_invalid", "edges", i)
		case srcKey == dstKey:
			record("graph_edge_invalid", "edges", i)
		default:
			edge.SrcType, edge.DstType = src, dst
			edges = append(edges, edge)
			kept[srcKey], kept[dstKey] = true, true
			continue
		}
		markRejected(edge.SrcName, src, srcOK)
		markRejected(edge.DstName, dst, dstOK)
	}
	entities = slices.DeleteFunc(entities, func(entity entityOutput) bool {
		key := entityKey(entity.Name, entity.Type)
		return rejected[key] && !kept[key]
	})
	graph.Entities, graph.Edges = entities, edges
	return nil
}
