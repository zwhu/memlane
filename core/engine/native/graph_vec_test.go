package native

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const (
	graphTestFact  = "Memlane 使用 pnpm 管理依赖"
	graphTestQuery = "前端依赖工具"
)

var graphSearchModes = []engine.SearchMode{engine.SearchModeGraph, engine.SearchModeHybrid}

func graphTestEmbedder(model string, dims int, coordinate func(string) int) *testEmbedder {
	embed := embedded(model, dims)
	embed.call = func(texts []string) ([][]float32, error) {
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			vectors[i] = make([]float32, dims)
			vectors[i][coordinate(text)] = float32(i + 3)
		}
		return vectors, nil
	}
	return embed
}

func seedGraphTestFact(t *testing.T, e *Engine, ds string, doc engine.IngestResult) {
	t.Helper()
	write(t, e, func(tx *sql.Tx) error {
		nodes := []EntityInput{{Name: "Memlane", Type: "project"}, {Name: "pnpm", Type: "tool", Aliases: []string{"Package Manager", "PNPM"}}}
		edges := []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: graphTestFact}}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, doc.DocumentID, doc.ContentHash, nodes, edges)
	})
}

func assertGraphTestRecall(t *testing.T, out engine.SearchResult, doc string, names ...string) {
	t.Helper()
	for _, name := range names {
		if !slices.ContainsFunc(out.GraphContext.Entities, func(ent engine.GraphSearchEntity) bool { return ent.Name == name }) {
			t.Fatalf("missing graph entity %q: %+v", name, out.GraphContext)
		}
	}
	if !slices.ContainsFunc(out.GraphContext.Facts, func(f engine.GraphSearchFact) bool { return strings.TrimSpace(f.Text) == graphTestFact }) {
		t.Fatalf("missing matching fact: %+v", out.GraphContext)
	}
	if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == doc }) {
		t.Fatalf("missing graph source document %s: %+v", doc, out.Hits)
	}
}

func TestGraphVectorSemanticRecall(t *testing.T) {
	const semanticOnlyQuery = "包件解算方案"
	for _, edgeOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "entity", true: "edge"}[edgeOnly], func(t *testing.T) {
			scope := engine.Scope{DatasetID: "project"}
			var calls atomic.Int64
			embed := graphTestEmbedder("semantic", 4, func(text string) int {
				switch {
				case text == graphTestQuery || text == semanticOnlyQuery:
					calls.Add(1)
					return 0
				case text == "家常烹饪做法":
					return 2
				case edgeOnly && text == graphTestFact:
					return 0
				case !edgeOnly && strings.HasPrefix(text, "pnpm (tool)"):
					return 0
				default:
					return 1
				}
			})
			e := openTest(t, embed)
			doc := ingestDoc(t, e, scope.DatasetID, graphTestFact, map[string]any{"node_set": []string{"frontend"}})
			if out := search(t, e, engine.SearchModeGraph, graphTestQuery, []engine.Scope{scope}, engine.SearchFilters{}); len(out.GraphContext.Entities) != 0 || calls.Load() != 0 {
				t.Fatalf("query embedded before graph vectors were available: calls=%d graph=%+v", calls.Load(), out.GraphContext)
			}
			seedGraphTestFact(t, e, scope.DatasetID, doc)
			other := ingestDoc(t, e, scope.DatasetID, "graphics rendering notes", map[string]any{"node_set": []string{"graphics"}})
			sibling := engine.Scope{DatasetID: "sibling"}
			ingestDoc(t, e, sibling.DatasetID, "notes from another dataset", nil)
			if edgeOnly {
				write(t, e, func(tx *sql.Tx) error {
					for group := range 4 {
						nodes := []EntityInput{{Name: "Memlane", Type: "project"}, {Name: "pnpm", Type: "tool"}}
						if group > 0 {
							nodes[0] = EntityInput{Name: fmt.Sprintf("Unrelated%d", group), Aliases: []string{graphTestQuery}}
						}
						var edges []EdgeInput
						for i := range 24 {
							edges = append(edges, EdgeInput{Source: 0, Target: 1, Relationship: "mentions", FactText: fmt.Sprintf("Distracting fact %d.%d", group, i)})
						}
						if err := UpsertEntitiesAndEdgesTx(t.Context(), tx, scope.DatasetID, other.DocumentID, other.ContentHash, nodes, edges); err != nil {
							return err
						}
					}
					return nil
				})
			}
			must(t, e.BackfillDatasetEmbeddings(t.Context(), scope.DatasetID, 128))
			assertNoLexicalGraphSeeds(t, e, scope.DatasetID, semanticOnlyQuery)
			if ids := lexicalIDs(t, e, scope.DatasetID, semanticOnlyQuery); len(ids) != 0 {
				t.Fatalf("semantic-only query matched chunk IDs %v", ids)
			}
			for _, mode := range graphSearchModes {
				before := calls.Load()
				out := search(t, e, mode, graphTestQuery, []engine.Scope{scope}, engine.SearchFilters{})
				names := []string{"pnpm"}
				if edgeOnly {
					names = append(names, "Memlane")
				}
				assertGraphTestRecall(t, out, doc.DocumentID, names...)
				if calls.Load()-before != 1 {
					t.Fatalf("mode %s made %d query embedding calls", mode, calls.Load()-before)
				}
				if edgeOnly && (len(out.GraphContext.Facts) != 50 || out.GraphContext.Facts[0].Text != graphTestFact) {
					t.Fatalf("preferred edge did not survive the fact budget: %+v", out.GraphContext.Facts)
				}
				if mode == engine.SearchModeGraph && !edgeOnly && len(out.Hits) != 1 {
					t.Fatalf("graph mode included a chunk-only neighbor: %+v", out.Hits)
				}
				filtered := search(t, e, mode, graphTestQuery, []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"frontend"}})
				assertGraphTestRecall(t, filtered, doc.DocumentID, names...)
				if len(filtered.Hits) != 1 || len(filtered.GraphContext.Facts) != 1 {
					t.Fatalf("node-set filter leaked unrelated sources: %+v", filtered)
				}
				excluded := search(t, e, mode, graphTestQuery, []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"absent"}})
				if len(excluded.Hits)+len(excluded.GraphContext.Facts)+len(excluded.GraphContext.Entities) != 0 {
					t.Fatalf("absent node-set filter leaked graph: %+v", excluded)
				}
				far := search(t, e, mode, "家常烹饪做法", []engine.Scope{scope}, engine.SearchFilters{})
				if len(far.GraphContext.Facts)+len(far.GraphContext.Entities) != 0 {
					t.Fatalf("orthogonal query selected graph seeds: %+v", far.GraphContext)
				}
				semanticOnly := search(t, e, mode, semanticOnlyQuery, []engine.Scope{scope}, engine.SearchFilters{})
				assertGraphTestRecall(t, semanticOnly, doc.DocumentID, "pnpm")
			}
			before := calls.Load()
			multi := search(t, e, engine.SearchModeHybrid, graphTestQuery, []engine.Scope{sibling, scope}, engine.SearchFilters{})
			assertGraphTestRecall(t, multi, doc.DocumentID, "pnpm")
			if calls.Load()-before != 1 {
				t.Fatalf("hybrid scopes did not reuse the query vector: %d calls", calls.Load()-before)
			}
		})
	}
}

