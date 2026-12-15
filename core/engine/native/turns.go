// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43,
// coding_turns.py and trace_phases.py. See prompts/NOTICE.

package native

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type RawEntryRow struct {
	ID, DatasetID, SessionID, UserID, AgentID string
	Kind                                      RawEntryKind
	DeliveryPurpose                           string
	ContentHash                               string
	Payload                                   map[string]any
	ContextDate                               string
	MetaReadPaths                             []string

	CreatedAt string
}

type Turn struct {
	QAEntryID, Request, FinalAnswer, Feedback, ContextDate string
	Start, End                                             time.Time
	Traces                                                 []RawEntryRow
	MetaReadPaths                                          []string
}

type TracePhase string

const (
	PhaseExplore TracePhase = "explore"
	PhaseVerify  TracePhase = "verify"
	PhaseChange  TracePhase = "change"
)

type PhaseBlock struct {
	Phase      TracePhase
	Start, End int // Half-open indexes into the trace slice.
}

type BudgetWindow struct {
	WindowIndex                  int
	LeadInContext, FormattedText string
	ClaimedEntryIDs              []string
	TrimmedEntryIDs              []string `json:"-"`
	SessionDate                  string
	ReadOnlyQATexts              []string `json:"read_only_qa_texts,omitempty"`
	QueryText                    string   `json:"-"`
}

const (
	DefaultWindowMaxChars      = 24000
	MaxQAQuestionRunes         = 3000
	MaxQAAnswerRunes           = 8000
	MaxLeadInRunes             = 1500
	MaxEntriesPerWindow        = 40
	MaxSupportingTracesPerTurn = 8
	maxWindowsPerRun           = 8
	minPartTraces              = 5
	maxParts                   = 4
	tracesPerPart              = 30
)

func ParseEventTime(value any) time.Time {
	s, _ := value.(string)
	return parseTimestamp(s)
}

func eventTime(row RawEntryRow) time.Time {
	if t := ParseEventTime(row.Payload["time"]); !t.IsZero() {
		return t
	}
	return ParseEventTime(row.CreatedAt)
}

func sortedEntries(rows []RawEntryRow) []RawEntryRow {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b RawEntryRow) int {
		if order := eventTime(a).Compare(eventTime(b)); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return rows
}

func BuildTurns(rows []RawEntryRow) []Turn {
	var turns []Turn
	var traces []RawEntryRow
	for _, row := range sortedEntries(rows) {
		switch row.Kind {
		case RawEntryKindTrace:
			traces = append(traces, row)
			continue
		case RawEntryKindQA:
		default:
			continue
		}
		p := row.Payload
		start := ParseEventTime(p["prompt_time"])
		if start.IsZero() && len(turns) > 0 {
			start = turns[len(turns)-1].End
		}
		turns = append(turns, Turn{
			QAEntryID:     row.ID,
			Request:       field(p, "question"),
			FinalAnswer:   field(p, "answer"),
			Feedback:      field(p, "feedback"),
			ContextDate:   row.ContextDate,
			Start:         start,
			End:           eventTime(row),
			MetaReadPaths: row.MetaReadPaths,
		})
	}
	return groupSortedTraces(turns, traces)
}

func groupSortedTraces(turns []Turn, traces []RawEntryRow) []Turn {
	if len(turns) == 0 && len(traces) > 0 {
		turns = append(turns, Turn{})
	}
	for _, trace := range traces {
		index := len(turns) - 1
		if stamp := eventTime(trace); !stamp.IsZero() {
			for index > 0 && turns[index].Start.After(stamp) {
				index--
			}
		}
		turn := &turns[index]
		turn.Traces = append(turn.Traces, trace)
		turn.ContextDate = cmp.Or(turn.ContextDate, trace.ContextDate)
	}
	return turns
}

