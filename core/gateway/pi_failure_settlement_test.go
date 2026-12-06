package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestPiFailureSettlementDecisions(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		code       string
		status     int
		wantPhase  string
		wantReason string
	}{
		{"pi_connection_failed", 502, settlementBackoff, "pi_connection_failed"},
		{"pi_stream_disconnected", 502, settlementBackoff, "pi_stream_disconnected"},
		{"pi_upstream_error", 502, settlementBackoff, "pi_upstream_error"},
		{"pi_rate_limited", 429, settlementBackoff, "pi_rate_limited"},
		{"pi_quota_exceeded", 429, settlementBackoff, "pi_quota_exceeded"},
		{"pi_authentication_required", 409, settlementPermanent, "pi_authentication_required"},
		{"pi_context_exceeded", 400, settlementPermanent, "pi_context_exceeded"},
		{"pi_output_limit", 502, settlementPermanent, "pi_output_limit"},
		{"pi_model_failed", 502, settlementPermanent, "pi_model_failed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := bridge.NewBridgeError(tc.code, tc.status, bridge.DispatchPhaseTerminal, nil)
			got := DecideSettlement(ctx, engine.ExtractResult{}, err)
			if got.NextPhase != tc.wantPhase || got.ReasonCode != tc.wantReason {
				t.Fatalf("DecideSettlement(%s) = %+v, want phase=%s reason=%s", tc.code, got, tc.wantPhase, tc.wantReason)
			}
		})
	}
}

