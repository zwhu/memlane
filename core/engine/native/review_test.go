package native

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func TestRawJSONDocumentIngest(t *testing.T) {
	e := openTest(t, nil)
	req := engine.IngestRequest{Scope: engine.Scope{DatasetID: ReservedProfileDatasetID}, Kind: engine.IngestKindDocument}
	for _, body := range []string{"hello profile", "  <!-- profile -->\nhello profile\n "} {
		raw, err := json.Marshal(body)
		must(t, err)
		req.Content = json.RawMessage(raw)
		out, err := e.Ingest(t.Context(), req)
		must(t, err)
		item, err := e.GetItem(t.Context(), req.Scope, out.DocumentID)
		must(t, err)
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		if out.ContentHash != hash || item.ContentHash != hash || item.Content != body {
			t.Fatalf("result=%+v item=%+v", out, item)
		}
	}
	for _, raw := range []string{`{"k":1}`, "null", "123", "[]", `"hello" false`} {
		req.Content = json.RawMessage(raw)
		_, err := e.Ingest(t.Context(), req)
		expectError(t, err, engine.ErrInvalidArgument)
	}
}

func TestAutomaticBackfill(t *testing.T) {
	for _, mode := range []string{"missing state", "persisted building", "ensure", "switch"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{StorePath: t.TempDir()}
			if mode == "switch" {
				cfg.Embedder = embedded("old", 4)
			}
			e, err := Open(t.Context(), cfg)
			must(t, err)
			t.Cleanup(func() { must(t, e.Close()) })
			doc := ingestDoc(t, e, "ds", "original", nil)
			embed := embedded("new", 4)
			if mode == "persisted building" {
				must(t, e.EnsureDatasetSpace(t.Context(), "ds", embed.Info()))
			}
			if mode == "ensure" {
				// Keep the startup recovery independent of the public trigger.
				execSQL(t, e, `INSERT INTO dataset_embedding_state(dataset_id,backfill_state,updated_at) VALUES('ds','failed','')`)
			}
			must(t, e.Close())

			cfg.Embedder = embed
			reopened, err := Open(t.Context(), cfg)
			must(t, err)
			t.Cleanup(func() { must(t, reopened.Close()) })
			switch mode {
			case "ensure":
				must(t, reopened.EnsureDatasetSpace(t.Context(), "ds", embed.Info()))
			case "switch":
				must(t, reopened.SwitchDatasetEmbeddingSpace(t.Context(), "ds", embed.Info()))
			}
			waitBackfillState(t, reopened, "ready")
			var total, covered int
			must(t, reopened.store.Reader().QueryRow(`SELECT count(*),count(ce.chunk_id)
 FROM chunks c JOIN dataset_embedding_state s ON s.dataset_id=c.dataset_id
 LEFT JOIN chunk_embeddings ce ON ce.space_id=s.active_space_id AND ce.chunk_id=c.id AND ce.content_hash=c.content_hash
 WHERE c.dataset_id='ds' AND s.active_space_id IS NOT NULL AND s.building_space_id IS NULL`).Scan(&total, &covered))
			if total != 1 || covered != total {
				t.Fatalf("coverage %d/%d", covered, total)
			}
			result := search(t, reopened, engine.SearchModeHybrid, "vectoronlyquery", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
			if len(result.Hits) != 1 || result.Hits[0].DocumentID != doc.DocumentID {
				t.Fatalf("vector recall: %+v", result)
			}
			must(t, reopened.Close())
		})
	}
}

