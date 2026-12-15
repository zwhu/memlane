package history

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

const sqliteThreadSourceSep = "#thread="

func splitSQLiteThreadSourcePath(sourcePath string) (dbPath, threadID string, ok bool) {
	rawDB, rawThread, found := strings.Cut(sourcePath, sqliteThreadSourceSep)
	if !found {
		return "", "", false
	}
	rawDB = strings.TrimSpace(rawDB)
	rawThread = strings.TrimSpace(rawThread)
	if rawDB == "" || rawThread == "" || !filepath.IsAbs(rawDB) {
		return "", "", false
	}
	return filepath.Clean(rawDB), rawThread, true
}

type codexStateThreadRow struct {
	ID            string
	CWD           string
	Title         string
	Name          string
	CreatedAt     string
	UpdatedAtMS   int64
	SourceRaw     string
	ThreadSource  string
	AgentRole     string
	AgentPath     string
	AgentNickname string
	ForkedFromID  string
	ParentID      string
}

func buildCodexPaginatedSQLiteSources(
	ctx context.Context,
	agentKind AgentKind,
	profileDir string,
	includeSubagent bool,
	wsFilter workspaceProbeFilter,
	rows []codexStateThreadRow,
) ([]SourceFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	historyDB := agents.LatestVersionedSQLite(profileDir, "thread_history_")
	if historyDB == "" || verifyNoSymlinkBetween(profileDir, historyDB) != nil {
		return nil, nil
	}
	histInfo, err := os.Lstat(historyDB)
	if err != nil || !histInfo.Mode().IsRegular() {
		return nil, nil
	}
	cleanHistoryDB := filepath.Clean(historyDB)
	dev, ino := statDeviceInode(histInfo)
	fallbackMtimeNS := histInfo.ModTime().UnixNano()

	// Never open thread_history_<N>.sqlite during ScanSources; rows came solely from state_<N>.sqlite.
	var out []SourceFile
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if row.ID == "" {
			continue
		}
		parentID, subRole := resolveCodexSQLiteLineage(row)
		if !includeSubagent && isNonBTWSubagent(parentID, subRole) {
			continue
		}
		cwd := cleanAbsPath(row.CWD)
		if wsFilter.excludes(cwd) {
			continue
		}
		title := cmp.Or(strings.TrimSpace(row.Name), strings.TrimSpace(row.Title))
		updatedMS := row.UpdatedAtMS
		mtimeNS := fallbackMtimeNS
		fileSize := int64(1)
		if updatedMS > 0 {
			mtimeNS = updatedMS * int64(time.Millisecond)
			fileSize = updatedMS
		}
		headFP := agents.SHA256Hex([]byte(fmt.Sprintf("codex_thread_history:v1:%s:%d:%s", row.ID, updatedMS, title)))

		out = append(out, SourceFile{
			AgentKind:           agentKind,
			ProfileDir:          profileDir,
			SourcePath:          cleanHistoryDB + sqliteThreadSourceSep + row.ID,
			AuxFullPath:         cleanHistoryDB,
			Device:              dev,
			Inode:               ino,
			FileSize:            fileSize,
			MtimeNS:             mtimeNS,
			HeadFingerprint:     headFP,
			SessionIDHint:       row.ID,
			ParentSessionIDHint: parentID,
			SubagentRoleHint:    subRole,
			TitleHint:           title,
			WorkspacePath:       cwd,
			StartedAtHint:       row.CreatedAt,
		})
	}
	return out, nil
}

