package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
)

type v31QueuedCompleter struct {
	responses []string
	idx       int
}

func (*v31QueuedCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c *v31QueuedCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "LessonAdjudication" {
		return native.CompletionResponse{Content: `{"decisions":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	if c.idx >= len(c.responses) {
		return native.CompletionResponse{Content: `{"lessons":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	out := c.responses[c.idx]
	c.idx++
	return native.CompletionResponse{Content: out, ModelDigest: req.ExpectedModelDigest}, nil
}

// TestV31RetrievalAndBurstGuardEndToEnd verifies Unified Schema v31 end-to-end:
// 1. synonym_tokens non-empty indexing in search_chunks
// 2. [mem:<id> | session:<sid> | date:<date>] provenance formatting in L1 recall
// 3. Dual-gated <25-token L1 zero-hit hint (historical cue + non-strict probe hit vs unrelated prompt)
// 4. L2 raw_qa reserved quota + superseded_memory_exists flag on superseded raw_qa
// 5. MCP burstGuard (capacity=6 -> 7th rapid call returns non-fatal rate_limited=true)
func TestV31RetrievalAndBurstGuardEndToEnd(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	workspace := filepath.Join(root, "repo-v31")
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require(t, store.UpsertProject(ctx, domain.Project{
		ID: "proj-v31", Name: "v31", DatasetID: "ds-v31", AutoCapture: true, Aliases: []string{workspace},
	}))
	const (
		mgmtTok  = "v31-e2e-management-token-0123456789"
		agentTok = "v31-e2e-agent-token-0123456789"
	)
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: "agent-v31", Name: "agent-v31", Kind: "codex"}))
	maintain := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "proj-v31", AgentID: "agent-v31", Access: &maintain,
	}))

	completer := &v31QueuedCompleter{
		responses: []string{
			// Session 1: v1 state memory (will be superseded by session 2) + 4 extra distilled memories so raw_qa quota is exercised
			`{"lessons":[
				{"title":"发布通道策略","statement":"旧发布通道使用 canary-legacy 通道执行灰度验证。","why_learned":"初始发布约定","lesson_type":"state","state_key":"release_channel","source_indices":[1],"search_terms":["canary-legacy","release_channel","发布通道","灰度通道"]},
				{"title":"发布通道监控约定","statement":"发布通道每次切换后必须校验 canary_metrics 延迟指标。","why_learned":"监控规范","lesson_type":"convention","source_indices":[1],"search_terms":["release_channel","发布通道"]},
				{"title":"发布通道回滚步骤","statement":"发布通道出现异常时立即回滚 release_channel 配置。","why_learned":"回滚规范","lesson_type":"convention","source_indices":[1],"search_terms":["release_channel","发布通道"]},
				{"title":"发布通道权限说明","statement":"发布通道变更需维护权限并记录 release_channel 审计日志。","why_learned":"审计规范","lesson_type":"convention","source_indices":[1],"search_terms":["release_channel","发布通道"]},
				{"title":"发布通道签名要求","statement":"发布通道产物必须通过 release_channel 公证校验。","why_learned":"签名规范","lesson_type":"convention","source_indices":[1],"search_terms":["release_channel","发布通道"]}
			]}`,
			// Session 2: supersedes release_channel state_key
			`{"lessons":[
				{"title":"发布通道策略升级","statement":"发布通道已切换为 stable-ring，停用旧 canary-legacy 通道。","why_learned":"生产稳定化","lesson_type":"state","state_key":"release_channel","source_indices":[1],"search_terms":["stable-ring","release_channel","发布通道"]}
			]}`,
		},
	}

	stack, err := MountGatewayStack(StackConfig{
		Native: &native.Config{StorePath: root, Completer: completer},
		Config: gateway.Config{
			Store:           store,
			ManagementToken: mgmtTok,
			AgentTokens:     map[string]string{"agent-v31": agentTok},
		},
	})
	require(t, err)
	t.Cleanup(func() {
		_ = stack.Gateway.Shutdown(context.Background())
		_ = stack.Profiles.Close(context.Background())
		_ = stack.Engine.Close()
	})

	prof, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "v31-prof", Revision: 1, Mode: "agent_bridge", BridgeKind: "codex", Model: "v31-test",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))
	require(t, stack.Gateway.ApplyActiveGeneration(ctx))

	// Ingest + extract Session 1 and Session 2
	for _, sess := range []struct {
		id, date, q, a string
	}{
		{
			"sess-v31-1", "2026-12-01",
			"为什么发布通道最初选用 canary-legacy？",
			"最初 release_channel 使用 canary-legacy 通道，因为当时需要快速灰度验证 canary_metrics 并排查公证错误 err_canary_ticket_01。",
		},
		{
			"sess-v31-2", "2026-12-05",
			"现在发布通道切换成什么了？",
			"现在 release_channel 已正式切换为 stable-ring，停用旧 canary-legacy 通道。",
		},
	} {
		_, err := stack.Engine.Ingest(ctx, engine.IngestRequest{
			Scope:          engine.Scope{DatasetID: "ds-v31"},
			Kind:           engine.IngestKindCaptureQA,
			IdempotencyKey: "qa-" + sess.id,
			Content: map[string]any{
				"question":    sess.q,
				"answer":      sess.a,
				"agent_id":    "agent-v31",
				"session_id":  sess.id,
				"prompt_time": sess.date + "T10:00:00Z",
				"time":        sess.date + "T10:01:00Z",
			},
			SourceMeta: engine.SourceMeta{SessionID: sess.id, ContextDate: sess.date},
		})
		require(t, err)
		_, err = stack.Engine.Extract(ctx, engine.ExtractRequest{
			Scope:      engine.Scope{DatasetID: "ds-v31"},
			Mode:       engine.ExtractModeSessions,
			SessionIDs: []string{sess.id},
		})
		require(t, err)
	}

	// 1. Verify synonym_tokens non-empty indexing in search_chunks
	var synCount int
	require(t, store.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM search_chunks WHERE dataset_id='ds-v31' AND source_kind='memory' AND length(trim(synonym_tokens)) > 0`).
		Scan(&synCount))
	if synCount == 0 {
		t.Fatal("expected non-empty synonym_tokens in search_chunks for v31 distilled memories")
	}

	// 2. Verify [mem:<id> | session:<sid> | date:<date>] provenance formatting in L1 automatic recall
	postRecall := func(body map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		require(t, err)
		rec := testGatewayRequest(t, stack.Gateway.Handler(), http.MethodPost, "/recall", agentTok, string(raw), http.StatusOK)
		var out map[string]any
		require(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	l1Hit := postRecall(map[string]any{
		"project_id": "proj-v31",
		"session_id": "sess-l1-prov",
		"query":      "发布通道 release_channel stable-ring",
		"mode":       "chunks",
		"limit":      5,
	})
	l1Ctx, _ := l1Hit["context"].(string)
	if !strings.Contains(l1Ctx, "[mem:") || !strings.Contains(l1Ctx, "| session:sess-v31-") || !strings.Contains(l1Ctx, "| date:2026-12-") {
		t.Fatalf("L1 provenance tag missing from formatted context: %q", l1Ctx)
	}

	// 3. Verify dual-gated <25-token L1 zero-hit hint
	// 3a) Historical inquiry cue + strict 0-hit + non-strict probe >=1 hit (err_canary_ticket_01 is only in raw_qa, not distilled) -> emits hint
	l1HintResp := postRecall(map[string]any{
		"project_id": "proj-v31",
		"session_id": "sess-l1-hint",
		"query":      "之前为什么会报 err_canary_ticket_01",
		"mode":       "chunks",
		"limit":      5,
	})
	l1Hint, _ := l1HintResp["context"].(string)
	if !strings.Contains(l1Hint, "[Memlane:") || !strings.Contains(l1Hint, "MCP recall") {
		t.Fatalf("expected dual-gated L1 zero-hit hint, got %q", l1Hint)
	}
	// 3b) Unrelated prompt -> empty context (no hint)
	l1MissResp := postRecall(map[string]any{
		"project_id": "proj-v31",
		"session_id": "sess-l1-miss",
		"query":      "今天杭州天气怎么样",
		"mode":       "chunks",
		"limit":      5,
	})
	if ctxStr, _ := l1MissResp["context"].(string); ctxStr != "" {
		t.Fatalf("expected empty context on unrelated prompt, got %q", ctxStr)
	}

	// 4. Verify L2 MCP recall raw_qa reserved quota + superseded_memory_exists
	callMCP := func(id int, tool string, args map[string]any) map[string]any {
		t.Helper()
		reqBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		require(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(string(reqBody)))
		req.Header.Set("Authorization", "Bearer "+agentTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		stack.Gateway.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("MCP %s HTTP %d: %s", tool, rec.Code, rec.Body)
		}
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		require(t, json.Unmarshal(rec.Body.Bytes(), &rpc))
		if len(rpc.Result.Content) == 0 {
			t.Fatalf("MCP %s empty content: %s", tool, rec.Body)
		}
		var out map[string]any
		require(t, json.Unmarshal([]byte(rpc.Result.Content[0].Text), &out))
		return out
	}

	l2Out := callMCP(1, "recall", map[string]any{
		"project_id": "proj-v31",
		"query":      "发布通道 release_channel canary-legacy",
		"limit":      5,
	})
	rawHits, err := json.Marshal(l2Out["hits"])
	require(t, err)
	var hits []engine.SearchHit
	require(t, json.Unmarshal(rawHits, &hits))
	var sawRawQA, sawSupersededFlag bool
	for _, h := range hits {
		if h.SourceType == "raw_qa" {
			sawRawQA = true
			if v, ok := h.Metadata["superseded_memory_exists"].(bool); ok && v {
				sawSupersededFlag = true
			}
		}
	}
	if !sawRawQA || !sawSupersededFlag {
		t.Fatalf("expected L2 raw_qa quota hit with superseded_memory_exists=true, got hits=%+v", hits)
	}

	// 5. Verify MCP burstGuard (default capacity=6: calls 1..6 succeed, 7th returns rate_limited=true)
	// Call 1 already consumed 1 token above; run calls 2..6 (should NOT be rate-limited), then call 7 (MUST be rate-limited).
	for i := 2; i <= 6; i++ {
		res := callMCP(i, "recall", map[string]any{
			"project_id": "proj-v31",
			"query":      fmt.Sprintf("发布通道 %d", i),
			"limit":      4,
		})
		if limited, _ := res["rate_limited"].(bool); limited {
			t.Fatalf("call %d unexpectedly rate-limited before capacity 6 exhausted: %+v", i, res)
		}
	}
	seventh := callMCP(7, "recall", map[string]any{
		"project_id": "proj-v31",
		"query":      "发布通道 7",
		"limit":      4,
	})
	if limited, _ := seventh["rate_limited"].(bool); !limited {
		t.Fatalf("expected 7th rapid MCP recall to return rate_limited=true, got %+v", seventh)
	}
}
