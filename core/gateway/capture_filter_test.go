package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const nativeValidationRetryAction = "请点击「一键重试」，或展开技术详情查看具体出错位置。"
const bridgeValidationRetryAction = "请检查提炼配置后重试，技术详情包含桥接请求 ID。"
const validationReceiptSuffix = ": bridge_request_id=0123abcd1234abcd0123abcd1234abcd"

var providerValidationLocations = []struct {
	code, location string
}{
	{"codex_schema_failed", "lessons[0].title"},
	{"pi_schema_failed", "edges[0]"},
	{"antigravity_schema_failed", "lessons[1].statement"},
	{"antigravity_structured_output_missing", "lessons[0]"},
}

func TestDescribeInboxFailureNativeOutputValidation(t *testing.T) {
	const sourceSummary = "模型输出的来源引用未通过校验"
	const schemaSummary = "模型返回的提炼内容未通过格式校验"
	type validationCase struct {
		raw, wantCode, wantSummary string
	}
	cases := []validationCase{
		{"group 1 lessons[1].source_phrases[2].entry_id source 1 lesson_source_invalid (1 pending, 0 reused, 2 model calls): lesson_source_invalid", "lesson_source_invalid", sourceSummary},
		{"group 5 lessons[0].source_phrases[1].phrase source 24 matched source 32 source_phrase_wrong_entry (1 pending, 0 reused, 2 model calls): source_phrase_wrong_entry", "source_phrase_wrong_entry", sourceSummary},
		{"group 2 lessons[0].source_phrases[0].entry_id source 401 lesson_source_invalid (1 pending, 0 reused, 2 model calls): lesson_source_invalid", "lesson_source_invalid", sourceSummary},
		{"group 3 lessons[0].source_phrases[1].phrase source 429 matched source 503 source_phrase_wrong_entry (1 pending, 0 reused, 2 model calls): source_phrase_wrong_entry", "source_phrase_wrong_entry", sourceSummary},
		{"group 4 lessons[0].source_phrases[0].entry_id source 403 lesson_source_invalid (1 pending, 0 reused, 2 model calls): lesson_source_invalid", "lesson_source_invalid", sourceSummary},
		{"extract inbox: (lesson_invalid)", "lesson_invalid", schemaSummary},
		{"lesson_state_key_required", "lesson_state_key_required", schemaSummary},
		{"extract inbox: lesson_type_invalid", "lesson_type_invalid", schemaSummary},
		{"completion_schema_invalid", "completion_schema_invalid", schemaSummary},
		{"extract inbox: completion_response_invalid", "completion_response_invalid", schemaSummary},
		{"conflict_review_incomplete", "conflict_review_incomplete", schemaSummary},
		{"extract inbox: (LESSON_INVALID)", "lesson_invalid", schemaSummary},
		{"extract inbox: lesson_invalid: lesson_source_invalid", "lesson_source_invalid", sourceSummary},
		{"extract inbox: codex_schema_failed: lesson_source_invalid", "lesson_source_invalid", sourceSummary},
		{"extract inbox: pi_schema_failed", "pi_schema_failed", schemaSummary},
		{"group 1 lessons[0] source 401 codex_schema_failed", "codex_schema_failed", schemaSummary},
		{"group 2 edges[0] source 429 codex_schema_failed", "codex_schema_failed", schemaSummary},
		{"group 3 lessons[0] source 503 antigravity_structured_output_missing", "antigravity_structured_output_missing", schemaSummary},
	}
	for i, provider := range providerValidationLocations {
		cases = append(cases,
			validationCase{provider.code, provider.code, schemaSummary},
			validationCase{
				fmt.Sprintf("group %d %s %s (1 pending, 0 reused, 2 model calls): %s", i%3+1, provider.location, provider.code, provider.code),
				provider.code, schemaSummary,
			})
	}
	for _, tc := range cases {
		code, summary, action := describeInboxFailure(tc.raw)
		if code != tc.wantCode || summary != tc.wantSummary || action != nativeValidationRetryAction {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.raw, code, summary, action, tc.wantCode, tc.wantSummary, nativeValidationRetryAction)
		}
	}
	for _, raw := range []string{
		"evidence_rejected",
		"group 1 evidence_rejected (0 pending, 0 reused, 1 model calls): evidence_rejected (lesson_invalid=2, lesson_rejected_falsified_evidence=1)",
	} {
		code, summary, action := describeInboxFailure(raw)
		if code != "evidence_rejected" || summary != "模型提炼的结论未通过原文证据校验" || action != "请点击「一键重试」，或展开技术详情查看具体被拒原因。" {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q)", raw, code, summary, action)
		}
	}
}

