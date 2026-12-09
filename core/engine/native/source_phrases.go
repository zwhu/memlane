package native

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

const (
	minSourcePhraseRunes = 2
	maxSourcePhraseRunes = 160
	maxSourcePhrases     = 8
)

// SourcePhrase is a short verbatim snippet from a claimed raw entry that is
// verified against the original entry text before being indexed in search_fts.
type SourcePhrase struct {
	SourceIndex int    `json:"source_index,omitempty"`
	EntryID     string `json:"entry_id"`
	Role        string `json:"role"`
	Phrase      string `json:"phrase"`
}

type sourceEntryTexts struct {
	Kind       RawEntryKind
	User       string
	Assistant  string
	ToolValues []string
}

func (p *SourcePhrase) UnmarshalJSON(raw []byte) error {
	type phrase SourcePhrase
	var fields struct {
		*phrase
		Index json.RawMessage `json:"source_index"`
	}
	fields.phrase = (*phrase)(p)
	if json.Unmarshal(raw, &fields) != nil {
		*p = SourcePhrase{SourceIndex: -1}
		return nil
	}
	if fields.Index != nil {
		p.SourceIndex = cmp.Or(parseSourceIndex(fields.Index), -1)
	}
	return nil
}

func resolveLessonSourcePhrases(lesson *lessonOutput, index int, claimed []string, texts map[string]sourceEntryTexts, readOnlyQA []string, diagnostics *[]engine.ExtractionDiagnostic) error {
	field := fmt.Sprintf("lessons[%d].source_phrases", index)
	if len(lesson.SourcePhrases) == 0 {
		recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{Code: "source_phrase_omitted", Field: field})
		lesson.SourcePhrases = nil
		return nil
	}
	seen := make(map[SourcePhrase]bool)
	var verified []SourcePhrase
	for i, candidate := range lesson.SourcePhrases {
		path := fmt.Sprintf("%s[%d]", field, i)
		role := strings.ToLower(strings.TrimSpace(candidate.Role))
		rawPhrase := strings.TrimSpace(candidate.Phrase)
		phrase := normalizeForPhraseMatch(rawPhrase)
		position := candidate.SourceIndex
		if position == 0 {
			position = slices.Index(claimed, candidate.EntryID) + 1
		}
		if position <= 0 || position > len(claimed) {
			recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{Code: "source_index_stripped", Field: path + ".source_index"})
			continue
		}
		id := claimed[position-1]
		entry := texts[id]
		canonicalRole := matchedSourceRole(entry, role, phrase)
		listed := slices.Contains(lesson.Sources, id)
		diagnostic := engine.ExtractionDiagnostic{Role: role, SourcePosition: position}
		if canonicalRole == "" {
			diagnostic = unmatchedSourcePhrase(diagnostic, path, id, phrase, listed, claimed, texts, readOnlyQA)
			recordExtractionDiagnostic(diagnostics, diagnostic)
			continue
		}
		key := SourcePhrase{EntryID: id, Role: canonicalRole, Phrase: phrase}
		if seen[key] || len(verified) >= maxSourcePhrases {
			continue
		}
		diagnostic.Role = canonicalRole
		if !listed && !sufficientSourceWideningEvidence(phrase) {
			diagnostic.Code, diagnostic.Field = "source_phrase_entry_unlisted", path+".entry_id"
			recordExtractionDiagnostic(diagnostics, diagnostic)
			continue
		}
		seen[key] = true
		verified = append(verified, SourcePhrase{EntryID: id, Role: canonicalRole, Phrase: rawPhrase})
		if canonicalRole != role {
			diagnostic.Code, diagnostic.Field = "source_phrase_role_repaired", path+".role"
			recordExtractionDiagnostic(diagnostics, diagnostic)
		}
		if !listed {
			lesson.Sources = append(slices.Clip(lesson.Sources), id)
			diagnostic.Code, diagnostic.Field = "lesson_source_repaired", path+".entry_id"
			recordExtractionDiagnostic(diagnostics, diagnostic)
		}
	}
	if len(verified) == 0 {
		return sourceDiagnostic("lesson_rejected_falsified_evidence", field, 0, 0)
	}
	lesson.SourcePhrases = verified
	return nil
}

func matchedSourceRole(entry sourceEntryTexts, role, phrase string) string {
	if matchesSourcePhrase(entry, role, phrase) {
		return role
	}
	if entry.Kind == RawEntryKindQA && (role == "user" || role == "assistant") {
		opposite := "user"
		if role == "user" {
			opposite = "assistant"
		}
		if matchesSourcePhrase(entry, opposite, phrase) {
			return opposite
		}
	}
	return ""
}

func unmatchedSourcePhrase(d engine.ExtractionDiagnostic, path, entryID, phrase string, listed bool, claimed []string, texts map[string]sourceEntryTexts, readOnlyQA []string) engine.ExtractionDiagnostic {
	d.Code, d.Field = "source_phrase_entry_unlisted", path+".entry_id"
	if listed {
		d.Code, d.Field = "source_phrase_unmatched", path+".phrase"
		for i, other := range claimed {
			if other == entryID || !matchesSourcePhrase(texts[other], d.Role, phrase) {
				continue
			}
			if d.OtherPosition > 0 {
				d.Code, d.OtherPosition = "source_phrase_ambiguous", 0
				return d
			}
			d.Code, d.OtherPosition = "source_phrase_wrong_entry", i+1
		}
	}
	if d.OtherPosition == 0 && texts[entryID].Kind == RawEntryKindTrace && matchesReadOnlyQATexts(readOnlyQA, phrase) {
		d.Reason = "qa_header_match"
	}
	return d
}

