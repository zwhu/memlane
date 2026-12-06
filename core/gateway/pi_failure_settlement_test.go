package gateway

import (
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestPiFailureSettlementDecisions(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		code       string
		status     int
		phase      bridge.DispatchPhase
		wantPhase  string
		wantReason string
	}{
		{"pi_connection_failed", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_connection_failed"},
		{"pi_stream_disconnected", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_stream_disconnected"},
		{"pi_upstream_error", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_upstream_error"},
		{"pi_transport_closed", 502, bridge.DispatchPhaseIssued, settlementBackoff, "pi_transport_closed"},
		{"pi_transport_closed_or_limit", 502, bridge.DispatchPhaseIssued, settlementBackoff, "pi_transport_closed_or_limit"},
		{"pi_rate_limited", 429, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_rate_limited"},
		{"pi_quota_exceeded", 429, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_quota_exceeded"},
		{"pi_authentication_required", 409, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_authentication_required"},
		{"pi_context_exceeded", 400, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_context_exceeded"},
		{"pi_output_limit", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_output_limit"},
		{"pi_terminal_incomplete", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_terminal_incomplete"},
		{"pi_tool_rejected", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_tool_rejected"},
		{"pi_model_failed", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_model_failed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := bridge.NewBridgeError(tc.code, tc.status, tc.phase, nil)
			got := DecideSettlement(ctx, engine.ExtractResult{}, err)
			if got.NextPhase != tc.wantPhase || got.ReasonCode != tc.wantReason {
				t.Fatalf("DecideSettlement(%s) = %+v, want phase=%s reason=%s", tc.code, got, tc.wantPhase, tc.wantReason)
			}
		})
	}
}

func TestPiFailureInboxDescriptions(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantCode string
		wantPart string
	}{
		{"pi_connection_failed", "engine_unavailable", "无法连接到模型服务"},
		{"pi_stream_disconnected", "engine_unavailable", "中途断开"},
		{"pi_upstream_error", "engine_unavailable", "上游模型服务"},
		{"pi_transport_closed", "engine_unavailable", "意外退出或连接中断"},
		{"pi_transport_closed_or_limit", "engine_unavailable", "意外退出或连接中断"},
		{"pi_process_unavailable", "engine_unavailable", "暂时无法连接"},
		{"pi_rate_limited", "rate_limited", "请求过于频繁"},
		{"pi_quota_exceeded", "pi_quota_exceeded", "额度或预算不足"},
		{"pi_authentication_required", "pi_authentication_required", "凭据无效"},
		{"pi_context_exceeded", "pi_context_exceeded", "上下文上限"},
		{"pi_output_limit", "pi_output_limit", "长度上限"},
		{"pi_terminal_incomplete", "pi_terminal_incomplete", "未完整结束"},
		{"pi_tool_rejected", "pi_tool_rejected", "执行工具"},
		{"pi_tool_or_retry_rejected", "pi_tool_or_retry_rejected", "执行工具"},
		{"pi_auto_compaction_unexpected", "pi_auto_compaction_unexpected", "上下文压缩"},
		{"pi_event_unrecognized", "pi_event_unrecognized", "协议事件"},
		{"pi_model_failed", "pi_model_failed", "模型提炼请求失败"},
		{"pi_timeout", "engine_timeout", "超时"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			code, summary, nextAction := describeInboxFailure(tc.raw)
			if code != tc.wantCode || !strings.Contains(summary, tc.wantPart) || nextAction == "" {
				t.Fatalf("describeInboxFailure(%q) = (%q, %q, %q), want code=%q summary~=%q non-empty action",
					tc.raw, code, summary, nextAction, tc.wantCode, tc.wantPart)
			}
		})
	}
}