func TestDescribeInboxFailureNativeValidationBoundariesAndPrecedence(t *testing.T) {
	for _, raw := range []string{
		"lesson_invalid_extra",
		"custom_graph_edge_invalid",
		"my_lesson_source_invalid",
		"1lesson_invalid",
		"lesson_invalid2",
		"extract inbox: unknown failure",
		"codex_schema_failed_detail",
		"my_pi_schema_failed",
		"antigravity_structured_output_missing_extra",
		"codex_schema_unsupported",
		"codex_response_format_unsupported",
		"pi_provider_schema_unsupported",
		"codex_schema_not_bound",
		"pi_schema_not_bound",
		"antigravity_schema_not_bound",
		"codex_native_schema_unconfirmed",
		"pi_native_schema_unconfirmed",
		"antigravity_native_schema_unconfirmed",
	} {
		code, summary, _ := describeInboxFailure(raw)
		if code != "processing_failed" || summary != "采集记录暂未处理完成" {
			t.Errorf("describeInboxFailure(%q) = (%q, %q), want processing_failed and its default summary", raw, code, summary)
		}
	}

	for _, provider := range providerValidationLocations {
		raw := "extract inbox: HTTP 502: " + provider.code + validationReceiptSuffix
		code, summary, action := describeInboxFailure(raw)
		if code != provider.code || summary != "宿主返回的内容未通过提炼格式校验" || action != bridgeValidationRetryAction {
			t.Errorf("valid receipt %q = (%q, %q, %q)", raw, code, summary, action)
		}
	}
	for _, tc := range []struct{ raw, code string }{
		{"HTTP 502: codex_schema_failed: bridge_request_id=short", "codex_schema_failed"},
		{"HTTP 502: pi_schema_failed: bridge_request_id=zzzzabcd1234abcd0123abcd1234abcd", "pi_schema_failed"},
		{"HTTP 500: antigravity_structured_output_missing" + validationReceiptSuffix, "antigravity_structured_output_missing"},
	} {
		code, summary, action := describeInboxFailure(tc.raw)
		if code != tc.code || summary != "模型返回的提炼内容未通过格式校验" || action != nativeValidationRetryAction {
			t.Errorf("malformed receipt %q = (%q, %q, %q)", tc.raw, code, summary, action)
		}
	}

	for _, tc := range []struct {
		raw, wantCode string
	}{
		{"extract inbox: HTTP 502: codex_model_unavailable" + validationReceiptSuffix, "codex_model_unavailable"},
		{"extract inbox: HTTP 502: codex_context_exceeded" + validationReceiptSuffix, "codex_context_exceeded"},
		{"extract inbox: schema_validation_failed", "schema_validation_failed"},
		{"extract inbox: extract_timeout: engine request timed out", "extract_timeout"},
		{"engine request timed out", "engine_timeout"},
		{"extract inbox: official_extract_failed", "official_extract_failed"},
		{"extract inbox: model_context_window_exceeded", "model_context_window_exceeded"},
		{"ingest inbox: engine_timeout: engine request timed out", "engine_timeout"},
	} {
		for _, raw := range []string{tc.raw, "lesson_invalid: " + tc.raw} {
			if code, _, _ := describeInboxFailure(raw); code != tc.wantCode {
				t.Errorf("describeInboxFailure(%q) code = %q, want %q", raw, code, tc.wantCode)
			}
		}
	}
}

type nativeValidationFailingEngine struct {
	*fakeEngine
	diagnostic *engine.ExtractionDiagnostic
	err        error
}

func (e *nativeValidationFailingEngine) Extract(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
	return engine.ExtractResult{
		PendingGroups: 1,
		ModelCalls:    2,
		Failure:       e.diagnostic,
	}, e.err
}

