package bridge

import "testing"

func TestCodexUsageBelongsToActiveRequest(t *testing.T) {
	turn := codexTurn{thread: "thread", id: "turn"}
	var events []TraceEvent
	opts := ExecOptions{RequestID: "request", BridgeKind: "traex", OnTrace: func(event TraceEvent) {
		events = append(events, event)
	}}
	for _, wire := range []string{
		`{"method":"thread/tokenUsage/updated","params":{"threadId":"previous","turnId":"turn","tokenUsage":{"last":{"inputTokens":9000}}}}`,
		`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"previous","tokenUsage":{"last":{"inputTokens":9000}}}}`,
		`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"turn","tokenUsage":{"last":{"inputTokens":0},"modelContextWindow":200000,"autoCompactTokenLimit":165424}}}`,
		`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"turn","tokenUsage":{"last":{"inputTokens":"private"},"modelContextWindow":-1}}}`,
	} {
		var row map[string]any
		if err := decode([]byte(wire), &row); err != nil {
			t.Fatal(err)
		}
		if done, _, err := turn.consume(row, 0, opts); err != nil || done {
			t.Fatalf("usage notification ended turn: done=%v err=%v", done, err)
		}
	}
	if len(events) != 2 {
		t.Fatalf("got %d matching usage snapshots", len(events))
	}
	valid := TraceEvent{RequestID: "request", BridgeKind: "traex", Event: "codex_token_usage",
		LastInputTokens: "0", ModelContextWindow: "200000", AutoCompactTokenLimit: "165424"}
	missing := valid
	missing.LastInputTokens, missing.ModelContextWindow, missing.AutoCompactTokenLimit = "unknown", "unknown", "unknown"
	if events[0] != valid || events[1] != missing {
		t.Fatalf("unexpected usage snapshots: %+v", events)
	}

	// Verify optional cached/output/reasoning token fields are captured cleanly.
	events = nil
	var rich map[string]any
	if err := decode([]byte(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"turn","tokenUsage":{"last":{"inputTokens":4000,"cachedInputTokens":1000,"outputTokens":500,"reasoningOutputTokens":300,"totalTokens":4500},"modelContextWindow":200000,"autoCompactTokenLimit":165424}}}`), &rich); err != nil {
		t.Fatal(err)
	}
	if done, _, err := turn.consume(rich, 0, opts); err != nil || done {
		t.Fatalf("rich usage notification ended turn: done=%v err=%v", done, err)
	}
	wantRich := TraceEvent{
		RequestID: "request", BridgeKind: "traex", Event: "codex_token_usage",
		LastInputTokens: "4000", ModelContextWindow: "200000", AutoCompactTokenLimit: "165424",
		CacheReadTokens: "1000", OutputTokens: "500", ReasoningTokens: "300", TotalTokens: "4500",
	}
	if len(events) != 1 || events[0] != wantRich {
		t.Fatalf("unexpected rich usage snapshot: %+v, want [%+v]", events, wantRich)
	}
}
