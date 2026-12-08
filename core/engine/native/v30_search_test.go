package native

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

// B3: recall hits carry provenance (session_id/source_entry_ids) and a stable
// native_kind/source_type, and a distilled memory outranks a lexically denser raw
// QA chunk (control: with rawQAScorePrior=1.0 the raw chunk ranks first).
func TestV30SearchHitProvenanceAndRawQAPrior(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "Zephyr checksum rotation policy: rotate the zephyr checksum key in the storage runbook before every release cut and record the owner"})
	must(t, err)
	must(t, testError(db.ExecContext(ctx, `UPDATE memories SET session_id='sess-mem',source_message_ids_json='["entry-a"," entry-b ","entry-a"]' WHERE id=?`, doc.DocumentID)))
	legacy, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "zephyr legacy provenance"})
	must(t, err)
	must(t, testError(db.ExecContext(ctx, `UPDATE memories SET meta_json=json_set(meta_json,'$.source_entry_ids',json('["entry-legacy"]')) WHERE id=?`, legacy.DocumentID)))
	// A short raw QA chunk is lexically denser (higher BM25) than the distilled memory.
	qa, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureQA, IdempotencyKey: "qa-b3",
		SourceMeta: engine.SourceMeta{SessionID: "sess-qa"}, Content: map[string]any{"question": "zephyr checksum rotation?", "answer": "ok"}})
	must(t, err)

	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "zephyr checksum rotation", Mode: engine.SearchModeHybrid, Limit: 10})
	if err != nil || len(out.Hits) < 2 {
		t.Fatalf("search %+v %v", out, err)
	}
	byID := map[string]engine.SearchHit{}
	for i, hit := range out.Hits {
		byID[hit.DocumentID] = hit
		if i > 0 && out.Hits[i-1].Score < hit.Score {
			t.Fatalf("hits not sorted by descending score: %+v", out.Hits)
		}
	}
	mem, raw := byID[doc.DocumentID], byID[RawQADocPrefix+qa.EntryID]
	if out.Hits[0].DocumentID != doc.DocumentID || raw.Score >= mem.Score {
		t.Fatalf("distilled memory must outrank comparable raw QA: %+v", out.Hits)
	}
	if mem.SessionID != "sess-mem" || !slices.Equal(mem.SourceEntryIDs, []string{"entry-a", "entry-b"}) ||
		mem.SourceType != engine.SearchSourceMemory || mem.NativeKind == "" || mem.Metadata["native_kind"] != mem.NativeKind {
		t.Fatalf("memory provenance: %+v", mem)
	}
	if raw.SessionID != "sess-qa" || !slices.Equal(raw.SourceEntryIDs, []string{qa.EntryID}) ||
		raw.NativeKind != "qa" || raw.SourceType != engine.SearchSourceRawQA || raw.Metadata["native_kind"] != "qa" {
		t.Fatalf("raw QA provenance: %+v", raw)
	}

	out, err = e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "legacy provenance", Limit: 10})
	if err != nil || len(out.Hits) != 1 || !slices.Equal(out.Hits[0].SourceEntryIDs, []string{"entry-legacy"}) || out.Hits[0].SessionID != "" {
		t.Fatalf("legacy meta source ids: %+v %v", out, err)
	}
	wire, err := json.Marshal(out.Hits[0])
	must(t, err)
	for _, field := range []string{`"session_id":""`, `"source_entry_ids":["entry-legacy"]`, `"source_type":"memory"`, `"native_kind":`} {
		if !strings.Contains(string(wire), field) {
			t.Fatalf("wire %s missing %s", wire, field)
		}
	}
}

func TestSearchHitWireAlwaysHasProvenanceArrays(t *testing.T) {
	wire, err := json.Marshal([]engine.SearchHit{{DatasetID: "d", DocumentID: "x"}})
	must(t, err)
	if !strings.Contains(string(wire), `"session_id":""`) || !strings.Contains(string(wire), `"source_entry_ids":[]`) {
		t.Fatalf("wire = %s", wire)
	}
	var back []engine.SearchHit
	must(t, json.Unmarshal(wire, &back))
	if len(back) != 1 || back[0].DocumentID != "x" || back[0].SourceEntryIDs == nil {
		t.Fatalf("round trip = %+v", back)
	}
}

