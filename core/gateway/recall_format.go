package gateway

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

const (
	defaultRecallContextMaxChars = 6000
	defaultRecallPassageMaxChars = 1200
	minTruncatedPassageChars     = 80
)

var (
	noiseIsAEdgeRE       = regexp.MustCompile(`(?i)^.+?\s+is\s+an?\s+[a-z]+(?:[ _-][a-z]+)?\.?$`)
	noiseBelongsToEdgeRE = regexp.MustCompile(`(?i)^.+\s+belongs\s+to\s+set\s+\S+\.?$`)
)

type recallFormatOptions struct {
	CommonDatasetID string
	SessionID       string
	Channel         string
	Purpose         string
	MaxChars        int
	MaxPassageChars int
}

func isNoiseGraphEdge(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	return noiseIsAEdgeRE.MatchString(trimmed) || noiseBelongsToEdgeRE.MatchString(trimmed)
}

func filterCurrentSessionHits(hits []engine.SearchHit, sessionID, purpose string) []engine.SearchHit {
	return filterRecallHitsForSession(hits, sessionID, purpose, false, nil)
}

func filterRecallHitsForSession(hits []engine.SearchHit, sessionID, purpose string, suppressCurrentSessionRaw bool, suppressedEntryIDs map[string]struct{}) []engine.SearchHit {
	sid := strings.TrimSpace(sessionID)
	ordinary := purpose == ""
	if len(hits) == 0 || ordinary && sid == "" ||
		!ordinary && (!suppressCurrentSessionRaw || !isCompactionRecallPurpose(purpose)) {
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
	head := snippetHead(hit.Snippet, 512)
	for _, line := range strings.Split(head, "\n") {
		if lineMatchesSessionID(line, sid) {
			return true
		}
	}
	return false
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
	if strings.Contains(lower, "session learning") && strings.Contains(trimmed, "(session "+sessionID+")") {
		return true
	}
	return false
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
	if hit.Metadata != nil {
		if v, ok := hit.Metadata["lesson_type"].(string); ok && strings.TrimSpace(v) != "" {
			return false
		}
		if v, ok := hit.Metadata["state_key"].(string); ok && strings.TrimSpace(v) != "" {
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
		if tags := extractStringSlice(hit.Metadata["node_set"]); len(tags) > 0 {
			for _, tag := range tags {
				switch tag {
				case "session_learnings", "user_context", "memory":
					return false
				case "user_sessions_from_cache", "agent_trace_feedbacks":
					return true
				}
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

func dedupeTrimmedStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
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

func formatRecallContext(hits []engine.SearchHit, gc *engine.GraphSearchContext, opts recallFormatOptions) string {
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultRecallContextMaxChars
	}
	maxPassage := opts.MaxPassageChars
	if maxPassage <= 0 {
		maxPassage = defaultRecallPassageMaxChars
	}

	filteredHits := filterCurrentSessionHits(hits, opts.SessionID, opts.Purpose)
	ordinaryHook := opts.Channel == "automatic" && opts.Purpose == ""
	if ordinaryHook && len(filteredHits) == 0 {
		return ""
	}
	doc := budgetedMarkdown{maxRunes: maxChars}

	if gc != nil && !ordinaryHook {
		orderedEntities := orderProjectFirst(gc.Entities, opts.CommonDatasetID, func(item engine.GraphSearchEntity) string { return item.DatasetID })
		var rawConflicts []string
		for _, conflict := range orderProjectFirst(gc.Conflicts, opts.CommonDatasetID, func(item engine.GraphSearchConflict) string { return item.DatasetID }) {
			rawConflicts = append(rawConflicts, conflict.Text)
		}
		for _, entity := range orderedEntities {
			rawConflicts = append(rawConflicts, entity.Conflicts...)
		}
		conflicts := dedupeTrimmedStrings(rawConflicts)
		for i, conflict := range conflicts {
			conflicts[i] = "- " + truncateWithEllipsis(conflict, maxPassage)
		}
		doc.addSection("## Conflicts & Updates", conflicts)

		renderedEdges := make(map[string]bool)
		entityBlocks := make([]string, 0, len(orderedEntities))
		for _, entity := range orderedEntities {
			name := strings.TrimSpace(entity.Name)
			if name == "" {
				continue
			}
			edgeLines := make([]string, 0, len(entity.Edges))
			seenEntityEdge := make(map[string]bool, len(entity.Edges))
			for _, edge := range entity.Edges {
				text := strings.TrimSpace(edge.Text)
				if isNoiseGraphEdge(text) {
					continue
				}
				if edge.Superseded && !strings.Contains(strings.ToLower(text), "superseded") {
					text += " [superseded]"
				}
				if edge.Authoritative && !strings.Contains(strings.ToLower(text), "authoritative") {
					text += " [authoritative]"
				}
				if seenEntityEdge[text] {
					continue
				}
				seenEntityEdge[text] = true
				renderedEdges[strings.TrimSpace(edge.Text)] = true
				renderedEdges[text] = true
				edgeLines = append(edgeLines, "  - "+truncateWithEllipsis(text, maxPassage))
			}
			if len(edgeLines) == 0 {
				continue
			}
			header := "- **" + name + "**"
			if kind := strings.TrimSpace(entity.Type); kind != "" {
				header += " (" + kind + ")"
			}
			entityBlocks = append(entityBlocks, header+"\n"+strings.Join(edgeLines, "\n"))
		}
		doc.addSection("## Relevant Entities", entityBlocks)

		orderedFacts := orderProjectFirst(gc.Facts, opts.CommonDatasetID, func(item engine.GraphSearchFact) string { return item.DatasetID })
		factLines := make([]string, 0, len(orderedFacts))
		seenFacts := make(map[string]bool, len(orderedFacts))
		for _, fact := range orderedFacts {
			text := strings.TrimSpace(fact.Text)
			if isNoiseGraphEdge(text) || seenFacts[text] || renderedEdges[text] {
				continue
			}
			seenFacts[text] = true
			factLines = append(factLines, "- "+truncateWithEllipsis(text, maxPassage))
		}
		doc.addSection("## Related Facts", factLines)
		if guidance := stripLeadingHeading(gc.SessionGuidance, "## Active Session Guidance"); guidance != "" {
			doc.addSection("## Active Session Guidance", []string{truncateWithEllipsis(guidance, maxPassage)})
		}
	}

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

	doc.addSection("## Project Memories", formatHitPassages(distilledProject, maxPassage))
	if !ordinaryHook {
		doc.addSection("## Project Transcripts", formatHitPassages(rawProject, maxPassage))
	}
	const commonHeading = "## Common Reference\n> Project conventions take precedence over common reference."
	doc.addSection(commonHeading, formatHitPassages(commonHits, maxPassage))

	return strings.TrimSpace(doc.buf.String())
}

func stripLeadingHeading(text, heading string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	firstLine, rest, hasRest := strings.Cut(trimmed, "\n")
	if strings.EqualFold(strings.TrimSpace(firstLine), heading) {
		if !hasRest {
			return ""
		}
		return strings.TrimSpace(rest)
	}
	return trimmed
}

func orderProjectFirst[T any](items []T, commonDatasetID string, datasetID func(T) string) []T {
	if commonDatasetID == "" || len(items) <= 1 {
		return items
	}
	ordered := slices.Clone(items)
	slices.SortStableFunc(ordered, func(a, b T) int {
		aIsCommon, bIsCommon := datasetID(a) == commonDatasetID, datasetID(b) == commonDatasetID
		if aIsCommon == bIsCommon {
			return 0
		}
		if aIsCommon {
			return 1
		}
		return -1
	})
	return ordered
}

func formatHitPassages(hits []engine.SearchHit, maxPassage int) []string {
	lines := make([]string, 0, len(hits))
	for _, hit := range hits {
		title := strings.TrimSpace(hit.Title)
		snippet := strings.TrimSpace(hit.Snippet)
		if title == "" && snippet == "" {
			continue
		}
		var passage string
		switch {
		case title != "" && snippet != "":
			passage = "- **" + title + "**: " + snippet
		case title != "":
			passage = "- **" + title + "**"
		default:
			passage = "- " + snippet
		}
		lines = append(lines, truncateWithEllipsis(passage, maxPassage))
	}
	return lines
}
