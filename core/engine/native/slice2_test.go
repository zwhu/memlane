package native

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

type completionFunc func(context.Context, CompletionRequest) (string, error)

func (f completionFunc) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	content, err := f(ctx, req)
	return CompletionResponse{Content: content}, err
}
func (f completionFunc) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestComputeModelDigestPythonParity(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{
		{0, "4ebf44294c900d15db7e96aedde85cdc35e96a344df3a2ecff81fda0647fd1d8"},
		{1, "711e8cfbbe45a3acb5726dc1a2c7aa6791ae350c6e6ef0f606581fc621a36fee"},
		{0.00001, "0e02969038a271711bd47ccde68adda64de7cf1f67afc9ed26bcd1e9058b8a86"},
		{0.0001, "474d62f3d15883ca3509bd6bd901075acaed2d925fa36a1284559d1b3aa3232b"},
	} {
		got, err := ComputeModelDigest(map[string]any{"mode": "provider", "model": "gpt-5", "temperature": tc.value})
		must(t, err)
		if got != tc.want {
			t.Errorf("%v: %s", tc.value, got)
		}
	}
	got, err := ComputeModelDigest(map[string]any{"mode": "provider", "model": "m\u2028\u2029x", "ollama_schema_evidence": map[string]string{"status": "verified", "contract": "ollama-native-nonce-v1"}})
	must(t, err)
	if got != "fe5c73a360fdff7ac6c92fedac2f6db693d1f4dd18f32ddb655018f4c319d565" {
		t.Fatal(got)
	}
	got, err = ComputeModelDigest(map[string]any{"typed": []int{4, 5}, "raw": json.Number("1.0")})
	must(t, err)
	if got != contentHash(`{"raw":1.0,"typed":[4,5]}`) {
		t.Fatal(got)
	}
}

func TestTurnsAndTracePhases(t *testing.T) {
	qa := func(id, second string) RawEntryRow {
		return RawEntryRow{ID: id, Kind: RawEntryKindQA, Payload: map[string]any{"time": "2026-12-01T00:00:" + second + "Z", "question": id, "answer": "response"}}
	}
	trace := func(id, second, command string) RawEntryRow {
		return RawEntryRow{ID: id, Kind: RawEntryKindTrace, Payload: map[string]any{"time": "2026-12-01T00:00:" + second + "Z", "origin_function": "Bash", "method_params": map[string]any{"command": command}}}
	}
	first, second := qa("q1", "10"), qa("q2", "20")
	second.Payload["prompt_time"] = "2026-12-01T00:00:14Z"
	turns := BuildTurns([]RawEntryRow{second, trace("t2", "15", "go test ./..."), trace("t1", "12", "rg file"), first})
	if len(turns) != 2 || turns[0].QAEntryID != "q1" || turns[0].Traces[0].ID != "t1" || turns[1].Traces[0].ID != "t2" {
		t.Fatalf("%+v", turns)
	}
	windows, deferred := PackBudgetWindows(turns, []string{"t1", "t2"}, 0)
	if len(windows) != 1 || len(deferred) != 0 ||
		!strings.Contains(windows[0].LeadInContext, "[Context for Turn 1 — read-only, do not cite]\nUser: q1\nAssistant: response\n") ||
		!strings.Contains(windows[0].LeadInContext, "[Context for Turn 2 — read-only, do not cite]\nUser: q2\nAssistant: response\n") ||
		!strings.Contains(windows[0].FormattedText, "[Turn 2]\n") || strings.Contains(windows[0].FormattedText, "User: q2") ||
		strings.Contains(windows[0].FormattedText, "[entry_id=q2]") || !slices.Equal(windows[0].ClaimedEntryIDs, []string{"t1", "t2"}) {
		t.Fatalf("%+v %v", windows, deferred)
	}
	windows, _ = PackBudgetWindows(BuildTurns([]RawEntryRow{first}), []string{"q1"}, 0)
	if len(windows) != 1 || !strings.Contains(windows[0].FormattedText, "[#1]") {
		t.Fatal(windows)
	}
	for _, tc := range []struct {
		command string
		phase   TracePhase
	}{
		{"rg 'a; rm file' | head -20", PhaseExplore},
		{"cat <<'EOF'\nrm file\nEOF\ngo test ./...", PhaseVerify},
		{"env GOFLAGS=-v timeout 10 bash -lc 'git -C project status && go vet ./...'", PhaseVerify},
		{"cat <<EOF > file\nhello\nEOF\nls", PhaseChange},
		{"python3 - <<'PY'\nfrom pathlib import Path\nPath('file').write_text('new')\nPY", PhaseChange},
		{"python3 -c 'import json; print(json.loads(1))'", PhaseExplore},
		{"python3 -c 'import numpy'", PhaseVerify},
		{"./scripts/test-catalog", PhaseVerify},
		{"mkdir /tmp/scratch; echo hi >/dev/null", ""},
		{"git status; git add file", PhaseChange},
		{"gofmt -w file.go", PhaseChange},
	} {
		if got := ClassifyTracePhase(trace("t", "00", tc.command)); got != tc.phase {
			t.Errorf("%q: %s want %s", tc.command, got, tc.phase)
		}
	}
	var many []RawEntryRow
	var ids []string
	for i := 0; i < MaxEntriesPerWindow*maxWindowsPerRun+1; i++ {
		id := fmt.Sprintf("trace-%04d", i)
		many = append(many, trace(id, "12", "cat "+strings.Repeat("路径", 260)))
		ids = append(ids, id)
	}
	turns = BuildTurns(append([]RawEntryRow{first}, many...))
	windows, deferred = PackBudgetWindows(turns, ids, maxWindowsPerRun)
	var all []string
	for i, w := range windows {
		if w.WindowIndex != i || len(w.ClaimedEntryIDs) > MaxEntriesPerWindow || utf8.RuneCountInString(w.FormattedText+w.LeadInContext) > DefaultWindowMaxChars {
			t.Fatal(i, w.ClaimedEntryIDs)
		}
		all = append(all, w.ClaimedEntryIDs...)
	}
	all = append(all, deferred...)
	if len(windows) != maxWindowsPerRun || !slices.Equal(all, ids) || len(deferred) == 0 {
		t.Fatal(len(windows), len(all), len(deferred))
	}
	if summary := SummarizeTraces(many[:1]); !strings.Contains(summary, "[entry_id=trace-0000]") || utf8.RuneCountInString(summary) > 460 {
		t.Fatal(summary)
	}
}

