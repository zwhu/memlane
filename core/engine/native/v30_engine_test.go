package native

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

type testUnifiedHandles struct{ db *sql.DB }

func (h testUnifiedHandles) Reader() *sql.DB { return h.db }
func (h testUnifiedHandles) Writer() *sql.DB { return h.db }
func (h testUnifiedHandles) WriteTx(ctx context.Context, fn engine.WriteTxFunc) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	return sqliteutil.FinishTx(tx, fn)
}
func openV30Test(t *testing.T, c Completer) (*Engine, *sql.DB) {
	t.Helper()
	return openV30TestConfig(t, Config{Completer: c})
}

func openV30TestConfig(t *testing.T, cfg Config) (*Engine, *sql.DB) {
	t.Helper()
	db := openV30TestDB(t)
	must(t, testError(db.ExecContext(t.Context(), "INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('d','d','project','Test','','')")))
	e, err := OpenWithHandles(t.Context(), cfg, testUnifiedHandles{db})
	must(t, err)
	t.Cleanup(func() { e.Close() })
	return e, db
}

func openV30TestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "v31.sqlite3")+"?_pragma=foreign_keys(1)")
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../../domain/unified_schema.sql")
	must(t, err)
	must(t, testError(db.ExecContext(t.Context(), string(schema))))
	// Normalize pre-merge v30 DDL to v31 graph-free schema when graph_entities is still present.
	var hasGraph int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='graph_entities'").Scan(&hasGraph); err == nil && hasGraph > 0 {
		must(t, testError(db.ExecContext(t.Context(), `
			DROP TABLE IF EXISTS search_fts;
			DROP TABLE IF EXISTS search_chunks;
			DROP TABLE IF EXISTS graph_edges;
			DROP TABLE IF EXISTS graph_entities;
			ALTER TABLE projects RENAME COLUMN tool_graph_json TO tool_evidence_json;
			CREATE TABLE search_chunks (
				chunk_rowid         INTEGER PRIMARY KEY AUTOINCREMENT,
				dataset_id          TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
				source_kind         TEXT NOT NULL CHECK(source_kind IN ('memory','common','direct','file','qa')),
				memory_id           TEXT NULL,
				message_row_id      INTEGER NULL,
				ordinal             INTEGER NOT NULL DEFAULT 0,
				lifecycle_state     TEXT NOT NULL DEFAULT 'active' CHECK(lifecycle_state IN ('active','stale','superseded')),
				title               TEXT NOT NULL DEFAULT '',
				heading_path        TEXT NOT NULL DEFAULT '',
				content             TEXT NOT NULL DEFAULT '',
				exact_tokens        TEXT NOT NULL DEFAULT '',
				fts_tokens          TEXT NOT NULL DEFAULT '',
				phrase_exact_tokens TEXT NOT NULL DEFAULT '',
				phrase_fts_tokens   TEXT NOT NULL DEFAULT '',
				synonym_tokens      TEXT NOT NULL DEFAULT '',
				content_hash        TEXT NOT NULL DEFAULT '',
				updated_at          TEXT NOT NULL,
				CHECK(((memory_id IS NOT NULL) + (message_row_id IS NOT NULL)) = 1),
				CHECK(
					(source_kind IN ('memory','common','direct','file') AND memory_id IS NOT NULL) OR
					(source_kind = 'qa' AND message_row_id IS NOT NULL)
				),
				FOREIGN KEY(dataset_id, memory_id)      REFERENCES memories(dataset_id, id)     ON DELETE RESTRICT,
				FOREIGN KEY(dataset_id, message_row_id) REFERENCES messages(dataset_id, row_id) ON DELETE RESTRICT
			);
			CREATE INDEX idx_search_chunks_memory ON search_chunks(dataset_id, memory_id) WHERE memory_id IS NOT NULL;
			CREATE INDEX idx_search_chunks_message ON search_chunks(dataset_id, message_row_id) WHERE message_row_id IS NOT NULL;
			CREATE VIRTUAL TABLE search_fts USING fts5(
				exact_tokens, fts_tokens, title, heading_path, phrase_exact_tokens, phrase_fts_tokens, synonym_tokens,
				content='search_chunks', content_rowid='chunk_rowid', tokenize='unicode61 tokenchars ''_.-:/'''
			);
		`)))
	}
	return db
}

