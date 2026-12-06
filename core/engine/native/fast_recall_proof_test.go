package native

import (
	"database/sql"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

// Fast-recall proofs run on a real Unified v30 SQLite native.Engine and exercise
// the ordinary automatic hook path: StrictHookRelevance + chunks + distilled.

func publishProofLesson(t *testing.T, e *Engine, date string, lesson lessonOutput) string {
	t.Helper()
	var id string
	must(t, e.store.WriteTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		id, err = (sqliteMemoryPublisher{}).PublishLessonTx(t.Context(), tx, "d", "s", date, lesson, graphOutput{}, 0)
		return err
	}))
	must(t, e.VerifySearchIndexIntegrity(t.Context()))
	return id
}

func proofSearch(t *testing.T, e *Engine, query string, strict bool) []engine.SearchHit {
	t.Helper()
	out, err := e.Search(t.Context(), engine.SearchRequest{
		Scopes: []engine.Scope{{DatasetID: "d"}}, Query: query, Mode: engine.SearchModeChunks, Limit: 5,
		Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: strict},
	})
	if err != nil || !out.OK {
		t.Fatalf("search %q: %+v %v", query, out, err)
	}
	return out.Hits
}

func TestFastRecallSynonymAblation(t *testing.T) {
	type fixture struct {
		key    string
		lesson lessonOutput
	}
	fixtures := []fixture{
		{"tool", lessonOutput{Title: "工具轨迹开关", Statement: "工具轨迹开关默认开启，关闭后不再记录工具调用。", Type: "convention",
			SearchTerms: []string{"tool_graph"}}},
		{"date", lessonOutput{Title: "记忆日期字段", Statement: "提炼写入时使用 context_date 作为记忆日期。", Type: "convention",
			SearchTerms: []string{"effective_date"}}},
		{"graph", lessonOutput{Title: "图谱侧栏", Statement: "知识图谱页面默认折叠侧栏。", Type: "convention",
			SourcePhrases: []SourcePhrase{{EntryID: "e1", Role: "user", Phrase: "那个画关系网的界面老是收起来"}}}},
	}
	queries := []struct{ query, want string }{
		{"tool_graph", "tool"},
		{"effective_date", "date"},
		{"画关系网的界面怎么又收起来了", "graph"},
	}
	for _, withSynonyms := range []bool{false, true} {
		e, _ := openV30Test(t, nil)
		ids := map[string]string{}
		for _, f := range fixtures {
			lesson := f.lesson
			if !withSynonyms {
				lesson.SearchTerms, lesson.SourcePhrases = nil, nil
			}
			ids[f.key] = publishProofLesson(t, e, "2026-01-01", lesson)
		}
		for _, q := range queries {
			hits := proofSearch(t, e, q.query, true)
			switch {
			case withSynonyms && (len(hits) == 0 || hits[0].DocumentID != ids[q.want] || !hits[0].DirectMatch):
				t.Fatalf("with synonyms %q: want %s at rank 1, got %+v", q.query, q.want, hits)
			case !withSynonyms && len(hits) != 0:
				t.Fatalf("without synonyms %q: want 0 hits, got %+v", q.query, hits)
			}
		}
		if !withSynonyms {
			// Control: the lenient path still lexically hits context_date via "date";
			// only strict coverage turns the 1-of-2 term overlap into abstention.
			if hits := proofSearch(t, e, "effective_date", false); len(hits) == 0 || hits[0].DocumentID != ids["date"] {
				t.Fatalf("non-strict control should hit context_date memory: %+v", hits)
			}
		}
	}
}

