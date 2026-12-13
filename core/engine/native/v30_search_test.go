package native

import (
	"database/sql"
	"encoding/json"
	"errors"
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

	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "zephyr checksum rotation", Mode: engine.SearchModeChunks, Limit: 10})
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
		out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: query, Mode: engine.SearchModeChunks, Limit: 10})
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

func TestV31SearchRichMetadataAndSupersededQAFlag(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	qa, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-meta-1",
		SourceMeta:     engine.SourceMeta{SessionID: "sess-meta"},
		Content:        map[string]any{"question": "How does quartz rotation work?", "answer": "Use v1 rotation token."},
	})
	must(t, err)

	memID := publishProofLesson(t, e, "2026-04-01", lessonOutput{
		Title:         "Quartz rotation policy",
		Statement:     "Quartz rotation uses v1 token in core/gateway/hooks.go.",
		WhyLearned:    "Session QA",
		Type:          "state",
		StateKey:      "quartz_rotation",
		Sources:       []string{qa.EntryID},
		SourcePhrases: []SourcePhrase{{EntryID: qa.EntryID, Role: "assistant", Phrase: "Use v1 rotation token."}},
	})
	must(t, testError(db.ExecContext(ctx, `UPDATE memories SET code_anchors_json='[{"path":"core/gateway/hooks.go","blob_sha":"0123456789abcdef0123456789abcdef01234567"}]' WHERE id=?`, memID)))

	// Before supersede: memory carries effective_date, code_anchors, source_phrases; raw QA has no superseded flag.
	out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "quartz rotation", Mode: engine.SearchModeChunks, Limit: 10})
	must(t, err)
	byID := map[string]engine.SearchHit{}
	for _, h := range out.Hits {
		byID[h.DocumentID] = h
	}
	memHit, ok := byID[memID]
	if !ok {
		t.Fatalf("missing memory hit %s in %+v", memID, out.Hits)
	}
	if memHit.Metadata["effective_date"] != "2026-04-01" {
		t.Fatalf("effective_date = %v, want 2026-04-01", memHit.Metadata["effective_date"])
	}
	anchors, _ := memHit.Metadata["code_anchors"].([]string)
	if !slices.Equal(anchors, []string{"core/gateway/hooks.go"}) {
		t.Fatalf("code_anchors = %#v, want [core/gateway/hooks.go]", memHit.Metadata["code_anchors"])
	}
	phrases, _ := memHit.Metadata["source_phrases"].([]string)
	if !slices.Equal(phrases, []string{"Use v1 rotation token."}) {
		t.Fatalf("source_phrases = %#v, want [Use v1 rotation token.]", memHit.Metadata["source_phrases"])
	}
	qaHit, ok := byID[RawQADocPrefix+qa.EntryID]
	if !ok {
		t.Fatalf("missing qa hit in %+v", out.Hits)
	}
	if _, exists := qaHit.Metadata["superseded_memory_exists"]; exists {
		t.Fatalf("superseded_memory_exists should not be set before supersede: %+v", qaHit.Metadata)
	}

	// Supersede the memory and verify raw QA hit now carries superseded_memory_exists=true.
	publishProofLesson(t, e, "2026-04-02", lessonOutput{
		Title:      "Quartz rotation policy v2",
		Statement:  "Quartz rotation upgraded to v2 token.",
		WhyLearned: "Upgraded",
		Type:       "state",
		StateKey:   "quartz_rotation",
		Sources:    []string{"other-entry"},
	})
	qaOnly, err := e.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{scope},
		Query:   "v1 rotation token",
		Mode:    engine.SearchModeChunks,
		Filters: engine.SearchFilters{Kind: "raw_doc"},
		Limit:   10,
	})
	must(t, err)
	if len(qaOnly.Hits) != 1 || qaOnly.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID {
		t.Fatalf("qaOnly = %+v", qaOnly.Hits)
	}
	if qaOnly.Hits[0].Metadata["superseded_memory_exists"] != true {
		t.Fatalf("expected superseded_memory_exists=true on raw QA hit, got %+v", qaOnly.Hits[0].Metadata)
	}
}