func TestDocumentIngestDefaultsEffectiveDateAndPreservesEmptySession(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	today := time.Now().Format(time.DateOnly)

	res, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:   scope,
		Kind:    engine.IngestKindDocument,
		Content: "direct doc without context_date or session",
	})
	must(t, err)
	var sessionID, effectiveDate string
	must(t, db.QueryRowContext(ctx, `SELECT session_id, effective_date FROM memories WHERE id=?`, res.DocumentID).Scan(&sessionID, &effectiveDate))
	if sessionID != "" || effectiveDate != today {
		t.Fatalf("direct doc row session_id=%q effective_date=%q, want empty session and %q", sessionID, effectiveDate, today)
	}

	explicit, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:      scope,
		Kind:       engine.IngestKindDocument,
		Content:    "direct doc with explicit date",
		SourceMeta: engine.SourceMeta{SessionID: "sess-1", ContextDate: "2026-04-05"},
	})
	must(t, err)
	must(t, db.QueryRowContext(ctx, `SELECT session_id, effective_date FROM memories WHERE id=?`, explicit.DocumentID).Scan(&sessionID, &effectiveDate))
	if sessionID != "sess-1" || effectiveDate != "2026-04-05" {
		t.Fatalf("explicit doc row session_id=%q effective_date=%q", sessionID, effectiveDate)
	}
}

// Anchor adoption prior: equal-BM25 active memories split by the capped
// multiplicative prior (1.05 / 1.10 / 1.15), a clearly stronger lexical match
// still wins over a weak adopted memory, and stale memories keep only 0.75.
func TestV30SearchAnchorAdoptionPrior(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	ingest := func(content string) string {
		t.Helper()
		res, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: content})
		must(t, err)
		return res.DocumentID
	}
	adopt := func(id string, sessions, edits int, state string) {
		t.Helper()
		must(t, testError(db.ExecContext(ctx, `UPDATE memories SET lifecycle_state=?,meta_json=json_set(meta_json,
			'$.recall_adopted_sessions',?,'$.recall_adopted_reads',?,'$.recall_adopted_edits',?) WHERE id=?`, state, sessions, sessions, edits, id)))
	}
	search := func(query string) map[string]engine.SearchHit {
		t.Helper()
		out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: query, Mode: engine.SearchModeHybrid, Limit: 10})
		must(t, err)
		byID := map[string]engine.SearchHit{}
		for _, hit := range out.Hits {
			byID[hit.DocumentID] = hit
		}
		return byID
	}
	near := func(got, want float64) bool { return got > want-1e-9 && got < want+1e-9 }
	plain, adopted := ingest("kestrel ledger compaction alpha"), ingest("kestrel ledger compaction bravo")
	hits := search("kestrel ledger compaction")
	base := hits[plain].Score
	if base <= 0 || hits[adopted].Score != base {
		t.Fatalf("control: equal BM25 expected, got %+v", hits)
	}
	for _, tc := range []struct {
		sessions, edits int
		factor          float64
	}{{1, 0, 1.05}, {2, 0, 1.10}, {1, 1, 1.10}, {5, 3, 1.15}, {0, 0, 1.0}} {
		adopt(adopted, tc.sessions, tc.edits, "active")
		hits = search("kestrel ledger compaction")
		if hits[plain].Score != base || !near(hits[adopted].Score, base*tc.factor) {
			t.Fatalf("sessions=%d edits=%d: plain %.6f adopted %.6f, want %.6f x %.2f", tc.sessions, tc.edits, hits[plain].Score, hits[adopted].Score, base, tc.factor)
		}
	}
	adopt(adopted, 2, 1, "active")
	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "kestrel ledger compaction", Limit: 10})
	must(t, err)
	if len(out.Hits) < 2 || out.Hits[0].DocumentID != adopted {
		t.Fatalf("adopted memory must rank first on an equal lexical match: %+v", out.Hits)
	}
	// Stale memories get no adoption boost, only the 0.75 factor.
	adopt(adopted, 2, 1, "stale")
	if hits = search("kestrel ledger compaction"); !near(hits[adopted].Score, base*0.75) {
		t.Fatalf("stale adopted score %.6f, want %.6f", hits[adopted].Score, base*0.75)
	}
	// A much stronger lexical match beats a weakly matching, maximally adopted
	// memory. Unrelated filler documents give the query terms a realistic IDF.
	for i := range 40 {
		ingest(fmt.Sprintf("filler note %d about storage rotation owners and release windows", i))
	}
	strong := ingest("zircon ladder zircon ladder")
	weak := ingest("zircon ladder appears once in this long runbook paragraph about unrelated storage rotation owners release cut windows and onboarding checklists for new maintainers")
	adopt(weak, 5, 3, "active")
	out, err = e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "zircon ladder", Limit: 10})
	must(t, err)
	t.Logf("strong %.4f weak %.4f", hitScore(out.Hits, strong), hitScore(out.Hits, weak))
	if len(out.Hits) < 2 || out.Hits[0].DocumentID != strong || out.Hits[1].DocumentID != weak {
		t.Fatalf("stronger lexical match must win over capped adoption: %+v", out.Hits)
	}
}