func TestGraphVectorHybridKeepsExactMatchFirst(t *testing.T) {
	const query = "dependency resolver"
	const exactText = "dependency resolver configuration notes"
	embed := graphTestEmbedder("hybrid-ranking", 4, func(text string) int {
		switch text {
		case query, exactText, graphTestQuery, graphTestFact:
			return 0
		default:
			return 1
		}
	})
	e := openTest(t, embed)
	scope := engine.Scope{DatasetID: "project"}
	exact := ingestDoc(t, e, scope.DatasetID, exactText, nil)
	source := ingestDoc(t, e, scope.DatasetID, "Project tooling overview", nil)
	seedGraphTestFact(t, e, scope.DatasetID, source)
	must(t, e.BackfillDatasetEmbeddings(t.Context(), scope.DatasetID, 64))
	// The newer graph source wins the tie if the two ranking signals are reversed.
	execSQL(t, e, "UPDATE documents SET updated_at=CASE WHEN id=? THEN '2026-12-01' ELSE '2026-12-02' END WHERE dataset_id=?", exact.DocumentID, scope.DatasetID)

	for _, tc := range []struct {
		mode  engine.SearchMode
		query string
		first string
	}{
		{engine.SearchModeGraph, query, source.DocumentID},
		{engine.SearchModeHybrid, query, exact.DocumentID},
		{engine.SearchModeHybrid, graphTestQuery, source.DocumentID},
	} {
		out := search(t, e, tc.mode, tc.query, []engine.Scope{scope}, engine.SearchFilters{})
		assertGraphTestRecall(t, out, source.DocumentID, "pnpm")
		if out.Hits[0].DocumentID != tc.first {
			t.Fatalf("mode %s query %q: first hit should be %s, got %+v", tc.mode, tc.query, tc.first, out.Hits)
		}
	}
}

func TestGraphVectorAliasFallbackWithoutEmbedder(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "project"}
	doc := ingestDoc(t, e, scope.DatasetID, graphTestFact, nil)
	seedGraphTestFact(t, e, scope.DatasetID, doc)
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vectors WHERE vector_state='pending'", 3)
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM sqlite_schema WHERE name GLOB 'graph_vec_[0-9]*'", 0)
	for _, mode := range graphSearchModes {
		out := search(t, e, mode, "pnpm", []engine.Scope{scope}, engine.SearchFilters{})
		assertGraphTestRecall(t, out, doc.DocumentID, "pnpm")
	}
}

func assertNoLexicalGraphSeeds(t *testing.T, e *Engine, ds, query string) {
	t.Helper()
	read(t, e, func(tx *sql.Tx) error {
		compiled := CompileFTSQuery(query)
		aliases, err := aliasSeeds(t.Context(), tx, ds, query, compiled)
		if err != nil {
			return err
		}
		for _, match := range []string{compiled.Match, compiled.FallbackMatch} {
			seeds, edges, err := graphFTSMatchSeeds(t.Context(), tx, ds, match, false, nil, nil, 10)
			if err != nil {
				return err
			}
			if len(aliases)+len(seeds)+len(edges) != 0 {
				t.Errorf("%q has lexical graph matches: aliases=%+v FTS=%+v edges=%+v", query, aliases, seeds, edges)
			}
		}
		return nil
	})
}

