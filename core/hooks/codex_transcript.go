package hooks

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

type transcriptQA struct {
	Question    string
	Answer      string
	PromptTime  string
	AnswerTime  string
	TurnID      string
	MessageID   string
	Interrupted bool
}

const interruptedMarker = "[Request interrupted by user"

var nonRequestPrefixes = []string{
	"<command-",
	"<local-command",
	"<task-notification",
	"<system-reminder",
	"Caveat:",
	interruptedMarker,
}

var codexInjectedPrefixes = []string{
	"<environment_context",
	"<permissions",
	"<INSTRUCTIONS>",
	"<user_instructions",
	"<turn_aborted",
	"<collaboration_mode",
	"<apps_instructions",
	"<skills_instructions",
	"# AGENTS.md instructions",
}

func readTranscriptTailBytes(path string) ([]byte, error) {
	f, info, err := openTranscriptFile(path)
	if f == nil {
		return nil, err
	}
	defer f.Close()
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	start := max(int64(0), size-maxTranscriptTailBytes)
	prevNewline := true
	if start > 0 {
		if _, err := f.Seek(start-1, io.SeekStart); err != nil {
			return nil, ErrInput
		}
		var prev [1]byte
		if _, err := io.ReadFull(f, prev[:]); err != nil {
			return nil, ErrInput
		}
		prevNewline = prev[0] == '\n'
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxTranscriptTailBytes))
	if err != nil {
		return nil, ErrInput
	}
	if start > 0 && !prevNewline {
		idx := bytes.IndexByte(raw, '\n')
		if idx < 0 {
			return nil, nil
		}
		raw = raw[idx+1:]
	}
	return raw, nil
}

func isNonRequestText(text string) bool      { return hasAnyPrefix(text, nonRequestPrefixes) }
func isCodexInjectedPrompt(text string) bool { return hasAnyPrefix(text, codexInjectedPrefixes) }

func hasAnyPrefix(text string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(text, prefix) })
}