func TestFastRecallLifecyclePurity(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()
	lesson := lessonOutput{Title: "发布通道", Statement: "发布走 beta 通道。", Type: "state", StateKey: "release_channel",
		SearchTerms: []string{"灰度渠道"}}
	old := publishProofLesson(t, e, "2026-01-01", lesson)
	if hits := proofSearch(t, e, "灰度渠道", true); len(hits) != 1 || hits[0].DocumentID != old {
		t.Fatalf("old synonym before supersede: %+v", hits)
	}
	lesson.Statement, lesson.SearchTerms = "发布改走 stable 通道。", []string{"稳定版本"}
	current := publishProofLesson(t, e, "2026-02-01", lesson)
	if current == old {
		t.Fatal("state_key supersede reused the old memory")
	}
	for _, q := range []string{"灰度渠道", "beta"} {
		if hits := proofSearch(t, e, q, true); len(hits) != 0 {
			t.Fatalf("superseded conclusion %q still recalled: %+v", q, hits)
		}
	}
	countChunks := func(id string) (n int) {
		t.Helper()
		must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM search_chunks WHERE dataset_id='d' AND memory_id=?", id).Scan(&n))
		return n
	}
	if n := countChunks(old); n != 0 {
		t.Fatalf("superseded memory still owns %d search chunks (synonym tokens not evicted)", n)
	}
	for _, q := range []string{"稳定版本", "stable"} {
		if hits := proofSearch(t, e, q, true); len(hits) != 1 || hits[0].DocumentID != current {
			t.Fatalf("current conclusion %q: %+v", q, hits)
		}
	}
	must(t, e.DeleteItem(ctx, engine.Scope{DatasetID: "d"}, current))
	must(t, e.VerifySearchIndexIntegrity(ctx))
	if n := countChunks(current); n != 0 {
		t.Fatalf("deleted memory still owns %d search chunks", n)
	}
	for _, q := range []string{"稳定版本", "stable", "灰度渠道", "发布通道"} {
		if hits := proofSearch(t, e, q, true); len(hits) != 0 {
			t.Fatalf("deleted conclusion %q still recalled: %+v", q, hits)
		}
	}
}

func TestFastRecallNegativeAbstention(t *testing.T) {
	e, _ := openV30Test(t, nil)
	for _, statement := range []string{
		"修复了登录超时问题，效果很好。",
		"这几项改动已经合入主干。",
		"今天完成了索引重建。",
		"天气接口返回摄氏度。",
	} {
		publishProofLesson(t, e, "2026-01-01", lessonOutput{Title: "", Statement: statement, Type: "convention"})
	}
	for _, q := range []string{"修", "好", "这几个问题我没看懂", "今天杭州天气怎么样"} {
		// Control: each negative sample is a real lexical near-miss on the lenient path.
		if hits := proofSearch(t, e, q, false); len(hits) == 0 {
			t.Fatalf("non-strict control %q should produce noisy hits", q)
		}
		if hits := proofSearch(t, e, q, true); len(hits) != 0 {
			t.Fatalf("strict hook recall %q must abstain, got %+v", q, hits)
		}
	}
	// Positive controls: strict coverage still recalls genuinely relevant memories.
	for _, q := range []string{"天气接口", "索引重建", "登录超时"} {
		if hits := proofSearch(t, e, q, true); len(hits) != 1 {
			t.Fatalf("strict positive %q: %+v", q, hits)
		}
	}
}

func TestFastRecallStrictSuppressesGraphOnlyExpansion(t *testing.T) {
	e, _ := openV30Test(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	docs := make([]engine.IngestResult, 2)
	for i, body := range []string{"quartz deposit survey notes", "granite seam survey notes"} {
		var err error
		docs[i], err = e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: body})
		must(t, err)
	}
	repo := GraphEdgeRepo{}
	must(t, e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var ids []string
		for _, name := range []string{"Alpha", "Beta", "Gamma"} {
			id, err := repo.upsertEntityTx(ctx, tx, "d", entityOutput{Name: name, Type: "concept"})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for i, fact := range []string{"quartz deposit", "granite seam"} {
			doc := docs[i]
			if err := repo.UpsertEdgeSourcesTx(ctx, tx, GraphEdgeRecord{ID: doc.DocumentID, DatasetID: "d", SourceID: ids[i], TargetID: ids[i+1],
				Relation: "connects", Fact: fact, Sources: []GraphSource{{DocumentID: doc.DocumentID, ContentHash: doc.ContentHash}}}); err != nil {
				return err
			}
		}
		return nil
	}))
	search := func(strict bool) engine.SearchResult {
		out, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "quartz basalt", Mode: engine.SearchModeHybrid, Limit: 5,
			Filters: engine.SearchFilters{StrictHookRelevance: strict}})
		if err != nil || !out.OK {
			t.Fatalf("hybrid search: %+v %v", out, err)
		}
		return out
	}
	if lenient := search(false); len(lenient.Hits) < 2 || len(lenient.GraphContext.Facts) == 0 {
		t.Fatalf("lenient hybrid control should include graph expansion: %+v", lenient)
	}
	if strict := search(true); len(strict.Hits) != 0 || len(strict.GraphContext.Facts) != 0 {
		t.Fatalf("strict hybrid must not surface graph-only hits without direct coverage: %+v", strict)
	}
}