func TestV30EngineCRUDAndSearchLifecycle(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	if status, err := e.Health(ctx); err != nil || !status.OK {
		t.Fatalf("health: %+v %v", status, err)
	}
	var ids []string
	for _, state := range []string{"active", "stale", "superseded", "deleted"} {
		out, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "transaction isolation"})
		must(t, err)
		var stamp string
		var key int64
		if err := db.QueryRowContext(ctx, "SELECT updated_at,sort_ts_desc_key FROM memories WHERE id=?", out.DocumentID).Scan(&stamp, &key); err != nil || key >= 0 || key != v30SortTSDescKey(stamp) {
			t.Fatalf("sort key: %d %v", key, err)
		}
		ids = append(ids, out.DocumentID)
		must(t, testError(db.ExecContext(ctx, "UPDATE memories SET lifecycle_state=? WHERE id=?", state, out.DocumentID)))
	}
	result, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "isolation", Filters: engine.SearchFilters{Kind: "distilled", SessionID: "different", IncludeSessionContext: true, NodeSets: []string{"uncategorized"}}})
	if err != nil || len(result.Hits) != 2 {
		t.Fatalf("search: %+v %v", result, err)
	}
	if result.Hits[0].DocumentID != ids[0] || result.Hits[1].DocumentID != ids[1] || result.Hits[1].Score != 0.75*result.Hits[0].Score {
		t.Fatalf("lifecycle ordering: %+v", result.Hits)
	}
	must(t, testError(e.GetItem(ctx, scope, ids[0])))
	must(t, e.DeleteItem(ctx, scope, ids[0]))
	if _, err := e.GetItem(ctx, scope, ids[0]); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("deleted document: %v", err)
	}
	if _, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "isolation", Mode: engine.SearchMode("graph")}); !errors.Is(err, engine.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for removed graph search mode, got %v", err)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
	must(t, e.Close())
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("borrowed pool closed: %v", err)
	}
}

