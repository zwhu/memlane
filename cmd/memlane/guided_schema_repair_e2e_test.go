package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

type fakePiRecordedTurn struct {
	Attempt      int    `json:"attempt"`
	SystemPrompt string `json:"system_prompt"`
	UserMessage  string `json:"user_message"`
	SchemaJSON   string `json:"schema_json"`
}

var fakePiExtConstRe = regexp.MustCompile(`(?m)^const (digest|prefix) = "([^"]+)";$`)

// TestHelperFakePiGuidedRepair acts as a minimal pi RPC binary when invoked by
// bridge.ExecutePi inside TestGuidedSchemaRepairE2E.
func TestHelperFakePiGuidedRepair(t *testing.T) {
	if os.Getenv("MEMLANE_FAKE_PI_HELPER") != "1" {
		return
	}
	os.Exit(runFakePiGuidedRepairHelper(os.Args))
}

func runFakePiGuidedRepairHelper(args []string) int {
	var systemPrompt, extPath, provider, model string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--system-prompt":
			if i+1 < len(args) {
				systemPrompt = args[i+1]
				i++
			}
		case "--extension":
			if i+1 < len(args) {
				extPath = args[i+1]
				i++
			}
		case "--provider":
			if i+1 < len(args) {
				provider = args[i+1]
				i++
			}
		case "--model":
			if i+1 < len(args) {
				model = args[i+1]
				i++
			}
		}
	}
	extBytes, err := os.ReadFile(extPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read extension failed: %v\n", err)
		return 2
	}
	exports := map[string]string{}
	for _, m := range fakePiExtConstRe.FindAllStringSubmatch(string(extBytes), -1) {
		exports[m[1]] = m[2]
	}
	digest, prefix := exports["digest"], exports["prefix"]
	if digest == "" || prefix == "" {
		fmt.Fprintf(os.Stderr, "missing extension digest/prefix\n")
		return 3
	}

	attempt := nextFakePiAttempt(os.Getenv("MEMLANE_FAKE_PI_STATE"))

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	readRow := func() (map[string]any, error) {
		if !in.Scan() {
			if err := in.Err(); err != nil {
				return nil, err
			}
			return nil, errors.New("unexpected EOF")
		}
		var row map[string]any
		if err := json.Unmarshal(in.Bytes(), &row); err != nil {
			return nil, err
		}
		return row, nil
	}
	emit := func(v map[string]any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintln(os.Stdout, string(b))
	}
	state := map[string]any{
		"model":                 map[string]any{"provider": provider, "id": model},
		"isStreaming":           false,
		"isCompacting":          false,
		"pendingMessageCount":   0,
		"autoCompactionEnabled": false,
	}
	for _, cmd := range []string{"set_auto_retry", "set_auto_compaction", "get_state"} {
		row, err := readRow()
		if err != nil || row["type"] != cmd {
			fmt.Fprintf(os.Stderr, "expected %s, got %v (%v)\n", cmd, row["type"], err)
			return 4
		}
		var data map[string]any
		if cmd == "get_state" {
			data = state
		}
		emit(map[string]any{"type": "response", "command": cmd, "success": true, "id": row["id"], "data": data})
	}

	promptRow, err := readRow()
	if err != nil || promptRow["type"] != "prompt" {
		fmt.Fprintf(os.Stderr, "expected prompt, got %v (%v)\n", promptRow["type"], err)
		return 5
	}
	emit(map[string]any{"type": "response", "command": "prompt", "id": promptRow["id"], "success": true})

	fullMsg, _ := promptRow["message"].(string)
	if strings.Contains(fullMsg, "\nReturn only JSON matching:\n") {
		fmt.Fprintf(os.Stderr, "unexpected schema block inside user message\n")
		return 6
	}
	sysBody, schemaRaw, hasSchema := strings.Cut(systemPrompt, "\nReturn only JSON matching:\n")
	if !hasSchema || strings.TrimSpace(schemaRaw) == "" {
		fmt.Fprintf(os.Stderr, "missing schema block in --system-prompt\n")
		return 7
	}
	appendFakePiTurn(os.Getenv("MEMLANE_FAKE_PI_LOG"), fakePiRecordedTurn{
		Attempt:      attempt,
		SystemPrompt: sysBody,
		UserMessage:  fullMsg,
		SchemaJSON:   schemaRaw,
	})

	// Emit native schema evidence expected by bridge.ExecutePi.
	_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"type": prefix + "_bound", "schema_sha256": digest})
	_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"type": prefix + "_response", "schema_sha256": digest, "status": 200})

	var responsePayload map[string]any
	if attempt == 0 {
		// Attempt 0: search_terms is a string ("a,b") instead of array -> triggers
		// real bridge.ValidateOutput type_mismatch on lessons[0].search_terms (expected: array).
		responsePayload = map[string]any{
			"lessons": []map[string]any{{
				"title":          "Schema 自动修复回归验证记忆",
				"statement":      "结构化输出类型偏差应通过引导式系统提示自动修复并完成入库。",
				"why_learned":    "验证端到端引导式 schema 修复链路",
				"lesson_type":    "state",
				"state_key":      "guided-schema-repair-e2e",
				"source_indices": []int{1},
				"search_terms":   "a,b",
				"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "自动修复入库"}},
			}},
			"entities": []map[string]any{},
			"edges":    []map[string]any{},
		}
	} else {
		// Attempt 1: valid JSON matching CodingDistillAndGraphSchema (including wire enums).
		responsePayload = map[string]any{
			"lessons": []map[string]any{{
				"title":          "Schema 自动修复回归验证记忆",
				"statement":      "结构化输出类型偏差应通过引导式系统提示自动修复并完成入库。",
				"why_learned":    "验证端到端引导式 schema 修复链路",
				"lesson_type":    "state",
				"state_key":      "guided-schema-repair-e2e",
				"source_indices": []int{1},
				"search_terms":   []string{"a", "b"},
				"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "自动修复入库"}},
			}},
			"entities": []map[string]any{},
			"edges":    []map[string]any{},
		}
	}
	payloadBytes, _ := json.Marshal(responsePayload)
	emit(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":       "assistant",
			"stopReason": "stop",
			"content":    []any{map[string]any{"type": "text", "text": string(payloadBytes)}},
		},
	})
	emit(map[string]any{"type": "agent_end", "willRetry": false})
	emit(map[string]any{"type": "agent_settled"})

	finalState, err := readRow()
	if err != nil || finalState["type"] != "get_state" {
		fmt.Fprintf(os.Stderr, "expected final get_state, got %v (%v)\n", finalState["type"], err)
		return 6
	}
	emit(map[string]any{"type": "response", "command": "get_state", "success": true, "id": finalState["id"], "data": state})
	return 0
}

