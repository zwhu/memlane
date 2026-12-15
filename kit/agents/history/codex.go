package history

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

type codexHeaderInfo struct {
	SessionID       string
	ParentSessionID string
	SubagentRole    string
	WorkspacePath   string
	StartedAt       string
	ForkPoint       string
	HasForkPoint    bool
}

type codexMetaEnvelope struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		ID             string          `json:"id"`
		CWD            string          `json:"cwd"`
		Timestamp      string          `json:"timestamp"`
		ParentThreadID string          `json:"parent_thread_id"`
		ThreadSource   string          `json:"thread_source"`
		ForkedFromID   string          `json:"forked_from_id"`
		HistoryMode    string          `json:"history_mode"`
		AgentPath      string          `json:"agent_path"`
		AgentNickname  string          `json:"agent_nickname"`
		SourceRaw      json.RawMessage `json:"source"`
		Source         struct {
			Subagent struct {
				ThreadSpawn struct {
					ParentThreadID string `json:"parent_thread_id"`
					AgentPath      string `json:"agent_path"`
					AgentNickname  string `json:"agent_nickname"`
					AgentRole      string `json:"agent_role"`
				} `json:"thread_spawn"`
			} `json:"subagent"`
		} `json:"-"`
	} `json:"payload"`
}

func scanCodexProfile(
	ctx context.Context,
	agentKind AgentKind,
	profileDir string,
	includeSubagent bool,
	wsFilter workspaceProbeFilter,
	seenFiles *agents.FileIdentitySet,
) ([]SourceFile, error) {
	sessionsRoot := filepath.Join(profileDir, "sessions")
	var jsonlCandidates []SourceFile
	err := walkRegularJSONLFiles(ctx, sessionsRoot, func(filePath, _ string) error {
		src, head, ok := inspectSourceHeader(filePath, seenFiles)
		if !ok {
			return nil
		}
		hdr := parseCodexHeaderBytes(head, filePath)
		if !includeSubagent && isNonBTWSubagent(hdr.ParentSessionID, hdr.SubagentRole) {
			return nil
		}
		if wsFilter.excludes(hdr.WorkspacePath) {
			return nil
		}
		src.AgentKind = agentKind
		src.ProfileDir = profileDir
		src.SessionIDHint = hdr.SessionID
		src.ParentSessionIDHint = hdr.ParentSessionID
		src.SubagentRoleHint = hdr.SubagentRole
		src.WorkspacePath = hdr.WorkspacePath
		src.StartedAtHint = hdr.StartedAt
		jsonlCandidates = append(jsonlCandidates, src)
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Read state_<N>.sqlite once to both enrich JSONL candidates and emit paginated SQLite thread sources.
	var stateRows []codexStateThreadRow
	if stateDB := agents.LatestVersionedSQLite(profileDir, "state_"); stateDB != "" && verifyNoSymlinkBetween(profileDir, stateDB) == nil {
		rows, stateErr := readCodexStateThreads(ctx, stateDB)
		if stateErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		} else {
			stateRows = rows
		}
	}

	if len(jsonlCandidates) > 0 && len(stateRows) > 0 {
		byID := make(map[string]codexStateThreadRow, len(stateRows))
		for _, r := range stateRows {
			byID[r.ID] = r
		}
		filtered := jsonlCandidates[:0]
		for _, c := range jsonlCandidates {
			if row, found := byID[c.SessionIDHint]; found {
				if title := cmp.Or(strings.TrimSpace(row.Name), strings.TrimSpace(row.Title)); title != "" {
					c.TitleHint = title
				}
				if c.WorkspacePath == "" {
					c.WorkspacePath = cleanAbsPath(row.CWD)
				}
				if c.ParentSessionIDHint == "" {
					parentID, subRole := resolveCodexSQLiteLineage(row)
					if parentID != "" {
						c.ParentSessionIDHint = parentID
						c.SubagentRoleHint = cmp.Or(c.SubagentRoleHint, subRole)
					}
				}
				if !includeSubagent && isNonBTWSubagent(c.ParentSessionIDHint, c.SubagentRoleHint) {
					continue
				}
				if wsFilter.excludes(c.WorkspacePath) {
					continue
				}
			}
			filtered = append(filtered, c)
		}
		jsonlCandidates = filtered
	}

	sqliteSources, sqlErr := buildCodexPaginatedSQLiteSources(ctx, agentKind, profileDir, includeSubagent, wsFilter, stateRows)
	if sqlErr != nil {
		return nil, sqlErr
	}
	// Emit paginated SQLite sources before JSONL sources so historical turns precede continued JSONL turns.
	out := make([]SourceFile, 0, len(sqliteSources)+len(jsonlCandidates))
	out = append(out, sqliteSources...)
	out = append(out, jsonlCandidates...)
	return out, nil
}

func parseCodexHeaderBytes(head []byte, filePath string) codexHeaderInfo {
	out := codexHeaderInfo{
		SessionID: stemSessionID(filePath),
	}
	linesChecked := 0
	for line := range bytes.SplitSeq(head, []byte{'\n'}) {
		if linesChecked >= 16 {
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		linesChecked++
		var meta codexMetaEnvelope
		if json.Unmarshal(trimmed, &meta) != nil {
			continue
		}
		if out.StartedAt == "" {
			out.StartedAt = normalizeTimestamp(cmp.Or(meta.Payload.Timestamp, meta.Timestamp))
		}
		switch meta.Type {
		case "session_meta":
			applyCodexSessionMeta(&out, meta)
		case "turn_context":
			if out.WorkspacePath == "" {
				out.WorkspacePath = cleanAbsPath(meta.Payload.CWD)
			}
		}
		if out.WorkspacePath != "" && out.SessionID != "" && meta.Type == "session_meta" {
			break
		}
	}
	return out
}

func applyCodexSessionMeta(out *codexHeaderInfo, meta codexMetaEnvelope) {
	trimmedSource := bytes.TrimSpace(meta.Payload.SourceRaw)
	if len(trimmedSource) > 0 && trimmedSource[0] == '{' {
		_ = json.Unmarshal(trimmedSource, &meta.Payload.Source)
	}
	if id := strings.TrimSpace(meta.Payload.ID); id != "" {
		out.SessionID = id
	}
	if cwd := cleanAbsPath(meta.Payload.CWD); cwd != "" {
		out.WorkspacePath = cwd
	}
	if stamp := normalizeTimestamp(cmp.Or(meta.Payload.Timestamp, meta.Timestamp)); stamp != "" {
		out.StartedAt = stamp
	}

	spawn := meta.Payload.Source.Subagent.ThreadSpawn
	isSub := meta.Payload.ThreadSource == "subagent" || strings.TrimSpace(spawn.ParentThreadID) != ""
	if isSub {
		parent := cmp.Or(strings.TrimSpace(meta.Payload.ParentThreadID), strings.TrimSpace(spawn.ParentThreadID))
		if parent != "" && !strings.EqualFold(parent, out.SessionID) {
			out.ParentSessionID = parent
			out.SubagentRole = resolveCodexSubagentRole(meta, spawn.AgentRole, spawn.AgentPath, spawn.AgentNickname)
		}
	} else if meta.Payload.ThreadSource == "tui_side_chat" &&
		isUUID(out.SessionID) &&
		strings.TrimSpace(meta.Payload.ID) == out.SessionID &&
		isUUID(meta.Payload.ForkedFromID) &&
		!strings.EqualFold(meta.Payload.ForkedFromID, out.SessionID) {
		out.ParentSessionID = strings.TrimSpace(meta.Payload.ForkedFromID)
		out.SubagentRole = "btw"
	}

	if strings.TrimSpace(meta.Payload.ForkedFromID) != "" &&
		!strings.EqualFold(strings.TrimSpace(meta.Payload.HistoryMode), "paginated") {
		if fp := normalizeTimestamp(cmp.Or(meta.Payload.Timestamp, meta.Timestamp)); fp != "" {
			out.ForkPoint = fp
			out.HasForkPoint = true
		}
	}
}

func resolveCodexSubagentRole(meta codexMetaEnvelope, spawnRole, spawnPath, spawnNickname string) string {
	var candidates []string
	if r := strings.TrimSpace(spawnRole); r != "" && !strings.EqualFold(r, "default") {
		candidates = append(candidates, r)
	}
	if r := codexAgentPathLeaf(cmp.Or(meta.Payload.AgentPath, spawnPath)); r != "" {
		candidates = append(candidates, r)
	}
	if r := strings.TrimSpace(cmp.Or(meta.Payload.AgentNickname, spawnNickname)); r != "" {
		candidates = append(candidates, r)
	}
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c != "" && !strings.EqualFold(c, "btw") && isValidRoleName(c) {
			return c
		}
	}
	return "subagent"
}

func codexAgentPathLeaf(rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	base := filepath.Base(strings.TrimRight(rawPath, "/"))
	if base == "" || base == "." || base == "/" || base == "root" {
		return ""
	}
	return base
}

type pendingToolCall struct {
	CallID  string
	Name    string
	Params  map[string]any
	EventAt string
	CWD     string
}

type codexOpenTurn struct {
	StartOff            int64
	PromptRole          string
	Question            string
	Answer              string
	PromptAt            string
	AnswerAt            string
	TurnID              string
	ItemID              string
	AnswerEndOff        int64
	AnswerAfterLastTool bool
	CommentaryOnly      bool
	Interrupted         bool
	SeenError           bool
	PendingCalls        map[string]pendingToolCall
	ToolSummaries       []ToolCallSummary
	Traces              []ParsedToolTrace
	ReadCandidates      []RawReadCandidate
}

func parseCodexStream(st *streamState) error {
	hdr := parseCodexHeaderBytes(st.headBytes, st.src.SourcePath)
	st.initMeta(hdr.SessionID, hdr.ParentSessionID, hdr.SubagentRole, hdr.WorkspacePath, st.src.TitleHint, hdr.StartedAt)

	lr, err := st.newReader()
	if err != nil {
		return err
	}

	var (
		open                 *codexOpenTurn
		currentCWD           = cmp.Or(st.currentCWD, st.meta.WorkspacePath)
		trailingPendingCalls = make(map[string]pendingToolCall)
		trailingSeenError    bool
	)

	commitOpen := func(endOff int64) error {
		if open == nil {
			return nil
		}
		defer func() { open = nil }()
		st.committedCWD = cmp.Or(currentCWD, st.meta.WorkspacePath)
		if open.Interrupted || open.Answer == "" {
			st.appendTrailingReadCandidates(open.ReadCandidates)
			return st.emitTraces(open.Traces)
		}
		question := open.Question
		promptRole := cmp.Or(open.PromptRole, PromptRoleUser)
		if question == "" && isNonBTWSubagent(st.meta.ParentSessionID, st.meta.SubagentRole) {
			question = "[Codex Subagent · " + cmp.Or(st.meta.SubagentRole, "subagent") + "]"
			promptRole = PromptRoleSystem
		}
		if question == "" {
			st.appendTrailingReadCandidates(open.ReadCandidates)
			return st.emitTraces(open.Traces)
		}
		msgID := codexTurnMessageID(st.meta.SessionID, open.TurnID, open.ItemID, open.PromptAt, question, open.Answer)
		if endOff <= 0 {
			endOff = open.AnswerEndOff
		}
		turn := ParsedTurn{
			TurnID:            open.TurnID,
			MessageID:         msgID,
			PromptRole:        promptRole,
			Question:          question,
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

	startPrompt := func(role, text, stamp, turnID, itemID string, startOff int64) error {
		if text == "" {
			return nil
		}
		if open != nil {
			if !open.Interrupted && open.Answer == "" && normalizeWhitespace(open.Question) == normalizeWhitespace(text) {
				open.PromptAt = cmp.Or(open.PromptAt, stamp)
				open.TurnID = cmp.Or(open.TurnID, turnID)
				open.ItemID = cmp.Or(open.ItemID, itemID)
				if role == PromptRoleSystem && open.PromptRole == "" {
					open.PromptRole = role
				}
				return nil
			}
			if !open.Interrupted && open.Answer != "" && open.AnswerAfterLastTool && !open.CommentaryOnly && len(open.PendingCalls) == 0 {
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
		st.openTurnPreCWD = cmp.Or(currentCWD, st.meta.WorkspacePath)
		trailingSeenError = false
		open = &codexOpenTurn{
			StartOff:     startOff,
			PromptRole:   role,
			Question:     text,
			PromptAt:     stamp,
			TurnID:       turnID,
			ItemID:       itemID,
			PendingCalls: make(map[string]pendingToolCall),
		}
		return nil
	}

	recordAnswer := func(text, stamp, turnID string, startOff, endOff int64, commentary bool) {
		if text == "" {
			return
		}
		if open == nil {
			if !isNonBTWSubagent(st.meta.ParentSessionID, st.meta.SubagentRole) || st.nextTurnIndex > 0 {
				return
			}
			st.openTurnPreCWD = cmp.Or(currentCWD, st.meta.WorkspacePath)
			open = &codexOpenTurn{
				StartOff:     startOff,
				PromptRole:   PromptRoleSystem,
				PendingCalls: make(map[string]pendingToolCall),
			}
		}
		if open.Interrupted {
			return
		}
		if commentary && open.Answer != "" && !open.CommentaryOnly && open.AnswerAfterLastTool {
			return
		}
		open.Answer = text
		open.AnswerAt = cmp.Or(stamp, open.AnswerAt)
		open.TurnID = cmp.Or(open.TurnID, turnID)
		open.AnswerEndOff = endOff
		open.AnswerAfterLastTool = !commentary
		open.CommentaryOnly = commentary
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

		recType := stringField(rec, "type")
		switch recType {
		case "session_meta":
			var meta codexMetaEnvelope
			if json.Unmarshal(line.raw, &meta) == nil {
				applyCodexSessionMeta(&hdr, meta)
				if st.meta.WorkspacePath == "" && hdr.WorkspacePath != "" {
					st.meta.WorkspacePath = hdr.WorkspacePath
				}
				if currentCWD == "" && hdr.WorkspacePath != "" {
					currentCWD = hdr.WorkspacePath
					st.currentCWD = currentCWD
					if open == nil {
						st.committedCWD = currentCWD
					}
				}
				if st.meta.ParentSessionID == "" && hdr.ParentSessionID != "" {
					st.meta.ParentSessionID = hdr.ParentSessionID
					st.meta.SubagentRole = hdr.SubagentRole
				}
			}
			continue
		case "turn_context":
			if payload, _ := rec["payload"].(jsonObject); payload != nil {
				if cwd := cleanAbsPath(stringField(payload, "cwd")); cwd != "" {
					currentCWD = cwd
					st.currentCWD = cwd
					if open == nil {
						st.committedCWD = cwd
					}
					if st.meta.WorkspacePath == "" {
						st.meta.WorkspacePath = cwd
					}
				}
			}
			continue
		case "event_msg", "response_item":
		default:
			continue
		}

		payload, _ := rec["payload"].(jsonObject)
		if payload == nil {
			continue
		}
		rawStamp := stringField(rec, "timestamp")
		if recType == "event_msg" {
			if msStamp := unixMillisTimestamp(payload["completed_at_ms"]); msStamp != "" {
				rawStamp = msStamp
			}
		}
		normStamp := normalizeTimestamp(rawStamp)
		if hdr.HasForkPoint && normStamp != "" && timestampBefore(normStamp, hdr.ForkPoint) {
			continue
		}
		st.observeTime(normStamp)

		if recType == "response_item" {
			itemKind := stringField(payload, "type")
			switch itemKind {
			case "agent_message":
				promptText := extractCodexAgentMessagePrompt(payload)
				if promptText == "" {
					continue
				}
				turnID := stringField(payload, "turn_id")
				if passthrough, ok := payload["internal_chat_message_metadata_passthrough"].(jsonObject); ok {
					turnID = cmp.Or(stringField(passthrough, "turn_id"), turnID)
				}
				if err := startPrompt(PromptRoleSystem, promptText, normStamp, turnID, "", line.startOff); err != nil {
					return err
				}
			case "", "message":
				switch stringField(payload, "role") {
				case "user":
					text := extractBlockText(payload["content"], false)
					if text == "" && !hasToolResultBlock(payload["content"]) {
						text = transcriptMediaPlaceholder(payload["content"])
					}
					if text != "" && !hasAnyPrefix(text, codexInjectedPrefixes) && !hasAnyPrefix(text, nonRequestPrefixes) {
						if err := startPrompt(PromptRoleUser, text, normStamp, "", "", line.startOff); err != nil {
							return err
						}
					}
				case "assistant":
					ans := extractBlockText(payload["content"], true)
					recordAnswer(ans, normStamp, "", line.startOff, line.endOff, false)
				}
			case "function_call", "custom_tool_call":
				callID := stringField(payload, "call_id", "id")
				name := stringField(payload, "name")
				if name == "" {
					continue
				}
				rawArgs := payload["arguments"]
				if rawArgs == nil {
					rawArgs = payload["input"]
				}
				callCWD := cmp.Or(currentCWD, st.meta.WorkspacePath)
				if open == nil && isNonBTWSubagent(st.meta.ParentSessionID, st.meta.SubagentRole) && st.nextTurnIndex == 0 {
					st.openTurnPreCWD = callCWD
					open = &codexOpenTurn{
						StartOff:     line.startOff,
						PromptRole:   PromptRoleSystem,
						PendingCalls: make(map[string]pendingToolCall),
					}
				}
				if open != nil && !open.Interrupted {
					open.AnswerAfterLastTool = false
					if callID != "" {
						open.PendingCalls[callID] = pendingToolCall{
							CallID:  callID,
							Name:    name,
							Params:  coerceParamsMap(rawArgs),
							EventAt: normStamp,
							CWD:     callCWD,
						}
					}
				} else if open == nil && callID != "" {
					trailingPendingCalls[callID] = pendingToolCall{
						CallID:  callID,
						Name:    name,
						Params:  coerceParamsMap(rawArgs),
						EventAt: normStamp,
						CWD:     callCWD,
					}
				}
			case "function_call_output", "custom_tool_call_output":
				callID := stringField(payload, "call_id", "id")
				if callID == "" {
					continue
				}
				if open == nil {
					call, exists := trailingPendingCalls[callID]
					if !exists {
						continue
					}
					delete(trailingPendingCalls, callID)
					if isSelfCaptureTool(call.Name) {
						continue
					}
					output := decodeMaybeJSONValue(payload["output"])
					status, _ := classifyToolResultStatus(st.src.AgentKind, call.Name, call.Params, output, false, "")
					if isToolCallErrorForReadCandidate(call.Name, status, output) {
						trailingSeenError = true
					} else if cand, ok := extractRawReadCandidate(call.Name, call.Params, cmp.Or(call.CWD, currentCWD, st.meta.WorkspacePath), trailingSeenError); ok {
						st.appendTrailingReadCandidates([]RawReadCandidate{cand})
					}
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
				output := decodeMaybeJSONValue(payload["output"])
				status, errMsg := classifyToolResultStatus(st.src.AgentKind, call.Name, call.Params, output, false, "")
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
					Result:        output,
					Status:        status,
					ErrorMessage:  errMsg,
					EventAt:       cmp.Or(normStamp, call.EventAt),
					EndByteOffset: line.endOff,
				})
				if isToolCallErrorForReadCandidate(call.Name, status, output) {
					open.SeenError = true
				} else if cand, ok := extractRawReadCandidate(call.Name, call.Params, cmp.Or(call.CWD, currentCWD, st.meta.WorkspacePath), open.SeenError); ok {
					open.ReadCandidates = appendRawReadCandidate(open.ReadCandidates, cand)
				}
			}
			continue
		}

		// recType == "event_msg"
		turnID := stringField(payload, "turn_id")
		switch stringField(payload, "type") {
		case "user_message":
			text := cmp.Or(stringField(payload, "message", "text"), extractBlockText(payload["content"], false))
			if text == "" {
				text = payloadMediaPlaceholder(payload)
			}
			if text != "" && !hasAnyPrefix(text, nonRequestPrefixes) {
				if err := startPrompt(PromptRoleUser, text, normStamp, turnID, "", line.startOff); err != nil {
					return err
				}
			}
		case "agent_message":
			ans := cmp.Or(stringField(payload, "message", "text"), extractBlockText(payload["content"], true))
			recordAnswer(ans, normStamp, turnID, line.startOff, line.endOff, false)
		case "item_completed":
			item, _ := payload["item"].(jsonObject)
			if item == nil {
				continue
			}
			switch stringField(item, "type") {
			case "UserMessage":
				text := cmp.Or(extractBlockText(item["content"], false), transcriptMediaPlaceholder(item["content"]))
				if text != "" && !hasAnyPrefix(text, nonRequestPrefixes) {
					if err := startPrompt(PromptRoleUser, text, normStamp, turnID, stringField(item, "id"), line.startOff); err != nil {
						return err
					}
				}
			case "AgentMessage":
				commentary := strings.EqualFold(stringField(item, "phase"), "commentary")
				recordAnswer(extractBlockText(item["content"], true), normStamp, turnID, line.startOff, line.endOff, commentary)
			}
		case "task_complete":
			ans := stringField(payload, "last_agent_message")
			doneStamp := cmp.Or(normalizeTimestamp(stringField(rec, "timestamp")), normStamp)
			if ans != "" {
				recordAnswer(ans, doneStamp, turnID, line.startOff, line.endOff, false)
			} else if open != nil && !open.Interrupted && open.Answer != "" {
				open.TurnID = cmp.Or(open.TurnID, turnID)
				open.AnswerAt = cmp.Or(open.AnswerAt, doneStamp)
				open.AnswerEndOff = line.endOff
				open.AnswerAfterLastTool = true
				open.CommentaryOnly = false
			}
			if open != nil && !open.Interrupted && open.Answer != "" {
				if err := commitOpen(line.endOff); err != nil {
					return err
				}
			}
		case "turn_aborted":
			if open != nil {
				open.Interrupted = true
				st.appendTrailingReadCandidates(open.ReadCandidates)
				open.ReadCandidates = nil
				if err := st.emitTraces(open.Traces); err != nil {
					return err
				}
				open.Traces = nil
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
		} else if open.Answer != "" && open.AnswerAfterLastTool && !open.CommentaryOnly && len(open.PendingCalls) == 0 && !st.partialTail {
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

func codexTurnMessageID(sessionID, turnID, itemID, promptAt, question, answer string) string {
	if strings.TrimSpace(turnID) != "" {
		return strings.TrimSpace(turnID)
	}
	if strings.TrimSpace(itemID) != "" {
		return "turn:" + strings.TrimSpace(itemID)
	}
	return hashedTurnID(sessionID, promptAt, question, answer)
}

func extractCodexAgentMessagePrompt(payload jsonObject) string {
	blocks, _ := payload["content"].([]any)
	var parts []string
	hasEncrypted := false
	for _, block := range blocks {
		b, _ := block.(jsonObject)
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

func decodeMaybeJSONValue(raw any) any {
	s, ok := raw.(string)
	if !ok {
		return raw
	}
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var parsed any
		if dec.Decode(&parsed) == nil {
			return parsed
		}
	}
	return s
}
