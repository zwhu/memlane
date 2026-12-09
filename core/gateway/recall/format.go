package recall

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

const (
	DefaultContextMaxChars   = 6000
	DefaultPassageMaxChars   = 1200
	minTruncatedPassageChars = 80

	// OrdinaryHookFollowupNote guides agents on first-turn automatic recall when
	// the top lexical summaries are insufficient, without inducing spurious searches
	// on ordinary coding tasks.
	OrdinaryHookFollowupNote = "> 首轮自动快查摘要（非全量）。仅当任务确需核查项目历史约定或会话原话、且下文不足时，可调 Memlane `recall` 换词检索，或以 `mem:<id>` 为 `document_id` 调 `read_archive` 查原文。"
)

type FormatOptions struct {
	CommonDatasetID string
	SessionID       string
	Channel         string
	Purpose         string
	MaxChars        int
	MaxPassageChars int
}

// IsCompactionPurpose reports whether a recall purpose represents compaction context restoration.
func IsCompactionPurpose(purpose string) bool {
	return purpose == "compact_restore" || purpose == "precompact"
}

func FilterCurrentSessionHits(hits []engine.SearchHit, sessionID, purpose string) []engine.SearchHit {
	return FilterHitsForSession(hits, sessionID, purpose, false, nil)
}

func FilterHitsForSession(hits []engine.SearchHit, sessionID, purpose string, suppressCurrentSessionRaw bool, suppressedEntryIDs map[string]struct{}) []engine.SearchHit {
	sid := strings.TrimSpace(sessionID)
	ordinary := purpose == ""
	if len(hits) == 0 || ordinary && sid == "" ||
		!ordinary && (!suppressCurrentSessionRaw || !IsCompactionPurpose(purpose)) {
		return hits
	}

	filtered := make([]engine.SearchHit, 0, len(hits))
	for _, hit := range hits {
		if ordinary {
			if isCurrentSessionHit(hit, sid) {
				continue
			}
		} else {
			if entryID, rawQA := strings.CutPrefix(hit.DocumentID, "rawqa:"); rawQA && len(suppressedEntryIDs) > 0 {
				if _, suppressed := suppressedEntryIDs[strings.TrimSpace(entryID)]; suppressed {
					continue
				}
			}
			if sid != "" && isCurrentSessionHit(hit, sid) && isRawTranscriptHit(hit) {
				continue
			}
		}
		filtered = append(filtered, hit)
	}
	return filtered
}

func isCurrentSessionHit(hit engine.SearchHit, sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return false
	}
	if strings.TrimSpace(hit.SessionID) == sid {
		return true
	}
	if hit.Metadata != nil {
		for _, key := range []string{"session_id", "source_session_id"} {
			if raw, ok := hit.Metadata[key].(string); ok && strings.TrimSpace(raw) == sid {
				return true
			}
		}
	}
	if lineMatchesSessionID(hit.Title, sid) {
		return true
	}
	return slices.ContainsFunc(strings.Split(snippetHead(hit.Snippet, 512), "\n"), func(line string) bool {
		return lineMatchesSessionID(line, sid)
	})
}

func lineMatchesSessionID(line, sessionID string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if idx := strings.Index(lower, "session id:"); idx >= 0 {
		rest := strings.TrimSpace(trimmed[idx+len("session id:"):])
		token := leadingToken(rest)
		if token == sessionID {
			return true
		}
	}
	return strings.Contains(lower, "session learning") && strings.Contains(trimmed, "(session "+sessionID+")")
}

func leadingToken(s string) string {
	end := strings.IndexAny(s, " \t\r\n,);]|")
	if end < 0 {
		return s
	}
	return s[:end]
}

func snippetHead(text string, maxRunes int) string {
	return truncateRunes(strings.TrimSpace(text), maxRunes)
}

func isRawTranscriptHit(hit engine.SearchHit) bool {
	if isRawQAHit(hit) ||
		strings.EqualFold(strings.TrimSpace(hit.NativeKind), "qa") ||
		strings.EqualFold(strings.TrimSpace(formatStringField(hit.Metadata, "native_kind")), "qa") ||
		strings.EqualFold(strings.TrimSpace(formatStringField(hit.Metadata, "kind")), "raw_qa") {
		return true
	}
	if hit.Metadata != nil {
		if formatFirstNonEmpty(formatStringField(hit.Metadata, "lesson_type"), formatStringField(hit.Metadata, "state_key")) != "" {
			return false
		}
		if v, ok := hit.Metadata["kind"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "knowledge", "code":
				return false
			case "raw_doc", "capture_qa", "capture_trace", "transcript", "raw":
				return true
			}
		}
		for _, tag := range extractStringSlice(hit.Metadata["node_set"]) {
			switch tag {
			case "session_learnings", "user_context", "memory":
				return false
			case "user_sessions_from_cache", "agent_trace_feedbacks":
				return true
			}
		}
	}
	head := snippetHead(hit.Snippet, 512)
	lowerHead := strings.ToLower(head)
	if strings.Contains(lowerHead, "lesson-type:") || strings.Contains(lowerHead, "# session learning") {
		return false
	}
	return strings.Contains(lowerHead, "session id:")
}

