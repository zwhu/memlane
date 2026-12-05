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
)

type testUnifiedHandles struct{ db *sql.DB }

func (h testUnifiedHandles) Reader() *sql.DB { return h.db }
func (h testUnifiedHandles) Writer() *sql.DB { return h.db }
func (h testUnifiedHandles) WriteTx(ctx context.Context, fn engine.WriteTxFunc) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return finishTx(tx, fn)
}
func openV30Test(t *testing.T, c Completer) (*Engine, *sql.DB) {
	t.Helper()
	return openV30TestConfig(t, Config{Completer: c})
}

func openV30TestConfig(t *testing.T, cfg Config) (*Engine, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "v30.sqlite3")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../../domain/unified_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), string(schema)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), "INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('d','d','project','Test','','')"); err != nil {
		t.Fatal(err)
	}
	e, err := OpenWithHandles(t.Context(), cfg, testUnifiedHandles{db})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, db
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
		if err != nil {
			t.Fatal(err)
		}
		var stamp string
		var key int64
		if err := db.QueryRowContext(ctx, "SELECT updated_at,sort_ts_desc_key FROM memories WHERE id=?", out.DocumentID).Scan(&stamp, &key); err != nil || key >= 0 || key != v30SortTSDescKey(stamp) {
			t.Fatalf("sort key: %d %v", key, err)
		}
		ids = append(ids, out.DocumentID)
		if _, err := db.ExecContext(ctx, "UPDATE memories SET lifecycle_state=? WHERE id=?", state, out.DocumentID); err != nil {
			t.Fatal(err)
		}
	}
	result, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "isolation", Filters: engine.SearchFilters{Kind: "distilled", SessionID: "different", IncludeSessionContext: true, NodeSets: []string{"uncategorized"}}})
	if err != nil || len(result.Hits) != 2 {
		t.Fatalf("search: %+v %v", result, err)
	}
	if result.Hits[0].DocumentID != ids[0] || result.Hits[1].DocumentID != ids[1] || result.Hits[1].Score != 0.75*result.Hits[0].Score {
		t.Fatalf("lifecycle ordering: %+v", result.Hits)
	}
	list, err := e.ListItems(ctx, engine.ListRequest{Scope: scope, Limit: 1})
	if err != nil || len(list.Items) != 1 || !list.HasMore {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := e.GetItem(ctx, scope, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := e.DeleteItem(ctx, scope, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GetItem(ctx, scope, ids[0]); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("deleted document: %v", err)
	}
	if graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope}); err != nil || !graph.OK {
		t.Fatalf("graph: %+v %v", graph, err)
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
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
		if _, err := e.Ingest(ctx, engine.IngestRequest{Kind: engine.IngestKindCaptureTrace, Scope: scope, SourceMeta: engine.SourceMeta{SessionID: session}, Content: map[string]any{"tool_name": "read", "status": "success"}}); err != nil {
			t.Fatal(err)
		}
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
	if err := db.QueryRowContext(ctx, "SELECT count(*) FILTER (WHERE kind='app_config'),count(*) FILTER (WHERE kind='extract_group_run') FROM ops_records").Scan(&callbacks, &commits); err != nil || callbacks != 1 || commits != 1 {
		t.Fatalf("callbacks %d commits %d: %v", callbacks, commits, err)
	}
	req.AttemptID = "retry"
	req.SessionIDs = []string{"first"}
	replay, err := e.Extract(ctx, req)
	if err != nil || replay.ReusedGroups != 1 || calls != 2 || replay.ModelCalls != 0 {
		t.Fatalf("replay %+v; hooks=%d: %v", replay, calls, err)
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV30DocumentPublicationHook(t *testing.T) {
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) { return `{"entities":[],"edges":[]}`, nil }))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "source document"})
	if err != nil {
		t.Fatal(err)
	}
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
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV30FileIndexWritesAndDeletes(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	path := t.TempDir()
	req := engine.FileSyncRequest{Scope: engine.Scope{DatasetID: "d"}, RootID: "root", CanonicalPath: path}
	file := filepath.Join(path, "topic.md")
	for _, body := range []string{"original content", "replacement content", ""} {
		var err error
		if body == "" {
			err = os.Remove(file)
		} else {
			err = os.WriteFile(file, []byte(body), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := e.SyncFiles(ctx, req)
		if err != nil || !out.OK {
			t.Fatalf("sync %+v %v", out, err)
		}
		if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatal(err)
		}
		list, err := e.ListFiles(ctx, engine.FileListRequest{Scope: req.Scope, RootID: req.RootID})
		if err != nil || list.LatestScan == nil {
			t.Fatalf("files %+v %v", list, err)
		}
		want := 1
		if body == "" {
			want = 0
		}
		if len(list.Items) != want {
			t.Fatalf("expected %d files, got %+v", want, list.Items)
		}
	}
}

func TestV30GraphAndQAIndexPaths(t *testing.T) {
	graphJSON := `{"entities":[{"name":"Alpha","entity_type":"concept","summary":"Primary","aliases":["Alias","ALIAS"]},{"name":"Beta","entity_type":"concept","summary":"Secondary","aliases":[]}],"edges":[{"src_name":"Alpha","src_type":"concept","dst_name":"Beta","dst_type":"concept","rel":"links","fact_text":"Alpha links Beta"}]}`
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) { return graphJSON, nil }))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d", UserID: "user"}
	check := func() {
		t.Helper()
		if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{}
	for _, body := range []string{"first source", "second source"} {
		doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: body})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, doc.DocumentID)
		if _, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}}); err != nil {
			t.Fatal(err)
		}
		check()
	}
	var aliases int
	if err := db.QueryRowContext(ctx, "SELECT json_array_length(aliases_json) FROM graph_entities WHERE norm_name='alpha'").Scan(&aliases); err != nil || aliases != 1 {
		t.Fatalf("aliases %d: %v", aliases, err)
	}
	if search, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Mode: engine.SearchModeGraph, Query: "Alias"}); err != nil || len(search.Hits) != 2 {
		t.Fatalf("graph search %+v %v", search, err)
	}
	for i, id := range ids {
		if err := e.DeleteItem(ctx, scope, id); err != nil {
			t.Fatal(err)
		}
		check()
		g, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
		if err != nil || len(g.Edges) != 1-i || len(g.Nodes) != 2*(1-i) {
			t.Fatalf("graph after deletion %+v %v", g, err)
		}
	}
	scope.UserID = "engine-user"
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(native_idem_key,dataset_id,project_id,session_id,user_id,kind,delivery_purpose,payload_json,meta_json,event_at,updated_at)
      VALUES('qa-key','d','d','s','archive-user','capture_qa','qa','{"content":{"question":"checksum","answer":"verified"},"source_meta":{"node_set":["qa-tag"]},"idempotency_key":"qa-key"}','{"engine_user_id":"engine-user","payload_sha256":"envelope-hash"}','','')`); err != nil {
		t.Fatal(err)
	}
	req := engine.IngestRequest{Scope: scope, IdempotencyKey: "qa-key", Kind: engine.IngestKindCaptureQA, SourceMeta: engine.SourceMeta{SessionID: "s"}, Content: map[string]any{"question": "checksum", "answer": "verified"}}
	qa, err := e.Ingest(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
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
	if _, err := db.ExecContext(ctx, "UPDATE messages SET extract_result_unknown=1 WHERE entry_id=?", qa.EntryID); err != nil {
		t.Fatal(err)
	}
	if result, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "checksum"}); err != nil || len(result.Hits) != 0 {
		t.Fatalf("unknown QA: %v", err)
	}

	if err := e.DeleteItem(ctx, scope, hit.Hits[0].DocumentID); err != nil {
		t.Fatal(err)
	}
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
	if _, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureTrace, SourceMeta: engine.SourceMeta{SessionID: "s"}, Content: map[string]any{"tool_name": "read", "status": "success"}}); err != nil {
		t.Fatal(err)
	}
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
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if len(callbacks) != 1 {
		t.Fatalf("committed hook count = %d", len(callbacks))
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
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
			id, err = v30PublishLesson(ctx, tx, "d", "s", date, lesson, graphOutput{}, 0)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatal(err)
		}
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

func TestV30ToolGraphBatchIndex(t *testing.T) {
	response := `{"entities":[{"name":"Inputs","entity_type":"concept","summary":"Primary","aliases":[]},{"name":"Outputs","entity_type":"concept","summary":"Secondary","aliases":[]}],"edges":[{"src_name":"Inputs","src_type":"concept","dst_name":"Outputs","dst_type":"concept","rel":"links","fact_text":"Inputs link outputs"}]}`
	e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) { return response, nil }))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	if _, err := e.Ingest(ctx, engine.IngestRequest{Kind: engine.IngestKindCaptureTrace, Scope: scope, SourceMeta: engine.SourceMeta{SessionID: "s"}, Content: map[string]any{"tool_name": "read", "status": "success"}}); err != nil {
		t.Fatal(err)
	}
	preview, err := e.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"s"}})
	if err != nil || len(preview.Sessions) != 1 {
		t.Fatalf("preview %+v %v", preview, err)
	}
	req := engine.ToolGraphBatchRequest{Scope: scope, Action: "prepare", Review: preview.Sessions[0]}
	prep, err := e.ToolGraphBatch(ctx, req)
	if err != nil || prep.Batch == nil {
		t.Fatalf("prepare %+v %v", prep, err)
	}
	req.Action, req.Batch = "run", prep.Batch
	out, err := e.ToolGraphBatch(ctx, req)
	if err != nil || !out.WatermarkConfirmed || out.Skipped {
		t.Fatalf("run %+v %v", out, err)
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.DeleteItem(ctx, scope, out.DocumentID); err != nil {
		t.Fatal(err)
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV30PruningPreservesEntityUsedByAnotherEdge(t *testing.T) {
	ctx := t.Context()
	tx := v30TestTx(t)
	repo := GraphEdgeRepo{}
	third, err := repo.upsertEntityTx(ctx, tx, "d", entityOutput{Name: "Third", Type: "concept"})
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range []GraphEdgeRecord{
		{ID: "first", DatasetID: "d", SourceID: "src", TargetID: "dst", Relation: "uses", Fact: "first fact", Sources: []GraphSource{{DocumentID: "a", ContentHash: "hash-a"}}},
		{ID: "second", DatasetID: "d", SourceID: "dst", TargetID: third, Relation: "uses", Fact: "second fact", Sources: []GraphSource{{DocumentID: "b", ContentHash: "hash-b"}}},
	} {
		if err := repo.UpsertEdgeSourcesTx(ctx, tx, edge); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.PruneDocumentTx(ctx, tx, "d", "a"); err != nil {
		t.Fatal(err)
	}
	var shared, orphan, remaining bool
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS (SELECT 1 FROM graph_entities WHERE id='dst'),
 EXISTS (SELECT 1 FROM graph_entities WHERE id='src'),
 EXISTS (SELECT 1 FROM graph_edges WHERE id='second')`).Scan(&shared, &orphan, &remaining)
	if err != nil || !shared || orphan || !remaining {
		t.Fatalf("prune state shared=%v orphan=%v remaining=%v: %v", shared, orphan, remaining, err)
	}
	if err := (SearchIndexRepo{}).VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
}

