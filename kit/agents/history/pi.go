package history

import (
	"bytes"
	"cmp"
	"context"
	"path/filepath"

	"github.com/zwhu/memlane/kit/agents"
)

type piHeaderInfo struct {
	Valid         bool
	SessionID     string
	WorkspacePath string
	StartedAt     string
}

func scanPiProfile(
	ctx context.Context,
	profileDir string,
	wsFilter workspaceProbeFilter,
	seenFiles *agents.FileIdentitySet,
) ([]SourceFile, error) {
	sessionsRoot := filepath.Join(profileDir, "sessions")
	var out []SourceFile
	err := walkRegularJSONLFiles(ctx, sessionsRoot, func(filePath, _ string) error {
		src, head, ok := inspectSourceHeader(filePath, seenFiles)
		if !ok {
			return nil
		}
		hdr := parsePiHeaderBytes(head, filePath)
		if !hdr.Valid {
			return nil
		}
		if wsFilter.excludes(hdr.WorkspacePath) {
			return nil
		}
		src.AgentKind = agents.HostPi
		src.ProfileDir = profileDir
		src.SessionIDHint = hdr.SessionID
		src.WorkspacePath = hdr.WorkspacePath
		src.StartedAtHint = hdr.StartedAt
		out = append(out, src)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func parsePiHeaderBytes(head []byte, filePath string) piHeaderInfo {
	for line := range bytes.SplitSeq(head, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		rec, ok := decodeJSONLine(trimmed)
		if !ok || stringField(rec, "type") != "session" {
			return piHeaderInfo{}
		}
		return piHeaderInfo{
			Valid:         true,
			SessionID:     cmp.Or(stringField(rec, "id"), stemSessionID(filePath)),
			WorkspacePath: cleanAbsPath(stringField(rec, "cwd")),
			StartedAt:     normalizeTimestamp(stringField(rec, "timestamp")),
		}
	}
	return piHeaderInfo{}
}

type piOpenTurn struct {
	StartOff            int64
	EntryID             string
	Question            string
	Answer              string
	PromptAt            string
	AnswerAt            string
	AnswerEndOff        int64
	AnswerAfterLastTool bool
	Interrupted         bool
	SeenError           bool
	PendingCalls        map[string]pendingToolCall
	ToolSummaries       []ToolCallSummary
	Traces              []ParsedToolTrace
	ReadCandidates      []RawReadCandidate
}

func parsePiStream(st *streamState) error {
	hdr := parsePiHeaderBytes(st.headBytes, st.src.SourcePath)
	st.initMeta(hdr.SessionID, "", "", hdr.WorkspacePath, st.src.TitleHint, hdr.StartedAt)

	lr, err := st.newReader()
	if err != nil {
		return err
	}

	var open *piOpenTurn

	commitOpen := func(endOff int64) error {
		if open == nil {
			return nil
		}
		defer func() { open = nil }()
		if open.Interrupted || open.Question == "" || open.Answer == "" {
			st.appendTrailingReadCandidates(open.ReadCandidates)
			return st.emitTraces(open.Traces)
		}
		var msgID string
		if open.EntryID != "" {
			msgID = "turn:" + open.EntryID
		} else {
			msgID = hashedTurnID(st.meta.SessionID, open.PromptAt, open.Question, open.Answer)
		}
		if endOff <= 0 {
			endOff = open.AnswerEndOff
		}
		turn := ParsedTurn{
			TurnID:            open.EntryID,
			MessageID:         msgID,
			PromptRole:        PromptRoleUser,
			Question:          open.Question,
			Answer:            open.Answer,
			PromptAt:          open.PromptAt,
			AnswerAt:          cmp.Or(open.AnswerAt, open.PromptAt),
			ToolCount:         len(open.ToolSummaries),
			ToolSummary:       open.ToolSummaries,
			RawReadCandidates: open.ReadCandidates,
			EndByteOffset:     endOff,
		}
		return st.emitTurn(turn, open.Traces)
	}

	for {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		line, ok, err := lr.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		st.diagnostics.LinesRead++
		if line.oversized {
			st.diagnostics.OversizedLinesSkipped++
			st.committedOffset = line.endOff
			continue
		}
		if len(bytes.TrimSpace(line.raw)) == 0 {
			st.committedOffset = line.endOff
			continue
		}
		rec, valid := decodeJSONLine(line.raw)
		if !valid {
			st.diagnostics.MalformedLinesSkipped++
			st.committedOffset = line.endOff
			continue
		}
		st.committedOffset = line.endOff

		switch stringField(rec, "type") {
		case "session":
			if st.meta.WorkspacePath == "" {
				st.meta.WorkspacePath = cleanAbsPath(stringField(rec, "cwd"))
			}
			if sid := stringField(rec, "id"); sid != "" && st.meta.SessionID == stemSessionID(st.src.SourcePath) {
				st.meta.SessionID = sid
			}
			st.observeTime(stringField(rec, "timestamp"))
			continue
		case "message":
		default:
			continue
		}

		msg, _ := rec["message"].(jsonObject)
		if msg == nil {
			continue
		}
		entryID := stringField(rec, "id")
		stamp := cmp.Or(normalizeTimestamp(stringField(rec, "timestamp")), unixMillisTimestamp(msg["timestamp"]))
		st.observeTime(stamp)

		role := stringField(msg, "role")
		switch role {
		case "custom":
			// Skip Memlane's injected memlane-cognee-context and custom extension blocks.
			continue
		case "user":
			text := extractBlockText(msg["content"], false)
			if text == "" {
				text = cmp.Or(transcriptMediaPlaceholder(msg["content"]), payloadMediaPlaceholder(msg))
			}
			if text == "" || hasAnyPrefix(text, nonRequestPrefixes) {
				continue
			}
			if open != nil {
				if !open.Interrupted && open.Answer != "" && open.AnswerAfterLastTool && len(open.PendingCalls) == 0 {
					if err := commitOpen(open.AnswerEndOff); err != nil {
						return err
					}
				} else {
					st.appendTrailingReadCandidates(open.ReadCandidates)
					if err := st.emitTraces(open.Traces); err != nil {
						return err
					}
					open = nil
				}
			}
			st.openTurnPreCWD = cmp.Or(st.currentCWD, st.meta.WorkspacePath)
			open = &piOpenTurn{
				StartOff:     line.startOff,
				EntryID:      entryID,
				Question:     text,
				PromptAt:     stamp,
				PendingCalls: make(map[string]pendingToolCall),
			}
		case "assistant":
			if open == nil || open.Interrupted {
				continue
			}
			text := extractBlockText(msg["content"], true)
			toolCalls := extractPiToolCalls(msg["content"], stamp)
			stopReason := stringField(msg, "stopReason", "stop_reason")
			if stopReason == "aborted" || stopReason == "error" {
				open.Interrupted = true
				st.appendTrailingReadCandidates(open.ReadCandidates)
				open.ReadCandidates = nil
				if err := st.emitTraces(open.Traces); err != nil {
					return err
				}
				open.Traces = nil
				continue
			}
			if len(toolCalls) > 0 || stopReason == "toolUse" || stopReason == "tool_use" {
				open.AnswerAfterLastTool = false
				for _, call := range toolCalls {
					if call.CallID != "" {
						open.PendingCalls[call.CallID] = call
					}
				}
				continue
			}
			if text != "" {
				open.Answer = text
				open.AnswerAt = cmp.Or(stamp, open.AnswerAt)
				open.AnswerEndOff = line.endOff
				open.AnswerAfterLastTool = true
				if stopReason == "stop" && len(open.PendingCalls) == 0 {
					if err := commitOpen(line.endOff); err != nil {
						return err
					}
				}
			}
		case "toolResult", "tool":
			if open == nil || open.Interrupted {
				continue
			}
			callID := stringField(msg, "toolCallId", "tool_call_id", "tool_use_id")
			toolName := stringField(msg, "toolName", "tool_name", "name")
			var params map[string]any
			callStamp := stamp
			if callID != "" {
				if pending, exists := open.PendingCalls[callID]; exists {
					delete(open.PendingCalls, callID)
					toolName = cmp.Or(toolName, pending.Name)
					params = pending.Params
					callStamp = cmp.Or(stamp, pending.EventAt)
				}
			}
			if toolName == "" || isSelfCaptureTool(toolName) {
				continue
			}
			if params == nil {
				params = map[string]any{}
			}
			resVal := msg["content"]
			if resVal == nil {
				resVal = msg["details"]
			}
			isErr := msg["isError"] == true || msg["is_error"] == true
			var errText string
			if isErr {
				errText = truncateUTF8Bytes(extractBlockText(resVal, false), 1000)
			}
			status, classifiedErr := classifyToolResultStatus(agents.HostPi, toolName, params, resVal, isErr, errText)
			traceMsgID := "tool:" + cmp.Or(callID, entryID)
			open.ToolSummaries = append(open.ToolSummaries, ToolCallSummary{
				CallID:   callID,
				ToolName: toolName,
				Status:   status,
			})
			open.Traces = append(open.Traces, ParsedToolTrace{
				CallID:        callID,
				MessageID:     traceMsgID,
				ToolName:      toolName,
				Params:        params,
				Result:        resVal,
				Status:        status,
				ErrorMessage:  classifiedErr,
				EventAt:       callStamp,
				EndByteOffset: line.endOff,
			})
			if isToolCallErrorForReadCandidate(toolName, status, resVal) {
				open.SeenError = true
			} else if cand, ok := extractRawReadCandidate(toolName, params, st.meta.WorkspacePath, open.SeenError); ok {
				open.ReadCandidates = appendRawReadCandidate(open.ReadCandidates, cand)
			}
		}
	}

	st.partialTail = lr.partialTail
	if open != nil {
		if open.Interrupted {
			st.appendTrailingReadCandidates(open.ReadCandidates)
			if err := st.emitTraces(open.Traces); err != nil {
				return err
			}
			open = nil
		} else if open.Answer != "" && open.AnswerAfterLastTool && len(open.PendingCalls) == 0 && !st.partialTail {
			if err := commitOpen(open.AnswerEndOff); err != nil {
				return err
			}
		} else {
			// Hold back in-flight open turn for cursor replay; do not spill into TrailingReadCandidates.
			st.hasOpenTurn = true
			st.openTurnStartOffset = open.StartOff
		}
	}
	return nil
}

func extractPiToolCalls(content any, stamp string) []pendingToolCall {
	blocks, ok := content.([]any)
	if !ok {
		return nil
	}
	var out []pendingToolCall
	for _, item := range blocks {
		b, ok := item.(jsonObject)
		if !ok {
			continue
		}
		switch stringField(b, "type") {
		case "toolCall", "tool_call", "tool_use":
		default:
			continue
		}
		name := stringField(b, "name")
		callID := stringField(b, "id", "call_id")
		if name == "" {
			continue
		}
		rawArgs := b["arguments"]
		if rawArgs == nil {
			rawArgs = b["input"]
		}
		out = append(out, pendingToolCall{
			CallID:  callID,
			Name:    name,
			Params:  coerceParamsMap(rawArgs),
			EventAt: stamp,
		})
	}
	return out
}
