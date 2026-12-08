package native

import (
	"database/sql"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

// Fast-recall proofs run on a real Unified v31 SQLite native.Engine and exercise
// the ordinary automatic hook path: StrictHookRelevance + chunks + distilled.

func publishProofLesson(t *testing.T, e *Engine, date string, lesson lessonOutput) string {
	t.Helper()
	var id string
	must(t, e.store.WriteTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		id, err = (sqliteMemoryPublisher{}).PublishLessonTx(t.Context(), tx, "d", "s", date, lesson)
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
			SearchTerms: []string{"tool_evidence", "埋点采集总闸"}}},
		{"date", lessonOutput{Title: "记忆日期字段", Statement: "提炼写入时使用 context_date 作为记忆日期。", Type: "convention",
			SearchTerms: []string{"effective_date", "时间轴归档标注"}}},
		{"sidebar", lessonOutput{Title: "侧栏折叠状态", Statement: "阅读页面默认折叠左侧导航栏。", Type: "convention",
			SourcePhrases: []SourcePhrase{{EntryID: "e1", Role: "user", Phrase: "那个目录抽屉老是自动收起来"}}}},
	}
	queries := []struct{ query, want string }{
		{"埋点采集总闸", "tool"},
		{"时间轴归档标注", "date"},
		{"目录抽屉怎么又收起来了", "sidebar"},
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
		SearchTerms: []string{"灰度渠道发布"}}
	old := publishProofLesson(t, e, "2026-01-01", lesson)
	if hits := proofSearch(t, e, "灰度渠道发布", true); len(hits) != 1 || hits[0].DocumentID != old {
		t.Fatalf("old synonym before supersede: %+v", hits)
	}
	lesson.Statement, lesson.SearchTerms = "发布改走 stable 通道。", []string{"稳定版本发布"}
	current := publishProofLesson(t, e, "2026-02-01", lesson)
	if current == old {
		t.Fatal("state_key supersede reused the old memory")
	}
	for _, q := range []string{"灰度渠道发布", "beta"} {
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
	for _, q := range []string{"稳定版本发布", "stable"} {
		if hits := proofSearch(t, e, q, true); len(hits) != 1 || hits[0].DocumentID != current {
			t.Fatalf("current conclusion %q: %+v", q, hits)
		}
	}
	must(t, e.DeleteItem(ctx, engine.Scope{DatasetID: "d"}, current))
	must(t, e.VerifySearchIndexIntegrity(ctx))
	if n := countChunks(current); n != 0 {
		t.Fatalf("deleted memory still owns %d search chunks", n)
	}
	for _, q := range []string{"稳定版本发布", "stable", "灰度渠道发布", "发布通道"} {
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

func TestFastRecallDecoyPromptsZeroFalsePositives(t *testing.T) {
	e, _ := openV30Test(t, nil)
	// Seed a realistic project memory corpus (>= 8 chunks so weighted BM25 IDF is active).
	rememberID := publishProofLesson(t, e, "2026-03-01", lessonOutput{
		Title:       "MCP remember 幂等键规则",
		Statement:   "core/gateway/mcp_remember.go 强制使用 idempotency_key 去重，避免重复写入。",
		Type:        "convention",
		SearchTerms: []string{"防止重复记住", "幂等去重校验"},
	})
	strictID := publishProofLesson(t, e, "2026-03-02", lessonOutput{
		Title:       "L1 自动召回抗噪门槛",
		Statement:   "SearchFilters.StrictHookRelevance 开启后采用加权 BM25 与强锚点校验，拦截通用编程词误召回。",
		Type:        "constraint",
		SearchTerms: []string{"自动召回误触发降噪"},
	})
	channelID := publishProofLesson(t, e, "2026-03-03", lessonOutput{
		Title:       "内测分发通道切换",
		Statement:   "发布脚本默认走 beta 通道，灰度稳定后再切换。",
		Type:        "state",
		StateKey:    "beta_channel",
		SearchTerms: []string{"灰度渠道发布切换", "发版通道切流"},
	})
	for _, filler := range []lessonOutput{
		{Title: "SQLite WAL 限额", Statement: "开启 SQLite WAL 模式时必须显式设置 PRAGMA journal_size_limit。", Type: "constraint", SearchTerms: []string{"日志体积上限"}},
		{Title: "HTTP 客户端超时配置", Statement: "直连 provider 的 http.Client 使用响应头超时，不设固定总超时。", Type: "convention", SearchTerms: []string{"模型调用超时策略"}},
		{Title: "Git 提交身份规范", Statement: "新工作区执行 git config user.name 设置仓库级提交身份，禁止改全局配置。", Type: "convention", SearchTerms: []string{"仓库提交作者"}},
		{Title: "前端构建产物校验", Statement: "web/website 静态官网构建不依赖 package.json 外部运行时，go.mod 保持零 Python。", Type: "constraint", SearchTerms: []string{"静态站点零依赖"}},
		{Title: "MyGo 布局规则", Statement: "桌面端原生布局使用弹性容器，避免 CSS 样式硬编码与 flex 闪烁。", Type: "convention", SearchTerms: []string{"原生桌面排版"}},
		{Title: "代理探针错误码", Statement: "curl 本地健康探针返回 content-type application/json，errors.Is 判断超时。", Type: "convention", SearchTerms: []string{"本地探针响应"}},
	} {
		publishProofLesson(t, e, "2026-03-04", filler)
	}

	// 8 negative decoy coding prompts must yield ZERO L1 false positives.
	decoys := []string{
		"Go 1.23 http.Client IdleConnTimeout",
		"git revert -m 1 merge commit",
		"curl --connect-timeout",
		"CSS flex-basis",
		"SQLite WAL checkpoint",
		"nginx",
		"git",
		"go.mod package.json content-type errors.Is",
	}
	for _, q := range decoys {
		if hits := proofSearch(t, e, q, true); len(hits) != 0 {
			t.Fatalf("decoy query %q produced L1 false positive: %+v", q, hits)
		}
	}

	// Project-specific prompts must hit cleanly at rank 1.
	for _, tc := range []struct {
		query, wantID string
	}{
		{"mcp_remember.go idempotency_key", rememberID},
		{"StrictHookRelevance", strictID},
		{"灰度渠道发布切换", channelID},
	} {
		hits := proofSearch(t, e, tc.query, true)
		if len(hits) == 0 || hits[0].DocumentID != tc.wantID {
			t.Fatalf("project query %q: want %s at rank 1, got %+v", tc.query, tc.wantID, hits)
		}
	}
}