func TestV31RawQATraceEnrichmentSearch(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	// Trace in the same turn edits go.mod and surfaces a specific error code.
	_, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureTrace,
		IdempotencyKey: "trace-enrich-1",
		SourceMeta:     engine.SourceMeta{SessionID: "sess-enrich"},
		Content: map[string]any{
			"tool_name": "edit_file",
			"method_params": map[string]any{
				"file_path": "go.mod",
			},
			"method_return_value": map[string]any{
				"error_message": "ERR_GOMOD_CHECKSUM_MISMATCH: go 1.27.4 toolchain required\nstack line 2",
			},
		},
	})
	must(t, err)

	// QA text itself does not mention go.mod or ERR_GOMOD_CHECKSUM_MISMATCH.
	qa, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          scope,
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-enrich-1",
		SourceMeta:     engine.SourceMeta{SessionID: "sess-enrich"},
		Content:        map[string]any{"question": "Did the dependency bump finish?", "answer": "Yes, updated and verified."},
	})
	must(t, err)

	// L2 raw_qa search finds the QA chunk via enriched trace file path & error code.
	for _, query := range []string{"go.mod", "ERR_GOMOD_CHECKSUM_MISMATCH"} {
		out, err := e.Search(ctx, engine.SearchRequest{
			Scopes:  []engine.Scope{scope},
			Query:   query,
			Mode:    engine.SearchModeChunks,
			Filters: engine.SearchFilters{Kind: "raw_doc"},
			Limit:   5,
		})
		must(t, err)
		if len(out.Hits) != 1 || out.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID {
			t.Fatalf("enriched raw_qa search for %q: got %+v, want %s", query, out.Hits, RawQADocPrefix+qa.EntryID)
		}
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
	var sawMessagesPK, sawMemoriesID bool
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

		// 2. Never scan memories (alias m) without id=?.
		if strings.HasPrefix(d, "SCAN m ") || d == "SCAN m" || strings.HasPrefix(d, "SCAN memories") {
			t.Fatalf("%s: forbidden memories table scan %q in plan:\n%s", label, d, formatEQP(plan))
		}
		if strings.HasPrefix(d, "SEARCH m ") || strings.HasPrefix(d, "SEARCH memories ") {
			if !strings.Contains(d, "id=?") {
				t.Fatalf("%s: memories lookup must constrain id=?, got %q in plan:\n%s", label, d, formatEQP(plan))
			}
			sawMemoriesID = true
		}
	}

	if !sawMessagesPK {
		t.Fatalf("%s: expected messages INTEGER PRIMARY KEY lookup in plan:\n%s", label, formatEQP(plan))
	}
	if !sawMemoriesID {
		t.Fatalf("%s: expected memories id=? lookup in plan:\n%s", label, formatEQP(plan))
	}
}

// Regression guard for SQLite query plans on Search: verifies the exact
// production SQL never regresses to scanning messages (e.g. idx_messages_entry_id)
// or scanning memories by dataset_id alone without id=?.
func TestV30SearchExplainQueryPlanGuard(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d", UserID: "u1"}
	otherScope := engine.Scope{DatasetID: "other", UserID: "u1"}
	must(t, testError(db.ExecContext(ctx, "INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('other','other','project','Other','','')")))

	for i := range 24 {
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:      scope,
			Kind:       engine.IngestKindDocument,
			SourceMeta: engine.SourceMeta{SessionID: fmt.Sprintf("sess-%d", i%3)},
			Content:    fmt.Sprintf("eqp guard memory %d about quartz pipeline indexing", i),
		})
		must(t, err)
	}
	_, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:   otherScope,
		Kind:    engine.IngestKindDocument,
		Content: "other dataset memory for planner selectivity",
	})
	must(t, err)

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

	checkPlans := func(phase string) {
		t.Helper()
		for _, withCoverage := range []bool{false, true} {
			label := fmt.Sprintf("%s/search/coverage=%v", phase, withCoverage)
			plan := explainQueryPlan(t, db, searchMatchSQL(withCoverage, false),
				`"quartz"`, scope.DatasetID, scope.UserID, "", "[]", "[]")
			assertSearchEQP(t, label, plan)

			filteredLabel := label + "/filtered"
			filteredPlan := explainQueryPlan(t, db, searchMatchSQL(withCoverage, true),
				`"quartz"`, scope.DatasetID, scope.UserID, "sess-0", `["memory","qa"]`, `["alpha"]`)
			assertSearchEQP(t, filteredLabel, filteredPlan)
		}
	}

	checkPlans("before-analyze")
	must(t, testError(db.ExecContext(ctx, `ANALYZE`)))
	checkPlans("after-analyze")
}

