package history

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func TestAntigravityRawReadCandidatesDoubleQuotesTruncatedAlignmentAndTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "memlane"))
	subDir := mustMkdir(t, filepath.Join(ws, "core"))
	brainRoot := filepath.Join(dir, ".gemini", "antigravity", "brain")
	const convUUID = "11111111-2222-4333-8444-555555555555"

	compactPath := filepath.Join(brainRoot, convUUID, ".system_generated", "logs", "transcript.jsonl")
	fullPath := filepath.Join(brainRoot, convUUID, ".system_generated", "logs", "transcript_full.jsonl")

	compactLines := []string{
		// Turn 0: read_file (double-quoted Path) -> run_command (fails with exit code 1) -> read_file (truncated tool_calls in compact, recovered from full!) -> swarm_wait (skipped) -> answer
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-15T10:00:00Z","content":"<USER_REQUEST>\nCheck AGENTS and run test\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n{\"workspace\":\"` + ws + `\"}\n</ADDITIONAL_METADATA>"}`,
		// Step 2: 2 tool calls: read_file (ok) + run_command (fails via non-zero exit header in GENERIC)
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:01Z","tool_calls":[{"id":"t1","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "AGENTS.md") + `\""}},{"id":"t2","name":"run_command","args":{"CommandLine":"\"go test ./...\"","Cwd":"\"` + subDir + `\""}}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:02Z","content":"Showing lines 1-50 of 50\n# AGENTS"}`,
		`{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:03Z","content":"Command exited with code 1\n\nFAIL"}`,
		// Step 5: tool_calls truncated in compact transcript -> must recover from transcript_full.jsonl without caching huge content/thinking
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:04Z","truncated_fields":["tool_calls"],"tool_calls":[{"id":"t3","name":"read_file","args":{"Path":"\"truncated..."}}]}`,
		`{"step_index":6,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:05Z","content":"Command exited with code 0\n\nError: benign text inside file body"}`,
		`{"step_index":7,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:06Z","content":"ok"}`,
		// Step 8: mismatched count with ERROR (2 calls, 1 ERROR GENERIC) -> conservatively skip all in step 8
		`{"step_index":8,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:07Z","tool_calls":[{"id":"t5","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "should_skip_1.md") + `\""}},{"id":"t6","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "should_skip_2.md") + `\""}}]}`,
		`{"step_index":9,"source":"MODEL","type":"GENERIC","status":"ERROR","created_at":"2026-12-15T10:00:08Z","content":"Error: permission denied"}`,
		// Step 10: final answer for Turn 0
		`{"step_index":10,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:09Z","content":"Done checking AGENTS and fixing test."}`,
		// Turn 1: unclosed trailing turn with one completed read_file and one in-flight/uncompleted step
		`{"step_index":11,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-15T10:01:00Z","content":"<USER_REQUEST>\nAlso check roadmap\n</USER_REQUEST>"}`,
		`{"step_index":12,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:01:01Z","tool_calls":[{"id":"t7","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "docs/product/roadmap.md") + `\""}}]}`,
		`{"step_index":13,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:01:02Z","content":"Showing lines 1-20"}`,
		// Step 14: trailing step with zero GENERIC outcomes (not yet completed) -> must NOT be emitted
		`{"step_index":14,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:01:03Z","tool_calls":[{"id":"t8","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "uncompleted.md") + `\""}}]}`,
	}
	fullLines := []string{
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-15T10:00:04Z","content":"` + strings.Repeat("HUGE_CONTENT_", 100) + `","thinking":"` + strings.Repeat("HUGE_THINKING_", 100) + `","tool_calls":[{"id":"t3","name":"read_file","args":{"Path":"\"` + filepath.Join(ws, "CONTEXT.md") + `\"","Cwd":"\"` + subDir + `\""}},{"id":"t4","name":"swarm_wait","args":{"since":5}}]}`,
	}
	mustWriteFile(t, compactPath, strings.Join(compactLines, "\n")+"\n")
	mustWriteFile(t, fullPath, strings.Join(fullLines, "\n")+"\n")

	src := SourceFile{
		AgentKind:   agents.HostAntigravity,
		SourcePath:  compactPath,
		AuxFullPath: fullPath,
	}

	// Verify decoupled from IncludeToolTraces (false).
	_, turns, traces, res := collectAllStream(t, src, ParseOptions{IncludeToolTraces: false})
	if len(traces) != 0 {
		t.Fatalf("expected 0 traces when IncludeToolTraces=false, got %d", len(traces))
	}
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}

	cands := turns[0].RawReadCandidates
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(cands), cands)
	}
	// Candidate 0: AGENTS.md before error -> AfterError=false, CWD fallback to ws
	if cands[0].ToolName != "read_file" || !slices.Equal(cands[0].PathArgs, []string{filepath.Join(ws, "AGENTS.md")}) ||
		cands[0].CWD != ws || cands[0].AfterError {
		t.Fatalf("unexpected candidate 0: %+v", cands[0])
	}
	// Candidate 1: CONTEXT.md recovered from transcript_full.jsonl after error -> AfterError=true, CWD=subDir
	if cands[1].ToolName != "read_file" || !slices.Equal(cands[1].PathArgs, []string{filepath.Join(ws, "CONTEXT.md")}) ||
		cands[1].CWD != subDir || !cands[1].AfterError {
		t.Fatalf("unexpected candidate 1: %+v", cands[1])
	}

	// Trailing unclosed turn candidate: roadmap.md with AfterError=true (session-level seenError)
	trailing := res.Meta.TrailingReadCandidates
	if len(trailing) != 1 {
		t.Fatalf("got %d trailing candidates, want 1: %+v", len(trailing), trailing)
	}
	if trailing[0].ToolName != "read_file" ||
		!slices.Equal(trailing[0].PathArgs, []string{filepath.Join(ws, "docs/product/roadmap.md")}) ||
		trailing[0].CWD != ws || !trailing[0].AfterError {
		t.Fatalf("unexpected trailing candidate: %+v", trailing[0])
	}
}