func nextFakePiAttempt(statePath string) int {
	raw, err := os.ReadFile(statePath)
	n := 0
	if err == nil {
		if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil {
			n = parsed
		}
	}
	_ = os.WriteFile(statePath, []byte(strconv.Itoa(n+1)), 0o600)
	return n
}

func appendFakePiTurn(logPath string, turn fakePiRecordedTurn) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	b, _ := json.Marshal(turn)
	_, _ = f.Write(append(b, '\n'))
}

type observingCompleter struct {
	inner native.Completer
	mu    sync.Mutex
	errs  []error
}

func (o *observingCompleter) Complete(ctx context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	res, err := o.inner.Complete(ctx, req)
	o.mu.Lock()
	o.errs = append(o.errs, err)
	o.mu.Unlock()
	return res, err
}

func (o *observingCompleter) Probe(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
	return o.inner.Probe(ctx, req)
}

type observingExtractEngine struct {
	*native.Engine
	mu      sync.Mutex
	results []engine.ExtractResult
}

func (o *observingExtractEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	res, err := o.Engine.Extract(ctx, req)
	o.mu.Lock()
	o.results = append(o.results, res)
	o.mu.Unlock()
	return res, err
}

type headerCapture struct {
	Status   int
	Location string
	Reason   string
	Expected string
}

type statusCapturingWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCapturingWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func makeFakePiExecutable(t *testing.T) (exePath, authHome, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "turns.jsonl")
	statePath := filepath.Join(dir, "attempt.txt")
	exePath = filepath.Join(dir, "fake-pi")
	script := fmt.Sprintf("#!/bin/sh\nexport MEMLANE_FAKE_PI_HELPER=1\nexport MEMLANE_FAKE_PI_LOG=%s\nexport MEMLANE_FAKE_PI_STATE=%s\nexec %s -test.run='^TestHelperFakePiGuidedRepair$' -- \"$@\"\n",
		shellSingleQuote(logPath),
		shellSingleQuote(statePath),
		shellSingleQuote(os.Args[0]),
	)
	if err := os.WriteFile(exePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	authHome = filepath.Join(dir, "pi-agent")
	if err := os.MkdirAll(authHome, 0o700); err != nil {
		t.Fatal(err)
	}
	models := `{"providers":{"deepseek":{"baseUrl":"http://127.0.0.1:1","api":"openai-completions","apiKey":"test-dummy-key","models":[{"id":"deepseek-flash","name":"DeepSeek Flash","api":"openai-completions"}]}}}`
	if err := os.WriteFile(filepath.Join(authHome, "models.json"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return exePath, authHome, logPath
}

func readFakePiTurns(t *testing.T, logPath string) []fakePiRecordedTurn {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake pi log: %v", err)
	}
	var turns []fakePiRecordedTurn
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var turn fakePiRecordedTurn
		if err := json.Unmarshal([]byte(line), &turn); err != nil {
			t.Fatalf("unmarshal fake pi turn %q: %v", line, err)
		}
		turns = append(turns, turn)
	}
	return turns
}

