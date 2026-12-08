package native

import (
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