func TestRestartReconcilesReadySpaceMismatch(t *testing.T) {
	for _, reportedDims := range []int{8, 0} {
		t.Run(fmt.Sprintf("reported_dims=%d", reportedDims), func(t *testing.T) {
			cfg := Config{StorePath: t.TempDir(), Embedder: embedded("a", 4)}
			e := openBackfillTest(t, cfg)
			docs := []string{
				ingestDoc(t, e, "ds", "first original", nil).DocumentID,
				ingestDoc(t, e, "ds", "second original", nil).DocumentID,
			}
			waitBackfillState(t, e, "ready")
			assertBackfillHybridHits(t, e, docs)
			must(t, e.Close())

			modelB := embedded("b", 8)
			configured := embedded("b", reportedDims)
			configured.call = func(texts []string) ([][]float32, error) {
				return modelB.Embed(t.Context(), texts)
			}
			cfg.Embedder = configured
			e = openBackfillTest(t, cfg)
			// The old space can still be ready while dimensions are being discovered.
			deadline := time.Now().Add(5 * time.Second)
			for {
				var model sql.NullString
				var dims sql.NullInt64
				var covered int
				must(t, e.store.Reader().QueryRow(`SELECT b.model,b.dims,count(ce.chunk_id)
 FROM dataset_embedding_state s LEFT JOIN embedding_spaces b ON b.id=s.active_space_id
 LEFT JOIN chunks c ON c.dataset_id=s.dataset_id
 LEFT JOIN chunk_embeddings ce ON ce.space_id=b.id AND ce.chunk_id=c.id AND ce.content_hash=c.content_hash
 WHERE s.dataset_id='ds' AND s.backfill_state='ready' AND s.building_space_id IS NULL`).Scan(&model, &dims, &covered))
				if model.String == "b" && dims.Int64 == 8 && covered == len(docs) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("active model=%v dims=%v covered=%d", model, dims, covered)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if old := nearest(t, e, "ds", 4); len(old) != 0 {
				t.Fatalf("old vectors remain: %v", old)
			}
			assertBackfillHybridHits(t, e, docs)
		})
	}
}

func TestDegradedFTSResumeReusesChunksAndRejectsMismatch(t *testing.T) {
	modelA, modelB := embedded("a", 4), embedded("b", 8)
	cfg := Config{StorePath: t.TempDir(), Embedder: modelA}
	e := openBackfillTest(t, cfg)
	first := ingestDoc(t, e, "ds", "first original", nil)
	second := ingestDoc(t, e, "ds", "second original", nil)
	firstID := lexicalIDs(t, e, "ds", "first")[0]

	// Stage the space directly so the manual backfill controls the batch boundaries.
	var target datasetSpace
	write(t, e, func(tx *sql.Tx) error {
		var err error
		target, err = ensureSpaceTx(t.Context(), tx, "ds", modelB.Info())
		return err
	})
	failing := embedded("b", 8)
	failing.call = func(texts []string) ([][]float32, error) {
		if slices.Equal(texts, []string{"first original"}) {
			return modelB.Embed(t.Context(), texts)
		}
		return nil, ErrEmbedderUnavailable
	}
	e.embedder = failing
	expectError(t, e.BackfillDatasetEmbeddings(t.Context(), "ds", 1), ErrEmbedderUnavailable)

	assertPartialSpace := func(e *Engine) {
		t.Helper()
		var state, space, hash string
		must(t, e.store.Reader().QueryRow(`SELECT s.backfill_state,s.building_space_id,ce.content_hash
 FROM dataset_embedding_state s JOIN chunk_embeddings ce ON ce.space_id=s.building_space_id
 WHERE s.dataset_id='ds' AND s.active_space_id IS NULL AND ce.chunk_id=?`, firstID).Scan(&state, &space, &hash))
		if state != "degraded_fts" || space != target.Info.ID || hash != first.ContentHash ||
			!slices.Equal(nearest(t, e, "ds", 8), []int64{firstID}) {
			t.Fatalf("partial target state=%q space=%q hash=%q", state, space, hash)
		}
	}
	assertPartialSpace(e)
	must(t, e.Close())

	e = openBackfillTest(t, cfg)
	expectError(t, e.BackfillDatasetEmbeddings(t.Context(), "ds", 1), engine.ErrConflict)
	assertPartialSpace(e)
	must(t, e.Close())

	var callsMu sync.Mutex
	var calls []string
	recording := embedded("b", 8)
	recording.call = func(texts []string) ([][]float32, error) {
		callsMu.Lock()
		calls = append(calls, texts...)
		callsMu.Unlock()
		return modelB.Embed(t.Context(), texts)
	}
	cfg.Embedder = recording
	e = openBackfillTest(t, cfg)
	waitBackfillState(t, e, "ready")
	callsMu.Lock()
	embeddedTexts := slices.Clone(calls)
	callsMu.Unlock()
	if !slices.Equal(embeddedTexts, []string{"second original"}) {
		t.Fatalf("resume embedded %q", embeddedTexts)
	}
	var active, lastError string
	var building sql.NullString
	must(t, e.store.Reader().QueryRow(`SELECT active_space_id,building_space_id,last_error
 FROM dataset_embedding_state WHERE dataset_id='ds'`).Scan(&active, &building, &lastError))
	if active != target.Info.ID || building.Valid || lastError != "" {
		t.Fatalf("promoted target active=%q building=%v last_error=%q", active, building, lastError)
	}
	assertBackfillHybridHits(t, e, []string{first.DocumentID, second.DocumentID})
}

func openBackfillTest(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := Open(t.Context(), cfg)
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	return e
}

func assertBackfillHybridHits(t *testing.T, e *Engine, docs []string) {
	t.Helper()
	result := search(t, e, engine.SearchModeHybrid, "vectoronlyquery", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
	var got []string
	for _, hit := range result.Hits {
		got = append(got, hit.DocumentID)
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(docs))) {
		t.Fatalf("vector-only query hits=%v, want %v", got, docs)
	}
}

func waitBackfillState(t *testing.T, e *Engine, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var state string
		err := e.store.Reader().QueryRowContext(t.Context(), "SELECT backfill_state FROM dataset_embedding_state WHERE dataset_id='ds'").Scan(&state)
		if !errors.Is(err, sql.ErrNoRows) {
			must(t, err)
		}
		if state == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backfill state=%q, want %q", state, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type contextTestEmbedder struct {
	*testEmbedder
	run func(context.Context) error
}

func (e contextTestEmbedder) Embed(ctx context.Context, _ []string) ([][]float32, error) {
	return nil, e.run(ctx)
}

func TestBackgroundBackfillDegradesAndCloseCancels(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocked=%v", blocked), func(t *testing.T) {
			cfg := Config{StorePath: t.TempDir()}
			e, err := Open(t.Context(), cfg)
			must(t, err)
			t.Cleanup(func() { must(t, e.Close()) })
			ingestDoc(t, e, "ds", "original", nil)
			must(t, e.Close())

			var calls atomic.Int32
			started, stopped := make(chan struct{}), make(chan struct{})
			cfg.Embedder = contextTestEmbedder{embedded("new", 4), func(ctx context.Context) error {
				if calls.Add(1) == 1 {
					close(started)
					defer close(stopped)
				}
				if blocked {
					<-ctx.Done()
					return ctx.Err()
				}
				return ErrEmbedderUnavailable
			}}
			reopened, err := Open(t.Context(), cfg)
			must(t, err)
			t.Cleanup(func() { must(t, reopened.Close()) })
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("backfill did not start")
			}
			if !blocked {
				waitBackfillState(t, reopened, "degraded_fts")
			}
			must(t, reopened.Close())
			select {
			case <-stopped:
			default:
				t.Fatal("Close returned before the embedder stopped")
			}
			if calls.Load() != 1 {
				t.Fatalf("unexpected embedding attempts: %d", calls.Load())
			}
		})
	}
}