func TestCodexJSONLRawReadCandidatesCWDExecAbortedAndTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))
	subWS := mustMkdir(t, filepath.Join(ws, "core"))
	rolloutPath := filepath.Join(dir, "rollout-codex-reads.jsonl")

	lines := []string{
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
		// Turn 0: Read (before error, uses turn_context cwd) -> exec_command (fails with exit code 1) -> custom_tool_call exec JS (after error, uses param workdir) -> irrelevant tool skipped
		`{"timestamp":"2026-12-15T10:00:02Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-1","message":"Inspect files"}}`,
		`{"timestamp":"2026-12-15T10:00:03Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"Read","arguments":"{\"file_path\":\"AGENTS.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`,
		`{"timestamp":"2026-12-15T10:00:05Z","type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:06Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"Process exited with code 1\nFAIL"}}`,
		`{"timestamp":"2026-12-15T10:00:07Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c3","name":"exec","input":"tools.exec_command({cmd:\"nl -ba docs/roadmap.md\"})"}}`,
		`{"timestamp":"2026-12-15T10:00:08Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c3","output":"1\t# Roadmap"}}`,
		`{"timestamp":"2026-12-15T10:00:09Z","type":"response_item","payload":{"type":"function_call","call_id":"c4","name":"clock__sleep","arguments":"{\"seconds\":1}"}}`,
		`{"timestamp":"2026-12-15T10:00:10Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c4","output":"slept"}}`,
		`{"timestamp":"2026-12-15T10:00:11Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-1","last_agent_message":"Checked AGENTS and roadmap."}}`,
		// Aborted turn with a completed read -> must move to TrailingReadCandidates
		`{"timestamp":"2026-12-15T10:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-2","message":"Read boundary doc"}}`,
		`{"timestamp":"2026-12-15T10:01:01Z","type":"response_item","payload":{"type":"function_call","call_id":"c5","name":"exec_command","arguments":"{\"cmd\":\"cat docs/architecture/boundaries.md\",\"workdir\":\"` + ws + `\"}"}}`,
		`{"timestamp":"2026-12-15T10:01:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c5","output":"Process exited with code 0\n# Boundaries"}}`,
		`{"timestamp":"2026-12-15T10:01:03Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t-2"}}`,
		// EOF unclosed turn with a completed read -> also moves to TrailingReadCandidates
		`{"timestamp":"2026-12-15T10:02:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-3","message":"Still reading"}}`,
		`{"timestamp":"2026-12-15T10:02:01Z","type":"response_item","payload":{"type":"function_call","call_id":"c6","name":"Bash","arguments":"{\"command\":\"head -n 20 CONTEXT.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:02:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c6","output":"ok"}}`,
	}
	mustWriteFile(t, rolloutPath, strings.Join(lines, "\n")+"\n")

	src := SourceFile{AgentKind: agents.HostTraeX, SourcePath: rolloutPath}
	// Run with IncludeToolTraces=false to prove decoupling.
	_, turns, traces, res := collectAllStream(t, src, ParseOptions{IncludeToolTraces: false})
	if len(traces) != 0 {
		t.Fatalf("expected 0 traces with IncludeToolTraces=false, got %d", len(traces))
	}
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1", len(turns))
	}
	cands := turns[0].RawReadCandidates
	if len(cands) != 2 {
		t.Fatalf("got %d turn candidates, want 2: %+v", len(cands), cands)
	}
	if cands[0].ToolName != "Read" || !slices.Equal(cands[0].PathArgs, []string{"AGENTS.md"}) ||
		cands[0].CWD != subWS || cands[0].AfterError {
		t.Fatalf("unexpected candidate 0: %+v", cands[0])
	}
	if cands[1].ToolName != "exec" || cands[1].Command != `tools.exec_command({cmd:"nl -ba docs/roadmap.md"})` ||
		cands[1].CWD != subWS || !cands[1].AfterError {
		t.Fatalf("unexpected candidate 1: %+v", cands[1])
	}

	trailing := res.Meta.TrailingReadCandidates
	if len(trailing) != 2 {
		t.Fatalf("got %d trailing candidates, want 2: %+v", len(trailing), trailing)
	}
	if trailing[0].ToolName != "exec_command" || trailing[0].Command != "cat docs/architecture/boundaries.md" ||
		trailing[0].CWD != ws || !trailing[0].AfterError {
		t.Fatalf("unexpected trailing[0]: %+v", trailing[0])
	}
	if trailing[1].ToolName != "Bash" || trailing[1].Command != "head -n 20 CONTEXT.md" ||
		trailing[1].CWD != subWS || !trailing[1].AfterError {
		t.Fatalf("unexpected trailing[1]: %+v", trailing[1])
	}
}

