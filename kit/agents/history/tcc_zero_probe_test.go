package history

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
	_ "modernc.org/sqlite"
)

func TestScanSourcesZeroTCCProbesAndPreservesManagedDocumentsRepo(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	restoreHome := agents.SetUserHomeDirForTest(home)
	defer restoreHome()

	docCodex := filepath.Join(home, "Documents", "Codex")
	docManaged := filepath.Join(home, "Documents", "my-repo")
	desktopDir := filepath.Join(home, "Desktop", "scratch")
	workRepo := filepath.Join(home, "work", "app")
	for _, dir := range []string{docCodex, docManaged, desktopDir, workRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// 1. Codex sessions: one in ~/Documents/Codex (must be excluded with zero probes)
	// and one in ~/Documents/my-repo (must be kept for upstream managed matching with zero probes).
	codexDay := filepath.Join(home, ".codex", "sessions", "2026", "12", "16")
	if err := os.MkdirAll(codexDay, 0o755); err != nil {
		t.Fatalf("mkdir codexDay: %v", err)
	}
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-01-codex-doc.jsonl"),
		`{"timestamp":"2026-12-16T00:00:01Z","type":"session_meta","payload":{"id":"codex-doc","cwd":"`+docCodex+`"}}`+"\n")
	writeFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-02-codex-managed.jsonl"),
		`{"timestamp":"2026-12-16T00:00:02Z","type":"session_meta","payload":{"id":"codex-managed","cwd":"`+docManaged+`"}}`+"\n")
	writeFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-03-codex-lower.jsonl"),
		`{"timestamp":"2026-12-16T00:00:03Z","type":"session_meta","payload":{"id":"codex-lower","cwd":"`+filepath.Join(home, "documents", "codex")+`"}}`+"\n")

	// 2. Antigravity conversation_summaries.db + brain transcript referencing ~/Documents/my-repo & ~/Desktop/scratch.
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatalf("mkdir .gemini/config: %v", err)
	}
	agyDir := filepath.Join(home, ".gemini", "antigravity")
	convID := "11111111-1111-1111-1111-111111111111"
	writeFile(filepath.Join(agyDir, "brain", convID, ".system_generated", "logs", "transcript.jsonl"),
		`{"createdAt":"2026-12-16T00:00:01Z","source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hello"}`+"\n")
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT,
		preview TEXT,
		parent_conversation_id TEXT,
		workspace_uris TEXT,
		last_modified_time TEXT
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?, ?, ?)`,
		convID, "Doc Session", "hi", "", `["file://`+docManaged+`"]`, "2026-12-16T00:00:01Z"); err != nil {
		t.Fatalf("insert summary: %v", err)
	}
	_ = db.Close()

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	sources, err := ScanSources(context.Background(), ScanOptions{
		IncludeSubagent: true,
		Discovery: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
	})
	if err != nil {
		t.Fatalf("ScanSources: %v", err)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC filesystem probes during ScanSources, got: %v", tccProbes)
	}

	gotIDs := make(map[string]string, len(sources))
	for _, s := range sources {
		gotIDs[s.SessionIDHint] = s.WorkspacePath
	}
	if _, excluded := gotIDs["codex-doc"]; excluded {
		t.Fatalf("expected ~/Documents/Codex session to be excluded, got %+v", gotIDs)
	}
	if _, excluded := gotIDs["codex-lower"]; excluded {
		t.Fatalf("expected ~/documents/codex (lowercase) session to be excluded, got %+v", gotIDs)
	}
	if gotIDs["codex-managed"] != docManaged {
		t.Fatalf("expected managed ~/Documents/my-repo codex session preserved, got %+v", gotIDs)
	}
	if gotIDs["antigravity-"+convID] != docManaged {
		t.Fatalf("expected managed ~/Documents/my-repo antigravity session preserved, got %+v", gotIDs)
	}
}
