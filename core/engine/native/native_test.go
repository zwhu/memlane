package native

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

type testEmbedder struct {
	info EmbeddingSpaceInfo
	call func([]string) ([][]float32, error)
}

func (e *testEmbedder) Info() EmbeddingSpaceInfo { return e.info }
func (e *testEmbedder) Embed(_ context.Context, text []string) ([][]float32, error) {
	if e.call != nil {
		return e.call(text)
	}
	result := make([][]float32, len(text))
	for i, value := range text {
		result[i] = make([]float32, e.info.Dims)
		result[i][0] = 1
		if strings.Contains(value, "vector tail") {
			result[i][1] = 10
		}
	}
	return result, nil
}
func embedded(model string, dims int) *testEmbedder {
	return &testEmbedder{info: EmbeddingSpaceInfo{Model: model, Provider: "test", Dims: dims, Egress: EmbeddingEgressLocal}}
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func expectError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
}
func openTest(t *testing.T, embedder Embedder) *Engine {
	t.Helper()
	e, err := Open(t.Context(), Config{StorePath: t.TempDir(), Location: time.UTC, Embedder: embedder})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	return e
}
func write(t *testing.T, e *Engine, fn func(*sql.Tx) error) {
	t.Helper()
	must(t, e.store.WithWriteTx(t.Context(), fn))
}
func read(t *testing.T, e *Engine, fn func(*sql.Tx) error) {
	t.Helper()
	must(t, e.store.WithReadTx(t.Context(), fn))
}
func execSQL(t *testing.T, e *Engine, query string, args ...any) {
	t.Helper()
	write(t, e, func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err })
}
func ingestDoc(t *testing.T, e *Engine, ds, body string, meta map[string]any) engine.IngestResult {
	t.Helper()
	out, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: engine.Scope{DatasetID: ds}, Kind: engine.IngestKindDocument, Content: body, SourceMeta: engine.SourceMeta{ExternalMetadata: meta}})
	must(t, err)
	if !out.OK || out.DocumentID == "" {
		t.Fatalf("bad ingest: %+v", out)
	}
	return out
}
func capture(t *testing.T, e *Engine, ds, user, session string, kind engine.IngestKind, body map[string]any) engine.IngestResult {
	t.Helper()
	out, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: engine.Scope{DatasetID: ds, UserID: user}, Kind: kind, Content: body, SourceMeta: engine.SourceMeta{SessionID: session}})
	must(t, err)
	return out
}
func search(t *testing.T, e *Engine, mode engine.SearchMode, query string, scopes []engine.Scope, filters engine.SearchFilters) engine.SearchResult {
	t.Helper()
	out, err := e.Search(t.Context(), engine.SearchRequest{Scopes: scopes, Query: query, Mode: mode, Filters: filters, Limit: 10})
	must(t, err)
	return out
}
func lexicalIDs(t *testing.T, e *Engine, ds, query string) []int64 {
	t.Helper()
	var ids []int64
	read(t, e, func(tx *sql.Tx) error {
		var err error
		ids, err = ftsCandidates(t.Context(), tx, CompileFTSQuery(query), makeRecallScope(engine.Scope{DatasetID: ds}, engine.SearchFilters{}, engine.SearchModeChunks), 30)
		return err
	})
	return ids
}

// Query FTS directly so a stale shadow row cannot disappear through a JOIN.
func rawFTSIDs(t *testing.T, e *Engine, query string) []int64 {
	t.Helper()
	var ids []int64
	read(t, e, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(t.Context(), "SELECT rowid FROM chunks_fts WHERE chunks_fts MATCH ? ORDER BY rowid", CompileFTSQuery(query).Match)
		if err != nil {
			return err
		}
		ids, err = collectRows(rows, func(rows *sql.Rows) (int64, error) {
			var id int64
			err := rows.Scan(&id)
			return id, err
		})
		return err
	})
	return ids
}

func nearest(t *testing.T, e *Engine, ds string, dims int) []int64 {
	t.Helper()
	var ids []int64
	read(t, e, func(tx *sql.Tx) error {
		v := make([]float32, dims)
		v[0] = 1
		var err error
		ids, err = knn(t.Context(), tx, ds, v, 20, "")
		return err
	})
	return ids
}

func TestStoreWALPermissionsAndClosed(t *testing.T) {
	e := openTest(t, nil)
	path := filepath.Join(e.path, NativeDBFilename)
	ingestDoc(t, e, "ds", "persisted", nil)
	must(t, e.store.VerifyExtensions(t.Context()))
	if e.store.Writer().Stats().MaxOpenConnections != 1 || e.store.Reader().Stats().MaxOpenConnections != 4 {
		t.Fatal("wrong pool sizing")
	}
	for _, db := range []*sql.DB{e.store.Writer(), e.store.Reader()} {
		var mode string
		var limit, foreign, busy, syncMode int
		must(t, db.QueryRow("PRAGMA journal_mode").Scan(&mode))
		must(t, db.QueryRow("PRAGMA journal_size_limit").Scan(&limit))
		must(t, db.QueryRow("PRAGMA foreign_keys").Scan(&foreign))
		must(t, db.QueryRow("PRAGMA busy_timeout").Scan(&busy))
		must(t, db.QueryRow("PRAGMA synchronous").Scan(&syncMode))
		if mode != "wal" || limit != 4194304 || foreign != 1 || busy != 5000 || syncMode != 1 {
			t.Fatalf("pragmas: %s %d %d %d %d", mode, limit, foreign, busy, syncMode)
		}
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		must(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s permissions=%v", suffix, info.Mode())
		}
		must(t, os.Chmod(path+suffix, 0644))
	}
	must(t, e.store.CheckpointPassive(t.Context()))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		must(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s permissions=%v", suffix, info.Mode())
		}
	}
	h, err := e.Health(t.Context())
	must(t, err)
	if !h.OK || h.Mode != "setup_ready" || h.VectorMode != "fts_fallback" || !h.Capabilities.FileSync || !h.Capabilities.ModelHandoff || !h.Capabilities.ToolGraph || !h.Capabilities.CodeSearch || !h.Capabilities.HybridRecall || !h.Capabilities.SessionContext || h.Capabilities.LanguageEgress ||
		!slices.Equal(h.Capabilities.SearchModes, []string{"chunks", "hybrid", "graph", "code"}) {
		t.Fatalf("health: %+v", h)
	}
	execSQL(t, e, `INSERT INTO model_handoffs(operation_id,status,model_digest,config_digest,started_at,is_current) VALUES('test','applied','digest','',?,1)`, nowText())
	h, err = e.Health(t.Context())
	must(t, err)
	if h.Mode != "ready" || h.ModelDigest != "digest" {
		t.Fatal(h)
	}
	if _, ok := engine.AsCodeIndexer(e); !ok {
		t.Fatal("code indexer unavailable")
	}
	if _, ok := engine.AsToolGraphPreviewer(e); !ok {
		t.Fatal("missing trace preview")
	}
	if _, ok := any(e).(engine.ToolGraphBatchEngine); !ok {
		t.Fatal("missing trace batch")
	}
	must(t, e.Close())
	must(t, e.Close())
	_, err = e.Health(t.Context())
	expectError(t, err, ErrEngineClosed)
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
}

