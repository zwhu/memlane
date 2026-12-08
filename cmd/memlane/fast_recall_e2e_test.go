package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/hooks"
)

type fastRecallCountingEngine struct {
	*native.Engine
	mu       sync.Mutex
	searches []engine.SearchRequest
	results  []engine.SearchResult
}

func (e *fastRecallCountingEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out, err := e.Engine.Search(ctx, req)
	e.mu.Lock()
	e.searches = append(e.searches, req)
	e.results = append(e.results, out)
	e.mu.Unlock()
	return out, err
}

func (e *fastRecallCountingEngine) snapshot() ([]engine.SearchRequest, []engine.SearchResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	reqs := append([]engine.SearchRequest(nil), e.searches...)
	ress := append([]engine.SearchResult(nil), e.results...)
	return reqs, ress
}

type fastRecallSeedCompleter struct {
	mu       sync.Mutex
	payloads []string
	idx      int
}

func (c *fastRecallSeedCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "LessonAdjudication" {
		return native.CompletionResponse{
			Content:     `{"decisions":[]}`,
			ModelDigest: req.ExpectedModelDigest,
		}, nil
	}
	c.mu.Lock()
	payload := c.payloads[min(c.idx, len(c.payloads)-1)]
	c.idx++
	c.mu.Unlock()
	return native.CompletionResponse{
		Content:     payload,
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (*fastRecallSeedCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe")
}

// TestFastRecallFullWiredChainEndToEnd proves the complete production chain:
// hooks.Handle -> HTTP -> gateway.Server -> real Unified v30 native.Engine (SQLite FTS5).
func TestFastRecallFullWiredChainEndToEnd(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	workspace := t.TempDir()
	storeRoot := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(storeRoot, "memlane.sqlite3"))
	must(err)
	defer func() { _ = store.Close() }()

	must(store.UpsertProject(ctx, domain.Project{
		ID:          "p-fast",
		Name:        "memlane-fast",
		DatasetID:   "ds-fast",
		AutoCapture: true,
		Aliases:     []string{workspace},
	}))
	must(store.ConnectAgent(ctx, domain.Agent{ID: "agent-codex", Name: "Codex", Kind: "codex"}))
	must(store.ConnectAgent(ctx, domain.Agent{ID: "agent-agy", Name: "Antigravity", Kind: "antigravity"}))

	// Build 10 real distilled memories via native.Engine.Extract so search_chunks
	// and search_fts are populated through the genuine Unified v30 publisher:
	// - 1 cross-wording synonym memory ("tool_evidence" -> "工具轨迹开关")
	// - 1 single-term negative trap ("今天") and 1 ("天气") for "今天杭州天气怎么样"
	// - 1 single-CJK trap ("修复") for "修"
	// - 8 lessons sharing "问题"/"改动" so non-strict compact_restore on
	//   "这几个问题我没看懂" recovers 8 hits while strict Turn 3 abstains / skips.
	batch1 := []map[string]any{
		{
			"title":          "工具轨迹开关",
			"statement":      "工具轨迹开关默认开启，关闭后不再记录工具调用。",
			"why_learned":    "项目默认策略",
			"lesson_type":    "convention",
			"source_indices": []int{1},
			"search_terms":   []string{"tool_evidence"},
			"source_phrases": []map[string]any{{"source_index": 1, "role": "user", "phrase": "那个画关系网的界面老是收起来"}},
		},
		{
			"title":          "日报进度",
			"statement":      "今天完成了模块整理并修复了边界异常。",
			"why_learned":    "日常记录",
			"lesson_type":    "state",
			"state_key":      "daily_progress",
			"source_indices": []int{1},
		},
		{
			"title":          "弱网降级说明",
			"statement":      "天气预报测试桩在弱网环境下保持降级返回。",
			"why_learned":    "集成测试约定",
			"lesson_type":    "convention",
			"source_indices": []int{1},
		},
	}
	var batch2, batch3, batch4 []map[string]any
	checklistSpecs := []struct {
		title     string
		statement string
	}{
		{"存储事务锁冲突问题", "SQLite 写入事务在高并发场景下的锁冲突问题必须通过 WriteTx 串行化解决。"},
		{"网关鉴权超时问题", "本地 HTTP 网关的鉴权超时问题需要区分代理令牌与管理令牌。"},
		{"钩子静默降级问题", "终端钩子发生网络抖动时的静默降级问题要求统一返回空对象避免阻塞主会话。"},
		{"知识图谱渲染问题", "沙箱 WebView 中知识图谱的缩放与节点折叠问题依赖离线静态资源包。"},
		{"检索分词覆盖问题", "中文短句在严格检索模式下的分词覆盖问题通过双词覆盖门槛抑制噪音。"},
		{"桌面端状态同步问题", "MyGo 桌面端收到 SSE 事件后的状态同步问题需要防抖合并刷新请求。"},
		{"守护进程僵尸回收问题", "单进程守护异常退出后的僵尸回收问题依靠启动期锁文件与心跳探活清理。"},
		{"提炼流水线重入问题", "会话分段提炼流水线的重入幂等问题通过输入摘要与组提交收据保证。"},
	}
	for idx, spec := range checklistSpecs {
		item := map[string]any{
			"title":          spec.title,
			"statement":      spec.statement,
			"why_learned":    "真实架构排查结论",
			"lesson_type":    "convention",
			"source_indices": []int{1},
		}
		switch {
		case idx < 3:
			batch2 = append(batch2, item)
		case idx < 6:
			batch3 = append(batch3, item)
		default:
			batch4 = append(batch4, item)
		}
	}
	marshalBatch := func(items []map[string]any) string {
		raw, err := json.Marshal(map[string]any{"lessons": items})
		must(err)
		return string(raw)
	}

	nativeEng, err := native.OpenWithHandles(ctx, native.Config{
		StorePath: storeRoot,
		Completer: &fastRecallSeedCompleter{payloads: []string{
			marshalBatch(batch1), marshalBatch(batch2), marshalBatch(batch3), marshalBatch(batch4),
		}},
	}, store.SQLiteHandles())
	must(err)
	defer func() { _ = nativeEng.Close() }()

	seedSessions := []string{"seed-session-1", "seed-session-2", "seed-session-3", "seed-session-4"}
	for idx, sid := range seedSessions {
		_, err = store.InsertMessage(ctx, domain.UnifiedMessage{
			EntryID:      fmt.Sprintf("seed-entry-%d", idx+1),
			DatasetID:    "ds-fast",
			ProjectID:    "p-fast",
			SessionID:    sid,
			AgentID:      "agent-codex",
			Kind:         "capture_qa",
			ArchiveState: "available",
			CapturePhase: "saved",
			ExtractPhase: "engine_started",
			AttemptID:    "seed-attempt",
			BatchID:      "seed-batch",
			PayloadJSON:  `{"question":"那个画关系网的界面老是收起来，tool_evidence 和这几项改动的问题怎么处理？","answer":"工具轨迹开关默认开启，且这几项改动的问题需逐项复核。"}`,
			EventAt:      fmt.Sprintf("2026-12-06T00:0%d:00Z", idx),
		})
		must(err)
	}
	extOut, err := nativeEng.Extract(ctx, engine.ExtractRequest{
		Scope:      engine.Scope{DatasetID: "ds-fast"},
		Mode:       engine.ExtractModeSessions,
		SessionIDs: seedSessions,
		AttemptID:  "seed-attempt",
	})
	must(err)
	wantSeeded := len(batch1) + len(batch2) + len(batch3) + len(batch4)
	if len(extOut.TouchedDocIDs) != wantSeeded {
		t.Fatalf("seeded distilled memories = %d, want %d; diagnostics=%+v", len(extOut.TouchedDocIDs), wantSeeded, extOut.Diagnostics)
	}
	must(nativeEng.VerifySearchIndexIntegrity(ctx))

	countingEng := &fastRecallCountingEngine{Engine: nativeEng}
	const (
		mgmtToken  = "test-mgmt-fast-recall-e2e"
		codexToken = "test-codex-fast-recall-e2e"
		agyToken   = "test-agy-fast-recall-e2e"
	)
	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          countingEng,
		Models:          nativeEng,
		ManagementToken: mgmtToken,
		AgentTokens: map[string]string{
			"agent-codex": codexToken,
			"agent-agy":   agyToken,
		},
	})
	must(err)
	testGatewayRequest(t, srv.Handler(), http.MethodPut, "/api/projects/p-fast/acl/agent-codex", mgmtToken, `{"access":"maintain"}`, http.StatusOK)
	testGatewayRequest(t, srv.Handler(), http.MethodPut, "/api/projects/p-fast/acl/agent-agy", mgmtToken, `{"access":"maintain"}`, http.StatusOK)

	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	codexCfg := hooks.Config{GatewayURL: httpSrv.URL, KeyToken: codexToken, HTTPClient: httpSrv.Client()}
	agyCfg := hooks.Config{GatewayURL: httpSrv.URL, KeyToken: agyToken, HTTPClient: httpSrv.Client()}

	runHook := func(host, event string, payload map[string]any, cfg hooks.Config) []byte {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(err)
		out, err := hooks.Handle(ctx, host, event, raw, cfg)
		must(err)
		return out
	}

	// --- Session A (Codex): greeting -> cross-wording synonym recall -> follow-up skip + Stop capture -> compact_restore ---
	const sessA = "sess-fast-A"

	// Turn 1: "你好" -> neutral "{}" (slot preserved, 0 engine searches), even
	// after Stop archives Turn 1's trivial greeting QA into messages (RB-01).
	outA1 := runHook(hooks.HostCodex, hooks.UserPromptSubmit, map[string]any{
		"cwd":        workspace,
		"session_id": sessA,
		"turn_id":    "turn-1",
		"prompt":     "你好",
	}, codexCfg)
	if string(outA1) != "{}" {
		t.Fatalf("Session A Turn 1 greeting = %s, want {}", outA1)
	}
	reqs, _ := countingEng.snapshot()
	if len(reqs) != 0 {
		t.Fatalf("Session A Turn 1 greeting triggered %d engine searches, want 0", len(reqs))
	}
	outStopA1 := runHook(hooks.HostCodex, hooks.Stop, map[string]any{
		"cwd":                    workspace,
		"session_id":             sessA,
		"turn_id":                "turn-1",
		"last_assistant_message": "你好，有什么我可以帮你的？",
	}, codexCfg)
	if string(outStopA1) != "{}" {
		t.Fatalf("Session A Turn 1 Stop = %s, want {}", outStopA1)
	}
	var turn1Archived int
	must(store.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE session_id=? AND kind='capture_qa'`, sessA).
		Scan(&turn1Archived))
	if turn1Archived != 1 {
		t.Fatalf("Session A Turn 1 greeting QA archived count = %d, want 1", turn1Archived)
	}

	// Turn 2: cross-wording synonym + primary query "tool_evidence 开关" -> recalls "工具轨迹开关" via mode="chunks" + StrictHookRelevance=true.
	outA2 := runHook(hooks.HostCodex, hooks.UserPromptSubmit, map[string]any{
		"cwd":        workspace,
		"session_id": sessA,
		"turn_id":    "turn-2",
		"prompt":     "tool_evidence 开关",
	}, codexCfg)
	var codexA2 struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	must(json.Unmarshal(outA2, &codexA2))
	if codexA2.HookSpecificOutput.HookEventName != hooks.UserPromptSubmit ||
		!strings.Contains(codexA2.HookSpecificOutput.AdditionalContext, "工具轨迹开关") {
		t.Fatalf("Session A Turn 2 synonym recall missing distilled memory: %s", outA2)
	}
	reqs, ress := countingEng.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("Session A Turn 2 engine searches = %d, want 1", len(reqs))
	}
	if reqs[0].Mode != engine.SearchModeChunks || reqs[0].Filters.Kind != "distilled" || !reqs[0].Filters.StrictHookRelevance || reqs[0].Limit != 5 {
		t.Fatalf("Session A Turn 2 engine request mismatch: %+v", reqs[0])
	}
	if len(ress[0].Hits) != 1 || ress[0].Hits[0].Title != "工具轨迹开关" {
		t.Fatalf("Session A Turn 2 hits = %+v, want [工具轨迹开关]", ress[0].Hits)
	}

	// Turn 3: follow-up "这几个问题我没看懂" -> neutral "{}" with 0 extra engine searches.
	outA3 := runHook(hooks.HostCodex, hooks.UserPromptSubmit, map[string]any{
		"cwd":        workspace,
		"session_id": sessA,
		"turn_id":    "turn-3",
		"prompt":     "这几个问题我没看懂",
	}, codexCfg)
	if string(outA3) != "{}" {
		t.Fatalf("Session A Turn 3 follow-up = %s, want {}", outA3)
	}
	reqs, _ = countingEng.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("Session A Turn 3 follow-up triggered extra engine search: count=%d", len(reqs))
	}

	// Turn 3 Stop: empty question in Stop payload -> gateway recovers "这几个问题我没看懂" from pendingPrompt and archives capture_qa!
	outStop := runHook(hooks.HostCodex, hooks.Stop, map[string]any{
		"cwd":                    workspace,
		"session_id":             sessA,
		"turn_id":                "turn-3",
		"last_assistant_message": "我把这几个问题按边界条件逐条拆解给你看。",
	}, codexCfg)
	if string(outStop) != "{}" {
		t.Fatalf("Session A Turn 3 Stop = %s, want {}", outStop)
	}
	var archivedPayload string
	must(store.Reader().QueryRowContext(ctx,
		`SELECT payload_json FROM messages WHERE session_id=? AND kind='capture_qa' ORDER BY row_id DESC LIMIT 1`, sessA).
		Scan(&archivedPayload))
	if !strings.Contains(archivedPayload, "这几个问题我没看懂") || !strings.Contains(archivedPayload, "我把这几个问题按边界条件逐条拆解给你看") {
		t.Fatalf("Turn 3 Stop did not archive recovered question + answer: %s", archivedPayload)
	}

	// Turn 4 compact_restore: SessionStart(source="compact") -> recovers up to 8 hits (mode="chunks", non-strict) + recent session history!
	outCompact := runHook(hooks.HostCodex, hooks.SessionStart, map[string]any{
		"cwd":        workspace,
		"session_id": sessA,
		"source":     "compact",
	}, codexCfg)
	var codexCompact struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	must(json.Unmarshal(outCompact, &codexCompact))
	if codexCompact.HookSpecificOutput.HookEventName != hooks.SessionStart {
		t.Fatalf("compact_restore hookEventName = %q, want SessionStart", codexCompact.HookSpecificOutput.HookEventName)
	}
	if !strings.Contains(codexCompact.HookSpecificOutput.AdditionalContext, "Recent session history") ||
		!strings.Contains(codexCompact.HookSpecificOutput.AdditionalContext, "这几个问题我没看懂") {
		t.Fatalf("compact_restore missing recent session history: %s", outCompact)
	}
	reqs, ress = countingEng.snapshot()
	if len(reqs) != 2 {
		t.Fatalf("compact_restore engine searches = %d, want 2", len(reqs))
	}
	compactReq, compactRes := reqs[1], ress[1]
	if compactReq.Mode != engine.SearchModeChunks || compactReq.Limit != 20 || compactReq.Filters.StrictHookRelevance {
		t.Fatalf("compact_restore engine request mismatch: %+v", compactReq)
	}
	if len(compactRes.Hits) < 8 {
		t.Fatalf("compact_restore recovered %d hits, want >= 8", len(compactRes.Hits))
	}

	// --- Antigravity wire format parity (injectSteps): greeting -> cross-wording synonym query ---
	const sessAgy = "sess-fast-agy"
	outAgy1 := runHook(hooks.HostAntigravity, hooks.PreInvocation, map[string]any{
		"workspacePaths": []string{workspace},
		"conversationId": sessAgy,
		"lastUserInput":  "你好",
	}, agyCfg)
	if string(outAgy1) != "{}" {
		t.Fatalf("Antigravity Turn 1 greeting = %s, want {}", outAgy1)
	}
	reqs, _ = countingEng.snapshot()
	if len(reqs) != 2 {
		t.Fatalf("Antigravity Turn 1 greeting triggered engine search: count=%d, want 2", len(reqs))
	}
	outAgy2 := runHook(hooks.HostAntigravity, hooks.PreInvocation, map[string]any{
		"workspacePaths": []string{workspace},
		"conversationId": sessAgy,
		"lastUserInput":  "tool_evidence 开关",
	}, agyCfg)
	var agyResp struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	must(json.Unmarshal(outAgy2, &agyResp))
	if len(agyResp.InjectSteps) != 1 || !strings.Contains(agyResp.InjectSteps[0].SystemMessage.SystemMessage, "工具轨迹开关") {
		t.Fatalf("Antigravity Turn 2 injectSteps missing distilled memory: %s", outAgy2)
	}

	// --- Session B (fresh session, negative query): "今天杭州天气怎么样" -> neutral "{}" (0 hits, 0 noise) ---
	reqs, _ = countingEng.snapshot()
	beforeB := len(reqs)
	if beforeB != 3 {
		t.Fatalf("Antigravity Turn 2 engine search count = %d, want 3", beforeB)
	}
	outB := runHook(hooks.HostCodex, hooks.UserPromptSubmit, map[string]any{
		"cwd":        workspace,
		"session_id": "sess-fast-B",
		"turn_id":    "turn-1",
		"prompt":     "今天杭州天气怎么样",
	}, codexCfg)
	if string(outB) != "{}" {
		t.Fatalf("Session B negative query = %s, want {}", outB)
	}
	reqs, ress = countingEng.snapshot()
	if len(reqs) != beforeB+1 {
		t.Fatalf("expected Session B to execute 1 strict engine search, total searches = %d (before=%d)", len(reqs), beforeB)
	}
	if len(ress[len(ress)-1].Hits) != 0 {
		t.Fatalf("Session B negative query returned %d hits, want 0: %+v", len(ress[len(ress)-1].Hits), ress[len(ress)-1].Hits)
	}

	// --- Session C (fresh session, single-CJK negative query): "修" -> neutral "{}" (0 hits, 0 noise) ---
	// Note: "修" is also filtered at gateway (trivialHookPrompt: <4 runes, no ASCII alnum) AND would return 0 hits at native engine!
	// Also test a 4-rune pure negative query with single-CJK char or direct engine strict abstention, plus Session C "修" via hooks.Handle.
	beforeC := len(reqs)
	outC := runHook(hooks.HostCodex, hooks.UserPromptSubmit, map[string]any{
		"cwd":        workspace,
		"session_id": "sess-fast-C",
		"turn_id":    "turn-1",
		"prompt":     "修",
	}, codexCfg)
	if string(outC) != "{}" {
		t.Fatalf("Session C single-CJK query = %s, want {}", outC)
	}
	// Verify the native engine itself also abstains (0 hits) on "修" under StrictHookRelevance=true.
	strictSingle, err := nativeEng.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: "ds-fast"}},
		Query:   "修",
		Mode:    engine.SearchModeChunks,
		Limit:   5,
		Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: true},
	})
	must(err)
	if !strictSingle.OK || len(strictSingle.Hits) != 0 {
		t.Fatalf("native engine strict single-CJK '修' hits = %+v, want 0", strictSingle.Hits)
	}
	reqs, _ = countingEng.snapshot()
	if len(reqs) != beforeC {
		t.Fatalf("Session C trivial '修' should not trigger extra gateway engine search, got %d vs %d", len(reqs), beforeC)
	}
}