func readCodexStateThreads(ctx context.Context, stateDBPath string) ([]codexStateThreadRow, error) {
	return agents.ReadHostSessionDB(stateDBPath, func(db *sql.DB) ([]codexStateThreadRow, error) {
		cols, err := sqliteTableColumns(ctx, db, "threads")
		if err != nil || !slices.Contains(cols, "id") {
			return nil, err
		}
		colExpr := func(name string) string {
			if slices.Contains(cols, name) {
				return "coalesce(cast(" + name + " as text), '')"
			}
			return "''"
		}
		updatedExpr := "''"
		switch {
		case slices.Contains(cols, "updated_at_ms"):
			updatedExpr = "coalesce(cast(updated_at_ms as text), '')"
		case slices.Contains(cols, "updated_at"):
			updatedExpr = "coalesce(cast(updated_at as text), '')"
		}
		createdExpr := "''"
		switch {
		case slices.Contains(cols, "created_at_ms"):
			createdExpr = "coalesce(cast(created_at_ms as text), '')"
		case slices.Contains(cols, "created_at"):
			createdExpr = "coalesce(cast(created_at as text), '')"
		}

		// Load optional parent edges from thread_spawn_edges if present.
		parentByChild := make(map[string]string)
		var edgeTable string
		if db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='thread_spawn_edges'`).Scan(&edgeTable) == nil && edgeTable != "" {
			if eRows, eErr := db.QueryContext(ctx, `SELECT coalesce(parent_thread_id,''), coalesce(child_thread_id,'') FROM thread_spawn_edges`); eErr == nil {
				for eRows.Next() {
					var p, c string
					if eRows.Scan(&p, &c) == nil {
						p, c = strings.TrimSpace(p), strings.TrimSpace(c)
						if p != "" && c != "" && !strings.EqualFold(p, c) {
							parentByChild[c] = p
						}
					}
				}
				_ = eRows.Close()
			}
		}

		query := fmt.Sprintf(
			`SELECT coalesce(id,''), %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM threads`,
			colExpr("cwd"),
			colExpr("title"),
			colExpr("name"),
			createdExpr,
			updatedExpr,
			colExpr("source"),
			colExpr("thread_source"),
			colExpr("agent_role"),
			colExpr("agent_path"),
			colExpr("agent_nickname"),
			colExpr("forked_from_id"),
		)
		sqlRows, err := db.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer sqlRows.Close()

		var out []codexStateThreadRow
		for sqlRows.Next() {
			var r codexStateThreadRow
			var rawCreated, rawUpdated string
			if err := sqlRows.Scan(
				&r.ID, &r.CWD, &r.Title, &r.Name, &rawCreated, &rawUpdated,
				&r.SourceRaw, &r.ThreadSource, &r.AgentRole, &r.AgentPath, &r.AgentNickname, &r.ForkedFromID,
			); err != nil {
				return nil, err
			}
			r.ID = strings.TrimSpace(r.ID)
			if r.ID == "" {
				continue
			}
			r.CWD = strings.TrimSpace(r.CWD)
			r.Title = strings.TrimSpace(r.Title)
			r.Name = strings.TrimSpace(r.Name)
			r.SourceRaw = strings.TrimSpace(r.SourceRaw)
			r.ThreadSource = strings.TrimSpace(r.ThreadSource)
			r.AgentRole = strings.TrimSpace(r.AgentRole)
			r.AgentPath = strings.TrimSpace(r.AgentPath)
			r.AgentNickname = strings.TrimSpace(r.AgentNickname)
			r.ForkedFromID = strings.TrimSpace(r.ForkedFromID)
			r.CreatedAt = parseSQLiteTimestampRFC3339(rawCreated)
			r.UpdatedAtMS = parseSQLiteTimestampMillis(rawUpdated)
			r.ParentID = parentByChild[r.ID]
			out = append(out, r)
		}
		return out, sqlRows.Err()
	})
}

func resolveCodexSQLiteLineage(row codexStateThreadRow) (parentID, role string) {
	var spawn struct {
		Subagent struct {
			ThreadSpawn struct {
				ParentThreadID string `json:"parent_thread_id"`
				AgentPath      string `json:"agent_path"`
				AgentNickname  string `json:"agent_nickname"`
				AgentRole      string `json:"agent_role"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if strings.HasPrefix(row.SourceRaw, "{") {
		_ = json.Unmarshal([]byte(row.SourceRaw), &spawn)
	}
	ts := spawn.Subagent.ThreadSpawn
	isSub := row.ThreadSource == "subagent" || row.ParentID != "" || strings.TrimSpace(ts.ParentThreadID) != ""
	if isSub {
		parent := cmp.Or(row.ParentID, strings.TrimSpace(ts.ParentThreadID))
		if parent != "" && !strings.EqualFold(parent, row.ID) {
			var meta codexMetaEnvelope
			meta.Payload.AgentPath = row.AgentPath
			meta.Payload.AgentNickname = row.AgentNickname
			return parent, resolveCodexSubagentRole(meta, cmp.Or(row.AgentRole, ts.AgentRole), ts.AgentPath, ts.AgentNickname)
		}
	} else if row.ThreadSource == "tui_side_chat" && isUUID(row.ID) && isUUID(row.ForkedFromID) && !strings.EqualFold(row.ForkedFromID, row.ID) {
		return row.ForkedFromID, "btw"
	}
	return "", ""
}

func parseSQLiteTimestampMillis(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		if n >= 1_000_000_000_000 {
			return n
		}
		return n * 1000
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC().UnixMilli()
	}
	return 0
}

func parseSQLiteTimestampRFC3339(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if norm := normalizeTimestamp(raw); norm != "" {
		return norm
	}
	if ms := parseSQLiteTimestampMillis(raw); ms > 0 {
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
	}
	return ""
}

type sqliteTurnRow struct {
	TurnID           string
	Status           string
	FinalAgentItemID string
	StartedAt        string
	CompletedAt      string
}

type sqliteItemRow struct {
	TurnID    string
	ItemID    string
	ItemType  string
	Payload   string
	CreatedAt string
}

func parseCodexSQLiteThread(
	ctx context.Context,
	src SourceFile,
	dbPath string,
	threadID string,
	opts ParseOptions,
	cb ParseCallbacks,
) (ParseResult, error) {
	f, info, err := openRegularNoFollow(dbPath)
	if err != nil {
		return ParseResult{}, err
	}
	dev, ino := statDeviceInode(info)
	_ = f.Close()

	kind := NormalizeAgentKind(src.AgentKind)
	meta := ParsedSessionMeta{
		AgentKind:       kind,
		SessionID:       cmp.Or(strings.TrimSpace(src.SessionIDHint), threadID),
		ParentSessionID: strings.TrimSpace(src.ParentSessionIDHint),
		SubagentRole:    strings.TrimSpace(src.SubagentRoleHint),
		WorkspacePath:   cleanAbsPath(src.WorkspacePath),
		HostTitle:       strings.TrimSpace(src.TitleHint),
		StartedAt:       normalizeTimestamp(src.StartedAtHint),
	}
	if strings.EqualFold(meta.ParentSessionID, meta.SessionID) {
		meta.ParentSessionID = ""
		meta.SubagentRole = ""
	}

	type loadedThread struct {
		turns []sqliteTurnRow
		items []sqliteItemRow
	}
	loaded, err := agents.ReadHostSessionDB(dbPath, func(db *sql.DB) (loadedThread, error) {
		var res loadedThread

		turnCols, err := sqliteTableColumns(ctx, db, "thread_turns")
		if err != nil || len(turnCols) == 0 {
			return res, err
		}
		tCol := func(names ...string) string {
			for _, n := range names {
				if slices.Contains(turnCols, n) {
					return "coalesce(cast(" + n + " as text), '')"
				}
			}
			return "''"
		}
		turnOrder := "rowid ASC"
		switch {
		case slices.Contains(turnCols, "turn_ordinal"):
			turnOrder = "turn_ordinal ASC, rowid ASC"
		case slices.Contains(turnCols, "ordinal"):
			turnOrder = "ordinal ASC, rowid ASC"
		}
		turnQuery := fmt.Sprintf(
			`SELECT %s, %s, %s, %s, %s FROM thread_turns WHERE thread_id = ? ORDER BY %s`,
			tCol("turn_id", "id"),
			tCol("status"),
			tCol("final_agent_item_id"),
			tCol("started_at_ms", "started_at", "created_at_ms", "created_at"),
			tCol("completed_at_ms", "completed_at", "updated_at_ms", "updated_at"),
			turnOrder,
		)
		tRows, err := db.QueryContext(ctx, turnQuery, threadID)
		if err != nil {
			return res, err
		}
		defer tRows.Close()
		for tRows.Next() {
			var tr sqliteTurnRow
			var rawStart, rawEnd string
			if err := tRows.Scan(&tr.TurnID, &tr.Status, &tr.FinalAgentItemID, &rawStart, &rawEnd); err != nil {
				return res, err
			}
			tr.TurnID = strings.TrimSpace(tr.TurnID)
			tr.Status = strings.TrimSpace(tr.Status)
			tr.FinalAgentItemID = strings.TrimSpace(tr.FinalAgentItemID)
			tr.StartedAt = parseSQLiteTimestampRFC3339(rawStart)
			tr.CompletedAt = parseSQLiteTimestampRFC3339(rawEnd)
			res.turns = append(res.turns, tr)
		}
		if err := tRows.Err(); err != nil {
			return res, err
		}

		itemCols, err := sqliteTableColumns(ctx, db, "thread_items")
		if err != nil || len(itemCols) == 0 {
			return res, err
		}
		iCol := func(names ...string) string {
			for _, n := range names {
				if slices.Contains(itemCols, n) {
					return "coalesce(cast(" + n + " as text), '')"
				}
			}
			return "''"
		}
		var orderParts []string
		if slices.Contains(itemCols, "rollout_ordinal") {
			orderParts = append(orderParts, "rollout_ordinal ASC")
		}
		if slices.Contains(itemCols, "updated_at_ordinal") {
			orderParts = append(orderParts, "updated_at_ordinal ASC")
		}
		orderParts = append(orderParts, "rowid ASC")

		itemQuery := fmt.Sprintf(
			`SELECT %s, %s, %s, %s, %s FROM thread_items WHERE thread_id = ? ORDER BY %s`,
			iCol("turn_id"),
			iCol("item_id", "id"),
			iCol("item_type", "type"),
			iCol("payload_json", "item_json", "payload", "data"),
			iCol("created_at_ms", "created_at", "updated_at_ms", "updated_at"),
			strings.Join(orderParts, ", "),
		)
		iRows, err := db.QueryContext(ctx, itemQuery, threadID)
		if err != nil {
			return res, err
		}
		defer iRows.Close()
		for iRows.Next() {
			var it sqliteItemRow
			var rawTS string
			if err := iRows.Scan(&it.TurnID, &it.ItemID, &it.ItemType, &it.Payload, &rawTS); err != nil {
				return res, err
			}
			it.TurnID = strings.TrimSpace(it.TurnID)
			it.ItemID = strings.TrimSpace(it.ItemID)
			it.ItemType = strings.TrimSpace(it.ItemType)
			it.CreatedAt = parseSQLiteTimestampRFC3339(rawTS)
			res.items = append(res.items, it)
		}
		return res, iRows.Err()
	})
	if err != nil {
		return ParseResult{}, err
	}

	itemsByTurn := make(map[string][]sqliteItemRow, len(loaded.turns))
	for _, it := range loaded.items {
		itemsByTurn[it.TurnID] = append(itemsByTurn[it.TurnID], it)
	}

	var (
		metaEmitted    bool
		nextTurnIndex  int
		nextTraceIndex int
		lastMessageID  string
		lastEventAt    string
		hasOpenTurn    bool
		diag           ParseDiagnostics
	)
	emitMeta := func() error {
		if metaEmitted {
			return nil
		}
		metaEmitted = true
		if cb.OnMeta != nil {
			return cb.OnMeta(meta)
		}
		return nil
	}
	observeTime := func(ts string) {
		if ts == "" {
			return
		}
		if meta.StartedAt == "" || timestampBefore(ts, meta.StartedAt) {
			meta.StartedAt = ts
		}
		meta.LastEventAt = maxTimestamp(meta.LastEventAt, ts)
		lastEventAt = maxTimestamp(lastEventAt, ts)
	}

	for _, turn := range loaded.turns {
		if err := ctx.Err(); err != nil {
			return ParseResult{}, err
		}
		diag.LinesRead++
		seenError := false
		if !strings.EqualFold(turn.Status, "completed") {
			hasOpenTurn = true
			for _, it := range itemsByTurn[turn.TurnID] {
				var obj jsonObject
				if trimmed := strings.TrimSpace(it.Payload); trimmed != "" {
					if !decodeJSONObjectInto(trimmed, &obj) {
						continue
					}
				}
				if obj == nil {
					obj = jsonObject{}
				}
				itemType := strings.ToLower(strings.TrimSpace(cmp.Or(it.ItemType, stringField(obj, "type"))))
				switch itemType {
				case "commandexecution", "filechange", "mcptoolcall", "dynamictoolcall", "collabagenttoolcall":
					tr, _, ok := parseSQLiteCodexToolItem(kind, itemType, it, obj)
					if !ok || !isSQLiteToolItemCompleted(obj, tr) {
						continue
					}
					if isToolCallErrorForReadCandidate(tr.ToolName, tr.Status, tr.Result) {
						seenError = true
						continue
					}
					if cand, ok := extractRawReadCandidate(tr.ToolName, tr.Params, meta.WorkspacePath, seenError); ok {
						meta.TrailingReadCandidates = appendRawReadCandidate(meta.TrailingReadCandidates, cand)
					}
				}
			}
			continue
		}
		observeTime(turn.StartedAt)
		observeTime(turn.CompletedAt)

		turnItems := itemsByTurn[turn.TurnID]
		var (
			question       string
			promptRole     = PromptRoleUser
			promptAt       = turn.StartedAt
			finalAnswer    string
			fallbackAns    string
			answerAt       = turn.CompletedAt
			toolSummaries  []ToolCallSummary
			traces         []ParsedToolTrace
			readCandidates []RawReadCandidate
		)

		for _, it := range turnItems {
			observeTime(it.CreatedAt)
			var obj jsonObject
			if trimmed := strings.TrimSpace(it.Payload); trimmed != "" {
				if !decodeJSONObjectInto(trimmed, &obj) {
					diag.MalformedLinesSkipped++
					continue
				}
			}
			if obj == nil {
				obj = jsonObject{}
			}

			itemType := strings.ToLower(strings.TrimSpace(cmp.Or(it.ItemType, stringField(obj, "type"))))
			switch itemType {
			case "usermessage":
				txt := extractSQLiteUserMessageText(obj)
				if txt != "" && !hasAnyPrefix(txt, codexInjectedPrefixes) && !hasAnyPrefix(txt, nonRequestPrefixes) {
					if question == "" {
						question = txt
						promptAt = cmp.Or(it.CreatedAt, promptAt)
					}
				}
			case "agentmessage":
				ans := extractSQLiteAgentMessageText(obj)
				if ans == "" {
					continue
				}
				if turn.FinalAgentItemID != "" && it.ItemID == turn.FinalAgentItemID {
					finalAnswer = ans
					answerAt = cmp.Or(it.CreatedAt, answerAt)
				} else if !strings.EqualFold(stringField(obj, "phase"), "commentary") {
					fallbackAns = ans
					if finalAnswer == "" {
						answerAt = cmp.Or(it.CreatedAt, answerAt)
					}
				} else if fallbackAns == "" {
					fallbackAns = ans
				}
			case "commandexecution", "filechange", "mcptoolcall", "dynamictoolcall", "collabagenttoolcall":
				tr, summary, ok := parseSQLiteCodexToolItem(kind, itemType, it, obj)
				if ok {
					toolSummaries = append(toolSummaries, summary)
					traces = append(traces, tr)
					if !isSQLiteToolItemCompleted(obj, tr) {
						continue
					}
					if isToolCallErrorForReadCandidate(tr.ToolName, tr.Status, tr.Result) {
						seenError = true
					} else if cand, ok := extractRawReadCandidate(tr.ToolName, tr.Params, meta.WorkspacePath, seenError); ok {
						readCandidates = appendRawReadCandidate(readCandidates, cand)
					}
				}
			}
		}

		answer := cmp.Or(finalAnswer, fallbackAns)
		if question == "" && isNonBTWSubagent(meta.ParentSessionID, meta.SubagentRole) && answer != "" {
			question = "[Codex Subagent · " + cmp.Or(meta.SubagentRole, "subagent") + "]"
			promptRole = PromptRoleSystem
		}

		if err := emitMeta(); err != nil {
			return ParseResult{}, err
		}
		if question != "" && answer != "" {
			msgID := codexTurnMessageID(meta.SessionID, turn.TurnID, "", promptAt, question, answer)
			pt := ParsedTurn{
				TurnIndex:         nextTurnIndex,
				TurnID:            turn.TurnID,
				MessageID:         msgID,
				PromptRole:        promptRole,
				Question:          question,
				Answer:            answer,
				PromptAt:          promptAt,
				AnswerAt:          cmp.Or(answerAt, promptAt),
				ToolCount:         len(toolSummaries),
				ToolSummary:       toolSummaries,
				RawReadCandidates: readCandidates,
			}
			nextTurnIndex++
			lastMessageID = msgID
			observeTime(pt.AnswerAt)
			if cb.OnTurn != nil {
				if err := cb.OnTurn(pt); err != nil {
					return ParseResult{}, err
				}
			}
		} else if len(readCandidates) > 0 {
			meta.TrailingReadCandidates = appendTrailingCandidatesBounded(meta.TrailingReadCandidates, readCandidates)
		}
		if opts.IncludeToolTraces && cb.OnTrace != nil {
			for _, tr := range traces {
				tr.TraceIndex = nextTraceIndex
				nextTraceIndex++
				observeTime(tr.EventAt)
				if err := cb.OnTrace(tr); err != nil {
					return ParseResult{}, err
				}
			}
		}
	}

	if err := emitMeta(); err != nil {
		return ParseResult{}, err
	}

	return ParseResult{
		Meta: meta,
		NextCursor: ImportCursor{
			AgentKind:       kind,
			SourcePath:      src.SourcePath,
			Device:          cmp.Or(src.Device, dev),
			Inode:           cmp.Or(src.Inode, ino),
			FileSize:        src.FileSize,
			MtimeNS:         src.MtimeNS,
			HeadFingerprint: src.HeadFingerprint,
			NextTurnIndex:   nextTurnIndex,
			LastMessageID:   lastMessageID,
			LastEventAt:     cmp.Or(lastEventAt, meta.LastEventAt),
			HasOpenTurn:     hasOpenTurn,
		},
		Diagnostics: diag,
	}, nil
}

func decodeJSONObjectInto(raw string, dst *jsonObject) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return false
	}
	obj, ok := parsed.(jsonObject)
	if !ok {
		return false
	}
	*dst = obj
	return true
}