func TestLexicalDocGraphSeedsQueryPlan(t *testing.T) {
	e := openTest(t, nil)
	read(t, e, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+lexicalDocGraphEdgesSQL(), "[1,2]", "project")
		if err != nil {
			return err
		}
		plan, err := collectRows(rows, func(rows *sql.Rows) (string, error) {
			var id, parent, unused int
			var detail string
			err := rows.Scan(&id, &parent, &unused, &detail)
			return detail, err
		})
		if err != nil {
			return err
		}
		joined := strings.Join(plan, "\n")
		for _, want := range []string{"MATERIALIZE docs", "SCAN r VIRTUAL TABLE", "SEARCH c USING INTEGER PRIMARY KEY", "idx_edge_sources_doc"} {
			if !strings.Contains(joined, want) {
				t.Errorf("query plan lacks %q:\n%s", want, joined)
			}
		}
		for _, detail := range plan {
			scanTarget, scan := strings.CutPrefix(detail, "SCAN ")
			table, _, _ := strings.Cut(scanTarget, " ")
			if strings.Contains(detail, "idx_chunks_doc") || scan && (table == "c" || table == "chunks") {
				t.Errorf("query plan scans chunks:\n%s", joined)
			}
		}
		return nil
	})
}

func TestGraphRecallFromLexicalDocumentWithoutEmbedder(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "project"}
	ds := scope.DatasetID
	origin := ingestDoc(t, e, ds, "避免依赖漂移，构建锁版防漂移，"+graphTestFact, map[string]any{"node_sets": []string{"frontend"}})
	seedGraphTestFact(t, e, ds, origin)
	const pitfall = "pnpm v9 踩过 lockfile 坑"
	related := ingestDoc(t, e, ds, pitfall, map[string]any{"node_sets": []string{"ci"}})
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, related.DocumentID, related.ContentHash,
			[]EntityInput{{Name: "pnpm", Type: "tool"}, {Name: "lockfile", Type: "concept"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "pitfall", FactText: pitfall}})
	})
	sibling := engine.Scope{DatasetID: "sibling"}
	ingestDoc(t, e, sibling.DatasetID, "unrelated notes", nil)
	root := t.TempDir()
	writeScannedFile(t, root, "private.go", "package private\nfunc PrivateHandler() { _ = \"构建锁版 依赖漂移 管理依赖\" }")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: ds, RepoPath: root}, 1)
	var code engine.IngestResult
	must(t, e.store.Reader().QueryRow("SELECT id,content_hash FROM documents WHERE kind='code'").Scan(&code.DocumentID, &code.ContentHash))
	const privateFact = "管理依赖的私有实现"
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, code.DocumentID, code.ContentHash,
			[]EntityInput{{Name: "Memlane", Type: "project"}, {Name: "PrivateStore", Summary: "管理依赖"}, {Name: "PrivateStandalone", Summary: "管理依赖"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "private", FactText: privateFact}})
	})
	assertGraphFTSCount(t, e, `"private handler"`, 0)
	assertGraphFTSCount(t, e, `"私有"`, 1)
	assertNoLexicalGraphSeeds(t, e, ds, "构建锁版")
	read(t, e, func(tx *sql.Tx) error {
		var codeChunk int64
		if err := tx.QueryRowContext(t.Context(), "SELECT id FROM chunks WHERE document_id=? AND kind='code' LIMIT 1", code.DocumentID).Scan(&codeChunk); err != nil {
			return err
		}
		seeds, err := lexicalDocGraphSeeds(t.Context(), tx, ds, []int64{codeChunk}, true, nil)
		if err == nil && len(seeds) != 0 {
			t.Errorf("explicit code chunk opened the document bridge: %+v", seeds)
		}
		return err
	})
	assertNoCode := func(out engine.SearchResult) {
		t.Helper()
		if slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == code.DocumentID }) ||
			slices.ContainsFunc(out.GraphContext.Entities, func(ent engine.GraphSearchEntity) bool { return strings.HasPrefix(ent.Name, "Private") }) {
			t.Fatalf("code document or entity in recall: hits=%+v graph=%+v", out.Hits, out.GraphContext)
		}
		for _, entity := range out.GraphContext.Entities {
			for _, edge := range entity.Edges {
				if edge.Relationship == "defines" || strings.HasPrefix(edge.Source, "Private") || strings.HasPrefix(edge.Target, "Private") {
					t.Fatalf("code edge in recall: %+v", edge)
				}
			}
		}
	}
	for _, scopes := range [][]engine.Scope{{scope}, {sibling, scope}} {
		for _, query := range []string{"依赖漂移", "构建锁版"} {
			out := search(t, e, engine.SearchModeHybrid, query, scopes, engine.SearchFilters{})
			assertGraphTestRecall(t, out, origin.DocumentID, "pnpm")
			assertNoCode(out)
			if len(out.Hits) != 2 || out.Hits[0].DocumentID != origin.DocumentID || out.Hits[1].DocumentID != related.DocumentID ||
				!slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: pitfall}) {
				t.Fatalf("%q with %d scopes: hits=%+v graph=%+v", query, len(scopes), out.Hits, out.GraphContext)
			}
		}
	}
	graphOnly := search(t, e, engine.SearchModeGraph, "构建锁版", []engine.Scope{scope}, engine.SearchFilters{})
	if len(graphOnly.GraphContext.Entities)+len(graphOnly.GraphContext.Facts) != 0 {
		t.Fatalf("graph mode followed lexical documents: %+v", graphOnly.GraphContext)
	}
	for _, tc := range []struct {
		mode  engine.SearchMode
		query string
	}{
		{engine.SearchModeHybrid, "构建锁版"},
		{engine.SearchModeHybrid, "管理依赖"},
		{engine.SearchModeGraph, "管理依赖"},
	} {
		out := search(t, e, tc.mode, tc.query, []engine.Scope{scope}, engine.SearchFilters{})
		assertNoCode(out)
		filtered := search(t, e, tc.mode, tc.query, []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"frontend"}})
		assertGraphTestRecall(t, filtered, origin.DocumentID, "pnpm")
		if len(filtered.Hits) != 1 || len(filtered.GraphContext.Facts) != 1 || len(filtered.GraphContext.Entities) != 2 ||
			len(filtered.GraphContext.Conflicts) != 0 {
			t.Fatalf("%s %q crossed NodeSets boundary: hits=%+v graph=%+v", tc.mode, tc.query, filtered.Hits, filtered.GraphContext)
		}
	}

	// A source from an earlier document version cannot open the document bridge.
	execSQL(t, e, "UPDATE edge_sources SET content_hash='stale' WHERE document_id=?", origin.DocumentID)
	stale := search(t, e, engine.SearchModeHybrid, "构建锁版", []engine.Scope{scope}, engine.SearchFilters{})
	if len(stale.Hits) != 1 || stale.Hits[0].DocumentID != origin.DocumentID ||
		len(stale.GraphContext.Entities)+len(stale.GraphContext.Facts) != 0 {
		t.Fatalf("stale source opened the document bridge: hits=%+v graph=%+v", stale.Hits, stale.GraphContext)
	}
}