func TestInboxSummaryFormatsNativeValidationFailure(t *testing.T) {
	for _, tc := range []struct {
		code, raw, summary, action, lastError string
		diagnostic                            *engine.ExtractionDiagnostic
	}{
		{
			code: "lesson_source_invalid", raw: "lesson_source_invalid", summary: "模型输出的来源引用未通过校验", action: nativeValidationRetryAction,
			diagnostic: &engine.ExtractionDiagnostic{Group: 1, Field: "lessons[1].source_phrases[2].entry_id", Code: "lesson_source_invalid", SourcePosition: 1},
			lastError:  "group 1 lessons[1].source_phrases[2].entry_id source 1 lesson_source_invalid (1 pending, 0 reused, 2 model calls): lesson_source_invalid",
		},
		{
			code: "codex_schema_failed", raw: "codex_schema_failed", summary: "模型返回的提炼内容未通过格式校验", action: nativeValidationRetryAction,
			diagnostic: &engine.ExtractionDiagnostic{Group: 1, Field: "lessons[0].title", Code: "codex_schema_failed"},
			lastError:  "group 1 lessons[0].title codex_schema_failed (1 pending, 0 reused, 2 model calls): codex_schema_failed",
		},
		{
			code: "pi_schema_failed", raw: "pi_schema_failed", summary: "模型返回的提炼内容未通过格式校验", action: nativeValidationRetryAction,
			diagnostic: &engine.ExtractionDiagnostic{Group: 1, Field: "decisions[0].action", Code: "pi_schema_failed"},
			lastError:  "group 1 decisions[0].action pi_schema_failed (1 pending, 0 reused, 2 model calls): pi_schema_failed",
		},
		{
			code: "antigravity_structured_output_missing", raw: "antigravity_structured_output_missing",
			summary: "模型返回的提炼内容未通过格式校验", action: nativeValidationRetryAction, lastError: "antigravity_structured_output_missing",
		},
		{
			code: "antigravity_structured_output_missing", raw: "HTTP 502: antigravity_structured_output_missing" + validationReceiptSuffix,
			summary: "宿主返回的内容未通过提炼格式校验", action: bridgeValidationRetryAction,
			lastError: "HTTP 502: antigravity_structured_output_missing" + validationReceiptSuffix,
		},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			checkInboxSummaryValidationFailure(t, tc.code, tc.raw, tc.summary, tc.action, tc.lastError, tc.diagnostic)
		})
	}
}

func checkInboxSummaryValidationFailure(t *testing.T, code, raw, summary, action, lastError string, diagnostic *engine.ExtractionDiagnostic) {
	t.Helper()
	s, _, _ := testServer(t, func(cfg *Config) {
		cfg.Engine = &nativeValidationFailingEngine{fakeEngine: cfg.Engine.(*fakeEngine), diagnostic: diagnostic, err: errors.New(raw)}
		cfg.SessionExtractFallback = time.Hour
	})
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	captureCompletedQA(t, s, "p", "s", "m")
	processExpectedInboxWork(t, s)
	end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s"}`, http.StatusAccepted)
	if end["queued"] != true {
		t.Fatalf("session-end did not queue extraction: %+v", end)
	}
	processExpectedInboxWork(t, s)
	stats, err := s.Inbox().Summary(t.Context(), "p")
	must(t, err)
	if stats.Failed != 1 || len(stats.RecentFailures) != 1 {
		t.Fatalf("failed count = %d, recent failures = %+v, want one failure", stats.Failed, stats.RecentFailures)
	}
	failure := stats.RecentFailures[0]
	if failure.ErrorCode != code || failure.Summary != summary+"。原文已保存在本机" || failure.NextAction != action {
		t.Errorf("unexpected failure presentation: %+v", failure)
	}
	if failure.LastError != lastError {
		t.Errorf("LastError = %q, want %q", failure.LastError, lastError)
	}
}

func TestDescribeInboxFailureBridgeHostTimeoutAndSleepInterrupted(t *testing.T) {
	const (
		timeoutSummary = "等待模型提炼响应超时"
		timeoutAction  = "请稍后点击「一键重试」；若持续超时，请检查模型响应速度或网络状态。"
		sleepSummary   = "提炼过程中设备休眠，连接已中断"
		sleepAction    = "已超过自动重试次数，请点击「一键重试」。"
	)
	for _, hostCode := range []string{"pi_timeout", "codex_timeout", "antigravity_timeout"} {
		for _, raw := range []string{
			hostCode,
			"extract inbox: " + hostCode,
			"HTTP 504: " + hostCode,
			"HTTP 504: " + hostCode + validationReceiptSuffix,
			"extract inbox: HTTP 504: " + hostCode + validationReceiptSuffix,
			"extract inbox: HTTP 502: " + hostCode + validationReceiptSuffix,
		} {
			code, summary, action := describeInboxFailure(raw)
			if code != hostCode || summary != timeoutSummary || action != timeoutAction {
				t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want (%q, %q, %q)",
					raw, code, summary, action, hostCode, timeoutSummary, timeoutAction)
			}
			if strings.Contains(summary, "提炼服务连接超时") {
				t.Errorf("describeInboxFailure(%q) must not misreport as service connection timeout: %q", raw, summary)
			}
		}
	}

	for _, sleepCode := range []string{"pi_sleep_interrupted", "codex_sleep_interrupted", "antigravity_sleep_interrupted"} {
		for _, raw := range []string{
			sleepCode,
			"extract inbox: " + sleepCode,
			"HTTP 503: " + sleepCode,
			"HTTP 503: " + sleepCode + validationReceiptSuffix,
			"extract inbox: HTTP 503: " + sleepCode + validationReceiptSuffix,
			"extract inbox: HTTP 502: " + sleepCode + validationReceiptSuffix,
		} {
			code, summary, action := describeInboxFailure(raw)
			if code != sleepCode || summary != sleepSummary || action != sleepAction {
				t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want (%q, %q, %q)",
					raw, code, summary, action, sleepCode, sleepSummary, sleepAction)
			}
		}
	}
}