func TestV30SessionPublicationPartialAndReplay(t *testing.T) {
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
		return `{"lessons":[{"title":"Storage","statement":"Atomic publication","why_learned":"Observed rollback","lesson_type":"convention","source_indices":[1],"search_terms":["commit barrier"]}],"entities":[],"edges":[]}`, nil
	}))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	for _, session := range []string{"first", "second"} {
		must(t, testError(e.Ingest(ctx, engine.IngestRequest{Kind: engine.IngestKindCaptureQA, Scope: scope, SourceMeta: engine.SourceMeta{SessionID: session}, Content: map[string]any{"question": "How does storage publish?", "answer": "Atomic publication."}})))
	}
	denied := errors.New("revoked")
	calls := 0
	req := engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"first", "second"}, AttemptID: "first-attempt"}
	req.OnGroupCommitTx = func(ctx context.Context, tx *sql.Tx, key, digest string) error {
		calls++
		if _, err := tx.ExecContext(ctx, "INSERT INTO ops_records(id,kind,payload_json,created_at,updated_at) VALUES(?,'app_config',json_object('digest',?),'','')", key, digest); err != nil {
			return err
		}
		if calls == 2 {
			return denied
		}
		return nil
	}
	out, err := e.Extract(ctx, req)
	if !errors.Is(err, denied) || len(out.TouchedDocIDs) != 1 {
		t.Fatalf("partial result %+v %v", out, err)
	}
	hits, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "commit barrier"})
	if err != nil || len(hits.Hits) != 1 {
		t.Fatalf("published search terms %+v %v", hits, err)
	}
	var callbacks, commits int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FILTER (WHERE kind='app_config' AND scope_id=''),count(*) FILTER (WHERE kind='extract_group_run') FROM ops_records").Scan(&callbacks, &commits); err != nil || callbacks != 1 || commits != 1 {
		t.Fatalf("callbacks %d commits %d: %v", callbacks, commits, err)
	}
	req.AttemptID = "retry"
	req.SessionIDs = []string{"first"}
	replay, err := e.Extract(ctx, req)
	if err != nil || replay.ReusedGroups != 1 || calls != 2 || replay.ModelCalls != 0 {
		t.Fatalf("replay %+v; hooks=%d: %v", replay, calls, err)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestV30DocumentPublicationHook(t *testing.T) {
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) { return `{"lessons":[]}`, nil }))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "source document"})
	must(t, err)
	denied := errors.New("revoked")
	reject := true
	req := engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}, OnDocCommitTx: func(ctx context.Context, tx *sql.Tx, id, digest string) error {
		if id != doc.DocumentID || digest != doc.ContentHash {
			return engine.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO ops_records(id,kind,created_at,updated_at) VALUES('hook','app_config','','')"); err != nil {
			return err
		}
		if reject {
			return denied
		}
		return nil
	}}
	if _, err := e.Extract(ctx, req); !errors.Is(err, denied) {
		t.Fatalf("expected revocation: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM ops_records WHERE id='hook'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("revoked write: %d %v", count, err)
	}
	reject = false
	if out, err := e.Extract(ctx, req); err != nil || !out.OK {
		t.Fatalf("publish %+v %v", out, err)
	}
	item, err := e.GetItem(ctx, scope, doc.DocumentID)
	if err != nil || item.PipelineStatus != "extracted" {
		t.Fatalf("published item %+v %v", item, err)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestV30DocumentDistillAndQAIndexPaths(t *testing.T) {
	docLessonsJSON := `{"lessons":[{"title":"Alpha rule","statement":"Alpha links Beta via unified FTS5","why_learned":"Documented in source","lesson_type":"convention","state_key":"","source_indices":[],"source_phrases":[],"search_terms":["alpha-beta link"]}]}`
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) { return docLessonsJSON, nil }))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d", UserID: "user"}
	check := func() {
		t.Helper()
		must(t, e.VerifySearchIndexIntegrity(ctx))
	}
	doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "first source"})
	must(t, err)
	must(t, testError(e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}})))
	check()
	if search, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Mode: engine.SearchModeChunks, Query: "alpha-beta link"}); err != nil || len(search.Hits) == 0 {
		t.Fatalf("document distilled lesson search %+v %v", search, err)
	}
	must(t, e.DeleteItem(ctx, scope, doc.DocumentID))
	check()
	scope.UserID = "engine-user"
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(native_idem_key,dataset_id,project_id,session_id,user_id,kind,delivery_purpose,payload_json,meta_json,event_at,updated_at)
      VALUES('qa-key','d','d','s','archive-user','capture_qa','qa','{"content":{"question":"checksum","answer":"verified"},"source_meta":{"node_set":["qa-tag"]},"idempotency_key":"qa-key"}','{"engine_user_id":"engine-user","payload_sha256":"envelope-hash"}','','')`); err != nil {
		t.Fatal(err)
	}
	req := engine.IngestRequest{Scope: scope, IdempotencyKey: "qa-key", Kind: engine.IngestKindCaptureQA, SourceMeta: engine.SourceMeta{SessionID: "s"}, Content: map[string]any{"question": "checksum", "answer": "verified"}}
	qa, err := e.Ingest(ctx, req)
	must(t, err)
	check()
	hit, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "checksum", Filters: engine.SearchFilters{Kind: "raw_doc", NodeSets: []string{"qa-tag"}}})
	if err != nil || len(hit.Hits) != 1 || hit.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID {
		t.Fatalf("QA search %+v %v", hit, err)
	}
	if item, err := e.GetItem(ctx, scope, hit.Hits[0].DocumentID); err != nil || !strings.Contains(item.Content, "verified") {
		t.Fatalf("QA readback: %v", err)
	}
	if replay, err := e.Ingest(ctx, req); err != nil || !replay.Deduplicated || replay.EntryID != qa.EntryID {
		t.Fatalf("QA replay: %v", err)
	}
	var outerKey string
	if err := db.QueryRowContext(ctx, "SELECT json_extract(payload_json,'$.idempotency_key') FROM messages WHERE entry_id=?", qa.EntryID).Scan(&outerKey); err != nil || outerKey != "qa-key" {
		t.Fatalf("envelope: %v", err)
	}
	must(t, testError(db.ExecContext(ctx, "UPDATE messages SET extract_result_unknown=1 WHERE entry_id=?", qa.EntryID)))
	if result, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "checksum"}); err != nil || len(result.Hits) != 0 {
		t.Fatalf("unknown QA: %v", err)
	}

	must(t, e.DeleteItem(ctx, scope, hit.Hits[0].DocumentID))
	var payload string
	if err := db.QueryRowContext(ctx, "SELECT payload_json FROM messages WHERE entry_id=?", qa.EntryID).Scan(&payload); err != nil || payload != "{}" {
		t.Fatalf("QA tombstone: %v", err)
	}
	check()
}

func TestV30IngestArchiveQAWithEmptyEngineUser(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(native_idem_key,dataset_id,project_id,session_id,user_id,kind,delivery_purpose,payload_json,meta_json,event_at,updated_at)
 VALUES('qa-key','d','d','s','archive-user','capture_qa','qa','{"content":{"question":"checksum","answer":"verified"},"source_meta":{}}','{"engine_user_id":""}','','')`); err != nil {
		t.Fatal(err)
	}
	req := engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: "d", UserID: ""},
		IdempotencyKey: "qa-key",
		Kind:           engine.IngestKindCaptureQA,
		SourceMeta:     engine.SourceMeta{SessionID: "s"},
		Content:        map[string]any{"question": "checksum", "answer": "verified"},
	}
	first, err := e.Ingest(ctx, req)
	if err != nil || first.EntryID == "" || first.Deduplicated {
		t.Fatalf("first ingest = %+v, %v", first, err)
	}
	replay, err := e.Ingest(ctx, req)
	if err != nil || replay.EntryID != first.EntryID || !replay.Deduplicated {
		t.Fatalf("replay = %+v, %v, want deduplicated entry %q", replay, err, first.EntryID)
	}
}

