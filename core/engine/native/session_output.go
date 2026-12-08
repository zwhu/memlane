package native

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/core/engine"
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

func decodeSessionOutput(raw string, target *distillOutput) error {
	if !json.Valid([]byte(raw)) {
		return bridgeOutputDetailError("completion_schema_invalid", "", "invalid_json", "")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return bridgeOutputDetailError("completion_schema_invalid", "", "type_mismatch", "object")
	}
	var lessons []json.RawMessage
	field, present := fields["lessons"]
	if !present {
		return bridgeOutputDetailError("completion_schema_invalid", "lessons", "missing_required", "array")
	}
	if len(field) == 0 || bytes.Equal(bytes.TrimSpace(field), []byte("null")) || json.Unmarshal(field, &lessons) != nil {
		return bridgeOutputDetailError("completion_schema_invalid", "lessons", "type_mismatch", "array")
	}
	target.Lessons = appendDecodedItems(target.Lessons, lessons, lessonOutput{})
	return nil
}

// Keep invalid array slots so evidence diagnostics still refer to the original
// model response positions.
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

func normalizedSearchTerms(terms []string, title, content string) []string {
	return filterSearchTerms(terms, title, content)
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

func filterSessionLessons(lessons []lessonOutput, window BudgetWindow, texts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic) ([]lessonOutput, error) {
	var kept []lessonOutput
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
		lesson.SearchTerms = normalizedSearchTerms(lesson.SearchTerms, lesson.Title, lesson.Statement)
		kept = append(kept, lesson)
	}
	if len(lessons) > 0 && len(kept) == 0 {
		return nil, &schemaError{"evidence_rejected"}
	}
	return kept, nil
}

func filterDocumentLessons(lessons []lessonOutput, diagnostics *[]engine.ExtractionDiagnostic) []lessonOutput {
	var kept []lessonOutput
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
		lesson.SourceIndices = nil
		lesson.SourcePhrases = nil
		lesson.SearchTerms = normalizedSearchTerms(lesson.SearchTerms, lesson.Title, lesson.Statement)
		kept = append(kept, lesson)
	}
	return kept
}