func TestPackBudgetWindowsExactFinalRepresentation(t *testing.T) {
	turns := []Turn{
		{Request: strings.Repeat("先", MaxLeadInRunes)},
		{QAEntryID: "first", Request: strings.Repeat("问", MaxQAQuestionRunes), FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes)},
		{QAEntryID: "second", Request: strings.Repeat("问", MaxQAQuestionRunes), FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes)},
		{QAEntryID: "third", FinalAnswer: "答"},
	}
	ids := []string{"first", "second", "third"}
	windows, _ := PackBudgetWindows(turns, ids, 0)
	if len(windows) != 1 || utf8.RuneCountInString(windows[0].LeadInContext) != MaxLeadInRunes ||
		len(windows[0].ReadOnlyQATexts) != 1 || !strings.Contains(windows[0].LeadInContext, "User: "+windows[0].ReadOnlyQATexts[0]) {
		t.Fatal(len(windows))
	}
	spare := DefaultWindowMaxChars - utf8.RuneCountInString(windows[0].FormattedText+windows[0].LeadInContext)
	turns[3].FinalAnswer += strings.Repeat("答", spare)
	windows, _ = PackBudgetWindows(turns, ids, 0)
	if len(windows) != 1 || utf8.RuneCountInString(windows[0].FormattedText+windows[0].LeadInContext) != DefaultWindowMaxChars {
		t.Fatal("exact fit must stay in one window", len(windows))
	}
	turns[3].FinalAnswer += "答"
	windows, _ = PackBudgetWindows(turns, ids, 0)
	if len(windows) != 2 || !slices.Equal(windows[0].ClaimedEntryIDs, ids[:2]) ||
		!slices.Equal(windows[1].ClaimedEntryIDs, ids[2:]) || !strings.HasPrefix(windows[1].FormattedText, "[Turn 1]\n") {
		t.Fatal("one rune over must flush", len(windows))
	}
}