func TestChunkRepoRevokesOldFTSAndAllVectors(t *testing.T) {
	e := openTest(t, embedded("a", 4))
	original := ingestDoc(t, e, "a", "originaltoken", nil)
	ingestDoc(t, e, "b", "otherdataset", nil)
	ids := lexicalIDs(t, e, "a", "originaltoken")
	if len(ids) != 1 || !slices.Equal(ids, nearest(t, e, "a", 4)) {
		t.Fatal(ids)
	}
	id := ids[0]
	if other := nearest(t, e, "b", 4); len(other) != 1 || other[0] == id {
		t.Fatal(other)
	}
	for _, statement := range []string{"DELETE FROM datasets WHERE id='a'", "DELETE FROM documents WHERE dataset_id='a'"} {
		err := e.store.WithWriteTx(t.Context(), func(tx *sql.Tx) error { _, err := tx.Exec(statement); return err })
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("expected restrict: %v", err)
		}
	}
	write(t, e, func(tx *sql.Tx) error {
		if _, err := ensureVecTable(t.Context(), tx, 8); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO chunks_vec_8(chunk_id,dataset_id,kind,embedding) VALUES(?,?,?,?)", id, "a", "direct", vectorBytes([]float32{1, 0, 0, 0, 0, 0, 0, 0})); err != nil {
			return err
		}
		return e.chunks.UpdateTx(t.Context(), tx, ChunkRecord{ID: id, DatasetID: "a", DocumentID: original.DocumentID, Kind: ChunkKindDirect, Text: "newtoken"})
	})
	if len(rawFTSIDs(t, e, "originaltoken")) != 0 || len(nearest(t, e, "a", 4)) != 0 || len(nearest(t, e, "a", 8)) != 0 || !slices.Equal(lexicalIDs(t, e, "a", "newtoken"), ids) {
		t.Fatal("update left stale index")
	}
	write(t, e, func(tx *sql.Tx) error { return e.chunks.DeleteByIDsTx(t.Context(), tx, "b", ids) })
	if len(lexicalIDs(t, e, "a", "newtoken")) != 1 {
		t.Fatal("cross-dataset delete")
	}
	write(t, e, func(tx *sql.Tx) error { return e.chunks.DeleteByIDsTx(t.Context(), tx, "a", ids) })
	if len(rawFTSIDs(t, e, "newtoken")) != 0 {
		t.Fatal("stale match")
	}
	pieces := SplitChunks("# One\ntext\n## Two\n```md\n# Not a heading\n```\n")
	if len(pieces) != 2 || pieces[1].HeadingPath != "One > Two" || pieces[1].ChunkIndex != 1 || !strings.Contains(pieces[1].Text, "# Not a heading") {
		t.Fatal(pieces)
	}
}

func TestEmbeddingSpaceSwitchAndRecall(t *testing.T) {
	embed := embedded("a", 4)
	e := openTest(t, embed)
	scope := engine.Scope{DatasetID: "ds", UserID: "owner"}
	qa := capture(t, e, "ds", "owner", "s", engine.IngestKindCaptureQA, map[string]any{"question": "ML023", "answer": "searchtoken"})
	ingestDoc(t, e, "ds", "vector tail", nil)
	ingestDoc(t, e, "other", "searchtoken", nil)
	scopes := []engine.Scope{scope}
	result := search(t, e, engine.SearchModeChunks, "searchtoken", scopes, engine.SearchFilters{})
	if len(result.Hits) != 2 {
		t.Fatalf("hybrid: %+v", result)
	}
	top, tail := result.Hits[0], result.Hits[1]
	if top.DocumentID != RawQADocPrefix+qa.EntryID || top.Score >= tail.Score || tail.Score >= 1 || math.IsNaN(top.Score) || math.IsNaN(tail.Score) ||
		top.Metadata["session_id"] != "s" || top.Metadata["source_session_id"] != "s" || top.Score != 1/(1+60*top.Metadata["native_rrf"].(float64)) {
		t.Fatalf("hybrid scores: %+v", result)
	}
	item, err := e.GetItem(t.Context(), scope, top.DocumentID)
	must(t, err)
	if item.Kind != "raw_doc" || !strings.Contains(item.Content, "ML023") {
		t.Fatal(item)
	}
	for _, step := range []struct {
		model string
		dims  int
	}{{"b", 4}, {"c", 8}} {
		previousDims := embed.info.Dims
		embed.info = embedded(step.model, step.dims).info
		// Stage the space directly so this test controls the manual batch boundaries.
		write(t, e, func(tx *sql.Tx) error {
			_, err := ensureSpaceTx(t.Context(), tx, "ds", embed.Info())
			return err
		})
		if len(nearest(t, e, "ds", previousDims)) != 0 || len(nearest(t, e, "other", 4)) != 1 {
			t.Fatal("stale partition or sibling loss")
		}
		fts := search(t, e, engine.SearchModeChunks, "searchtoken", scopes, engine.SearchFilters{})
		if len(fts.Hits) != 1 || fts.Hits[0].Metadata["native_rrf"] != 1.0/61 {
			t.Fatalf("building used vectors: %+v", fts)
		}
		calls := 0
		embed.call = func(_ []string) ([][]float32, error) {
			calls++
			if calls == 2 {
				var active, building sql.NullString
				var status string
				must(t, e.store.Reader().QueryRow("SELECT embed_active_space_id,embed_building_space_id,embed_backfill_state FROM datasets WHERE id='ds'").Scan(&active, &building, &status))
				if active.Valid || !building.Valid || status != "building" {
					t.Fatalf("promoted before full coverage: %v %v %s", active, building, status)
				}
			}
			v := make([]float32, step.dims)
			v[0] = 1
			return [][]float32{v}, nil
		}
		must(t, e.BackfillDatasetEmbeddings(t.Context(), "ds", 1))
		embed.call = nil
		if calls != 3 || len(nearest(t, e, "ds", step.dims)) != 3 {
			t.Fatalf("backfill batches: %d", calls)
		}
		health, err := e.Health(t.Context())
		must(t, err)
		if health.VectorMode != "vec_hybrid" {
			t.Fatal(health)
		}
	}
}

