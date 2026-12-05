// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43,
// coding_turns.py and trace_phases.py. See prompts/NOTICE.

package native

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type RawEntryRow struct {
	ID, DatasetID, SessionID, UserID, AgentID string
	Kind                                      RawEntryKind
	ContentHash                               string
	Payload                                   map[string]any
	ContextDate                               string

	CreatedAt string
}

type Turn struct {
	QAEntryID, Request, FinalAnswer, Feedback, ContextDate string
	Start, End                                             time.Time
	Traces                                                 []RawEntryRow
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
	SessionDate                  string
	ReadOnlyQATexts              []string `json:"read_only_qa_texts,omitempty"`
	QueryText                    string   `json:"-"`
}

const (
	DefaultWindowMaxChars = 24000
	MaxQAQuestionRunes    = 3000
	MaxQAAnswerRunes      = 8000
	MaxLeadInRunes        = 1500
	MaxEntriesPerWindow   = 40
	maxWindowsPerRun      = 8
	minPartTraces         = 5
	maxParts              = 4
	tracesPerPart         = 30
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
		turns = append(turns, Turn{QAEntryID: row.ID, Request: field(p, "question"), FinalAnswer: field(p, "answer"), Feedback: field(p, "feedback"), ContextDate: row.ContextDate, Start: start, End: eventTime(row)})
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

// PackBudgetWindows packs claimed entries in turn order, with read-only QA
// context kept separate from the tagged evidence.
func PackBudgetWindows(turns []Turn, expected []string, maxWindows int) ([]BudgetWindow, []string) {
	remaining := make(map[string]bool, len(expected))
	for _, id := range expected {
		remaining[id] = true
	}
	var windows []BudgetWindow
	var deferred []string
	var active BudgetWindow
	var contexts []windowQAContext
	var ordinal int
	var prior windowQAContext
	flush := func() {
		if len(active.ClaimedEntryIDs) == 0 {
			return
		}
		if maxWindows > 0 && len(windows) == maxWindows {
			deferred = append(deferred, active.ClaimedEntryIDs...)
		} else {
			active.WindowIndex = len(windows)
			windows = append(windows, active)
		}
		active, contexts, ordinal = BudgetWindow{}, nil, 0
	}
	for _, turn := range turns {
		qaContext := turnContext(turn)
		hasContext := strings.TrimSpace(turn.Request+turn.FinalAnswer+turn.Feedback) != ""
		started, inWindow := false, false
		lastPhase := -1
		add := func(fragment windowFragment) {
			for {
				nextOrdinal := ordinal
				nextContexts := contexts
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
						nextContexts = append(slices.Clip(contexts), block)
					case fragment.qa && ordinal == 0 && prior.header != "":
						nextContexts = []windowQAContext{prior}
					}
				}
				if fragment.phaseLabel != "" && (!inWindow || lastPhase != fragment.phaseStart) {
					section += fragment.phaseLabel
				}
				if fragment.readOnly != "" {
					nextContexts = append(slices.Clip(nextContexts), windowQAContext{label: "Feedback (read-only context): ", header: fragment.readOnly})
				}
				first := len(active.ClaimedEntryIDs) + 1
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
				nextFormatted := active.FormattedText + section + text
				nextLeadIn, readOnlyQA, allContextsFit := renderWindowLeadIn(nextContexts, MaxLeadInRunes)
				formattedRunes := utf8.RuneCountInString(nextFormatted)
				available := DefaultWindowMaxChars - formattedRunes
				overBudget := utf8.RuneCountInString(nextLeadIn) > available
				if len(active.ClaimedEntryIDs) > 0 && (!allContextsFit || overBudget || first-1+len(fragment.ids) > MaxEntriesPerWindow) {
					flush()
					inWindow = false
					continue
				}
				if overBudget {
					nextLeadIn, readOnlyQA, _ = renderWindowLeadIn(nextContexts, available)
				}
				active.FormattedText, active.LeadInContext, active.ReadOnlyQATexts = nextFormatted, backgroundMarkers.Replace(nextLeadIn), readOnlyQA
				if fragment.query != "" {
					if active.QueryText != "" {
						active.QueryText += "\n"
					}
					active.QueryText += fragment.query
				}
				active.ClaimedEntryIDs = append(active.ClaimedEntryIDs, fragment.ids...)
				active.SessionDate = max(active.SessionDate, turn.ContextDate)
				contexts, ordinal = nextContexts, nextOrdinal
				started, inWindow, lastPhase = true, true, fragment.phaseStart
				return
			}
		}
		if remaining[turn.QAEntryID] {
			delete(remaining, turn.QAEntryID)
			query := clipped(turn.Request, MaxQAQuestionRunes) + "\n" + clipped(turn.FinalAnswer, MaxQAAnswerRunes)
			add(windowFragment{ids: []string{turn.QAEntryID}, query: strings.TrimSpace(query), qa: true,
				readOnly: clipped(turn.Feedback, MaxLeadInRunes)})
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
				limit := max(1, MaxEntriesPerWindow-len(active.ClaimedEntryIDs))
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
			prior = qaContext
			prior.label = "[Prior turn context — read-only, do not cite]\n"
		}
	}
	flush()
	return windows, deferred
}

func hasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}
