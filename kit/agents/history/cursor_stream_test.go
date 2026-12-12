package history

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func appendToFile(t *testing.T, filePath, extra string) {
	t.Helper()
	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open append %s: %v", filePath, err)
	}
	defer f.Close()
	if _, err := f.WriteString(extra); err != nil {
		t.Fatalf("append %s: %v", filePath, err)
	}
}

func statSourceFile(t *testing.T, kind AgentKind, filePath string) SourceFile {
	t.Helper()
	src, _, ok := inspectSourceHeader(filePath, nil)
	if !ok {
		t.Fatalf("inspectSourceHeader(%s) failed", filePath)
	}
	src.AgentKind = kind
	return src
}

func TestIncrementalCursorPartialLineOpenTurnAndUnchangedSkip(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "live-repo"))

	t.Run("Pi live session: completed turn -> open toolUse turn + partial EOF line -> completed turn", func(t *testing.T) {
		piFile := filepath.Join(dir, "live-pi.jsonl")
		header := `{"type":"session","version":3,"id":"pi-live","timestamp":"2026-12-10T10:00:00Z","cwd":"` + ws + `"}` + "\n"
		turn0 := `{"type":"message","id":"u0","timestamp":"2026-12-10T10:01:00Z","message":{"role":"user","content":"Turn 0 Q"}}` + "\n" +
			`{"type":"message","id":"a0","timestamp":"2026-12-10T10:01:03Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Turn 0 A"}]}}` + "\n"
		turn1Open := `{"type":"message","id":"u1","timestamp":"2026-12-10T10:02:00Z","message":{"role":"user","content":"Turn 1 Q"}}` + "\n" +
			`{"type":"message","id":"a1-tool","timestamp":"2026-12-10T10:02:01Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc1","name":"bash","arguments":{"command":"pwd"}}]}}` + "\n"
		partialLine := `{"type":"message","id":"tr1","timestamp":"2026-12-10T10:02:02Z","message":{"role":"toolResult"`

		// Phase 1: Turn 0 complete, Turn 1 mid-toolUse, plus an unterminated partial JSONL line at EOF.
		mustWriteFile(t, piFile, header+turn0+turn1Open+partialLine)
		src1 := statSourceFile(t, agents.HostPi, piFile)
		_, turns1, traces1, res1 := collectAllStream(t, src1, ParseOptions{IncludeToolTraces: true})

		wantResumeAfterTurn0 := int64(len(header + turn0))
		if len(turns1) != 1 || turns1[0].TurnIndex != 0 || turns1[0].Question != "Turn 0 Q" || len(traces1) != 0 {
			t.Fatalf("Phase 1 unexpected turns=%+v traces=%+v", turns1, traces1)
		}
		if !res1.NextCursor.HasOpenTurn || res1.NextCursor.ResumeByteOffset != wantResumeAfterTurn0 || res1.NextCursor.NextTurnIndex != 1 {
			t.Fatalf("Phase 1 cursor = %+v, want ResumeByteOffset=%d", res1.NextCursor, wantResumeAfterTurn0)
		}

		// O(1) fast-path check while file is unchanged on disk.
		if !CursorMatchesUnchanged(src1, res1.NextCursor) {
			t.Fatalf("expected CursorMatchesUnchanged=true for identical stat & head fingerprint")
		}

		// Phase 2: finish flushing the partial toolResult line AND append final stopReason="stop" assistant reply.
		restOfPartial := `,"toolCallId":"tc1","toolName":"bash","isError":false,"content":[{"type":"text","text":"/repo"}]}}` + "\n"
		turn1Final := `{"type":"message","id":"a1-done","timestamp":"2026-12-10T10:02:05Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Turn 1 Final A"}]}}` + "\n"
		appendToFile(t, piFile, restOfPartial+turn1Final)

		src2 := statSourceFile(t, agents.HostPi, piFile)
		if CursorMatchesUnchanged(src2, res1.NextCursor) {
			t.Fatalf("expected CursorMatchesUnchanged=false after file grew")
		}
		meta2, turns2, traces2, res2 := collectAllStream(t, src2, ParseOptions{
			Cursor:            &res1.NextCursor,
			IncludeToolTraces: true,
		})
		if res2.Diagnostics.ResetFromZero {
			t.Fatalf("unexpected ResetFromZero on valid append")
		}
		if meta2.SessionID != "pi-live" || meta2.WorkspacePath != ws {
			t.Fatalf("Phase 2 meta lost header context on seek resume: %+v", meta2)
		}
		if len(turns2) != 1 || turns2[0].TurnIndex != 1 || turns2[0].MessageID != "turn:u1" ||
			turns2[0].Question != "Turn 1 Q" || turns2[0].Answer != "Turn 1 Final A" || turns2[0].ToolCount != 1 {
			t.Fatalf("Phase 2 unexpected incremental turn: %+v", turns2)
		}
		if len(traces2) != 1 || traces2[0].MessageID != "tool:tc1" {
			t.Fatalf("Phase 2 unexpected incremental trace: %+v", traces2)
		}
		if res2.NextCursor.HasOpenTurn || res2.NextCursor.NextTurnIndex != 2 || res2.NextCursor.ResumeByteOffset != src2.FileSize {
			t.Fatalf("Phase 2 cursor = %+v, want settled at %d", res2.NextCursor, src2.FileSize)
		}

		// Phase 3: re-run with settled cursor and no new writes -> 0 lines read, 0 turns emitted.
		_, turns3, traces3, res3 := collectAllStream(t, src2, ParseOptions{Cursor: &res2.NextCursor, IncludeToolTraces: true})
		if len(turns3) != 0 || len(traces3) != 0 || res3.Diagnostics.LinesRead != 0 || res3.NextCursor.NextTurnIndex != 2 {
			t.Fatalf("Phase 3 expected no-op at EOF: turns=%d traces=%d diag=%+v", len(turns3), len(traces3), res3.Diagnostics)
		}
	})

	t.Run("Open in-flight turn holdback across Codex, Claude Code, and Antigravity", func(t *testing.T) {
		// Claude Code: streaming partial assistant chunk with "stop_reason": null held back until "end_turn" arrives.
		claudeFile := filepath.Join(dir, "live-claude.jsonl")
		cTurn0 := `{"type":"user","uuid":"cu0","sessionId":"cs1","cwd":"` + ws + `","timestamp":"2026-12-10T11:00:00Z","message":{"role":"user","content":"Q0"}}` + "\n" +
			`{"type":"assistant","uuid":"ca0","timestamp":"2026-12-10T11:00:01Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"A0"}]}}` + "\n"
		cTurn1Partial := `{"type":"user","uuid":"cu1","timestamp":"2026-12-10T11:01:00Z","message":{"role":"user","content":"Q1"}}` + "\n" +
			`{"type":"assistant","uuid":"ca1-part","timestamp":"2026-12-10T11:01:01Z","message":{"role":"assistant","stop_reason":null,"content":[{"type":"text","text":"Thinking preamble..."}]}}` + "\n"
		mustWriteFile(t, claudeFile, cTurn0+cTurn1Partial)

		_, cTurns1, _, cRes1 := collectAllStream(t, statSourceFile(t, agents.HostClaudeCode, claudeFile), ParseOptions{})
		if len(cTurns1) != 1 || !cRes1.NextCursor.HasOpenTurn || cRes1.NextCursor.ResumeByteOffset != int64(len(cTurn0)) {
			t.Fatalf("Claude partial stop_reason=null should hold back Q1: turns=%+v cur=%+v", cTurns1, cRes1.NextCursor)
		}
		appendToFile(t, claudeFile,
			`{"type":"assistant","uuid":"ca1-tool","timestamp":"2026-12-10T11:01:02Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"ct1","name":"Read","input":{"file_path":"a.go"}}]}}`+"\n"+
				`{"type":"user","uuid":"cr1","timestamp":"2026-12-10T11:01:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"ct1","content":"pkg"}]}}`+"\n"+
				`{"type":"assistant","uuid":"ca1-end","timestamp":"2026-12-10T11:01:05Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Final Claude A1"}]}}`+"\n")
		_, cTurns2, _, cRes2 := collectAllStream(t, statSourceFile(t, agents.HostClaudeCode, claudeFile), ParseOptions{Cursor: &cRes1.NextCursor})
		if len(cTurns2) != 1 || cTurns2[0].TurnIndex != 1 || cTurns2[0].Answer != "Final Claude A1" || cRes2.NextCursor.HasOpenTurn {
			t.Fatalf("Claude resumed Q1 unexpected: turns=%+v cur=%+v", cTurns2, cRes2.NextCursor)
		}

		// Antigravity: IN_PROGRESS planner response held back until DONE arrives.
		agyFile := filepath.Join(dir, ".gemini", "antigravity", "brain", "11111111-1111-4111-8111-111111111111", ".system_generated", "logs", "transcript.jsonl")
		aTurn0 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T12:00:00Z","content":"Agy Q0"}` + "\n" +
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T12:00:02Z","content":"Agy A0"}` + "\n"
		aTurn1Open := `{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T12:01:00Z","content":"Agy Q1"}` + "\n" +
			`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"IN_PROGRESS","created_at":"2026-12-10T12:01:01Z","content":"streaming..."}` + "\n"
		mustWriteFile(t, agyFile, aTurn0+aTurn1Open)

		_, aTurns1, _, aRes1 := collectAllStream(t, statSourceFile(t, agents.HostAntigravity, agyFile), ParseOptions{})
		if len(aTurns1) != 1 || !aRes1.NextCursor.HasOpenTurn || aRes1.NextCursor.ResumeByteOffset != int64(len(aTurn0)) {
			t.Fatalf("Antigravity IN_PROGRESS should hold back Q1: turns=%+v cur=%+v", aTurns1, aRes1.NextCursor)
		}
		appendToFile(t, agyFile, `{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T12:01:05Z","content":"Agy Final A1"}`+"\n")
		_, aTurns2, _, aRes2 := collectAllStream(t, statSourceFile(t, agents.HostAntigravity, agyFile), ParseOptions{Cursor: &aRes1.NextCursor})
		if len(aTurns2) != 1 || aTurns2[0].TurnIndex != 1 || aTurns2[0].MessageID != "turn:11111111-1111-4111-8111-111111111111:2:4" ||
			aTurns2[0].Answer != "Agy Final A1" || aRes2.NextCursor.HasOpenTurn {
			t.Fatalf("Antigravity resumed Q1 unexpected: turns=%+v cur=%+v", aTurns2, aRes2.NextCursor)
		}
	})
}

