package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func testDiscoveryOptions(t *testing.T, home string) agents.DiscoveryOptions {
	t.Helper()
	return agents.DiscoveryOptions{
		Home:    home,
		AppDirs: []string{},
		LookPath: func(string) (string, error) {
			return "", os.ErrNotExist
		},
		Environ: func(string) string {
			return ""
		},
	}
}

func mustWriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(filePath), err)
	}
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}

func mustMkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	return dir
}

func mustJSONLine(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return string(raw)
}

func TestSupportedKindsAndNormalization(t *testing.T) {
	want := []AgentKind{agents.HostCodex, agents.HostTraeX, agents.HostClaudeCode, agents.HostPi, agents.HostAntigravity}
	if got := SupportedKinds(); !slices.Equal(got, want) {
		t.Fatalf("SupportedKinds() = %v, want %v", got, want)
	}
	for _, kind := range []string{"codex", "traex", "trae-cli", "traecli", "claude_code", "claude-code", "pi", "antigravity", "AGY"} {
		if !IsSupportedKind(kind) {
			t.Errorf("IsSupportedKind(%q) = false, want true", kind)
		}
	}
	for _, deferred := range []string{"cursor", "trae_ide", "opencode", "unknown", ""} {
		if IsSupportedKind(deferred) {
			t.Errorf("IsSupportedKind(%q) = true, want false", deferred)
		}
	}
}