func TestCodexSQLiteRawReadCandidatesAndTrailing(t *testing.T) {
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
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'cmd-ok', 'commandExecution', '{"command":"cat AGENTS.md","cwd":"`+ws+`","aggregatedOutput":"ok","exitCode":0,"status":"completed"}', 2, 1, 1764720002000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'cmd-fail', 'commandExecution', '{"command":"go test ./...","cwd":"`+ws+`","aggregatedOutput":"FAIL","exitCode":1,"status":"failed"}', 3, 1, 1764720003000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'mcp-read', 'mcpToolCall', '{"server":"fs","tool":"read_file","arguments":{"path":"docs/roadmap.md"},"result":"ok","status":"completed"}', 4, 1, 1764720004000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'dyn-read', 'dynamicToolCall', '{"tool":"read_file","arguments":{"paths":["a.md","b.md"]},"result":"ok","status":"completed"}', 5, 1, 1764720005000)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-1', 'a-1', 'agentMessage', '{"text":"Checked docs."}', 6, 1, 1764720006000)`,
		// Incomplete turn 2 with a completed commandExecution -> goes to TrailingReadCandidates
		`INSERT INTO thread_turns VALUES ('`+threadID+`', 'turn-2', 'in_progress', '', 1764720100000, 0, 2)`,
		`INSERT INTO thread_items VALUES ('`+threadID+`', 'turn-2', 'cmd-trail', 'commandExecution', '{"command":"head -n 5 CONTEXT.md","cwd":"`+ws+`","aggregatedOutput":"ok","exitCode":0,"status":"completed"}', 7, 1, 1764720101000)`,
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
		!res.Meta.TrailingReadCandidates[0].AfterError {
		t.Fatalf("unexpected trailing candidates: %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestClaudeCodeRawReadCandidatesThreeLevelCWDErrorOrderAndTrailing(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))
	lineSubDir := mustMkdir(t, filepath.Join(ws, "app"))
	paramSubDir := mustMkdir(t, filepath.Join(ws, "kit"))
	sessionPath := filepath.Join(dir, "projects", "slug", "claude-reads.jsonl")

	lines := []string{
		// Line 0: sets workspace path
		`{"type":"user","uuid":"u1","sessionId":"claude-reads","cwd":"` + ws + `","timestamp":"2026-12-15T10:00:00Z","message":{"role":"user","content":"Check files"}}`,
		// Assistant calls Read (falls back to rec.cwd = lineSubDir) + Bash (fails)
		`{"type":"assistant","uuid":"a1","cwd":"` + lineSubDir + `","timestamp":"2026-12-15T10:00:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"AGENTS.md"}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"go test"}}]}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-12-15T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"},{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":"FAIL"}]}}`,
		// Assistant calls Read with explicit param cwd = paramSubDir (highest priority) -> AfterError=true
		`{"type":"assistant","uuid":"a2","cwd":"` + lineSubDir + `","timestamp":"2026-12-15T10:00:03Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu3","name":"Read","input":{"file_path":"AGENTS.md","cwd":"` + paramSubDir + `"}}]}}`,
		`{"type":"user","uuid":"u3","timestamp":"2026-12-15T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu3","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-12-15T10:00:05Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}]}}`,
		// Interrupted turn with completed Read -> TrailingReadCandidates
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
		!res.Meta.TrailingReadCandidates[0].AfterError {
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
		// read with relative path and no cwd -> must fill st.meta.WorkspacePath
		`{"type":"message","id":"a1","timestamp":"2026-12-15T10:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p1","name":"read","arguments":{"path":"docs/roadmap.md"}}]}}`,
		`{"type":"message","id":"tr1","timestamp":"2026-12-15T10:00:03Z","message":{"role":"toolResult","toolCallId":"p1","toolName":"read","isError":false,"content":[{"type":"text","text":"# Roadmap"}]}}`,
		// bash fails -> sets seenError
		`{"type":"message","id":"a2","timestamp":"2026-12-15T10:00:04Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p2","name":"bash","arguments":{"command":"go test ./..."}}]}}`,
		`{"type":"message","id":"tr2","timestamp":"2026-12-15T10:00:05Z","message":{"role":"toolResult","toolCallId":"p2","toolName":"bash","isError":true,"content":[{"type":"text","text":"FAIL"}]}}`,
		// read after error -> AfterError=true
		`{"type":"message","id":"a3","timestamp":"2026-12-15T10:00:06Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"p3","name":"read","arguments":{"path":"AGENTS.md"}}]}}`,
		`{"type":"message","id":"tr3","timestamp":"2026-12-15T10:00:07Z","message":{"role":"toolResult","toolCallId":"p3","toolName":"read","isError":false,"content":[{"type":"text","text":"# AGENTS"}]}}`,
		`{"type":"message","id":"a4","timestamp":"2026-12-15T10:00:08Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Done."}]}}`,
		// Aborted turn with completed read -> TrailingReadCandidates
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
		!res.Meta.TrailingReadCandidates[0].AfterError {
		t.Fatalf("unexpected trailing candidates: %+v", res.Meta.TrailingReadCandidates)
	}
}

func TestRawReadCandidatesPerTurnCap(t *testing.T) {
	var cands []RawReadCandidate
	for range maxTurnReadCandidates + 25 {
		cand, ok := extractRawReadCandidate("read_file", map[string]any{"path": "AGENTS.md"}, "/repo", false)
		if !ok {
			t.Fatalf("expected valid candidate")
		}
		cands = appendRawReadCandidate(cands, cand)
	}
	if len(cands) != maxTurnReadCandidates {
		t.Fatalf("len(cands) = %d, want cap %d", len(cands), maxTurnReadCandidates)
	}
}
