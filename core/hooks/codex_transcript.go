package hooks

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"iter"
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
	return readTranscriptBytes(path, maxTranscriptTailBytes, true)
}

func readTranscriptBytes(path string, limit int64, tail bool) ([]byte, error) {
	f, info, err := openTranscriptFile(path)
	if f == nil {
		return nil, err
	}
	defer f.Close()
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	skipPartialLine := tail && size > limit
	if skipPartialLine {
		if _, err := f.Seek(size-limit-1, io.SeekStart); err != nil {
			return nil, ErrInput
		}
		limit++
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil || skipPartialLine && len(raw) == 0 {
		return nil, ErrInput
	}
	if skipPartialLine {
		_, raw, _ = bytes.Cut(raw, []byte{'\n'})
	}
	return raw, nil
}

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
	blocks, _ := content.([]any)
	return slices.ContainsFunc(blocks, func(block any) bool {
		fields, _ := block.(object)
		return stringField(fields, "type") == "tool_result"
	})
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
	if len(units) == 0 || answer == "" || units[len(units)-1].Interrupted {
		return
	}
	last := &units[len(units)-1]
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
	if text != "" && !hasAnyPrefix(text, nonRequestPrefixes) {
		appendPromptUnit(units, transcriptQA{Question: text, PromptTime: stamp, TurnID: turnID, MessageID: messageID})
	}
}

