package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

// Existing tool-graph cleanup tests use this assertion to check worker settlement.
func isRetryableEnginePause(err error) bool {
	return DecideSettlement(context.Background(), engine.ExtractResult{}, err).NextPhase == settlementBackoff
}

func TestUnifiedExtractionOutcome(t *testing.T) {
	bridgeError := bridge.NewBridgeError
	pre, issued, terminal := bridge.DispatchPhasePreDispatch, bridge.DispatchPhaseIssued, bridge.DispatchPhaseTerminal
	engineError := func(status int, code string) error { return &engine.EngineError{StatusCode: status, Code: code} }
	tests := []struct {
		name      string
		err       error
		result    engine.ExtractResult
		cancelled bool
		want      SettlementDecision
	}{
		{name: "complete", want: SettlementDecision{NextPhase: "reviewed_empty"}},
		{name: "pending after success", result: engine.ExtractResult{PendingGroups: 1}, want: SettlementDecision{NextPhase: "queued"}},
		{name: "missing receipt with pending groups", err: errors.New("private detail"), result: engine.ExtractResult{PendingGroups: 1}, want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "rate limit", err: engineError(429, ""), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "429"}},
		{name: "bridge rate limit", err: bridgeError("pi_rate_limited", 429, terminal, nil), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "pi_rate_limited"}},
		{name: "invalid configuration", err: engineError(503, "generation_not_configured"), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "generation_not_configured"}},
		{name: "inactive bridge", err: bridgeError("bridge_inactive", 503, pre, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "bridge_inactive"}},
		{name: "authentication", err: engineError(401, "auth_failed"), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "auth_failed"}},
		{name: "context exceeded", err: bridgeError("codex_context_exceeded", 400, terminal, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "codex_context_exceeded"}},
		{name: "schema unsupported", err: bridgeError("pi_provider_schema_unsupported", 409, pre, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "pi_provider_schema_unsupported"}},
		{name: "schema invalid", err: bridgeError("antigravity_schema_failed", 502, terminal, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "antigravity_schema_failed", IncludeDiagnostic: true}},
		{name: "model failed", err: bridgeError("traex_model_failed", 502, terminal, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "traex_model_failed"}},
		{name: "process unavailable", err: bridgeError("pi_process_unavailable", 503, pre, nil), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "pi_process_unavailable"}},
		{name: "model unavailable", err: bridgeError("codex_model_unavailable", 502, pre, nil), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "codex_model_unavailable"}},
		{name: "anonymous upstream failure", err: engineError(502, ""), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "502"}},
		{name: "evidence rejected", err: engineError(0, "evidence_rejected"), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "evidence_rejected", IncludeDiagnostic: true}},
		{name: "evidence rejected typed diagnostic error", err: typedDiagnosticError("evidence_rejected"), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "evidence_rejected", IncludeDiagnostic: true}},
		{name: "before dispatch", err: bridgeError("pi_cancelled", 499, pre, context.Canceled), want: SettlementDecision{NextPhase: "queued"}},
		{name: "after dispatch", err: bridgeError("pi_cancelled", 499, issued, context.Canceled), want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "cancelled", err: context.Canceled, want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "deadline", err: context.DeadlineExceeded, want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "cancelled caller and temporary failure", err: engineError(429, ""), cancelled: true, want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "known bridge timeout", err: bridgeError("traex_timeout", 504, issued, bridge.ErrTurnTimeout), cancelled: true, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "traex_timeout"}},
		{name: "provider timeout", err: engineError(504, "provider_timeout"), want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "cleanup unknown", err: bridge.ErrCleanupUnknown, want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "unconfirmed result beats retry", err: errors.Join(errExtractionResultUnconfirmed, engineError(503, "")), want: SettlementDecision{NextPhase: "unknown", ReasonCode: "result_unconfirmed"}},
		{name: "engine unavailable", err: engine.ErrUnavailable, want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "engine_unavailable"}},
		{name: "handoff", err: engineError(409, "generation_handoff_in_progress"), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "generation_handoff_in_progress"}},
		{name: "digest mismatch", err: engine.ErrModelDigestMismatch, want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "model_digest_mismatch"}},
		{name: "capability", err: engine.ErrUnsupportedCapability, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "unsupported_capability"}},
		{name: "forbidden", err: domain.ErrForbidden, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "authorization_failed"}},
		{name: "fd exhaustion", err: &engine.EngineError{Code: "engine_internal_error", Message: "too many open files"}, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "fd_limit_exceeded"}},
		{name: "internal", err: engine.ErrInternal, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "engine_internal_error"}},
		{name: "private rate code", err: engineError(429, "private detail"), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "429"}},
		{name: "structured timeout code with known result", err: engineError(0, "timeout"), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "timeout"}},
		{name: "handoff busy", err: engineError(409, "generation_handoff_busy"), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "generation_handoff_busy"}},
		{name: "tool graph cleanup pending", err: engineError(503, "tool_graph_cleanup_pending"), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "tool_graph_cleanup_pending"}},
		{name: "not dispatched", err: errExtractionNotStarted, want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "extraction_not_started"}},
		{name: "pool closes before dispatch", err: bridgeError("codex_cancelled", 499, pre, bridge.ErrPoolClosing), want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "bridge_pool_closing"}},
		{name: "provider disconnect", err: bridge.ErrRemoteInterrupted, want: SettlementDecision{NextPhase: settlementBackoff, ReasonCode: "temporary_disconnect"}},
		{name: "validation takes precedence over pending groups", err: errors.New("lesson_source_invalid"), result: engine.ExtractResult{PendingGroups: 1}, want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "lesson_source_invalid", IncludeDiagnostic: true}},
		{name: "private errors", err: errors.New("private detail"), want: SettlementDecision{NextPhase: settlementPermanent, ReasonCode: "processing_failed"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancelled {
				cancel()
			}
			if got := DecideSettlement(ctx, test.result, test.err); got != test.want {
				t.Fatalf("settlement = %+v, want %+v", got, test.want)
			}
		})
	}
}