func TestPackBudgetWindowsContinuationAndClaimedQuery(t *testing.T) {
	turns := []Turn{
		{Request: "older context"},
		{QAEntryID: "qa", Request: "first question", FinalAnswer: "first answer", Feedback: "background feedback", ContextDate: "2026-12-03"},
		{QAEntryID: "next", Request: "next question", FinalAnswer: "next answer", ContextDate: "2026-12-02"},
	}
	ids := []string{"qa", "qa"}
	for i := range MaxEntriesPerWindow {
		id := fmt.Sprintf("trace-%d", i)
		ids = append(ids, id, id)
		turns[1].Traces = append(turns[1].Traces, RawEntryRow{
			ID: id, Kind: RawEntryKindTrace, Payload: map[string]any{"tool_name": "shell", "command": "go test ./..."},
		})
	}
	ids = append(ids, "next")
	windows, deferred := PackBudgetWindows(turns, ids, 0)
	if len(windows) != 2 || len(windows[0].ClaimedEntryIDs) != MaxEntriesPerWindow || len(deferred) != 0 {
		t.Fatal(len(windows), deferred)
	}
	if w := windows[0]; !strings.Contains(w.FormattedText, "[#1] [role=user] User: first question\n") ||
		!strings.Contains(w.FormattedText, "[#1] [role=assistant] Assistant: first answer\n") ||
		!strings.Contains(w.LeadInContext, "Feedback (read-only context): background feedback") ||
		!slices.Equal(w.ReadOnlyQATexts, []string{"older context"}) {
		t.Fatal(w)
	}
	w := windows[1]
	if w.WindowIndex != 1 || !slices.Equal(w.ClaimedEntryIDs, []string{"trace-39", "next"}) ||
		w.SessionDate != "2026-12-03" || !strings.HasPrefix(w.FormattedText, "[Turn 1 (continued)]\n[Phase: ") ||
		!strings.Contains(w.FormattedText, "[Turn 2]\n[#2] [role=user] User: next question\n") ||
		strings.Contains(w.FormattedText, "first question") ||
		!strings.HasPrefix(w.LeadInContext, "[Context for Turn 1 — read-only, do not cite]\n") ||
		!slices.Equal(w.ReadOnlyQATexts, []string{"first question", "first answer"}) ||
		w.QueryText != "shell\ngo test ./...\nnext question\nnext answer" {
		t.Fatal(w)
	}
	windows, _ = PackBudgetWindows([]Turn{{Traces: turns[1].Traces[:1]}}, []string{"trace-0"}, 0)
	if w := windows[0]; w.LeadInContext != "" || len(w.ReadOnlyQATexts) != 0 ||
		strings.Contains(w.FormattedText, "User:") || strings.Contains(w.FormattedText, "Assistant:") {
		t.Fatal(w)
	}
}

func TestPackBudgetWindowsLeadInClipping(t *testing.T) {
	var turns []Turn
	var ids []string
	for i := range MaxEntriesPerWindow {
		id := fmt.Sprintf("trace-%d", i)
		ids = append(ids, id)
		turns = append(turns, Turn{Request: "问", Traces: []RawEntryRow{{ID: id}}})
	}
	windows, _ := PackBudgetWindows(turns, ids, 0)
	var claimed []string
	for _, w := range windows {
		claimed = append(claimed, w.ClaimedEntryIDs...)
		if len(w.ReadOnlyQATexts) != len(w.ClaimedEntryIDs) || utf8.RuneCountInString(w.LeadInContext) > MaxLeadInRunes {
			t.Fatal(w)
		}
	}
	if !slices.Equal(claimed, ids) {
		t.Fatal(claimed)
	}

	turn := Turn{Request: strings.Repeat("问", MaxLeadInRunes), Traces: []RawEntryRow{{ID: "trace"}}}
	windows, _ = PackBudgetWindows([]Turn{turn}, []string{"trace"}, 0)
	turn.Traces[0].ID += strings.Repeat("字", DefaultWindowMaxChars)
	largeID, _ := PackBudgetWindows([]Turn{turn}, []string{turn.Traces[0].ID}, 0)
	if len(largeID) != 1 || largeID[0].FormattedText != windows[0].FormattedText ||
		largeID[0].LeadInContext != windows[0].LeadInContext ||
		utf8.RuneCountInString(largeID[0].LeadInContext) != MaxLeadInRunes ||
		len(largeID[0].ReadOnlyQATexts) != 1 {
		t.Fatal("entry ID changed projection or clipping")
	}
}

