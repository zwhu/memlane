package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestDescribeFailureClassNeutralCLIBridgeCodes(t *testing.T) {
	codes := []string{
		"codex_timeout",
		"pi_timeout",
		"antigravity_timeout",
		"codex_transport_closed",
		"codex_stream_disconnected",
		"codex_connection_failed",
		"codex_sleep_interrupted",
		"codex_model_failed",
		"codex_upstream_error",
		"codex_rate_limited",
		"codex_quota_exceeded",
		"codex_context_exceeded",
		"codex_output_limit",
		"codex_authentication_failed",
		"codex_authentication_required",
		"codex_auth_unavailable",
		"codex_model_unavailable",
		"codex_process_unavailable",
		"codex_schema_unsupported",
		"codex_schema_failed",
		"codex_request_invalid",
		"codex_unexpected_tool_execution",
		"traex_tools_not_isolated",
		"processing_failed",
		"cli_model_failed",
		"official_extract_failed",
	}
	for _, code := range codes {
		exp := DescribeFailureClass(code)
		if exp.Label == code || strings.Contains(exp.Summary, code) {
			t.Fatalf("%s leaked raw error code into user-facing explanation: %+v", code, exp)
		}
		if strings.Contains(strings.ToLower(exp.Label+exp.Summary+exp.Hint), "codex") {
			t.Fatalf("%s must use neutral CLI wording (not Codex-specific): %+v", code, exp)
		}
		if !strings.Contains(exp.Label, "提炼") {
			t.Fatalf("%s label must clearly identify extraction model/CLI error, got %+v", code, exp)
		}
	}
}

func TestOverviewFailureDetailExtractionMethodAndOrigin(t *testing.T) {
	// 1. New failure with persisted extraction target.
	recorded := overviewEvent{
		Key:     "ext-1",
		Title:   "提炼记忆失败",
		State:   "失败",
		Project: "memlane",
		At:      time.Date(2026, 12, 12, 8, 8, 0, 0, time.UTC),
		Failures: []activityRow{{
			ID: "ext-1", Run: "ext-1", Dataset: "ds", Kind: "extraction", Operation: "cognify",
			ErrorClass: "codex_timeout", Origin: "antigravity",
			ExtractBridgeKind: "traex", ExtractModel: "DeepSeek-V4.1-Flash",
			Started: "2026-12-12T08:05:00Z", Ended: "2026-12-12T08:08:00Z",
		}},
	}
	detail := BuildFailureDetail(recorded, DiagnosticSource{}, time.FixedZone("CST", 8*3600))
	if detail.ReasonLabel != "提炼模型响应超时" {
		t.Fatalf("ReasonLabel = %q, want 提炼模型响应超时", detail.ReasonLabel)
	}
	if detail.ExtractMethod != "TRAE CLI · DeepSeek-V4.1-Flash" || detail.ConversationOrigin != "Antigravity" {
		t.Fatalf("unexpected ExtractMethod/ConversationOrigin: %+v", detail)
	}
	rep := reportForDetail(recorded, detail)
	for _, want := range []string{"提炼方式：TRAE CLI · DeepSeek-V4.1-Flash", "对话来源：Antigravity (antigravity)"} {
		if !strings.Contains(rep, want) {
			t.Fatalf("report missing %q:\n%s", want, rep)
		}
	}
	if strings.Contains(rep, "\n来源：") {
		t.Fatalf("report must not use ambiguous bare 来源：\n%s", rep)
	}

	// 2. Historical failure without persisted target must NOT fabricate history; honestly notes current setting as reference.
	legacy := overviewEvent{
		Key:     "ext-legacy",
		Title:   "提炼记忆失败",
		State:   "失败",
		Project: "memlane",
		At:      time.Date(2026, 12, 11, 8, 8, 0, 0, time.UTC),
		Failures: []activityRow{{
			ID: "ext-legacy", Run: "ext-legacy", Dataset: "ds", Kind: "extraction", Operation: "cognify",
			ErrorClass: "codex_timeout", Origin: "antigravity",
			Started: "2026-12-11T08:05:00Z", Ended: "2026-12-11T08:08:00Z",
		}},
	}
	legacyDetail := BuildFailureDetail(legacy, DiagnosticSource{ActiveExtraction: "TRAE CLI · DeepSeek-V4.1-Flash"}, time.FixedZone("CST", 8*3600))
	if legacyDetail.ExtractMethod != "" {
		t.Fatalf("legacy failure must leave ExtractMethod empty, got %q", legacyDetail.ExtractMethod)
	}
	legacyRep := reportForDetail(legacy, legacyDetail)
	if !strings.Contains(legacyRep, "提炼方式：未记录（当前设置：TRAE CLI · DeepSeek-V4.1-Flash）") {
		t.Fatalf("legacy report missing honest reference:\n%s", legacyRep)
	}

	// 3. Render dialog UI and verify labels render cleanly.
	p := newOverviewPageWithState(overviewPageDeps{
		Diagnostics: func() DiagnosticSource { return DiagnosticSource{ActiveExtraction: "TRAE CLI · DeepSeek-V4.1-Flash"} },
	}, &overviewViewState{}, &overviewFirstUseState{})
	p.OpenFailureDetail(recorded, time.FixedZone("CST", 8*3600))
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() { p.RenderFailureDialog(c) })
	}, 1200, 820)
	for _, want := range []string{"提炼模型响应超时", "提炼方式", "TRAE CLI · DeepSeek-V4.1-Flash", "对话来源", "Antigravity"} {
		if !tt.HasText(want) {
			t.Fatalf("failure dialog missing %q in texts=%v", want, tt.Texts())
		}
	}

	// 4. Ollama colon-tagged and slash-scoped models must be preserved while URLs/tokens remain redacted.
	if got := formatExtractionMethod("", "ollama", "qwen2.5-coder:7b"); got != "Ollama · qwen2.5-coder:7b" {
		t.Fatalf("formatExtractionMethod ollama colon tag = %q, want Ollama · qwen2.5-coder:7b", got)
	}
	if got := formatExtractionMethod("", "openrouter", "openai/gpt-4.1-mini"); got != "OpenRouter · openai/gpt-4.1-mini" {
		t.Fatalf("formatExtractionMethod slash model = %q, want OpenRouter · openai/gpt-4.1-mini", got)
	}
	if got := formatExtractionMethod("", "openai", "https://api.example.com?token=secret"); got != "OpenAI" {
		t.Fatalf("formatExtractionMethod must redact URL/token model, got %q", got)
	}
}

func TestCheckForUpdatesSanitizesRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	a := New(Config{}, nil)
	a.updateCheck.apiURL = srv.URL + "/releases"
	done := make(chan struct{}, 1)
	a.Update = func(fn func()) {
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}
	a.CheckForUpdates()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for update check")
	}
	if !strings.Contains(a.updateCheck.Error, "受限") || strings.Contains(a.updateCheck.Error, srv.URL) {
		t.Fatalf("unexpected updateCheck.Error: %q", a.updateCheck.Error)
	}
}