func BuildPhaseBlocks(traces []RawEntryRow) []PhaseBlock {
	var blocks []PhaseBlock
	previous := PhaseExplore
	for i, trace := range traces {
		phase := ClassifyTracePhase(trace)
		phase = cmp.Or(phase, previous)
		if len(blocks) == 0 || phase != previous {
			blocks = append(blocks, PhaseBlock{Phase: phase, Start: i, End: i + 1})
		} else {
			blocks[len(blocks)-1].End = i + 1
		}
		previous = phase
	}
	if len(traces) < minPartTraces && len(blocks) > 0 {
		return []PhaseBlock{{Phase: blocks[0].Phase, Start: 0, End: len(traces)}}
	}
	limit := max(maxParts, (len(traces)+tracesPerPart-1)/tracesPerPart)
	for len(blocks) > 1 {
		index := 0
		for i, block := range blocks {
			if block.End-block.Start < blocks[index].End-blocks[index].Start {
				index = i
			}
		}
		block := blocks[index]
		if len(blocks) <= limit && block.End-block.Start >= minPartTraces {
			break
		}
		neighbor := index - 1
		if index == 0 || index+1 < len(blocks) && blocks[index+1].End-blocks[index+1].Start < blocks[index-1].End-blocks[index-1].Start {
			neighbor = index + 1
		}
		merged := blocks[neighbor]
		merged.Start, merged.End = min(merged.Start, block.Start), max(merged.End, block.End)
		low, high := min(index, neighbor), max(index, neighbor)
		if low > 0 && blocks[low-1].Phase == merged.Phase {
			low--
			merged.Start = blocks[low].Start
		}
		if high+1 < len(blocks) && blocks[high+1].Phase == merged.Phase {
			high++
			merged.End = blocks[high].End
		}
		blocks = slices.Replace(blocks, low, high+1, merged)
	}
	return blocks
}

func clipped(s string, limit int) string {
	text, _ := truncateRunes(s, limit)
	return text
}

func clippedHeadTail(s string, limit int) string {

	if prefix, truncated := truncateRunes(s, limit); !truncated {
		return prefix
	}
	const marker = "\n...[truncated]...\n"
	budget := limit - utf8.RuneCountInString(marker)
	if budget <= 20 {
		return clipped(s, limit)
	}
	head := budget * 7 / 10
	tail := len(s)
	for range budget - head {
		_, size := utf8.DecodeLastRuneInString(s[:tail])
		tail -= size
	}
	return clipped(s, head) + marker + s[tail:]
}

func turnContext(turn Turn) windowQAContext {
	question := clippedHeadTail(turn.Request, MaxQAQuestionRunes)
	answer := clippedHeadTail(turn.FinalAnswer, MaxQAAnswerRunes)
	header := "User: " + question + "\nAssistant: " + answer + "\n"
	if turn.Feedback != "" {
		header += "Feedback: " + clipped(turn.Feedback, MaxLeadInRunes) + "\n"
	}
	return windowQAContext{question: question, answer: answer, header: header}
}

type windowFragment struct {
	ids         []string
	text, query string
	readOnly    string
	exploration string
	qa          bool
	phaseStart  int
	phaseLabel  string
}

type windowQAContext struct {
	label, header, question, answer string
}

func renderWindowLeadIn(blocks []windowQAContext, budget int) (string, []string, bool) {
	const userLabel, assistantLabel = "User: ", "\nAssistant: "
	var leadIn strings.Builder
	var texts []string
	var labels int
	allFit := true
	for i, block := range blocks {
		n := utf8.RuneCountInString(block.label)
		// Leave room for text and a newline after each association label.
		if labels+n+(i+1)*(len(userLabel)+2) > budget {
			blocks = blocks[:i]
			allFit = false
			break
		}
		labels += n
	}
	for i, block := range blocks {
		labelRunes := utf8.RuneCountInString(block.label)
		bodyBudget := (budget - labels) / (len(blocks) - i)
		body := clipped(block.header, bodyBudget)
		leadIn.WriteString(block.label)
		bodyRunes := utf8.RuneCountInString(body)
		written := bodyRunes
		if !strings.HasSuffix(body, "\n") {
			bodyRunes = min(bodyRunes, bodyBudget-1)
			body = clipped(body, bodyRunes) + "\n"
			written = bodyRunes + 1
		}
		leadIn.WriteString(body)
		if question := clipped(block.question, max(0, bodyRunes-len(userLabel))); question != "" {
			texts = append(texts, question)
		}
		answerStart := len(userLabel) + utf8.RuneCountInString(block.question) + len(assistantLabel)
		if answer := clipped(block.answer, max(0, bodyRunes-answerStart)); answer != "" {
			texts = append(texts, answer)
		}
		budget -= labelRunes + written
		labels -= labelRunes
	}
	return leadIn.String(), texts, allFit
}

type windowBuilder struct {
	active   BudgetWindow
	contexts []windowQAContext
	ordinal  int
	prior    windowQAContext
}