func hitScore(hits []engine.SearchHit, id string) float64 {
	for _, hit := range hits {
		if hit.DocumentID == id {
			return hit.Score
		}
	}
	return 0
}

// Regression test for graph-expansion nested-loop blowup: querying a high-frequency
// token (e.g. "gemma-2" expanding to "2") across hundreds of memories and edges must
// preserve exact 1-hop graph expansion semantics while staying fast (millisecond-scale).
func TestV30SearchGraphExpansionEquivalenceAndScale(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	ingestDoc := func(content string) (id, hash string) {
		t.Helper()
		res, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: content})
		must(t, err)
		must(t, db.QueryRowContext(ctx, `SELECT content_hash FROM memories WHERE id=?`, res.DocumentID).Scan(&hash))
		return res.DocumentID, hash
	}

	// Seed memories covering every graph expansion path:
	// - seedDoc matches "gemma-2" directly and backs anchorEdge (entA -> entB)
	// - hopDoc has no match for "gemma-2", only connected via hopEdge (entB -> entC)
	// - entMatchDoc has no match for "gemma-2", backed by entMatchEdge touching entity named "gemma-2"
	// - deadDoc backs a superseded edge that must never appear
	seedID, seedHash := ingestDoc("gemma-2 quantization rollout step 2")
	hopID, hopHash := ingestDoc("unmatched neighbor memory about tensor offload")
	entMatchID, entMatchHash := ingestDoc("unmatched entity-linked memory about cache warmup")
	deadID, deadHash := ingestDoc("unmatched superseded memory about legacy config")

	// Bulk filler memories matching "2" + bulk edges to reproduce the real-world scale
	// that caused >15s timeout before the CTE + CROSS JOIN rewrite.
	type docRef struct{ id, hash string }
	fillers := make([]docRef, 0, 220)
	for i := range 220 {
		id, hash := ingestDoc(fmt.Sprintf("release checklist item %d phase 2 verification notes", i))
		fillers = append(fillers, docRef{id: id, hash: hash})
	}

	tx, err := db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	repo := GraphEdgeRepo{}
	ent := func(name string) string {
		id, err := repo.upsertEntityTx(ctx, tx, scope.DatasetID, entityOutput{Name: name, Type: "Concept"})
		must(t, err)
		return id
	}
	entA := ent("AlphaNode")
	entB := ent("BetaHub")
	entC := ent("GammaLeaf")
	entGemma := ent("gemma-2")
	entWarmup := ent("WarmupTarget")

	for _, edge := range []GraphEdgeRecord{
		{ID: "edge-anchor", DatasetID: scope.DatasetID, SourceID: entA, TargetID: entB, Relation: "uses", Fact: "AlphaNode uses BetaHub", Sources: []GraphSource{{DocumentID: seedID, ContentHash: seedHash}}},
		{ID: "edge-hop", DatasetID: scope.DatasetID, SourceID: entB, TargetID: entC, Relation: "feeds", Fact: "BetaHub feeds GammaLeaf", Sources: []GraphSource{{DocumentID: hopID, ContentHash: hopHash}}},
		{ID: "edge-ent", DatasetID: scope.DatasetID, SourceID: entGemma, TargetID: entWarmup, Relation: "needs", Fact: "gemma-2 needs WarmupTarget", Sources: []GraphSource{{DocumentID: entMatchID, ContentHash: entMatchHash}}},
		{ID: "edge-dead", DatasetID: scope.DatasetID, SourceID: entB, TargetID: entWarmup, Relation: "old", Fact: "Superseded edge fact", Sources: []GraphSource{{DocumentID: deadID, ContentHash: deadHash}}},
	} {
		must(t, repo.UpsertEdgeSourcesTx(ctx, tx, edge))
	}
	must(t, testError(tx.ExecContext(ctx, `UPDATE graph_edges SET superseded_by='edge-hop' WHERE id='edge-dead'`)))
	// Add 140 unrelated edges across filler nodes to amplify join cost.
	for i := range 140 {
		src := ent(fmt.Sprintf("FillerSrc%d", i))
		dst := ent(fmt.Sprintf("FillerDst%d", i))
		doc := fillers[i%len(fillers)]
		must(t, repo.UpsertEdgeSourcesTx(ctx, tx, GraphEdgeRecord{
			ID:        fmt.Sprintf("edge-filler-%d", i),
			DatasetID: scope.DatasetID,
			SourceID:  src,
			TargetID:  dst,
			Relation:  "links",
			Fact:      fmt.Sprintf("FillerSrc%d links FillerDst%d", i, i),
			Sources:   []GraphSource{{DocumentID: doc.id, ContentHash: doc.hash}},
		}))
	}
	must(t, tx.Commit())

	started := time.Now()
	out, err := e.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{scope},
		Query:  "gemma-2",
		Mode:   engine.SearchModeHybrid,
		Limit:  300,
	})
	elapsed := time.Since(started)
	must(t, err)
	if elapsed > 2*time.Second {
		t.Fatalf("hybrid search for high-frequency query took %v, want <2s", elapsed)
	}
	byID := map[string]engine.SearchHit{}
	for _, h := range out.Hits {
		byID[h.DocumentID] = h
	}
	if _, ok := byID[seedID]; !ok {
		t.Fatalf("direct seed memory missing from hits")
	}
	if _, ok := byID[hopID]; !ok {
		t.Fatalf("1-hop graph-expanded neighbor memory missing from hits")
	}
	if _, ok := byID[entMatchID]; !ok {
		t.Fatalf("entity-matched graph memory missing from hits")
	}
	if _, ok := byID[deadID]; ok {
		t.Fatalf("superseded edge memory must not appear in hits")
	}
	if out.GraphContext == nil {
		t.Fatalf("expected GraphContext in hybrid mode")
	}
	var facts []string
	for _, f := range out.GraphContext.Facts {
		facts = append(facts, f.Text)
	}
	if !slices.Contains(facts, "BetaHub feeds GammaLeaf") {
		t.Fatalf("expected 1-hop graph fact in GraphContext, got %d facts", len(facts))
	}
	if slices.Contains(facts, "Superseded edge fact") {
		t.Fatalf("superseded edge fact leaked into GraphContext")
	}

	// Chunks mode must skip graph expansion completely.
	chunksOut, err := e.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{scope},
		Query:  "gemma-2",
		Mode:   engine.SearchModeChunks,
		Limit:  300,
	})
	must(t, err)
	for _, h := range chunksOut.Hits {
		if h.DocumentID == hopID || h.DocumentID == entMatchID {
			t.Fatalf("chunks mode must not return graph-only hit %s", h.DocumentID)
		}
	}

	// Graph() must also return active live edges and exclude superseded edges quickly.
	graphStarted := time.Now()
	graphOut, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	if time.Since(graphStarted) > 2*time.Second {
		t.Fatalf("Graph() took %v, want <2s", time.Since(graphStarted))
	}
	var edgeIDs []string
	for _, edge := range graphOut.Edges {
		edgeIDs = append(edgeIDs, edge.ID)
	}
	if !slices.Contains(edgeIDs, "edge-hop") || slices.Contains(edgeIDs, "edge-dead") {
		t.Fatalf("unexpected Graph() edges: has edge-hop=%v has edge-dead=%v", slices.Contains(edgeIDs, "edge-hop"), slices.Contains(edgeIDs, "edge-dead"))
	}
}

