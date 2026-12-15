package history

import (
	"bytes"
	"cmp"
	"context"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

type claudeHeaderInfo struct {
	SessionID       string
	ParentSessionID string
	SubagentRole    string
	WorkspacePath   string
	StartedAt       string
}

func scanClaudeProfile(
	ctx context.Context,
	profileDir string,
	includeSubagent bool,
	wsFilter workspaceProbeFilter,
	seenFiles *agents.FileIdentitySet,
) ([]SourceFile, error) {
	projectsRoot := filepath.Join(profileDir, "projects")
	var out []SourceFile
	err := walkRegularJSONLFiles(ctx, projectsRoot, func(filePath, relSlash string) error {
		parts := strings.Split(relSlash, "/")
		var parentFromPath, roleFromPath string
		switch {
		case len(parts) == 2:
			// Main project session: <project-slug>/<session>.jsonl
		case len(parts) == 4 && parts[2] == "subagents":
			// Subagent session: <project-slug>/<parent-session>/subagents/<agent>.jsonl
			parentFromPath = strings.TrimSpace(parts[1])
			roleFromPath = "subagent"
		default:
			return nil
		}
		if !includeSubagent && isNonBTWSubagent(parentFromPath, roleFromPath) {
			return nil
		}
		src, head, ok := inspectSourceHeader(filePath, seenFiles)
		if !ok {
			return nil
		}
		hdr := parseClaudeHeaderBytes(head, filePath, parentFromPath, roleFromPath)
		if !includeSubagent && isNonBTWSubagent(hdr.ParentSessionID, hdr.SubagentRole) {
			return nil
		}
		if wsFilter.excludes(hdr.WorkspacePath) {
			return nil
		}
		src.AgentKind = agents.HostClaudeCode
		src.ProfileDir = profileDir
		src.SessionIDHint = hdr.SessionID
		src.ParentSessionIDHint = hdr.ParentSessionID
		src.SubagentRoleHint = hdr.SubagentRole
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

func parseClaudeHeaderBytes(head []byte, filePath, parentFromPath, roleFromPath string) claudeHeaderInfo {
	stem := stemSessionID(filePath)
	out := claudeHeaderInfo{
		SessionID:       stem,
		ParentSessionID: parentFromPath,
		SubagentRole:    roleFromPath,
	}
	linesChecked := 0
	for line := range bytes.SplitSeq(head, []byte{'\n'}) {
		if linesChecked >= 32 {
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		linesChecked++
		rec, ok := decodeJSONLine(trimmed)
		if !ok {
			continue
		}
		if out.WorkspacePath == "" {
			out.WorkspacePath = cleanAbsPath(stringField(rec, "cwd"))
		}
		if out.StartedAt == "" {
			out.StartedAt = normalizeTimestamp(stringField(rec, "timestamp"))
		}
		sid := stringField(rec, "sessionId", "session_id")
		agentID := stringField(rec, "agentId", "agent_id")
		if parentFromPath != "" {
			if agentID != "" && !strings.EqualFold(agentID, parentFromPath) {
				out.SessionID = agentID
			} else if sid != "" && !strings.EqualFold(sid, parentFromPath) {
				out.SessionID = sid
			}
		} else if sid != "" {
			out.SessionID = sid
		}
		if out.WorkspacePath != "" && out.StartedAt != "" {
			break
		}
	}
	if strings.EqualFold(out.ParentSessionID, out.SessionID) {
		out.ParentSessionID = ""
		out.SubagentRole = ""
	}
	return out
}

type claudeOpenTurn struct {
	StartOff             int64
	UserUUID             string
	Question             string
	Answer               string
	PromptAt             string
	AnswerAt             string
	AnswerEndOff         int64
	AnswerAfterLastTool  bool
	StreamingStopPending bool
	Interrupted          bool
	SeenError            bool
	PendingCalls         map[string]pendingToolCall
	ToolSummaries        []ToolCallSummary
	Traces               []ParsedToolTrace
	ReadCandidates       []RawReadCandidate
}

func parseClaudeStream(st *streamState) error {
	hdr := parseClaudeHeaderBytes(st.headBytes, st.src.SourcePath, st.src.ParentSessionIDHint, st.src.SubagentRoleHint)
	st.initMeta(hdr.SessionID, hdr.ParentSessionID, hdr.SubagentRole, hdr.WorkspacePath, st.src.TitleHint, hdr.StartedAt)
	dedicatedSubagent := isNonBTWSubagent(st.meta.ParentSessionID, st.meta.SubagentRole)

	lr, err := st.newReader()
	if err != nil {
		return err
	}

	var (
		open       *claudeOpenTurn
		currentCWD = cmp.Or(st.currentCWD, st.meta.WorkspacePath)
	)

	commitOpen := func() error {
		if open == nil {
			return nil
		}
		defer func() { open = nil }()
		st.committedCWD = cmp.Or(currentCWD, st.meta.WorkspacePath)
		if open.Interrupted || open.Question == "" || open.Answer == "" {
			st.appendTrailingReadCandidates(open.ReadCandidates)
			return st.emitTraces(open.Traces)
		}
		var msgID string
		if open.UserUUID != "" {
			msgID = "turn:" + open.UserUUID
		} else {
			msgID = hashedTurnID(st.meta.SessionID, open.PromptAt, open.Question, open.Answer)
		}
		turn := ParsedTurn{
			TurnID:            open.UserUUID,
			MessageID:         msgID,
			PromptRole:        PromptRoleUser,
			Question:          open.Question,
			Answer:            open.Answer,
			PromptAt:          open.PromptAt,
			AnswerAt:          cmp.Or(open.AnswerAt, open.PromptAt),
			ToolCount:         len(open.ToolSummaries),
			ToolSummary:       open.ToolSummaries,
			RawReadCandidates: open.ReadCandidates,
			EndByteOffset:     open.AnswerEndOff,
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

		lineCWD := cleanAbsPath(stringField(rec, "cwd"))
		if lineCWD != "" {
			currentCWD = lineCWD
			st.currentCWD = lineCWD
			if open == nil {
				st.committedCWD = lineCWD
			}
			if st.meta.WorkspacePath == "" {
				st.meta.WorkspacePath = lineCWD
			}
		}
		recType := stringField(rec, "type")
		if recType != "user" && recType != "assistant" {
			continue
		}
		if rec["forkedFrom"] != nil || (!dedicatedSubagent && rec["isSidechain"] == true) {
			continue
		}

		normStamp := st.observeTime(stringField(rec, "timestamp"))
		msg, _ := rec["message"].(jsonObject)
		content := rec["content"]
		if msg != nil && msg["content"] != nil {
			content = msg["content"]
		}

		if recType == "assistant" {
			if open == nil || open.Interrupted {
				continue
			}
			text := extractBlockText(content, true)
			toolUses := extractClaudeToolUses(content, normStamp, cmp.Or(lineCWD, currentCWD, st.meta.WorkspacePath))
			stopReason := ""
			hasNullStop := false
			if msg != nil {
				if rawStop, exists := msg["stop_reason"]; exists {
					if rawStop == nil {
						hasNullStop = true
					} else if s, ok := rawStop.(string); ok {
						stopReason = strings.TrimSpace(s)
					}
				}
			}

			if text != "" {
				open.Answer = text
				open.AnswerAt = cmp.Or(normStamp, open.AnswerAt)
				open.AnswerEndOff = line.endOff
				open.AnswerAfterLastTool = true
			}
			if len(toolUses) > 0 || stopReason == "tool_use" {
				open.AnswerAfterLastTool = false
				open.StreamingStopPending = false
				for _, call := range toolUses {
					if call.CallID != "" {
						open.PendingCalls[call.CallID] = call
					}
				}
			} else {
				open.StreamingStopPending = hasNullStop
			}
			continue
		}

		// recType == "user"
		if open != nil {
			consumeClaudeToolResults(st, content, normStamp, line.endOff, cmp.Or(lineCWD, currentCWD, st.meta.WorkspacePath), open)
		}
		rawText := extractBlockText(content, false)
		if strings.HasPrefix(rawText, interruptedMarker) {
			if open != nil {
				open.Interrupted = true
				st.appendTrailingReadCandidates(open.ReadCandidates)
				open.ReadCandidates = nil
				if err := st.emitTraces(open.Traces); err != nil {
					return err
				}
				open.Traces = nil
			}
			continue
		}
		if hasToolResultBlock(content) || rec["isMeta"] == true || rec["isCompactSummary"] == true {
			continue
		}
		if rawText == "" {
			rawText = transcriptMediaPlaceholder(content)
		}
		if rawText == "" || hasAnyPrefix(rawText, nonRequestPrefixes) {
			continue
		}

		if open != nil {
			if !open.Interrupted && open.Answer != "" && open.AnswerAfterLastTool && len(open.PendingCalls) == 0 {
				if err := commitOpen(); err != nil {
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

		userUUID := stringField(rec, "uuid")
		st.openTurnPreCWD = cmp.Or(currentCWD, st.meta.WorkspacePath)
		open = &claudeOpenTurn{
			StartOff:     line.startOff,
			UserUUID:     userUUID,
			Question:     rawText,
			PromptAt:     normStamp,
			PendingCalls: make(map[string]pendingToolCall),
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
		} else if open.Answer != "" && open.AnswerAfterLastTool && !open.StreamingStopPending && len(open.PendingCalls) == 0 && !st.partialTail {
			if err := commitOpen(); err != nil {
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

func extractClaudeToolUses(content any, stamp, cwd string) []pendingToolCall {
	blocks, ok := content.([]any)
	if !ok {
		return nil
	}
	var out []pendingToolCall
	for _, item := range blocks {
		b, ok := item.(jsonObject)
		if !ok || stringField(b, "type") != "tool_use" {
			continue
		}
		name := stringField(b, "name")
		callID := stringField(b, "id")
		if name == "" {
			continue
		}
		out = append(out, pendingToolCall{
			CallID:  callID,
			Name:    name,
			Params:  coerceParamsMap(b["input"]),
			EventAt: stamp,
			CWD:     cwd,
		})
	}
	return out
}

func consumeClaudeToolResults(st *streamState, content any, stamp string, endOff int64, fallbackCWD string, open *claudeOpenTurn) {
	blocks, ok := content.([]any)
	if !ok {
		return
	}
	for _, item := range blocks {
		b, ok := item.(jsonObject)
		if !ok || stringField(b, "type") != "tool_result" {
			continue
		}
		callID := stringField(b, "tool_use_id", "id")
		if callID == "" {
			continue
		}
		call, exists := open.PendingCalls[callID]
		if !exists {
			continue
		}
		delete(open.PendingCalls, callID)
		if isSelfCaptureTool(call.Name) {
			continue
		}
		resVal := b["content"]
		isErr := b["is_error"] == true
		var errMsg string
		if isErr {
			errMsg = truncateUTF8Bytes(extractBlockText(resVal, false), 1000)
		}
		status, classifiedErr := classifyToolResultStatus(agents.HostClaudeCode, call.Name, call.Params, resVal, isErr, errMsg)
		open.ToolSummaries = append(open.ToolSummaries, ToolCallSummary{
			CallID:   callID,
			ToolName: call.Name,
			Status:   status,
		})
		open.Traces = append(open.Traces, ParsedToolTrace{
			CallID:        callID,
			MessageID:     "tool:" + callID,
			ToolName:      call.Name,
			Params:        call.Params,
			Result:        resVal,
			Status:        status,
			ErrorMessage:  classifiedErr,
			EventAt:       cmp.Or(stamp, call.EventAt),
			EndByteOffset: endOff,
		})
		if isToolCallErrorForReadCandidate(call.Name, status, resVal) {
			open.SeenError = true
		} else if cand, ok := extractRawReadCandidate(call.Name, call.Params, cmp.Or(call.CWD, fallbackCWD), open.SeenError); ok {
			open.ReadCandidates = appendRawReadCandidate(open.ReadCandidates, cand)
		}
	}
}