func TestRecallSessionContextAndUncategorized(t *testing.T) {
	e := openTest(t, embedded("m", 4))
	scope := engine.Scope{DatasetID: "project", UserID: "owner"}
	mem, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument,
		Content: "recall prior memory", SourceMeta: engine.SourceMeta{SessionID: "S1", ExternalMetadata: map[string]any{"kind": "memory"}}})
	must(t, err)
	doc := ingestDoc(t, e, scope.DatasetID, "recall direct document", map[string]any{"node_sets": []string{}})
	qa := capture(t, e, scope.DatasetID, scope.UserID, "S2", engine.IngestKindCaptureQA, map[string]any{"question": "recall current", "answer": "owner guidance"})
	other := capture(t, e, scope.DatasetID, "other", "S2", engine.IngestKindCaptureQA, map[string]any{"question": "recall current", "answer": "private guidance"})
	scopes := []engine.Scope{scope}
	got := search(t, e, engine.SearchModeHybrid, "recall", scopes, engine.SearchFilters{SessionID: "S2", IncludeSessionContext: true})
	hits := map[string]engine.SearchHit{}
	for _, hit := range got.Hits {
		hits[hit.DocumentID] = hit
	}
	if hits[doc.DocumentID].DocumentID == "" || hits[mem.DocumentID].Metadata["session_id"] != "S1" ||
		hits[mem.DocumentID].Metadata["source_session_id"] != "S1" || hits[RawQADocPrefix+other.EntryID].DocumentID != "" ||
		got.GraphContext == nil || !strings.Contains(got.GraphContext.SessionGuidance, "owner guidance") {
		t.Fatalf("session context search: %+v", got)
	}
	strict := search(t, e, engine.SearchModeHybrid, "recall", scopes, engine.SearchFilters{SessionID: " S2 "})
	if len(strict.Hits) != 1 || strict.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID {
		t.Fatalf("explicit session filtering: %+v", strict)
	}
	filtered := search(t, e, engine.SearchModeChunks, "direct", scopes, engine.SearchFilters{NodeSets: []string{"uncategorized"}})
	for _, hit := range filtered.Hits {
		if hit.DocumentID == doc.DocumentID {
			return
		}
	}
	t.Fatalf("uncategorized search: %+v", filtered)
}

