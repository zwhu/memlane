package history

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func collectAllStream(t *testing.T, src SourceFile, opts ParseOptions) (ParsedSessionMeta, []ParsedTurn, []ParsedToolTrace, ParseResult) {
	t.Helper()
	var (
		gotMeta   ParsedSessionMeta
		metaCalls int
		turns     []ParsedTurn
		traces    []ParsedToolTrace
	)
	res, err := ParseFileStream(context.Background(), src, opts, ParseCallbacks{
		OnMeta: func(m ParsedSessionMeta) error {
			metaCalls++
			gotMeta = m
			return nil
		},
		OnTurn: func(turn ParsedTurn) error {
			turns = append(turns, turn)
			return nil
		},
		OnTrace: func(trace ParsedToolTrace) error {
			traces = append(traces, trace)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ParseFileStream(%s, %s): %v", src.AgentKind, src.SourcePath, err)
	}
	if metaCalls != 1 {
		t.Fatalf("OnMeta called %d times, want 1", metaCalls)
	}
	return gotMeta, turns, traces, res
}

func TestParseCodexMainForkSubagentAndEncryptedRedaction(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "repo"))

	t.Run("dual-track main session with fork cutoff, aborted turn, media placeholder, and tool traces", func(t *testing.T) {
		const (
			sessionID = "11111111-2222-4333-8444-555555555555"
			parentID  = "99999999-8888-4777-8666-555555555555"
		)
		rolloutPath := filepath.Join(dir, "rollout-"+sessionID+".jsonl")
		lines := []string{
			// Forked ordinary session (not tui_side_chat): pre-fork history before 10:00:00Z must be skipped.
			mustJSONLine(t, jsonObject{
				"type":      "session_meta",
				"timestamp": "2026-12-10T10:00:00Z",
				"payload": jsonObject{
					"id":             sessionID,
					"cwd":            ws,
					"thread_source":  "user",
					"forked_from_id": parentID,
					"history_mode":   "default",
					"timestamp":      "2026-12-10T10:00:00Z",
				},
			}),
			// Pre-fork copied turn (must be ignored).
			`{"timestamp":"2026-12-10T09:55:00Z","type":"event_msg","payload":{"type":"user_message","message":"Pre-fork old question"}}`,
			`{"timestamp":"2026-12-10T09:55:05Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"Pre-fork old answer"}}`,
			// Injected wrappers (must be ignored).
			`{"timestamp":"2026-12-10T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\ncwd: /repo\n</environment_context>"}]}}`,
			`{"timestamp":"2026-12-10T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for repo"}]}}`,
			// Turn 0: echoed across response_item + event_msg, with a shell tool call + self-capture tool call + commentary + final answer.
			`{"timestamp":"2026-12-10T10:01:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix SQLite WAL limit"}]}}`,
			`{"timestamp":"2026-12-10T10:01:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","id":"u-1","content":[{"type":"text","text":"Fix SQLite WAL limit"}]}}}`,
			`{"timestamp":"2026-12-10T10:01:01Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"AgentMessage","phase":"commentary","content":[{"type":"text","text":"Inspecting opener..."}]}}}`,
			`{"timestamp":"2026-12-10T10:01:02Z","type":"response_item","payload":{"type":"function_call","call_id":"call-1","name":"exec_command","arguments":"{\"cmd\":\"go test ./core/domain/...\"}"}}`,
			`{"timestamp":"2026-12-10T10:01:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"ok"}}`,
			`{"timestamp":"2026-12-10T10:01:03Z","type":"response_item","payload":{"type":"function_call","call_id":"call-self","name":"mcp__memlane__recall","arguments":"{\"query\":\"wal\"}"}}`,
			`{"timestamp":"2026-12-10T10:01:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-self","output":"{}"}}`,
			`{"timestamp":"2026-12-10T10:01:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Configured journal_size_limit=4194304."}]}}`,
			`{"timestamp":"2026-12-10T10:01:06Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","last_agent_message":"Configured journal_size_limit=4194304."}}`,
			// Aborted turn (must be skipped and not hold open cursor).
			`{"timestamp":"2026-12-10T10:02:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"turn-aborted","message":"Cancel this turn"}}`,
			`{"timestamp":"2026-12-10T10:02:01Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-aborted"}}`,
			// Turn 1: media-only prompt.
			`{"timestamp":"2026-12-10T10:03:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"turn-2","images":["a.png","b.png"]}}`,
			`{"timestamp":"2026-12-10T10:03:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2","last_agent_message":"Reviewed both screenshots."}}`,
		}
		mustWriteFile(t, rolloutPath, strings.Join(lines, "\n")+"\n")

		src := SourceFile{AgentKind: agents.HostCodex, SourcePath: rolloutPath, TitleHint: "SQLite WAL"}
		meta, turns, traces, res := collectAllStream(t, src, ParseOptions{IncludeToolTraces: true})

		if meta.SessionID != sessionID || meta.ParentSessionID != "" || meta.SubagentRole != "" || meta.WorkspacePath != ws || meta.HostTitle != "SQLite WAL" {
			t.Fatalf("unexpected meta: %+v", meta)
		}
		if len(turns) != 2 {
			t.Fatalf("got %d turns, want 2: %+v", len(turns), turns)
		}
		if turns[0].TurnIndex != 0 || turns[0].MessageID != "turn-1" || turns[0].Question != "Fix SQLite WAL limit" ||
			turns[0].Answer != "Configured journal_size_limit=4194304." || turns[0].ToolCount != 1 {
			t.Fatalf("unexpected turn 0: %+v", turns[0])
		}
		if turns[1].TurnIndex != 1 || turns[1].MessageID != "turn-2" || turns[1].Question != "[图片 ×2]" || turns[1].Answer != "Reviewed both screenshots." {
			t.Fatalf("unexpected turn 1: %+v", turns[1])
		}
		if len(traces) != 1 || traces[0].MessageID != "tool:call-1" || traces[0].ToolName != "exec_command" || traces[0].Status != ToolStatusUnknown {
			t.Fatalf("unexpected traces (self tool should be filtered): %+v", traces)
		}
		if res.NextCursor.HasOpenTurn || res.NextCursor.NextTurnIndex != 2 || res.NextCursor.ResumeByteOffset != res.NextCursor.FileSize {
			t.Fatalf("unexpected final cursor: %+v", res.NextCursor)
		}
	})

	t.Run("subagent encrypted_content redacted without ciphertext leak", func(t *testing.T) {
		const (
			parentUUID = "11111111-2222-4333-8444-555555555555"
			childUUID  = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		)
		childPath := filepath.Join(dir, "rollout-sub-"+childUUID+".jsonl")
		lines := []string{
			mustJSONLine(t, jsonObject{
				"type":      "session_meta",
				"timestamp": "2026-12-10T11:00:00Z",
				"payload": jsonObject{
					"id":               childUUID,
					"cwd":              ws,
					"parent_thread_id": parentUUID,
					"thread_source":    "subagent",
					"agent_path":       "/root/aux_implement",
					"source": jsonObject{
						"subagent": jsonObject{
							"thread_spawn": jsonObject{
								"parent_thread_id": parentUUID,
								"agent_path":       "/root/aux_implement",
								"agent_role":       "default",
							},
						},
					},
				},
			}),
			mustJSONLine(t, jsonObject{
				"timestamp": "2026-12-10T11:00:01Z",
				"type":      "response_item",
				"payload": jsonObject{
					"type": "agent_message",
					"content": []any{
						jsonObject{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: /root/aux_implement\nPayload:\n"},
						jsonObject{"type": "encrypted_content", "encrypted_content": "gAAAAABsuperSecretCiphertextDoNotLeak"},
					},
					"internal_chat_message_metadata_passthrough": jsonObject{"turn_id": "turn-sub-9"},
				},
			}),
			`{"timestamp":"2026-12-10T11:01:00Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-sub-9","last_agent_message":"Subagent module completed."}}`,
		}
		mustWriteFile(t, childPath, strings.Join(lines, "\n")+"\n")

		meta, turns, _, _ := collectAllStream(t, SourceFile{AgentKind: agents.HostCodex, SourcePath: childPath}, ParseOptions{})
		if meta.SessionID != childUUID || meta.ParentSessionID != parentUUID || meta.SubagentRole != "aux_implement" {
			t.Fatalf("unexpected subagent meta: %+v", meta)
		}
		if len(turns) != 1 {
			t.Fatalf("got %d turns, want 1", len(turns))
		}
		wantQ := "Message Type: NEW_TASK\nTask name: /root/aux_implement\n[Payload encrypted by Codex host]"
		if turns[0].PromptRole != PromptRoleSystem || turns[0].MessageID != "turn-sub-9" ||
			turns[0].Question != wantQ || strings.Contains(turns[0].Question, "gAAAAAB") ||
			turns[0].Answer != "Subagent module completed." {
			t.Fatalf("unexpected subagent turn: %+v", turns[0])
		}
	})
}

func TestParseClaudeCodeMultiToolInterruptedAndSidechain(t *testing.T) {
	dir := t.TempDir()
	realWS := mustMkdir(t, filepath.Join(dir, "my-hyphen-project"))
	sessionPath := filepath.Join(dir, "projects", "-wrong-slug-if-reversed", "claude-sess-42.jsonl")

	lines := []string{
		`{"type":"user","uuid":"u-meta","sessionId":"claude-sess-42","cwd":"` + realWS + `","timestamp":"2026-12-10T12:00:00Z","isMeta":true,"message":{"role":"user","content":"meta warmup"}}`,
		`{"type":"user","uuid":"u-side","sessionId":"claude-sess-42","cwd":"` + realWS + `","timestamp":"2026-12-10T12:00:01Z","isSidechain":true,"message":{"role":"user","content":"sidechain prompt"}}`,
		`{"type":"assistant","uuid":"a-side","sessionId":"claude-sess-42","timestamp":"2026-12-10T12:00:02Z","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"sidechain reply"}]}}`,
		// Turn 0: interrupted by user -> must NOT emit QA, though completed tool trace is preserved.
		`{"type":"user","uuid":"u-int","sessionId":"claude-sess-42","cwd":"` + realWS + `","timestamp":"2026-12-10T12:01:00Z","message":{"role":"user","content":"Run slow migration"}}`,
		`{"type":"assistant","uuid":"a-int","timestamp":"2026-12-10T12:01:02Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Starting migration..."}]}}`,
		`{"type":"user","uuid":"u-esc","timestamp":"2026-12-10T12:01:03Z","message":{"role":"user","content":"[Request interrupted by user]"}}`,
		// Turn 1: multi-step tool loop (Bash error + Edit success + self-tool ignored -> final answer).
		`{"type":"user","uuid":"u-good","timestamp":"2026-12-10T12:02:00Z","message":{"role":"user","content":"Fix migration and re-run"}}`,
		`{"type":"assistant","uuid":"a-t1","timestamp":"2026-12-10T12:02:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"let me test"},{"type":"text","text":"Running tests first."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go test"}},{"type":"tool_use","id":"toolu_self","name":"cognee_recall","input":{"query":"mig"}}]}}`,
		`{"type":"user","uuid":"u-r1","timestamp":"2026-12-10T12:02:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"FAIL: missing column"},{"type":"tool_result","tool_use_id":"toolu_self","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a-t2","timestamp":"2026-12-10T12:02:04Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_2","name":"Edit","input":{"file_path":"mig.go"}}]}}`,
		`{"type":"user","uuid":"u-r2","timestamp":"2026-12-10T12:02:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"updated"}]}}`,
		`{"type":"assistant","uuid":"a-final","timestamp":"2026-12-10T12:02:08Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed mig.go and verified all tests pass."}]}}`,
	}
	mustWriteFile(t, sessionPath, strings.Join(lines, "\n")+"\n")

	meta, turns, traces, _ := collectAllStream(t, SourceFile{AgentKind: agents.HostClaudeCode, SourcePath: sessionPath}, ParseOptions{IncludeToolTraces: true})
	if meta.SessionID != "claude-sess-42" || meta.WorkspacePath != realWS {
		t.Fatalf("unexpected Claude meta: %+v", meta)
	}
	if len(turns) != 1 {
		t.Fatalf("got %d turns, want 1: %+v", len(turns), turns)
	}
	got := turns[0]
	if got.MessageID != "turn:u-good" || got.TurnID != "u-good" ||
		got.Question != "Fix migration and re-run" ||
		got.Answer != "Fixed mig.go and verified all tests pass." ||
		got.ToolCount != 2 {
		t.Fatalf("unexpected Claude turn: %+v", got)
	}
	if len(traces) != 2 ||
		traces[0].MessageID != "tool:toolu_1" || traces[0].Status != ToolStatusError || !strings.Contains(traces[0].ErrorMessage, "FAIL") ||
		traces[1].MessageID != "tool:toolu_2" || traces[1].Status != ToolStatusSuccess {
		t.Fatalf("unexpected Claude traces: %+v", traces)
	}
}

func TestParsePiSessionCustomFilterAndToolCalls(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "pi-repo"))
	piPath := filepath.Join(dir, "pi-session.jsonl")

	lines := []string{
		`{"type":"session","version":3,"id":"pi-uuid-1","timestamp":"2026-12-10T13:00:00Z","cwd":"` + ws + `"}`,
		`{"type":"model_change","id":"mc1","provider":"deepseek","modelId":"deepseek-chat"}`,
		`{"type":"message","id":"e-u1","timestamp":"2026-12-10T13:01:00Z","message":{"role":"user","content":[{"type":"text","text":"Inspect package boundaries"}]}}`,
		`{"type":"message","id":"e-ctx","timestamp":"2026-12-10T13:01:00Z","message":{"role":"custom","customType":"memlane-cognee-context","content":"- Rule: zero core imports in kit"}}`,
		`{"type":"message","id":"e-a1","timestamp":"2026-12-10T13:01:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"check files"},{"type":"toolCall","id":"call_pi_1","name":"bash","arguments":{"command":"ls kit/agents"}}]}}`,
		`{"type":"message","id":"e-tr1","timestamp":"2026-12-10T13:01:03Z","message":{"role":"toolResult","toolCallId":"call_pi_1","toolName":"bash","isError":false,"content":[{"type":"text","text":"discovery.go"}]}}`,
		`{"type":"message","id":"e-a2","timestamp":"2026-12-10T13:01:05Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"kit/agents has zero core imports."}]}}`,
		// Aborted turn skipped.
		`{"type":"message","id":"e-u2","timestamp":"2026-12-10T13:02:00Z","message":{"role":"user","content":"Abort me"}}`,
		`{"type":"message","id":"e-a3","timestamp":"2026-12-10T13:02:01Z","message":{"role":"assistant","stopReason":"aborted","content":[{"type":"text","text":"partial"}]}}`,
	}
	mustWriteFile(t, piPath, strings.Join(lines, "\n")+"\n")

	meta, turns, traces, _ := collectAllStream(t, SourceFile{AgentKind: agents.HostPi, SourcePath: piPath}, ParseOptions{IncludeToolTraces: true})
	if meta.SessionID != "pi-uuid-1" || meta.WorkspacePath != ws {
		t.Fatalf("unexpected Pi meta: %+v", meta)
	}
	if len(turns) != 1 || turns[0].MessageID != "turn:e-u1" ||
		turns[0].Question != "Inspect package boundaries" ||
		turns[0].Answer != "kit/agents has zero core imports." ||
		turns[0].ToolCount != 1 {
		t.Fatalf("unexpected Pi turns: %+v", turns)
	}
	if len(traces) != 1 || traces[0].MessageID != "tool:call_pi_1" || traces[0].Status != ToolStatusSuccess {
		t.Fatalf("unexpected Pi traces: %+v", traces)
	}
}