func TestFileTruncationAndMidFileRewriteTriggerResetFromZero(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "rewrite-repo"))
	filePath := filepath.Join(dir, "codex-rewrite.jsonl")

	// Pad header beyond 4 KiB so a rewrite after 4 KiB keeps HeadFingerprint identical
	// while changing BoundaryFingerprint near ResumeByteOffset!
	padding := strings.Repeat("x", 5000)
	header := `{"type":"session_meta","timestamp":"2026-12-10T10:00:00Z","payload":{"id":"s-rw","cwd":"` + ws + `","notes":"` + padding + `"}}` + "\n"
	turn0 := `{"timestamp":"2026-12-10T10:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t0","message":"Original Q0"}}` + "\n" +
		`{"timestamp":"2026-12-10T10:01:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t0","last_agent_message":"Original A0"}}` + "\n"
	mustWriteFile(t, filePath, header+turn0)

	_, turns1, _, res1 := collectAllStream(t, statSourceFile(t, agents.HostCodex, filePath), ParseOptions{})
	if len(turns1) != 1 || res1.Diagnostics.ResetFromZero {
		t.Fatalf("initial parse unexpected: turns=%+v diag=%+v", turns1, res1.Diagnostics)
	}

	// Case 1: Mid-file rewrite after 4 KiB head that ALSO grows the file -> HeadFingerprint matches, BoundaryFingerprint mismatches!
	rewritten := header +
		`{"timestamp":"2026-12-10T10:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t0-new","message":"Rewritten Q0"}}` + "\n" +
		`{"timestamp":"2026-12-10T10:01:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t0-new","last_agent_message":"Rewritten A0"}}` + "\n" +
		`{"timestamp":"2026-12-10T10:02:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t1-new","message":"New Q1"}}` + "\n" +
		`{"timestamp":"2026-12-10T10:02:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1-new","last_agent_message":"New A1"}}` + "\n"
	mustWriteFile(t, filePath, rewritten)

	_, turns2, _, res2 := collectAllStream(t, statSourceFile(t, agents.HostCodex, filePath), ParseOptions{Cursor: &res1.NextCursor})
	if !res2.Diagnostics.ResetFromZero {
		t.Fatalf("expected ResetFromZero=true when BoundaryFingerprint mismatched after 4 KiB head")
	}
	if len(turns2) != 2 || turns2[0].TurnIndex != 0 || turns2[0].MessageID != "t0-new" || turns2[1].TurnIndex != 1 || turns2[1].MessageID != "t1-new" {
		t.Fatalf("unexpected turns after ResetFromZero: %+v", turns2)
	}

	// Case 2: Truncation (file shrinks below ResumeByteOffset) -> ResetFromZero=true.
	mustWriteFile(t, filePath, header+turn0)
	_, turns3, _, res3 := collectAllStream(t, statSourceFile(t, agents.HostCodex, filePath), ParseOptions{Cursor: &res2.NextCursor})
	if !res3.Diagnostics.ResetFromZero || len(turns3) != 1 || turns3[0].TurnIndex != 0 || turns3[0].MessageID != "t0" {
		t.Fatalf("expected ResetFromZero=true on file truncation: diag=%+v turns=%+v", res3.Diagnostics, turns3)
	}
}

