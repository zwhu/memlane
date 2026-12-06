package native

import (
	"encoding/json"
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