func extractSQLiteUserMessageText(obj jsonObject) string {
	if txt := extractBlockText(obj["content"], false); txt != "" {
		return txt
	}
	if txt := stringField(obj, "text", "message"); txt != "" {
		return txt
	}
	if content := obj["content"]; content != nil {
		return transcriptMediaPlaceholder(content)
	}
	return payloadMediaPlaceholder(obj)
}

func extractSQLiteAgentMessageText(obj jsonObject) string {
	if enc := extractCodexAgentMessagePrompt(obj); enc != "" {
		return enc
	}
	if txt := stringField(obj, "text", "message"); txt != "" {
		return txt
	}
	if txt := extractBlockText(obj["content"], true); txt != "" {
		return txt
	}
	if _, hasEnc := obj["encrypted_content"]; hasEnc {
		return "[Payload encrypted by Codex host]"
	}
	return ""
}

func isSQLiteToolItemCompleted(obj jsonObject, tr ParsedToolTrace) bool {
	rawStatus := strings.ToLower(strings.TrimSpace(stringField(obj, "status")))
	switch rawStatus {
	case "inprogress", "in_progress", "pending", "running", "queued":
		return false
	case "completed", "succeeded", "success", "ok", "failed", "error", "declined":
		return true
	case "":
		return tr.Result != nil || tr.Status == ToolStatusError
	default:
		return tr.Result != nil || tr.Status == ToolStatusError
	}
}