func TestScanSourcesAllHostsSubagentsAndEphemeralFilters(t *testing.T) {
	home := t.TempDir()
	externalTemp := t.TempDir()

	projectRepo := mustMkdir(t, filepath.Join(home, "work", "memlane"))
	projectSubdir := mustMkdir(t, filepath.Join(projectRepo, "cmd", "api"))
	worktreeDir := mustMkdir(t, filepath.Join(projectRepo, ".worktrees", "feat-import"))
	mustWriteFile(t, filepath.Join(worktreeDir, ".git"), "gitdir: "+filepath.Join(projectRepo, ".git", "worktrees", "feat-import")+"\n")

	// 1. Codex: main thread, /btw side chat, AI subagent, and ephemeral probe session + state_5.sqlite thread names.
	const (
		codexMainID = "11111111-1111-4111-8111-111111111111"
		codexBTWID  = "22222222-2222-4222-8222-222222222222"
		codexSubID  = "33333333-3333-4333-8333-333333333333"
		codexTempID = "44444444-4444-4444-8444-444444444444"
	)
	codexDay := filepath.Join(home, ".codex", "sessions", "2026", "12", "10")
	mustWriteFile(t, filepath.Join(codexDay, "rollout-main-"+codexMainID+".jsonl"),
		mustJSONLine(t, jsonObject{
			"type":      "session_meta",
			"timestamp": "2026-12-10T01:00:00Z",
			"payload":   jsonObject{"id": codexMainID, "cwd": projectSubdir, "thread_source": "user"},
		})+"\n")
	mustWriteFile(t, filepath.Join(codexDay, "rollout-btw-"+codexBTWID+".jsonl"),
		mustJSONLine(t, jsonObject{
			"type":      "session_meta",
			"timestamp": "2026-12-10T01:05:00Z",
			"payload":   jsonObject{"id": codexBTWID, "cwd": projectRepo, "thread_source": "tui_side_chat", "forked_from_id": codexMainID},
		})+"\n")
	mustWriteFile(t, filepath.Join(codexDay, "rollout-sub-"+codexSubID+".jsonl"),
		mustJSONLine(t, jsonObject{
			"type":      "session_meta",
			"timestamp": "2026-12-10T01:06:00Z",
			"payload":   jsonObject{"id": codexSubID, "cwd": projectRepo, "thread_source": "subagent", "parent_thread_id": codexMainID, "agent_path": "/root/explorer"},
		})+"\n")
	mustWriteFile(t, filepath.Join(codexDay, "rollout-temp-"+codexTempID+".jsonl"),
		mustJSONLine(t, jsonObject{
			"type":      "session_meta",
			"timestamp": "2026-12-10T01:07:00Z",
			"payload":   jsonObject{"id": codexTempID, "cwd": filepath.Join(externalTemp, "memlane-bridge-999"), "thread_source": "user"},
		})+"\n")

	// Symlink inside Codex sessions must be ignored.
	if err := os.Symlink(filepath.Join(codexDay, "rollout-main-"+codexMainID+".jsonl"), filepath.Join(codexDay, "symlink.jsonl")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	codexDBPath := filepath.Join(home, ".codex", "state_5.sqlite")
	codexDB, err := sql.Open("sqlite", codexDBPath)
	if err != nil {
		t.Fatalf("open codex sqlite: %v", err)
	}
	if _, err := codexDB.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY, name TEXT, cwd TEXT);
		INSERT INTO threads VALUES (?, '历史会话导入设计', ?);`, codexMainID, projectSubdir); err != nil {
		t.Fatalf("init codex threads: %v", err)
	}
	_ = codexDB.Close()

	// 2. Claude Code: main session in git worktree + subagent under <parent>/subagents/ + excluded ~/.memlane session.
	claudeProjects := filepath.Join(home, ".claude", "projects", "-work-memlane")
	mustWriteFile(t, filepath.Join(claudeProjects, "claude-main.jsonl"),
		mustJSONLine(t, jsonObject{"type": "user", "sessionId": "claude-main", "cwd": worktreeDir, "timestamp": "2026-12-10T02:00:00Z", "message": jsonObject{"role": "user", "content": "Hello"}})+"\n")
	mustWriteFile(t, filepath.Join(claudeProjects, "claude-main", "subagents", "agent-sub1.jsonl"),
		mustJSONLine(t, jsonObject{"type": "user", "sessionId": "claude-main", "agentId": "claude-sub1", "isSidechain": true, "cwd": projectRepo, "timestamp": "2026-12-10T02:01:00Z", "message": jsonObject{"role": "user", "content": "Sub task"}})+"\n")
	mustWriteFile(t, filepath.Join(claudeProjects, "claude-excluded.jsonl"),
		mustJSONLine(t, jsonObject{"type": "user", "sessionId": "claude-excluded", "cwd": filepath.Join(home, ".memlane", "internal"), "timestamp": "2026-12-10T02:02:00Z"})+"\n")

	// 3. Pi: valid session + non-session JSONL + memlane-profile probe session.
	piSessions := filepath.Join(home, ".pi", "agent", "sessions", "memlane")
	mustWriteFile(t, filepath.Join(piSessions, "pi-1.jsonl"),
		mustJSONLine(t, jsonObject{"type": "session", "version": 3, "id": "pi-sess-1", "cwd": projectRepo, "timestamp": "2026-12-10T03:00:00Z"})+"\n")
	mustWriteFile(t, filepath.Join(piSessions, "not-a-pi-session.jsonl"),
		mustJSONLine(t, jsonObject{"type": "message", "cwd": projectRepo})+"\n")
	mustWriteFile(t, filepath.Join(piSessions, "pi-probe.jsonl"),
		mustJSONLine(t, jsonObject{"type": "session", "id": "pi-probe", "cwd": filepath.Join(home, "memlane-profile-tmp"), "timestamp": "2026-12-10T03:01:00Z"})+"\n")

	// 4. Antigravity: main coordinator, swarm worker (with deleted internal worktree inheriting parent workspace + transcript_full.jsonl), /btw side question, and ignored user-profile export session.
	const (
		agyMainUUID    = "aaaaaaaa-1111-4111-8111-111111111111"
		agyWorkerUUID  = "bbbbbbbb-2222-4222-8222-222222222222"
		agyBTWUUID     = "cccccccc-3333-4333-8333-333333333333"
		agyProfileUUID = "dddddddd-4444-4444-8444-444444444444"
	)
	mustMkdir(t, filepath.Join(home, ".gemini", "config"))
	agyDir := mustMkdir(t, filepath.Join(home, ".gemini", "antigravity"))
	sumDB, err := sql.Open("sqlite", filepath.Join(agyDir, "conversation_summaries.db"))
	if err != nil {
		t.Fatalf("open agy summaries db: %v", err)
	}
	if _, err := sumDB.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL,
		preview TEXT NOT NULL,
		step_count INTEGER NOT NULL,
		last_modified_time DATETIME NOT NULL,
		workspace_uris TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL,
		nesting_depth INTEGER NOT NULL
	);`); err != nil {
		t.Fatalf("create conversation_summaries: %v", err)
	}
	wsRepoJSON := mustJSONLine(t, []string{"file://" + projectRepo})
	wsDeletedSwarmWTJSON := mustJSONLine(t, []string{"file://" + filepath.Join(agyDir, "worktrees", agyMainUUID, "swarm-worker-deleted")})
	if _, err := sumDB.Exec(`INSERT INTO conversation_summaries VALUES
		(?, 'Antigravity 主会话', '设计导入架构', 10, '2026-12-10 04:00:00+00:00', ?, '', 0),
		(?, 'Swarm Worker', '子任务实现', 8, '2026-12-10 04:05:00+00:00', ?, ?, 1),
		(?, '侧聊追问', 'btw 问题', 4, '2026-12-10 04:06:00+00:00', ?, '', 0),
		(?, '', '请整理并导出你关于我的全部已保存记忆。', 2, '2026-12-10 04:07:00+00:00', ?, '', 0);`,
		agyMainUUID, wsRepoJSON,
		agyWorkerUUID, wsDeletedSwarmWTJSON, agyMainUUID,
		agyBTWUUID, wsRepoJSON,
		agyProfileUUID, wsRepoJSON,
	); err != nil {
		t.Fatalf("insert conversation_summaries: %v", err)
	}
	_ = sumDB.Close()

	// Write Antigravity transcripts + swarm/members.json + conversations/<btw>.db
	writeAgyLog := func(uuid, name, body string) {
		mustWriteFile(t, filepath.Join(agyDir, "brain", uuid, ".system_generated", "logs", name), body)
	}
	writeAgyLog(agyMainUUID, "transcript.jsonl",
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T04:00:00Z","content":"Main Q"}`+"\n")
	writeAgyLog(agyWorkerUUID, "transcript.jsonl",
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T04:05:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=`+agyMainUUID+` content=You have just started. Your assignment (recorded on the board as #2 for @impl-kit):\n\nBuild parser.\n</SYSTEM_MESSAGE>"}`+"\n")
	writeAgyLog(agyWorkerUUID, "transcript_full.jsonl",
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-10T04:05:00Z","content":"full"}`+"\n")
	writeAgyLog(agyBTWUUID, "transcript.jsonl",
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T04:06:00Z","content":"Side Q"}`+"\n")
	writeAgyLog(agyProfileUUID, "transcript.jsonl",
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T04:07:00Z","content":"请整理并导出你关于我的全部已保存记忆"}`+"\n")

	mustMkdir(t, filepath.Join(agyDir, "conversations"))
	btwDB, err := sql.Open("sqlite", filepath.Join(agyDir, "conversations", agyBTWUUID+".db"))
	if err != nil {
		t.Fatalf("open agy btw db: %v", err)
	}
	refBlob := []byte("\x0a\x24" + agyBTWUUID + "\x10\x01\x28\x02\x32\x24" + agyMainUUID)
	if _, err := btwDB.Exec(`CREATE TABLE trajectory_meta(cascade_id TEXT, trajectory_type INTEGER);
		CREATE TABLE parent_references(idx INTEGER PRIMARY KEY, data BLOB);`); err != nil {
		t.Fatalf("create agy btw tables: %v", err)
	}
	if _, err := btwDB.Exec(`INSERT INTO trajectory_meta VALUES(?, 22)`, agyBTWUUID); err != nil {
		t.Fatalf("insert agy btw trajectory_meta: %v", err)
	}
	if _, err := btwDB.Exec(`INSERT INTO parent_references VALUES(0, ?)`, refBlob); err != nil {
		t.Fatalf("insert agy btw parent_references: %v", err)
	}
	_ = btwDB.Close()

	// Add symlinked duplicate profile in ExtraProfiles to verify FileIdentitySet deduplication.
	codexProfileAlias := filepath.Join(home, "codex-profile-link")
	if err := os.Symlink(filepath.Join(home, ".codex"), codexProfileAlias); err != nil {
		t.Fatalf("symlink codex profile: %v", err)
	}

	// Scan with IncludeSubagent = false (should include main sessions + btw side chats, exclude AI subagents).
	withoutSub, err := ScanSources(context.Background(), ScanOptions{
		Discovery:       testDiscoveryOptions(t, home),
		ExtraProfiles:   map[string][]string{agents.HostCodex: {codexProfileAlias}},
		IncludeSubagent: false,
	})
	if err != nil {
		t.Fatalf("ScanSources(IncludeSubagent=false): %v", err)
	}

	bySessionNoSub := make(map[string]SourceFile, len(withoutSub))
	for _, s := range withoutSub {
		if _, dup := bySessionNoSub[s.SessionIDHint]; dup {
			t.Fatalf("duplicate session discovered: %s", s.SessionIDHint)
		}
		bySessionNoSub[s.SessionIDHint] = s
	}

	wantNoSub := []string{
		codexMainID,
		codexBTWID,
		"claude-main",
		"pi-sess-1",
		"antigravity-" + agyMainUUID,
		"antigravity-" + agyBTWUUID,
	}
	for _, id := range wantNoSub {
		if _, ok := bySessionNoSub[id]; !ok {
			t.Errorf("IncludeSubagent=false missing expected session %q; got keys=%v", id, mapKeys(bySessionNoSub))
		}
	}
	for _, excludedID := range []string{
		codexSubID,
		codexTempID,
		"claude-sub1",
		"claude-excluded",
		"pi-probe",
		"antigravity-" + agyWorkerUUID,
		"antigravity-" + agyProfileUUID,
	} {
		if got, ok := bySessionNoSub[excludedID]; ok {
			t.Errorf("IncludeSubagent=false unexpectedly included %q: %+v", excludedID, got)
		}
	}

	// Verify metadata hints on main & btw sources.
	if got := bySessionNoSub[codexMainID]; got.TitleHint != "历史会话导入设计" || got.WorkspacePath != filepath.Clean(projectSubdir) {
		t.Errorf("codex main hints = %+v", got)
	}
	if got := bySessionNoSub[codexBTWID]; got.ParentSessionIDHint != codexMainID || got.SubagentRoleHint != "btw" {
		t.Errorf("codex btw hints = %+v", got)
	}
	if got := bySessionNoSub["claude-main"]; got.WorkspacePath != filepath.Clean(worktreeDir) {
		t.Errorf("claude worktree workspace = %q, want %q", got.WorkspacePath, filepath.Clean(worktreeDir))
	}
	if got := bySessionNoSub["antigravity-"+agyBTWUUID]; got.ParentSessionIDHint != "antigravity-"+agyMainUUID || got.SubagentRoleHint != "btw" {
		t.Errorf("antigravity btw hints = %+v", got)
	}

	// Scan with IncludeSubagent = true (now includes Codex subagent, Claude subagent, and Antigravity swarm worker).
	withSub, err := ScanSources(context.Background(), ScanOptions{
		Discovery:       testDiscoveryOptions(t, home),
		IncludeSubagent: true,
	})
	if err != nil {
		t.Fatalf("ScanSources(IncludeSubagent=true): %v", err)
	}
	bySessionSub := make(map[string]SourceFile, len(withSub))
	for _, s := range withSub {
		bySessionSub[s.SessionIDHint] = s
	}
	if got, ok := bySessionSub[codexSubID]; !ok || got.ParentSessionIDHint != codexMainID || got.SubagentRoleHint != "explorer" {
		t.Errorf("codex subagent = %+v, ok=%v", got, ok)
	}
	if got, ok := bySessionSub["claude-sub1"]; !ok || got.ParentSessionIDHint != "claude-main" || got.SubagentRoleHint != "subagent" {
		t.Errorf("claude subagent = %+v, ok=%v", got, ok)
	}
	agyWorker, ok := bySessionSub["antigravity-"+agyWorkerUUID]
	if !ok {
		t.Fatalf("missing antigravity swarm worker; got=%v", mapKeys(bySessionSub))
	}
	if agyWorker.ParentSessionIDHint != "antigravity-"+agyMainUUID ||
		agyWorker.SubagentRoleHint != "impl-kit" ||
		agyWorker.WorkspacePath != filepath.Clean(projectRepo) ||
		!strings.HasSuffix(agyWorker.AuxFullPath, "transcript_full.jsonl") {
		t.Errorf("antigravity swarm worker hints = %+v", agyWorker)
	}

	// Verify ReadHostSessionDB left zero WAL/SHM sidecars next to closed host SQLite databases.
	for _, dbFile := range []string{
		codexDBPath,
		filepath.Join(agyDir, "conversation_summaries.db"),
		filepath.Join(agyDir, "conversations", agyBTWUUID+".db"),
	} {
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, statErr := os.Stat(dbFile + suffix); !os.IsNotExist(statErr) {
				t.Errorf("host SQLite read created sidecar %s", dbFile+suffix)
			}
		}
	}
}

func TestScanSourcesCancellationAndUnsupportedKindFilter(t *testing.T) {
	home := t.TempDir()
	disc := testDiscoveryOptions(t, home)

	got, err := ScanSources(context.Background(), ScanOptions{
		Discovery: disc,
		Kinds:     []AgentKind{"cursor", "trae_ide"},
	})
	if err != nil || len(got) != 0 {
		t.Fatalf("unsupported kinds filter returned %v, err=%v", got, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ScanSources(ctx, ScanOptions{Discovery: disc}); err == nil {
		t.Fatalf("expected context cancellation error")
	}

	// Verify deterministic MtimeNS descending sort.
	ws := mustMkdir(t, filepath.Join(home, "repo"))
	pOlder := filepath.Join(home, ".pi", "agent", "sessions", "repo", "older.jsonl")
	pNewer := filepath.Join(home, ".pi", "agent", "sessions", "repo", "newer.jsonl")
	mustWriteFile(t, pOlder, mustJSONLine(t, jsonObject{"type": "session", "id": "older", "cwd": ws})+"\n")
	mustWriteFile(t, pNewer, mustJSONLine(t, jsonObject{"type": "session", "id": "newer", "cwd": ws})+"\n")
	t0 := time.Unix(1_750_000_000, 0)
	_ = os.Chtimes(pOlder, t0, t0)
	_ = os.Chtimes(pNewer, t0.Add(10*time.Second), t0.Add(10*time.Second))

	sorted, err := ScanSources(context.Background(), ScanOptions{Discovery: disc, Kinds: []AgentKind{agents.HostPi}})
	if err != nil || len(sorted) != 2 || sorted[0].SessionIDHint != "newer" || sorted[1].SessionIDHint != "older" {
		t.Fatalf("unexpected sorted Pi sources: %+v, err=%v", sorted, err)
	}
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