func TestGraphLexicalDocumentSupportWithExistingAliasSeeds(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "project"}
	ds := scope.DatasetID
	origin := ingestDoc(t, e, ds, "frostproof build notes", nil)
	related := ingestDoc(t, e, ds, "retry strategy", nil)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, ds, origin.DocumentID, origin.ContentHash,
			[]EntityInput{{Name: "Planner", Aliases: []string{"frostproof"}}, {Name: "Dispatcher", Type: "component", Aliases: []string{"build"}}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "assigns", FactText: "task assignment"}})
	})
	addConflictEdge(t, e, ds, related, "Dispatcher", "Queue", "queue retries")
	out := search(t, e, engine.SearchModeHybrid, "frostproof build", []engine.Scope{scope}, engine.SearchFilters{})
	if len(out.Hits) != 2 || out.Hits[0].DocumentID != origin.DocumentID || out.Hits[1].DocumentID != related.DocumentID ||
		!slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: "queue retries"}) {
		t.Fatalf("alias overlap dropped lexical document support: hits=%+v graph=%+v", out.Hits, out.GraphContext)
	}
}

func TestGraphFTSPreferredEdgeWithoutEmbedder(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "project"}
	ds := scope.DatasetID
	doc := ingestDoc(t, e, ds, "Project tooling overview", map[string]any{"node_sets": []string{"frontend"}})
	seedGraphTestFact(t, e, ds, doc)
	other := ingestDoc(t, e, ds, "Other notes", nil)
	const query = "管理依赖"
	write(t, e, func(tx *sql.Tx) error {
		nodes := []EntityInput{{Name: "Memlane", Type: "project"}, {Name: "pnpm", Type: "tool"}}
		var edges []EdgeInput
		for i := range 24 {
			fact := fmt.Sprintf("Distracting fact %d: %s %s", i, query, strings.Repeat("miscellaneous ", 20))
			edges = append(edges, EdgeInput{Source: 0, Target: 1, Relationship: "mentions", FactText: fact})
		}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, other.DocumentID, other.ContentHash, nodes, edges)
	})
	if ids := lexicalIDs(t, e, ds, query); len(ids) != 0 {
		t.Fatalf("direct graph query unexpectedly matched chunks: %v", ids)
	}
	for _, mode := range graphSearchModes {
		out := search(t, e, mode, query, []engine.Scope{scope}, engine.SearchFilters{})
		assertGraphTestRecall(t, out, doc.DocumentID, "Memlane", "pnpm")
		if len(out.GraphContext.Facts) != 20 || out.GraphContext.Facts[0].Text != graphTestFact {
			t.Fatalf("%s: direct graph FTS edge did not survive the edge budget: %+v", mode, out.GraphContext.Facts)
		}
		excluded := search(t, e, mode, query, []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"absent"}})
		if len(excluded.Hits)+len(excluded.GraphContext.Entities)+len(excluded.GraphContext.Facts) != 0 {
			t.Fatalf("%s: direct graph FTS edge passed an unrelated NodeSet: %+v", mode, excluded.GraphContext)
		}
	}
	write(t, e, func(tx *sql.Tx) error {
		_, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, ds, doc.DocumentID)
		return err
	})
	for _, mode := range graphSearchModes {
		out := search(t, e, mode, query, []engine.Scope{scope}, engine.SearchFilters{})
		if len(out.GraphContext.Entities) != 2 || len(out.GraphContext.Facts) == 0 || out.GraphContext.Facts[0].Text != graphTestFact {
			t.Fatalf("%s: deleting the source chunks changed graph FTS recall: %+v", mode, out.GraphContext)
		}
	}
	read(t, e, func(tx *sql.Tx) error {
		filter := &recallScope{graphSourceOnly: true}
		seeds, edges, err := graphFTSMatchSeeds(t.Context(), tx, ds, CompileFTSQuery(query).Match, true, filter, nil, 10)
		if err != nil {
			return err
		}
		seen := make(map[string]bool, len(seeds))
		for _, seed := range seeds {
			seen[seed.ID] = true
		}
		docs, err := graphSearchWithPreferred(t.Context(), tx, ds, seeds, reachableGraphEdgeIDs(edges, seen), &engine.GraphSearchContext{}, filter)
		if err == nil && !slices.Contains(docs, doc.DocumentID) {
			t.Errorf("graph expansion lost the source document after chunk deletion: %v", docs)
		}
		return err
	})
}