func TestFTSFiltersAndNoReadProvisioning(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "ds", UserID: "a"}
	qa := capture(t, e, "ds", "a", "s", engine.IngestKindCaptureQA, map[string]any{"question": "<USER_REQUEST>搜索原生 ML023 inbox_worker.go $name</USER_REQUEST>", "answer": "专用内容", "node_set": []string{"capture"}})
	capture(t, e, "ds", "b", "s", engine.IngestKindCaptureQA, map[string]any{"question": "onlyforeign"})
	ingestDoc(t, e, "ds", "searchtoken", map[string]any{"node_set": []string{"a"}})
	for _, query := range []string{"搜", "搜索", "如何在原生引擎中维护搜索以及其他功能", "ML023", "inbox_worker.go", "$name", `"ML023" OR NOT NEAR(-inbox*) title:$name`} {
		result := search(t, e, engine.SearchModeChunks, query, []engine.Scope{scope}, engine.SearchFilters{Kind: "qa", NodeSets: []string{"capture"}, SessionID: "s"})
		if len(result.Hits) != 1 || result.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID || result.GraphContext != nil {
			t.Fatalf("%q: %+v", query, result)
		}
	}
	for _, query := range []string{"", `- : * ( ) ^ " '$' \ / .`, "OR", "NOT", "NEAR", "onlyforeign"} {
		if result := search(t, e, engine.SearchModeChunks, query, []engine.Scope{scope}, engine.SearchFilters{}); len(result.Hits) != 0 {
			t.Fatalf("%q: %+v", query, result)
		}
	}
	allowed := search(t, e, engine.SearchModeHybrid, "搜索", []engine.Scope{scope}, engine.SearchFilters{IncludeSessionContext: true, SessionID: "s", Limit: 1})
	if len(allowed.Hits) != 1 || !strings.Contains(allowed.GraphContext.SessionGuidance, "专用内容") {
		t.Fatal(allowed)
	}
	denied := search(t, e, engine.SearchModeHybrid, "搜索", []engine.Scope{{DatasetID: "ds", UserID: "c"}}, engine.SearchFilters{IncludeSessionContext: true, SessionID: "s"})
	if len(denied.Hits) != 0 || denied.GraphContext.SessionGuidance != "" {
		t.Fatal(denied)
	}
	missing := engine.Scope{DatasetID: "unknown"}
	if result := search(t, e, "", "searchtoken", []engine.Scope{missing}, engine.SearchFilters{}); len(result.Hits) != 0 {
		t.Fatal(result)
	}
	_, err := e.GetItem(t.Context(), missing, "missing")
	expectError(t, err, engine.ErrDatasetNotProvisioned)
	_, err = e.ListItems(t.Context(), engine.ListRequest{Scope: missing})
	expectError(t, err, engine.ErrDatasetNotProvisioned)
	_, err = e.Graph(t.Context(), engine.GraphRequest{Scope: missing})
	expectError(t, err, engine.ErrDatasetNotProvisioned)
	expectError(t, e.DeleteItem(t.Context(), missing, "missing"), engine.ErrDatasetNotProvisioned)
	datasets, err := e.DiscoverDatasets(t.Context())
	must(t, err)
	if len(datasets) != 1 || datasets[0].ID != "ds" {
		t.Fatal(datasets)
	}
}

