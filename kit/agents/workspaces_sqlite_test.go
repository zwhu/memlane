package agents

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

func execTestSQLite(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	mustSucceed(t, os.MkdirAll(filepath.Dir(dbPath), 0o700))
	db, err := sql.Open("sqlite", dbPath)
	mustSucceed(t, err)
	defer db.Close()
	for _, stmt := range stmts {
		_, err := db.Exec(stmt)
		mustSucceed(t, err)
	}
}

func TestDiscoverHostWorkspacesTraeXAndAntigravity(t *testing.T) {
	opts := workspaceTestOptions(t, HostTraeX, HostAntigravity)
	traeRepo := workspaceTestDir(t, filepath.Join(opts.Home, "work", "trae-app"))
	traeSQLRepo := workspaceTestDir(t, filepath.Join(opts.Home, "work", "trae-sql"))
	agyRepo := workspaceTestDir(t, filepath.Join(opts.Home, "work", "agy-app"))

	// TRAE CLI: session JSONL under ~/.trae/sessions + state_3.sqlite under ~/.trae/cli
	workspaceTestWrite(t,
		filepath.Join(opts.Home, ".trae", "sessions", "2025", "12", "03", "rollout-1.jsonl"),
		workspaceTestCodexRecord(t, traeRepo, workspaceOlder)+"\n",
	)
	traeStateDB := filepath.Join(opts.Home, ".trae", "cli", "state_3.sqlite")
	execTestSQLite(t, traeStateDB,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, cwd TEXT, updated_at_ms INTEGER)`,
		`INSERT INTO threads VALUES ('th-1', '`+traeSQLRepo+`', 1764727200000)`,
	)

	// Antigravity: ~/.gemini/antigravity/conversation_summaries.db alongside ~/.gemini/config
	agyDB := filepath.Join(opts.Home, ".gemini", "antigravity", "conversation_summaries.db")
	agyURI := (&url.URL{Scheme: "file", Path: agyRepo}).String()
	execTestSQLite(t, agyDB,
		`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, workspace_uris TEXT, last_modified_time TEXT)`,
		`INSERT INTO conversation_summaries VALUES ('conv-1', '["`+agyURI+`"]', '`+workspaceNewer+`')`,
	)

	got := DiscoverHostWorkspaces(t.Context(), opts)
	var gotPaths []string
	for _, w := range got {
		gotPaths = append(gotPaths, w.HostKind+":"+w.Path)
	}
	for _, want := range []string{
		HostTraeX + ":" + traeRepo,
		HostTraeX + ":" + traeSQLRepo,
		HostAntigravity + ":" + agyRepo,
	} {
		if !slices.Contains(gotPaths, want) {
			t.Fatalf("missing expected workspace %q in %v", want, gotPaths)
		}
	}

	// Ensure ReadHostSessionDB created zero -wal / -shm sidecars.
	for _, dbPath := range []string{traeStateDB, agyDB} {
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Lstat(dbPath + suffix); !os.IsNotExist(err) {
				t.Fatalf("unexpected sidecar created: %s", dbPath+suffix)
			}
		}
	}
}
