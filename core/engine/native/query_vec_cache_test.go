package native

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func requireQueryVector(t *testing.T, vector, want []float32) {
	t.Helper()
	if !slices.Equal(vector, want) {
		t.Fatalf("query vector = %v, want %v", vector, want)
	}
}

func TestQueryVecCacheTTLAndCopies(t *testing.T) {
	now := time.Unix(0, 0)
	cache := newQueryVecCache(2, time.Minute, func() time.Time { return now })
	t.Cleanup(cache.Close)
	key := newQueryVecCacheKey("space", 2, "query")
	original := []float32{1, 2}
	calls := 0
	lookup := func() []float32 {
		vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
			calls++
			return original, nil
		})
		must(t, err)
		return vector
	}

	first := lookup()
	requireQueryVector(t, first, []float32{1, 2})
	first[0] = 10
	original[1] = 20
	now = now.Add(time.Minute - time.Nanosecond)
	hit := lookup()
	requireQueryVector(t, hit, []float32{1, 2})
	hit[1] = 30
	requireQueryVector(t, lookup(), []float32{1, 2})
	if calls != 1 {
		t.Fatalf("loaded %d times before TTL", calls)
	}
	now = now.Add(time.Nanosecond)
	requireQueryVector(t, lookup(), []float32{1, 20})
	if calls != 2 {
		t.Fatalf("loaded %d times after TTL", calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := cache.get(ctx, key, nil)
	expectError(t, err, context.Canceled)
}

func TestQueryVecCacheLRUAndSpaceIsolation(t *testing.T) {
	cache := newQueryVecCache(2, time.Minute, nil)
	t.Cleanup(cache.Close)
	old := newQueryVecCacheKey("old", 2, "query")
	newSpace := newQueryVecCacheKey("new", 2, "query")
	newDims := newQueryVecCacheKey("old", 3, "query")
	calls := 0
	check := func(key queryVecCacheKey, want float32) {
		t.Helper()
		vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
			calls++
			vector := make([]float32, key.dims)
			vector[0] = float32(calls)
			return vector, nil
		})
		must(t, err)
		if len(vector) != key.dims || vector[0] != want {
			t.Fatalf("key %v got %v, want %v dimensions starting with %v", key, vector, key.dims, want)
		}
	}
	check(old, 1)
	check(newSpace, 2)
	check(old, 1) // Promote old so the next insertion evicts newSpace.
	check(newDims, 3)
	check(old, 1)
	check(newSpace, 4)
}

func TestQueryVecCacheKeyHashesEntireQuery(t *testing.T) {
	const query = "query"
	trimmed := strings.TrimSpace(strings.Repeat(" ", 2<<20) + query + "\t\n")
	key := newQueryVecCacheKey("space", 1, trimmed)
	// Comparing the complete key also checks that its shape has no query string.
	wantKey := struct {
		spaceID   string
		dims      int
		queryHash [32]byte
	}{"space", 1, sha256.Sum256([]byte(query))}
	if key != wantKey {
		t.Fatalf("key = %+v, want %+v", key, wantKey)
	}

	cache := newQueryVecCache(8, time.Minute, nil)
	t.Cleanup(cache.Close)
	longPrefix := strings.Repeat("q", 64<<10)
	cases := []struct {
		name string
		key  queryVecCacheKey
		want float32
	}{
		{"trimmed query", key, 1},
		{"independently allocated query", newQueryVecCacheKey("space", 1, strings.Clone(query)), 1},
		{"independently sliced query", newQueryVecCacheKey("space", 1, strings.TrimSpace("\t"+strings.Clone(query)+" ")), 1},
		{"different space", newQueryVecCacheKey("other", 1, query), 2},
		{"different dimensions", newQueryVecCacheKey("space", 2, query), 3},
		{"first long query", newQueryVecCacheKey("space", 1, longPrefix+"a"), 4},
		{"different last byte", newQueryVecCacheKey("space", 1, longPrefix+"b"), 5},
		{"first long query again", newQueryVecCacheKey("space", 1, longPrefix+"a"), 4},
	}
	var loads float32
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vector, err := cache.get(t.Context(), tc.key, func(context.Context) ([]float32, error) {
				loads++
				vector := make([]float32, tc.key.dims)
				vector[0] = loads
				return vector, nil
			})
			must(t, err)
			if len(vector) != tc.key.dims || vector[0] != tc.want {
				t.Fatalf("vector = %v, want %d dimensions starting with %v", vector, tc.key.dims, tc.want)
			}
		})
	}
}