func (b windowBuilder) clone() windowBuilder {
	b.active.ClaimedEntryIDs = slices.Clone(b.active.ClaimedEntryIDs)
	b.active.TrimmedEntryIDs = slices.Clone(b.active.TrimmedEntryIDs)
	b.active.ReadOnlyQATexts = slices.Clone(b.active.ReadOnlyQATexts)
	b.contexts = slices.Clone(b.contexts)
	return b
}

func (b *windowBuilder) tryAdd(turn Turn, qaContext windowQAContext, hasContext, started, inWindow bool, lastPhase int, fragment windowFragment) bool {
	nextOrdinal := b.ordinal
	nextContexts := b.contexts
	var section string
	if !inWindow {
		nextOrdinal++
		turnLabel := fmt.Sprintf("Turn %d", nextOrdinal)
		heading := turnLabel
		if started {
			heading += " (continued)"
		}
		section = "[" + heading + "]\n"
		switch {
		case !fragment.qa && hasContext:
			block := qaContext
			block.label = "[Context for " + turnLabel + " — read-only, do not cite]\n"
			nextContexts = append(slices.Clip(b.contexts), block)
		case fragment.qa && b.ordinal == 0 && b.prior.header != "":
			nextContexts = []windowQAContext{b.prior}
		}
	}
	if fragment.phaseLabel != "" && (!inWindow || lastPhase != fragment.phaseStart) {
		section += fragment.phaseLabel
	}
	if fragment.readOnly != "" {
		nextContexts = append(slices.Clip(nextContexts), windowQAContext{label: "Feedback (read-only context): ", header: fragment.readOnly})
	}
	first := len(b.active.ClaimedEntryIDs) + 1
	tag := fmt.Sprintf("[#%d]", first)
	text := tag + " " + fragment.text
	if fragment.qa {
		text = fmt.Sprintf("%s [role=user] User: %s\n%s [role=assistant] Assistant: %s\n",
			tag, qaContext.question, tag, qaContext.answer)
	}
	if fragment.exploration != "" {
		text = fmt.Sprintf("[#%d]–[#%d] %d consecutive read-only operations (%s)\n",
			first, first+len(fragment.ids)-1, len(fragment.ids), fragment.exploration)
	}
	nextFormatted := b.active.FormattedText + section + text
	nextLeadIn, readOnlyQA, allContextsFit := renderWindowLeadIn(nextContexts, MaxLeadInRunes)
	formattedRunes := utf8.RuneCountInString(nextFormatted)
	available := DefaultWindowMaxChars - formattedRunes
	overBudget := utf8.RuneCountInString(nextLeadIn) > available
	if len(b.active.ClaimedEntryIDs) > 0 && (!allContextsFit || overBudget || first-1+len(fragment.ids) > MaxEntriesPerWindow) {
		return false
	}
	if overBudget {
		nextLeadIn, readOnlyQA, _ = renderWindowLeadIn(nextContexts, available)
	}
	b.active.FormattedText, b.active.LeadInContext, b.active.ReadOnlyQATexts = nextFormatted, backgroundMarkers.Replace(nextLeadIn), readOnlyQA
	if fragment.query != "" {
		if b.active.QueryText != "" {
			b.active.QueryText += "\n"
		}
		b.active.QueryText += fragment.query
	}
	b.active.ClaimedEntryIDs = append(b.active.ClaimedEntryIDs, fragment.ids...)
	b.active.SessionDate = max(b.active.SessionDate, turn.ContextDate)
	b.contexts, b.ordinal = nextContexts, nextOrdinal
	return true
}

func qaFragmentForTurn(turn Turn) windowFragment {
	query := clipped(turn.Request, MaxQAQuestionRunes) + "\n" + clipped(turn.FinalAnswer, MaxQAAnswerRunes)
	return windowFragment{
		ids:      []string{turn.QAEntryID},
		query:    strings.TrimSpace(query),
		qa:       true,
		readOnly: clipped(turn.Feedback, MaxLeadInRunes),
	}
}

var (
	failingTestSummaryPattern     = regexp.MustCompile(`(?i)(?:^|\b)(?:fail(?:ed|ure|s)?|error(?:s)?|panic|timed[ _-]?out)(?:\b|$)`)
	zeroFailureTestSummaryPattern = regexp.MustCompile(`(?i)\b0[[:space:]]+(?:failed|failures?|errors?)\b`)
)