// TestLivePiRealNetworkDropAndAutoRecoveryProof runs the REAL `pi` binary against
// a local fault-injecting OpenAI Responses HTTP server wired through the real
// completion bridge, native engine, gateway InboxWorker, and Unified v30 SQLite
// store. Gate behind MEMLANE_LIVE_PI_FAULT_PROOF=1 so regular offline unit tests
// stay fast and hermetic.
func TestLivePiRealNetworkDropAndAutoRecoveryProof(t *testing.T) {
	if os.Getenv("MEMLANE_LIVE_PI_FAULT_PROOF") != "1" {
		t.Skip("set MEMLANE_LIVE_PI_FAULT_PROOF=1 to run live pi fault-injection proof")
	}
	piBin, err := exec.LookPath("pi")
	if err != nil {
		t.Skipf("pi binary not on PATH: %v", err)
	}

	// Local OpenAI Responses API fault-injection server.
	var mode atomic.Int32 // 0=ok, 1=hijack_drop, 2=http_429, 3=http_502, 4=http_401
	var reqCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		_, _ = io.ReadAll(r.Body)
		switch mode.Load() {
		case 1:
			// Simulate mid-stream TCP drop after headers + partial SSE frame.
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
			_, _ = buf.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_drop\",\"status\":\"in_progress\"}}\n\n")
			_ = buf.Flush()
			_ = conn.Close()
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit exceeded, please retry","type":"rate_limit_error"}}`))
		case 3:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"502 Bad Gateway from upstream"}}`))
		case 4:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"401 Incorrect API key provided","type":"invalid_api_key"}}`))
		default:
			payload := map[string]any{
				"lessons": []map[string]any{{
					"title":          "网络抖动后自动退避重试恢复记忆提炼",
					"statement":      "pi 驱动识别断网与瞬态异常后进入 retry_backoff，网络恢复后 InboxWorker 自动重试并入库。",
					"why_learned":    "真实断网注入实测验证",
					"lesson_type":    "state",
					"state_key":      "pi-network-recovery-proof",
					"source_indices": []int{1},
					"search_terms":   []string{"pi_connection_failed", "retry_backoff"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "retry_backoff"}},
				}},
				"entities": []map[string]any{{
					"name":        "pi 桥接重试",
					"entity_type": "component",
					"summary":     "处理 pi 断网与瞬态故障的退避重试机制",
					"aliases":     []string{"pi_connection_failed"},
				}},
				"edges": []map[string]any{},
			}
			jsonText, _ := json.Marshal(payload)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			events := []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "resp_ok", "status": "in_progress"}},
				{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}},
				{"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": string(jsonText)},
				{"type": "response.output_text.done", "item_id": "msg_1", "output_index": 0, "content_index": 0, "text": string(jsonText)},
				{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": string(jsonText)}}}},
				{"type": "response.completed", "response": map[string]any{
					"id": "resp_ok", "status": "completed",
					"output": []any{map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": string(jsonText)}}}},
					"usage":  map[string]any{"input_tokens": 100, "output_tokens": 80, "total_tokens": 180},
				}},
			}
			for _, ev := range events {
				b, _ := json.Marshal(ev)
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], b)
			}
		}
	}))
	defer upstream.Close()

	// Helper that builds an isolated pi authHome pointing deepseek baseUrl at baseURL.
	makeAuthHome := func(baseURL string) string {
		dir := t.TempDir()
		models := fmt.Sprintf(`{"providers":{"deepseek":{"baseUrl":%q,"api":"openai-completions","apiKey":"test-dummy-key","models":[{"id":"deepseek-flash","name":"DeepSeek Flash","api":"openai-completions","reasoning":false,"input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"contextWindow":128000,"maxTokens":8192}]}}}`, baseURL)
		must(t, os.WriteFile(filepath.Join(dir, "models.json"), []byte(models), 0o600))
		must(t, os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{}`), 0o600))
		return dir
	}

	// Obtain a guaranteed-closed loopback port for real ECONNREFUSED / fetch failed.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	closedURL := "http://" + closedLn.Addr().String()
	_ = closedLn.Close()

	var schemaMap map[string]any
	must(t, json.Unmarshal(native.CodingDistillAndGraphSchema, &schemaMap))
	// Ensure strict required fields for transport schema.
	runDirectPi := func(authHome string) (*bridge.BridgeError, string) {
		req := &bridge.ParsedRequest{
			System:          "Return JSON only.",
			Prompt:          "Test prompt",
			OriginalSchema:  schemaMap,
			TransportSchema: schemaMap,
		}
		var traced []bridge.TraceEvent
		opts := bridge.ExecOptions{
			RequestID:         "proof-req",
			BridgeKind:        "pi",
			Executable:        piBin,
			AuthHome:          authHome,
			Model:             "deepseek-flash",
			BridgeProvider:    "deepseek",
			Defaults:          &agents.ModelDefaults{Model: "deepseek-flash", Provider: "deepseek", Source: agents.ExplicitModelSource},
			WorkspaceRoot:     t.TempDir(),
			SchemaEventPrefix: "memlane_proof",
			SchemaName:        "CodingDistillAndGraph",
			IdleTimeout:       20 * time.Second,
			TurnTimeout:       30 * time.Second,
			OnTrace:           func(ev bridge.TraceEvent) { traced = append(traced, ev) },
		}
		out, err := bridge.ExecutePi(t.Context(), opts, req)
		if err == nil {
			return nil, out
		}
		var be *bridge.BridgeError
		if !strings.Contains(err.Error(), "pi_") {
			t.Fatalf("unexpected non-pi error: %v", err)
		}
		be, _ = err.(*bridge.BridgeError)
		if be == nil {
			t.Fatalf("expected *bridge.BridgeError, got %T: %v", err, err)
		}
		t.Logf("REAL pi 0.84.1 returned: code=%s status=%d class=%s traces=%+v", be.Code, be.Status, be.FaultClass(), traced)
		return be, ""
	}

	// 1. REAL closed port (network unreachable / ECONNREFUSED)
	t.Run("1_real_network_drop_ECONNREFUSED", func(t *testing.T) {
		be, _ := runDirectPi(makeAuthHome(closedURL))
		if be == nil || be.Code != "pi_connection_failed" {
			t.Fatalf("expected pi_connection_failed from real closed port, got %+v", be)
		}
		if d := DecideSettlement(t.Context(), engine.ExtractResult{}, be); d.NextPhase != settlementBackoff {
			t.Fatalf("expected retry_backoff, got %+v", d)
		}
	})

	// 2. REAL mid-stream TCP socket kill
	t.Run("2_real_mid_stream_tcp_drop", func(t *testing.T) {
		mode.Store(1)
		be, _ := runDirectPi(makeAuthHome(upstream.URL))
		if be == nil || (be.Code != "pi_stream_disconnected" && be.Code != "pi_connection_failed") {
			t.Fatalf("expected pi_stream_disconnected or pi_connection_failed on TCP drop, got %+v", be)
		}
		if d := DecideSettlement(t.Context(), engine.ExtractResult{}, be); d.NextPhase != settlementBackoff {
			t.Fatalf("expected retry_backoff, got %+v", d)
		}
	})

	// 3. REAL HTTP 429
	t.Run("3_real_http_429_rate_limit", func(t *testing.T) {
		mode.Store(2)
		be, _ := runDirectPi(makeAuthHome(upstream.URL))
		if be == nil || be.Code != "pi_rate_limited" {
			t.Fatalf("expected pi_rate_limited on HTTP 429, got %+v", be)
		}
		if d := DecideSettlement(t.Context(), engine.ExtractResult{}, be); d.NextPhase != settlementBackoff {
			t.Fatalf("expected retry_backoff, got %+v", d)
		}
	})

	// 4. REAL HTTP 502
	t.Run("4_real_http_502_bad_gateway", func(t *testing.T) {
		mode.Store(3)
		be, _ := runDirectPi(makeAuthHome(upstream.URL))
		if be == nil || be.Code != "pi_upstream_error" {
			t.Fatalf("expected pi_upstream_error on HTTP 502, got %+v", be)
		}
		if d := DecideSettlement(t.Context(), engine.ExtractResult{}, be); d.NextPhase != settlementBackoff {
			t.Fatalf("expected retry_backoff, got %+v", d)
		}
	})

	// 5. REAL HTTP 401 (counter-example: must fail fast to failed_permanent, NO retry)
	t.Run("5_real_http_401_fails_fast", func(t *testing.T) {
		mode.Store(4)
		be, _ := runDirectPi(makeAuthHome(upstream.URL))
		if be == nil || be.Code != "pi_authentication_required" {
			t.Fatalf("expected pi_authentication_required on HTTP 401, got %+v", be)
		}
		if d := DecideSettlement(t.Context(), engine.ExtractResult{}, be); d.NextPhase != settlementPermanent {
			t.Fatalf("expected failed_permanent on 401, got %+v", d)
		}
	})

	// 6. FULL END-TO-END AUTO-RECOVERY:
	//    Real gateway -> real completion bridge -> real pi 0.84.1 -> fault proxy (TCP drop #1, then healthy #2)
	//    -> SQLite messages transitions: queued -> retry_backoff (attempt 1) -> succeeded -> real memory committed!
	t.Run("6_full_e2e_network_drop_to_auto_recovery_in_sqlite", func(t *testing.T) {
		mode.Store(1) // Start with network drop (TCP kill)!
		authHome := makeAuthHome(upstream.URL)
		compToken := "proof-bridge-token-0123456789abcdef"
		compSrv, err := completion.NewServer(completion.Config{
			Token:       compToken,
			IdleTimeout: 20 * time.Second,
			TurnTimeout: 30 * time.Second,
			Gate: completion.StaticProfileGate{Profile: &completion.ActiveProfile{
				Mode:           "agent_bridge",
				BridgeKind:     "pi",
				Model:          "deepseek-flash",
				BridgeProvider: "deepseek",
				Executable:     piBin,
				AuthHome:       authHome,
				Defaults:       &agents.ModelDefaults{Model: "deepseek-flash", Provider: "deepseek", Source: agents.ExplicitModelSource},
			}},
			BridgeOptionsCustomizer: func(opts *bridge.ExecOptions) {
				opts.WorkspaceRoot = t.TempDir()
			},
		})
		must(t, err)
		compAddr, err := compSrv.StartLoopback("127.0.0.1:0")
		must(t, err)
		defer func() { _ = compSrv.Shutdown(context.Background()) }()

		storeRoot := t.TempDir()
		store, err := domain.OpenStore(filepath.Join(storeRoot, "memlane.sqlite3"))
		must(t, err)
		defer func() { _ = store.Close() }()

		eng, err := native.OpenWithHandles(t.Context(), native.Config{
			StorePath:      storeRoot,
			OutputLanguage: "zh-CN",
		}, store.SQLiteHandles())
		must(t, err)
		defer func() { _ = eng.Close() }()
		_, err = eng.ApplyModel(t.Context(), engine.ApplyModelRequest{
			OperationID:    "proof-apply",
			OutputLanguage: "zh-CN",
			GenerationConfig: map[string]any{
				"mode":     "agent_bridge",
				"provider": "deepseek",
				"model":    "deepseek-flash",
				"endpoint": "http://" + compAddr + "/v1",
				"api_key":  compToken,
			},
		})
		must(t, err)

		must(t, store.UpsertProject(t.Context(), domain.Project{ID: "p", Name: "memlane", DatasetID: "ds", AutoCapture: true, Aliases: []string{t.TempDir()}}))
		must(t, store.ConnectAgent(t.Context(), domain.Agent{ID: "agent", Name: "Antigravity", Kind: "antigravity"}))
		seedDefaultActiveGeneration(t, store)
		srv := newTestGateway(t, Config{
			Store:           store,
			Engine:          eng,
			Models:          eng,
			ManagementToken: testManagement,
			AgentTokens:     map[string]string{"agent": testAgent},
			InProcessBridge: true,
			InboxWorkers:    1,
		})
		grantTestProject(t, srv, domain.AccessMaintain)

		// Ingest 1 QA; first ProcessOnce delivers AND runs extraction attempt #1 under REAL TCP drop
		// -> MUST land in retry_backoff (NOT failed_permanent!).
		qaTask := agentRequest(t, srv, "/ingest", `{
			"project_id":"p","session_id":"s-proof","message_id":"m1","kind":"capture_qa",
			"content":{"question":"断网后能否自动重试恢复？","answer":"pi 驱动分类出断网后进入 retry_backoff，网络恢复后自动提炼入库。"}
		}`, http.StatusAccepted)["inbox_id"].(string)
		for range 2 {
			worked, err := srv.Inbox().ProcessOnce(t.Context())
			must(t, err)
			if !worked {
				break
			}
		}
		var phase1, ready1, errCode1 string
		var attempts1 int
		must(t, store.Reader().QueryRowContext(t.Context(),
			`SELECT extract_phase, extract_ready_at, coalesce(json_extract(meta_json,'$.extract_error_code'),''), coalesce(json_extract(meta_json,'$.extract_attempts'),0) FROM messages WHERE task_id=?`, qaTask).
			Scan(&phase1, &ready1, &errCode1, &attempts1))
		t.Logf("AFTER REAL TCP DROP: phase=%s err_code=%s attempts=%d ready_at=%s", phase1, errCode1, attempts1, ready1)
		if phase1 != "retry_backoff" || attempts1 != 1 || ready1 == "" {
			t.Fatalf("expected retry_backoff(attempt=1) after real TCP drop, got phase=%s code=%s attempts=%d ready=%s", phase1, errCode1, attempts1, ready1)
		}

		// Now heal the network and fast-forward the 30s backoff clock (simulating 30s elapsed).
		mode.Store(0)
		must(t, store.WriteTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE messages SET extract_ready_at=? WHERE task_id=?`, domain.FormatUTCMicro(time.Now().UTC().Add(-time.Second)), qaTask)
			return err
		}))

		// Attempt #2 runs automatically with ZERO manual retry button -> MUST succeed and write memory!
		processExpectedInboxWork(t, srv)
		var phase2 string
		var memCount int
		var memTitle string
		must(t, store.Reader().QueryRowContext(t.Context(), `SELECT extract_phase FROM messages WHERE task_id=?`, qaTask).Scan(&phase2))
		must(t, store.Reader().QueryRowContext(t.Context(), `SELECT count(*), coalesce(min(title),'') FROM memories WHERE lifecycle_state='active'`).Scan(&memCount, &memTitle))
		t.Logf("AFTER NETWORK HEALED & AUTO-RETRY: phase=%s active_memories=%d title=%q", phase2, memCount, memTitle)
		if phase2 != "succeeded" || memCount < 1 {
			t.Fatalf("expected auto-recovery to succeeded with >=1 memory, got phase=%s memCount=%d", phase2, memCount)
		}
	})
}