func TestV30ConcurrentGroupPublication(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e, _ := openV30Test(t, completionFunc(func(ctx context.Context, _ CompletionRequest) (string, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return `{"lessons":[],"entities":[],"edges":[]}`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}))
	scope := engine.Scope{DatasetID: "d"}
	must(t, testError(e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureQA, SourceMeta: engine.SourceMeta{SessionID: "s"}, Content: map[string]any{"question": "How is publication serialized?", "answer": "Single winner."}})))
	callbacks := make(chan string, 2)
	results := make(chan error, 2)
	for _, attempt := range []string{"one", "two"} {
		go func() {
			_, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s"}, AttemptID: attempt, OnGroupCommitTx: func(_ context.Context, _ *sql.Tx, key, _ string) error { callbacks <- key; return nil }})
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both attempts did not reach the model")
		}
	}
	close(release)
	for range 2 {
		must(t, <-results)
	}
	if len(callbacks) != 1 {
		t.Fatalf("committed hook count = %d", len(callbacks))
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestV30ExactReplacementAndIndex(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	store := e.store
	lesson := lessonOutput{Title: "State", Statement: "Previous protocol", Type: "state", StateKey: "protocol"}
	publish := func(date string) string {
		t.Helper()
		var id string
		err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			var err error
			id, err = (sqliteMemoryPublisher{}).PublishLessonTx(ctx, tx, "d", "s", date, lesson)
			return err
		})
		must(t, err)
		must(t, e.VerifySearchIndexIntegrity(ctx))
		return id
	}
	old := publish("2026-01-01")
	if replay := publish("2026-01-01"); old != replay {
		t.Fatalf("exact replay duplicated the memory")
	}
	lesson.Statement = "Current protocol"
	current := publish("2026-02-01")
	lesson.Statement = "Older protocol"
	if winner := publish("2025-01-01"); winner != current {
		t.Fatalf("older observation displaced the current state")
	}
	var state, successor string
	if err := db.QueryRowContext(ctx, "SELECT lifecycle_state,superseded_by_id FROM memories WHERE id=?", old).Scan(&state, &successor); err != nil || state != "superseded" || successor != current {
		t.Fatalf("replacement state: %s %v", state, err)
	}
}

func TestV30BM25Ranking(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	var strong string
	for i, body := range []string{"quartz among several other words", "quartz quartz quartz"} {
		out, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: body})
		must(t, err)
		if i == 1 {
			strong = out.DocumentID
		}
	}
	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "quartz", Filters: engine.SearchFilters{Kind: "memory,direct"}})
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DocumentID != strong || out.Hits[0].Score <= out.Hits[1].Score || !out.Hits[0].DirectMatch {
		t.Fatalf("BM25 ranking: %+v %v", out, err)
	}
}

