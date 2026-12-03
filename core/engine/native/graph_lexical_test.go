package native

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

const graphTestFact = "Memlane 使用 pnpm 管理依赖"

var graphSearchModes = []engine.SearchMode{engine.SearchModeGraph, engine.SearchModeHybrid}

func assertGraphFTSCount(t *testing.T, e *Engine, match string, want int) {
	t.Helper()
	var count int
	must(t, e.store.Reader().QueryRowContext(t.Context(), "SELECT count(*) FROM graph_fts WHERE graph_fts MATCH ?", match).Scan(&count))
	if count != want {
		t.Fatalf("graph_fts MATCH %q count = %d, want %d", match, count, want)
	}
}

func assertGraphFTSIntegrity(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), "INSERT INTO graph_fts(graph_fts) VALUES('integrity-check')"); err != nil {
		t.Fatalf("graph_fts integrity-check failed: %v", err)
	}
}

func assertNoLexicalGraphSeeds(t *testing.T, e *Engine, ds, query string) {
	t.Helper()
	compiled := CompileFTSQuery(query)
	read(t, e, func(tx *sql.Tx) error {
		seeds, err := aliasSeeds(t.Context(), tx, ds, query, compiled, true)
		if err != nil {
			return err
		}
		if len(seeds) != 0 {
			t.Fatalf("expected no alias seeds for %q, got %+v", query, seeds)
		}
		if compiled.Match != "" {
			ftsSeeds, ftsEdges, err := graphFTSMatchSeeds(t.Context(), tx, ds, compiled.Match, true, nil, nil, 10)
			if err != nil {
				return err
			}
			if len(ftsSeeds) != 0 || len(ftsEdges) != 0 {
				t.Fatalf("expected no graph_fts seeds for %q, got %d/%d", query, len(ftsSeeds), len(ftsEdges))
			}
		}
		return nil
	})
}

func seedGraphTestFact(t *testing.T, e *Engine, ds string, doc engine.IngestResult) {
	t.Helper()
	putRecallGraph(t, e, ds, doc, []EntityInput{
		{Name: "Memlane", Type: "project"},
		{Name: "pnpm", Type: "tool"},
	}, []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: graphTestFact}})
}

func assertGraphTestRecall(t *testing.T, out engine.SearchResult, docID string, wantFactSubstrings ...string) {
	t.Helper()
	if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == docID }) {
		t.Fatalf("expected document %q in hits: %+v", docID, out.Hits)
	}
	for _, want := range wantFactSubstrings {
		if out.GraphContext == nil || !slices.ContainsFunc(out.GraphContext.Facts, func(f engine.GraphSearchFact) bool {
			return strings.Contains(f.Text, want)
		}) {
			t.Fatalf("expected fact containing %q in graph context: %+v", want, out.GraphContext)
		}
	}
}

func TestGraphModesExpandFromDocumentTitleAcrossDefinesRelation(t *testing.T) {
	const ds = "project"
	const title = "provenancebridge"
	const fact = "Contract defines Permission"
	e := openTest(t, nil)
	docA := ingestDoc(t, e, ds, "Source wording", map[string]any{"title": title})
	docB := ingestDoc(t, e, ds, "Related details", nil)
	for _, doc := range []engine.IngestResult{docA, docB} {
		putRecallGraph(t, e, ds, doc,
			[]EntityInput{{Name: "Contract"}, {Name: "Permission"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "defines", FactText: fact}})
	}
	assertNoLexicalGraphSeeds(t, e, ds, title)
	scope := []engine.Scope{{DatasetID: ds}}
	direct := search(t, e, engine.SearchModeChunks, title, scope, engine.SearchFilters{})
	if len(direct.Hits) != 1 || direct.Hits[0].DocumentID != docA.DocumentID {
		t.Fatalf("title should match only the source document: %+v", direct.Hits)
	}
	for _, mode := range []engine.SearchMode{engine.SearchModeHybrid, engine.SearchModeGraph} {
		t.Run(string(mode), func(t *testing.T) {
			out := search(t, e, mode, title, scope, engine.SearchFilters{})
			if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == docB.DocumentID }) {
				t.Fatalf("one-hop document missing: %+v", out.Hits)
			}
			if out.GraphContext == nil || !slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: fact}) {
				t.Fatalf("defines fact missing: %+v", out.GraphContext)
			}
		})
	}
}