func matchesReadOnlyQATexts(texts []string, phrase string) bool {
	if n := utf8.RuneCountInString(phrase); n < minSourcePhraseRunes || n > maxSourcePhraseRunes {
		return false
	}
	return slices.ContainsFunc(texts, func(text string) bool {
		return strings.Contains(normalizeForPhraseMatch(text), phrase)
	})
}

func sufficientSourceWideningEvidence(phrase string) bool {
	minRunes := 8
	if hasHan(phrase) {
		minRunes = 4
	}
	return utf8.RuneCountInString(phrase) >= minRunes
}

func normalizeForPhraseMatch(s string) string {
	text := []byte(strings.Join(strings.Fields(s), " "))
	for i, ch := range text {
		if ch >= 'A' && ch <= 'Z' {
			text[i] += 'a' - 'A'
		}
	}
	return string(text)
}

var traceRetentionMarker = regexp.MustCompile(`⟦(?:media omitted; chars=[0-9]+|file content omitted; (?:chars|items)=[0-9]+|omitted [0-9]+ runes|omitted members)⟧`)
var traceTextKeys = append([]string{"origin_function", "tool_name", "tool", "status"}, traceSnippetKeys[:]...)
var traceContainerKeys = []string{"method_params", "method_return_value", "tool_input", "params", "result"}

func traceSourceValues(payload map[string]any) []string {
	retention, _ := payload["trace_retention"].(map[string]any)
	var retained []string
	switch retention["version"] {
	case float64(1), json.Number("1"), 1:
		retained = listField(retention, "fields")
	}
	var values []string
	for _, keys := range [][]string{traceTextKeys, traceContainerKeys, {"output", "tool_output"}} {
		for _, key := range keys {
			if slices.Contains(retained, key) {
				values = appendTraceEvidence(values, key, payload[key], true, true)
			}
		}
	}
	for _, key := range traceTextKeys {
		if text := field(payload, key); text != "" && !slices.Contains(retained, key) {
			values = append(values, normalizeForPhraseMatch(text))
		}
	}
	for _, key := range traceContainerKeys {
		value := payload[key]
		if value == nil || slices.Contains(retained, key) {
			continue
		}
		text, ok := value.(string)
		if !ok {
			raw, err := json.Marshal(value)
			if err != nil {
				continue
			}
			text = string(raw)
		}
		values = append(values, normalizeForPhraseMatch(text))
		var decoded any
		if json.Unmarshal([]byte(text), &decoded) == nil {
			values = appendTraceEvidence(values, key, decoded, false, false)
		}
	}
	return values
}

// Retention markers separate distinct pieces of source text. Preserve numeric
// spelling and keep synthetic omission members out of the evidence.
func appendTraceEvidence(out []string, key string, value any, retained, unpack bool) []string {
	switch v := value.(type) {
	case map[string]any:
		for name, child := range v {
			out = appendTraceEvidence(out, name, child, retained, unpack)
		}
	case []any:
		for _, child := range v {
			out = appendTraceEvidence(out, "", child, retained, unpack)
		}
	case string:
		if !retained {
			return append(out, normalizeForPhraseMatch(v))
		}
		if v == "⟦omitted members⟧" && strings.HasPrefix(key, "_memlane_omitted") {
			return out
		}
		if unpack {
			var decoded any
			if decodeNumberedJSON(v, &decoded) == nil {
				switch decoded.(type) {
				case map[string]any, []any:
					return appendTraceEvidence(out, "", decoded, true, false)
				}
			}
		}
		for _, part := range traceRetentionMarker.Split(v, -1) {
			if text := normalizeForPhraseMatch(part); text != "" {
				out = append(out, text)
			}
		}
	case json.Number:
		if retained {
			out = append(out, v.String())
		}
	case bool, float64, int:
		if retained {
			raw, _ := json.Marshal(v)
			out = append(out, string(raw))
		}
	}
	return out
}

func buildSourceEntryTexts(rows []RawEntryRow) map[string]sourceEntryTexts {
	out := make(map[string]sourceEntryTexts, len(rows))
	for _, row := range rows {
		switch row.Kind {
		case RawEntryKindQA:
			out[row.ID] = sourceEntryTexts{
				Kind:      RawEntryKindQA,
				User:      normalizeForPhraseMatch(field(row.Payload, "question")),
				Assistant: normalizeForPhraseMatch(field(row.Payload, "answer")),
			}
		case RawEntryKindTrace:
			out[row.ID] = sourceEntryTexts{
				Kind:       RawEntryKindTrace,
				ToolValues: traceSourceValues(row.Payload),
			}
		}
	}
	return out
}

func matchesSourcePhrase(entry sourceEntryTexts, role, phrase string) bool {
	normalized := normalizeForPhraseMatch(phrase)
	if n := utf8.RuneCountInString(normalized); n < minSourcePhraseRunes || n > maxSourcePhraseRunes {
		return false
	}
	switch {
	case entry.Kind == RawEntryKindQA && role == "user":
		return strings.Contains(entry.User, normalized)
	case entry.Kind == RawEntryKindQA && role == "assistant":
		return strings.Contains(entry.Assistant, normalized)
	case entry.Kind == RawEntryKindTrace && role == "tool":
		return slices.ContainsFunc(entry.ToolValues, func(value string) bool {
			return strings.Contains(value, normalized)
		})
	default:
		return false
	}
}

func extractPhraseStrings(phrases []SourcePhrase) []string {
	var out []string
	for _, p := range phrases {
		if s := strings.TrimSpace(p.Phrase); s != "" {
			out = append(out, s)
		}
	}
	return out
}