func TestStrictHookRelevanceDomainPlusGenericQualifier(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	ollamaID := publishProofLesson(t, e, "2026-04-01", lessonOutput{
		Title:      "Ollama 超时配置",
		Statement:  "本地 Ollama 超时阈值需要设置为 120 秒以覆盖冷启动加载。",
		WhyLearned: "Avoid timeout on cold start",
		Type:       "convention",
	})
	mygoID := publishProofLesson(t, e, "2026-04-01", lessonOutput{
		Title:      "MyGo 配置说明",
		Statement:  "MyGo 配置通过 runtime.json 注入窗口尺寸和字体缩放。",
		WhyLearned: "Desktop config",
		Type:       "convention",
	})

	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{query: "Ollama 超时", wantID: ollamaID},
		{query: "MyGo 配置", wantID: mygoID},
	} {
		out, err := e.Search(ctx, engine.SearchRequest{
			Scopes:  []engine.Scope{scope},
			Query:   tc.query,
			Mode:    engine.SearchModeChunks,
			Limit:   5,
			Filters: engine.SearchFilters{StrictHookRelevance: true},
		})
		must(t, err)
		if len(out.Hits) == 0 || out.Hits[0].DocumentID != tc.wantID {
			t.Fatalf("strict L1 query %q: want %s at rank 1, got %+v", tc.query, tc.wantID, out.Hits)
		}
	}

	// Single-word generic qualifier alone must still produce 0 hits.
	for _, generic := range []string{"超时", "配置", "error", "status"} {
		out, err := e.Search(ctx, engine.SearchRequest{
			Scopes:  []engine.Scope{scope},
			Query:   generic,
			Mode:    engine.SearchModeChunks,
			Limit:   5,
			Filters: engine.SearchFilters{StrictHookRelevance: true},
		})
		must(t, err)
		if len(out.Hits) != 0 {
			t.Fatalf("generic query %q unexpectedly hit: %+v", generic, out.Hits)
		}
	}
}

func TestStrictHookRelevanceSmallCorpusChineseIDFCollapse(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	// Simulate a new project with 1 session of 3 QAs + 1 extracted memory all sharing "发布通道".
	for i := range 3 {
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:          scope,
			Kind:           engine.IngestKindCaptureQA,
			IdempotencyKey: fmt.Sprintf("qa-channel-%d", i),
			SourceMeta:     engine.SourceMeta{SessionID: "sess-1"},
			Content: map[string]any{
				"question": fmt.Sprintf("发布通道第 %d 轮确认什么？", i+1),
				"answer":   "发布通道已经切换成 canary 灰度通道。",
			},
		})
		must(t, err)
	}
	memID := publishProofLesson(t, e, "2026-04-01", lessonOutput{
		Title:      "发布通道已切换成 canary",
		Statement:  "当前发布通道已经切换成 canary 灰度通道进行内测验证。",
		WhyLearned: "Release channel decision",
		Type:       "state",
		StateKey:   "release:channel",
	})

	// Second session asks a natural Chinese question with no ASCII strong anchor.
	out, err := e.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{scope},
		Query:   "发布通道现在切换成什么了",
		Mode:    engine.SearchModeChunks,
		Limit:   5,
		Filters: engine.SearchFilters{StrictHookRelevance: true},
	})
	must(t, err)
	if len(out.Hits) == 0 || out.Hits[0].DocumentID != memID {
		t.Fatalf("small-corpus Chinese L1 query failed (IDF collapse): want %s at rank 1, got %+v", memID, out.Hits)
	}
}