func TestGraphFTSScopedRankingAndFallback(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "target"}
	target := ingestDoc(t, e, scope.DatasetID, "Local source", nil)
	other := ingestDoc(t, e, "other", "Other source", nil)
	write(t, e, func(tx *sql.Tx) error {
		var crowded []EntityInput
		for i := range 50 {
			crowded = append(crowded, EntityInput{Name: fmt.Sprintf("Distractor%d", i), Summary: "quasar quasar quasar"})
		}
		return UpsertEntitiesAndEdgesTx(ctx, tx, "other", other.DocumentID, other.ContentHash, crowded, nil)
	})
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, scope.DatasetID, target.DocumentID, target.ContentHash,
			[]EntityInput{{Name: "Target", Summary: "Quasar observations cover an extensive astronomical survey"}, {Name: "Fallback", Summary: "符"}}, nil)
	})
	assertMigrationValue(t, e.store.Reader(), `SELECT count(*) FROM (
 SELECT rowid FROM graph_fts WHERE graph_fts MATCH 'quasar' ORDER BY bm25(graph_fts,8,1),rowid LIMIT 48
 ) top JOIN graph_vectors g ON g.id=top.rowid WHERE g.dataset_id='target'`, 0)
	for _, tc := range []struct {
		query, name string
	}{
		{"quasar 符", "Target"},
		{"observatory 符", "Fallback"},
	} {
		out := search(t, e, engine.SearchModeGraph, tc.query, []engine.Scope{scope}, engine.SearchFilters{})
		if entities := out.GraphContext.Entities; len(entities) != 1 || entities[0].Name != tc.name {
			t.Fatalf("query %q selected %+v, want %s", tc.query, entities, tc.name)
		}
	}
}

func TestGraphVectorTextDedupAndReindex(t *testing.T) {
	ctx := t.Context()
	var lock sync.Mutex
	var batches [][]string
	embed := graphTestEmbedder("dedup", 4, func(string) int { return 0 })
	encode := embed.call
	embed.call = func(texts []string) ([][]float32, error) {
		lock.Lock()
		batches = append(batches, slices.Clone(texts))
		lock.Unlock()
		return encode(texts)
	}
	e := openTest(t, embed)
	const ds = "project"
	doc := ingestDoc(t, e, ds, "source", nil)
	entities := []EntityInput{
		{Name: "Memlane", Type: "project"},
		{Name: "pnpm", Type: "tool", Aliases: []string{"pnpm", "Zeta", "alpha", "Alpha"}, Summary: "Package tool obsolete"},
		{Name: "Worker", Type: "project"},
	}
	edges := []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: " Shared description "},
		{Source: 2, Target: 1, Relationship: "uses", FactText: "Shared description"}}
	upsert := func() {
		write(t, e, func(tx *sql.Tx) error {
			return UpsertEntitiesAndEdgesTx(ctx, tx, ds, doc.DocumentID, doc.ContentHash, entities, edges)
		})
	}
	upsert()
	must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	lock.Lock()
	got := slices.Clone(batches)
	lock.Unlock()
	if len(got) != 2 || len(got[1]) != 4 || !slices.Equal(got[1], uniqueStrings(got[1])) || got[1][3] != "Shared description" {
		t.Fatalf("embedding batches = %q", got)
	}
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", 5)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 5)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4 WHERE hex(embedding)='0000803F000000000000000000000000'", 5)
	const snapshot = "SELECT json_array(id,text,exact_tokens,fts_tokens,content_hash,vector_state,embedded_at,updated_at) FROM graph_vectors ORDER BY id"
	before := migrationStrings(t, reader, snapshot)
	assertMigrationValue(t, reader, "SELECT text FROM graph_vectors WHERE text LIKE 'pnpm%'", "pnpm (tool) | alpha, zeta | Package tool obsolete")
	upsert()
	if after := migrationStrings(t, reader, snapshot); after != before {
		t.Fatalf("unchanged upsert reset embedding receipts: %s", after)
	}
	assertGraphFTSIntegrity(t, e)
	assertGraphFTSCount(t, e, `"obsolete"`, 1)
	entities[1].Summary = "Updated package tool"
	upsert()
	assertMigrationValue(t, reader, `SELECT count(*) FROM graph_vectors WHERE text='pnpm (tool) | alpha, zeta | Updated package tool'
 AND vector_state='pending' AND embed_space_id IS NULL AND embed_content_hash='' AND embedded_at='' AND vector_error=''`, 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 4)
	assertGraphFTSIntegrity(t, e)
	assertGraphFTSCount(t, e, `"obsolete"`, 0)
	assertGraphFTSCount(t, e, `"updated package tool"`, 1)
	must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 5)
	assertGraphVectorIntegrity(t, e)
}