type typedDiagnosticError string

func (e typedDiagnosticError) Error() string          { return string(e) }
func (e typedDiagnosticError) DiagnosticCode() string { return string(e) }

func TestFormatExtractionDiagnosticEvidenceRejectedSummary(t *testing.T) {
	res := engine.ExtractResult{
		ModelCalls: 1,
		Failure:    &engine.ExtractionDiagnostic{Group: 1, Code: "evidence_rejected"},
		Diagnostics: []engine.ExtractionDiagnostic{
			{Group: 1, Code: "lesson_invalid", Field: "lessons[0]"},
			{Group: 1, Code: "source_phrase_unmatched", Field: "lessons[1].source_phrases[0].phrase"},
			{Group: 1, Code: "lesson_rejected_falsified_evidence", Field: "lessons[1]"},
			{Group: 1, Code: "lesson_invalid", Field: "lessons[2]"},
			{Group: 1, Code: "secret leaked text!"},
			{Group: 2, Code: "other_group_code"},
		},
	}
	got := formatExtractionDiagnostic(res, "evidence_rejected", typedDiagnosticError("evidence_rejected"))
	want := "group 1 evidence_rejected (0 pending, 0 reused, 1 model calls): evidence_rejected (lesson_invalid=2, source_phrase_unmatched=1, lesson_rejected_falsified_evidence=1)"
	if got != want {
		t.Fatalf("formatExtractionDiagnostic = %q, want %q", got, want)
	}
	code, summary, action := describeInboxFailure(got)
	if code != "evidence_rejected" || summary != "模型提炼的结论未通过原文证据校验" || action == "" {
		t.Fatalf("describeInboxFailure(%q) = (%q, %q, %q)", got, code, summary, action)
	}
}
