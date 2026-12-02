package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

type embeddingTransport func(*http.Request) (*http.Response, error)

func (fn embeddingTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestHTTPEmbedderValidation(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(keyFile, []byte("fixture-key\n"), 0600))
	for _, tc := range []struct {
		name, body       string
		status, dims     int
		mrl, unavailable bool
		expected         [][]float32
	}{
		{name: "index alignment", body: `{"model":"m","data":[{"index":1,"embedding":[0,2]},{"index":0,"embedding":[3,0]}]}`, expected: [][]float32{{3, 0}, {0, 2}}},
		{name: "missing count", body: `{"model":"m","data":[{"index":0,"embedding":[1,1]}]}`},
		{name: "duplicate index", body: `{"model":"m","data":[{"index":0,"embedding":[1,1]},{"index":0,"embedding":[1,1]}]}`},
		{name: "missing index", body: `{"model":"m","data":[{"embedding":[1,1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "out of range", body: `{"model":"m","data":[{"index":2,"embedding":[1,1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "NaN", body: `{"model":"m","data":[{"index":0,"embedding":[NaN,1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "Inf overflow", body: `{"model":"m","data":[{"index":0,"embedding":[1e500,1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "null", body: `{"model":"m","data":[{"index":0,"embedding":[null,1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "zero norm", body: `{"model":"m","data":[{"index":0,"embedding":[0,0]},{"index":1,"embedding":[1,1]}]}`},
		{name: "mixed dims", body: `{"model":"m","data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,1]}]}`},
		{name: "missing model", body: `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}]}`},
		{name: "wrong model", body: `{"model":"different","data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}]}`},
		{name: "unapproved truncation", dims: 1, body: `{"model":"m","data":[{"index":0,"embedding":[3,4]},{"index":1,"embedding":[5,6]}]}`},
		{name: "approved truncation", dims: 2, mrl: true, body: `{"model":"m","data":[{"index":0,"embedding":[3,4,5]},{"index":1,"embedding":[5,0,7]}]}`, expected: [][]float32{{0.6, 0.8}, {1, 0}}},
		{name: "truncated zero norm", dims: 1, mrl: true, body: `{"model":"m","data":[{"index":0,"embedding":[0,4]},{"index":1,"embedding":[5,6]}]}`},
		{name: "5xx", status: 503, unavailable: true},
		{name: "401", status: 401},
		{name: "429", status: 429, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://127.0.0.1:11434/v1", Model: "m", APIKeyFile: keyFile, Dims: tc.dims, MRLSupported: tc.mrl})
			e.client.Transport = embeddingTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != "POST" || req.URL.Path != "/v1/embeddings" || req.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Fatal(req)
				}
				var input struct {
					Model string
					Input []string
				}
				must(t, json.NewDecoder(req.Body).Decode(&input))
				if input.Model != "m" || len(input.Input) != 2 {
					t.Fatal(input)
				}
				status := tc.status
				if status == 0 {
					status = 200
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			vectors, err := e.Embed(t.Context(), []string{"first", "second"})
			if tc.expected == nil {
				if err == nil || errors.Is(err, ErrEmbedderUnavailable) != tc.unavailable {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			must(t, err)
			for i, want := range tc.expected {
				if len(vectors[i]) != len(want) {
					t.Fatal(vectors)
				}
				for j, val := range want {
					if math.Abs(float64(vectors[i][j]-val)) > 1e-6 {
						t.Fatal(vectors)
					}
				}
			}
		})
	}
	for base, egress := range map[string]EmbeddingEgress{
		"": EmbeddingEgressDisabled, "http://localhost/v1": EmbeddingEgressLocal, "http://[::1]/v1": EmbeddingEgressLocal,
		"http://127.0.0.1/v1": EmbeddingEgressLocal, "https://example.invalid/v1": EmbeddingEgressRemote,
	} {
		if info := NewHTTPEmbedder(EmbeddingConfig{BaseURL: base, Model: "m"}).Info(); info.Egress != egress {
			t.Fatal(info)
		}
	}
	for _, failure := range []error{context.DeadlineExceeded, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("unreachable")}} {
		e := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://localhost", Model: "m"})
		e.client.Transport = embeddingTransport(func(*http.Request) (*http.Response, error) { return nil, failure })
		_, err := e.Embed(t.Context(), []string{"one"})
		expectError(t, err, ErrEmbedderUnavailable)
	}
}

func TestEmbeddingFailureKeepsFTSAndPropagatesStorageErrors(t *testing.T) {
	endpoint := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://localhost", Model: "m", Dims: 4})
	fail := false
	endpoint.client.Transport = embeddingTransport(func(req *http.Request) (*http.Response, error) {
		if fail {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		var body struct{ Input []string }
		must(t, json.NewDecoder(req.Body).Decode(&body))
		data := make([]map[string]any, len(body.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []int{1, 0, 0, 0}}
		}
		text, err := marshalJSON(map[string]any{"data": data, "model": "m"})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text))}, nil
	})
	e := openTest(t, endpoint)
	doc := ingestDoc(t, e, "ds", "online keyword", nil)
	fail = true
	result := search(t, e, engine.SearchModeChunks, "keyword", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
	if len(result.Hits) != 1 || result.Hits[0].DocumentID != doc.DocumentID || result.Hits[0].Metadata["native_rrf"] != 1.0/61 {
		t.Fatal(result)
	}
	retryReq := engine.IngestRequest{Scope: engine.Scope{DatasetID: "ds"}, Kind: engine.IngestKindDocument, IdempotencyKey: "retryable", Content: "fallback searchable"}
	fallback, err := e.Ingest(t.Context(), retryReq)
	must(t, err)
	var state, reason string
	must(t, e.store.Reader().QueryRow("SELECT vector_state,vector_error FROM chunks WHERE document_id=?", fallback.DocumentID).Scan(&state, &reason))
	if state != "embed_unavailable" || !strings.Contains(reason, "503") || len(lexicalIDs(t, e, "ds", "searchable")) != 1 {
		t.Fatal(state, reason)
	}

	fail = false
	retry, err := e.Ingest(t.Context(), retryReq)
	must(t, err)
	if !retry.Deduplicated || retry.DocumentID != fallback.DocumentID || len(nearest(t, e, "ds", 4)) != 2 {
		t.Fatalf("deduplicated retry did not repair the vector: %+v", retry)
	}
	fail = true
	needsBackfill := ingestDoc(t, e, "ds", "other fallback", nil)
	fail = false
	must(t, e.BackfillDatasetEmbeddings(t.Context(), "ds", 1))
	must(t, e.store.Reader().QueryRow("SELECT vector_state FROM chunks WHERE document_id=?", needsBackfill.DocumentID).Scan(&state))
	if state != "indexed" || len(nearest(t, e, "ds", 4)) != 3 {
		t.Fatal(state)
	}

	// Make Tx2 fail after Tx1 commits, while retaining the live FTS index.
	execSQL(t, e, `CREATE TRIGGER reject_vectors BEFORE UPDATE OF embed_space_id ON chunks WHEN NEW.embed_space_id IS NOT NULL BEGIN SELECT RAISE(ABORT,'receipt storage failure'); END`)
	fail = false
	resultIngest, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: engine.Scope{DatasetID: "ds"}, Kind: engine.IngestKindDocument, Content: "storagefailure"})
	if err == nil || errors.Is(err, ErrEmbedderUnavailable) || !strings.Contains(err.Error(), "receipt storage failure") || len(lexicalIDs(t, e, "ds", "storagefailure")) != 1 {
		t.Fatalf("%+v %v", resultIngest, err)
	}
	execSQL(t, e, "DROP TABLE chunks_fts")
	health, err := e.Health(t.Context())
	if err == nil || health.OK || errors.Is(err, ErrEmbedderUnavailable) {
		t.Fatalf("%+v %v", health, err)
	}
}

func TestBackfillRechecksContentOutsideWriteTransaction(t *testing.T) {
	embed := embedded("a", 4)
	e := openTest(t, embed)
	doc := ingestDoc(t, e, "ds", "beforechange", nil)
	ids := lexicalIDs(t, e, "ds", "beforechange")
	embed.info = embedded("b", 4).info
	// Stage the space directly so this test controls the manual batch boundaries.
	write(t, e, func(tx *sql.Tx) error {
		_, err := ensureSpaceTx(t.Context(), tx, "ds", embed.Info())
		return err
	})
	calls := 0
	embed.call = func(texts []string) ([][]float32, error) {
		calls++
		if calls == 1 {
			if texts[0] != "beforechange" {
				t.Fatal(texts)
			}
			write(t, e, func(tx *sql.Tx) error {
				return e.chunks.UpdateTx(t.Context(), tx, ChunkRecord{ID: ids[0], DatasetID: "ds", DocumentID: doc.DocumentID, Kind: ChunkKindDirect, Text: "afterchange"})
			})
		} else if texts[0] != "afterchange" {
			t.Fatal(texts)
		}
		return [][]float32{{1, 0, 0, 0}}, nil
	}
	must(t, e.BackfillDatasetEmbeddings(t.Context(), "ds", 1))
	var hash string
	must(t, e.store.Reader().QueryRow("SELECT embed_content_hash FROM chunks WHERE id=?", ids[0]).Scan(&hash))
	if calls != 2 || hash != contentHash("afterchange") || len(lexicalIDs(t, e, "ds", "beforechange")) != 0 || len(lexicalIDs(t, e, "ds", "afterchange")) != 1 {
		t.Fatalf("calls %d hash %s", calls, hash)
	}
}

// Block the HTTP stage while another caller switches the same-dimensional
// space. The original ingest remains readable, with no stale vector receipt.
func TestIngestDoesNotOverwriteConcurrentSpaceSwitch(t *testing.T) {
	ctx := t.Context()
	embed := embedded("a", 4)
	e := openTest(t, embed)
	before := ingestDoc(t, e, "ds", "before", nil)
	started, release := make(chan struct{}), make(chan struct{})
	embed.call = func(_ []string) ([][]float32, error) {
		close(started)
		<-release
		return [][]float32{{1, 0, 0, 0}}, nil
	}
	finished := make(chan error, 1)
	go func() {
		_, err := e.Ingest(ctx, engine.IngestRequest{Scope: engine.Scope{DatasetID: "ds"}, Kind: engine.IngestKindDocument, Content: "inflight"})
		finished <- err
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("ingest returned before embedding: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(lexicalIDs(t, e, "ds", "inflight")) != 1 {
		t.Fatal("content and FTS were not committed before embedding")
	}
	next := embedded("b", 4)
	must(t, e.SwitchDatasetEmbeddingSpace(ctx, "ds", next.Info()))
	close(release)
	must(t, <-finished)
	if len(nearest(t, e, "ds", 4)) != 0 || len(lexicalIDs(t, e, "ds", "inflight")) != 1 {
		t.Fatal("old space leaked during switch")
	}
	var model string
	must(t, e.store.Reader().QueryRow(`SELECT es.model FROM datasets d JOIN embedding_spaces es ON d.embed_building_space_id=es.id WHERE d.id='ds'`).Scan(&model))
	if model != "b" {
		t.Fatal(model, before.DocumentID)
	}
}

func TestHTTPEmbedderPrivateKeyFile(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	link := filepath.Join(dir, "link")
	must(t, os.WriteFile(key, []byte("private-key\n"), 0o600))
	must(t, os.Symlink(key, link))
	if got, err := readPrivateKeyFile(key); err != nil || got != "private-key" {
		t.Fatalf("private file failed: %v", err)
	}
	if _, err := readPrivateKeyFile(link); err == nil {
		t.Fatal("accepted a symlinked key")
	}
	for _, mode := range []os.FileMode{0o400, 0o700, 0o644} {
		must(t, os.Chmod(key, mode))
		if _, err := readPrivateKeyFile(key); err == nil {
			t.Fatalf("accepted a key with mode %04o", mode)
		}
	}
	must(t, os.Chmod(key, 0o600))
	for _, content := range []string{" \n", strings.Repeat("a", (64<<10)+1)} {
		must(t, os.WriteFile(key, []byte(content), 0o600))
		if _, err := readPrivateKeyFile(key); err == nil {
			t.Fatalf("accepted invalid key of length %d", len(content))
		}
	}
}

func TestPrivateEmbeddingKeySize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	key := strings.Repeat("x", 4096)
	if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readPrivateKeyFile(path); got != key || err != nil {
		t.Fatalf("4096-byte key: got length %d, err=%v", len(got), err)
	}
	if err := os.WriteFile(path, []byte(key+"x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateKeyFile(path); err == nil {
		t.Fatal("accepted a 4097-byte key")
	}
}

type canceledEmbeddingBody struct{}

func (canceledEmbeddingBody) Read([]byte) (int, error) { return 0, context.Canceled }
func (canceledEmbeddingBody) Close() error             { return nil }

func TestHTTPEmbedderPreHeaderEOFFallsBackToFTSAndPreservesCancel(t *testing.T) {
	newEmbedder := func(transport embeddingTransport) *HTTPEmbedder {
		embedder := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://localhost", Model: "m", Dims: 4})
		embedder.client.Transport = transport
		return embedder
	}
	for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			var fail atomic.Bool
			embedder := newEmbedder(func(*http.Request) (*http.Response, error) {
				if fail.Load() {
					return nil, &url.Error{Op: "Post", URL: "http://localhost/v1/embeddings", Err: cause}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"model":"m","data":[{"index":0,"embedding":[1,0,0,0]}]}`))}, nil
			})
			e := openTest(t, embedder)
			doc := ingestDoc(t, e, "ds", "offline keyword", nil)
			fail.Store(true)
			_, err := embedder.Embed(t.Context(), []string{"keyword"})
			if !errors.Is(err, ErrEmbedderUnavailable) || !errors.Is(err, cause) {
				t.Fatal(err)
			}
			result := search(t, e, engine.SearchModeChunks, "keyword", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
			if len(result.Hits) != 1 || result.Hits[0].DocumentID != doc.DocumentID {
				t.Fatal(result)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		transport embeddingTransport
	}{
		{"before headers", func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: context.Canceled}
		}},
		{"during body read", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: canceledEmbeddingBody{}}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newEmbedder(tc.transport).Embed(t.Context(), []string{"keyword"})
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrEmbedderUnavailable) {
				t.Fatal(err)
			}
		})
	}
}
