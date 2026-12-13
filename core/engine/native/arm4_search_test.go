package native

import (
	"context"
	"database/sql"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestArm4TokenizeLexicalAndQueryCompilation(t *testing.T) {
	// 1. Compound identifier pure-numeric/1-char subwords excluded from query Terms,
	// while standalone numbers are preserved.
	qGemma := CompileFTSQuery("gemma-2")
	if len(qGemma.ExactTerms) != 1 || !strings.HasPrefix(qGemma.ExactTerms[0], "mlid") {
		t.Fatalf("gemma-2 expected mlid exact token, got %v", qGemma.ExactTerms)
	}
	if slices.Contains(qGemma.Terms, "2") {
		t.Fatalf("gemma-2 must not emit pure-numeric subword '2' into top-level OR Terms: %v", qGemma.Terms)
	}
	if !slices.Contains(qGemma.Terms, "gemma") {
		t.Fatalf("gemma-2 expected 'gemma' in Terms, got %v", qGemma.Terms)
	}

	qStandaloneNum := CompileFTSQuery("429")
	if !slices.Contains(qStandaloneNum.Terms, "429") {
		t.Fatalf("standalone number 429 must be preserved in Terms, got %v", qStandaloneNum.Terms)
	}

	// 2. Colloquial prefix stripping & stopword filtering without breaking compound words.
	qDebounce := CompileFTSQuery("如何防抖")
	if slices.Contains(qDebounce.Terms, "何防") || slices.Contains(qDebounce.Terms, "如何") {
		t.Fatalf("如何防抖 leaked cross-boundary/stopword token: %v", qDebounce.Terms)
	}
	if len(qDebounce.Terms) == 0 {
		t.Fatalf("如何防抖 produced empty Terms")
	}

	// 3. Double quotes in query terms are safely escaped in FTS literals.
	if got := ftsLiteral(`a"b`); got != `"a""b"` {
		t.Fatalf("ftsLiteral escaping = %q, want %q", got, `"a""b"`)
	}

	if runtime.GOOS != "darwin" {
		return
	}

	// 4. Natural-position index stream keeps meaningful single chars and places >=3-char
	// deduplicated internal 2-grams after "__sub__".
	_, idxWords := engine.TokenizeLexical("有没有去图谱，默认不快查，上下文和上下文处理")
	if slices.Contains(idxWords, "的") {
		t.Fatalf("pure particle should be stripped from index words: %v", idxWords)
	}
	subIdx := slices.Index(idxWords, "__sub__")
	if subIdx < 0 {
		t.Fatalf("expected __sub__ sentinel for >=3-char CJK word 上下文 in %v", idxWords)
	}
	mainStream := idxWords[:subIdx]
	tailStream := idxWords[subIdx+1:]
	if !slices.Contains(mainStream, "去") || !slices.Contains(mainStream, "不") {
		t.Fatalf("expected meaningful single chars 去/不 preserved in main stream: %v", mainStream)
	}
	// Deduplicated internal 2-grams of 上下文 ("上下", "下文") should appear once each after __sub__.
	countSub := func(s string) int {
		n := 0
		for _, w := range tailStream {
			if w == s {
				n++
			}
		}
		return n
	}
	if countSub("上下") != 1 || countSub("下文") != 1 {
		t.Fatalf("expected deduplicated internal 2-grams after __sub__, got %v", tailStream)
	}

	// 5. BoostPhrases must not inflate strictCoverage denominator.
	qGraph := CompileFTSQuery("有没有去图谱")
	if !slices.Contains(qGraph.Terms, "图谱") {
		t.Fatalf("expected 图谱 in Terms, got %v", qGraph.Terms)
	}
	if !slices.Contains(qGraph.BoostPhrases, "去 图谱") {
		t.Fatalf("expected '去 图谱' in BoostPhrases, got %v", qGraph.BoostPhrases)
	}
	cov, ok := newStrictCoverage("有没有去图谱", qGraph)
	if !ok {
		t.Fatalf("expected strictCoverage ok for 有没有去图谱")
	}
	if len(cov.nonGeneric) != 1 || cov.nonGeneric[0] != "图谱" {
		t.Fatalf("BoostPhrases inflated strictCoverage.nonGeneric: %v", cov.nonGeneric)
	}

	// 6. Consecutive OOV single chars compile to FTS5 phrase and pass strictCoverage.keeps.
	qFast := CompileFTSQuery("默认不快查")
	covFast, ok := newStrictCoverage("默认不快查", qFast)
	if !ok {
		t.Fatalf("expected strictCoverage ok for 默认不快查")
	}
	_, docWords := engine.TokenizeLexical("普通对话默认不快查，仅首轮有效提问触发")
	if !covFast.keeps("", strings.Join(docWords, " "), "普通对话默认不快查", "", 5.0, false) {
		t.Fatalf("strictCoverage.keeps rejected valid 默认不快查 match; terms=%v docWords=%v", covFast.terms, docWords)
	}
	if covFast.keeps("", "默认 查 快", "无关标题", "", 5.0, false) {
		t.Fatalf("strictCoverage.keeps falsely accepted reversed non-adjacent '查 快'")
	}

	// 7. Single-char particles (的/了) must NOT be stripped before segmentation so 了解/目的/的确 stay intact.
	qWords := CompileFTSQuery("了解目的的确")
	for _, want := range []string{"了解", "目的", "的确"} {
		if !slices.Contains(qWords.Terms, want) {
			t.Fatalf("expected intact word %q in Terms, got %v", want, qWords.Terms)
		}
	}

	// 8. Modifier prefix before >=3 consecutive single chars ("为什么不防抖") must not inflate primary Terms.
	qNeg := CompileFTSQuery("为什么不防抖")
	if slices.Contains(qNeg.Terms, "不 防") {
		t.Fatalf("modifier prefix pair '不 防' must go to BoostPhrases, not Terms: %v", qNeg.Terms)
	}
	if !slices.Contains(qNeg.BoostPhrases, "不 防") {
		t.Fatalf("expected '不 防' in BoostPhrases, got %v", qNeg.BoostPhrases)
	}

	// 9. Long multi-clause Chinese prompts must bound BoostPhrases to <= 12.
	longQuery := strings.Join([]string{
		"全文检索实现", "工具轨迹开关", "默认不快查", "有没有去图谱", "历史对话导入",
		"归档同步机制", "缓存失效策略", "并发写入加锁", "单库原子迁移", "模型切换验证",
		"权限拦截审计", "索引重建校验", "桌面弹窗渲染", "快捷键焦点管理", "代理超时重试",
	}, "，")
	qLong := CompileFTSQuery(longQuery)
	if len(qLong.BoostPhrases) > 12 {
		t.Fatalf("BoostPhrases exceeded cap 12: got %d (%v)", len(qLong.BoostPhrases), qLong.BoostPhrases)
	}
}

func TestArm4EndToEndSearchAndV31Reindex(t *testing.T) {
	ctx := context.Background()
	db := openV30TestDB(t)
	handles := testUnifiedHandles{db: db}

	eng, err := OpenWithHandles(ctx, Config{}, handles)
	if err != nil {
		t.Fatalf("OpenWithHandles: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// 1. Fresh empty store must immediately commit search_index_version=2 so
	// subsequent writes + restart never trigger a redundant full-table rebuild.
	var initVer int
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT schema_ver FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id='search_index_version' AND status='committed'`).Scan(&initVer); err != nil || initVer != currentSearchIndexVersion {
		t.Fatalf("fresh store search_index_version = %d (want %d), err=%v", initVer, currentSearchIndexVersion, err)
	}

	ds := "ds-arm4"
	if err := handles.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES(?,'p-arm4','project','Arm4','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`, ds)
		return err
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	ingest := func(title, body string, nodeSets ...string) string {
		t.Helper()
		res, err := eng.Ingest(ctx, engine.IngestRequest{
			Scope:   engine.Scope{DatasetID: ds},
			Kind:    engine.IngestKindDocument,
			Content: body,
			SourceMeta: engine.SourceMeta{
				NodeSet:          nodeSets,
				ExternalMetadata: map[string]any{"title": title, "kind": "memory"},
			},
		})
		if err != nil {
			t.Fatalf("Ingest %q: %v", title, err)
		}
		return res.DocumentID
	}

	idDebounce := ingest("输入框防抖实现", "在搜索框输入时使用 150ms 防抖避免频繁请求。", "ui")
	idFast := ingest("普通对话默认不快查", "普通 Hook 链路默认不快查，仅首轮有效提问触发。", "hook")
	idGraph := ingest("v31 去图谱架构升级", "Unified Schema v31 完成去图谱改造，彻底移除图谱实体与边表。", "arch")
	idGemma := ingest("Gemma-2 本地部署", "使用 gemma-2 模型做本地验证，端口 429 限流测试。", "model")
	_ = ingest("普通条目 2", "第 2 条普通记录，包含数字 2 和其他无关内容。", "misc")

	// L1 strict search for "如何防抖" must recall idDebounce.
	res, err := eng.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: ds}},
		Query:   "如何防抖",
		Filters: engine.SearchFilters{StrictHookRelevance: true},
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].DocumentID != idDebounce {
		t.Fatalf("L1 如何防抖 = %+v, err=%v (want %s)", res.Hits, err, idDebounce)
	}

	// L1 strict search for "默认不快查" must recall idFast.
	res, err = eng.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: ds}},
		Query:   "默认不快查",
		Filters: engine.SearchFilters{StrictHookRelevance: true},
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].DocumentID != idFast {
		t.Fatalf("L1 默认不快查 = %+v, err=%v (want %s)", res.Hits, err, idFast)
	}

	// L1 strict search for "有没有去图谱" must recall idGraph.
	res, err = eng.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: ds}},
		Query:   "有没有去图谱",
		Filters: engine.SearchFilters{StrictHookRelevance: true},
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].DocumentID != idGraph {
		t.Fatalf("L1 有没有去图谱 = %+v, err=%v (want %s)", res.Hits, err, idGraph)
	}

	// Compound identifier "mistral-2" (absent from corpus) must return 0 hits instead of matching "2".
	res, err = eng.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{{DatasetID: ds}},
		Query:  "mistral-2",
	})
	if err != nil || len(res.Hits) != 0 {
		t.Fatalf("mistral-2 should return 0 hits, got %+v err=%v", res.Hits, err)
	}

	// "gemma-2" must rank idGemma first and exclude the unrelated "2" doc.
	res, err = eng.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{{DatasetID: ds}},
		Query:  "gemma-2",
	})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].DocumentID != idGemma {
		t.Fatalf("gemma-2 = %+v err=%v (want only %s)", res.Hits, err, idGemma)
	}

	// NodeSets filter path (withNodeSets=true) still filters accurately.
	res, err = eng.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: ds}},
		Query:   "429",
		Filters: engine.SearchFilters{NodeSets: []string{"model"}},
	})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].DocumentID != idGemma {
		t.Fatalf("node_sets=model query 429 = %+v err=%v", res.Hits, err)
	}

	// Verify fresh store + ingested chunks reopen is a zero-rebuild no-op.
	if err := eng.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}
	if err := handles.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE search_chunks SET synonym_tokens='fresh_sentinel' WHERE memory_id=?`, idFast)
		return err
	}); err != nil {
		t.Fatalf("mark fresh sentinel: %v", err)
	}
	engFreshReopen, err := OpenWithHandles(ctx, Config{}, handles)
	if err != nil {
		t.Fatalf("fresh reopen OpenWithHandles: %v", err)
	}
	var freshSentinel string
	if err := handles.Reader().QueryRowContext(ctx, `SELECT synonym_tokens FROM search_chunks WHERE memory_id=? LIMIT 1`, idFast).Scan(&freshSentinel); err != nil || freshSentinel != "fresh_sentinel" {
		t.Fatalf("fresh store reopen unexpectedly rebuilt chunks: synonym_tokens=%q err=%v", freshSentinel, err)
	}

	// Seed a QA chunk with tool-trace phrase tokens, mark one memory chunk stale,
	// downgrade search_index_version to 1 alongside legacy receipts, and corrupt tokens
	// to simulate a pre-v2 store.
	qaRes, err := engFreshReopen.Ingest(ctx, engine.IngestRequest{
		Scope: engine.Scope{DatasetID: ds},
		Kind:  engine.IngestKindCaptureQA,
		SourceMeta: engine.SourceMeta{
			SessionID: "sess-arm4-qa",
		},
		Content: map[string]any{"question": "为什么不快查", "answer": "普通对话默认不快查。"},
	})
	if err != nil {
		t.Fatalf("Ingest QA: %v", err)
	}
	if err := engFreshReopen.Close(); err != nil {
		t.Fatalf("close fresh reopen engine: %v", err)
	}

	if err := handles.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET source_phrases_json='["默认不快查原话"]' WHERE id=?`, idFast); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET lifecycle_state='stale' WHERE id=?`, idGraph); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE search_chunks SET lifecycle_state='stale' WHERE memory_id=?`, idGraph); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE search_chunks SET exact_tokens='legacy', fts_tokens='legacy_old', phrase_fts_tokens='legacy_phrase' WHERE memory_id IS NOT NULL`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE search_chunks SET exact_tokens='legacy_qa', fts_tokens='legacy_qa', phrase_exact_tokens='trace_exact_keep', phrase_fts_tokens='trace_fts_keep' WHERE source_kind='qa'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts) VALUES('rebuild')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ops_records SET schema_ver=1 WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id='search_index_version'`); err != nil {
			return err
		}
		stamp := nowText()
		_, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('config:v31_synonym_reindex','app_config','native_engine','','v31_synonym_reindex','committed','{}',?,?)`, stamp, stamp)
		return err
	}); err != nil {
		t.Fatalf("simulate legacy v1 index: %v", err)
	}

	eng2, err := OpenWithHandles(ctx, Config{}, handles)
	if err != nil {
		t.Fatalf("reopen OpenWithHandles: %v", err)
	}
	t.Cleanup(func() { _ = eng2.Close() })

	// Verify search_index_version upgraded to 2 and legacy receipts cleaned up.
	var upgradedVer, legacyCount int
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT schema_ver FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id='search_index_version' AND status='committed'`).Scan(&upgradedVer); err != nil || upgradedVer != currentSearchIndexVersion {
		t.Fatalf("upgraded search_index_version = %d (want %d), err=%v", upgradedVer, currentSearchIndexVersion, err)
	}
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id IN ('v31_synonym_reindex','v31_arm4_fts_reindex')`).Scan(&legacyCount); err != nil || legacyCount != 0 {
		t.Fatalf("legacy reindex receipts were not cleaned up: count=%d err=%v", legacyCount, err)
	}
	if err := eng2.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatalf("VerifySearchIndexIntegrity after reindex: %v", err)
	}

	// Verify memory chunk tokens & phrase_fts_tokens were rebuilt with Arm 4 tokenizer,
	// stale lifecycle_state was preserved, and QA trace phrase_*_tokens were preserved.
	var rebuiltFTS, rebuiltPhrase string
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT fts_tokens, phrase_fts_tokens FROM search_chunks WHERE memory_id=? LIMIT 1`, idFast).Scan(&rebuiltFTS, &rebuiltPhrase); err != nil {
		t.Fatalf("query rebuilt chunk: %v", err)
	}
	if strings.Contains(rebuiltFTS, "legacy_old") || strings.Contains(rebuiltPhrase, "legacy_phrase") || rebuiltPhrase == "" {
		t.Fatalf("chunk was not rebuilt: fts=%q phrase=%q", rebuiltFTS, rebuiltPhrase)
	}
	var graphLifecycle string
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT lifecycle_state FROM search_chunks WHERE memory_id=? LIMIT 1`, idGraph).Scan(&graphLifecycle); err != nil || graphLifecycle != "stale" {
		t.Fatalf("stale memory chunk lifecycle_state = %q (want stale), err=%v", graphLifecycle, err)
	}
	var qaFTS, qaPhraseExact, qaPhraseFTS string
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT sc.fts_tokens, sc.phrase_exact_tokens, sc.phrase_fts_tokens
		 FROM search_chunks sc JOIN messages m ON m.row_id=sc.message_row_id
		 WHERE sc.source_kind='qa' AND m.entry_id=? LIMIT 1`, qaRes.EntryID).Scan(&qaFTS, &qaPhraseExact, &qaPhraseFTS); err != nil {
		t.Fatalf("query rebuilt QA chunk: %v", err)
	}
	if strings.Contains(qaFTS, "legacy_qa") || qaPhraseExact != "trace_exact_keep" || qaPhraseFTS != "trace_fts_keep" {
		t.Fatalf("QA chunk rebuild broke tokens or trace phrases: fts=%q phraseExact=%q phraseFTS=%q", qaFTS, qaPhraseExact, qaPhraseFTS)
	}

	// Search works immediately after automatic reindex.
	res, err = eng2.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: ds}},
		Query:   "默认不快查",
		Filters: engine.SearchFilters{StrictHookRelevance: true},
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].DocumentID != idFast {
		t.Fatalf("search after reindex = %+v err=%v", res.Hits, err)
	}

	// Verify smooth transition from legacy v31_arm4_fts_reindex receipt: zero rebuild,
	// writes search_index_version=2, and cleans up legacy receipts.
	if err := eng2.Close(); err != nil {
		t.Fatalf("close eng2: %v", err)
	}
	if err := handles.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND ref_id='search_index_version'`); err != nil {
			return err
		}
		stamp := nowText()
		if _, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('config:v31_arm4_fts_reindex','app_config','native_engine','','v31_arm4_fts_reindex','committed','{}',?,?),
			      ('config:v31_synonym_reindex','app_config','native_engine','','v31_synonym_reindex','committed','{}',?,?)`, stamp, stamp, stamp, stamp); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE search_chunks SET synonym_tokens='arm4_smooth_sentinel' WHERE memory_id=?`, idFast)
		return err
	}); err != nil {
		t.Fatalf("simulate legacy arm4 dev store: %v", err)
	}
	eng3, err := OpenWithHandles(ctx, Config{}, handles)
	if err != nil {
		t.Fatalf("smooth transition OpenWithHandles: %v", err)
	}
	t.Cleanup(func() { _ = eng3.Close() })
	var smoothVer, smoothLegacy int
	var smoothSentinel string
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT schema_ver FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id='search_index_version' AND status='committed'`).Scan(&smoothVer); err != nil || smoothVer != currentSearchIndexVersion {
		t.Fatalf("smooth transition search_index_version = %d (want %d), err=%v", smoothVer, currentSearchIndexVersion, err)
	}
	if err := handles.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM ops_records WHERE kind='app_config' AND scope_id='native_engine' AND subject_id='' AND ref_id IN ('v31_synonym_reindex','v31_arm4_fts_reindex')`).Scan(&smoothLegacy); err != nil || smoothLegacy != 0 {
		t.Fatalf("smooth transition did not clean legacy receipts: count=%d err=%v", smoothLegacy, err)
	}
	if err := handles.Reader().QueryRowContext(ctx, `SELECT synonym_tokens FROM search_chunks WHERE memory_id=? LIMIT 1`, idFast).Scan(&smoothSentinel); err != nil || smoothSentinel != "arm4_smooth_sentinel" {
		t.Fatalf("smooth transition unexpectedly rebuilt chunks: synonym_tokens=%q err=%v", smoothSentinel, err)
	}
}