func TestHistoricalArchiveOnlyQASearchAndGetItem(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()

	seedImportedRow := func(entryID, sessionID, userID, auxKind, origin, question, answer string, indexFTS bool) int64 {
		t.Helper()
		payload, err := marshalJSON(map[string]any{
			"content": map[string]any{
				"question":   question,
				"answer":     answer,
				"session_id": sessionID,
				"agent_id":   "codex",
			},
			"source_meta": map[string]any{
				"session_id":   sessionID,
				"context_date": "2026-12-02",
			},
		})
		must(t, err)
		metaMap := map[string]any{
			"message_id":   "msg-" + sessionID,
			"content_hash": contentHash(payload),
		}
		if origin != "" {
			metaMap["capture_origin"] = origin
		}
		metaJSON, err := marshalJSON(metaMap)
		must(t, err)

		var rowID int64
		tx, err := db.BeginTx(ctx, nil)
		must(t, err)
		err = tx.QueryRowContext(ctx, `INSERT INTO messages(
			entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,
			payload_json,meta_json,event_at,updated_at
		) VALUES(?,?,?,'d','d',?,'codex',?,'capture_qa','archive_only','available',?,'saved','not_required',?,?,'2026-12-02T10:00:00Z','2026-12-02T10:00:00Z')
		RETURNING row_id`,
			entryID, "ck-"+sessionID, "idem-"+sessionID, sessionID, userID, auxKind, payload, metaJSON,
		).Scan(&rowID)
		must(t, err)
		if indexFTS {
			must(t, engine.InsertQASearchChunksTx(ctx, tx, "d", rowID, question, answer, "2026-12-02T10:00:00.000000000Z"))
		}
		must(t, tx.Commit())
		return rowID
	}

	// 1. Top-level historical archive_only QA + btw historical archive_only QA (indexed).
	seedImportedRow("lh_top00000000000000000000000001", "sess-top", "local_history", "", engine.CaptureOriginHistoryImport,
		"How did we configure ZstdArchiveWindowBudget in the historical rollout?",
		"We set ZstdArchiveWindowBudget to 64 MiB for streaming replay.", true)
	seedImportedRow("lh_btw00000000000000000000000002", "sess-btw", "local_history", "", engine.CaptureOriginHistoryImport,
		"Quick /btw check on ZstdArchiveWindowBudget side effect?",
		"Side chat confirmed ZstdArchiveWindowBudget leaves WAL untouched.", true)

	// 2. Auxiliary codex_title row (even if accidentally indexed, search & GetItem must exclude auxiliary_kind<>'').
	seedImportedRow("lh_aux00000000000000000000000003", "sess-aux", "local_history", "codex_title", engine.CaptureOriginHistoryImport,
		"Generate title for ZstdArchiveWindowBudget",
		"ZstdArchiveWindowBudget title", true)

	// 3. Non-btw subagent row (entry_id='', 0 search_chunks).
	seedImportedRow("", "sess-subagent", "local_history", "", engine.CaptureOriginHistoryImport,
		"Subagent worker internal ZstdArchiveWindowBudget scratch",
		"Worker scratchpad output", false)

	// Search with empty UserID (standard desktop / hook scope) AND with non-empty UUID UserID (MCP agent with PrincipalID).
	for _, scope := range []engine.Scope{
		{DatasetID: "d", UserID: ""},
		{DatasetID: "d", UserID: "550e8400-e29b-41d4-a716-446655440000"},
	} {
		res, err := e.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{scope},
			Query:  "ZstdArchiveWindowBudget",
			Mode:   engine.SearchModeChunks,
			Limit:  10,
		})
		must(t, err)
		var gotIDs []string
		for _, h := range res.Hits {
			gotIDs = append(gotIDs, h.DocumentID)
			if h.SourceType != engine.SearchSourceRawQA {
				t.Fatalf("scope %+v hit %s SourceType = %q, want %q", scope, h.DocumentID, h.SourceType, engine.SearchSourceRawQA)
			}
		}
		if len(gotIDs) != 2 || !slices.Contains(gotIDs, "rawqa:lh_top00000000000000000000000001") || !slices.Contains(gotIDs, "rawqa:lh_btw00000000000000000000000002") {
			t.Fatalf("scope %+v got hits %v, want top-level + btw historical QAs only", scope, gotIDs)
		}

		item, err := e.GetItem(ctx, scope, "rawqa:lh_top00000000000000000000000001")
		must(t, err)
		if !strings.Contains(item.Content, "64 MiB") || item.Metadata["session_id"] != "sess-top" {
			t.Fatalf("GetItem(%+v) = %+v", scope, item)
		}

		if _, err := e.GetItem(ctx, scope, "rawqa:lh_aux00000000000000000000000003"); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("expected auxiliary codex_title QA to be excluded from GetItem, got err=%v", err)
		}
	}
}
