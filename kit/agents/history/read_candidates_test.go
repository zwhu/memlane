package history

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func TestAntigravityRawReadCandidatesDoubleQuotesTruncatedHeadersAndTurnScopedError(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "memlane"))
	subDir := mustMkdir(t, filepath.Join(ws, "core"))
	brainRoot := filepath.Join(dir, ".gemini", "antigravity", "brain")
	const convUUID = "11111111-2222-4333-8444-555555555555"

	compactPath := filepath.Join(brainRoot, convUUID, ".system_generated", "logs", "transcript.jsonl")
	fullPath := filepath.Join(brainRoot, convUUID, ".system_generated", "logs", "transcript_full.jsonl")

	// Realistic Antigravity GENERIC headers with 4-6 leading timestamp/truncation lines.
	readErrorDocOutput := "Created At: 2026-12-15T10:00:01+08:00\nCompleted At: 2026-12-15T10:00:02+08:00\nShowing lines 1-20 of 20\n1: Error: troubleshooting guide\n2: Exit code: 137"
	failedRunCmdOutput := "The tool's output was truncated due to being too long.\nHere is a preview with the middle truncated:\nCreated At: 2026-12-15T10:00:02+08:00\nCompleted At: 2026-12-15T10:00:03+08:00\nCreated At: 2026-12-15T10:00:02+08:00\nCompleted At: 2026-12-15T10:00:03+08:00\nCommand exited with code 127.\n\nCommand output:\ncommand not found"
	okRunCmdWithErrorBody := "Created At: 2026-12-15T10:00:04+08:00\nCompleted At: 2026-12-15T10:00:05+08:00\nCommand exited with code 0.\n\nCommand output:\nError: benign text inside file body"

	compactLines := []string{
		// Turn 0: read_file (first line of doc starts with "Error:", must NOT be misclassified!) -> run_command (fails after 6 header lines!) -> truncated tool_calls recovered from full (AfterError=true) -> edit_file skipped -> mismatched ERROR skipped -> answer
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-15T10:00:00Z","content":"<USER_REQUEST>\nCheck AGENTS and run test\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n{\"workspace\":\"` + ws + `\"}\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:01Z","tool_calls":[{"id":"t1","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "AGENTS.md") + `\""}},{"id":"t2","name":"run_command","args":{"CommandLine":"\"go test ./...\"","Cwd":"\"` + subDir + `\""}}]}`,
		mustJSONLine(t, jsonObject{"step_index": 3, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-12-15T10:00:02Z", "content": readErrorDocOutput}),
		mustJSONLine(t, jsonObject{"step_index": 4, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-12-15T10:00:03Z", "content": failedRunCmdOutput}),
		// Step 5: tool_calls truncated in compact -> recover from transcript_full.jsonl without caching Content/Thinking/write payload
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:04Z","truncated_fields":["tool_calls"],"tool_calls":[{"id":"t3","name":"read_file","args":{"Path":"\"truncated..."}}]}`,
		mustJSONLine(t, jsonObject{"step_index": 6, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-12-15T10:00:05Z", "content": okRunCmdWithErrorBody}),
		`{"step_index":7,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:06Z","content":"ok"}`,
		`{"step_index":8,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:06Z","content":"ok"}`,
		// Step 9: mismatched count with INVALID status -> conservatively skip all in step 9
		`{"step_index":9,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:07Z","tool_calls":[{"id":"t6","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "should_skip_1.md") + `\""}},{"id":"t7","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "should_skip_2.md") + `\""}}]}`,
		`{"step_index":10,"source":"MODEL","type":"GENERIC","status":"INVALID","created_at":"2026-12-15T10:00:08Z","content":"Created At: ...\nCompleted At: ...\nError invalid tool call: bad arg"}`,
		`{"step_index":11,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:09Z","content":"Done checking AGENTS and fixing test."}`,
		// Turn 1: fresh turn -> seenError MUST reset to false! Also includes a PreambleAnswer + cancelled k==0 tool_calls step that MUST be skipped.
		`{"step_index":12,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-15T10:01:00Z","content":"<USER_REQUEST>\nRead roadmap\n</USER_REQUEST>"}`,
		`{"step_index":13,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:01:01Z","content":"Checking roadmap now.","tool_calls":[{"id":"t8","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "docs/product/roadmap.md") + `\""}}]}`,
		`{"step_index":14,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:01:02Z","content":"Created At: ...\nCompleted At: ...\nShowing lines 1-20"}`,
		// Step 15: cancelled before any GENERIC outcome (k==0), then next USER_INPUT closes Turn 1 via PreambleAnswer -> unexecuted.md MUST NOT be emitted!
		`{"step_index":15,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:01:03Z","tool_calls":[{"id":"t9","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "unexecuted.md") + `\""}}]}`,
		// Turn 2: in-flight open turn at EOF (HasOpenTurn=true) -> must NOT spill into TrailingReadCandidates!
		`{"step_index":16,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-15T10:02:00Z","content":"<USER_REQUEST>\nIn-flight turn\n</USER_REQUEST>"}`,
		`{"step_index":17,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:02:01Z","tool_calls":[{"id":"t10","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "inflight.md") + `\""}}]}`,
		`{"step_index":18,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:02:02Z","content":"Created At: ...\nCompleted At: ...\nShowing lines 1-5"}`,
	}
	fullLines := []string{
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:04Z","content":"` + strings.Repeat("HUGE_CONTENT_", 100) + `","thinking":"` + strings.Repeat("HUGE_THINKING_", 100) + `","tool_calls":[{"id":"t3","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "CONTEXT.md") + `\"","Cwd":"\"` + subDir + `\""}},{"id":"t4","name":"edit_file","args":{"Path":"\"` + filepath.Join(ws, "README.md") + `\"","Replacement":"\"` + strings.Repeat("BIG_WRITE_", 50) + `\""}},{"id":"t5","name":"swarm_wait","args":{"since":5}}]}`,
	}
	mustWriteFile(t, compactPath, strings.Join(compactLines, "\n")+"\n")
	mustWriteFile(t, fullPath, strings.Join(fullLines, "\n")+"\n")

	src := SourceFile{
		AgentKind:   agents.HostAntigravity,
		SourcePath:  compactPath,
		AuxFullPath: fullPath,
	}

	_, turns, traces, res := collectAllStream(t, src, ParseOptions{IncludeToolTraces: false})
	if len(traces) != 0 {
		t.Fatalf("expected 0 traces when IncludeToolTraces=false, got %d", len(traces))
	}
	if len(turns) != 2 {
		t.Fatalf("got %d turns, want 2: %+v", len(turns), turns)
	}

	// Turn 0: AGENTS.md (AfterError=false) + CONTEXT.md (AfterError=true); edit_file & swarm_wait & mismatched step skipped.
	cands0 := turns[0].RawReadCandidates
	if len(cands0) != 2 {
		t.Fatalf("turn 0 got %d candidates, want 2: %+v", len(cands0), cands0)
	}
	if cands0[0].ToolName != "read_file" || !slices.Equal(cands0[0].PathArgs, []string{filepath.Join(ws, "AGENTS.md")}) ||
		cands0[0].CWD != ws || cands0[0].AfterError {
		t.Fatalf("unexpected turn 0 candidate 0: %+v", cands0[0])
	}
	if cands0[1].ToolName != "read_file" || !slices.Equal(cands0[1].PathArgs, []string{filepath.Join(ws, "CONTEXT.md")}) ||
		cands0[1].CWD != subDir || !cands0[1].AfterError {
		t.Fatalf("unexpected turn 0 candidate 1: %+v", cands0[1])
	}

	// Turn 1: roadmap.md with AfterError=false (turn-scoped seenError reset!), unexecuted.md (k==0) excluded!
	cands1 := turns[1].RawReadCandidates
	if len(cands1) != 1 {
		t.Fatalf("turn 1 got %d candidates, want 1: %+v", len(cands1), cands1)
	}
	if !slices.Equal(cands1[0].PathArgs, []string{filepath.Join(ws, "docs/product/roadmap.md")}) || cands1[0].AfterError {
		t.Fatalf("unexpected turn 1 candidate 0: %+v", cands1[0])
	}

	// Turn 2 is held back via HasOpenTurn -> MUST NOT spill into TrailingReadCandidates!
	if !res.NextCursor.HasOpenTurn {
		t.Fatalf("expected HasOpenTurn=true for in-flight Turn 2")
	}
	if len(res.Meta.TrailingReadCandidates) != 0 {
		t.Fatalf("expected 0 trailing candidates while Turn 2 is held back, got %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestCodexJSONLRawReadCandidatesErrorsArrayCommandCursorResumeAndTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))
	subWS := mustMkdir(t, filepath.Join(ws, "core"))
	rolloutPath := filepath.Join(dir, "rollout-codex-reads.jsonl")

	pass1Lines := []string{
		mustJSONLine(t, jsonObject{
			"type":      "session_meta",
			"timestamp": "2026-12-15T10:00:00Z",
			"payload":   jsonObject{"id": "codex-read-1", "cwd": ws},
		}),
		mustJSONLine(t, jsonObject{
			"type":      "turn_context",
			"timestamp": "2026-12-15T10:00:01Z",
			"payload":   jsonObject{"cwd": subWS},
		}),
		// Turn 0:
		// 1) Read file whose content starts with "Error: doc" -> must NOT be misclassified!
		// 2) shell with nested metadata.exit_code=1 -> error, sets turn SeenError=true
		// 3) TraeX Bash with trailing "Exit code 1" (no colon) -> error, excluded
		// 4) exec with []any "Script failed" -> error, excluded
		// 5) exec with code key + success -> included with AfterError=true
		// 6) exec_command with array command ["/bin/zsh","-lc","sed -n '1,20p' AGENTS.md"] -> unwrapped!
		`{"timestamp":"2026-12-15T10:00:02Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-1","message":"Inspect files"}}`,
		`{"timestamp":"2026-12-15T10:00:03Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"Read","arguments":"{\"file_path\":\"AGENTS.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Error: troubleshooting section\nExit code: 137"}}`,
		`{"timestamp":"2026-12-15T10:00:05Z","type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"shell","arguments":"{\"command\":[\"cat\",\"missing.md\"]}"}}`,
		`{"timestamp":"2026-12-15T10:00:06Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"{\"output\":\"cat: missing.md: No such file\",\"metadata\":{\"exit_code\":1}}"}}`,
		`{"timestamp":"2026-12-15T10:00:07Z","type":"response_item","payload":{"type":"function_call","call_id":"c3","name":"Bash","arguments":"{\"command\":\"cat missing2.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:08Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c3","output":"line1\nline2\nline3\nline4\ncat: missing2.md\nExit code 1"}}`,
		`{"timestamp":"2026-12-15T10:00:09Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c4","name":"exec","input":"{\"code\":\"tools.exec_command({cmd:'cat bad.md'})\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:10Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c4","output":[{"type":"input_text","text":"Script failed\nReferenceError"}]}}`,
		`{"timestamp":"2026-12-15T10:00:11Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c5","name":"exec","input":"tools.exec_command({cmd:\"nl -ba docs/roadmap.md\"})"}}`,
		`{"timestamp":"2026-12-15T10:00:12Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c5","output":[{"type":"input_text","text":"Script completed"}]}}`,
		`{"timestamp":"2026-12-15T10:00:13Z","type":"response_item","payload":{"type":"function_call","call_id":"c6","name":"exec_command","arguments":"{\"command\":[\"/bin/zsh\",\"-lc\",\"sed -n '1,20p' AGENTS.md\"]}"}}`,
		`{"timestamp":"2026-12-15T10:00:14Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c6","output":"Process exited with code 0\nOutput:\n# AGENTS"}}`,
		`{"timestamp":"2026-12-15T10:00:15Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-1","last_agent_message":"Checked AGENTS and roadmap."}}`,
		// Aborted turn with a completed read -> goes to TrailingReadCandidates (AfterError=false for this fresh turn!)
		`{"timestamp":"2026-12-15T10:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-2","message":"Read boundary doc"}}`,
		`{"timestamp":"2026-12-15T10:01:01Z","type":"response_item","payload":{"type":"function_call","call_id":"c7","name":"exec_command","arguments":"{\"cmd\":\"cat docs/architecture/boundaries.md\",\"workdir\":\"` + ws + `\"}"}}`,
		`{"timestamp":"2026-12-15T10:01:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c7","output":"Process exited with code 0\n# Boundaries"}}`,
		`{"timestamp":"2026-12-15T10:01:03Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t-2"}}`,
		// Turn 3 (in-flight at Pass 1 EOF) -> held back via HasOpenTurn, MUST NOT spill into TrailingReadCandidates!
		`{"timestamp":"2026-12-15T10:02:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-3","message":"Still reading"}}`,
		`{"timestamp":"2026-12-15T10:02:01Z","type":"response_item","payload":{"type":"function_call","call_id":"c8","name":"shell","arguments":"{\"command\":[\"cat\",\"docs/my file.md\"]}"}}`,
		`{"timestamp":"2026-12-15T10:02:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c8","output":"ok"}}`,
	}
	mustWriteFile(t, rolloutPath, strings.Join(pass1Lines, "\n")+"\n")

	src := SourceFile{AgentKind: agents.HostTraeX, SourcePath: rolloutPath}
	_, turns1, traces1, res1 := collectAllStream(t, src, ParseOptions{IncludeToolTraces: false})
	if len(traces1) != 0 {
		t.Fatalf("expected 0 traces with IncludeToolTraces=false, got %d", len(traces1))
	}
	if len(turns1) != 1 {
		t.Fatalf("pass 1 got %d turns, want 1", len(turns1))
	}
	cands := turns1[0].RawReadCandidates
	if len(cands) != 3 {
		t.Fatalf("pass 1 got %d turn candidates, want 3: %+v", len(cands), cands)
	}
	if cands[0].ToolName != "Read" || !slices.Equal(cands[0].PathArgs, []string{"AGENTS.md"}) || cands[0].CWD != subWS || cands[0].AfterError {
		t.Fatalf("unexpected cand[0]: %+v", cands[0])
	}
	if cands[1].ToolName != "exec" || cands[1].Command != `tools.exec_command({cmd:"nl -ba docs/roadmap.md"})` || cands[1].CWD != subWS || !cands[1].AfterError {
		t.Fatalf("unexpected cand[1]: %+v", cands[1])
	}
	if cands[2].ToolName != "exec_command" || cands[2].Command != "sed -n '1,20p' AGENTS.md" || cands[2].CWD != subWS || !cands[2].AfterError {
		t.Fatalf("unexpected cand[2]: %+v", cands[2])
	}

	// TrailingReadCandidates should contain ONLY aborted turn t-2 (NOT in-flight turn t-3!).
	trailing := res1.Meta.TrailingReadCandidates
	if len(trailing) != 1 {
		t.Fatalf("pass 1 got %d trailing candidates, want 1: %+v", len(trailing), trailing)
	}
	if trailing[0].Command != "cat docs/architecture/boundaries.md" || trailing[0].CWD != ws || trailing[0].AfterError {
		t.Fatalf("unexpected trailing[0]: %+v", trailing[0])
	}
	if !res1.NextCursor.HasOpenTurn || res1.NextCursor.CurrentCWD != subWS {
		t.Fatalf("unexpected pass 1 cursor: %+v", res1.NextCursor)
	}

	// Pass 2: Turn 3 finishes and we resume from res1.NextCursor -> CurrentCWD (subWS) must be preserved, AfterError=false, and quoted argv preserved!
	pass2Lines := append(pass1Lines,
		`{"timestamp":"2026-12-15T10:02:05Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-3","last_agent_message":"Read my file."}}`,
	)
	mustWriteFile(t, rolloutPath, strings.Join(pass2Lines, "\n")+"\n")

	cur := res1.NextCursor
	_, turns2, _, res2 := collectAllStream(t, src, ParseOptions{Cursor: &cur, IncludeToolTraces: false})
	if res2.Diagnostics.ResetFromZero {
		t.Fatalf("expected incremental resume without reset")
	}
	if len(turns2) != 1 {
		t.Fatalf("pass 2 got %d turns, want 1", len(turns2))
	}
	if len(turns2[0].RawReadCandidates) != 1 {
		t.Fatalf("pass 2 got %d candidates, want 1: %+v", len(turns2[0].RawReadCandidates), turns2[0].RawReadCandidates)
	}
	c := turns2[0].RawReadCandidates[0]
	if c.ToolName != "shell" || c.Command != "cat 'docs/my file.md'" || c.CWD != subWS || c.AfterError {
		t.Fatalf("unexpected pass 2 candidate: %+v", c)
	}
}

func TestCodexSQLiteRawReadCandidatesCompletedFilterAndTurnScopedError(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))
	historyDB := filepath.Join(dir, "thread_history_1.sqlite")
	const threadID = "44444444-5555-4666-8777-888888888888"

	mustExecSQLite(t, historyDB,
		`CREATE TABLE thread_turns (
			thread_id TEXT,
			turn_id TEXT,
			status TEXT,
			final_agent_item_id TEXT,
			started_at_ms INTEGER,
			completed_at_ms INTEGER,
			turn_ordinal INTEGER
		)`,
		`CREATE TABLE thread_items (
			thread_id TEXT,
			turn_id TEXT,
			item_id TEXT,
			item_type TEXT,
			payload_json TEXT,
			rollout_ordinal INTEGER,
			updated_at_ordinal INTEGER,
			created_at_ms INTEGER
		)`,
		`INSERT INTO thread_turns VALUES ('`+threadID+`', 'turn-1', 'completed', 'a-1', 1764720000000, 1764720060000, 1)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'u-1', 'userMessage', '{"content":[{"type":"input_text","text":"Check docs"}]}', 1, 1, 1764720001000)`,
		// exitCode: 0 with output starting with "Error:" -> MUST NOT be misclassified!
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'cmd-ok', 'commandExecution', '{"command":"cat AGENTS.md","cwd":"`+ws+`","aggregatedOutput":"Error: not a real failure","exitCode":0,"status":"completed"}', 2, 1, 1764720002000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'cmd-fail', 'commandExecution', '{"command":"go test ./...","cwd":"`+ws+`","aggregatedOutput":"FAIL","exitCode":1,"status":"failed"}', 3, 1, 1764720003000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'mcp-read', 'mcpToolCall', '{"server":"fs","tool":"read_file","arguments":{"path":"docs/roadmap.md"},"result":"Error: heading in doc","status":"completed"}', 4, 1, 1764720004000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'dyn-read', 'dynamicToolCall', '{"tool":"read_file","arguments":{"paths":["a.md","b.md"]},"result":"ok","status":"completed"}', 5, 1, 1764720005000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'a-1', 'agentMessage', '{"text":"Checked docs."}', 6, 1, 1764720006000)`,
		// Incomplete turn 2: one completed command (goes to TrailingReadCandidates with AfterError=false!) and one inProgress command (MUST be skipped!)
		`INSERT INTO thread_turns VALUES ('`+threadID+`', 'turn-2', 'in_progress', '', 1764720100000, 0, 2)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-2', 'cmd-trail-done', 'commandExecution', '{"command":"head -n 5 CONTEXT.md","cwd":"`+ws+`","aggregatedOutput":"ok","exitCode":0,"status":"completed"}', 7, 1, 1764720101000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-2', 'cmd-trail-running', 'commandExecution', '{"command":"cat running.md","cwd":"`+ws+`","status":"inProgress"}', 8, 1, 1764720102000)`,
	)

	src := SourceFile{
		AgentKind:     agents.HostCodex,
		SourcePath:    historyDB + sqliteThreadSourceSep + threadID,
		WorkspacePath: ws,
	}
	_, turns, traces, res := collectAllStream(t, src, ParseOptions{IncludeToolTraces: false})
	if len(traces) != 0 {
		t.Fatalf("expected 0 traces, got %d", len(traces))
	}
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}
	cands := turns[0].RawReadCandidates
	if len(cands) != 3 {
		t.Fatalf("got %d candidates, want 3: %+v", len(cands), cands)
	}
	if cands[0].ToolName != "commandExecution" || cands[0].Command != "cat AGENTS.md" || cands[0].CWD != ws || cands[0].AfterError {
		t.Fatalf("unexpected cand[0]: %+v", cands[0])
	}
	if cands[1].ToolName != "mcp__fs__read_file" || !slices.Equal(cands[1].PathArgs, []string{"docs/roadmap.md"}) || cands[1].CWD != ws || !cands[1].AfterError {
		t.Fatalf("unexpected cand[1]: %+v", cands[1])
	}
	if cands[2].ToolName != "read_file" || !slices.Equal(cands[2].PathArgs, []string{"a.md", "b.md"}) || cands[2].CWD != ws || !cands[2].AfterError {
		t.Fatalf("unexpected cand[2]: %+v", cands[2])
	}
	if len(res.Meta.TrailingReadCandidates) != 1 ||
		res.Meta.TrailingReadCandidates[0].Command != "head -n 5 CONTEXT.md" ||
		res.Meta.TrailingReadCandidates[0].AfterError {
		t.Fatalf("unexpected trailing candidates (inProgress should be skipped, turn-scoped AfterError=false): %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestClaudeCodeRawReadCandidatesThreeLevelCWDErrorOrderAndTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))
	lineSubDir := mustMkdir(t, filepath.Join(ws, "app"))
	paramSubDir := mustMkdir(t, filepath.Join(ws, "kit"))
	sessionPath := filepath.Join(dir, "projects", "slug", "claude-reads.jsonl")

	lines := []string{
		`{"type":"user","uuid":"u1","sessionId":"claude-reads","cwd":"` + ws + `","timestamp":"2026-12-15T10:00:00Z","message":{"role":"user","content":"Check files"}}`,
		`{"type":"assistant","uuid":"a1","cwd":"` + lineSubDir + `","timestamp":"2026-12-15T10:00:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"AGENTS.md"}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"go test"}}]}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-12-15T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"Error: benign file content"},{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":"FAIL"}]}}`,
		`{"type":"assistant","uuid":"a2","cwd":"` + lineSubDir + `","timestamp":"2026-12-15T10:00:03Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu3","name":"Read","input":{"file_path":"AGENTS.md","cwd":"` + paramSubDir + `"}}]}}`,
		`{"type":"user","uuid":"u3","timestamp":"2026-12-15T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu3","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-12-15T10:00:05Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}]}}`,
		// Interrupted turn with completed Read -> TrailingReadCandidates (fresh turn => AfterError=false!)
		`{"type":"user","uuid":"u4","timestamp":"2026-12-15T10:01:00Z","message":{"role":"user","content":"Read more"}}`,
		`{"type":"assistant","uuid":"a4","timestamp":"2026-12-15T10:01:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu4","name":"Read","input":{"file_path":"CONTEXT.md"}}]}}`,
		`{"type":"user","uuid":"u5","timestamp":"2026-12-15T10:01:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu4","content":"ok"}]}}`,
		`{"type":"user","uuid":"u6","timestamp":"2026-12-15T10:01:03Z","message":{"role":"user","content":"[Request interrupted by user]"}}`,
	}
	mustWriteFile(t, sessionPath, strings.Join(lines, "\n")+"\n")

	_, turns, _, res := collectAllStream(t, SourceFile{AgentKind: agents.HostClaudeCode, SourcePath: sessionPath}, ParseOptions{IncludeToolTraces: false})
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}
	cands := turns[0].RawReadCandidates
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(cands), cands)
	}
	if cands[0].ToolName != "Read" || !slices.Equal(cands[0].PathArgs, []string{"AGENTS.md"}) || cands[0].CWD != lineSubDir || cands[0].AfterError {
		t.Fatalf("unexpected cand[0]: %+v", cands[0])
	}
	if cands[1].ToolName != "Read" || !slices.Equal(cands[1].PathArgs, []string{"AGENTS.md"}) || cands[1].CWD != paramSubDir || !cands[1].AfterError {
		t.Fatalf("unexpected cand[1]: %+v", cands[1])
	}
	if len(res.Meta.TrailingReadCandidates) != 1 ||
		!slices.Equal(res.Meta.TrailingReadCandidates[0].PathArgs, []string{"CONTEXT.md"}) ||
		res.Meta.TrailingReadCandidates[0].CWD != lineSubDir ||
		res.Meta.TrailingReadCandidates[0].AfterError {
		t.Fatalf("unexpected trailing candidates: %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestPiRawReadCandidatesRelativePathFallbackAndAbortedTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "pi-repo"))
	piPath := filepath.Join(dir, "pi-reads.jsonl")

	lines := []string{
		`{"type":"session","version":3,"id":"pi-read-1","timestamp":"2026-12-15T10:00:00Z","cwd":"` + ws + `"}`,
		`{"type":"message","id":"u1","timestamp":"2026-12-15T10:00:01Z","message":{"role":"user","content":"Check roadmap"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-12-15T10:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p1","name":"read","arguments":{"path":"docs/roadmap.md"}}]}}`,
		`{"type":"message","id":"tr1","timestamp":"2026-12-15T10:00:03Z","message":{"role":"toolResult","toolCallId":"p1","toolName":"read","isError":false,"content":[{"type":"text","text":"# Roadmap"}]}}`,
		`{"type":"message","id":"a2","timestamp":"2026-12-15T10:00:04Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p2","name":"bash","arguments":{"command":"go test ./..."}}]}}`,
		`{"type":"message","id":"tr2","timestamp":"2026-12-15T10:00:05Z","message":{"role":"toolResult","toolCallId":"p2","toolName":"bash","isError":true,"content":[{"type":"text","text":"FAIL"}]}}`,
		`{"type":"message","id":"a3","timestamp":"2026-12-15T10:00:06Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p3","name":"read","arguments":{"path":"AGENTS.md"}}]}}`,
		`{"type":"message","id":"tr3","timestamp":"2026-12-15T10:00:07Z","message":{"role":"toolResult","toolCallId":"p3","toolName":"read","isError":false,"content":[{"type":"text","text":"# AGENTS"}]}}`,
		`{"type":"message","id":"a4","timestamp":"2026-12-15T10:00:08Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Done."}]}}`,
		// Aborted turn with completed read -> TrailingReadCandidates (fresh turn => AfterError=false!)
		`{"type":"message","id":"u2","timestamp":"2026-12-15T10:01:00Z","message":{"role":"user","content":"Check boundaries"}}`,
		`{"type":"message","id":"a5","timestamp":"2026-12-15T10:01:01Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p4","name":"read","arguments":{"path":"docs/architecture/boundaries.md"}}]}}`,
		`{"type":"message","id":"tr4","timestamp":"2026-12-15T10:01:02Z","message":{"role":"toolResult","toolCallId":"p4","toolName":"read","isError":false,"content":[{"type":"text","text":"# Boundaries"}]}}`,
		`{"type":"message","id":"a6","timestamp":"2026-12-15T10:01:03Z","message":{"role":"assistant","stopReason":"aborted","content":[{"type":"text","text":"aborted"}]}}`,
	}
	mustWriteFile(t, piPath, strings.Join(lines, "\n")+"\n")

	_, turns, _, res := collectAllStream(t, SourceFile{AgentKind: agents.HostPi, SourcePath: piPath}, ParseOptions{IncludeToolTraces: false})
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}
	cands := turns[0].RawReadCandidates
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(cands), cands)
	}
	if cands[0].ToolName != "read" || !slices.Equal(cands[0].PathArgs, []string{"docs/roadmap.md"}) || cands[0].CWD != ws || cands[0].AfterError {
		t.Fatalf("unexpected cand[0]: %+v", cands[0])
	}
	if cands[1].ToolName != "read" || !slices.Equal(cands[1].PathArgs, []string{"AGENTS.md"}) || cands[1].CWD != ws || !cands[1].AfterError {
		t.Fatalf("unexpected cand[1]: %+v", cands[1])
	}
	if len(res.Meta.TrailingReadCandidates) != 1 ||
		!slices.Equal(res.Meta.TrailingReadCandidates[0].PathArgs, []string{"docs/architecture/boundaries.md"}) ||
		res.Meta.TrailingReadCandidates[0].CWD != ws ||
		res.Meta.TrailingReadCandidates[0].AfterError {
		t.Fatalf("unexpected trailing candidates: %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestRawReadCandidatesDedupExclusionAndCap512(t *testing.T) {
	// Excluded non-read tools must be skipped.
	for _, tool := range []string{"edit_file", "Write", "multi_edit", "grep_search", "find_by_name", "list_dir", "apply_patch"} {
		if _, ok := extractRawReadCandidate(tool, map[string]any{"path": "AGENTS.md"}, "/repo", false); ok {
			t.Fatalf("expected non-read tool %q to be excluded", tool)
		}
	}

	// Dedup preserves first occurrence (AfterError=false wins over later AfterError=true).
	var deduped []RawReadCandidate
	c1, _ := extractRawReadCandidate("read_file", map[string]any{"path": "AGENTS.md"}, "/repo", false)
	c2, _ := extractRawReadCandidate("read_file", map[string]any{"path": "AGENTS.md"}, "/repo", true)
	deduped = appendRawReadCandidate(deduped, c1)
	deduped = appendRawReadCandidate(deduped, c2)
	if len(deduped) != 1 || deduped[0].AfterError {
		t.Fatalf("expected dedup to keep first occurrence with AfterError=false, got %+v", deduped)
	}

	// Distinct candidates capped at maxTurnReadCandidates (512).
	var cands []RawReadCandidate
	for i := range maxTurnReadCandidates + 25 {
		cand, ok := extractRawReadCandidate("read_file", map[string]any{"path": fmt.Sprintf("docs/f%d.md", i)}, "/repo", false)
		if !ok {
			t.Fatalf("expected valid candidate")
		}
		cands = appendRawReadCandidate(cands, cand)
	}
	if len(cands) != maxTurnReadCandidates {
		t.Fatalf("len(cands) = %d, want cap %d", len(cands), maxTurnReadCandidates)
	}
}
