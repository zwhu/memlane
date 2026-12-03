package native

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	minSourcePhraseRunes = 2
	maxSourcePhraseRunes = 160
	maxSourcePhrases     = 8
)

// SourcePhrase is a short verbatim snippet from a claimed raw entry that is
// verified against the original entry text before being indexed in chunks_fts.
type SourcePhrase struct {
	EntryID string `json:"entry_id"`
	Role    string `json:"role"`
	Phrase  string `json:"phrase"`
}

type sourceEntryTexts struct {
	Kind       RawEntryKind
	User       string
	Assistant  string
	Tool       string
	ToolValues []string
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

func traceSourceText(payload map[string]any) (string, []string) {
	if len(payload) == 0 {
		return "", nil
	}
	var parts, values []string
	for _, key := range []string{"origin_function", "tool_name", "error_message", "status"} {
		if v := field(payload, key); v != "" {
			parts = append(parts, v)
		}
	}
	for _, key := range []string{"method_params", "method_return_value", "params", "result"} {
		raw, ok := payload[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				parts = append(parts, v)
				var decoded any
				if json.Unmarshal([]byte(v), &decoded) == nil {
					values = appendSourceJSONValues(values, decoded)
				}
			}
		default:
			if data, err := json.Marshal(v); err == nil && len(data) > 0 {
				parts = append(parts, string(data))
				var decoded any
				if json.Unmarshal(data, &decoded) == nil {
					values = appendSourceJSONValues(values, decoded)
				}
			}
		}
	}
	return normalizeForPhraseMatch(strings.Join(parts, "\n")), values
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
			text, values := traceSourceText(row.Payload)
			out[row.ID] = sourceEntryTexts{
				Kind:       RawEntryKindTrace,
				Tool:       text,
				ToolValues: values,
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
		var sourceText string
		switch {
		case entry.Kind == RawEntryKindQA && role == "user":
			sourceText = entry.User
		case entry.Kind == RawEntryKindQA && role == "assistant":
			sourceText = entry.Assistant
		case entry.Kind == RawEntryKindTrace && role == "tool":
			sourceText = entry.Tool
		default:
			dropped++
			continue
		}
		matched := strings.Contains(sourceText, normPhrase)
		if !matched && role == "tool" {
			matched = slices.ContainsFunc(entry.ToolValues, func(value string) bool {
				return strings.Contains(value, normPhrase)
			})
		}
		if !matched {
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