func hasFailureTestSummary(summary string) bool {
	cleaned := zeroFailureTestSummaryPattern.ReplaceAllString(strings.TrimSpace(summary), "")
	return cleaned != "" && failingTestSummaryPattern.MatchString(cleaned)
}

func isErrorTrace(trace RawEntryRow) bool {
	t := readTraceFields(trace)
	for _, fields := range t.results() {
		switch strings.ToLower(field(fields, "status")) {
		case "", "success", "succeeded", "ok", "unknown":
		default:
			return true
		}
		for _, key := range []string{"error", "error_message", "stderr", "is_error", "isError", "failed", "timed_out", "exit_code", "exitCode"} {
			switch fmt.Sprint(fields[key]) {
			case "<nil>", "", "0", "false":
			default:
				return true
			}
		}
		if hasFailureTestSummary(field(fields, "test_summary")) {
			return true
		}
	}
	return false
}

func supportingTracePriority(trace RawEntryRow) int {
	if isErrorTrace(trace) {
		return 3
	}
	switch ClassifyTracePhase(trace) {
	case PhaseVerify, PhaseChange:
		return 2
	default:
		return 1
	}
}

func selectSupportingTraces(traces []RawEntryRow, limit int) []RawEntryRow {
	if limit <= 0 || len(traces) <= limit {
		return traces
	}
	ranked := make([]int, len(traces))
	priorities := make([]int, len(traces))
	for i, trace := range traces {
		ranked[i] = i
		priorities[i] = supportingTracePriority(trace)
	}
	// Highest signal first; within the same tier, prefer later traces closer to
	// the turn's final answer.
	slices.SortFunc(ranked, func(a, b int) int {
		if order := cmp.Compare(priorities[b], priorities[a]); order != 0 {
			return order
		}
		return cmp.Compare(b, a)
	})
	keep := make([]bool, len(traces))
	for _, idx := range ranked[:limit] {
		keep[idx] = true
	}
	selected := make([]RawEntryRow, 0, limit)
	for i, trace := range traces {
		if keep[i] {
			selected = append(selected, trace)
		}
	}
	return selected
}

func tryPackQATurn(base windowBuilder, turn Turn, qaContext windowQAContext, hasContext bool, selected []RawEntryRow, trimOverflow bool) (windowBuilder, bool) {
	b := base.clone()
	if !b.tryAdd(turn, qaContext, hasContext, false, false, -1, qaFragmentForTurn(turn)) {
		return windowBuilder{}, false
	}
	lastPhase := -1
	for _, block := range BuildPhaseBlocks(selected) {
		label := block.heading()
		for i := block.Start; i < block.End; {
			trace := selected[i]
			i++
			fragment := windowFragment{ids: []string{trace.ID}, phaseStart: block.Start, phaseLabel: label}
			key := explorationRunKey(trace)
			limit := max(1, MaxEntriesPerWindow-len(b.active.ClaimedEntryIDs))
			for key != "" && i < block.End && len(fragment.ids) < limit {
				next := selected[i]
				if explorationRunKey(next) != key {
					break
				}
				fragment.ids = append(fragment.ids, next.ID)
				i++
			}
			if len(fragment.ids) > 1 {
				fragment.exploration = clipped(key, 100)
			} else {
				snippet, query := distillTraceContent(trace)
				fragment.text, fragment.query = snippet+"\n", query
			}
			if !b.tryAdd(turn, qaContext, hasContext, true, true, lastPhase, fragment) {
				if !trimOverflow {
					return windowBuilder{}, false
				}
				continue
			}
			lastPhase = fragment.phaseStart
		}
	}
	return b, true
}