func TestDescribeInboxFailureBareBridgeExtractionCodes(t *testing.T) {
	cases := []struct {
		code        string
		wantSummary string
		wantAction  string
	}{
		{"codex_model_or_permissions_changed", "宿主实际使用的模型或权限与提炼配置不一致", "请检查提炼配置后点击「一键重试」。"},
		{"codex_unexpected_tool_execution", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"},
		{"codex_tool_or_rpc_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"},
		{"antigravity_tools_not_isolated", "当前提炼配置无法隔离宿主工具", "请检查提炼配置后点击「一键重试」。"},
		{"codex_process_cleanup_unknown", "无法确认宿主提炼进程是否已退出", "请稍后点击「一键重试」，或检查本机宿主进程状态。"},
		{"codex_event_unrecognized", "提炼时收到无法识别的宿主协议事件", "请检查 Codex 版本与配置后点击「一键重试」。"},
		{"antigravity_tool_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"},
		{"antigravity_authentication_required", "宿主尚未登录或模型凭据无效，提炼无法继续", "请检查宿主登录状态或模型凭据，更新后再点击「一键重试」。"},
		{"codex_authentication_required", "宿主尚未登录或模型凭据无效，提炼无法继续", "请检查宿主登录状态或模型凭据，更新后再点击「一键重试」。"},
		{"pi_authentication_required", "宿主尚未登录或模型凭据无效，提炼无法继续", "请检查 Pi 登录状态或模型凭据，更新后再点击「一键重试」。"},
		{"pi_tool_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"},
		{"pi_tool_or_retry_rejected", "提炼时宿主请求执行工具或发起交互", "请检查提炼配置后点击「一键重试」。"},
		{"pi_auto_compaction_unexpected", "Pi 在提炼时意外触发上下文压缩", "请检查 Pi 配置后点击「一键重试」。"},
		{"pi_event_unrecognized", "提炼时收到无法识别的宿主协议事件", "请检查 Pi 版本与配置后点击「一键重试」。"},
		{"traex_tools_not_isolated", "当前 TRAE CLI 缺少必需的工具隔离参数", "请更新 TRAE CLI 至支持工具隔离参数的版本，或改用其他提炼方式后重试。"},
		{"codex_context_exceeded", "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"},
		{"pi_context_exceeded", "提炼请求超过模型上下文上限", "请切换到上下文更大的模型，再点击「一键重试」。"},
		{"pi_output_limit", "模型输出达到长度上限被截断", "请点击「一键重试」，或在模型设置中调整输出上限。"},
	}
	for _, tc := range cases {
		if !engine.IsBridgeExtractionFailure(tc.code) {
			t.Fatalf("%q expected to be in engine.IsBridgeExtractionFailure", tc.code)
		}
		for _, raw := range []string{tc.code, "extract inbox: " + tc.code} {
			code, summary, action := describeInboxFailure(raw)
			if code != tc.code || summary != tc.wantSummary || action != tc.wantAction {
				t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want (%q, %q, %q)",
					raw, code, summary, action, tc.code, tc.wantSummary, tc.wantAction)
			}
		}
	}
}

func TestDescribeInboxFailureNeutralCLIBridgeCodes(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantCode string
		wantSub  string
	}{
		{"codex_model_failed", "cli_model_failed", "本机 CLI 模型提炼请求失败"},
		{"codex_rate_limited", "rate_limited", "过于频繁"},
		{"codex_quota_exceeded", "cli_quota_exceeded", "额度"},
		{"codex_authentication_failed", "authorization_failed", "登录状态"},
		{"codex_output_limit", "cli_output_limit", "截断"},
		{"codex_request_invalid", "request_invalid", "拒绝"},
	} {
		code, summary, action := describeInboxFailure(tc.raw)
		if code != tc.wantCode || !strings.Contains(summary, tc.wantSub) || action == "" {
			t.Errorf("describeInboxFailure(%q) = (%q, %q, %q), want code=%q summary~=%q",
				tc.raw, code, summary, action, tc.wantCode, tc.wantSub)
		}
		if strings.Contains(summary, "Codex") || strings.Contains(summary, "codex_model_failed") {
			t.Errorf("describeInboxFailure(%q) summary must be neutral, got %q", tc.raw, summary)
		}
	}
}