// TestGuidedSchemaRepairE2E proves the real wired stack across BOTH transports
// (in-process bridgeCompleter AND HTTP completion.Server + HTTPCompleter):
// fake pi -> real bridge.ExecutePi + bridge.ValidateOutput -> pi_schema_failed
// with (lessons[0].search_terms, type_mismatch, array) -> SanitizeBridgeError /
// X-Memlane-Output-Schema-* headers -> real native.Engine guided system-prompt
// retry -> byte-for-byte unchanged user message -> committed v30 SQLite memory.
func TestGuidedSchemaRepairE2E(t *testing.T) {
	for _, transport := range []string{"in_process_bridge_completer", "http_completion_server_and_http_completer"} {
		t.Run(transport, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			exePath, authHome, logPath := makeFakePiExecutable(t)
			profile := &completion.ActiveProfile{
				Mode:           "agent_bridge",
				BridgeKind:     "pi",
				Model:          "deepseek-flash",
				BridgeProvider: "deepseek",
				Executable:     exePath,
				AuthHome:       authHome,
				Defaults:       &agents.ModelDefaults{Model: "deepseek-flash", Provider: "deepseek", Source: agents.ExplicitModelSource},
			}
			gate := completion.StaticProfileGate{Profile: profile}
			sharedExec, err := completion.NewExecutor(completion.ExecutorConfig{
				IdleTimeout: 20 * time.Second,
				TurnTimeout: 30 * time.Second,
				Gate:        gate,
				BridgeOptionsCustomizer: func(opts *bridge.ExecOptions) {
					opts.WorkspaceRoot = t.TempDir()
				},
			})
			must(err)

			const compToken = "guided-repair-e2e-token-0123456789abcdef"
			var (
				completer   native.Completer
				endpoint    string
				httpMu      sync.Mutex
				httpHeaders []headerCapture
			)
			if transport == "in_process_bridge_completer" {
				completer = bridgeCompleter{executor: sharedExec}
				endpoint = gateway.InProcessBridgeEndpoint
			} else {
				compSrv, err := completion.NewServer(completion.Config{
					Token:          compToken,
					SharedExecutor: sharedExec,
				})
				must(err)
				httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					cw := &statusCapturingWriter{ResponseWriter: w, status: http.StatusOK}
					compSrv.Handler().ServeHTTP(cw, r)
					httpMu.Lock()
					httpHeaders = append(httpHeaders, headerCapture{
						Status:   cw.status,
						Location: w.Header().Get("X-Memlane-Output-Schema-Location"),
						Reason:   w.Header().Get("X-Memlane-Output-Schema-Reason"),
						Expected: w.Header().Get("X-Memlane-Output-Schema-Expected"),
					})
					httpMu.Unlock()
				}))
				defer httpSrv.Close()
				completer = native.NewHTTPCompleter()
				endpoint = httpSrv.URL + "/v1"
			}
			obsComp := &observingCompleter{inner: completer}

			storeRoot := t.TempDir()
			store, err := domain.OpenStore(filepath.Join(storeRoot, "memlane.sqlite3"))
			must(err)
			defer func() { _ = store.Close() }()

			eng, err := native.OpenWithHandles(t.Context(), native.Config{
				StorePath:      storeRoot,
				OutputLanguage: "zh-CN",
				Completer:      obsComp,
			}, store.SQLiteHandles())
			must(err)
			defer func() { _ = eng.Close() }()

			_, err = eng.ApplyModel(t.Context(), engine.ApplyModelRequest{
				OperationID:    "guided-repair-apply-" + transport,
				OutputLanguage: "zh-CN",
				GenerationConfig: map[string]any{
					"mode":     "agent_bridge",
					"provider": "deepseek",
					"model":    "deepseek-flash",
					"endpoint": endpoint,
					"api_key":  compToken,
				},
			})
			must(err)

			must(store.UpsertProject(t.Context(), domain.Project{
				ID: "p", Name: "memlane", DatasetID: "ds", AutoCapture: true, Aliases: []string{t.TempDir()},
			}))
			must(store.ConnectAgent(t.Context(), domain.Agent{ID: "agent", Name: "Antigravity", Kind: "antigravity"}))
			gp, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
				ProfileID:      "pi-guided-e2e",
				Mode:           "agent_bridge",
				BridgeKind:     "pi",
				BridgeProvider: "deepseek",
				Model:          "deepseek-flash",
			})
			must(err)
			must(store.SetActiveGeneration(t.Context(), gp.ProfileID, gp.Revision))

			obsEng := &observingExtractEngine{Engine: eng}
			const testManagement = "test-management-token-guided-repair"
			const testAgent = "test-agent-token-guided-repair"
			srv, err := gateway.NewServer(gateway.Config{
				Store:           store,
				Engine:          obsEng,
				Models:          eng,
				ManagementToken: testManagement,
				AgentTokens:     map[string]string{"agent": testAgent},
				InProcessBridge: transport == "in_process_bridge_completer",
				InboxWorkers:    1,
			})
			must(err)
			defer func() { _ = srv.Shutdown(context.Background()) }()
			testGatewayRequest(t, srv.Handler(), http.MethodPut, "/api/projects/p/acl/agent", testManagement, fmt.Sprintf(`{"access":%q}`, domain.AccessMaintain), http.StatusOK)

			ingestRec := testGatewayRequest(t, srv.Handler(), http.MethodPost, "/ingest", testAgent, fmt.Sprintf(`{
				"project_id":"p","session_id":"s-guided-%s","message_id":"m1","kind":"capture_qa",
				"content":{"question":"当模型把 search_terms 返回成逗号分隔字符串时如何恢复？","answer":"桥接层通过 ValidateOutput 输出精确字段定位和期望类型，引擎层在 Attempt 1 的 system 提示中追加约束并自动修复入库。"}
			}`, transport), http.StatusAccepted)
			var ingestOut map[string]any
			must(json.Unmarshal(ingestRec.Body.Bytes(), &ingestOut))
			qaTask := ingestOut["inbox_id"].(string)

			for range 4 {
				worked, err := srv.Inbox().ProcessOnce(t.Context())
				must(err)
				if !worked {
					break
				}
			}

			// 1. Verify ExtractResult observed ModelCalls == 2 and succeeded cleanly.
			obsEng.mu.Lock()
			results := slices.Clone(obsEng.results)
			obsEng.mu.Unlock()
			if len(results) != 1 {
				t.Fatalf("Extract invocations = %d, want 1", len(results))
			}
			if !results[0].OK || results[0].ModelCalls != 2 || results[0].Failure != nil || len(results[0].TouchedDocIDs) != 1 {
				t.Fatalf("unexpected ExtractResult: %+v", results[0])
			}

			// 2. Verify Completer observed Attempt 0 failure with all 3 allowlisted schema fields and Attempt 1 success.
			obsComp.mu.Lock()
			compErrs := slices.Clone(obsComp.errs)
			obsComp.mu.Unlock()
			if len(compErrs) != 2 || compErrs[0] == nil || compErrs[1] != nil {
				t.Fatalf("completer errs = %v, want [err, nil]", compErrs)
			}
			if transport == "in_process_bridge_completer" {
				var be *bridge.BridgeError
				if !errors.As(compErrs[0], &be) || be.Code != "pi_schema_failed" {
					t.Fatalf("in-process attempt 0 error = %T (%v), want *bridge.BridgeError(pi_schema_failed)", compErrs[0], compErrs[0])
				}
				if be.OutputSchemaLocation() != "lessons[0].search_terms" ||
					be.OutputSchemaReason() != bridge.SchemaReasonTypeMismatch ||
					be.OutputSchemaExpected() != "array" {
					t.Fatalf("in-process attempt 0 schema detail = (%q, %q, %q), want (lessons[0].search_terms, type_mismatch, array)",
						be.OutputSchemaLocation(), be.OutputSchemaReason(), be.OutputSchemaExpected())
				}
			} else {
				if compErrs[0].Error() != "pi_schema_failed" || engine.CompletionFault(compErrs[0]) != engine.FaultSchemaInvalid {
					t.Fatalf("http attempt 0 error = %v (fault=%v), want pi_schema_failed/FaultSchemaInvalid", compErrs[0], engine.CompletionFault(compErrs[0]))
				}
				httpMu.Lock()
				captured := slices.Clone(httpHeaders)
				httpMu.Unlock()
				if len(captured) != 2 {
					t.Fatalf("http responses = %d, want 2", len(captured))
				}
				if captured[0].Status != http.StatusBadGateway ||
					captured[0].Location != "lessons[0].search_terms" ||
					captured[0].Reason != bridge.SchemaReasonTypeMismatch ||
					captured[0].Expected != "array" {
					t.Fatalf("attempt 0 HTTP headers = %+v, want 502 + (lessons[0].search_terms, type_mismatch, array)", captured[0])
				}
				if captured[1].Status != http.StatusOK || captured[1].Location != "" || captured[1].Reason != "" || captured[1].Expected != "" {
					t.Fatalf("attempt 1 HTTP headers = %+v, want 200 with empty schema headers", captured[1])
				}
			}

			// 3. Verify fake pi observed 2 turns: Attempt 1 appended dry imperative system hint
			// referencing lessons[0].search_terms + array (specifically the type_mismatch branch),
			// kept user message byte-for-byte unchanged, and carried wire enums in the strict schema.
			turns := readFakePiTurns(t, logPath)
			if len(turns) != 2 {
				t.Fatalf("fake pi turns = %d, want 2", len(turns))
			}
			if turns[0].UserMessage == "" || turns[0].UserMessage != turns[1].UserMessage {
				t.Fatalf("user message mutated across retry:\nattempt0=%q\nattempt1=%q", turns[0].UserMessage, turns[1].UserMessage)
			}
			if !strings.HasPrefix(turns[1].SystemPrompt, turns[0].SystemPrompt+"\n") {
				t.Fatalf("attempt 1 system prompt did not append hint to attempt 0 system prompt")
			}
			hint := strings.TrimPrefix(turns[1].SystemPrompt, turns[0].SystemPrompt+"\n")
			if !strings.Contains(hint, "lessons[0].search_terms") || !strings.Contains(hint, "JSON array 类型") {
				t.Fatalf("attempt 1 system hint %q missing lessons[0].search_terms or JSON array 类型", hint)
			}
			if strings.Contains(hint, "a,b") || strings.Contains(hint, "上次") || strings.Contains(hint, "错误") {
				t.Fatalf("attempt 1 system hint %q leaked raw value or narrative wording", hint)
			}
			if !strings.Contains(turns[0].SchemaJSON, `"enum":["pitfall","state","convention","location","change","constraint","other"]`) ||
				!strings.Contains(turns[0].SchemaJSON, `"enum":["user","assistant","tool"]`) {
				t.Fatalf("rendered wire schema missing expected enums: %s", turns[0].SchemaJSON)
			}

			// 4. Verify v30 SQLite settled cleanly to succeeded (NEVER failed_permanent) with active memory committed.
			var phase, errCode string
			var attempts int
			must(store.Reader().QueryRowContext(t.Context(),
				`SELECT extract_phase, coalesce(json_extract(meta_json,'$.extract_error_code'),''), coalesce(json_extract(meta_json,'$.extract_attempts'),0) FROM messages WHERE task_id=?`, qaTask).
				Scan(&phase, &errCode, &attempts))
			if phase != "succeeded" || errCode != "" || attempts != 0 {
				t.Fatalf("messages row = (phase=%q, errCode=%q, attempts=%d), want (succeeded, '', 0)", phase, errCode, attempts)
			}
			var memCount int
			var memTitle string
			must(store.Reader().QueryRowContext(t.Context(),
				`SELECT count(*), coalesce(min(title),'') FROM memories WHERE lifecycle_state='active'`).
				Scan(&memCount, &memTitle))
			if memCount != 1 || memTitle != "Schema 自动修复回归验证记忆" {
				t.Fatalf("active memories = (count=%d, title=%q), want (1, Schema 自动修复回归验证记忆)", memCount, memTitle)
			}
		})
	}
}
