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