func graphJSON(index string) string {
	return fmt.Sprintf(`"entities":%s,"edges":[{%s"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]`, testEntities, index)
}

func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test signal")
	}
	var zero T
	return zero
}

func assertEngineCode(t *testing.T, err error, code string) {
	t.Helper()
	var detail *engine.EngineError
	if !errors.As(err, &detail) || detail.StatusCode != 409 || detail.Code != code {
		t.Fatalf("wanted HTTP 409 %s, got %v", code, err)
	}
}

func TestProbeOllamaWireAndCandidateIsolation(t *testing.T) {
	e, _ := openV30Test(t, nil)
	_, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: "active", GenerationConfig: map[string]any{"mode": "provider", "model": "active"}, OutputLanguage: "en"})
	must(t, err)
	before, err := e.ModelStatus(t.Context())
	must(t, err)
	calls := 0
	spoof, explicit := false, true
	e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "http://localhost:11434/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer candidate-key" {
			t.Errorf("unexpected destination %s", req.URL)
		}
		var payload map[string]any
		must(t, json.NewDecoder(req.Body).Decode(&payload))
		for _, key := range []string{"temperature", "max_tokens"} {
			v, ok := payload[key]
			if ok != explicit || explicit && v != float64(0) {
				t.Errorf("invalid %s: %v (present=%v)", key, v, ok)
			}
		}
		if payload["model"] != "qwen3:8b" {
			t.Errorf("model=%v", payload["model"])
		}
		prompt := payload["messages"].([]any)[0].(map[string]any)["content"].(string)
		content := "OK"
		if schema, ok := payload["response_format"].(map[string]any); ok {
			spec := schema["json_schema"].(map[string]any)
			if schema["type"] != "json_schema" || spec["strict"] != true {
				t.Error(schema)
			}
			switch spec["name"] {
			case "MemlaneNativeSchemaCheck":
				props := spec["schema"].(map[string]any)["properties"].(map[string]any)
				nonce := props["proof"].(map[string]any)["enum"].([]any)[0].(string)
				if len(nonce) != 32 || strings.Contains(prompt, nonce) || prompt != "Return exactly the plain text MEMLANE-SCHEMA-CHECK." {
					t.Error(prompt)
				}
				if spoof {
					nonce = "spoofed"
				}
				content = fmt.Sprintf(`{"proof":%q,"absent":null}`, nonce)
			case "MemlaneQualityCheck":
				content = `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`
			}
		}
		body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	req := engine.ProbeRequest{GenerationMode: "provider", Environment: map[string]string{
		"LLM_PROVIDER": "ollama", "LLM_ENDPOINT": "http://localhost:11434", "LLM_MODEL": "ollama_chat/qwen3:8b", "LLM_API_KEY": "candidate-key", "LLM_TEMPERATURE": "0", "LLM_MAX_COMPLETION_TOKENS": "0",
	}}
	got, err := e.ProbeModel(t.Context(), req)
	must(t, err)
	if got.Status != "passed" || !got.PlainPassed || !got.SchemaPassed || !got.QualityPassed || got.AdapterCalls != 3 {
		t.Fatal(got)
	}
	proof := got.Details["native_schema_evidence"].(map[string]any)
	if proof["endpoint_sha256"] != contentHash(req.Environment["LLM_ENDPOINT"]) || proof["model"] != req.Environment["LLM_MODEL"] || proof["contract"] != "ollama-native-nonce-v1" {
		t.Fatal(proof)
	}
	explicit, spoof = false, true
	delete(req.Environment, "LLM_TEMPERATURE")
	delete(req.Environment, "LLM_MAX_COMPLETION_TOKENS")
	got, err = e.ProbeModel(t.Context(), req)
	must(t, err)
	if got.Status != "failed" || got.SchemaPassed || got.AdapterCalls != 2 {
		t.Fatal(got)
	}
	callsBefore := calls
	for _, endpoint := range []string{"http://localhost.example:11434", "http://user@localhost:11434", "http://localhost:11434/v1", "http://localhost:11434/?x=1"} {
		req.Environment["LLM_ENDPOINT"] = endpoint
		got, err = e.ProbeModel(t.Context(), req)
		must(t, err)
		if got.Status != "failed" || got.AdapterCalls != 0 || calls != callsBefore {
			t.Fatal(endpoint, got, calls)
		}
	}
	after, err := e.ModelStatus(t.Context())
	must(t, err)
	if after != before {
		t.Fatal(before, after)
	}
}