func TestOversizedLineDrainMalformedLinesAndSymlinkRejection(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "robust-repo"))

	t.Run("oversize single JSONL line (>MaxLineBytes) and malformed line do not abort file", func(t *testing.T) {
		piFile := filepath.Join(dir, "oversize.jsonl")
		header := `{"type":"session","id":"pi-big","cwd":"` + ws + `"}` + "\n"
		malformed := `{broken json line` + "\n"
		// 200 KiB line when MaxLineBytes is set to 8 KiB (forces multi-ReadSlice ErrBufferFull drain).
		oversize := `{"type":"message","id":"big","message":{"role":"toolResult","content":"` + strings.Repeat("A", 200<<10) + `"}}` + "\n"
		validTurn := `{"type":"message","id":"u-after","timestamp":"2026-12-10T10:05:00Z","message":{"role":"user","content":"Question after huge line"}}` + "\n" +
			`{"type":"message","id":"a-after","timestamp":"2026-12-10T10:05:02Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Survived huge line!"}]}}` + "\n"
		mustWriteFile(t, piFile, header+malformed+oversize+validTurn)

		src := statSourceFile(t, agents.HostPi, piFile)
		_, turns, _, res := collectAllStream(t, src, ParseOptions{MaxLineBytes: 8 << 10})
		if res.Diagnostics.MalformedLinesSkipped != 1 || res.Diagnostics.OversizedLinesSkipped != 1 {
			t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
		}
		if len(turns) != 1 || turns[0].Question != "Question after huge line" || turns[0].Answer != "Survived huge line!" {
			t.Fatalf("unexpected turns after oversize drain: %+v", turns)
		}
		if res.NextCursor.ResumeByteOffset != src.FileSize {
			t.Fatalf("cursor byte offset %d != file size %d", res.NextCursor.ResumeByteOffset, src.FileSize)
		}
	})

	t.Run("symlink SourcePath and symlink AuxFullPath are rejected", func(t *testing.T) {
		realTranscript := filepath.Join(dir, "real-transcript.jsonl")
		mustWriteFile(t, realTranscript,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","truncated_fields":["content"],"content":"short"}`+"\n"+
				`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"reply"}`+"\n")

		linkTranscript := filepath.Join(dir, "symlink-transcript.jsonl")
		if err := os.Symlink(realTranscript, linkTranscript); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := ParseFileStream(context.Background(), SourceFile{
			AgentKind:  agents.HostAntigravity,
			SourcePath: linkTranscript,
		}, ParseOptions{}, ParseCallbacks{}); err == nil {
			t.Fatalf("expected error for symlink SourcePath")
		}

		// Now test real transcript.jsonl paired with a symlink transcript_full.jsonl.
		agyLogDir := filepath.Join(dir, "agy-sym-aux")
		compactPath := filepath.Join(agyLogDir, "transcript.jsonl")
		mustWriteFile(t, compactPath,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","truncated_fields":["content"],"content":"short"}`+"\n"+
				`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"reply"}`+"\n")
		secretFile := filepath.Join(dir, "outside-full.jsonl")
		mustWriteFile(t, secretFile, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"leaked"}`+"\n")
		if err := os.Symlink(secretFile, filepath.Join(agyLogDir, "transcript_full.jsonl")); err != nil {
			t.Fatalf("symlink full: %v", err)
		}
		if _, err := ParseFileStream(context.Background(), SourceFile{
			AgentKind:  agents.HostAntigravity,
			SourcePath: compactPath,
		}, ParseOptions{}, ParseCallbacks{}); err == nil {
			t.Fatalf("expected error for symlink sibling transcript_full.jsonl")
		}
	})

	t.Run("promptless Codex subagent openTurnStartOffset incremental resume", func(t *testing.T) {
		rolloutPath := filepath.Join(dir, "rollout-2026-12-12T10-00-00-019b2222-3333-7444-8555-666677778888.jsonl")
		hdrLines := strings.Join([]string{
			`{"timestamp":"2026-12-12T10:00:00Z","type":"session_meta","payload":{"id":"019b2222-3333-7444-8555-666677778888","cwd":"/Users/dev/repo","source":{"subagent":{"thread_spawn":{"parent_thread_id":"019b1111-1111-7111-8111-111111111111","agent_role":"explorer"}}}}}`,
			`{"timestamp":"2026-12-12T10:00:01Z","type":"turn_context","payload":{"cwd":"/Users/dev/repo"}}`,
		}, "\n") + "\n"
		commentaryLine := `{"timestamp":"2026-12-12T10:00:02Z","type":"event_msg","payload":{"turn_id":"sub-turn-1","type":"item_completed","item":{"type":"AgentMessage","phase":"commentary","content":[{"type":"output_text","text":"Inspecting unified_schema.sql..."}]}}}` + "\n"
		callLine := `{"timestamp":"2026-12-12T10:00:03Z","type":"response_item","payload":{"type":"function_call","call_id":"sub-call-1","name":"exec_command","arguments":"{\"cmd\":\"ls core/domain\"}"}}` + "\n"

		mustWriteFile(t, rolloutPath, hdrLines+commentaryLine+callLine)
		src1 := statSourceFile(t, agents.HostCodex, rolloutPath)

		var turns1 []ParsedTurn
		res1, err := ParseFileStream(context.Background(), src1, ParseOptions{IncludeToolTraces: true}, ParseCallbacks{
			OnTurn: func(pt ParsedTurn) error {
				turns1 = append(turns1, pt)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("pass 1 ParseFileStream: %v", err)
		}
		if len(turns1) != 0 || !res1.NextCursor.HasOpenTurn || res1.NextCursor.NextTurnIndex != 0 {
			t.Fatalf("expected open promptless subagent turn on pass 1, got turns=%d cursor=%+v", len(turns1), res1.NextCursor)
		}
		if res1.NextCursor.ResumeByteOffset != int64(len(hdrLines)) {
			t.Fatalf("expected ResumeByteOffset=%d (start of commentary line), got %d", len(hdrLines), res1.NextCursor.ResumeByteOffset)
		}

		// Append tool output + final completion and resume from cursor.
		completionTail := strings.Join([]string{
			`{"timestamp":"2026-12-12T10:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"sub-call-1","output":"history_import.go"}}`,
			`{"timestamp":"2026-12-12T10:00:05Z","type":"event_msg","payload":{"turn_id":"sub-turn-1","type":"task_complete","last_agent_message":"Subagent inspection complete."}}`,
		}, "\n") + "\n"
		mustWriteFile(t, rolloutPath, hdrLines+commentaryLine+callLine+completionTail)
		src2 := statSourceFile(t, agents.HostCodex, rolloutPath)

		var turns2 []ParsedTurn
		var traces2 []ParsedToolTrace
		res2, err := ParseFileStream(context.Background(), src2, ParseOptions{
			Cursor:            &res1.NextCursor,
			IncludeToolTraces: true,
		}, ParseCallbacks{
			OnTurn: func(pt ParsedTurn) error {
				turns2 = append(turns2, pt)
				return nil
			},
			OnTrace: func(tr ParsedToolTrace) error {
				traces2 = append(traces2, tr)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("pass 2 ParseFileStream: %v", err)
		}
		if res2.Diagnostics.ResetFromZero {
			t.Fatalf("expected incremental resume without ResetFromZero, got %+v", res2.Diagnostics)
		}
		if len(turns2) != 1 || turns2[0].Answer != "Subagent inspection complete." || len(traces2) != 1 {
			t.Fatalf("expected 1 completed subagent turn and 1 trace on resume, got turns=%+v traces=%+v", turns2, traces2)
		}
		if res2.NextCursor.HasOpenTurn || res2.NextCursor.ResumeByteOffset != src2.FileSize {
			t.Fatalf("expected closed cursor at EOF, got %+v (size=%d)", res2.NextCursor, src2.FileSize)
		}
	})

	t.Run("multi-byte UTF-8 tool error truncation stays valid UTF-8", func(t *testing.T) {
		longCJKError := strings.Repeat("错误排查", 120) // 1440 bytes; byte 1000 falls inside a 3-byte UTF-8 rune
		claudePath := filepath.Join(dir, "claude-utf8-err.jsonl")
		mustWriteFile(t, claudePath, strings.Join([]string{
			`{"type":"user","sessionId":"claude-utf8","cwd":"/Users/dev/repo","uuid":"u1","timestamp":"2026-12-12T10:00:00Z","message":{"role":"user","content":"run check"}}`,
			`{"type":"assistant","sessionId":"claude-utf8","cwd":"/Users/dev/repo","uuid":"a1","timestamp":"2026-12-12T10:00:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"make"}}]}}`,
			`{"type":"user","sessionId":"claude-utf8","cwd":"/Users/dev/repo","uuid":"u2","timestamp":"2026-12-12T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu-1","is_error":true,"content":"` + longCJKError + `"}]}}`,
			`{"type":"assistant","sessionId":"claude-utf8","cwd":"/Users/dev/repo","uuid":"a2","timestamp":"2026-12-12T10:00:03Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Handled error."}]}}`,
		}, "\n")+"\n")

		var claudeTraces []ParsedToolTrace
		_, err := ParseFileStream(context.Background(), statSourceFile(t, agents.HostClaudeCode, claudePath), ParseOptions{IncludeToolTraces: true}, ParseCallbacks{
			OnTrace: func(tr ParsedToolTrace) error {
				claudeTraces = append(claudeTraces, tr)
				return nil
			},
		})
		if err != nil || len(claudeTraces) != 1 {
			t.Fatalf("claude parse err=%v traces=%d", err, len(claudeTraces))
		}
		if len(claudeTraces[0].ErrorMessage) == 0 || len(claudeTraces[0].ErrorMessage) > 1000 || strings.ContainsRune(claudeTraces[0].ErrorMessage, '\uFFFD') {
			t.Fatalf("expected valid truncated UTF-8 error in claude trace, len=%d", len(claudeTraces[0].ErrorMessage))
		}

		piPath := filepath.Join(dir, "pi-utf8-err.jsonl")
		mustWriteFile(t, piPath, strings.Join([]string{
			`{"type":"session","version":3,"id":"pi-utf8","timestamp":"2026-12-12T10:00:00Z","cwd":"/Users/dev/repo"}`,
			`{"type":"message","id":"m1","timestamp":"2026-12-12T10:00:01Z","message":{"role":"user","content":"run check"}}`,
			`{"type":"message","id":"m2","timestamp":"2026-12-12T10:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc-1","name":"bash","arguments":{"command":"make"}}]}}`,
			`{"type":"message","id":"m3","timestamp":"2026-12-12T10:00:03Z","message":{"role":"toolResult","toolCallId":"tc-1","toolName":"bash","isError":true,"content":[{"type":"text","text":"` + longCJKError + `"}]}}`,
			`{"type":"message","id":"m4","timestamp":"2026-12-12T10:00:04Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Handled error."}]}}`,
		}, "\n")+"\n")

		var piTraces []ParsedToolTrace
		_, err = ParseFileStream(context.Background(), statSourceFile(t, agents.HostPi, piPath), ParseOptions{IncludeToolTraces: true}, ParseCallbacks{
			OnTrace: func(tr ParsedToolTrace) error {
				piTraces = append(piTraces, tr)
				return nil
			},
		})
		if err != nil || len(piTraces) != 1 {
			t.Fatalf("pi parse err=%v traces=%d", err, len(piTraces))
		}
		if len(piTraces[0].ErrorMessage) == 0 || len(piTraces[0].ErrorMessage) > 1000 || strings.ContainsRune(piTraces[0].ErrorMessage, '\uFFFD') {
			t.Fatalf("expected valid truncated UTF-8 error in pi trace, len=%d", len(piTraces[0].ErrorMessage))
		}
	})
}
