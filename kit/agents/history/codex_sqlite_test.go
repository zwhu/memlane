package history

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
	_ "modernc.org/sqlite"
)

func mustExecSQLite(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(dbPath))
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer db.Close()
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec sqlite %s: %v\nSQL: %s", dbPath, err, stmt)
		}
	}
}

func TestCodexAndTraeXPaginatedSQLiteDualTrack(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	projMain := mustMkdir(t, filepath.Join(home, "work", "alpha"))
	projOther := mustMkdir(t, filepath.Join(home, "work", "beta"))

	// Codex profile: paginated SQLite (state_5.sqlite + thread_history_2.sqlite)
	codexProfile := mustMkdir(t, filepath.Join(home, ".codex"))
	stateDB := filepath.Join(codexProfile, "state_5.sqlite")
	historyDB := filepath.Join(codexProfile, "thread_history_2.sqlite")

	const (
		mainThreadID = "11111111-1111-4111-8111-111111111111"
		subThreadID  = "22222222-2222-4222-8222-222222222222"
		otherThread  = "33333333-3333-4333-8333-333333333333"
	)

	mustExecSQLite(t, stateDB,
		`CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			cwd TEXT,
			title TEXT,
			name TEXT,
			created_at_ms INTEGER,
			updated_at_ms INTEGER,
			source TEXT,
			thread_source TEXT,
			agent_role TEXT,
			agent_path TEXT,
			agent_nickname TEXT,
			forked_from_id TEXT
		)`,
		`CREATE TABLE thread_spawn_edges (
			parent_thread_id TEXT,
			child_thread_id TEXT
		)`,
		`INSERT INTO threads VALUES (
			'`+mainThreadID+`', '`+projMain+`', 'Raw title', 'Paginated Main Thread',
			1764720000000, 1764723600000, '', 'cli', '', '', '', ''
		)`,
		`INSERT INTO threads VALUES (
			'`+subThreadID+`', '`+projMain+`', 'Worker title', '',
			1764720500000, 1764723700000, '', 'subagent', 'reviewer', '/root/reviewer', 'rev', ''
		)`,
		`INSERT INTO threads VALUES (
			'`+otherThread+`', '`+projOther+`', 'Other Project', '',
			1764720000000, 1764723000000, '', 'cli', '', '', '', ''
		)`,
		`INSERT INTO thread_spawn_edges VALUES ('`+mainThreadID+`', '`+subThreadID+`')`,
	)

	// Step 1: Verify ScanSources does NOT open thread_history_2.sqlite (put invalid bytes there first).
	mustWriteFile(t, historyDB, "not-a-valid-sqlite-header-proving-scan-does-not-open-history-db")

	opts := ScanOptions{
		Discovery: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
		Kinds:           []AgentKind{agents.HostCodex},
		IncludeSubagent: true,
	}
	sources, err := ScanSources(context.Background(), opts)
	if err != nil {
		t.Fatalf("ScanSources failed: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("ScanSources count = %d, want 3: %+v", len(sources), sources)
	}

	var mainSrc, subSrc SourceFile
	for _, s := range sources {
		switch s.SessionIDHint {
		case mainThreadID:
			mainSrc = s
		case subThreadID:
			subSrc = s
		}
	}
	if !strings.HasSuffix(mainSrc.SourcePath, "#thread="+mainThreadID) || mainSrc.AuxFullPath != filepath.Clean(historyDB) {
		t.Fatalf("unexpected main source path=%q aux=%q", mainSrc.SourcePath, mainSrc.AuxFullPath)
	}
	if mainSrc.WorkspacePath != projMain || mainSrc.TitleHint != "Paginated Main Thread" {
		t.Fatalf("unexpected main source hints: ws=%q title=%q", mainSrc.WorkspacePath, mainSrc.TitleHint)
	}
	if subSrc.ParentSessionIDHint != mainThreadID || subSrc.SubagentRoleHint != "reviewer" {
		t.Fatalf("unexpected subagent lineage: parent=%q role=%q", subSrc.ParentSessionIDHint, subSrc.SubagentRoleHint)
	}

	// Step 2: Replace placeholder with real thread_history_2.sqlite and verify ParseFileStream.
	if err := os.Remove(historyDB); err != nil {
		t.Fatalf("remove placeholder: %v", err)
	}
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
		// Completed turn 1 with injected prefix skipped, real userMessage, commentary + final agentMessage, and tool calls
		`INSERT INTO thread_turns VALUES ('`+mainThreadID+`', 'turn-1', 'completed', 'msg-final-1', 1764720000000, 1764720060000, 1)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'u-env', 'userMessage', '{"content":[{"type":"input_text","text":"<environment_context>skip me</environment_context>"}]}', 1, 1, 1764720001000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'u-1', 'userMessage', '{"content":[{"type":"input_text","text":"How do we run gateway tests?"}]}', 2, 1, 1764720002000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'cmd-1', 'commandExecution', '{"command":"go test ./core/gateway/...","cwd":"`+projMain+`","aggregatedOutput":"ok","exitCode":0,"status":"completed"}', 3, 1, 1764720010000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'mcp-1', 'mcpToolCall', '{"server":"git","tool":"status","arguments":{"path":"."},"result":"clean","status":"completed"}', 4, 1, 1764720020000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'msg-commentary', 'agentMessage', '{"phase":"commentary","text":"Let me check..."}', 5, 1, 1764720030000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-1', 'msg-final-1', 'agentMessage', '{"text":"Run sh scripts/go.sh test ./core/gateway/..."}', 6, 1, 1764720055000)`,
		// Completed turn 2 with pure image prompt + encrypted agent payload
		`INSERT INTO thread_turns VALUES ('`+mainThreadID+`', 'turn-2', 'completed', 'msg-enc-2', 1764720100000, 1764720120000, 2)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-2', 'u-img', 'userMessage', '{"content":[{"type":"input_image","image_url":"data:image/png;base64,AAA"}]}', 7, 1, 1764720101000)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-2', 'msg-enc-2', 'agentMessage', '{"content":[{"type":"encrypted_content","data":"secret"}]}', 8, 1, 1764720115000)`,
		// Incomplete turn 3 (must be skipped and mark HasOpenTurn=true)
		`INSERT INTO thread_turns VALUES ('`+mainThreadID+`', 'turn-3', 'in_progress', '', 1764720200000, 0, 3)`,
		`INSERT INTO thread_items VALUES ('`+mainThreadID+`', 'turn-3', 'u-3', 'userMessage', '{"content":[{"type":"input_text","text":"Still streaming..."}]}', 9, 1, 1764720201000)`,
	)

	var (
		gotMeta   ParsedSessionMeta
		gotTurns  []ParsedTurn
		gotTraces []ParsedToolTrace
	)
	res, err := ParseFileStream(context.Background(), mainSrc, ParseOptions{IncludeToolTraces: true}, ParseCallbacks{
		OnMeta: func(m ParsedSessionMeta) error {
			gotMeta = m
			return nil
		},
		OnTurn: func(pt ParsedTurn) error {
			gotTurns = append(gotTurns, pt)
			return nil
		},
		OnTrace: func(tr ParsedToolTrace) error {
			gotTraces = append(gotTraces, tr)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ParseFileStream sqlite failed: %v", err)
	}
	if gotMeta.SessionID != mainThreadID || gotMeta.HostTitle != "Paginated Main Thread" {
		t.Fatalf("unexpected meta: %+v", gotMeta)
	}
	if len(gotTurns) != 2 {
		t.Fatalf("got %d turns, want 2: %+v", len(gotTurns), gotTurns)
	}
	if gotTurns[0].MessageID != "turn-1" || gotTurns[0].Question != "How do we run gateway tests?" || gotTurns[0].Answer != "Run sh scripts/go.sh test ./core/gateway/..." {
		t.Fatalf("unexpected turn 0: %+v", gotTurns[0])
	}
	if gotTurns[0].ToolCount != 2 {
		t.Fatalf("turn 0 tool count = %d, want 2", gotTurns[0].ToolCount)
	}
	if gotTurns[1].MessageID != "turn-2" || gotTurns[1].Question != "[图片]" || gotTurns[1].Answer != "[Payload encrypted by Codex host]" {
		t.Fatalf("unexpected turn 1: %+v", gotTurns[1])
	}
	if len(gotTraces) != 2 || gotTraces[0].MessageID != "tool:cmd-1" || gotTraces[1].MessageID != "tool:mcp-1" || gotTraces[1].ToolName != "mcp__git__status" {
		t.Fatalf("unexpected traces: %+v", gotTraces)
	}
	if !res.NextCursor.HasOpenTurn {
		t.Fatalf("expected HasOpenTurn=true due to in_progress turn-3")
	}
	if !CursorMatchesUnchanged(mainSrc, res.NextCursor) {
		t.Fatalf("expected CursorMatchesUnchanged=true for unchanged updated_at_ms")
	}

	// Verify zero -wal / -shm sidecars created in host profile dir.
	for _, sidecar := range []string{stateDB + "-wal", stateDB + "-shm", historyDB + "-wal", historyDB + "-shm"} {
		if _, err := os.Lstat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("unexpected host SQLite sidecar created: %s", sidecar)
		}
	}

	// Step 2b: Verify dual-track coexistence for the SAME thread_id (paginated SQLite + continued JSONL).
	continuedJSONL := filepath.Join(codexProfile, "sessions", "2026", "12", "13", "rollout-continued-"+mainThreadID+".jsonl")
	mustWriteFile(t, continuedJSONL, strings.Join([]string{
		mustJSONLine(t, map[string]any{"type": "session_meta", "timestamp": "2026-12-13T02:00:00Z", "payload": map[string]any{"id": mainThreadID, "cwd": projMain, "history_mode": "paginated"}}),
		mustJSONLine(t, map[string]any{"type": "event_msg", "timestamp": "2026-12-13T02:00:01Z", "payload": map[string]any{"type": "user_message", "turn_id": "turn-4", "message": "Continued question"}}),
		mustJSONLine(t, map[string]any{"type": "event_msg", "timestamp": "2026-12-13T02:00:02Z", "payload": map[string]any{"type": "task_complete", "turn_id": "turn-4", "last_agent_message": "Continued answer"}}),
	}, "\n")+"\n")
	coexistSources, err := ScanSources(context.Background(), opts)
	if err != nil {
		t.Fatalf("ScanSources dual-track coexistence failed: %v", err)
	}
	foundSQLite, foundJSONL := false, false
	for _, s := range coexistSources {
		if s.SessionIDHint != mainThreadID {
			continue
		}
		if strings.Contains(s.SourcePath, "#thread=") {
			foundSQLite = true
		} else if strings.HasSuffix(s.SourcePath, ".jsonl") {
			foundJSONL = true
			if s.TitleHint != "Paginated Main Thread" {
				t.Fatalf("expected continued JSONL to inherit state DB title, got %q", s.TitleHint)
			}
		}
	}
	if !foundSQLite || !foundJSONL {
		t.Fatalf("expected BOTH sqlite and jsonl sources for same thread_id=%s, got sqlite=%v jsonl=%v", mainThreadID, foundSQLite, foundJSONL)
	}

	// Step 3: Verify traex discovers both ~/.trae and ~/.trae/cli!
	traeCliProfile := mustMkdir(t, filepath.Join(home, ".trae", "cli"))
	traeSession := filepath.Join(traeCliProfile, "sessions", "2026", "12", "13", "rollout-trae-1.jsonl")
	mustWriteFile(t, traeSession, strings.Join([]string{
		mustJSONLine(t, map[string]any{"type": "session_meta", "timestamp": "2026-12-13T01:00:00Z", "payload": map[string]any{"id": "trae-sess-1", "cwd": projMain}}),
		mustJSONLine(t, map[string]any{"type": "event_msg", "timestamp": "2026-12-13T01:00:01Z", "payload": map[string]any{"type": "user_message", "turn_id": "t-1", "message": "Hello TRAE CLI"}}),
		mustJSONLine(t, map[string]any{"type": "event_msg", "timestamp": "2026-12-13T01:00:02Z", "payload": map[string]any{"type": "task_complete", "turn_id": "t-1", "last_agent_message": "Hi from TRAE CLI"}}),
	}, "\n")+"\n")

	traeSources, err := ScanSources(context.Background(), ScanOptions{
		Discovery: agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }},
		Kinds:     []AgentKind{"trae-cli"},
	})
	if err != nil {
		t.Fatalf("ScanSources traex failed: %v", err)
	}
	if len(traeSources) != 1 || traeSources[0].AgentKind != agents.HostTraeX || traeSources[0].SessionIDHint != "trae-sess-1" {
		t.Fatalf("unexpected traex sources: %+v", traeSources)
	}
	var traeTurns []ParsedTurn
	if _, err := ParseFileStream(context.Background(), traeSources[0], ParseOptions{}, ParseCallbacks{
		OnTurn: func(pt ParsedTurn) error {
			traeTurns = append(traeTurns, pt)
			return nil
		},
	}); err != nil {
		t.Fatalf("ParseFileStream traex failed: %v", err)
	}
	if len(traeTurns) != 1 || traeTurns[0].Question != "Hello TRAE CLI" || traeTurns[0].Answer != "Hi from TRAE CLI" {
		t.Fatalf("unexpected traex turns: %+v", traeTurns)
	}
}