func TestQueryVecCacheRetriesFailedLoads(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"error", errors.New("invalid response")},
		{"unavailable", ErrEmbedderUnavailable},
		{"empty", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newQueryVecCache(2, time.Minute, nil)
			t.Cleanup(cache.Close)
			key := newQueryVecCacheKey("space", 1, "query")
			first, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
				return nil, tc.err
			})
			expectError(t, err, tc.err)
			requireQueryVector(t, first, nil)
			retry, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
				return []float32{1}, nil
			})
			must(t, err)
			requireQueryVector(t, retry, []float32{1})
		})
	}
}

type queryVecTestResult struct {
	vector []float32
	err    error
}

func startQueryVecLookup(ctx context.Context, cache *queryVecCache, key queryVecCacheKey, load func(context.Context) ([]float32, error)) <-chan queryVecTestResult {
	result := make(chan queryVecTestResult, 1)
	go func() {
		vector, err := cache.get(ctx, key, load)
		result <- queryVecTestResult{vector, err}
	}()
	return result
}

func TestQueryVecCacheWaiterCancellation(t *testing.T) {
	for _, lastCancels := range []bool{false, true} {
		t.Run(fmt.Sprintf("last-cancels=%t", lastCancels), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := newQueryVecCache(2, time.Minute, nil)
				key := newQueryVecCacheKey("space", 1, "query")
				started := make(chan context.Context, 2)
				release := make(chan struct{})
				load := func(ctx context.Context) ([]float32, error) {
					started <- ctx
					select {
					case <-release:
						return []float32{1}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				t.Cleanup(cache.Close)
				ctxA, cancelA := context.WithCancel(t.Context())
				defer cancelA()
				ctxB, cancelB := context.WithCancel(t.Context())
				defer cancelB()

				first := startQueryVecLookup(ctxA, cache, key, load)
				shared := <-started
				second := startQueryVecLookup(ctxB, cache, key, load)
				synctest.Wait()
				if len(started) != 0 {
					t.Fatal("second waiter started a duplicate load")
				}
				cancelA()
				synctest.Wait()
				select {
				case result := <-first:
					expectError(t, result.err, context.Canceled)
				default:
					t.Fatal("first caller stayed blocked after cancellation")
				}
				must(t, shared.Err())
				if lastCancels {
					cancelB()
					expectError(t, (<-second).err, context.Canceled)
					expectError(t, shared.Err(), context.Canceled)
					vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
						return []float32{2}, nil
					})
					must(t, err)
					requireQueryVector(t, vector, []float32{2})
				} else {
					close(release)
					result := <-second
					must(t, result.err)
					requireQueryVector(t, result.vector, []float32{1})
				}
			})
		})
	}
}

func TestQueryVecCacheClearDuringLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newQueryVecCache(2, time.Minute, nil)
		t.Cleanup(cache.Close)
		key := newQueryVecCacheKey("space", 1, "query")
		release := make(chan struct{})
		old := startQueryVecLookup(t.Context(), cache, key, func(ctx context.Context) ([]float32, error) {
			select {
			case <-release:
				return []float32{1}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		synctest.Wait()
		cache.Clear()
		vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
			return []float32{2}, nil
		})
		must(t, err)
		requireQueryVector(t, vector, []float32{2})
		close(release)
		result := <-old
		must(t, result.err)
		requireQueryVector(t, result.vector, []float32{1})
		vector, err = cache.get(t.Context(), key, nil)
		must(t, err)
		requireQueryVector(t, vector, []float32{2})
	})
}

func TestQueryVecCachePanicReleasesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newQueryVecCache(2, time.Minute, nil)
		key := newQueryVecCacheKey("space", 1, "query")
		release := make(chan struct{})
		load := func(ctx context.Context) ([]float32, error) {
			select {
			case <-release:
				panic("unexpected embedder failure")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		first := startQueryVecLookup(t.Context(), cache, key, load)
		second := startQueryVecLookup(t.Context(), cache, key, load)
		synctest.Wait()
		close(release)
		for _, result := range []queryVecTestResult{<-first, <-second} {
			if result.err == nil || !strings.Contains(result.err.Error(), "query embedding panicked") {
				t.Fatalf("panic returned %+v", result)
			}
		}
		vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
			return []float32{1}, nil
		})
		must(t, err)
		requireQueryVector(t, vector, []float32{1})
		cache.Close()
		_, err = cache.get(t.Context(), key, nil)
		expectError(t, err, ErrEngineClosed)
	})
}

