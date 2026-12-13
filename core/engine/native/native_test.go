package native

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testError[T any](_ T, err error) error { return err }

func expectError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
}

func write(t *testing.T, e *Engine, fn func(*sql.Tx) error) {
	t.Helper()
	must(t, e.store.WriteTx(t.Context(), fn))
}
func execSQL(t *testing.T, e *Engine, query string, args ...any) {
	t.Helper()
	write(t, e, func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err })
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

func TestCompileFTSQueryAvoidsUnigramFanoutAndFallsBack(t *testing.T) {
	const query = "inbox_worker.go 提炼失败重试 redelivery"
	compiled := CompileFTSQuery(query)
	for _, term := range []string{"提", "失", "重"} {
		clause := "fts_tokens:" + ftsLiteral(term)
		if strings.Contains(compiled.Match, clause) || slices.Contains(compiled.Terms, term) {
			t.Fatalf("unexpected primary unigram fanout for %q: %+v", term, compiled)
		}
	}
	// Isolated single CJK alongside a multi-char term goes to FallbackTerms/FallbackMatch, never primary Terms.
	mixed := CompileFTSQuery("搜 索引")
	if strings.Contains(mixed.Match, `fts_tokens:"搜"`) || slices.Contains(mixed.Terms, "搜") ||
		!strings.Contains(mixed.FallbackMatch, `fts_tokens:"搜"`) || !slices.Contains(mixed.FallbackTerms, "搜") {
		t.Fatalf("unexpected clause placement for isolated single CJK: %+v", mixed)
	}
	single := CompileFTSQuery("搜")
	if single.Match != `fts_tokens:"搜"` || single.FallbackMatch != "" {
		t.Fatalf("single Hanzi query: %+v", single)
	}

	e, db := openV30Test(t, nil)
	scope := engine.Scope{DatasetID: "d"}
	doc, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "搜"})
	must(t, err)
	var count int
	must(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM search_fts WHERE search_fts MATCH ?", mixed.ChunkMatch).Scan(&count))
	if count != 0 {
		t.Fatalf("expected zero primary matches, got %d", count)
	}
	result := search(t, e, engine.SearchModeChunks, "搜 索引", []engine.Scope{scope}, engine.SearchFilters{})
	if len(result.Hits) != 1 || result.Hits[0].DocumentID != doc.DocumentID {
		t.Fatalf("unigram fallback: %+v", result.Hits)
	}
}