func TestAgentBridgeProbeUsesCandidateEndpoint(t *testing.T) {
	e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
		t.Fatal("completion called on the installed bridge")
		return "", nil
	}))
	probe := engine.ProbeRequest{GenerationMode: "agent_bridge"}
	result, err := e.ProbeModel(t.Context(), probe)
	must(t, err)
	if result.Status != "passed" || result.AdapterCalls != 0 {
		t.Fatal(result)
	}
	calls := 0
	e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer candidate" {
			t.Error("probe did not use candidate bridge")
		}
		var payload struct {
			MaxTokens *int `json:"max_tokens"`
		}
		must(t, json.NewDecoder(req.Body).Decode(&payload))
		if payload.MaxTokens == nil || *payload.MaxTokens != 0 {
			t.Error("expected explicit zero from LLM_ARGS")
		}
		content := "OK"
		if calls == 2 {
			content = `{"ok":true,"summary":"Schema confirmed."}`
		}
		if calls == 3 {
			content = `{"ok":true,"summary":"本地目录保留端口 8743。"}`
		}
		body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	probe.Environment = map[string]string{"LLM_ENDPOINT": "http://127.0.0.1:18791/v1", "LLM_MODEL": "openai/candidate", "LLM_API_KEY": "candidate", "LLM_ARGS": `{"max_tokens":0}`}
	probe.Runtime = map[string]any{"output_language": "zh-CN"}
	result, err = e.ProbeModel(t.Context(), probe)
	must(t, err)
	if result.Status != "passed" || result.AdapterCalls != 3 || calls != 3 {
		t.Fatal(result, calls)
	}
}

func TestDefaultHTTPCompleterTimeouts(t *testing.T) {
	client := NewHTTPCompleter().Client
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == http.DefaultTransport || client.Timeout != 0 || transport.DialContext == nil ||
		transport.TLSHandshakeTimeout != 15*time.Second || transport.IdleConnTimeout != 90*time.Second ||
		transport.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("unexpected default completion transport: %+v", client)
	}
}

func TestHTTPCompleterBodyIdleTimeout(t *testing.T) {
	for _, trickle := range []bool{false, true} {
		t.Run(fmt.Sprintf("trickle=%t", trickle), func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			go func() {
				defer server.Close()
				req, err := http.ReadRequest(bufio.NewReader(server))
				if err != nil {
					return
				}
				if err := req.Body.Close(); err != nil {
					return
				}
				parts := []string{`{"choices":`, `[{`, `"message":`, `{`, `"content":`, `"OK"`, `}`, `}]}`}
				length := len(strings.Join(parts, ""))
				if _, err := fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", length); err != nil {
					return
				}
				if !trickle {
					_, _ = server.Read(make([]byte, 1))
					return
				}
				for _, part := range parts {
					time.Sleep(20 * time.Millisecond)
					if _, err := io.WriteString(server, part); err != nil {
						return
					}
				}
			}()

			transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				return client, nil
			}}
			defer transport.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			h := HTTPCompleter{Client: &http.Client{Transport: transport}, IdleReadTimeout: 60 * time.Millisecond}
			got, err := h.Complete(ctx, CompletionRequest{GenerationConfig: map[string]any{"endpoint": "http://test", "model": "test"}})
			if trickle {
				must(t, err)
				if got.Content != "OK" {
					t.Fatal(got)
				}
			} else {
				expectError(t, err, ErrCompleterUnavailable)
			}
		})
	}
}