func TestQueryVecCacheConcurrentStress(t *testing.T) {
	cache := newQueryVecCache(8, time.Minute, nil)
	t.Cleanup(cache.Close)
	var group sync.WaitGroup
	for worker := range 64 {
		group.Go(func() {
			for i := range 100 {
				value := (worker + i) % 12
				key := newQueryVecCacheKey("space", 1, fmt.Sprint(value))
				vector, err := cache.get(t.Context(), key, func(context.Context) ([]float32, error) {
					return []float32{float32(value)}, nil
				})
				if err != nil || len(vector) != 1 || vector[0] != float32(value) {
					t.Errorf("key %v: got %v (%v)", key, vector, err)
					return
				}
				vector[0] = -1
				if worker == 0 && i%10 == 0 {
					cache.Clear()
				}
			}
		})
	}
	group.Wait()
}

func TestSearchQueryVecCacheFanout(t *testing.T) {
	queries := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	scopes := []engine.Scope{{DatasetID: "project"}, {DatasetID: ReservedCommonDatasetID}}
	counts := make([]atomic.Int32, len(queries))
	embedder := embedded("model", 4)
	embedder.call = func(text []string) ([][]float32, error) {
		if index := slices.Index(queries, text[0]); index >= 0 {
			counts[index].Add(1)
		}
		return [][]float32{{1, 0, 0, 0}}, nil
	}
	e := openTest(t, embedder)
	for _, scope := range scopes {
		ingestDoc(t, e, scope.DatasetID, strings.Join(queries, " "), nil)
	}

	run := func(query string, target []engine.Scope) {
		t.Helper()
		result, err := e.Search(t.Context(), engine.SearchRequest{Scopes: target, Query: query})
		if err != nil || !result.OK || len(result.Hits) != len(target) {
			t.Errorf("search %q in %v returned %+v (%v)", query, target, result, err)
		}
	}
	var group sync.WaitGroup
	start := make(chan struct{})
	for _, query := range queries {
		for _, scope := range scopes {
			group.Go(func() {
				<-start
				run(query, []engine.Scope{scope})
			})
		}
	}
	close(start)
	group.Wait()
	for i, query := range queries {
		if got := counts[i].Load(); got != 1 {
			t.Errorf("single-scope fan-out embedded %q %d times, want 1", query, got)
		}
		run(query, scopes)
		if got := counts[i].Load(); got != 1 {
			t.Errorf("multi-scope lookup re-embedded %q, got %d total calls", query, got)
		}
	}
	e.queryVecCache.Clear()
	run(queries[0], scopes)
	if got := counts[0].Load(); got != 2 {
		t.Fatalf("cold multi-scope lookup made %d total calls, want 2", got)
	}
}

func TestSearchQueryVecCacheRetriesUnavailable(t *testing.T) {
	scopes := []engine.Scope{{DatasetID: "one"}, {DatasetID: "two"}}
	embedder := embedded("model", 4)
	var calls atomic.Int32
	embedder.call = func(text []string) ([][]float32, error) {
		if text[0] == "keyword" && calls.Add(1) <= 2 {
			return nil, fmt.Errorf("offline: %w", ErrEmbedderUnavailable)
		}
		return [][]float32{{1, 0, 0, 0}}, nil
	}
	e := openTest(t, embedder)
	for _, scope := range scopes {
		ingestDoc(t, e, scope.DatasetID, "lexical keyword", nil)
		ingestDoc(t, e, scope.DatasetID, "semantic neighbor", nil)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		result := search(t, e, engine.SearchModeChunks, "keyword", scopes, engine.SearchFilters{})
		wantHits := 2
		if attempt == 3 {
			wantHits = 4
		}
		if len(result.Hits) != wantHits || calls.Load() != int32(attempt) {
			t.Fatalf("attempt %d: got %d hits after %d loads, want %d hits", attempt, len(result.Hits), calls.Load(), wantHits)
		}
	}
}