func assertGraphFTSIntegrity(t *testing.T, e *Engine) {
	t.Helper()
	execSQL(t, e, `INSERT INTO graph_fts(graph_fts) VALUES('integrity-check');
 INSERT INTO graph_fts(graph_fts,rank) VALUES('integrity-check',1);`)
}

func assertGraphFTSCount(t *testing.T, e *Engine, match string, want int) {
	t.Helper()
	var count int
	must(t, e.store.Reader().QueryRowContext(t.Context(), "SELECT count(*) FROM graph_fts WHERE graph_fts MATCH ?", match).Scan(&count))
	if count != want {
		t.Errorf("graph_fts MATCH %q returned %d rows, want %d", match, count, want)
	}
}

func assertGraphVectorIntegrity(t *testing.T, e *Engine) {
	t.Helper()
	assertGraphFTSIntegrity(t, e)
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE NOT "+activeGraphVectorSQL, 0)
	read(t, e, func(tx *sql.Tx) error {
		tables, err := dimensionVecTables(t.Context(), tx, "graph_vec_")
		if err != nil {
			return err
		}
		for _, table := range tables {
			var orphans int
			err := tx.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table+` v LEFT JOIN graph_vectors g
 ON g.dataset_id=v.dataset_id AND g.id=v.graph_vec_id AND g.target_kind=v.target_kind WHERE g.id IS NULL`).Scan(&orphans)
			if err != nil {
				return err
			}
			if orphans != 0 {
				t.Errorf("%s has %d orphan vectors", table, orphans)
			}
		}
		return nil
	})
}

func TestGraphVectorSupersessionRevivalPruneAndPurge(t *testing.T) {
	e := openTest(t, embedded("lifecycle", 4))
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "project"}
	ds := scope.DatasetID
	oldDoc := ingestDoc(t, e, ds, "old source", nil)
	newDoc := ingestDoc(t, e, ds, "new source", nil)
	oldID := addConflictEdge(t, e, ds, oldDoc, "Worker", "Queue", "uses old queue")
	newID := addConflictEdge(t, e, ds, newDoc, "Worker", "Archive", "uses new archive")
	must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	reader := e.store.Reader()
	var oldVectorID, newVectorID int64
	must(t, reader.QueryRowContext(ctx, "SELECT id FROM graph_vectors WHERE target_id=?", oldID).Scan(&oldVectorID))
	must(t, reader.QueryRowContext(ctx, "SELECT id FROM graph_vectors WHERE target_id=?", newID).Scan(&newVectorID))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 5)
	assertGraphFTSIntegrity(t, e)
	assertGraphFTSCount(t, e, `"uses old queue"`, 1)
	assertGraphFTSCount(t, e, `"uses new archive"`, 1)
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(ctx, tx, ds, []edgeSupersession{{Old: oldID, New: newID, Confidence: 1}})
	})
	assertMigrationValue(t, reader, fmt.Sprintf("SELECT count(*) FROM graph_vec_4 WHERE graph_vec_id=%d", oldVectorID), 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE target_kind='edge'", 1)
	assertGraphVectorIntegrity(t, e)
	assertGraphFTSCount(t, e, `"uses old queue"`, 0)
	assertGraphFTSCount(t, e, `"uses new archive"`, 1)

	must(t, e.DeleteItem(ctx, scope, newDoc.DocumentID))
	assertMigrationValue(t, reader, fmt.Sprintf("SELECT count(*) FROM graph_vec_4 WHERE graph_vec_id=%d", newVectorID), 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE target_kind='edge'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE superseded_by IS NOT NULL", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM entities WHERE name='Archive'", 0)
	assertGraphVectorIntegrity(t, e)
	assertGraphFTSCount(t, e, `"uses old queue"`, 1)
	assertGraphFTSCount(t, e, `"archive"`, 0)
	waitForIndexedGraphVectors(t, e, 3)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 3)
	assertMigrationValue(t, reader, fmt.Sprintf("SELECT count(*) FROM graph_vec_4 WHERE graph_vec_id=%d", oldVectorID), 0)

	must(t, e.DeleteItem(ctx, scope, oldDoc.DocumentID))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 0)
	assertGraphVectorIntegrity(t, e)
	assertGraphFTSCount(t, e, `"queue" OR "worker"`, 0)

	standalone := ingestDoc(t, e, ds, "standalone source", nil)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, ds, standalone.DocumentID, standalone.ContentHash, []EntityInput{{Name: "Standalone"}}, nil)
	})
	must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 1)
	assertGraphFTSCount(t, e, `"standalone"`, 1)
	// Remove the separate chunks foreign key so this only exercises graph_vectors.
	write(t, e, func(tx *sql.Tx) error {
		_, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, standalone.DocumentID)
		return err
	})
	assertMigrationValue(t, reader, "SELECT count(*) FROM chunks", 0)
	_, err := e.store.Writer().ExecContext(ctx, "DELETE FROM datasets WHERE id=?", ds)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("raw dataset delete did not hit FK RESTRICT: %v", err)
	}
	must(t, e.PurgeDataset(ctx, ds))
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 0)
	assertGraphVectorIntegrity(t, e)
	assertGraphFTSCount(t, e, `"standalone"`, 0)
}