func TestNoticeNativeAttribution(t *testing.T) {
	for _, file := range []string{"../../../NOTICE", "../../../THIRD_PARTY_LICENSES.md", "prompts/NOTICE"} {
		text, err := os.ReadFile(file)
		must(t, err)
		fragments := []string{"ec6f40859e5f2df9e7862dde27d580ac3268ed43", "turns.go", "extract.go", "conflicts.go",
			"prompts/coding_distill_and_graph.txt", "prompts/document_distill_and_graph.txt", "prompts/conflict_review.txt",
			"sqlite-vec", "Copyright (c) 2024 Alex Garcia", "MIT"}
		if strings.HasSuffix(file, "THIRD_PARTY_LICENSES.md") {
			fragments = append(fragments, "Permission is hereby granted", "THE SOFTWARE IS PROVIDED")
		}
		for _, fragment := range fragments {
			if !strings.Contains(string(text), fragment) {
				t.Errorf("%s is missing %q", file, fragment)
			}
		}
	}
	raw, err := os.ReadFile("../../../mygo.json")
	must(t, err)
	var manifest struct {
		Resources []string `json:"resources"`
	}
	must(t, json.Unmarshal(raw, &manifest))
	for _, resource := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_LICENSES.md"} {
		if !slices.Contains(manifest.Resources, resource) {
			t.Errorf("mygo.json is missing %s", resource)
		}
	}
}

func TestHTTPBridgePreservesMissingCodexModel(t *testing.T) {
	h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(
			`{"error":{"code":"codex_model_unavailable","message":"private upstream detail"}}`))}, nil
	})}}
	for _, mode := range []string{"agent_bridge", "provider"} {
		_, err := h.Complete(t.Context(), CompletionRequest{
			GenerationConfig: map[string]any{"mode": mode, "endpoint": "http://127.0.0.1/v1", "model": "retired", "api_key": "local"},
			JSONSchema:       json.RawMessage(`{"type":"object"}`),
		})
		if err == nil || strings.Contains(err.Error(), "private upstream detail") ||
			(completionErrorCode(err) == "codex_model_unavailable") != (mode == "agent_bridge") {
			t.Errorf("%s returned %v", mode, err)
		}
	}
}

func TestHTTPCompleterPreservesNamespacedModelsAcrossProbeAndComplete(t *testing.T) {
	for _, tc := range []struct{ provider, model, envModel string }{
		{"custom", "deepseek/deepseek-chat", "openai/deepseek/deepseek-chat"},
		{"custom", "openai/gpt-4o", "openai/gpt-4o"},
		{"ollama", "qwen3:8b", "ollama_chat/qwen3:8b"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			const endpoint = "http://localhost:11434"
			var models []string
			h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				var payload map[string]any
				must(t, json.NewDecoder(req.Body).Decode(&payload))
				model, _ := payload["model"].(string)
				models = append(models, model)
				content := "OK"
				if format, ok := payload["response_format"].(map[string]any); ok {
					spec := format["json_schema"].(map[string]any)
					content = `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`
					if spec["name"] == "MemlaneNativeSchemaCheck" {
						props := spec["schema"].(map[string]any)["properties"].(map[string]any)
						nonce := props["proof"].(map[string]any)["enum"].([]any)[0]
						content = fmt.Sprintf(`{"proof":%q,"absent":null}`, nonce)
					}
				}
				body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			out, err := h.Probe(t.Context(), engine.ProbeRequest{Model: tc.model, GenerationMode: "provider", Environment: map[string]string{
				"LLM_MODEL": tc.envModel, "LLM_PROVIDER": tc.provider, "LLM_ENDPOINT": endpoint,
			}})
			must(t, err)
			if out.Status != "passed" {
				t.Fatal(out)
			}
			_, err = h.Complete(t.Context(), CompletionRequest{
				GenerationConfig: map[string]any{"mode": "provider", "provider": tc.provider, "model": tc.model, "endpoint": endpoint},
				Messages:         []CompletionMessage{{Role: "user", Content: "Reply with OK."}},
			})
			must(t, err)
			if !slices.Equal(models, []string{tc.model, tc.model, tc.model, tc.model}) {
				t.Fatal(models)
			}
		})
	}
}