func TestV30GraphSearchExpandsOneHop(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	docs := make([]engine.IngestResult, 3)
	for i, body := range []string{"western document", "central document", "eastern document"} {
		var err error
		docs[i], err = e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: body})
		if err != nil {
			t.Fatal(err)
		}
	}
	repo := GraphEdgeRepo{}
	if err := e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var ids []string
		for _, name := range []string{"North", "South", "East", "West"} {
			id, err := repo.upsertEntityTx(ctx, tx, "d", entityOutput{Name: name, Type: "concept"})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for i, fact := range []string{"quartz deposit", "granite seam", "limestone ridge"} {
			doc := docs[i]
			err := repo.UpsertEdgeSourcesTx(ctx, tx, GraphEdgeRecord{ID: doc.DocumentID, DatasetID: "d", SourceID: ids[i], TargetID: ids[i+1], Relation: "connects", Fact: fact, Sources: []GraphSource{{DocumentID: doc.DocumentID, ContentHash: doc.ContentHash}}})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Mode: engine.SearchModeGraph, Query: "quartz"})
	if err != nil || len(out.Hits) != 2 {
		t.Fatalf("one-hop search %+v %v", out, err)
	}
	for _, hit := range out.Hits {
		if hit.DocumentID == docs[2].DocumentID {
			t.Fatal("search included a two-hop hit")
		}
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV30FileScanOverwriteAndRecovery(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	root := t.TempDir()
	req := engine.FileSyncRequest{Scope: engine.Scope{DatasetID: "d"}, RootID: "root", CanonicalPath: root}
	a, b := filepath.Join(root, "a.md"), filepath.Join(root, "b.md")
	for path, body := range map[string]string{a: "moving manuscript", b: "obsolete manuscript"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sync := func() engine.FileSyncResult {
		result, err := e.SyncFiles(ctx, req)
		if err != nil || !result.OK {
			t.Fatalf("sync: %v", err)
		}
		return result
	}
	sync()
	var source string
	if err := db.QueryRowContext(ctx, `SELECT id FROM memories WHERE json_extract(meta_json,'$.source_path')='a.md'`).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
	scan := sync()
	if scan.DeletedCount != 1 {
		t.Fatalf("deleted %d files", scan.DeletedCount)
	}
	if id, err := e.LookupFileRootID(ctx, req.Scope, root); err != nil || id != req.RootID {
		t.Fatalf("root lookup: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE ops_records SET payload_json=json_object('generation',?,'scanned_count',1) WHERE kind='file_scan_run' AND ref_id=?`, scan.Generation, scan.ScanID); err != nil {
		t.Fatal(err)
	}
	result, err := e.ListFiles(ctx, engine.FileListRequest{Scope: req.Scope, RootID: req.RootID})
	if err != nil || len(result.Items) != 1 || result.LatestScan == nil || result.LatestScan.ScanID != scan.ScanID || result.LatestScan.RootID != req.RootID || result.LatestScan.Phase != "completed" {
		t.Fatalf("scan recovery: %v", err)
	}
	var survivor string
	if err := db.QueryRowContext(ctx, `SELECT id FROM memories WHERE kind='file' AND lifecycle_state='active'`).Scan(&survivor); err != nil || survivor != source {
		t.Fatalf("identity after overwrite: %v", err)
	}
	if err := e.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV30BM25Ranking(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	var strong string
	for i, body := range []string{"quartz among several other words", "quartz quartz quartz"} {
		out, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: body})
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			strong = out.DocumentID
		}
	}
	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "quartz", Filters: engine.SearchFilters{Kind: "memory,direct"}})
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DocumentID != strong || out.Hits[0].Score <= out.Hits[1].Score || !out.Hits[0].DirectMatch {
		t.Fatalf("BM25 ranking: %+v %v", out, err)
	}
}
