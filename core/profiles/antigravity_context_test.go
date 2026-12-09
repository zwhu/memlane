package profiles

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectAntigravityContextFiltersNoiseAndExtractsUserRequests(t *testing.T) {
	home := t.TempDir()
	geminiDir := filepath.Join(home, ".gemini")
	agyDir := filepath.Join(geminiDir, "antigravity")
	noError(t, os.MkdirAll(agyDir, 0o700))

	// Global GEMINI.md rules.
	noError(t, os.WriteFile(filepath.Join(geminiDir, "GEMINI.md"), []byte("默认用中文回复，结论先行。"), 0o600))

	// Build a minimal conversation_summaries.db matching Antigravity schema.
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	noError(t, err)
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT "",
			preview TEXT NOT NULL DEFAULT "",
			step_count INTEGER NOT NULL DEFAULT 0,
			last_modified_time DATETIME NOT NULL,
			workspace_uris TEXT NOT NULL,
			parent_conversation_id TEXT NOT NULL DEFAULT "",
			nesting_depth INTEGER NOT NULL DEFAULT 0
		);
	`)
	noError(t, err)

	wsMemlane, _ := json.Marshal([]string{"file://" + filepath.Join(home, "work", "AI", "memlane")})
	wsTemp, _ := json.Marshal([]string{"file:///private/var/folders/xx/T/memlane-profile-12345"})
	wsSubagent, _ := json.Marshal([]string{"file://" + filepath.Join(home, "work", "AI", "memlane")})

	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES
		('conv-main', '用户画像体验优化', '修复用户画像空白与渲染问题', 42, '2026-12-09 04:40:00+00:00', ?, '', 0),
		('conv-temp', '', '请整理并导出你关于我的全部已保存记忆。', 2, '2026-12-09 04:44:00+00:00', ?, '', 0),
		('conv-sub', '子代理任务', '不应被主会话采集', 12, '2026-12-09 04:30:00+00:00', ?, 'conv-main', 1)
	`, string(wsMemlane), string(wsTemp), string(wsSubagent))
	noError(t, err)
	noError(t, db.Close())

	// Write transcript.jsonl for conv-main with explicit user requests, system injections, short acks, and secrets.
	logDir := filepath.Join(agyDir, "brain", "conv-main", ".system_generated", "logs")
	noError(t, os.MkdirAll(logDir, 0o700))
	lines := []string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n你自己用cua来走一遍页面，看看用户体验，非常差\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA><SYSTEM_MESSAGE>secret project memories</SYSTEM_MESSAGE>"}`,
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n1\n</USER_REQUEST>"}`,
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n这里有 api_key=sk-secret-123 不应进入画像\n</USER_REQUEST>"}`,
		`{"source":"SYSTEM","type":"USER_INPUT","content":"<USER_REQUEST>\n系统注入不应被采集为用户的原话\n</USER_REQUEST>"}`,
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n帮我用纯 Go 实现，不要新增 Python 脚本，改完跑实机验收\n</USER_REQUEST>"}`,
	}
	noError(t, os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	got := collectAntigravityContext(home)
	for _, want := range []string{
		"默认用中文回复，结论先行",
		"`~/work/AI/memlane`：1 次主会话",
		"用户画像体验优化",
		"你自己用cua来走一遍页面，看看用户体验，非常差",
		"帮我用纯 Go 实现，不要新增 Python 脚本，改完跑实机验收",
	} {
		failIf(t, !strings.Contains(got, want), "expected context to contain %q, got:\n%s", want, got)
	}
	for _, forbidden := range []string{
		"请整理并导出你关于我的全部已保存记忆",
		"子代理任务",
		"secret project memories",
		"sk-secret-123",
		"系统注入不应被采集",
	} {
		failIf(t, strings.Contains(got, forbidden), "context leaked forbidden content %q:\n%s", forbidden, got)
	}

	// Empty home directory returns empty context and preserves original prompt verbatim.
	emptyCtx := collectAntigravityContext(t.TempDir())
	failIf(t, emptyCtx != "", "expected empty context for empty home, got %q", emptyCtx)
	failIf(t, appendAntigravityContext("base prompt", emptyCtx) != "base prompt", "empty context modified prompt")
	failIf(t, !strings.Contains(appendAntigravityContext("base prompt", got), "base prompt"), "appended prompt lost base prompt")
}