func TestTurnHeaderPreservesLongAuditAnswerAndHeadTailClips(t *testing.T) {
	const opening = "审计范围"
	const conclusion = "结论：尚未修复"
	answerOfSize := func(size int) string {
		return opening + strings.Repeat("证", size-utf8.RuneCountInString(opening+conclusion)) + conclusion
	}
	answer := answerOfSize(5000)
	header := turnHeader(Turn{Request: "Review", FinalAnswer: answer})
	if !strings.Contains(header, "\nAssistant: "+answer+"\n") {
		t.Fatal("5,000-rune answer was modified")
	}

	header = turnHeader(Turn{Request: answerOfSize(10000), FinalAnswer: answerOfSize(10000)})
	question, answer, ok := strings.Cut(strings.TrimPrefix(header, "User: "), "\nAssistant: ")
	if !ok {
		t.Fatal("missing assistant header")
	}
	for _, block := range []struct {
		name, text string
		limit      int
	}{
		{"question", question, MaxQAQuestionRunes},
		{"answer", strings.TrimSuffix(answer, "\n"), MaxQAAnswerRunes},
	} {
		if !utf8.ValidString(block.text) || utf8.RuneCountInString(block.text) != block.limit ||
			!strings.HasPrefix(block.text, opening) || !strings.HasSuffix(block.text, conclusion) ||
			!strings.Contains(block.text, "\n...[truncated]...\n") {
			t.Errorf("%s did not preserve both ends within its rune budget", block.name)
		}
	}
}

func TestHTTPCompleterBridgeHeaderTimeoutSelection(t *testing.T) {
	h := NewHTTPCompleter()
	if h.Client != defaultCompletionClient {
		t.Fatal("constructor should use the default client")
	}
	transport := func(bridge bool) *http.Transport {
		return h.completionClient(bridge).Transport.(*http.Transport)
	}
	if got := transport(true).ResponseHeaderTimeout; got != 6*time.Minute {
		t.Fatal(got)
	}
	if got := transport(false).ResponseHeaderTimeout; got != 90*time.Second {
		t.Fatal(got)
	}
	var override = 12 * time.Second
	e, _ := openV30TestConfig(t, Config{BridgeResponseHeaderTimeout: override})
	h = e.httpCompleter
	if transport(true).ResponseHeaderTimeout != override || transport(false).ResponseHeaderTimeout != 90*time.Second ||
		defaultBridgeCompletionClient.Transport.(*http.Transport).ResponseHeaderTimeout != 6*time.Minute {
		t.Fatal("default client override leaked across modes")
	}
	custom := &http.Transport{ResponseHeaderTimeout: time.Second}
	h.Client = &http.Client{Transport: custom}
	if got := transport(true); got == custom || got.ResponseHeaderTimeout != override ||
		transport(false) != custom || custom.ResponseHeaderTimeout != time.Second {
		t.Fatal("custom transport was not cloned exclusively for bridge requests")
	}
	opaque := transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected request") })
	h.Client.Transport = &opaque
	if h.completionClient(true).Transport != &opaque {
		t.Fatal("custom round tripper was replaced")
	}
}

func TestHTTPCompleterSanitizesBridgeErrorDetails(t *testing.T) {
	const validID = "abcdef0123456789abcdef0123456789"
	for _, tc := range []struct {
		code, requestID, message string
	}{
		{"antigravity_structured_output_missing", validID, "bridge_request_id=" + validID},
		{"codex_process_cleanup_unknown", strings.ToUpper(validID), ""},
		{"bridge_busy", validID, ""},
		{"private_internal_error", validID, ""},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
				res := &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"code":%q,"message":"private message"}}`, tc.code))),
				}
				res.Header.Set("X-Memlane-Bridge-Request-Id", tc.requestID)
				return res, nil
			})}}
			_, err := h.Complete(t.Context(), CompletionRequest{
				GenerationConfig: map[string]any{"mode": "agent_bridge", "endpoint": "http://127.0.0.1", "model": "local", "api_key": "local"},
			})
			if tc.code == "private_internal_error" {
				if err == nil || err.Error() != "completion HTTP status 502" {
					t.Fatal(err)
				}
				return
			}
			var actual *engine.EngineError
			if !errors.As(err, &actual) || actual.Code != tc.code || actual.StatusCode != http.StatusBadGateway || actual.Message != tc.message {
				t.Fatal(err)
			}
		})
	}
}

const testEntities = `[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}]`
