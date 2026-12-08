package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestParseChatRequestCapturesSchemaName(t *testing.T) {
	structured, err := ParseChatRequest([]byte(`{
		"model":"deepseek-flash",
		"messages":[{"role":"user","content":"hi"}],
		"response_format":{"type":"json_schema","json_schema":{"name":"CodingDistillAndGraph","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}}
	}`), "deepseek-flash", 0)
	if err != nil {
		t.Fatalf("ParseChatRequest structured failed: %v", err)
	}
	if structured.SchemaName != "CodingDistillAndGraph" {
		t.Fatalf("structured SchemaName = %q, want CodingDistillAndGraph", structured.SchemaName)
	}

	plain, err := ParseChatRequest([]byte(`{
		"model":"deepseek-flash",
		"messages":[{"role":"user","content":"hi"}]
	}`), "deepseek-flash", 0)
	if err != nil {
		t.Fatalf("ParseChatRequest plain failed: %v", err)
	}
	if plain.SchemaName != "text" {
		t.Fatalf("plain SchemaName = %q, want text", plain.SchemaName)
	}
}

func TestPiTurnEmitsSanitizedTokenUsage(t *testing.T) {
	stream := bytes.NewBufferString(
		`{"type":"response","id":"bridge-1","command":"prompt","success":true}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":4800,"cacheRead":1200,"cacheWrite":0,"output":300,"reasoning":500,"totalTokens":6300}}}` + "\n" +
			`{"type":"agent_end","willRetry":false}` + "\n" +
			`{"type":"agent_settled"}` + "\n",
	)
	var events []TraceEvent
	opts := ExecOptions{
		RequestID:  "req-usage-1",
		BridgeKind: "pi",
		OnTrace:    func(ev TraceEvent) { events = append(events, ev) },
	}
	p := rpc{transport: &transport{
		process:    &IsolatedProcess{Stdout: bufio.NewReader(stream), Clock: NewActivityClock(time.Second)},
		kind:       "pi",
		lineLimit:  1 << 20,
		totalLimit: 8 << 20,
	}}
	out, err := p.finishPiTurn(context.Background(), "bridge-1", opts)
	if err != nil {
		t.Fatalf("finishPiTurn failed: %v", err)
	}
	if out != `{"ok":true}` {
		t.Fatalf("unexpected output: %q", out)
	}
	want := TraceEvent{
		RequestID:        "req-usage-1",
		BridgeKind:       "pi",
		Event:            "pi_token_usage",
		InputTokens:      "4800",
		CacheReadTokens:  "1200",
		CacheWriteTokens: "0",
		OutputTokens:     "300",
		ReasoningTokens:  "500",
		TotalTokens:      "6300",
	}
	if len(events) != 1 || events[0] != want {
		t.Fatalf("events = %+v, want [%+v]", events, want)
	}

	// Verify missing, negative, and non-numeric wire values become "unknown".
	events = nil
	emitPiTokenUsage(opts, map[string]any{
		"input":       json.Number("100"),
		"cacheRead":   json.Number("-5"),
		"cacheWrite":  "private",
		"output":      json.Number("20"),
		"totalTokens": json.Number("120"),
	})
	wantSanitized := TraceEvent{
		RequestID:        "req-usage-1",
		BridgeKind:       "pi",
		Event:            "pi_token_usage",
		InputTokens:      "100",
		CacheReadTokens:  "unknown",
		CacheWriteTokens: "unknown",
		OutputTokens:     "20",
		ReasoningTokens:  "unknown",
		TotalTokens:      "120",
	}
	if len(events) != 1 || events[0] != wantSanitized {
		t.Fatalf("sanitized events = %+v, want [%+v]", events, wantSanitized)
	}
}

func TestPiCachePrefixExtensionAndDeterministicKey(t *testing.T) {
	req := &ParsedRequest{
		System:          "Extract durable lessons.",
		Prompt:          `[{"role":"user","content":"window A"}]`,
		TransportSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}, "required": []any{"ok"}, "additionalProperties": false},
	}
	sysA := piSystemPrompt(req)
	reqB := *req
	reqB.Prompt = `[{"role":"user","content":"window B"}]`
	sysB := piSystemPrompt(&reqB)
	if sysA != sysB {
		t.Fatalf("system prompt must not depend on user prompt:\nA=%q\nB=%q", sysA, sysB)
	}
	if !bytes.Contains([]byte(sysA), []byte("Return only JSON matching:\n")) {
		t.Fatalf("expected schema instruction in system prompt: %q", sysA)
	}
	keyA := piPromptCacheKey("deepseek", "deepseek-flash", sysA)
	keyB := piPromptCacheKey("deepseek", "deepseek-flash", sysB)
	if keyA != keyB || len(keyA) == 0 || len(keyA) > 64 {
		t.Fatalf("unexpected cache keys: A=%q B=%q", keyA, keyB)
	}
	ext, _, err := renderPiExtension(ExecOptions{BridgeProvider: "deepseek", SchemaEventPrefix: "memlane_schema", SchemaName: "memlane_organization"}, req.TransportSchema, keyA)
	if err != nil {
		t.Fatalf("renderPiExtension failed: %v", err)
	}
	src := string(ext)
	for _, want := range []string{"stripDynamicCwd", "prompt_cache_key: cacheKey", keyA} {
		if !bytes.Contains([]byte(src), []byte(want)) {
			t.Fatalf("rendered pi extension missing %q", want)
		}
	}
}