func TestRecentTurnTraceEnrichmentRespectsDeliveryPurposeAndScope(t *testing.T) {
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
		return `{"lessons":[]}`, nil
	}))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d", UserID: "u1"}

	// 1. Archive-only trace for same agent/user: must NOT enrich QA.
	archiveTrace, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureTrace,
		IdempotencyKey: "trace-archive-only",
		SourceMeta:     engine.SourceMeta{SessionID: "s-scope", ExternalMetadata: map[string]any{"agent_id": "agent-a"}},
		Content: map[string]any{
			"tool_name":     "edit_file",
			"method_params": map[string]any{"file_path": "secret_archive_only.go"},
		},
	})
	must(t, err)
	must(t, testError(db.ExecContext(ctx, `UPDATE messages SET delivery_purpose='archive_only' WHERE entry_id=?`, archiveTrace.EntryID)))

	// 2. tool_evidence trace from a different agent in the same session: must NOT enrich agent-a's QA.
	_, err = e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureTrace,
		IdempotencyKey: "trace-other-agent",
		SourceMeta:     engine.SourceMeta{SessionID: "s-scope", ExternalMetadata: map[string]any{"agent_id": "agent-b"}},
		Content: map[string]any{
			"tool_name":     "edit_file",
			"method_params": map[string]any{"file_path": "other_agent_only.go"},
		},
	})
	must(t, err)

	// 3. Valid tool_evidence trace from the same agent & user: MUST enrich QA.
	validTrace, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureTrace,
		IdempotencyKey: "trace-valid-agent",
		SourceMeta:     engine.SourceMeta{SessionID: "s-scope", ExternalMetadata: map[string]any{"agent_id": "agent-a"}},
		Content: map[string]any{
			"tool_name":     "edit_file",
			"method_params": map[string]any{"file_path": "allowed_agent_file.go"},
		},
	})
	must(t, err)

	qa, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-scope-1",
		SourceMeta:     engine.SourceMeta{SessionID: "s-scope", ExternalMetadata: map[string]any{"agent_id": "agent-a"}},
		Content:        map[string]any{"question": "Did the patch land?", "answer": "Yes, patched cleanly."},
	})
	must(t, err)

	var pExact, pFTS string
	must(t, db.QueryRowContext(ctx, `SELECT sc.phrase_exact_tokens, sc.phrase_fts_tokens
		FROM search_chunks sc JOIN messages m ON m.row_id=sc.message_row_id
		WHERE sc.source_kind='qa' AND m.entry_id=?`, qa.EntryID).Scan(&pExact, &pFTS))
	if !strings.Contains(pFTS, "allowed agent file go") || pExact == "" {
		t.Fatalf("expected allowed_agent_file.go tokens in QA phrase_fts_tokens, got fts=%q exact=%q", pFTS, pExact)
	}
	if strings.Contains(pFTS, "secret") || strings.Contains(pFTS, "other") {
		t.Fatalf("leaked archive_only or cross-agent trace into QA phrase_fts_tokens: %q", pFTS)
	}

	// 4. Revoke tool_evidence before session extraction: commitSessionGroups must clear stale QA phrase tokens.
	must(t, testError(db.ExecContext(ctx, `UPDATE messages SET delivery_purpose='archive_only' WHERE entry_id=?`, validTrace.EntryID)))
	_, err = e.Extract(ctx, engine.ExtractRequest{
		Scope:                scope,
		Mode:                 engine.ExtractModeSessions,
		SessionIDs:           []string{"s-scope"},
		CaptureAgentID:       "agent-a",
		CaptureArchiveUserID: "u1",
		ExpectedEntryIDs:     []string{qa.EntryID},
	})
	must(t, err)

	must(t, db.QueryRowContext(ctx, `SELECT sc.phrase_exact_tokens, sc.phrase_fts_tokens
		FROM search_chunks sc JOIN messages m ON m.row_id=sc.message_row_id
		WHERE sc.source_kind='qa' AND m.entry_id=?`, qa.EntryID).Scan(&pExact, &pFTS))
	if pExact != "" || pFTS != "" {
		t.Fatalf("expected stale QA phrase tokens to be cleared on commit, got exact=%q fts=%q", pExact, pFTS)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestOpenWithHandlesReindexesV30SynonymTokensOnce(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()

	// Seed a memory with both source_phrases_json and search_terms_json, then
	// overwrite search_chunks to simulate a v30 pre-baked chunk (synonym_tokens=''
	// and unfiltered search_terms baked into phrase_*).
	stamp := nowText()
	must(t, testError(db.ExecContext(ctx, `INSERT INTO memories(
		id,dataset_id,kind,title,content,content_hash,lifecycle_state,
		search_terms_json,source_phrases_json,created_at,updated_at)
		VALUES('mem-v30','d','memory','Gateway retry policy','Gateway retries transient 503 failures','hash-v30','active',
		'["config","exponential_backoff_alias"]','[{"entry_id":"e1","role":"user","phrase":"inbox_worker.go"}]',?,?)`, stamp, stamp)))
	must(t, testError(db.ExecContext(ctx, `INSERT INTO search_chunks(
		dataset_id,source_kind,memory_id,title,content,exact_tokens,fts_tokens,
		phrase_exact_tokens,phrase_fts_tokens,synonym_tokens,updated_at)
		VALUES('d','memory','mem-v30','Gateway retry policy','Gateway retries transient 503 failures',
		'gateway retry policy','gateway retry policy',
		'inbox_worker.go config exponential_backoff_alias','inbox worker go config exponential backoff alias','',?)`, stamp)))
	must(t, testError(db.ExecContext(ctx, `INSERT INTO search_fts(search_fts) VALUES('rebuild')`)))
	// Remove the empty-store version watermark to simulate a pre-v2 legacy store.
	must(t, testError(db.ExecContext(ctx, `DELETE FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND ref_id='search_index_version'`)))

	// Re-open engine on the same handles: one-pass search_index_version=2 re-index must run.
	reopened, err := OpenWithHandles(ctx, Config{}, e.store)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })

	var pExact, pFTS, syn string
	must(t, db.QueryRowContext(ctx, `SELECT phrase_exact_tokens, phrase_fts_tokens, synonym_tokens
		FROM search_chunks WHERE dataset_id='d' AND memory_id='mem-v30'`).Scan(&pExact, &pFTS, &syn))
	if !strings.Contains(pFTS, "inbox worker go") || pExact == "" {
		t.Fatalf("expected source phrase inbox_worker.go tokens in phrase_fts_tokens, got fts=%q exact=%q", pFTS, pExact)
	}
	if strings.Contains(pFTS, "exponential") || strings.Contains(" "+pFTS+" ", " config ") {
		t.Fatalf("search_terms leaked into phrase_fts_tokens after reindex: %q", pFTS)
	}
	if !strings.Contains(syn, "exponential") {
		t.Fatalf("expected filtered search_term in synonym_tokens, got %q", syn)
	}
	if strings.Contains(" "+syn+" ", " config ") {
		t.Fatalf("generic decoy term 'config' was not filtered from synonym_tokens: %q", syn)
	}

	var indexVer int
	must(t, db.QueryRowContext(ctx, `SELECT schema_ver FROM ops_records
		WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id='search_index_version' AND status='committed'`).Scan(&indexVer))
	if indexVer != currentSearchIndexVersion {
		t.Fatalf("search_index_version schema_ver = %d, want %d", indexVer, currentSearchIndexVersion)
	}

	// Second reopen must be a fast no-op (does not overwrite manual marker).
	must(t, testError(db.ExecContext(ctx, `UPDATE search_chunks SET synonym_tokens='sentinel_unchanged' WHERE dataset_id='d' AND memory_id='mem-v30'`)))
	reopened2, err := OpenWithHandles(ctx, Config{}, e.store)
	must(t, err)
	t.Cleanup(func() { must(t, reopened2.Close()) })
	must(t, db.QueryRowContext(ctx, `SELECT synonym_tokens FROM search_chunks WHERE dataset_id='d' AND memory_id='mem-v30'`).Scan(&syn))
	if syn != "sentinel_unchanged" {
		t.Fatalf("second OpenWithHandles unexpectedly re-indexed after version watermark was committed: %q", syn)
	}
}