func parseSQLiteCodexToolItem(agentKind AgentKind, lowerType string, it sqliteItemRow, obj jsonObject) (ParsedToolTrace, ToolCallSummary, bool) {
	itemID := cmp.Or(it.ItemID, stringField(obj, "id", "call_id"))
	if itemID == "" {
		return ParsedToolTrace{}, ToolCallSummary{}, false
	}
	var (
		toolName string
		params   map[string]any
		result   any
		errMsg   string
		isErr    bool
	)
	switch lowerType {
	case "commandexecution":
		toolName = cmp.Or(stringField(obj, "tool_name", "name"), "commandExecution")
		params = map[string]any{}
		if cmd := obj["command"]; cmd != nil {
			params["command"] = cmd
		}
		if cwd := stringField(obj, "cwd"); cwd != "" {
			params["cwd"] = cwd
		}
		out := map[string]any{}
		if v := obj["aggregatedOutput"]; v != nil {
			out["output"] = v
		} else if v := obj["output"]; v != nil {
			out["output"] = v
		}
		if v := obj["exitCode"]; v != nil {
			out["exit_code"] = v
		} else if v := obj["exit_code"]; v != nil {
			out["exit_code"] = v
		}
		if len(out) > 0 {
			result = out
		}
		errMsg = stringField(obj, "error", "error_message")
	case "filechange":
		toolName = cmp.Or(stringField(obj, "tool_name", "name"), "fileChange")
		params = map[string]any{}
		if changes := obj["changes"]; changes != nil {
			params["changes"] = changes
		}
		if p := stringField(obj, "path", "file_path"); p != "" {
			params["path"] = p
		}
		result = cmp.Or[any](obj["result"], obj["status"])
		errMsg = stringField(obj, "error", "error_message")
	case "mcptoolcall":
		server := stringField(obj, "server", "server_name")
		tool := stringField(obj, "tool", "tool_name", "name")
		if server != "" && tool != "" {
			toolName = "mcp__" + server + "__" + tool
		} else {
			toolName = cmp.Or(tool, server, "mcpToolCall")
		}
		params = coerceParamsMap(cmp.Or[any](obj["arguments"], obj["args"], obj["input"]))
		result = decodeMaybeJSONValue(cmp.Or[any](obj["result"], obj["output"]))
		errMsg = stringField(obj, "error", "error_message")
	case "dynamictoolcall":
		toolName = cmp.Or(stringField(obj, "tool", "tool_name", "name"), "dynamicToolCall")
		params = coerceParamsMap(cmp.Or[any](obj["arguments"], obj["args"], obj["input"]))
		result = decodeMaybeJSONValue(cmp.Or[any](obj["result"], obj["output"]))
		errMsg = stringField(obj, "error", "error_message")
	case "collabagenttoolcall":
		toolName = cmp.Or(stringField(obj, "tool", "tool_name", "name"), "collabAgentToolCall")
		params = coerceParamsMap(cmp.Or[any](obj["arguments"], obj["args"], obj["input"], obj["prompt"]))
		result = decodeMaybeJSONValue(cmp.Or[any](obj["result"], obj["output"]))
		errMsg = stringField(obj, "error", "error_message")
	default:
		return ParsedToolTrace{}, ToolCallSummary{}, false
	}

	if isSelfCaptureTool(toolName) {
		return ParsedToolTrace{}, ToolCallSummary{}, false
	}
	rawStatus := strings.ToLower(strings.TrimSpace(stringField(obj, "status")))
	if rawStatus == "failed" || rawStatus == "error" || rawStatus == "declined" || errMsg != "" {
		isErr = true
	}
	status, finalErr := classifyToolResultStatus(agentKind, toolName, params, result, isErr, errMsg)
	tr := ParsedToolTrace{
		CallID:       itemID,
		MessageID:    "tool:" + itemID,
		ToolName:     toolName,
		Params:       params,
		Result:       result,
		Status:       status,
		ErrorMessage: finalErr,
		EventAt:      it.CreatedAt,
	}
	summary := ToolCallSummary{
		CallID:   itemID,
		ToolName: toolName,
		Status:   status,
	}
	return tr, summary, true
}
