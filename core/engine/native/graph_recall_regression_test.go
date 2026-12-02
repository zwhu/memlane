package native

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	"modernc.org/sqlite"
)

func putRecallGraph(t *testing.T, e *Engine, ds string, doc engine.IngestResult, entities []EntityInput, edges []EdgeInput) {
	t.Helper()
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, doc.DocumentID, doc.ContentHash, entities, edges)
	})
}

func TestGraphCJKFallbackYieldsToSemanticAndDocumentSeeds(t *testing.T) {
	const query = "前端包工具"
	for _, path := range []string{"vector", "lexical-document"} {
		t.Run(path, func(t *testing.T) {
			const ds = "project"
			var embed Embedder
			if path == "vector" {
				embed = graphTestEmbedder("cjk-fallback", 4, func(text string) int {
					if text == query || text == graphTestFact {
						return 0
					}
					return 1
				})
			}
			e := openTest(t, embed)
			scope := engine.Scope{DatasetID: ds}
			distracting := ingestDoc(t, e, ds, "Unrelated notes", nil)
			var entities []EntityInput
			var edges []EdgeInput
			for i, form := range []string{"当前", "桌面端", "包装", "工程", "具体", "前任", "终端", "皮包", "员工", "家具", "前沿", "末端"} {
				entities = append(entities, EntityInput{Name: form}, EntityInput{Name: fmt.Sprintf("Bystander%d", i)})
				edges = append(edges, EdgeInput{Source: 2 * i, Target: 2*i + 1, Relationship: "mentions", FactText: form + " 情况"})
			}
			putRecallGraph(t, e, ds, distracting, entities, edges)
			compiled := CompileFTSQuery(query)
			assertGraphFTSCount(t, e, compiled.Match, 0)
			assertGraphFTSCount(t, e, compiled.FallbackMatch, 24)
			fallback := search(t, e, engine.SearchModeGraph, query, []engine.Scope{scope}, engine.SearchFilters{})
			if len(fallback.GraphContext.Entities) == 0 || len(fallback.GraphContext.Facts) == 0 {
				t.Fatalf("all earlier seed sources were empty but CJK fallback did not run: %+v", fallback.GraphContext)
			}

			body := "Project package notes"
			modes := graphSearchModes
			if path == "lexical-document" {
				body = query + "选型记录"
				modes = []engine.SearchMode{engine.SearchModeHybrid}
			}
			target := ingestDoc(t, e, ds, body, nil)
			seedGraphTestFact(t, e, ds, target)
			if embed != nil {
				// Keep distractor graph provenance while excluding direct chunk KNN hits.
				write(t, e, func(tx *sql.Tx) error {
					_, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, ds, distracting.DocumentID)
					return err
				})
				must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
			}
			for _, mode := range modes {
				out := search(t, e, mode, query, []engine.Scope{scope}, engine.SearchFilters{})
				assertGraphTestRecall(t, out, target.DocumentID, "pnpm")
				if len(out.Hits) != 1 || len(out.GraphContext.Facts) != 1 {
					t.Fatalf("%s leaked CJK fallback matches: hits=%+v graph=%+v", mode, out.Hits, out.GraphContext)
				}
			}
		})
	}
}

