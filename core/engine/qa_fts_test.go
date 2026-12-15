package engine_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	_ "modernc.org/sqlite"
)

func openQAFTSTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "qa_fts.sqlite3"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const ddl = `
PRAGMA foreign_keys = ON;
CREATE TABLE projects (
    dataset_id TEXT PRIMARY KEY,
    id TEXT NOT NULL,
    kind TEXT NOT NULL,
    name TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'active',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE messages (
    row_id INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    event_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(dataset_id, row_id)
);
CREATE TABLE search_chunks (
    chunk_rowid INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    source_kind TEXT NOT NULL CHECK(source_kind IN ('memory','common','direct','file','qa')),
    memory_id TEXT NULL,
    message_row_id INTEGER NULL,
    ordinal INTEGER NOT NULL DEFAULT 0,
    lifecycle_state TEXT NOT NULL DEFAULT 'active',
    title TEXT NOT NULL DEFAULT '',
    heading_path TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    exact_tokens TEXT NOT NULL DEFAULT '',
    fts_tokens TEXT NOT NULL DEFAULT '',
    phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens TEXT NOT NULL DEFAULT '',
    synonym_tokens TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    FOREIGN KEY(dataset_id, message_row_id) REFERENCES messages(dataset_id, row_id) ON DELETE RESTRICT
);
CREATE VIRTUAL TABLE search_fts USING fts5(
    exact_tokens,
    fts_tokens,
    title,
    heading_path,
    phrase_exact_tokens,
    phrase_fts_tokens,
    synonym_tokens,
    content='search_chunks',
    content_rowid='chunk_rowid',
    tokenize='unicode61 tokenchars ''_.-:/'''
);
INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('ds-1','p-1','project','Demo','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
INSERT INTO messages(row_id,dataset_id,project_id,session_id,kind,payload_json,event_at,updated_at)
VALUES
  (11,'ds-1','p-1','s-1','capture_qa','{}','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z'),
  (12,'ds-1','p-1','s-1','capture_qa','{}','2026-12-01T00:01:00Z','2026-12-01T00:01:00Z');
`
	if _, err := db.ExecContext(t.Context(), ddl); err != nil {
		t.Fatalf("seed schema: %v", err)
	}
	return db
}

