package domain

import (
	"context"
	"path/filepath"
	"testing"
)

func TestToolEvidenceEffectiveFollowsAValidProjectOverride(t *testing.T) {
	for _, raw := range []string{"", " {}", "null", "{", `{"enabled":"true"}`, `{"enabled":null}`} {
		if ParseToolEvidenceEnabled(raw) != nil || !ToolEvidenceEffective(`{"enabled":true}`, raw) ||
			!ToolEvidenceEffective(raw, "") || ToolEvidenceEffective(`{"enabled":false}`, raw) {
			t.Errorf("unexpected fallback for %q", raw)
		}
	}
	if ToolEvidenceEffective(`{"enabled":true}`, `{"enabled":false}`) ||
		!ToolEvidenceEffective(`{"enabled":false}`, `{"enabled":true}`) ||
		ToolEvidenceEffective("", `{"enabled":false}`) {
		t.Fatal("explicit project override did not take precedence")
	}
}

func TestUpdateToolEvidenceSettingsClearsRevokedQAPhraseTokens(t *testing.T) {
	ctx := context.Background()
	store, err := OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenUnifiedStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	stamp := NowUTCMicro()
	if err := store.UpsertProject(ctx, Project{
		ID:        "proj-1",
		Name:      "Proj One",
		DatasetID: "ds-1",
		Status:    "active",
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	var qaRowID int64
	if err := store.Writer().QueryRowContext(ctx, `INSERT INTO messages(dataset_id,project_id,session_id,entry_id,kind,delivery_purpose,capture_phase,payload_json,event_at,updated_at)
		VALUES('ds-1','proj-1','s-1','qa-1','capture_qa','qa','saved','{"question":"how to build","answer":"run go test"}',?,?) RETURNING row_id`,
		stamp, stamp).Scan(&qaRowID); err != nil {
		t.Fatalf("insert qa message: %v", err)
	}
	var chunkRowID int64
	if err := store.Writer().QueryRowContext(ctx, `INSERT INTO search_chunks(dataset_id,source_kind,message_row_id,title,content,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,updated_at)
		VALUES('ds-1','qa',?,'how to build','run go test','how build','how build','secret_trace_path.go','secret trace path',?) RETURNING chunk_rowid`,
		qaRowID, stamp).Scan(&chunkRowID); err != nil {
		t.Fatalf("insert qa search_chunk: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO search_fts(rowid,exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens,synonym_tokens)
		VALUES(?,'how build','how build','how to build','','secret_trace_path.go','secret trace path','')`, chunkRowID); err != nil {
		t.Fatalf("insert search_fts: %v", err)
	}

	var beforeHits int
	if err := store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH '"secret_trace_path.go"'`).Scan(&beforeHits); err != nil || beforeHits != 1 {
		t.Fatalf("before disable: hits=%d err=%v, want 1", beforeHits, err)
	}

	disabled := false
	if err := store.UpdateToolEvidenceSettings(ctx, "proj-1", &disabled, stamp); err != nil {
		t.Fatalf("UpdateToolEvidenceSettings(false): %v", err)
	}

	var pExact, pFTS string
	if err := store.Reader().QueryRowContext(ctx, `SELECT phrase_exact_tokens, phrase_fts_tokens FROM search_chunks WHERE chunk_rowid=?`, chunkRowID).Scan(&pExact, &pFTS); err != nil {
		t.Fatalf("read cleared chunk: %v", err)
	}
	if pExact != "" || pFTS != "" {
		t.Fatalf("expected cleared phrase tokens, got exact=%q fts=%q", pExact, pFTS)
	}
	var afterHits, qaHits int
	if err := store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH '"secret_trace_path.go"'`).Scan(&afterHits); err != nil || afterHits != 0 {
		t.Fatalf("revoked trace token still searchable: hits=%d err=%v", afterHits, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH 'build'`).Scan(&qaHits); err != nil || qaHits != 1 {
		t.Fatalf("original qa token lost after clearing trace tokens: hits=%d err=%v", qaHits, err)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("search_fts integrity-check failed: %v", err)
	}
}