// Bounded transcript reads can end in an incomplete JSONL record.
func transcriptRecords[T any](raw []byte) iter.Seq[T] {
	return func(yield func(T) bool) {
		for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
			var record T
			if json.Unmarshal(line, &record) == nil && !yield(record) {
				return
			}
		}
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
	for rec := range transcriptRecords[object](raw) {
		recType := stringField(rec, "type")
		switch recType {
		case "session_meta":
			payload, _ := rec["payload"].(object)
			if !hasForkPoint && stringField(payload, "forked_from_id") != "" &&
				!strings.EqualFold(stringField(payload, "history_mode"), "paginated") {
				forkPoint, hasForkPoint = parseISO8601Time(cmp.Or(stringField(payload, "timestamp"), stringField(rec, "timestamp")))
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
					if text == "" && !hasToolResultBlock(payload["content"]) {
						text = transcriptMediaPlaceholder(payload["content"])
					}
					if !hasAnyPrefix(text, codexInjectedPrefixes) {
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
				if user && text == "" {
					text = payloadMediaPlaceholder(payload)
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
					text := transcriptText(item["content"], false)
					if text == "" {
						text = transcriptMediaPlaceholder(item["content"])
					}
					addTranscriptPrompt(&codexEventUnits, text, stamp, turnID, stringField(item, "id"))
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
			content := rec["content"]
			if msg != nil {
				content = msg["content"]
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
			if rawText == "" {
				rawText = transcriptMediaPlaceholder(content)
			}
			addTranscriptPrompt(&claudeUnits, rawText, stamp, "", stringField(rec, "uuid"))
		}
	}
	if len(codexEventUnits) == 0 {
		if len(codexResponseUnits) != 0 {
			return codexResponseUnits
		}
		return claudeUnits
	}
	lastEvent := &codexEventUnits[len(codexEventUnits)-1]
	if len(codexResponseUnits) != 0 && !lastEvent.Interrupted && lastEvent.Answer == "" {
		lastResponse := codexResponseUnits[len(codexResponseUnits)-1]
		if lastResponse.Answer != "" && normalizeWhitespace(lastEvent.Question) == normalizeWhitespace(lastResponse.Question) {
			lastEvent.Answer = lastResponse.Answer
			lastEvent.AnswerTime = cmp.Or(lastEvent.AnswerTime, lastResponse.AnswerTime)
		}
	}
	return codexEventUnits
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
	complete := func(unit transcriptQA) (transcriptQA, transcriptSelectStatus) {
		if unit.Interrupted || unit.Question == "" || unit.Answer == "" && stopAnswer == "" {
			return transcriptQA{}, transcriptSkip
		}
		if stopAnswer == "" {
			unit.Question = cmp.Or(hintQuestion, unit.Question)
		} else {
			if unit.Answer == "" {
				unit.AnswerTime = ""
			}
			unit.Answer = stopAnswer
		}
		return unit, transcriptMatched
	}
	if hintTurnID != "" {
		for _, unit := range slices.Backward(units) {
			if unit.TurnID == hintTurnID || unit.MessageID == hintTurnID {
				return complete(unit)
			}
		}
	}
	mismatch := func(unit transcriptQA) bool {
		return hintTurnID != "" && unit.TurnID != "" && unit.TurnID != hintTurnID
	}
	if stopAnswer != "" {
		want := normalizeWhitespace(stopAnswer)
		for _, unit := range slices.Backward(units) {
			if !mismatch(unit) && unit.Answer != "" && normalizeWhitespace(unit.Answer) == want {
				if candidate, status := complete(unit); status == transcriptMatched {
					return candidate, status
				}
			}
		}
	}
	last := units[len(units)-1]
	if mismatch(last) {
		if stopAnswer != "" {
			return transcriptQA{}, transcriptFallback
		}
		return transcriptQA{}, transcriptSkip
	}
	return complete(last)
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
	for key, stamp := range map[string]string{"prompt_time": qa.PromptTime, "time": qa.AnswerTime} {
		if stringField(out, key) == "" && validRFC3339(stamp) {
			out[key] = stamp
		}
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

type codexRolloutEntry struct {
	Text      string
	Timestamp string
	TurnID    string
	Index     int
}

func extractCodexAgentMessagePrompt(payload object) string {
	blocks, _ := payload["content"].([]any)
	var parts []string
	hasEncrypted := false
	for _, block := range blocks {
		b, _ := block.(object)
		switch stringField(b, "type") {
		case "input_text":
			if txt, ok := b["text"].(string); ok && strings.TrimSpace(txt) != "" {
				parts = append(parts, txt)
			}
		case "encrypted_content":
			hasEncrypted = true
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if hasEncrypted {
		lines := strings.Split(text, "\n")
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "Payload:" {
			lines = lines[:len(lines)-1]
		}
		text = strings.TrimSpace(strings.Join(lines, "\n"))
		if text != "" {
			text += "\n[Payload encrypted by Codex host]"
		} else {
			text = "[Payload encrypted by Codex host]"
		}
	}
	return text
}

func parseCodexSubagentEntries(raw []byte) (agentPrompts []codexRolloutEntry, answers []codexRolloutEntry) {
	idx := 0
	for rec := range transcriptRecords[object](raw) {
		idx++
		recType := stringField(rec, "type")
		payload, _ := rec["payload"].(object)
		if payload == nil {
			continue
		}
		stamp := stringField(rec, "timestamp")
		if recType == "event_msg" {
			stamp = codexRecordTime(rec, payload)
		}
		switch recType {
		case "response_item":
			kind := stringField(payload, "type")
			if kind == "agent_message" {
				promptText := extractCodexAgentMessagePrompt(payload)
				if promptText == "" {
					continue
				}
				turnID := stringField(payload, "turn_id")
				if passthrough, ok := payload["internal_chat_message_metadata_passthrough"].(object); ok {
					turnID = cmp.Or(stringField(passthrough, "turn_id"), turnID)
				}
				agentPrompts = append(agentPrompts, codexRolloutEntry{
					Text:      promptText,
					Timestamp: stamp,
					TurnID:    turnID,
					Index:     idx,
				})
				continue
			}
			if (kind == "" || kind == "message") && stringField(payload, "role") == "assistant" {
				if ans := transcriptText(payload["content"], true); ans != "" {
					answers = append(answers, codexRolloutEntry{
						Text:      ans,
						Timestamp: stamp,
						Index:     idx,
					})
				}
			}
		case "event_msg":
			turnID := stringField(payload, "turn_id")
			switch stringField(payload, "type") {
			case "task_complete":
				if ans := stringField(payload, "last_agent_message"); ans != "" {
					answers = append(answers, codexRolloutEntry{
						Text:      ans,
						Timestamp: cmp.Or(stringField(rec, "timestamp"), stamp),
						TurnID:    turnID,
						Index:     idx,
					})
				}
			case "agent_message":
				ans := cmp.Or(stringField(payload, "message", "text"), transcriptText(payload["content"], true))
				if ans != "" {
					answers = append(answers, codexRolloutEntry{
						Text:      ans,
						Timestamp: stamp,
						TurnID:    turnID,
						Index:     idx,
					})
				}
			case "item_completed":
				item, _ := payload["item"].(object)
				if stringField(item, "type") == "AgentMessage" {
					if ans := transcriptText(item["content"], true); ans != "" {
						answers = append(answers, codexRolloutEntry{
							Text:      ans,
							Timestamp: stamp,
							TurnID:    turnID,
							Index:     idx,
						})
					}
				}
			}
		}
	}
	return agentPrompts, answers
}

func normalizeCodexSubagentStopCapture(event string, in object, sessionID string) (object, bool, error) {
	fields := captureFields(in)
	childID, _, role := resolveCodexSubagent(event, in, sessionID)
	if event == SubagentStop && childID == "" {
		return nil, false, nil
	}
	effectiveSessionID := cmp.Or(childID, sessionID)

	var childTranscriptPath string
	if event == SubagentStop {
		childTranscriptPath = stringField(fields, "agent_transcript_path", "agentTranscriptPath")
	} else {
		childTranscriptPath = cmp.Or(
			stringField(fields, "agent_transcript_path", "agentTranscriptPath"),
			stringField(fields, "transcript_path", "transcriptPath"),
		)
	}

	var raw []byte
	if childTranscriptPath != "" {
		var err error
		raw, err = readTranscriptTailBytes(childTranscriptPath)
		if err != nil {
			return nil, false, err
		}
	}

	hintQuestion := stringField(fields, "question", "prompt")
	hintAnswer := stringField(fields, "answer", "last_assistant_message")
	hintTurnID := stringField(fields, "turn_id", "turnId", "event_id", "message_id")

	var (
		question   = hintQuestion
		answer     = hintAnswer
		promptTime string
		answerTime string
		turnID     = stringField(fields, "turn_id", "turnId")
	)

	if len(raw) > 0 {
		// Priority 2: plaintext user / UserMessage units in child rollout.
		if units := parseTranscriptUnits(raw); len(units) > 0 {
			if qa, status := selectTranscriptQA(units, hintQuestion, hintAnswer, hintTurnID); status == transcriptMatched {
				question = cmp.Or(question, qa.Question)
				answer = cmp.Or(answer, qa.Answer)
				promptTime = cmp.Or(promptTime, qa.PromptTime)
				answerTime = cmp.Or(answerTime, qa.AnswerTime)
				turnID = cmp.Or(turnID, qa.TurnID)
			}
		}

		// Priority 3: structured response_item agent_message and standalone assistant answers.
		agentPrompts, rolloutAnswers := parseCodexSubagentEntries(raw)
		var matchedAnswer codexRolloutEntry
		hasMatchedAnswer := false
		if hintTurnID != "" {
			for _, ans := range slices.Backward(rolloutAnswers) {
				if ans.TurnID == hintTurnID {
					matchedAnswer, hasMatchedAnswer = ans, true
					break
				}
			}
		}
		if !hasMatchedAnswer && answer != "" {
			want := normalizeWhitespace(answer)
			for _, ans := range slices.Backward(rolloutAnswers) {
				if normalizeWhitespace(ans.Text) == want {
					matchedAnswer, hasMatchedAnswer = ans, true
					break
				}
			}
		}
		if !hasMatchedAnswer && len(rolloutAnswers) > 0 {
			lastAns := rolloutAnswers[len(rolloutAnswers)-1]
			if hintTurnID == "" || lastAns.TurnID == "" || lastAns.TurnID == hintTurnID {
				matchedAnswer, hasMatchedAnswer = lastAns, true
			}
		}
		if hasMatchedAnswer {
			if answer == "" {
				answer = matchedAnswer.Text
			}
			answerTime = cmp.Or(answerTime, matchedAnswer.Timestamp)
			turnID = cmp.Or(turnID, matchedAnswer.TurnID)
		}

		if question == "" && len(agentPrompts) > 0 {
			matchTurn := cmp.Or(hintTurnID, turnID)
			var matchedPrompt codexRolloutEntry
			hasPrompt := false
			if matchTurn != "" {
				for _, p := range slices.Backward(agentPrompts) {
					if p.TurnID == matchTurn {
						matchedPrompt, hasPrompt = p, true
						break
					}
				}
			}
			if !hasPrompt && hasMatchedAnswer {
				for _, p := range slices.Backward(agentPrompts) {
					if p.Index < matchedAnswer.Index {
						matchedPrompt, hasPrompt = p, true
						break
					}
				}
			}
			if !hasPrompt {
				matchedPrompt, hasPrompt = agentPrompts[len(agentPrompts)-1], true
			}
			if hasPrompt {
				question = matchedPrompt.Text
				promptTime = cmp.Or(promptTime, matchedPrompt.Timestamp)
				turnID = cmp.Or(turnID, matchedPrompt.TurnID)
			}
		}
	}

	if answer == "" {
		return nil, false, nil
	}
	if question == "" {
		question = "[Codex Subagent · " + cmp.Or(role, "subagent") + "]"
	}

	out := maps.Clone(in)
	fillQA := func(target object) {
		target["question"] = question
		target["answer"] = answer
	}
	fillQA(out)
	if entry := readEntry(in); entry != nil {
		entry = maps.Clone(entry)
		fillQA(entry)
		out["entry"] = entry
	}
	for key, stamp := range map[string]string{"prompt_time": promptTime, "time": answerTime} {
		if stringField(out, key) == "" && validRFC3339(stamp) {
			out[key] = stamp
		}
	}
	if stringField(out, "turn_id", "turnId") == "" && turnID != "" {
		out["turn_id"] = turnID
	}
	if tid := stringField(out, "turn_id", "turnId"); tid != "" {
		out["message_id"] = tid
	} else if stringField(out, "event_id", "message_id") == "" {
		out["message_id"] = hashedTurnID(effectiveSessionID, promptTime, question, answer)
	}
	return out, true, nil
}