func TestGraphVectorDeleteWithoutRevivalDoesNotWakeBackfill(t *testing.T) {
	var calls atomic.Int64
	embed := graphTestEmbedder("delete", 4, func(string) int { return 0 })
	encode := embed.call
	embed.call = func(texts []string) ([][]float32, error) {
		calls.Add(1)
		return encode(texts)
	}
	e := openTest(t, embed)
	scope := engine.Scope{DatasetID: "project"}
	removed := ingestDoc(t, e, scope.DatasetID, "Obsolete notes", nil)
	retained := ingestDoc(t, e, scope.DatasetID, graphTestFact, nil)
	addConflictEdge(t, e, scope.DatasetID, removed, "Worker", "Queue", "Old queue relationship")
	seedGraphTestFact(t, e, scope.DatasetID, retained)
	before := calls.Load()
	must(t, e.DeleteItem(t.Context(), scope, removed.DocumentID))

	// A scheduled job either remains registered or has already called the embedder.
	e.bgMu.Lock()
	_, scheduled := e.bgJobs[scope.DatasetID]
	extraCalls := calls.Load() - before
	e.bgMu.Unlock()
	if scheduled || extraCalls != 0 {
		t.Fatalf("delete without revival: backfill scheduled=%t, extra embedding calls=%d", scheduled, extraCalls)
	}
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vectors WHERE vector_state='pending'", 3)
}

func TestGraphVectorSpaceSwitchKeepsOtherPartitions(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), NativeDBFilename)
	e, err := Open(ctx, Config{DBPath: path, Embedder: embedded("space-a", 4)})
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	for _, ds := range []string{"switching", "retained"} {
		doc := ingestDoc(t, e, ds, graphTestFact, nil)
		seedGraphTestFact(t, e, ds, doc)
		must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	}
	original := migrationStrings(t, e.store.Reader(), "SELECT json_array(graph_vec_id,hex(embedding)) FROM graph_vec_4 WHERE dataset_id='retained' ORDER BY graph_vec_id")
	// Set the new space before reopening with a matching provider. The retained dataset
	// stays on its original space for the targeted backfill.
	target := embedded("space-b", 8)
	write(t, e, func(tx *sql.Tx) error {
		_, err := ensureSpaceTx(ctx, tx, "switching", target.Info())
		return err
	})
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vec_4 WHERE dataset_id='switching'", 0)
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vectors WHERE dataset_id='switching' AND vector_state='stale' AND embed_space_id IS NULL AND embed_content_hash='' AND embedded_at=''", 3)
	must(t, e.Close())
	// Give the second engine only the embedder used by the targeted backfill, so
	// startup reconciliation does not switch all ready datasets in this test.
	e, err = Open(ctx, Config{DBPath: path})
	must(t, err)
	e.embedder = target
	must(t, e.BackfillDatasetEmbeddings(ctx, "switching", 1))
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_8 WHERE dataset_id='switching'", 3)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_8 WHERE dataset_id='retained'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4 WHERE dataset_id='switching'", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM datasets WHERE embed_backfill_state='ready'", 2)
	if got := migrationStrings(t, reader, "SELECT json_array(graph_vec_id,hex(embedding)) FROM graph_vec_4 WHERE dataset_id='retained' ORDER BY graph_vec_id"); got != original {
		t.Fatalf("unrelated dataset vectors changed: %s", got)
	}
	assertGraphVectorIntegrity(t, e)
	must(t, e.PurgeDataset(ctx, "switching"))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_8", 0)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 3)
	assertGraphVectorIntegrity(t, e)
}

func TestGraphVectorCodeIsolation(t *testing.T) {
	embed := graphTestEmbedder("isolation", 4, func(text string) int {
		if text == graphTestQuery || strings.HasPrefix(text, "Private") ||
			strings.HasPrefix(text, "pnpm (tool)") || text == graphTestFact {
			return 0
		}
		return 1
	})
	e := openTest(t, embed)
	scope := engine.Scope{DatasetID: "mixed"}
	memory := ingestDoc(t, e, scope.DatasetID, graphTestFact, nil)
	seedGraphTestFact(t, e, scope.DatasetID, memory)
	root := t.TempDir()
	writeScannedFile(t, root, "private.go", "package private\nfunc PrivateHandler() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: scope.DatasetID, RepoPath: root}, 1)
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM entities WHERE entity_type IN ('CodeFile','Symbol')", 2)
	assertMigrationValue(t, reader, "SELECT count(*) FROM edges WHERE rel='defines'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors", 3)
	var code engine.IngestResult
	must(t, reader.QueryRow("SELECT id,content_hash FROM documents WHERE kind='code'").Scan(&code.DocumentID, &code.ContentHash))
	addConflictEdge(t, e, scope.DatasetID, code, "PrivateComponent", "PrivateStore", "Private relation")
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, scope.DatasetID, code.DocumentID, code.ContentHash, []EntityInput{{Name: "PrivateStandalone"}}, nil)
	})
	must(t, e.BackfillDatasetEmbeddings(t.Context(), scope.DatasetID, 64))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND text LIKE 'Private%'", 4)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 7)
	for _, mode := range graphSearchModes {
		for _, query := range []string{graphTestQuery, "PrivateStandalone"} {
			out := search(t, e, mode, query, []engine.Scope{scope}, engine.SearchFilters{})
			assertGraphTestRecall(t, out, memory.DocumentID, "pnpm")
			if len(out.GraphContext.Facts) != 1 || len(out.GraphContext.Conflicts) != 0 ||
				slices.ContainsFunc(out.GraphContext.Entities, func(ent engine.GraphSearchEntity) bool { return strings.HasPrefix(ent.Name, "Private") }) ||
				len(out.Hits) != 1 || out.Hits[0].DocumentID == code.DocumentID {
				t.Fatalf("code source leaked into %s recall: %+v graph=%+v", mode, out, out.GraphContext)
			}
		}
	}
}

func TestGraphVectorBackfillFailureAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name, state, datasetState string
		cause                     error
	}{
		{"offline", "embed_unavailable", "degraded_fts", ErrEmbedderUnavailable},
		{"invalid", "embed_failed", "building", errors.New("embedding rejected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fail atomic.Bool
			var calls atomic.Int64
			embed := graphTestEmbedder("failure", 4, func(string) int { return 0 })
			encode := embed.call
			embed.call = func(texts []string) ([][]float32, error) {
				if calls.Add(1) > 1 && fail.Load() {
					return nil, tc.cause
				}
				return encode(texts)
			}
			e := openTest(t, nil)
			ds := "project"
			doc := ingestDoc(t, e, ds, graphTestFact, nil)
			seedGraphTestFact(t, e, ds, doc)
			e.embedder = embed
			fail.Store(true)
			expectError(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64), tc.cause)
			if tc.name == "offline" && calls.Load() != 2 {
				t.Fatalf("unavailable provider received %d calls, want one chunk and one graph batch", calls.Load())
			}
			reader := e.store.Reader()
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='"+tc.state+"' AND vector_error<>''", 3)
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE embed_space_id IS NULL AND embed_content_hash=''", 3)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", tc.datasetState)
			assertMigrationValue(t, reader, "SELECT embed_last_error FROM datasets", tc.cause.Error())
			assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE name='graph_vec_4'", 0)
			fail.Store(false)
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 3)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
			assertGraphVectorIntegrity(t, e)
		})
	}
}

func waitForIndexedGraphVectors(t *testing.T, e *Engine, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var indexed int
		err := e.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed'").Scan(&indexed)
		if err == nil && indexed == count {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("background backfill indexed %d graph vectors, want %d (last error %v)", indexed, count, err)
		case <-ticker.C:
		}
	}
}

func TestGraphVectorDocumentExtractSchedulesBackfill(t *testing.T) {
	embed := graphTestEmbedder("extract", 4, func(text string) int {
		if text == "embedded storage technology" || strings.HasPrefix(text, "SQLite (") {
			return 0
		}
		return 1
	})
	e := openSlice2(t, Config{StorePath: t.TempDir(), Embedder: embed,
		Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
			return "{" + graphJSON("") + "}", nil
		}),
	})
	scope := engine.Scope{DatasetID: "project"}
	doc := ingestDoc(t, e, scope.DatasetID, "Store uses SQLite.", nil)
	out, err := e.Extract(t.Context(), engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}})
	must(t, err)
	if !slices.Equal(out.TouchedDocIDs, []string{doc.DocumentID}) {
		t.Fatalf("extraction touched %v", out.TouchedDocIDs)
	}
	waitForIndexedGraphVectors(t, e, 3)
	got := search(t, e, engine.SearchModeGraph, "embedded storage technology", []engine.Scope{scope}, engine.SearchFilters{})
	if len(got.GraphContext.Facts) != 1 || got.GraphContext.Facts[0].Text != "Store uses SQLite." || len(got.Hits) != 1 || got.Hits[0].DocumentID != doc.DocumentID {
		t.Fatalf("extracted graph was not semantically searchable: %+v graph=%+v", got, got.GraphContext)
	}
}

func TestGraphVectorRejectsStaleReceipts(t *testing.T) {
	ctx := t.Context()
	e := openTest(t, embedded("stale-receipt", 4))
	ds := "project"
	doc := ingestDoc(t, e, ds, "source", nil)
	entities := []EntityInput{{Name: "Worker", Summary: "Earlier description"}, {Name: "Queue"}}
	edges := []EdgeInput{{Source: 0, Target: 1, Relationship: "uses"}}
	upsert := func() {
		write(t, e, func(tx *sql.Tx) error {
			return UpsertEntitiesAndEdgesTx(ctx, tx, ds, doc.DocumentID, doc.ContentHash, entities, edges)
		})
	}
	upsert()
	var batch []graphVectorRow
	var space EmbeddingSpaceInfo
	read(t, e, func(tx *sql.Tx) error {
		var err error
		space, err = activeDatasetSpace(ctx, tx, ds)
		if err != nil {
			return err
		}
		batch, err = readGraphEmbeddingRows(ctx, tx, ds, space.ID, 64)
		return err
	})
	vectors, err := e.embedGraphVectors(ctx, batch, space)
	must(t, err)
	entities[0].Summary = "Current description"
	upsert()
	// Simulate a raw SQL edit that bypasses the graph writer while encoding is in flight.
	execSQL(t, e, "UPDATE edges SET rel='defines' WHERE rel='uses'")
	write(t, e, func(tx *sql.Tx) error {
		return writeGraphEmbeddings(ctx, tx, batch, space.ID, vectors)
	})
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE text='Queue (concept)' AND vector_state='indexed'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE text='Worker (concept) | Current description' AND vector_state='pending'", 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE text='Worker uses Queue' AND vector_state='pending'", 1)
	must(t, e.BackfillDatasetEmbeddings(ctx, ds, 64))
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 2)
}