func extractStringSlice(raw any) []string {
	switch values := raw.(type) {
	case []string:
		return values
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func truncateWithEllipsis(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return truncateRunes(s, maxRunes)
	}
	return strings.TrimRight(truncateRunes(s, maxRunes-3), " \t\n\r") + "..."
}

type budgetedMarkdown struct {
	buf       strings.Builder
	usedRunes int
	maxRunes  int
}

func (b *budgetedMarkdown) remaining() int {
	return b.maxRunes - b.usedRunes
}

func (b *budgetedMarkdown) writeRaw(text string) {
	b.buf.WriteString(text)
	b.usedRunes += utf8.RuneCountInString(text)
}

func (b *budgetedMarkdown) addSection(header string, items []string) {
	if len(items) == 0 || b.remaining() <= 0 {
		return
	}
	prefix := header + "\n"
	if b.usedRunes > 0 {
		prefix = "\n\n" + prefix
	}
	prefixRunes := utf8.RuneCountInString(prefix)
	if b.remaining() <= prefixRunes {
		return
	}

	for _, rawItem := range items {
		item := strings.TrimSpace(rawItem)
		if item == "" {
			continue
		}
		available := b.remaining() - prefixRunes
		if available <= 0 {
			return
		}
		if utf8.RuneCountInString(item) > available {
			if available >= minTruncatedPassageChars {
				b.writeRaw(prefix)
				b.writeRaw(truncateWithEllipsis(item, available))
			}
			return
		}
		b.writeRaw(prefix)
		b.writeRaw(item)
		prefix, prefixRunes = "\n", 1
	}
}

func formatStringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func formatFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if s := strings.TrimSpace(value); s != "" {
			return s
		}
	}
	return ""
}

func FormatContext(hits []engine.SearchHit, opts FormatOptions) string {
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = DefaultContextMaxChars
	}
	maxPassage := opts.MaxPassageChars
	if maxPassage <= 0 {
		maxPassage = DefaultPassageMaxChars
	}

	filteredHits := FilterCurrentSessionHits(hits, opts.SessionID, opts.Purpose)
	ordinaryHook := opts.Channel == "automatic" && opts.Purpose == ""
	if ordinaryHook && len(filteredHits) == 0 {
		return ""
	}
	doc := budgetedMarkdown{maxRunes: maxChars}

	var distilledProject, rawProject, commonHits []engine.SearchHit
	for _, hit := range filteredHits {
		if opts.CommonDatasetID != "" && hit.DatasetID == opts.CommonDatasetID {
			commonHits = append(commonHits, hit)
			continue
		}
		if isRawTranscriptHit(hit) {
			rawProject = append(rawProject, hit)
		} else {
			distilledProject = append(distilledProject, hit)
		}
	}

	projectHeading := "## Project Memories"
	if ordinaryHook {
		projectHeading += "\n" + OrdinaryHookFollowupNote
	}
	doc.addSection(projectHeading, formatHitPassages(distilledProject, maxPassage))
	if !ordinaryHook {
		doc.addSection("## Project Transcripts", formatHitPassages(rawProject, maxPassage))
	}
	const commonHeading = "## Common Reference\n> Project conventions take precedence over common reference."
	doc.addSection(commonHeading, formatHitPassages(commonHits, maxPassage))

	return strings.TrimSpace(doc.buf.String())
}

func formatHitProvenance(hit engine.SearchHit) string {
	docID := strings.TrimSpace(hit.DocumentID)
	if docID == "" {
		return ""
	}
	sid := formatFirstNonEmpty(hit.SessionID, formatStringField(hit.Metadata, "session_id"))
	if strings.HasPrefix(docID, "rawqa:") {
		tag := "[" + docID
		if sid != "" {
			tag += " | session:" + sid
		}
		tag += "]"
		if superseded, _ := hit.Metadata["superseded_memory_exists"].(bool); superseded {
			tag += " (note: an older memory from this Q&A was later superseded)"
		}
		return tag
	}
	parts := []string{"mem:" + docID}
	if sid != "" {
		parts = append(parts, "session:"+sid)
	}
	if effDate := strings.TrimSpace(formatStringField(hit.Metadata, "effective_date")); effDate != "" {
		parts = append(parts, "date:"+effDate)
	}
	return "[" + strings.Join(parts, " | ") + "]"
}

func formatHitPassages(hits []engine.SearchHit, maxPassage int) []string {
	lines := make([]string, 0, len(hits))
	for _, hit := range hits {
		title := strings.TrimSpace(hit.Title)
		snippet := strings.TrimSpace(hit.Snippet)
		if title == "" && snippet == "" {
			continue
		}
		prefix := "- "
		if prov := formatHitProvenance(hit); prov != "" {
			prefix += prov + " "
		}
		var passage string
		switch {
		case title != "" && snippet != "":
			passage = prefix + "**" + title + "**: " + snippet
		case title != "":
			passage = prefix + "**" + title + "**"
		default:
			passage = prefix + snippet
		}
		lines = append(lines, truncateWithEllipsis(passage, maxPassage))
	}
	return lines
}