func TestFTSCandidatesExactFallbackAcrossDatasets(t *testing.T) {
	e := openTest(t, nil)
	const keyword = "ftsfallbacktoken"
	for i := range 70 {
		ingestDoc(t, e, "ds-busy", fmt.Sprintf("%s %02d", keyword, i), nil)
	}
	target := engine.Scope{DatasetID: "ds-target"}
	first := ingestDoc(t, e, target.DatasetID, keyword+" first target document", nil)
	second := ingestDoc(t, e, target.DatasetID, keyword+" second target document", nil)

	// A search limit of 10 gives the lexical stage a budget of 64 candidates.
	var busyCount int
	err := e.store.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM chunks
 WHERE dataset_id='ds-busy' AND id IN (
  SELECT rowid FROM chunks_fts WHERE chunks_fts MATCH ?
  ORDER BY bm25(chunks_fts,8,1,0,0), rowid LIMIT 64
 )`, CompileFTSQuery(keyword).Match).Scan(&busyCount)
	must(t, err)
	if busyCount != 64 {
		t.Fatalf("expected 64 busy dataset candidates before filtering, got %d", busyCount)
	}

	result := search(t, e, engine.SearchModeChunks, keyword, []engine.Scope{target}, engine.SearchFilters{})
	if len(result.Hits) != 2 {
		t.Fatalf("expected both target documents, got %+v", result.Hits)
	}
	want := map[string]bool{first.DocumentID: true, second.DocumentID: true}
	for _, hit := range result.Hits {
		if hit.DatasetID != target.DatasetID || !want[hit.DocumentID] {
			t.Fatalf("unexpected hit: %+v", hit)
		}
		delete(want, hit.DocumentID)
	}
}

func TestCatalogProfileActivityAndSessions(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	direct := ingestDoc(t, e, "ds", "direct", nil)
	memory := ingestDoc(t, e, "ds", "memory", map[string]any{"kind": "memory", "lesson_type": "state", "state_key": "configured", "first_source_date": "2026-12-01", "source_date_status": "confirmed", "source_qa_ids": []string{"qa-1"}})
	common := ingestDoc(t, e, "common", "common", map[string]any{"common_category": "preference"})
	execSQL(t, e, "INSERT INTO project_content_roots(root_id,dataset_id,canonical_path,updated_at) VALUES('root','ds','/fictional',?)", nowText())
	file := ingestDoc(t, e, "ds", "onlyfile searchtoken", map[string]any{"kind": "file", "root_id": "root", "source_path": "/fictional/readme.md", "source_mtime_ns": time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC).UnixNano()})
	profileScope := engine.Scope{DatasetID: ReservedProfileDatasetID}
	profileBody := "<!-- memlane-user-profile {\"source\":\"codex\",\"operation\":\"op\"} -->\n\n# Profile\r\n  Body \n"
	request := engine.IngestRequest{Scope: profileScope, Kind: engine.IngestKindDocument, Content: profileBody, IdempotencyKey: "op"}
	profile, err := e.Ingest(ctx, request)
	must(t, err)
	replay, err := e.Ingest(ctx, request)
	must(t, err)
	if !replay.Deduplicated || replay.DocumentID != profile.DocumentID {
		t.Fatal(replay)
	}
	request.Content = "changed"
	_, err = e.Ingest(ctx, request)
	expectError(t, err, engine.ErrConflict)
	item, err := e.GetItem(ctx, profileScope, profile.DocumentID)
	must(t, err)
	if item.Content != profileBody || item.ContentHash != fmt.Sprintf("%x", sha256.Sum256([]byte(profileBody))) || item.ContentHash != profile.ContentHash || item.RawDataLocation != "" {
		t.Fatal(item)
	}
	body, err := e.ReadLocalBody(ctx, engine.LocalBodyRef{DatasetID: profileScope.DatasetID, DocumentID: profile.DocumentID})
	must(t, err)
	if body != profileBody {
		t.Fatalf("read body: %q", body)
	}
	_, err = e.ReadLocalBody(ctx, engine.LocalBodyRef{DatasetID: "ds", DocumentID: file.DocumentID, Location: "/fictional/readme.md"})
	expectError(t, err, engine.ErrUnsupportedCapability)
	capture(t, e, "ds", "u", "s", engine.IngestKindCaptureQA, map[string]any{"question": "<USER_REQUEST>First label</USER_REQUEST><ADDITIONAL_METADATA>hidden</ADDITIONAL_METADATA>", "answer": "first", "qa_id": "qa-1", "agent_id": "codex"})
	capture(t, e, "ds", "u", "s", engine.IngestKindCaptureQA, map[string]any{"question": "second", "qa_id": "qa-2", "agent_id": "codex"})
	capture(t, e, "ds", "u", "s", engine.IngestKindCaptureTrace, map[string]any{"trace_id": "trace-1", "origin_function": "Read", "method_params": map[string]any{"path": "a"}})
	targets := []engine.CatalogDatasetTarget{{DatasetID: "ds"}, {DatasetID: "common"}, {DatasetID: profileScope.DatasetID}, {DatasetID: "missing"}}
	snap, err := e.SnapshotCatalog(ctx, targets, engine.CatalogSnapshotOptions{})
	must(t, err)
	docs := map[string]engine.CatalogSnapshotDoc{}
	for _, ds := range snap.Datasets {
		for _, doc := range ds.Docs {
			docs[doc.DocID] = doc
			if doc.RawDataLocation != "" || doc.SortTSDescKey >= 0 || doc.DayDescKey >= 0 {
				t.Fatal(doc)
			}
		}
	}
	if snap.Datasets[3].Exists || len(docs) != 5 || docs[memory.DocumentID].Provenance == nil || !slices.Equal(docs[memory.DocumentID].Provenance.SourceQAIDs, []string{"qa-1"}) ||
		docs[common.DocumentID].CommonCategory != "preference" || docs[file.DocumentID].Kind != "raw_doc" || docs[file.DocumentID].DayDescKey != -20261201 ||
		docs[file.DocumentID].SourceUpdatedAt == "" || docs[direct.DocumentID].Kind != "knowledge" || !docs[direct.DocumentID].IsKnowledge || docs[profile.DocumentID].Kind != "raw_doc" {
		t.Fatalf("%+v", snap)
	}
	sessions := snap.Datasets[0].Sessions
	if len(sessions) != 1 || sessions[0].AgentID != "codex" || sessions[0].UserID != "u" || sessions[0].SessionID != "s" || !sessions[0].IsTopLevel || sessions[0].LastActivityAt < sessions[0].StartedAt || sessions[0].SortTSDescKey >= 0 {
		t.Fatal(sessions)
	}
	results := search(t, e, engine.SearchModeCode, "searchtoken", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
	if len(results.Hits) != 1 || results.Hits[0].DocumentID != file.DocumentID || results.GraphContext.DegradedToChunks {
		t.Fatal(results)
	}
	scoped := engine.SessionRef{DatasetID: "ds", UserID: "u", SessionID: "s"}
	unscoped := scoped
	unscoped.DatasetID = ""
	info, err := e.HydrateSessionsFromCache(ctx, []engine.SessionRef{scoped, unscoped})
	must(t, err)
	if len(info) != 2 || info[scoped] != info[unscoped] || info[scoped] != (engine.SessionCacheInfo{Label: "First label", MsgCount: 2, ToolCalls: 1}) {
		t.Fatal(info)
	}
	capture(t, e, "other", "u", "s", engine.IngestKindCaptureQA, map[string]any{"question": "overlap"})
	_, err = e.HydrateSessionsFromCache(ctx, []engine.SessionRef{unscoped})
	expectError(t, err, engine.ErrConflict)
	_, err = e.ReadSessionHistory(ctx, engine.SessionHistoryRequest{UserID: "u", SessionID: "s"})
	expectError(t, err, engine.ErrConflict)
	history, err := e.ReadSessionHistory(ctx, engine.SessionHistoryRequest{DatasetID: "ds", UserID: "u", SessionID: "s", QAOffset: 1, Limit: 1})
	must(t, err)
	if len(history.QAs) != 1 || history.QAs[0].ID != "qa-2" || len(history.Traces) != 1 || history.Traces[0].ID != "trace-1" || string(history.Traces[0].Params) != `{"path":"a"}` {
		t.Fatal(history)
	}
	history, err = e.ReadSessionHistory(ctx, engine.SessionHistoryRequest{DatasetID: "ds", UserID: "u", SessionID: "s", QAOffset: 100, TraceOffset: 100})
	must(t, err)
	if history.QAs == nil || history.Traces == nil || len(history.QAs)+len(history.Traces) != 0 {
		t.Fatal(history)
	}
	var visited []string
	cursor := ""
	for i := 0; i < 3; i++ {
		page, err := e.ListItems(ctx, engine.ListRequest{Scope: engine.Scope{DatasetID: "ds"}, Limit: 1, Cursor: cursor})
		must(t, err)
		if len(page.Items) != 1 || page.HasMore != (i < 2) || (page.NextCursor != "") != (i < 2) {
			t.Fatal(page)
		}
		visited = append(visited, page.Items[0].ID)
		cursor = page.NextCursor
	}
	if len(uniqueStrings(visited)) != 3 {
		t.Fatal(visited)
	}
	datasets, err := e.DiscoverDatasets(ctx)
	must(t, err)
	if len(datasets) != 4 || !datasets[0].Protected || !datasets[2].Protected {
		t.Fatal(datasets)
	}
	execSQL(t, e, `INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,started_at) VALUES('attempt','ds','sessions','d','[]','engine_started',?)`, nowText())
	execSQL(t, e, `INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at) VALUES('scan','ds','root',1,'completed',?)`, nowText())
	runs, err := e.ListPipelineRuns(ctx, engine.PipelineRunsQuery{AllowedDatasetIDs: []string{"ds"}})
	must(t, err)
	if len(runs) != 2 || runs[0].ID != "scan" || runs[1].ID != "attempt" {
		t.Fatal(runs)
	}
	execSQL(t, e, "UPDATE documents SET metadata_json='broken json' WHERE dataset_id='ds'")
	if _, err := e.SnapshotCatalog(ctx, targets, engine.CatalogSnapshotOptions{}); err == nil {
		t.Fatal("catalog swallowed broken document")
	}
	snap, err = e.SnapshotCatalog(ctx, targets, engine.CatalogSnapshotOptions{SessionsOnly: true})
	must(t, err)
	if len(snap.Datasets[0].Docs) != 0 || len(snap.Datasets[0].Sessions) != 1 {
		t.Fatal(snap)
	}
	execSQL(t, e, "ALTER TABLE raw_entries RENAME TO broken_raw")
	if _, err := e.SnapshotCatalog(ctx, targets, engine.CatalogSnapshotOptions{SessionsOnly: true}); err == nil {
		t.Fatal("catalog swallowed SQLite error")
	}
}

func TestSessionEraseDocumentDeleteAndPurge(t *testing.T) {
	e := openTest(t, embedded("a", 4))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "ds"}
	qa := capture(t, e, "ds", "u", "s", engine.IngestKindCaptureQA, map[string]any{"question": "erasethis"})
	capture(t, e, "ds", "u", "s", engine.IngestKindCaptureTrace, map[string]any{"trace_id": "trace"})
	mem := ingestDoc(t, e, "ds", "preservememory", map[string]any{"kind": "memory", "node_set": []string{"architecture"}})
	doomed := ingestDoc(t, e, "ds", "doomedtext", nil)
	others := ingestDoc(t, e, "neighbor", "unrelated", nil)
	rawIDs := lexicalIDs(t, e, "ds", "erasethis")
	doomedID := lexicalIDs(t, e, "ds", "doomedtext")[0]
	err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM raw_entries WHERE id=?", qa.EntryID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected restrict: %v", err)
	}
	entities := []EntityInput{{Name: "Store", Type: "Module", Aliases: []string{"vault"}}, {Name: "Index", Type: "Component"}, {Name: "Orphan", Type: "Component"}}
	shared := EdgeInput{Source: 0, Target: 1, Relationship: "manages", FactText: "store manages index"}
	lonely := EdgeInput{Source: 0, Target: 2, Relationship: "links", FactText: "orphan edge"}
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, "ds", mem.DocumentID, mem.ContentHash, entities[:2], []EdgeInput{shared})
	})
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, "ds", doomed.DocumentID, doomed.ContentHash, entities, []EdgeInput{shared, lonely})
	})
	graph := search(t, e, engine.SearchModeGraph, "vault", []engine.Scope{scope}, engine.SearchFilters{})
	if len(graph.Hits) != 2 || len(graph.GraphContext.Facts) != 2 || len(graph.GraphContext.Entities) != 1 {
		t.Fatal(graph)
	}
	filtered := search(t, e, engine.SearchModeGraph, "vault", []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"different"}})
	if len(filtered.Hits)+len(filtered.GraphContext.Facts)+len(filtered.GraphContext.Entities) != 0 {
		t.Fatal(filtered)
	}

	hybrid := search(t, e, engine.SearchModeHybrid, "vault", []engine.Scope{{DatasetID: "neighbor"}}, engine.SearchFilters{})
	if len(hybrid.GraphContext.Entities) != 0 || len(hybrid.GraphContext.Facts) != 0 {
		t.Fatal(hybrid)
	}
	execSQL(t, e, `INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,started_at) VALUES('attempt','ds','sessions','d',?,'engine_started',?)`, jsonList([]string{qa.EntryID}), nowText())
	expectError(t, e.DeleteSessionCache(ctx, scope, "s"), engine.ErrConflict)
	if !slices.Equal(lexicalIDs(t, e, "ds", "erasethis"), rawIDs) || !slices.Contains(nearest(t, e, "ds", 4), rawIDs[0]) {
		t.Fatal("conflict partially removed session")
	}
	execSQL(t, e, "UPDATE extract_attempts SET phase='committed' WHERE attempt_id='attempt'")
	must(t, e.DeleteSessionCache(ctx, scope, "s"))
	remainingVectors := nearest(t, e, "ds", 4)
	memIDs := lexicalIDs(t, e, "ds", "preservememory")
	if slices.ContainsFunc(rawIDs, func(id int64) bool { return slices.Contains(remainingVectors, id) }) || len(rawFTSIDs(t, e, "erasethis")) != 0 || len(memIDs) != 1 || !slices.Contains(remainingVectors, memIDs[0]) {
		t.Fatal("session erase left stale hits or removed memory")
	}
	execSQL(t, e, `UPDATE edges SET superseded_by=(SELECT id FROM edges WHERE rel='links') WHERE rel='manages'`)
	execSQL(t, e, `UPDATE documents SET superseded_by_doc=? WHERE id=?`, mem.DocumentID, doomed.DocumentID)
	must(t, e.DeleteItem(ctx, scope, doomed.DocumentID))
	if slices.Contains(nearest(t, e, "ds", 4), doomedID) || len(rawFTSIDs(t, e, "doomedtext")) != 0 {
		t.Fatal("delete left stale hits")
	}
	var lifecycle, revoked string
	var superseded sql.NullString
	must(t, e.store.Reader().QueryRow("SELECT lifecycle_state,index_revoked_at,superseded_by_doc FROM documents WHERE id=?", doomed.DocumentID).Scan(&lifecycle, &revoked, &superseded))
	if lifecycle != "deleted" || revoked == "" || superseded.Valid {
		t.Fatalf("doc state: %s %s %v", lifecycle, revoked, superseded)
	}
	var retained, rel string
	must(t, e.store.Reader().QueryRow(`SELECT s.document_id,g.rel,g.superseded_by FROM edge_sources s JOIN edges g ON s.edge_id=g.id WHERE s.dataset_id='ds'`).Scan(&retained, &rel, &superseded))
	if retained != mem.DocumentID || rel != "manages" || superseded.Valid {
		t.Fatal(retained, rel, superseded)
	}
	var count int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM entities WHERE name='Orphan'").Scan(&count))
	if count != 0 {
		t.Fatal("orphan entity survived")
	}
	// A scope may be removed by governance and later reattached without
	// changing the engine; repeating read with the same ID recovers the document.
	snapshot, err := e.SnapshotCatalog(ctx, []engine.CatalogDatasetTarget{{DatasetID: "ds"}}, engine.CatalogSnapshotOptions{})
	must(t, err)
	if len(snapshot.Datasets[0].Docs) != 1 || snapshot.Datasets[0].Docs[0].DocID != mem.DocumentID {
		t.Fatal(snapshot)
	}
	must(t, e.PurgeDataset(ctx, "ds"))
	if len(nearest(t, e, "ds", 4)) != 0 || len(rawFTSIDs(t, e, "preservememory")) != 0 || len(nearest(t, e, "neighbor", 4)) != 1 {
		t.Fatal("purge left stale or removed sibling vectors")
	}
	_, err = e.GetItem(ctx, scope, mem.DocumentID)
	expectError(t, err, engine.ErrDatasetNotProvisioned)
	_, err = e.GetItem(ctx, engine.Scope{DatasetID: "neighbor"}, others.DocumentID)
	must(t, err)
	err = e.store.Reader().QueryRow("SELECT document_id FROM edge_sources WHERE dataset_id='ds'").Scan(&retained)
	expectError(t, err, sql.ErrNoRows)
}

func TestGraphPayloadClosureUnderTruncation(t *testing.T) {
	e := openTest(t, nil)
	doc := ingestDoc(t, e, "ds", "Graph document", map[string]any{"node_set": []string{"architecture"}})
	ctx := t.Context()
	entities := make([]EntityInput, 270)
	edges := make([]EdgeInput, 0, 269)
	for i := range entities {
		entities[i] = EntityInput{Name: fmt.Sprintf("Node-%03d", i), Type: "Module"}
		if i > 0 {
			edges = append(edges, EdgeInput{Source: 0, Target: i, Relationship: "uses", FactText: "fact", SourceDate: "2026-12-01"})
		}
	}
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, "ds", doc.DocumentID, doc.ContentHash, entities, edges)
	})
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds"}})
	must(t, err)
	if !graph.OK || len(graph.Nodes) != 251 || len(graph.Edges) != 498 || graph.ColorMaps["node_set"]["architecture"] == "" {
		t.Fatalf("graph sizes %d %d %v", len(graph.Nodes), len(graph.Edges), graph.ColorMaps)
	}
	encoded, err := json.Marshal(graph)
	must(t, err)
	if len(encoded) > 2<<20 {
		t.Fatalf("oversized %d", len(encoded))
	}
	nodes := map[string]bool{}
	for _, node := range graph.Nodes {
		nodes[node.ID] = true
		stage := node.Properties["stage"]
		sets := node.Properties["belongs_to_set"].([]string)
		if len(sets) == 0 || !slices.Equal(sets, node.Properties["node_sets"].([]string)) {
			t.Fatal(node)
		}
		if stage == "document" && (!strings.HasPrefix(node.ID, "doc:") || node.Type != "Document" || node.Properties["kind"] != "knowledge") {
			t.Fatal(node)
		}
		if stage == "entity" && (!strings.HasPrefix(node.ID, "ent:") || node.Properties["entity_type"] != "Module") {
			t.Fatal(node)
		}
	}
	for _, edge := range graph.Edges {
		if !nodes[edge.Source] || !nodes[edge.Target] || edge.Label != edge.Relationship {
			t.Fatal(edge)
		}
		switch edge.Properties["edge_class"] {
		case "semantic":
			if !strings.HasPrefix(edge.ID, "edge:") || edge.Properties["source_date"] != "2026-12-01" || !slices.Equal(edge.Properties["document_ids"].([]string), []string{doc.DocumentID}) {
				t.Fatal(edge)
			}
		case "provenance":
			if !strings.HasPrefix(edge.ID, "src:") || edge.Label != "sourced_from" || edge.Properties["document_id"] != doc.DocumentID {
				t.Fatal(edge)
			}
		default:
			t.Fatal(edge)
		}
	}

	execSQL(t, e, "UPDATE edges SET fact_text=?", strings.Repeat("extended fact ", 1100))
	pruned, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds"}})
	must(t, err)
	encoded, err = json.Marshal(pruned)
	must(t, err)
	if len(encoded) > 2<<20 || len(pruned.Edges) == 0 || len(pruned.Edges) >= len(graph.Edges) {
		t.Fatalf("byte pruning: %d bytes, %d edges", len(encoded), len(pruned.Edges))
	}
	nodes = map[string]bool{}
	for _, node := range pruned.Nodes {
		nodes[node.ID] = true
	}
	for _, edge := range pruned.Edges {
		if !nodes[edge.Source] || !nodes[edge.Target] {
			t.Fatal(edge.ID)
		}
	}
}

func TestMultiScopeFilteredVectorCandidates(t *testing.T) {
	e := openTest(t, embedded("a", 4))
	excluded := ingestDoc(t, e, "one", "target", map[string]any{"node_set": []string{"other"}})
	included := ingestDoc(t, e, "one", "vector tail", map[string]any{"node_set": []string{"selected"}})
	lexical := ingestDoc(t, e, "two", "target", map[string]any{"node_set": []string{"selected"}})
	ingestDoc(t, e, "unauthorized", "target", map[string]any{"node_set": []string{"selected"}})
	scopes := []engine.Scope{{DatasetID: "one"}, {DatasetID: "two"}, {DatasetID: "one"}}
	result := search(t, e, engine.SearchModeChunks, "target", scopes, engine.SearchFilters{NodeSets: []string{"selected"}})
	if len(result.Hits) != 2 || result.Hits[0].DocumentID != lexical.DocumentID || result.Hits[1].DocumentID != included.DocumentID || result.Hits[1].DocumentID == excluded.DocumentID {
		t.Fatalf("scoped hybrid filtering: %+v", result)
	}
	result = search(t, e, engine.SearchModeChunks, "target", scopes, engine.SearchFilters{NodeSets: []string{"selected"}, Limit: 1})
	if len(result.Hits) != 1 || result.Hits[0].DocumentID != lexical.DocumentID {
		t.Fatal(result)
	}
}

func TestCompileFTSQueryAvoidsUnigramFanoutAndFallsBack(t *testing.T) {
	const query = "inbox_worker.go 提炼失败重试 redelivery"
	compiled := CompileFTSQuery(query)
	for _, term := range []string{"提", "失", "重"} {
		clause := "fts_tokens:" + ftsLiteral(term)
		if strings.Contains(compiled.Match, clause) || slices.Contains(compiled.Terms, term) ||
			!strings.Contains(compiled.FallbackMatch, clause) || !slices.Contains(compiled.FallbackTerms, term) {
			t.Fatalf("unexpected clause placement for %q: %+v", term, compiled)
		}
	}
	single := CompileFTSQuery("搜")
	if single.Match != `fts_tokens:"搜"` || single.FallbackMatch != "" {
		t.Fatalf("single Hanzi query: %+v", single)
	}

	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "ds"}
	doc := ingestDoc(t, e, scope.DatasetID, "提", nil)
	if ids := rawFTSIDs(t, e, query); len(ids) != 0 {
		t.Fatalf("expected zero primary matches, got %v", ids)
	}
	result := search(t, e, engine.SearchModeChunks, query, []engine.Scope{scope}, engine.SearchFilters{})
	if len(result.Hits) != 1 || result.Hits[0].DocumentID != doc.DocumentID {
		t.Fatalf("unigram fallback: %+v", result.Hits)
	}
}

func TestKNNCandidatesOversampleAndExactFallback(t *testing.T) {
	t.Run("unfiltered with and without stale vector", func(t *testing.T) {
		e := openTest(t, embedded("a", 4))
		scope := engine.Scope{DatasetID: "ds"}
		closest := ingestDoc(t, e, scope.DatasetID, "closest", nil)
		next := ingestDoc(t, e, scope.DatasetID, "vector tail", nil)
		filter := makeRecallScope(scope, engine.SearchFilters{}, engine.SearchModeChunks)
		checkNearest := func(want string) {
			t.Helper()
			read(t, e, func(tx *sql.Tx) error {
				ids, err := knnCandidates(t.Context(), tx, scope, []float32{1, 0, 0, 0}, 1, filter)
				if err != nil {
					return err
				}
				if len(ids) != 1 {
					t.Fatalf("expected one neighbor, got %v", ids)
				}
				var doc string
				if err := tx.QueryRowContext(t.Context(), "SELECT document_id FROM chunks WHERE id=?", ids[0]).Scan(&doc); err != nil {
					return err
				}
				if doc != want {
					t.Fatalf("nearest document = %s, want %s", doc, want)
				}
				return nil
			})
		}
		checkNearest(closest.DocumentID)
		// Bypass the normal atomic vector revocation to simulate stale storage.
		execSQL(t, e, "UPDATE documents SET lifecycle_state='deleted' WHERE id=?", closest.DocumentID)
		checkNearest(next.DocumentID)
	})

	t.Run("selective node sets beyond the oversampling window", func(t *testing.T) {
		e := openTest(t, embedded("a", 4))
		scope := engine.Scope{DatasetID: "ds"}
		other := map[string]any{"node_set": []string{"other"}}
		for i := range 257 {
			ingestDoc(t, e, scope.DatasetID, fmt.Sprintf("distractor %d", i), other)
		}
		target := map[string]any{"node_set": []string{"target"}}
		first := ingestDoc(t, e, scope.DatasetID, "vector tail first", target)
		second := ingestDoc(t, e, scope.DatasetID, "vector tail second", target)
		result := search(t, e, engine.SearchModeChunks, "needle", []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"target"}})
		if len(result.Hits) != 2 {
			t.Fatalf("exact fallback returned %d hits, want 2", len(result.Hits))
		}
		got := []string{result.Hits[0].DocumentID, result.Hits[1].DocumentID}
		want := []string{first.DocumentID, second.DocumentID}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("exact fallback returned %v, want %v", got, want)
		}
	})
}

func TestEdgeIndexesAndGraphPreservedOnV2Reopen(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir()
	e, err := Open(ctx, Config{StorePath: path})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	scope := engine.Scope{DatasetID: "ds"}
	included := ingestDoc(t, e, scope.DatasetID, "selected source", map[string]any{"node_set": []string{"selected"}})
	excluded := ingestDoc(t, e, scope.DatasetID, "other source", nil)
	old := addConflictEdge(t, e, scope.DatasetID, excluded, "Worker", "Queue", "Old fact")
	current := addConflictEdge(t, e, scope.DatasetID, included, "Worker", "Queue", "Current fact")
	execSQL(t, e, "UPDATE edges SET superseded_by=? WHERE id=?", current, old)
	addConflictEdge(t, e, scope.DatasetID, excluded, "Worker", "Archive", "Archive fact")
	filter := makeRecallScope(scope, engine.SearchFilters{NodeSets: []string{"selected"}}, engine.SearchModeGraph)

	query := func(e *Engine, filter *recallScope) (engine.GraphSearchContext, []string) {
		t.Helper()
		var out engine.GraphSearchContext
		var docs []string
		read(t, e, func(tx *sql.Tx) error {
			seeds, err := aliasSeeds(ctx, tx, scope.DatasetID, "Worker Queue Archive", CompileFTSQuery("Worker Queue Archive"))
			if err != nil {
				return err
			}
			docs, err = graphSearch(ctx, tx, scope.DatasetID, seeds, &out, filter)
			return err
		})
		return out, docs
	}
	before, docs := query(e, nil)
	if len(before.Entities) != 3 || len(before.Facts) != 2 || len(before.Conflicts) != 1 ||
		before.Conflicts[0].Text != "Old fact" || len(docs) != 2 ||
		!slices.Contains(docs, included.DocumentID) || !slices.Contains(docs, excluded.DocumentID) {
		t.Fatalf("unexpected graph: %+v, supporting docs %v", before, docs)
	}
	beforeFiltered, filteredDocs := query(e, &filter)
	if len(beforeFiltered.Entities) != 2 || len(beforeFiltered.Facts) != 1 ||
		beforeFiltered.Facts[0].Text != "Current fact" || len(beforeFiltered.Conflicts) != 0 ||
		!slices.Equal(filteredDocs, []string{included.DocumentID}) {
		t.Fatalf("unexpected filtered graph: %+v, supporting docs %v", beforeFiltered, filteredDocs)
	}

	var schemaVersion int
	must(t, e.store.Reader().QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion))
	must(t, e.Close())
	reopened, err := Open(ctx, Config{StorePath: path})
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })

	var reopenedVersion int
	must(t, reopened.store.Reader().QueryRowContext(ctx, "PRAGMA schema_version").Scan(&reopenedVersion))
	if reopenedVersion != schemaVersion {
		t.Fatalf("schema was rewritten on v2 reopen: %d -> %d", schemaVersion, reopenedVersion)
	}
	var count int
	must(t, reopened.store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
 WHERE type='index' AND tbl_name='edges' AND name IN ('idx_edges_src','idx_edges_dst')`).Scan(&count))
	if count != 2 {
		t.Fatalf("reopened store has %d of 2 edge indexes", count)
	}
	after, afterDocs := query(reopened, nil)
	if !reflect.DeepEqual(before, after) || !slices.Equal(docs, afterDocs) {
		t.Fatalf("graph changed across reopen: before %+v %v, after %+v %v", before, docs, after, afterDocs)
	}
	after, afterDocs = query(reopened, &filter)
	if !reflect.DeepEqual(beforeFiltered, after) || !slices.Equal(filteredDocs, afterDocs) {
		t.Fatalf("filtered graph changed across reopen: before %+v %v, after %+v %v", beforeFiltered, filteredDocs, after, afterDocs)
	}
}