func TestHTTPEmbeddingPartialBodyUsesFTS(t *testing.T) {
	const valid = `{"model":"m","data":[{"index":0,"embedding":[1,0,0,0]}]}`
	const partial = `{"data":[`
	const truncated = "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\n" + partial
	var phase atomic.Int32
	endpoint := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://localhost", Model: "m", Dims: 4})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch phase.Load() {
			case 0:
				fmt.Fprint(w, valid)
			case 1:
				conn, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				fmt.Fprint(buf, truncated)
				if err := buf.Flush(); err != nil {
					t.Error(err)
				}
			default:
				fmt.Fprint(w, partial)
			}
		})}}
		server.Start()
		defer server.Close()
		endpoint = NewHTTPEmbedder(EmbeddingConfig{BaseURL: server.URL, Model: "m", Dims: 4})
	} else {
		t.Logf("loopback listener unavailable, using HTTP wire response parser: %v", err)
		endpoint.client.Transport = embeddingTransport(func(req *http.Request) (*http.Response, error) {
			body := valid
			if phase.Load() == 1 {
				return http.ReadResponse(bufio.NewReader(strings.NewReader(truncated)), req)
			}
			if phase.Load() == 2 {
				body = partial
			}
			wire := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			return http.ReadResponse(bufio.NewReader(strings.NewReader(wire)), req)
		})
	}
	e := openTest(t, endpoint)
	doc := ingestDoc(t, e, "ds", "original keyword", nil)
	phase.Store(1)
	_, err = endpoint.Embed(t.Context(), []string{"keyword"})
	expectError(t, err, ErrEmbedderUnavailable)
	got := search(t, e, engine.SearchModeHybrid, "keyword", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
	if len(got.Hits) != 1 || got.Hits[0].DocumentID != doc.DocumentID || got.Hits[0].Metadata["native_rrf"] != 1.0/61 {
		t.Fatalf("FTS fallback: %+v", got)
	}
	fallback := ingestDoc(t, e, "ds", "new keyword", nil)
	var state string
	must(t, e.store.Reader().QueryRow("SELECT vector_state FROM chunks WHERE document_id=?", fallback.DocumentID).Scan(&state))
	if state != "embed_unavailable" {
		t.Fatalf("partial body ingest state: %s", state)
	}
	phase.Store(2)
	_, err = endpoint.Embed(t.Context(), []string{"keyword"})
	var syntax *json.SyntaxError
	if !errors.As(err, &syntax) || errors.Is(err, ErrEmbedderUnavailable) {
		t.Fatalf("complete malformed response: %v", err)
	}
}