func TestQAFTSTokenizationChunkingAndTxLifecycle(t *testing.T) {
	rawPrompt := "<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA>\n<USER_REQUEST>\nFix WriteCoordinator.WriteTx WAL checkpointing in core/domain/store.go\n</USER_REQUEST>\n<USER_SETTINGS_CHANGE>dark</USER_SETTINGS_CHANGE>"
	title := engine.CleanQATitle(rawPrompt)
	if title != "Fix WriteCoordinator.WriteTx WAL checkpointing in core/domain/store.go" {
		t.Fatalf("CleanQATitle = %q", title)
	}

	exact, words := engine.TokenizeLexical("WriteCoordinator.WriteTx 历史对话导入")
	if len(exact) == 0 || !strings.HasPrefix(exact[0], "mlid") {
		t.Fatalf("expected mlid exact identifier token, got %v", exact)
	}
	joinedWords := " " + strings.Join(words, " ") + " "
	for _, want := range []string{"write", "coordinator", "tx", "历史", "对话", "导入"} {
		if !strings.Contains(joinedWords, " "+want+" ") {
			t.Fatalf("expected subword/bigram %q in %q", want, joinedWords)
		}
	}

	// Verify code-fenced headings do not split chunks while large text splits cleanly.
	fencedAnswer := "```markdown\n# NotAHeadingInsideCodeFence\n```\n" + strings.Repeat("Detailed migration line with identifier foo_bar_v31.\n", 45)
	db := openQAFTSTestDB(t)
	ctx := t.Context()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-1", 11, rawPrompt, fencedAnswer, "2026-12-01T00:00:00.000000000Z"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("InsertQASearchChunksTx row 11: %v", err)
	}
	// Idempotent re-insert on the same row must replace cleanly without duplicate chunks or FTS corruption.
	if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-1", 11, rawPrompt, fencedAnswer, "2026-12-01T00:00:01.000000000Z"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("re-insert row 11: %v", err)
	}
	if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-1", 12, "Second turn question", "Answer mentioning sentinel_keep_row12", "2026-12-01T00:01:00.000000000Z"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("InsertQASearchChunksTx row 12: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("FTS integrity after insert: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var row11Chunks int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_chunks WHERE dataset_id='ds-1' AND source_kind='qa' AND message_row_id=11`).Scan(&row11Chunks); err != nil {
		t.Fatal(err)
	}
	if row11Chunks < 2 {
		t.Fatalf("expected multi-chunk split for row 11, got %d", row11Chunks)
	}

	var ftsHits int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'checkpointing'`).Scan(&ftsHits); err != nil {
		t.Fatal(err)
	}
	if ftsHits == 0 {
		t.Fatal("expected search_fts hit for 'checkpointing'")
	}

	// Delete row 11 chunks and verify FTS integrity + row 12 survival.
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.DeleteQASearchChunksTx(ctx, tx2, "ds-1", []int64{11, 11}); err != nil {
		_ = tx2.Rollback()
		t.Fatalf("DeleteQASearchChunksTx: %v", err)
	}
	if _, err := tx2.ExecContext(ctx, `INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		_ = tx2.Rollback()
		t.Fatalf("FTS integrity after delete: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'checkpointing'`).Scan(&ftsHits); err != nil {
		t.Fatal(err)
	}
	if ftsHits != 0 {
		t.Fatalf("expected 0 hits for deleted row 11, got %d", ftsHits)
	}
	var row12Hits int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'sentinel'`).Scan(&row12Hits); err != nil {
		t.Fatal(err)
	}
	if row12Hits != 1 {
		t.Fatalf("expected surviving row 12 FTS hit, got %d", row12Hits)
	}
}

func TestAppendQASearchPhrasesTxPreservesExistingAndMaintainsFTSIntegrity(t *testing.T) {
	db := openQAFTSTestDB(t)
	ctx := t.Context()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// No-op when row has no search_chunks yet.
	if err := engine.AppendQASearchPhrasesTx(ctx, tx, "ds-1", 11, []string{"docs/architecture/boundaries.md"}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("AppendQASearchPhrasesTx missing row: %v", err)
	}
	if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-1", 11, "Fix WAL bug", "Updated store code", "2026-12-01T00:00:00Z"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("InsertQASearchChunksTx: %v", err)
	}
	// Seed an existing trace phrase (simulating prior extraction enrichment).
	if err := engine.AppendQASearchPhrasesTx(ctx, tx, "ds-1", 11, []string{"trace_error_sentinel"}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("AppendQASearchPhrasesTx trace phrase: %v", err)
	}
	// Append read_paths phrases without wiping trace phrase or title/content.
	if err := engine.AppendQASearchPhrasesTx(ctx, tx, "ds-1", 11, []string{"docs/architecture/boundaries.md", "AGENTS.md"}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("AppendQASearchPhrasesTx read_paths: %v", err)
	}
	// Idempotent re-append with identical phrases should be a no-op and keep integrity intact.
	if err := engine.AppendQASearchPhrasesTx(ctx, tx, "ds-1", 11, []string{"docs/architecture/boundaries.md"}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("AppendQASearchPhrasesTx idempotent: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("FTS integrity check failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx, `SELECT title, content, phrase_exact_tokens, phrase_fts_tokens
		FROM search_chunks WHERE dataset_id='ds-1' AND source_kind='qa' AND message_row_id=11
		ORDER BY ordinal`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var combinedContent strings.Builder
	chunkCount := 0
	for rows.Next() {
		var title, content, phraseExact, phraseFTS string
		if err := rows.Scan(&title, &content, &phraseExact, &phraseFTS); err != nil {
			t.Fatal(err)
		}
		chunkCount++
		if title != "Fix WAL bug" {
			t.Fatalf("title mutated: %q", title)
		}
		combinedContent.WriteString(content)
		for _, want := range []string{"trace", "sentinel", "boundaries", "agents"} {
			if !strings.Contains(" "+phraseFTS+" ", " "+want+" ") {
				t.Fatalf("missing token %q in phrase_fts_tokens=%q", want, phraseFTS)
			}
		}
		if phraseExact == "" {
			t.Fatalf("expected non-empty phrase_exact_tokens")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if chunkCount != 2 || !strings.Contains(combinedContent.String(), "Updated store code") {
		t.Fatalf("unexpected chunks=%d combinedContent=%q", chunkCount, combinedContent.String())
	}
	for _, query := range []string{"sentinel", "boundaries"} {
		var hits int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH ?`, query).Scan(&hits); err != nil {
			t.Fatal(err)
		}
		if hits != chunkCount {
			t.Fatalf("FTS MATCH %q = %d, want %d", query, hits, chunkCount)
		}
	}
}