func TestGetItemPrefersLiteralRawQAKnowledgeDocument(t *testing.T) {
	e := openTest(t, nil)
	ds, err := e.EnsureDataset(t.Context(), "rawqa collision")
	must(t, err)
	const body = "Literal knowledge document body."
	execSQL(t, e, `INSERT INTO documents (id,dataset_id,kind,content,content_hash,created_at,updated_at)
		VALUES ('rawqa:literal',?,'memory',?,'doc-hash','2026-12-01','2026-12-01')`, ds.ID, body)
	execSQL(t, e, `INSERT INTO raw_entries (id,dataset_id,kind,session_id,user_id,idempotency_key,content_hash,payload_json,created_at)
		VALUES ('literal',?,'qa','session','user','literal','raw-hash','{"question":"Archive turn question","answer":"Archive turn answer"}','2026-12-01')`, ds.ID)
	raw := capture(t, e, ds.ID, "user", "session", engine.IngestKindCaptureQA, map[string]any{
		"question": "Unshadowed raw question", "answer": "Unshadowed raw answer",
	})

	scope := engine.Scope{DatasetID: ds.ID}
	item, err := e.GetItem(t.Context(), scope, "rawqa:literal")
	must(t, err)
	if item.Content != body || item.Kind == "raw_doc" {
		t.Fatalf("literal knowledge document was shadowed: %+v", item)
	}
	item, err = e.GetItem(t.Context(), scope, RawQADocPrefix+raw.EntryID)
	must(t, err)
	if item.Kind != "raw_doc" || !strings.Contains(item.Content, "Unshadowed raw answer") {
		t.Fatalf("unshadowed raw QA did not resolve: %+v", item)
	}
}