func extractBlockText(content any, assistantOnlyText bool) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, block := range v {
			switch b := block.(type) {
			case string:
				if b != "" {
					parts = append(parts, b)
				}
			case object:
				switch stringField(b, "type") {
				case "input_text":
					if assistantOnlyText {
						continue
					}
				case "text", "output_text", "Text":
				default:
					continue
				}
				if txt, ok := b["text"].(string); ok && txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func hasToolResultBlock(content any) bool {
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, block := range blocks {
		if b, ok := block.(object); ok && stringField(b, "type") == "tool_result" {
			return true
		}
	}
	return false
}

func parseISO8601Time(raw string) (time.Time, bool) {
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	return ts, err == nil
}

func transcriptTimeBefore(stamp string, cutoff time.Time) bool {
	at, ok := parseISO8601Time(stamp)
	return ok && at.Before(cutoff)
}

func codexRecordTime(rec, payload object) string {
	if ms, ok := payload["completed_at_ms"].(float64); ok && !math.IsNaN(ms) && !math.IsInf(ms, 0) && ms > 0 {
		return time.UnixMilli(int64(ms)).UTC().Format(time.RFC3339Nano)
	}
	return stringField(rec, "timestamp")
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func appendPromptUnit(units *[]transcriptQA, unit transcriptQA) {
	if n := len(*units); n > 0 {
		last := &(*units)[n-1]
		if !last.Interrupted && last.Answer == "" && normalizeWhitespace(last.Question) == normalizeWhitespace(unit.Question) {
			last.PromptTime = cmp.Or(last.PromptTime, unit.PromptTime)
			last.TurnID = cmp.Or(last.TurnID, unit.TurnID)
			last.MessageID = cmp.Or(last.MessageID, unit.MessageID)
			return
		}
	}
	*units = append(*units, unit)
}

func setTranscriptAnswer(units []transcriptQA, answer, stamp, turnID string) {
	if len(units) == 0 || answer == "" {
		return
	}
	last := &units[len(units)-1]
	if last.Interrupted {
		return
	}
	last.Answer = answer
	last.AnswerTime = cmp.Or(stamp, last.AnswerTime)
	last.TurnID = cmp.Or(last.TurnID, turnID)
}

func markUnitInterrupted(units []transcriptQA) {
	if len(units) == 0 {
		return
	}
	units[len(units)-1].Interrupted = true
}

func transcriptText(content any, assistant bool) string {
	return strings.TrimSpace(extractBlockText(content, assistant))
}

func addTranscriptPrompt(units *[]transcriptQA, text, stamp, turnID, messageID string) {
	if text != "" && !isNonRequestText(text) {
		appendPromptUnit(units, transcriptQA{Question: text, PromptTime: stamp, TurnID: turnID, MessageID: messageID})
	}
}

func parseTranscriptUnits(raw []byte) []transcriptQA {
	var (
		codexEventUnits    []transcriptQA
		codexResponseUnits []transcriptQA
		claudeUnits        []transcriptQA
		forkPoint          time.Time
		hasForkPoint       bool
	)
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		var rec object
		if err := json.Unmarshal(line, &rec); err != nil || rec == nil {
			// Skip incomplete or malformed JSONL lines in the tail.
			continue
		}
		recType := stringField(rec, "type")
		switch recType {
		case "session_meta":
			if payload, ok := rec["payload"].(object); ok && !hasForkPoint {
				if stringField(payload, "forked_from_id") != "" && !strings.EqualFold(stringField(payload, "history_mode"), "paginated") {
					ts := stringField(payload, "timestamp")
					if ts == "" {
						ts = stringField(rec, "timestamp")
					}
					if parsed, ok := parseISO8601Time(ts); ok {
						forkPoint = parsed
						hasForkPoint = true
					}
				}
			}
		case "event_msg", "response_item":
			payload, _ := rec["payload"].(object)
			if payload == nil {
				continue
			}
			stamp := stringField(rec, "timestamp")
			if recType == "event_msg" {
				stamp = codexRecordTime(rec, payload)
			}
			if hasForkPoint && transcriptTimeBefore(stamp, forkPoint) {
				continue
			}
			if recType == "response_item" {
				if kind := stringField(payload, "type"); kind != "" && kind != "message" {
					continue
				}
				switch stringField(payload, "role") {
				case "user":
					text := transcriptText(payload["content"], false)
					if !isCodexInjectedPrompt(text) {
						addTranscriptPrompt(&codexResponseUnits, text, stamp, "", "")
					}
				case "assistant":
					setTranscriptAnswer(codexResponseUnits, transcriptText(payload["content"], true), stamp, "")
				}
				continue
			}
			turnID := stringField(payload, "turn_id")
			switch stringField(payload, "type") {
			case "task_complete":
				answer := stringField(payload, "last_agent_message")
				ts := cmp.Or(stringField(rec, "timestamp"), stamp)
				setTranscriptAnswer(codexEventUnits, answer, ts, turnID)
				setTranscriptAnswer(codexResponseUnits, answer, ts, turnID)
			case "turn_aborted":
				markUnitInterrupted(codexEventUnits)
				markUnitInterrupted(codexResponseUnits)
			case "user_message", "agent_message":
				user := stringField(payload, "type") == "user_message"
				text := stringField(payload, "message", "text")
				if text == "" {
					text = transcriptText(payload["content"], !user)
				}
				if user {
					addTranscriptPrompt(&codexEventUnits, text, stamp, turnID, "")
				} else {
					setTranscriptAnswer(codexEventUnits, text, stamp, turnID)
				}
			case "item_completed":
				item, _ := payload["item"].(object)
				switch stringField(item, "type") {
				case "UserMessage":
					addTranscriptPrompt(&codexEventUnits, transcriptText(item["content"], false), stamp, turnID, stringField(item, "id"))
				case "AgentMessage":
					setTranscriptAnswer(codexEventUnits, transcriptText(item["content"], true), stamp, turnID)
				}
			}
		case "user", "assistant":
			if rec["forkedFrom"] != nil || rec["isSidechain"] == true {
				continue
			}
			stamp := stringField(rec, "timestamp")
			msg, _ := rec["message"].(object)
			var content any
			if msg != nil {
				content = msg["content"]
			} else {
				content = rec["content"]
			}
			if recType == "assistant" {
				setTranscriptAnswer(claudeUnits, transcriptText(content, true), stamp, "")
				continue
			}
			rawText := transcriptText(content, false)
			if strings.HasPrefix(rawText, interruptedMarker) {
				markUnitInterrupted(claudeUnits)
			}
			if hasToolResultBlock(content) || rec["isMeta"] == true || rec["isCompactSummary"] == true {
				continue
			}
			addTranscriptPrompt(&claudeUnits, rawText, stamp, "", stringField(rec, "uuid"))
		}
	}
	if len(codexEventUnits) > 0 {
		if len(codexResponseUnits) > 0 {
			lastEvent := &codexEventUnits[len(codexEventUnits)-1]
			lastResp := codexResponseUnits[len(codexResponseUnits)-1]
			if !lastEvent.Interrupted && lastEvent.Answer == "" && lastResp.Answer != "" &&
				normalizeWhitespace(lastEvent.Question) == normalizeWhitespace(lastResp.Question) {
				lastEvent.Answer = lastResp.Answer
				if lastEvent.AnswerTime == "" {
					lastEvent.AnswerTime = lastResp.AnswerTime
				}
			}
		}
		return codexEventUnits
	}
	if len(codexResponseUnits) > 0 {
		return codexResponseUnits
	}
	return claudeUnits
}

type transcriptSelectStatus int

const (
	transcriptFallback transcriptSelectStatus = iota
	transcriptMatched
	transcriptSkip
)

func selectTranscriptQA(units []transcriptQA, hintQuestion, stopAnswer, hintTurnID string) (transcriptQA, transcriptSelectStatus) {
	if len(units) == 0 {
		return transcriptQA{}, transcriptFallback
	}
	if hintTurnID != "" {
		for i := len(units) - 1; i >= 0; i-- {
			u := units[i]
			if u.TurnID != hintTurnID && u.MessageID != hintTurnID {
				continue
			}
			if u.Interrupted || u.Question == "" {
				return transcriptQA{}, transcriptSkip
			}
			if stopAnswer != "" {
				if u.Answer == "" {
					u.AnswerTime = ""
				}
				u.Answer = stopAnswer
				return u, transcriptMatched
			}
			if u.Answer != "" {
				if hintQuestion != "" {
					u.Question = hintQuestion
				}
				return u, transcriptMatched
			}
			return transcriptQA{}, transcriptSkip
		}
	}
	if stopAnswer != "" {
		wantAns := normalizeWhitespace(stopAnswer)
		for i := len(units) - 1; i >= 0; i-- {
			u := units[i]
			if hintTurnID != "" && u.TurnID != "" && u.TurnID != hintTurnID {
				continue
			}
			if !u.Interrupted && u.Question != "" && u.Answer != "" && normalizeWhitespace(u.Answer) == wantAns {
				u.Answer = stopAnswer
				return u, transcriptMatched
			}
		}
		last := units[len(units)-1]
		if hintTurnID != "" && last.TurnID != "" && last.TurnID != hintTurnID {
			return transcriptQA{}, transcriptFallback
		}
		if last.Interrupted || last.Question == "" {
			return transcriptQA{}, transcriptSkip
		}
		if last.Answer == "" {
			last.AnswerTime = ""
		}
		last.Answer = stopAnswer
		return last, transcriptMatched
	}
	last := units[len(units)-1]
	if hintTurnID != "" && last.TurnID != "" && last.TurnID != hintTurnID {
		return transcriptQA{}, transcriptSkip
	}
	if !last.Interrupted && last.Question != "" && last.Answer != "" {
		if hintQuestion != "" {
			last.Question = hintQuestion
		}
		return last, transcriptMatched
	}
	return transcriptQA{}, transcriptSkip
}

func normalizeStopCapture(in object, sessionID string) (object, bool, error) {
	fields := captureFields(in)
	question := stringField(fields, "question", "prompt")
	answer := stringField(fields, "answer", "last_assistant_message")
	if question != "" && answer != "" {
		return in, true, nil
	}
	path := stringField(fields, "transcript_path", "transcriptPath")
	if path == "" {
		return in, true, nil
	}
	raw, err := readTranscriptTailBytes(path)
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return in, true, nil
	}
	hintTurnID := stringField(fields, "turn_id", "turnId", "event_id", "message_id")
	qa, status := selectTranscriptQA(parseTranscriptUnits(raw), question, answer, hintTurnID)
	switch status {
	case transcriptSkip:
		return nil, false, nil
	case transcriptFallback:
		return in, true, nil
	}
	out := maps.Clone(in)
	fillQA := func(fields object) {
		if question == "" && qa.Question != "" {
			fields["question"] = qa.Question
		}
		if answer == "" && qa.Answer != "" {
			fields["answer"] = qa.Answer
		}
	}
	fillQA(out)
	if entry := readEntry(in); entry != nil {
		entry = maps.Clone(entry)
		fillQA(entry)
		out["entry"] = entry
	}
	if stringField(out, "prompt_time") == "" && validRFC3339(qa.PromptTime) {
		out["prompt_time"] = qa.PromptTime
	}
	if stringField(out, "time") == "" && validRFC3339(qa.AnswerTime) {
		out["time"] = qa.AnswerTime
	}
	if stringField(out, "turn_id", "turnId") == "" && qa.TurnID != "" {
		out["turn_id"] = qa.TurnID
	}
	if stringField(out, "turn_id", "turnId", "event_id", "message_id") == "" {
		if qa.MessageID != "" {
			out["message_id"] = "turn:" + qa.MessageID
		} else {
			out["message_id"] = hashedTurnID(
				sessionID,
				qa.PromptTime,
				stringField(out, "question", "prompt"),
				stringField(out, "answer", "last_assistant_message"),
			)
		}
	}
	return out, true, nil
}