func TestGraphPreferredEdgesRequireSelectedEndpoint(t *testing.T) {
	const ds, query = "project", "crowdword"
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: ds}
	aliasDoc := ingestDoc(t, e, ds, "Alias reference", nil)
	var aliases []EntityInput
	for i := range 10 {
		aliases = append(aliases, EntityInput{Name: fmt.Sprintf("Named%d", i), Aliases: []string{query}})
	}
	putRecallGraph(t, e, ds, aliasDoc, aliases,
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Ordinary alias fact"}})
	target := ingestDoc(t, e, ds, "Exact fact reference", nil)
	putRecallGraph(t, e, ds, target, []EntityInput{{Name: "CrowdedSource"}, {Name: "CrowdedTarget"}},
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Exact crowdword fact"}})
	assertGraphFTSCount(t, e, CompileFTSQuery(query).Match, 11)

	out := search(t, e, engine.SearchModeHybrid, query, []engine.Scope{scope}, engine.SearchFilters{})
	if len(out.GraphContext.Entities) != 10 || len(out.GraphContext.Facts) != 1 ||
		out.GraphContext.Facts[0].Text != "Ordinary alias fact" || len(out.Hits) != 0 {
		t.Fatalf("unreachable preferred edge enabled alias-only chunk expansion: hits=%+v graph=%+v", out.Hits, out.GraphContext)
	}
}

func TestGraphPreferredEdgeAfterFullAliasSeeds(t *testing.T) {
	const ds, keyword = "project", "crowdword"
	const preferred = keyword + " identifies the original deployment plan with extra context"
	scope := engine.Scope{DatasetID: ds}
	filters := engine.SearchFilters{NodeSets: []string{"B"}}
	for _, backend := range []string{"graph_fts", "graph_vec"} {
		t.Run(backend, func(t *testing.T) {
			query := keyword
			var embed Embedder
			if backend == "graph_vec" {
				query = "semanticword"
				vectors := embedded("preferred-edge", 4)
				vectors.call = func(texts []string) ([][]float32, error) {
					result := make([][]float32, len(texts))
					for i, text := range texts {
						switch {
						case text == query || strings.HasPrefix(text, keyword+" "+keyword):
							result[i] = []float32{1, 0, 0, 0}
						case text == preferred:
							result[i] = []float32{0.8, 0.6, 0, 0}
						default:
							result[i] = []float32{0, 0, 1, 0}
						}
					}
					return result, nil
				}
				embed = vectors
			}
			e := openTest(t, embed)
			eligible := ingestDoc(t, e, ds, "Eligible source", map[string]any{"node_set": []string{"B"}})
			rejected := ingestDoc(t, e, ds, "Excluded source", map[string]any{"node_set": []string{"A"}})
			var entities []EntityInput
			for i := range 10 {
				entities = append(entities, EntityInput{
					Name: fmt.Sprintf("Named%d", i), Aliases: []string{query},
					Summary: "Reference for the names used throughout the deployment and operations notes",
				})
			}
			putRecallGraph(t, e, ds, eligible, entities,
				[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: preferred}})
			var distractors, neighbors []EdgeInput
			for i := range 24 {
				distractors = append(distractors, EdgeInput{Source: 0, Target: 1, Relationship: "uses",
					FactText: fmt.Sprintf("%s %s %s %d", keyword, keyword, keyword, i)})
				// Newer neighbors fill the per-seed expansion limit without a preferred match.
				neighbors = append(neighbors, EdgeInput{Source: 0, Target: 1, Relationship: "uses",
					FactText: fmt.Sprintf("Ordinary neighbor %d", i)})
			}
			putRecallGraph(t, e, ds, rejected, entities[:2], distractors)
			putRecallGraph(t, e, ds, eligible, entities[:2], neighbors)

			compiled := CompileFTSQuery(query)
			read(t, e, func(tx *sql.Tx) error {
				filter := makeRecallScope(scope, filters, engine.SearchModeGraph)
				seeds, err := scopedAliasSeeds(t.Context(), tx, ds, query, compiled, true, &filter)
				must(t, err)
				if len(seeds) != 10 {
					t.Fatalf("alias search returned %d seeds, want 10", len(seeds))
				}
				return nil
			})
			if embed == nil {
				var fact string
				must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT graph_vectors.text
 FROM graph_fts JOIN graph_vectors ON graph_fts.rowid=graph_vectors.id WHERE graph_fts MATCH ?
 ORDER BY bm25(graph_fts,8,1),graph_fts.rowid LIMIT 1 OFFSET 24`, compiled.Match).Scan(&fact))
				if fact != preferred {
					t.Fatalf("graph FTS candidate 25 = %q, want %q", fact, preferred)
				}
			} else {
				// Only the aliases match lexically, so the preferred fact must come from KNN.
				assertGraphFTSCount(t, e, compiled.Match, 10)
				must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
			}
			out := search(t, e, engine.SearchModeGraph, query, []engine.Scope{scope}, filters)
			if !slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: preferred}) {
				t.Fatalf("preferred fact missing after 24 rejected candidates: %+v", out.GraphContext.Facts)
			}
		})
	}
}

func TestGraphEligibleMatchBudgetWithSharedEndpoints(t *testing.T) {
	const ds, keyword = "project", "budgetword"
	embed := graphTestEmbedder("match-budget", 4, func(text string) int {
		if strings.HasPrefix(text, keyword) {
			return 0
		}
		return 1
	})
	e := openTest(t, embed)
	doc := ingestDoc(t, e, ds, "Fact source", nil)
	var facts []EdgeInput
	for i := range 200 {
		facts = append(facts, EdgeInput{Source: 0, Target: 1, Relationship: "uses", FactText: fmt.Sprintf("%s %d", keyword, i)})
	}
	putRecallGraph(t, e, ds, doc, []EntityInput{{Name: "Worker"}, {Name: "Queue"}}, facts)
	match := CompileFTSQuery(keyword).Match
	assertGraphFTSCount(t, e, match, 200)
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 256))
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vec_4 WHERE target_kind='edge'", 200)
	read(t, e, func(tx *sql.Tx) error {
		space, err := activeDatasetSpace(t.Context(), tx, ds)
		must(t, err)
		ftsSeeds, ftsEdges, err := graphFTSMatchSeeds(t.Context(), tx, ds, match, true, nil, nil, 10)
		must(t, err)
		vecSeeds, vecEdges, err := graphVectorSeeds(t.Context(), tx, ds, space.ID, []float32{1, 0, 0, 0}, true, nil, nil, 10)
		must(t, err)
		if len(ftsSeeds) != 2 || len(ftsEdges) != 24 || len(vecSeeds) != 2 || len(vecEdges) != 24 {
			t.Fatalf("want 2 seeds and 24 edges per search, got FTS %d/%d and vec %d/%d",
				len(ftsSeeds), len(ftsEdges), len(vecSeeds), len(vecEdges))
		}
		return nil
	})
}

func TestGraphRecallConflictOnlyEntity(t *testing.T) {
	const ds, name, fact = "project", "OldQueue", "Worker uses the original queue"
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: ds}
	oldDoc := ingestDoc(t, e, ds, "Original deployment", map[string]any{"node_set": []string{"ops"}})
	newDoc := ingestDoc(t, e, ds, "Current deployment", map[string]any{"node_set": []string{"ops"}})
	oldID := addConflictEdge(t, e, ds, oldDoc, "Worker", name, fact)
	newID := addConflictEdge(t, e, ds, newDoc, "Worker", "NewArchive", "Worker uses the new archive")
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, ds, []edgeSupersession{{Old: oldID, New: newID, Confidence: 1}})
	})

	for _, mode := range graphSearchModes {
		for _, filters := range []engine.SearchFilters{{}, {NodeSets: []string{"ops"}}} {
			out := search(t, e, mode, name, []engine.Scope{scope}, filters)
			graph := out.GraphContext
			if len(graph.Entities) != 1 || graph.Entities[0].Name != name ||
				!slices.Equal(graph.Conflicts, []engine.GraphSearchConflict{{DatasetID: ds, Text: fact}}) || len(graph.Facts) != 0 {
				t.Fatalf("%s with node sets %v lost the conflict-only entity: %+v", mode, filters.NodeSets, graph)
			}
		}
		out := search(t, e, mode, name, []engine.Scope{scope}, engine.SearchFilters{NodeSets: []string{"other"}})
		if len(out.GraphContext.Entities) != 0 || len(out.GraphContext.Conflicts) != 0 {
			t.Fatalf("%s recalled a conflict outside its node set: %+v", mode, out.GraphContext)
		}
	}
}

func TestGraphRecallFiltersBeforeCandidateLimit(t *testing.T) {
	const ds, keyword, semanticQuery = "project", "galaxynote", "semantic retrieval request"
	for _, tc := range []struct {
		source string
		count  int
	}{{"nodeset", 24}, {"nodeset", 120}, {"code", 24}} {
		for _, kind := range []string{"entity", "edge"} {
			t.Run(fmt.Sprintf("%s/%s/%d", tc.source, kind, tc.count), func(t *testing.T) {
				e := openTest(t, nil)
				scope := engine.Scope{DatasetID: ds}
				target := ingestDoc(t, e, ds, "Eligible source", map[string]any{"node_sets": []string{"B"}})
				var rejected engine.IngestResult
				var filters engine.SearchFilters
				if tc.source == "code" {
					root := t.TempDir()
					writeScannedFile(t, root, filepath.Join("nested", "example.go"), "package example\nfunc Sample() {}")
					runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: ds, RepoPath: root}, 1)
					must(t, e.store.Reader().QueryRow("SELECT id,content_hash FROM documents WHERE kind='code'").Scan(&rejected.DocumentID, &rejected.ContentHash))
				} else {
					rejected = ingestDoc(t, e, ds, "Excluded source", map[string]any{"node_set": "A"})
					filters.NodeSets = []string{"B"}
				}
				var entities []EntityInput
				var edges []EdgeInput
				for i := range tc.count {
					text := fmt.Sprintf("%s %s %s %d", keyword, keyword, keyword, i)
					if kind == "entity" {
						entities = append(entities, EntityInput{Name: fmt.Sprintf("Rejected%d", i), Summary: text})
					} else {
						edges = append(edges, EdgeInput{Source: 0, Target: 1, Relationship: "uses", FactText: text})
					}
				}
				targetText := keyword + " astronomy archives record a detailed view of distant star clusters"
				targetEntities := []EntityInput{{Name: "Eligible"}}
				var targetEdges []EdgeInput
				if kind == "entity" {
					targetEntities[0].Summary = targetText
				} else {
					entities = []EntityInput{{Name: "RejectedFrom"}, {Name: "RejectedTo"}}
					targetEntities = append(targetEntities, EntityInput{Name: "EligibleTo"})
					targetEdges = []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: targetText}}
				}
				putRecallGraph(t, e, ds, rejected, entities, edges)
				putRecallGraph(t, e, ds, target, targetEntities, targetEdges)
				match := CompileFTSQuery(keyword).Match
				var rank int
				must(t, e.store.Reader().QueryRowContext(t.Context(), `WITH scores AS MATERIALIZED (
 SELECT bm25(graph_fts,8,1) AS score, graph_fts.rowid AS id, graph_vectors.text
 FROM graph_fts JOIN graph_vectors ON graph_fts.rowid=graph_vectors.id WHERE graph_fts MATCH ?
 ), ranked AS (
 SELECT ROW_NUMBER() OVER (ORDER BY score,id) AS pos,text FROM scores
 )
 SELECT pos FROM ranked WHERE instr(text,?)>0`, match, targetText).Scan(&rank))
				if rank != tc.count+1 {
					t.Fatalf("eligible graph FTS rank = %d, want %d", rank, tc.count+1)
				}
				check := func(query string) {
					t.Helper()
					for _, mode := range graphSearchModes {
						out := search(t, e, mode, query, []engine.Scope{scope}, filters)
						wantEntities := []string{"Eligible"}
						if kind == "edge" {
							wantEntities = append(wantEntities, "EligibleTo")
							if len(out.GraphContext.Facts) != 1 || out.GraphContext.Facts[0].Text != targetText ||
								len(out.Hits) != 1 || out.Hits[0].DocumentID != target.DocumentID {
								t.Fatalf("%s %q lost eligible fact or leaked a source: %+v / %+v", mode, query, out.GraphContext, out.Hits)
							}
						}
						var names []string
						for _, entity := range out.GraphContext.Entities {
							names = append(names, entity.Name)
						}
						if !slices.Equal(names, wantEntities) {
							t.Fatalf("%s %q recalled %v, want %v", mode, query, names, wantEntities)
						}
					}
				}
				check(keyword)
				embed := graphTestEmbedder("eligible-candidates", 4, func(text string) int {
					if text == semanticQuery || strings.Contains(text, keyword) {
						return 0
					}
					return 3
				})
				encode := embed.call
				embed.call = func(texts []string) ([][]float32, error) {
					vectors, err := encode(texts)
					for i, text := range texts {
						if strings.Contains(text, targetText) {
							vectors[i][1] = 1
						}
					}
					return vectors, err
				}
				e.embedder = embed
				must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
				assertNoLexicalGraphSeeds(t, e, ds, semanticQuery)
				check(semanticQuery)
			})
		}
	}
}

func TestGraphFilteredStandaloneProvenance(t *testing.T) {
	const ds, alias, unique, semantic = "project", "shared-alias", "summarymarker", "conceptual retrieval"
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: ds}
	front := ingestDoc(t, e, ds, "Front reference", map[string]any{"node_set": []string{"frontend"}})
	back := ingestDoc(t, e, ds, "Back reference", map[string]any{"node_sets": []string{"backend"}})
	legacy := ingestDoc(t, e, ds, "Legacy reference", nil)
	putRecallGraph(t, e, ds, front, []EntityInput{{Name: "Front", Aliases: []string{alias}, Summary: "Front " + unique}}, nil)
	putRecallGraph(t, e, ds, back, []EntityInput{{Name: "Back", Aliases: []string{alias}, Summary: "Back " + unique}}, nil)
	putRecallGraph(t, e, ds, legacy, []EntityInput{{Name: "Legacy", Aliases: []string{alias}, Summary: "Legacy " + unique}}, nil)
	execSQL(t, e, "UPDATE documents SET metadata_json='{}' WHERE id=?", legacy.DocumentID)
	execSQL(t, e, "UPDATE documents SET session_id='front' WHERE id=?", front.DocumentID)
	// Give Front an incident edge whose own source fails the document filter.
	putRecallGraph(t, e, ds, back, []EntityInput{{Name: "Front"}, {Name: "BackNeighbor"}},
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Backend-only fact"}})
	write(t, e, func(tx *sql.Tx) error {
		_, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, ds, front.DocumentID)
		return err
	})
	filter := engine.SearchFilters{NodeSets: []string{"frontend"}, Kind: "knowledge", SessionID: "front"}
	read(t, e, func(tx *sql.Tx) error {
		recall := makeRecallScope(scope, filter, engine.SearchModeGraph)
		seeds, err := scopedAliasSeeds(t.Context(), tx, ds, alias, CompileFTSQuery(alias), true, &recall)
		if err == nil && (len(seeds) != 1 || seeds[0].Name != "Front" || !seeds[0].hasNonCodeStandalone) {
			t.Errorf("filtered aliases = %+v, want sourced front standalone", seeds)
		}
		return err
	})
	check := func(query string, filters engine.SearchFilters, want []string) {
		t.Helper()
		for _, mode := range graphSearchModes {
			out := search(t, e, mode, query, []engine.Scope{scope}, filters)
			var names []string
			for _, ent := range out.GraphContext.Entities {
				names = append(names, ent.Name)
			}
			slices.Sort(names)
			if !slices.Equal(names, want) || len(out.GraphContext.Facts) != 0 {
				t.Fatalf("%s %q with %+v: got entities %v and facts %+v, want entities %v", mode, query, filters, names, out.GraphContext.Facts, want)
			}
		}
	}
	check(unique, filter, []string{"Front"})
	check(alias, filter, []string{"Front"})
	check(unique, engine.SearchFilters{NodeSets: []string{"frontend"}, Kind: "common"}, nil)
	check(unique, engine.SearchFilters{NodeSets: []string{"frontend"}, SessionID: "different"}, nil)
	check(unique, engine.SearchFilters{NodeSets: []string{"frontend"}, SessionID: "different", IncludeSessionContext: true}, []string{"Front"})
	check(unique, engine.SearchFilters{NodeSets: []string{"uncategorized"}}, nil)
	// The same legacy entity is still eligible without document filters.
	read(t, e, func(tx *sql.Tx) error {
		seeds, err := aliasSeeds(t.Context(), tx, ds, alias, CompileFTSQuery(alias), true)
		if err == nil && !slices.ContainsFunc(seeds, func(seed aliasSeed) bool { return seed.Name == "Legacy" && seed.hasNonCodeStandalone }) {
			t.Errorf("legacy alias no longer qualifies: %+v", seeds)
		}
		return err
	})
	e.embedder = graphTestEmbedder("filtered-standalone", 4, func(text string) int {
		if text == semantic || strings.Contains(text, unique) {
			return 0
		}
		return 1
	})
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 32))
	assertNoLexicalGraphSeeds(t, e, ds, semantic)
	check(semantic, filter, []string{"Front"})
}

func TestLexicalDocGraphSeedsPastRepeatedChunks(t *testing.T) {
	const ds, query = "project", "bridgeword"
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: ds}
	long := ingestDoc(t, e, ds, query, nil)
	bridge := ingestDoc(t, e, ds, query+" "+strings.Repeat("extended context ", 20), nil)
	related := ingestDoc(t, e, ds, "Related reference", nil)
	write(t, e, func(tx *sql.Tx) error {
		for i := 1; i < 36; i++ {
			_, err := e.chunks.InsertTx(t.Context(), tx, ChunkRecord{DatasetID: ds, DocumentID: long.DocumentID,
				Kind: ChunkKindDirect, ChunkIndex: i, Text: query})
			if err != nil {
				return err
			}
		}
		return nil
	})
	seedGraphTestFact(t, e, ds, bridge)
	putRecallGraph(t, e, ds, related, []EntityInput{{Name: "pnpm", Type: "tool"}, {Name: "Lockfile"}},
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Lockfiles prevent drift"}})
	assertNoLexicalGraphSeeds(t, e, ds, query)
	read(t, e, func(tx *sql.Tx) error {
		filter := makeRecallScope(scope, engine.SearchFilters{}, engine.SearchModeHybrid)
		ids, err := ftsCandidates(t.Context(), tx, CompileFTSQuery(query), filter, 64)
		if err != nil {
			return err
		}
		var bridgeID int64
		if err := tx.QueryRow("SELECT id FROM chunks WHERE document_id=?", bridge.DocumentID).Scan(&bridgeID); err != nil {
			return err
		}
		if pos := slices.Index(ids, bridgeID); pos < 36 {
			t.Errorf("bridge index = %d, want it after 36 repeated chunks", pos)
		}
		return nil
	})
	out := search(t, e, engine.SearchModeHybrid, query, []engine.Scope{scope}, engine.SearchFilters{})
	assertGraphTestRecall(t, out, bridge.DocumentID, "pnpm")
	if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == related.DocumentID }) {
		t.Fatalf("bridge expansion did not return related document: %+v", out.Hits)
	}
}

func TestGraphHybridMultiDatasetPrefersDirectHitOnTie(t *testing.T) {
	const query = "resolvermarker"
	e := openTest(t, nil)
	direct := ingestDoc(t, e, "A", query+" report", nil)
	indirect := ingestDoc(t, e, "B", "Tool details", nil)
	fact := "Tool handles " + query
	addConflictEdge(t, e, "B", indirect, "Tool", "Dependency", fact)
	execSQL(t, e, "UPDATE documents SET updated_at=CASE dataset_id WHEN 'A' THEN '2026-11-01' ELSE '2026-12-01' END")
	if ids := lexicalIDs(t, e, "B", query); len(ids) != 0 {
		t.Fatalf("indirect document had direct lexical hits: %v", ids)
	}
	for _, limit := range []int{1, 2} {
		out, err := e.Search(t.Context(), engine.SearchRequest{
			Query: query, Mode: engine.SearchModeHybrid, Scopes: []engine.Scope{{DatasetID: "B"}, {DatasetID: "A"}}, Limit: limit,
		})
		must(t, err)
		if len(out.Hits) != limit || out.Hits[0].DocumentID != direct.DocumentID || !out.Hits[0].DirectMatch ||
			!slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: "B", Text: fact}) {
			t.Fatalf("limit %d did not prefer direct hit while recalling graph fact: %+v / %+v", limit, out.Hits, out.GraphContext)
		}
		if limit == 2 && (out.Hits[1].DocumentID != indirect.DocumentID || out.Hits[1].DirectMatch || out.Hits[0].Score != out.Hits[1].Score) {
			t.Fatalf("expected equally scored indirect hit second: %+v", out.Hits)
		}
		wire, err := json.Marshal(out.Hits)
		must(t, err)
		if strings.Contains(string(wire), "direct_match") || strings.Contains(string(wire), "DirectMatch") {
			t.Fatalf("internal ranking flag was serialized: %s", wire)
		}
		decoded := engine.SearchHit{DirectMatch: true}
		must(t, json.Unmarshal([]byte(`{"score":0.5,"direct_match":true,"DirectMatch":true}`), &decoded))
		if decoded.DirectMatch {
			t.Fatal("JSON unmarshal retained the internal ranking flag")
		}
	}
}

func TestGraphRecallRetainsProvenanceAfterFactQuota(t *testing.T) {
	const ds, query = "project", "provenancequota"
	e := openTest(t, nil)
	doc := ingestDoc(t, e, ds, "Selected source", map[string]any{"node_sets": []string{"B"}})
	var entities []EntityInput
	var edges []EdgeInput
	for i := range 3 {
		hub := len(entities)
		entities = append(entities, EntityInput{Name: fmt.Sprintf("Hub%d", i), Aliases: []string{query}})
		for j := range 20 {
			edges = append(edges, EdgeInput{Source: hub, Target: len(entities), Relationship: "uses", FactText: fmt.Sprintf("Reference %d-%d", i, j)})
			entities = append(entities, EntityInput{Name: fmt.Sprintf("Peer%d_%d", i, j)})
		}
	}
	putRecallGraph(t, e, ds, doc, entities, edges)
	putRecallGraph(t, e, ds, doc, []EntityInput{
		{Name: "LaterEdge", Aliases: []string{query}},
		{Name: "LaterPeer"},
		{Name: "LaterStandalone", Aliases: []string{query}},
	}, []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Late eligible fact"}})
	excluded := ingestDoc(t, e, ds, "Other source", map[string]any{"node_sets": []string{"A"}})
	putRecallGraph(t, e, ds, excluded, []EntityInput{
		{Name: "OtherEdge", Aliases: []string{query}},
		{Name: "OtherPeer"},
		{Name: "OtherStandalone", Aliases: []string{query}},
	}, []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "Other set fact"}})
	revoked := ingestDoc(t, e, ds, "Outdated source", nil)
	staleEntities := []EntityInput{{Name: "LaterEdge"}, {Name: "RevokedEdge", Aliases: []string{query}}}
	var staleEdges []EdgeInput
	// Without a document filter, these edges occupy the incident-edge window before source validation.
	for i := range 20 {
		staleEdges = append(staleEdges, EdgeInput{Source: 0, Target: 1, Relationship: "uses", FactText: fmt.Sprintf("Outdated fact %d", i)})
	}
	putRecallGraph(t, e, ds, revoked, staleEntities, staleEdges)
	execSQL(t, e, "UPDATE documents SET content_hash='different' WHERE id=?", revoked.DocumentID)
	execSQL(t, e, "UPDATE entities SET updated_at=CASE WHEN name LIKE 'Hub%' THEN '2026-12-02' ELSE '2026-12-01' END")

	for _, filters := range []engine.SearchFilters{{}, {NodeSets: []string{"B"}}} {
		for _, mode := range graphSearchModes {
			out := search(t, e, mode, query, []engine.Scope{{DatasetID: ds}}, filters)
			gc := out.GraphContext
			if len(gc.Facts)+len(gc.Conflicts) != 50 {
				t.Fatalf("%s with %+v: graph quota not filled (%d facts, %d conflicts)", mode, filters, len(gc.Facts), len(gc.Conflicts))
			}
			names := make(map[string]bool)
			for _, entity := range gc.Entities {
				names[entity.Name] = true
				if entity.Name == "LaterEdge" && len(entity.Edges) != 0 {
					t.Fatalf("late entity exceeded fact quota: %+v", entity)
				}
			}
			if !names["LaterEdge"] || !names["LaterStandalone"] || names["RevokedEdge"] ||
				(len(filters.NodeSets) > 0 && (names["OtherEdge"] || names["OtherStandalone"])) {
				t.Fatalf("%s with %+v: incorrect seed provenance: %v", mode, filters, names)
			}
		}
	}
}

func TestGraphSemanticRecallBeyondOverfetchWindow(t *testing.T) {
	const ds, entityQuery, edgeQuery = "project", "semanticalphaz", "semanticbetaz"
	const relatedFact, rankedFact = "Selected concept has an incident edge", "Selected relationship evidence"
	const conflict = "Selected older concept was replaced"
	embed := embedded("filtered-semantic-overfetch", 4)
	embed.call = func(texts []string) ([][]float32, error) {
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			switch {
			case text == entityQuery || strings.HasPrefix(text, "NoiseConcept"):
				vectors[i] = []float32{1, 0, 0, 0}
			case text == edgeQuery || strings.HasPrefix(text, "Noise relationship"):
				vectors[i] = []float32{0, 1, 0, 0}
			case strings.HasPrefix(text, "SelectedConcept ") || strings.HasPrefix(text, "SelectedStandalone ") || strings.HasPrefix(text, "SelectedConflict "):
				vectors[i] = []float32{0.8, 0, 0.6, 0}
			case text == rankedFact:
				vectors[i] = []float32{0, 0.8, 0.6, 0}
			default:
				vectors[i] = []float32{0, 0, 0, 1}
			}
		}
		return vectors, nil
	}
	e := openTest(t, nil)
	noise := ingestDoc(t, e, ds, "Distractor source", map[string]any{"node_sets": []string{"A"}})
	concept := ingestDoc(t, e, ds, "Selected entity source", map[string]any{"node_sets": []string{"B"}})
	relation := ingestDoc(t, e, ds, "Selected edge source", map[string]any{"node_sets": []string{"B"}})
	entities := []EntityInput{{Name: "NoiseHub"}}
	var edges []EdgeInput
	// Put eligible vectors beyond the old 4096 ceiling as well as the fast-path window.
	for i := range 4100 {
		entities = append(entities, EntityInput{Name: fmt.Sprintf("NoiseConcept%04d", i)})
		edges = append(edges, EdgeInput{Source: 0, Target: i + 1, Relationship: "uses", FactText: fmt.Sprintf("Noise relationship %04d", i)})
	}
	putRecallGraph(t, e, ds, noise, entities, edges)
	putRecallGraph(t, e, ds, concept, []EntityInput{{Name: "SelectedConcept"}, {Name: "ConceptPeer"}, {Name: "SelectedStandalone"}},
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: relatedFact}})
	putRecallGraph(t, e, ds, relation, []EntityInput{{Name: "RelationStart"}, {Name: "RelationEnd"}},
		[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: rankedFact}})
	oldID := addConflictEdge(t, e, ds, concept, "ConceptPeer", "SelectedConflict", conflict)
	newID := addConflictEdge(t, e, ds, concept, "ConceptPeer", "Replacement", "Selected replacement")
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, ds, []edgeSupersession{{Old: oldID, New: newID, Confidence: 1}})
	})

	e.embedder = embed
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
	for _, tc := range []struct {
		query, fact, doc string
		want             []string
	}{
		{entityQuery, relatedFact, concept.DocumentID, []string{"SelectedConcept", "SelectedStandalone", "SelectedConflict"}},
		{edgeQuery, rankedFact, relation.DocumentID, []string{"RelationStart", "RelationEnd"}},
	} {
		assertNoLexicalGraphSeeds(t, e, ds, tc.query)
		for _, mode := range graphSearchModes {
			out := search(t, e, mode, tc.query, []engine.Scope{{DatasetID: ds}}, engine.SearchFilters{NodeSets: []string{"B"}})
			if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == tc.doc }) ||
				!slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: tc.fact}) {
				t.Fatalf("%s missed eligible source or fact for %q: %+v", mode, tc.query, out)
			}
			for _, name := range tc.want {
				if !slices.ContainsFunc(out.GraphContext.Entities, func(entity engine.GraphSearchEntity) bool { return entity.Name == name }) {
					t.Fatalf("%s missed eligible %q beyond overfetch window: %+v", mode, name, out.GraphContext)
				}
			}
			if len(out.GraphContext.Facts) != 1 {
				t.Fatalf("%s admitted additional facts: %+v", mode, out.GraphContext.Facts)
			}
			if tc.query == entityQuery && !slices.Contains(out.GraphContext.Conflicts, engine.GraphSearchConflict{DatasetID: ds, Text: conflict}) {
				t.Fatalf("%s missed eligible conflict-only provenance: %+v", mode, out.GraphContext)
			}
		}
	}
}

func TestGraphFTSRecallBeyondGlobalWindow(t *testing.T) {
	const ds, query = "project", "scopedneedle"
	const fact = "Longer selected reference for " + query
	e := openTest(t, nil)
	noise := ingestDoc(t, e, ds, "Distractor source", map[string]any{"node_sets": []string{"A"}})
	target := ingestDoc(t, e, ds, "Selected source", map[string]any{"node_sets": []string{"B"}})
	var entities []EntityInput
	for i := range 300 {
		entities = append(entities, EntityInput{Name: fmt.Sprintf("Noise%d", i), Summary: strings.Repeat(query+" ", 4)})
	}
	putRecallGraph(t, e, ds, noise, entities, nil)
	putRecallGraph(t, e, ds, target, []EntityInput{
		{Name: "SelectedEntity", Summary: fact}, {Name: "Peer"},
	}, []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: fact}})
	entities = nil
	for i := range 725 {
		entities = append(entities, EntityInput{Name: fmt.Sprintf("Appendix%d", i), Summary: strings.Repeat("background ", 60) + query})
	}
	putRecallGraph(t, e, ds, noise, entities, nil)
	outOfBudget := ingestDoc(t, e, ds, "Late source", map[string]any{"node_sets": []string{"C"}})
	putRecallGraph(t, e, ds, outOfBudget, []EntityInput{{Name: "OutOfBudget", Summary: strings.Repeat("appendix ", 120) + query}}, nil)
	compiled := CompileFTSQuery(query)
	assertGraphFTSCount(t, e, compiled.Match, 1028)
	read(t, e, func(tx *sql.Tx) error {
		var rank int
		err := tx.QueryRowContext(t.Context(), `WITH ranked AS MATERIALIZED (
 SELECT rowid,bm25(graph_fts,8,1) AS score FROM graph_fts WHERE graph_fts MATCH ?
 ) SELECT min(position) FROM (
 SELECT rowid,ROW_NUMBER() OVER (ORDER BY score,rowid) AS position FROM ranked
 ) WHERE rowid IN (SELECT id FROM graph_vectors WHERE text=? OR text LIKE 'SelectedEntity%')`, compiled.Match, fact).Scan(&rank)
		if err == nil && rank != 301 {
			t.Errorf("first eligible B match is at %d, want 301", rank)
		}
		return err
	})
	for _, mode := range graphSearchModes {
		out := search(t, e, mode, query, []engine.Scope{{DatasetID: ds}}, engine.SearchFilters{NodeSets: []string{"B"}})
		if !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == target.DocumentID }) ||
			!slices.Equal(out.GraphContext.Facts, []engine.GraphSearchFact{{DatasetID: ds, Text: fact}}) || len(out.GraphContext.Entities) != 2 {
			t.Fatalf("%s did not isolate selected edge, entities and source: %+v", mode, out)
		}
		late := search(t, e, mode, query, []engine.Scope{{DatasetID: ds}}, engine.SearchFilters{NodeSets: []string{"C"}})
		if len(late.GraphContext.Entities) != 0 {
			t.Fatalf("%s recalled rows beyond scoped FTS budget: %+v", mode, late.GraphContext)
		}
	}
}

func graphTestQueryPlan(t *testing.T, tx *sql.Tx, query string, args ...any) string {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	must(t, err)
	plan, err := collectRows(rows, func(rows *sql.Rows) (string, error) {
		var id, parent, unused int
		var detail string
		err := rows.Scan(&id, &parent, &unused, &detail)
		return detail, err
	})
	must(t, err)
	return strings.Join(plan, "\n")
}

func TestGraphEntitySeedProvenanceScansDocumentsOnce(t *testing.T) {
	const ds = "project"
	e := openTest(t, nil)
	standalone := ingestDoc(t, e, ds, "Standalone source", nil)
	edgeDoc := ingestDoc(t, e, ds, "Edge source", nil)
	var singles, connected []EntityInput
	var edges []EdgeInput
	for i := range 24 {
		singles = append(singles, EntityInput{Name: fmt.Sprintf("Standalone%02d", i)})
		connected = append(connected, EntityInput{Name: fmt.Sprintf("Connected%02d", i)})
		if i%2 == 1 {
			edges = append(edges, EdgeInput{Source: i - 1, Target: i, Relationship: "links"})
		}
	}
	putRecallGraph(t, e, ds, standalone, singles, nil)
	putRecallGraph(t, e, ds, edgeDoc, connected, edges)

	entityIDs := func(prefix string) []string {
		t.Helper()
		rows, err := e.store.Reader().QueryContext(t.Context(), "SELECT id FROM entities WHERE name LIKE ? ORDER BY name", prefix+"%")
		must(t, err)
		ids, err := collectRows(rows, scanGraphID)
		must(t, err)
		return ids
	}
	singleIDs, edgeIDs := entityIDs("Standalone"), entityIDs("Connected")
	conn, err := e.store.Reader().Conn(t.Context())
	must(t, err)
	defer conn.Close()
	cachePages := func(reset bool) int {
		t.Helper()
		pages := 0
		must(t, conn.Raw(func(driver any) error {
			status := driver.(sqlite.DBStatus)
			for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
				count, _, err := status.Status(op, reset)
				if err != nil {
					return err
				}
				pages += count
			}
			return nil
		}))
		return pages
	}
	measure := func(ids []string, standalone bool) int {
		t.Helper()
		cachePages(true)
		tx, err := conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		must(t, err)
		defer tx.Rollback()
		seeds, err := orderedGraphEntitySeeds(t.Context(), tx, ds, ids, true, nil)
		must(t, err)
		if len(seeds) != len(ids) {
			t.Fatalf("resolved %d of %d candidates", len(seeds), len(ids))
		}
		for _, seed := range seeds {
			if seed.hasNonCodeStandalone != standalone {
				t.Fatalf("wrong provenance on %+v", seed)
			}
		}
		must(t, tx.Commit())
		return cachePages(false)
	}
	read(t, e, func(tx *sql.Tx) error {
		plan := graphTestQueryPlan(t, tx, graphEntitySeedsSQL(orderedGraphEntities, "", true, ""), jsonList(singleIDs), ds)
		for _, want := range []string{"MATERIALIZE standalone_entities", "MATERIALIZE edge_backed", "idx_docs_active", "idx_edges_src", "idx_edges_dst"} {
			if !strings.Contains(plan, want) {
				t.Errorf("query plan lacks %q:\n%s", want, plan)
			}
		}
		return nil
	})
	backedSmall := measure(edgeIDs, false)
	execSQL(t, e, `WITH RECURSIVE docs(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM docs WHERE i<998)
 INSERT INTO documents(id,dataset_id,kind,content,content_hash,metadata_json,created_at,updated_at)
 SELECT printf('scale-%d',i),?,'memory','body','hash',json_object('padding',?), '2026-11-01','2026-11-01' FROM docs`, ds, strings.Repeat("x", 1600))
	one, all, backed := measure(singleIDs[:1], true), measure(singleIDs, true), measure(edgeIDs, false)
	t.Logf("SQLite page accesses: 1 standalone = %d, 24 standalone = %d, 24 edge-backed with 2/1000 docs = %d/%d", one, all, backedSmall, backed)
	if all > 3*one || backed > backedSmall+200 {
		t.Fatalf("page accesses grew with repeated document scans: 1 standalone=%d, 24 standalone=%d, 24 edge-backed with 2/1000 docs=%d/%d",
			one, all, backedSmall, backed)
	}
}