func TestParseAntigravityMainSwarmFullUntruncationAndSilentMonitor(t *testing.T) {
	dir := t.TempDir()
	ws := mustMkdir(t, filepath.Join(dir, "agy-repo"))
	brainRoot := filepath.Join(dir, ".gemini", "antigravity", "brain")

	const (
		coordUUID   = "11111111-2222-4333-8444-555555555555"
		workerUUID  = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		monitorUUID = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	)

	t.Run("main session strips XML wrappers and emits multi-turn step IDs", func(t *testing.T) {
		mainTranscript := filepath.Join(brainRoot, coordUUID, ".system_generated", "logs", "transcript.jsonl")
		lines := []string{
			`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T14:00:00Z","content":"<USER_REQUEST>\nAudit FTS5 indexing\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n{\"workspace\":\"` + ws + `\"}\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\n{\"mode\":\"plan\"}\n</USER_SETTINGS_CHANGE>"}`,
			`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T14:00:02Z","tool_calls":[{"id":"c1","name":"read_file","args":{"Path":"v30_search.go"}}]}`,
			`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T14:00:06Z","content":"Widened delivery_purpose filter to include archive_only."}`,
			`{"step_index":5,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T14:01:00Z","content":"","media":[{"mime_type":"application/pdf","uri":"file:///spec.pdf"}]}`,
			`{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T14:01:05Z","content":"Checked the attached PDF specification."}`,
		}
		mustWriteFile(t, mainTranscript, strings.Join(lines, "\n")+"\n")

		meta, turns, _, _ := collectAllStream(t, SourceFile{AgentKind: agents.HostAntigravity, SourcePath: mainTranscript}, ParseOptions{})
		if meta.SessionID != "antigravity-"+coordUUID || meta.ParentSessionID != "" || meta.WorkspacePath != ws {
			t.Fatalf("unexpected Agy main meta: %+v", meta)
		}
		if len(turns) != 2 {
			t.Fatalf("got %d turns, want 2: %+v", len(turns), turns)
		}
		if turns[0].MessageID != "turn:"+coordUUID+":1:4" || turns[0].Question != "Audit FTS5 indexing" ||
			turns[0].Answer != "Widened delivery_purpose filter to include archive_only." || turns[0].ToolCount != 1 {
			t.Fatalf("unexpected Agy turn 0: %+v", turns[0])
		}
		if turns[1].MessageID != "turn:"+coordUUID+":5:6" || turns[1].Question != "[附件]" {
			t.Fatalf("unexpected Agy turn 1: %+v", turns[1])
		}
	})

	t.Run("swarm worker resolves members.json role and untruncates from transcript_full.jsonl across multi-turn", func(t *testing.T) {
		mustWriteFile(t, filepath.Join(brainRoot, coordUUID, ".system_generated", "swarm", "members.json"),
			`{"members":{"store-author":{"conversation_id":"`+workerUUID+`"}}}`)

		workerCompact := filepath.Join(brainRoot, workerUUID, ".system_generated", "logs", "transcript.jsonl")
		workerFull := filepath.Join(brainRoot, workerUUID, ".system_generated", "logs", "transcript_full.jsonl")
		mustWriteFile(t, workerCompact, strings.Join([]string{
			`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T15:00:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=99999999-8888-4777-8666-555555555555 content=[swarm] new board message #7\n</SYSTEM_MESSAGE>"}`,
			`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T15:00:01Z","truncated_fields":["content"],"content":"<SYSTEM_MESSAGE>\n[Message] sender=` + coordUUID + ` content=Truncated brief...\n</SYSTEM_MESSAGE>"}`,
			`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T15:01:00Z","content":"Preamble","truncated_fields":["tool_calls"],"tool_calls":[{"name":"post_message","args":{"text":"\"@coordinator short..."}}]}`,
			`{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T15:02:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=` + coordUUID + ` content=Follow-up check on dedup.\n</SYSTEM_MESSAGE>"}`,
			`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T15:02:10Z","tool_calls":[{"name":"send_message","args":{"Message":"Dedup verified across both tiers."}}]}`,
		}, "\n")+"\n")
		mustWriteFile(t, workerFull, strings.Join([]string{
			`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T15:00:01Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=` + coordUUID + ` content=Full untruncated brief: implement 2-tier dedup.\n</SYSTEM_MESSAGE>"}`,
			`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T15:01:00Z","content":"Preamble","tool_calls":[{"name":"post_message","args":{"text":"@coordinator Full untruncated delivery report."}}]}`,
		}, "\n")+"\n")

		src := SourceFile{
			AgentKind:     agents.HostAntigravity,
			SourcePath:    workerCompact,
			AuxFullPath:   workerFull,
			WorkspacePath: ws,
		}
		meta, turns, _, _ := collectAllStream(t, src, ParseOptions{})
		if meta.SessionID != "antigravity-"+workerUUID || meta.ParentSessionID != "antigravity-"+coordUUID || meta.SubagentRole != "store-author" {
			t.Fatalf("unexpected worker meta: %+v", meta)
		}
		if len(turns) != 2 {
			t.Fatalf("got %d worker turns, want 2: %+v", len(turns), turns)
		}
		if turns[0].MessageID != "turn:"+workerUUID+":1:2" ||
			turns[0].PromptRole != PromptRoleSystem ||
			turns[0].Question != "Full untruncated brief: implement 2-tier dedup." ||
			turns[0].Answer != "@coordinator Full untruncated delivery report." {
			t.Fatalf("unexpected untruncated worker turn 0: %+v", turns[0])
		}
		if turns[1].MessageID != "turn:"+workerUUID+":3:4" ||
			turns[1].Question != "Follow-up check on dedup." ||
			turns[1].Answer != "Dedup verified across both tiers." {
			t.Fatalf("unexpected worker turn 1: %+v", turns[1])
		}
	})

	t.Run("silent monitor cron tick emits zero turns", func(t *testing.T) {
		monTranscript := filepath.Join(brainRoot, monitorUUID, ".system_generated", "logs", "transcript.jsonl")
		mustWriteFile(t, monTranscript, strings.Join([]string{
			`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T16:00:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=` + coordUUID + ` content=You have just started. Your assignment (recorded on the board as #1 for @monitor):\n\nMonitor stalls.\n</SYSTEM_MESSAGE>"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T16:00:03Z","tool_calls":[{"name":"read_board","args":{"since":0}},{"name":"swarm_wait","args":{"since":4}}]}`,
		}, "\n")+"\n")

		meta, turns, _, res := collectAllStream(t, SourceFile{AgentKind: agents.HostAntigravity, SourcePath: monTranscript, WorkspacePath: ws}, ParseOptions{})
		if meta.ParentSessionID != "antigravity-"+coordUUID || meta.SubagentRole != "monitor" {
			t.Fatalf("unexpected monitor meta: %+v", meta)
		}
		if len(turns) != 0 || !res.NextCursor.HasOpenTurn || res.NextCursor.ResumeByteOffset != 0 {
			t.Fatalf("silent monitor should emit 0 turns and hold cursor at 0: turns=%+v cursor=%+v", turns, res.NextCursor)
		}
	})
}