type eqpNode struct {
	id, parent int
	detail     string
}

func explainQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) []eqpNode {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	must(t, err)
	defer rows.Close()
	var plan []eqpNode
	for rows.Next() {
		var n eqpNode
		var notused int
		must(t, rows.Scan(&n.id, &n.parent, &notused, &n.detail))
		plan = append(plan, n)
	}
	must(t, rows.Err())
	if len(plan) == 0 {
		t.Fatalf("empty EXPLAIN QUERY PLAN")
	}
	return plan
}

func formatEQP(plan []eqpNode) string {
	var b strings.Builder
	for _, n := range plan {
		fmt.Fprintf(&b, "  id=%d parent=%d %s\n", n.id, n.parent, n.detail)
	}
	return b.String()
}

func assertSearchEQP(t *testing.T, label string, plan []eqpNode) {
	t.Helper()
	byID := make(map[int]eqpNode, len(plan))
	for _, n := range plan {
		byID[n.id] = n
	}
	hasAncestor := func(id int, prefix string) bool {
		for cur, ok := byID[id]; ok && cur.parent != 0; cur, ok = byID[cur.parent] {
			if p, exists := byID[cur.parent]; exists && strings.HasPrefix(p.detail, prefix) {
				return true
			}
		}
		return false
	}

	var sawMessagesPK, sawMemoriesID, sawAnchorSeed bool
	var anchorParentID int
	var anchorChildren []eqpNode
	for _, n := range plan {
		d := n.detail
		// 1. Never scan messages or walk idx_messages_* (e.g. idx_messages_entry_id).
		if strings.Contains(d, "idx_messages_") || strings.HasPrefix(d, "SCAN q") || strings.HasPrefix(d, "SCAN messages") {
			t.Fatalf("%s: forbidden messages scan %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if strings.HasPrefix(d, "SEARCH q ") || strings.HasPrefix(d, "SEARCH messages ") {
			if !strings.Contains(d, "INTEGER PRIMARY KEY (rowid=?)") {
				t.Fatalf("%s: messages lookup must use INTEGER PRIMARY KEY (rowid=?), got %q in plan:\n%s", label, d, formatEQP(plan))
			}
			sawMessagesPK = true
		}

		// 2. Never scan memories (alias m / seed) without id=?.
		if strings.HasPrefix(d, "SCAN m ") || d == "SCAN m" ||
			strings.HasPrefix(d, "SCAN seed ") || d == "SCAN seed" ||
			strings.HasPrefix(d, "SCAN memories") {
			t.Fatalf("%s: forbidden memories table scan %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if strings.HasPrefix(d, "SEARCH m ") || strings.HasPrefix(d, "SEARCH seed ") || strings.HasPrefix(d, "SEARCH memories ") {
			if !strings.Contains(d, "id=?") {
				t.Fatalf("%s: memories lookup must constrain id=?, got %q in plan:\n%s", label, d, formatEQP(plan))
			}
			if strings.HasPrefix(d, "SEARCH m ") {
				sawMemoriesID = true
			}
			if strings.HasPrefix(d, "SEARCH seed ") {
				sawAnchorSeed = true
			}
		}

		// 3. No correlated scalar subquery inside CO-ROUTINE candidates (prevents
		//    nested-loop graph expansion blowup). Outside candidates, only the
		//    json_each recallNodeSets predicate may exist and must never touch DB tables.
		if strings.HasPrefix(d, "CORRELATED SCALAR SUBQUERY") && hasAncestor(n.id, "CO-ROUTINE candidates") {
			t.Fatalf("%s: forbidden correlated scalar subquery inside candidates %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if hasAncestor(n.id, "CORRELATED SCALAR SUBQUERY") {
			for _, forbidden := range []string{"memories", "messages", "graph_edges", "graph_entities", "search_chunks", "search_fts", "SEARCH m ", "SEARCH seed ", "SEARCH q ", "SEARCH e ", "SEARCH anchor "} {
				if strings.Contains(d, forbidden) {
					t.Fatalf("%s: correlated scalar subquery touches table (%s) in %q:\n%s", label, forbidden, d, formatEQP(plan))
				}
			}
		}

		if d == "MATERIALIZE anchor_edges" {
			anchorParentID = n.id
		}
		if anchorParentID != 0 && n.parent == anchorParentID {
			anchorChildren = append(anchorChildren, n)
		}
	}

	if !sawMessagesPK {
		t.Fatalf("%s: expected messages INTEGER PRIMARY KEY lookup in plan:\n%s", label, formatEQP(plan))
	}
	if !sawMemoriesID {
		t.Fatalf("%s: expected memories id=? lookup in plan:\n%s", label, formatEQP(plan))
	}
	if !sawAnchorSeed || anchorParentID == 0 {
		t.Fatalf("%s: expected MATERIALIZE anchor_edges with seed id=? lookup in plan:\n%s", label, formatEQP(plan))
	}
	// 4. anchor_edges must filter via matched_edges / matched_memories LIST SUBQUERY
	//    before probing memories seed.
	seedIdx, listCountBeforeSeed := -1, 0
	for i, child := range anchorChildren {
		if strings.HasPrefix(child.detail, "SEARCH seed ") {
			seedIdx = i
			break
		}
		if strings.HasPrefix(child.detail, "LIST SUBQUERY") {
			listCountBeforeSeed++
		}
	}
	if seedIdx < 0 || listCountBeforeSeed < 2 {
		t.Fatalf("%s: anchor_edges must evaluate matched_edges and matched_memories filters before probing memories seed (seedIdx=%d, listCountBeforeSeed=%d) in plan:\n%s",
			label, seedIdx, listCountBeforeSeed, formatEQP(plan))
	}
}

func assertGraphEQP(t *testing.T, label string, plan []eqpNode) {
	t.Helper()
	byID := make(map[int]eqpNode, len(plan))
	for _, n := range plan {
		byID[n.id] = n
	}
	correlatedDepth := func(id int) int {
		depth := 0
		for cur, ok := byID[id]; ok; cur, ok = byID[cur.parent] {
			if strings.HasPrefix(cur.detail, "CORRELATED SCALAR SUBQUERY") {
				depth++
			}
			if cur.parent == 0 {
				break
			}
		}
		return depth
	}

	var sawMemoriesID, sawEdgesIndex bool
	for _, n := range plan {
		d := n.detail
		if strings.Contains(d, "idx_messages_") || strings.HasPrefix(d, "SCAN q") || strings.HasPrefix(d, "SCAN messages") {
			t.Fatalf("%s: forbidden messages scan %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if strings.HasPrefix(d, "SCAN m ") || d == "SCAN m" || strings.HasPrefix(d, "SCAN memories") {
			t.Fatalf("%s: forbidden memories scan %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if strings.HasPrefix(d, "SEARCH m ") || strings.HasPrefix(d, "SEARCH memories ") {
			if !strings.Contains(d, "id=?") {
				t.Fatalf("%s: memories lookup must constrain id=?, got %q in plan:\n%s", label, d, formatEQP(plan))
			}
			sawMemoriesID = true
		}
		if strings.HasPrefix(d, "SEARCH e USING INDEX idx_graph_edges_active_seq") {
			sawEdgesIndex = true
		}
		if correlatedDepth(n.id) > 1 {
			t.Fatalf("%s: forbidden multi-level CORRELATED SCALAR SUBQUERY %q in plan:\n%s", label, d, formatEQP(plan))
		}
	}
	if !sawMemoriesID {
		t.Fatalf("%s: expected memories id=? lookup in plan:\n%s", label, formatEQP(plan))
	}
	if !sawEdgesIndex {
		t.Fatalf("%s: expected graph_edges active_seq index scan in plan:\n%s", label, formatEQP(plan))
	}
}

// Regression guard for SQLite query plans on Search (chunks & hybrid) and Graph:
// verifies the exact production SQL never regresses to scanning messages
// (e.g. idx_messages_entry_id), scanning memories by dataset_id alone without
// id=?, probing anchor_edges seed memories before matched_memories filtering,
// or introducing multi-level correlated scalar subqueries.
func TestV30SearchAndGraphExplainQueryPlanGuard(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d", UserID: "u1"}
	otherScope := engine.Scope{DatasetID: "other", UserID: "u1"}
	must(t, testError(db.ExecContext(ctx, "INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('other','other','project','Other','','')")))

	type docRef struct{ id, hash string }
	docs := make([]docRef, 0, 24)
	for i := range 24 {
		res, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:      scope,
			Kind:       engine.IngestKindDocument,
			SourceMeta: engine.SourceMeta{SessionID: fmt.Sprintf("sess-%d", i%3)},
			Content:    fmt.Sprintf("eqp guard memory %d about quartz pipeline indexing", i),
		})
		must(t, err)
		var hash string
		must(t, db.QueryRowContext(ctx, `SELECT content_hash FROM memories WHERE id=?`, res.DocumentID).Scan(&hash))
		docs = append(docs, docRef{id: res.DocumentID, hash: hash})
	}
	otherDocRes, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:   otherScope,
		Kind:    engine.IngestKindDocument,
		Content: "other dataset memory for planner selectivity",
	})
	must(t, err)
	var otherDocHash string
	must(t, db.QueryRowContext(ctx, `SELECT content_hash FROM memories WHERE id=?`, otherDocRes.DocumentID).Scan(&otherDocHash))

	// Populate both capture_trace and capture_qa messages so idx_messages_entry_id
	// has realistic volume across kinds (the exact shape that triggers SQLite to
	// invert `matches JOIN messages` without CROSS JOIN).
	for i := range 60 {
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:          scope,
			Kind:           engine.IngestKindCaptureTrace,
			IdempotencyKey: fmt.Sprintf("trace-eqp-%d", i),
			SourceMeta:     engine.SourceMeta{SessionID: fmt.Sprintf("sess-%d", i%4)},
			Content:        map[string]any{"tool_name": "read", "status": "success", "seq": i},
		})
		must(t, err)
	}
	for i := range 16 {
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:          scope,
			Kind:           engine.IngestKindCaptureQA,
			IdempotencyKey: fmt.Sprintf("qa-eqp-%d", i),
			SourceMeta:     engine.SourceMeta{SessionID: fmt.Sprintf("sess-%d", i%4)},
			Content:        map[string]any{"question": fmt.Sprintf("quartz qa question %d", i), "answer": "detailed answer body"},
		})
		must(t, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	repo := GraphEdgeRepo{}
	for i := range 20 {
		src, err := repo.upsertEntityTx(ctx, tx, scope.DatasetID, entityOutput{Name: fmt.Sprintf("NodeSrc%d", i), Type: "Concept"})
		must(t, err)
		dst, err := repo.upsertEntityTx(ctx, tx, scope.DatasetID, entityOutput{Name: fmt.Sprintf("NodeDst%d", i), Type: "Concept"})
		must(t, err)
		doc := docs[i%len(docs)]
		must(t, repo.UpsertEdgeSourcesTx(ctx, tx, GraphEdgeRecord{
			ID:        fmt.Sprintf("edge-eqp-%d", i),
			DatasetID: scope.DatasetID,
			SourceID:  src,
			TargetID:  dst,
			Relation:  "relates",
			Fact:      fmt.Sprintf("NodeSrc%d relates NodeDst%d", i, i),
			Sources:   []GraphSource{{DocumentID: doc.id, ContentHash: doc.hash}},
		}))
	}
	for i := range 40 {
		src, err := repo.upsertEntityTx(ctx, tx, otherScope.DatasetID, entityOutput{Name: fmt.Sprintf("OtherSrc%d", i), Type: "Concept"})
		must(t, err)
		dst, err := repo.upsertEntityTx(ctx, tx, otherScope.DatasetID, entityOutput{Name: fmt.Sprintf("OtherDst%d", i), Type: "Concept"})
		must(t, err)
		must(t, repo.UpsertEdgeSourcesTx(ctx, tx, GraphEdgeRecord{
			ID:        fmt.Sprintf("edge-other-%d", i),
			DatasetID: otherScope.DatasetID,
			SourceID:  src,
			TargetID:  dst,
			Relation:  "links",
			Fact:      fmt.Sprintf("OtherSrc%d links OtherDst%d", i, i),
			Sources:   []GraphSource{{DocumentID: otherDocRes.DocumentID, ContentHash: otherDocHash}},
		}))
	}
	must(t, tx.Commit())

	checkPlans := func(phase string) {
		t.Helper()
		for _, mode := range []engine.SearchMode{engine.SearchModeChunks, engine.SearchModeHybrid} {
			for _, withCoverage := range []bool{false, true} {
				label := fmt.Sprintf("%s/search/mode=%s/coverage=%v", phase, mode, withCoverage)
				plan := explainQueryPlan(t, db, searchMatchSQL(withCoverage),
					`"quartz"`, scope.DatasetID, mode, scope.UserID, "", "[]", "[]")
				assertSearchEQP(t, label, plan)

				filteredLabel := label + "/filtered"
				filteredPlan := explainQueryPlan(t, db, searchMatchSQL(withCoverage),
					`"quartz"`, scope.DatasetID, mode, scope.UserID, "sess-0", `["memory","qa"]`, `["alpha"]`)
				assertSearchEQP(t, filteredLabel, filteredPlan)
			}
		}
		for _, filter := range []string{"", "NodeSrc"} {
			label := fmt.Sprintf("%s/graph/filter=%q", phase, filter)
			plan := explainQueryPlan(t, db, graphQuerySQL, scope.DatasetID, filter)
			assertGraphEQP(t, label, plan)
		}
	}

	checkPlans("before-analyze")
	must(t, testError(db.ExecContext(ctx, `ANALYZE`)))
	checkPlans("after-analyze")
}
