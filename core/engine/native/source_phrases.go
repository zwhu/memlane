package native

import (
	"encoding/json"
	"fmt"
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
// verified against the original entry text before being indexed in chunks_fts.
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
		p.SourceIndex = parseSourceIndex(fields.Index)
		if p.SourceIndex == 0 {
			p.SourceIndex = -1
		}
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
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	var b strings.Builder
	b.Grow(len(joined))
	for i := 0; i < len(joined); i++ {
		c := joined[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func traceSourceValues(payload map[string]any) []string {
	var values []string
	retained := retainedTraceFields(payload)
	for _, key := range append([]string{"origin_function", "tool_name", "tool", "status"}, traceSnippetKeys[:]...) {
		if retained[key] {
			values = appendRetainedTraceValues(values, payload[key], true)
			continue
		}
		if value := field(payload, key); value != "" {
			values = append(values, normalizeForPhraseMatch(value))
		}
	}
	for _, key := range []string{"method_params", "method_return_value", "tool_input", "params", "result"} {
		raw := payload[key]
		if retained[key] {
			values = appendRetainedTraceValues(values, raw, true)
			continue
		}
		if raw == nil {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			data, err := json.Marshal(raw)
			if err != nil {
				continue
			}
			value = string(data)
		}
		values = append(values, normalizeForPhraseMatch(value))
		var decoded any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			values = appendSourceJSONValues(values, decoded)
		}
	}
	for _, key := range []string{"output", "tool_output"} {
		if retained[key] {
			values = appendRetainedTraceValues(values, payload[key], true)
		}
	}
	return values
}

func appendSourceJSONValues(out []string, value any) []string {
	switch v := value.(type) {
	case string:
		out = append(out, normalizeForPhraseMatch(v))
	case []any:
		for _, child := range v {
			out = appendSourceJSONValues(out, child)
		}
	case map[string]any:
		for _, child := range v {
			out = appendSourceJSONValues(out, child)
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

func verifySourcePhrases(candidates []SourcePhrase, claimedIDs, lessonSourceIDs []string, entryTexts map[string]sourceEntryTexts) ([]SourcePhrase, int) {
	if len(candidates) == 0 {
		return nil, 0
	}
	type dedupeKey struct {
		entryID string
		role    string
		phrase  string
	}
	seen := make(map[dedupeKey]bool, len(candidates))
	verified := make([]SourcePhrase, 0, min(len(candidates), maxSourcePhrases))
	dropped := 0
	for _, cand := range candidates {
		entryID := strings.TrimSpace(cand.EntryID)
		role := strings.ToLower(strings.TrimSpace(cand.Role))
		rawPhrase := strings.TrimSpace(cand.Phrase)
		normPhrase := normalizeForPhraseMatch(rawPhrase)
		runeCount := utf8.RuneCountInString(normPhrase)
		if entryID == "" || runeCount < minSourcePhraseRunes || runeCount > maxSourcePhraseRunes {
			dropped++
			continue
		}
		if !slices.Contains(claimedIDs, entryID) || !slices.Contains(lessonSourceIDs, entryID) {
			dropped++
			continue
		}
		entry, ok := entryTexts[entryID]
		if !ok {
			dropped++
			continue
		}
		if !matchesSourcePhrase(entry, role, normPhrase) {
			dropped++
			continue
		}
		key := dedupeKey{entryID: entryID, role: role, phrase: normPhrase}
		if seen[key] {
			continue
		}
		if len(verified) >= maxSourcePhrases {
			dropped++
			continue
		}
		seen[key] = true
		verified = append(verified, SourcePhrase{
			EntryID: entryID,
			Role:    role,
			Phrase:  rawPhrase,
		})
	}
	return verified, dropped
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
	if len(phrases) == 0 {
		return nil
	}
	out := make([]string, 0, len(phrases))
	for _, p := range phrases {
		if s := strings.TrimSpace(p.Phrase); s != "" {
			out = append(out, s)
		}
	}
	return out
}
