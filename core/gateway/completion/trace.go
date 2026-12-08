package completion

import (
	"fmt"
	"log"
	"strconv"
	"sync"

	"github.com/zwhu/memlane/kit/agents/bridge"
)

type requestTrace struct {
	mu                               sync.Mutex
	id, schema, lastBridge, lastCode string
	lastWillRetry                    bool
	count                            int
	finished                         bool
}

func (t *requestTrace) log(event bridge.TraceEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}
	kind := traceLabel(event.BridgeKind, "codex", "traex", "pi", "antigravity")
	code := event.Code
	if !safeCode(code) {
		code = "unknown"
	}
	switch event.Event {
	case "pi_turn_error":
		stopReason := traceLabel(event.ItemType, "error", "length", "aborted", "toolUse", "stop", "prompt_rejected")
		log.Printf("completion bridge request_id=%s bridge=%s event=pi_turn_error code=%s stop_reason=%s", t.id, kind, code, stopReason)
	case "codex_turn_error":
		t.count++
		t.lastBridge, t.lastCode, t.lastWillRetry = kind, code, event.WillRetry
		if t.count == 1 {
			log.Printf("completion bridge request_id=%s bridge=%s event=codex_turn_error code=%s will_retry=%t count=%d", t.id, kind, code, event.WillRetry, t.count)
		}
	case "codex_item_rejected":
		method := traceLabel(event.Method, "item/started", "item/completed", "item.started", "item.updated", "item.completed", "item/plan/delta",
			"item/autoApprovalReview/started", "item/autoApprovalReview/completed",
			"item/commandExecution/outputDelta", "item/commandExecution/terminalInteraction", "item/fileChange/outputDelta",
			"item/fileChange/patchUpdated", "item/mcpToolCall/progress", "item/commandExecution/requestApproval",
			"item/fileChange/requestApproval", "item/tool/requestUserInput", "item/permissions/requestApproval", "item/tool/call",
			"mcpServer/elicitation/request", "applyPatchApproval", "execCommandApproval", "command/exec/outputDelta")
		item := traceLabel(event.ItemType, "none", "agentMessage", "reasoning", "userMessage", "plan", "contextCompaction",
			"functionCallOutput", "taskNotification", "hookPrompt", "sessionPeerMessage", "commandExecution", "terminalInteraction",
			"fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "subAgentActivity", "webSearch", "imageView",
			"imageGeneration", "enteredReviewMode", "exitedReviewMode", "worktreeSessionEntered", "worktreeSessionExited", "sleep",
			"command_execution", "file_change", "mcp_tool_call", "web_search", "tool_call", "dynamic_tool_call", "collab_tool_call",
			"collab_agent_tool_call", "todo_list", "image_view", "image_generation", "request_user_input")
		log.Printf("completion bridge request_id=%s bridge=%s event=codex_item_rejected code=%s method=%s item_type=%s", t.id, kind, code, method, item)
	case "codex_context_compaction":
		method := traceLabel(event.Method, "thread/compacted", "item/started", "item/completed")
		log.Printf("completion bridge request_id=%s bridge=%s event=codex_context_compaction method=%s", t.id, kind, method)
	case "codex_token_usage":
		lastIn := traceCount(event.LastInputTokens)
		cacheRead := traceCount(event.CacheReadTokens)
		output := traceCount(event.OutputTokens)
		reasoning := traceCount(event.ReasoningTokens)
		total := traceCount(event.TotalTokens)
		hitPct := formatTotalCacheHitPct(lastIn, cacheRead)
		schema := traceSchemaLabel(t.schema)
		log.Printf("completion bridge request_id=%s bridge=%s event=codex_token_usage last_input_tokens=%s schema=%s cache_read_tokens=%s cache_hit_pct=%s output_tokens=%s reasoning_tokens=%s total_tokens=%s model_context_window=%s auto_compact_limit=%s",
			t.id, kind, lastIn, schema, cacheRead, hitPct, output, reasoning, total, traceCount(event.ModelContextWindow), traceCount(event.AutoCompactTokenLimit))
	case "pi_token_usage":
		input := traceCount(event.InputTokens)
		cacheRead := traceCount(event.CacheReadTokens)
		cacheWrite := traceCount(event.CacheWriteTokens)
		output := traceCount(event.OutputTokens)
		reasoning := traceCount(event.ReasoningTokens)
		total := traceCount(event.TotalTokens)
		prompt, hitPct := formatCacheSummary(input, cacheRead, cacheWrite)
		schema := traceSchemaLabel(t.schema)
		log.Printf("completion bridge request_id=%s bridge=%s event=pi_token_usage schema=%s input_tokens=%s cache_read_tokens=%s cache_write_tokens=%s prompt_tokens=%s cache_hit_pct=%s output_tokens=%s reasoning_tokens=%s total_tokens=%s",
			t.id, kind, schema, input, cacheRead, cacheWrite, prompt, hitPct, output, reasoning, total)
	}
}

func (t *requestTrace) summary() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.finished = true
	if t.count > 0 {
		log.Printf("completion bridge request_id=%s bridge=%s event=codex_turn_error_summary code=%s will_retry=%t count=%d", t.id, t.lastBridge, t.lastCode, t.lastWillRetry, t.count)
	}
}

func traceLabel(value string, allowed ...string) string {
	for _, label := range allowed {
		if value == label {
			return value
		}
	}
	return "unknown"
}

func traceCount(value string) string {
	count, err := strconv.ParseUint(value, 10, 63)
	if err != nil {
		return "unknown"
	}
	return strconv.FormatUint(count, 10)
}

func traceSchemaName(req *bridge.ParsedRequest) string {
	if req == nil {
		return "unknown"
	}
	return traceSchemaLabel(req.SchemaName)
}

func traceSchemaLabel(value string) string {
	return traceLabel(value,
		"CodingDistillAndGraph", "CodingDistillOnly", "LessonAdjudication", "GraphExtraction",
		"MemlaneSchemaCheck", "MemlaneNativeSchemaCheck", "MemlaneQualityCheck", "text")
}

func formatCacheSummary(input, cacheRead, cacheWrite string) (string, string) {
	in, err1 := strconv.ParseUint(input, 10, 63)
	read, err2 := strconv.ParseUint(cacheRead, 10, 63)
	write, err3 := strconv.ParseUint(cacheWrite, 10, 63)
	if err1 != nil || err2 != nil || err3 != nil {
		return "unknown", "unknown"
	}
	prompt := in + read + write
	if prompt == 0 {
		return "0", "0.0%"
	}
	return strconv.FormatUint(prompt, 10), fmt.Sprintf("%.1f%%", float64(read)*100/float64(prompt))
}

func formatTotalCacheHitPct(totalInput, cacheRead string) string {
	total, err1 := strconv.ParseUint(totalInput, 10, 63)
	read, err2 := strconv.ParseUint(cacheRead, 10, 63)
	if err1 != nil || err2 != nil || read > total {
		return "unknown"
	}
	if total == 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", float64(read)*100/float64(total))
}