// PackSessionWindows packs QA-anchored session distillation windows so normal
// session distillation never emits 0-QA trace-only slices. Supporting traces
// only accompany their claimed QA turn within budget; overflow traces are
// recorded on each window's TrimmedEntryIDs, and traces on turns without a
// claimed QA are returned in skipped for zero-LLM reviewed_empty settlement.
func PackSessionWindows(turns []Turn, expected []string, maxWindows int) (windows []BudgetWindow, skipped []string, deferred []string) {
	remaining := make(map[string]bool, len(expected))
	for _, id := range expected {
		remaining[id] = true
	}
	var b windowBuilder
	flush := func() {
		if len(b.active.ClaimedEntryIDs) == 0 {
			return
		}
		if maxWindows > 0 && len(windows) == maxWindows {
			deferred = append(deferred, b.active.ClaimedEntryIDs...)
			deferred = append(deferred, b.active.TrimmedEntryIDs...)
		} else {
			b.active.WindowIndex = len(windows)
			windows = append(windows, b.active)
		}
		b.active, b.contexts, b.ordinal = BudgetWindow{}, nil, 0
	}
	for _, turn := range turns {
		qaContext := turnContext(turn)
		hasContext := strings.TrimSpace(turn.Request+turn.FinalAnswer+turn.Feedback) != ""
		hasQA := turn.QAEntryID != "" && remaining[turn.QAEntryID]
		if hasQA {
			delete(remaining, turn.QAEntryID)
		}
		var claimedTraces []RawEntryRow
		for _, trace := range turn.Traces {
			if !remaining[trace.ID] {
				continue
			}
			delete(remaining, trace.ID)
			claimedTraces = append(claimedTraces, trace)
		}
		if !hasQA {
			for _, trace := range claimedTraces {
				if len(deferred) > 0 {
					deferred = append(deferred, trace.ID)
				} else {
					skipped = append(skipped, trace.ID)
				}
			}
			if hasContext {
				b.prior = qaContext
				b.prior.label = "[Prior turn context — read-only, do not cite]\n"
			}
			continue
		}
		if maxWindows > 0 && len(windows) == maxWindows {
			deferred = append(deferred, turn.QAEntryID)
			for _, trace := range claimedTraces {
				deferred = append(deferred, trace.ID)
			}
			continue
		}
		selected := selectSupportingTraces(claimedTraces, MaxSupportingTracesPerTurn)
		var next windowBuilder
		packed := false
		if len(b.active.ClaimedEntryIDs) > 0 {
			next, packed = tryPackQATurn(b, turn, qaContext, hasContext, selected, false)
			if !packed {
				flush()
				if maxWindows > 0 && len(windows) == maxWindows {
					deferred = append(deferred, turn.QAEntryID)
					for _, trace := range claimedTraces {
						deferred = append(deferred, trace.ID)
					}
					continue
				}
			}
		}
		if !packed {
			next, _ = tryPackQATurn(b, turn, qaContext, hasContext, selected, true)
		}
		if len(claimedTraces) > 0 {
			kept := make(map[string]bool, len(next.active.ClaimedEntryIDs))
			for _, id := range next.active.ClaimedEntryIDs {
				kept[id] = true
			}
			for _, trace := range claimedTraces {
				if !kept[trace.ID] {
					next.active.TrimmedEntryIDs = append(next.active.TrimmedEntryIDs, trace.ID)
				}
			}
		}
		b = next
		if hasContext {
			b.prior = qaContext
			b.prior.label = "[Prior turn context — read-only, do not cite]\n"
		}
	}
	flush()
	return windows, skipped, deferred
}

// PackBudgetWindows packs claimed entries in turn order, with read-only QA
// context kept separate from the tagged evidence.
func PackBudgetWindows(turns []Turn, expected []string, maxWindows int) ([]BudgetWindow, []string) {
	remaining := make(map[string]bool, len(expected))
	for _, id := range expected {
		remaining[id] = true
	}
	var windows []BudgetWindow
	var deferred []string
	var b windowBuilder
	flush := func() {
		if len(b.active.ClaimedEntryIDs) == 0 {
			return
		}
		if maxWindows > 0 && len(windows) == maxWindows {
			deferred = append(deferred, b.active.ClaimedEntryIDs...)
		} else {
			b.active.WindowIndex = len(windows)
			windows = append(windows, b.active)
		}
		b.active, b.contexts, b.ordinal = BudgetWindow{}, nil, 0
	}
	for _, turn := range turns {
		qaContext := turnContext(turn)
		hasContext := strings.TrimSpace(turn.Request+turn.FinalAnswer+turn.Feedback) != ""
		started, inWindow := false, false
		lastPhase := -1
		add := func(fragment windowFragment) {
			for !b.tryAdd(turn, qaContext, hasContext, started, inWindow, lastPhase, fragment) {
				flush()
				inWindow = false
			}
			started, inWindow, lastPhase = true, true, fragment.phaseStart
		}
		if remaining[turn.QAEntryID] {
			delete(remaining, turn.QAEntryID)
			add(qaFragmentForTurn(turn))
		}
		for _, block := range BuildPhaseBlocks(turn.Traces) {
			label := block.heading()
			for i := block.Start; i < block.End; {
				trace := turn.Traces[i]
				i++
				if !remaining[trace.ID] {
					continue
				}
				delete(remaining, trace.ID)
				fragment := windowFragment{ids: []string{trace.ID}, phaseStart: block.Start, phaseLabel: label}
				key := explorationRunKey(trace)
				limit := max(1, MaxEntriesPerWindow-len(b.active.ClaimedEntryIDs))
				for key != "" && i < block.End && len(fragment.ids) < limit {
					next := turn.Traces[i]
					if !remaining[next.ID] || explorationRunKey(next) != key {
						break
					}
					delete(remaining, next.ID)
					fragment.ids = append(fragment.ids, next.ID)
					i++
				}
				if len(fragment.ids) > 1 {
					fragment.exploration = clipped(key, 100)
				} else {
					snippet, query := distillTraceContent(trace)
					fragment.text, fragment.query = snippet+"\n", query
				}
				add(fragment)
			}
		}
		if hasContext {
			b.prior = qaContext
			b.prior.label = "[Prior turn context — read-only, do not cite]\n"
		}
	}
	flush()
	return windows, deferred
}

func hasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

const (
	maxQAEnrichmentLineBytes = 300
	maxQAEnrichmentPhrases   = 16
)

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimSpace(s[:end])
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cleanRepoRelativePath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || strings.Contains(p, "..") {
		return ""
	}
	p = strings.TrimPrefix(p, "./")
	if p == "" || isOpaqueOrSensitiveTraceValue("path", p) {
		return ""
	}
	return truncateUTF8Bytes(p, maxQAEnrichmentLineBytes)
}

// extractTraceEnrichmentPhrases extracts concise repo-relative file paths and
// first-line error/command summaries (<= 300 B each) from traces in a turn so
// raw QA FTS5 chunks can surface un-distilled details in L2 search.
func extractTraceEnrichmentPhrases(traces []RawEntryRow) []string {
	if len(traces) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(val string) {
		val = strings.TrimSpace(val)
		if val == "" || len(out) >= maxQAEnrichmentPhrases {
			return
		}
		key := NormalizeText(val)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, val)
	}
	pathKeys := []string{"file_path", "path", "target_file", "TargetFile", "file"}
	lineKeys := []string{"error_message", "error", "stderr", "test_summary", "command", "cmd"}
	for _, trace := range traces {
		if len(out) >= maxQAEnrichmentPhrases {
			break
		}
		t := readTraceFields(trace)
		sources := append([]map[string]any{t.params}, t.results()...)
		for _, m := range sources {
			if m == nil {
				continue
			}
			for _, k := range pathKeys {
				if v, ok := m[k].(string); ok {
					add(cleanRepoRelativePath(v))
				}
			}
		}
		if detail := firstNonEmptyLine(t.errorDetail()); detail != "" && !isOpaqueOrSensitiveTraceValue("error", detail) {
			add(truncateUTF8Bytes(detail, maxQAEnrichmentLineBytes))
		}
		for _, m := range sources {
			if m == nil {
				continue
			}
			for _, k := range lineKeys {
				if v, ok := m[k].(string); ok {
					line := firstNonEmptyLine(v)
					if line != "" && !isOpaqueOrSensitiveTraceValue(k, line) {
						add(truncateUTF8Bytes(line, maxQAEnrichmentLineBytes))
					}
				}
			}
		}
	}
	return out
}

// mergeQAEnrichmentPhrases merges trace enrichment phrases with the QA row's
// recorded meta_json.read_paths in encounter order, deduplicating by normalized
// text and enforcing maxQAEnrichmentPhrases so re-extraction never drops
// read_paths phrases from QA FTS5 chunks.
func mergeQAEnrichmentPhrases(tracePhrases, readPaths []string) []string {
	if len(tracePhrases) == 0 && len(readPaths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tracePhrases)+len(readPaths))
	var out []string
	add := func(val string) {
		val = strings.TrimSpace(val)
		if val == "" || len(out) >= maxQAEnrichmentPhrases {
			return
		}
		key := NormalizeText(val)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, val)
	}
	for _, phrase := range tracePhrases {
		add(phrase)
	}
	for _, rawPath := range readPaths {
		add(cleanRepoRelativePath(rawPath))
	}
	return out
}