func TestEmbedQueryCachesValidatedMRLVector(t *testing.T) {
	var calls atomic.Int32
	embedder := embedded("model", 4)
	embedder.call = func([]string) ([][]float32, error) {
		calls.Add(1)
		return [][]float32{{3, 4, 1, 0}}, nil
	}
	e := openTest(t, embedder)
	expected := EmbeddingSpaceInfo{ID: "space", Dims: 2}
	if _, err := e.embedQuery(t.Context(), expected, "query"); err == nil {
		t.Fatal("accepted mismatched dimensions without MRL")
	}
	expected.MRLSupported = true
	for range 2 {
		vector, err := e.embedQuery(t.Context(), expected, "query")
		must(t, err)
		requireQueryVector(t, vector, []float32{0.6, 0.8})
	}
	if calls.Load() != 2 {
		t.Fatalf("loaded %d times, want 2", calls.Load())
	}
}

type queryVecContextEmbedder struct {
	info func() EmbeddingSpaceInfo
	call func(context.Context, []string) ([][]float32, error)
}

func (e queryVecContextEmbedder) Info() EmbeddingSpaceInfo { return e.info() }

func (e queryVecContextEmbedder) Embed(ctx context.Context, text []string) ([][]float32, error) {
	return e.call(ctx, text)
}

func TestSearchQueryVecCacheSwitchAndBackfill(t *testing.T) {
	var switched atomic.Bool
	var calls atomic.Int32
	embedder := queryVecContextEmbedder{
		info: func() EmbeddingSpaceInfo {
			if switched.Load() {
				return embedded("new-model", 4).info
			}
			return embedded("old-model", 4).info
		},
		call: func(_ context.Context, texts []string) ([][]float32, error) {
			vectors := make([][]float32, len(texts))
			for i, text := range texts {
				coordinate := 0
				switch text {
				case "query":
					calls.Add(1)
					if switched.Load() {
						coordinate = 1
					}
				case "second document":
					coordinate = 1
				}
				vectors[i] = make([]float32, 4)
				vectors[i][coordinate] = 1
			}
			return vectors, nil
		},
	}
	e := openTest(t, embedder)
	scope := engine.Scope{DatasetID: "project"}
	before := ingestDoc(t, e, scope.DatasetID, "first document", nil)
	after := ingestDoc(t, e, scope.DatasetID, "second document", nil)
	checkTop := func(want string, wantCalls int32) {
		t.Helper()
		result := search(t, e, engine.SearchModeChunks, "query", []engine.Scope{scope}, engine.SearchFilters{})
		if len(result.Hits) != 2 || result.Hits[0].DocumentID != want || calls.Load() != wantCalls {
			t.Fatalf("want top result %s and %d query loads, got %+v after %d loads", want, wantCalls, result, calls.Load())
		}
	}
	checkTop(before.DocumentID, 1)
	checkTop(before.DocumentID, 1)
	switched.Store(true)
	must(t, e.SwitchDatasetEmbeddingSpace(t.Context(), scope.DatasetID, embedder.Info()))
	if len(e.queryVecCache.entries) != 0 {
		t.Fatal("switch retained cached query vectors")
	}
	must(t, e.BackfillDatasetEmbeddings(t.Context(), scope.DatasetID, 1))
	checkTop(after.DocumentID, 2)
	checkTop(after.DocumentID, 2)
}

func TestSearchQueryVecCacheEngineClose(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e := openTest(t, queryVecContextEmbedder{
		info: func() EmbeddingSpaceInfo { return embedded("model", 4).info },
		call: func(ctx context.Context, texts []string) ([][]float32, error) {
			if texts[0] != "query" {
				return [][]float32{{1, 0, 0, 0}}, nil
			}
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		},
	})
	scope := engine.Scope{DatasetID: "project"}
	ingestDoc(t, e, scope.DatasetID, "document", nil)
	searchDone := make(chan error, 1)
	go func() {
		_, err := e.Search(ctx, engine.SearchRequest{Query: "query", Scopes: []engine.Scope{scope}})
		searchDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("search did not start embedding")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	select {
	case err := <-closeDone:
		must(t, err)
	case <-ctx.Done():
		t.Fatal("engine close did not complete with a query in flight")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("engine close returned before the embedding stopped")
	}
	expectError(t, <-searchDone, context.Canceled)
	expectError(t, ctx.Err(), nil)
}
