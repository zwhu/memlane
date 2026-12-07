package completion

import (
	"context"
	"errors"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

// SanitizeBridgeError projects an in-process error onto the completion contract.
func SanitizeBridgeError(err error) error {
	if err == nil {
		return nil
	}
	be, ae := classifiedError(err)
	if be != nil {
		location := be.SchemaLocation
		if !bridge.ValidOutputSchemaLocation(location) {
			location = ""
		}
		reason := be.SchemaReason
		if !bridge.ValidOutputSchemaReason(reason) {
			reason = ""
		}
		expected := be.SchemaExpected
		if !bridge.ValidOutputSchemaExpected(expected) {
			expected = ""
		}
		return bridge.NewBridgeErrorWithSchemaDetail(be.Code, be.Status, be.Phase, be.Unwrap(), location, reason, expected)
	}
	if ae != nil {
		return gatewayError(ae.Code, ae.Status)
	}
	var cause error
	switch {
	case errors.Is(err, context.Canceled):
		cause = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		cause = context.DeadlineExceeded
	}
	return bridge.NewBridgeError("bridge_execution_failed", 502, bridge.DispatchPhaseUnknown, cause)
}

func validErrorStatus(status int) bool { return status >= 400 && status <= 599 }

func safeCode(code string) bool {
	switch code {
	case "agent_default_model_unavailable",
		"agent_default_provider_unsupported",
		"agent_session_model_unavailable",
		"agent_session_state_unavailable",
		"antigravity_account_location_unavailable",
		"antigravity_auth_home_layout_unsupported",
		"antigravity_authentication_required",
		"antigravity_cancelled",
		"antigravity_conversation_changed",
		"antigravity_conversation_unconfirmed",
		"antigravity_duplicate_initialization",
		"antigravity_initialization_unconfirmed",
		"antigravity_model_failed",
		"antigravity_model_or_context_changed",
		"antigravity_output_limit",
		"antigravity_process_cleanup_unknown",
		"antigravity_process_failed",
		"antigravity_process_unavailable",
		"antigravity_schema_failed",
		"antigravity_schema_not_bound",
		"antigravity_sleep_interrupted",
		"antigravity_structured_output_missing",
		"antigravity_terminal_invalid",
		"antigravity_timeout",
		"antigravity_tool_rejected",
		"antigravity_tools_not_isolated",
		"antigravity_transport_closed",
		"antigravity_transport_closed_or_limit",
		"antigravity_transport_invalid",
		"bridge_idle_timeout_invalid",
		"bridge_turn_timeout_invalid",
		"bridge_execution_failed",
		"bridge_busy",
		"bridge_inactive",
		"bridge_options_invalid",
		"bridge_profile_mismatch",
		"bridge_sampling_invalid",
		"bridge_sampling_unsupported",
		"codex_authentication_failed",
		"codex_authentication_required",
		"codex_cancelled",
		"codex_connection_failed",
		"codex_context_exceeded",
		"codex_event_identity_invalid",
		"codex_event_unrecognized",
		"codex_isolation_failed",
		"codex_messages_invalid",
		"codex_model_failed",
		"codex_model_mismatch",
		"codex_model_or_permissions_changed",
		"codex_model_unavailable",
		"codex_multiple_final_answers",
		"codex_output_limit",
		"codex_process_cleanup_unknown",
		"codex_process_unavailable",
		"codex_quota_exceeded",
		"codex_rate_limited",
		"codex_request_invalid",
		"codex_request_unsupported",
		"codex_response_format_unsupported",
		"codex_rpc_rejected",
		"codex_schema_failed",
		"codex_schema_invalid",
		"codex_schema_unsupported",
		"codex_sleep_interrupted",
		"codex_stream_disconnected",
		"codex_timeout",
		"codex_tool_or_rpc_rejected",
		"codex_transport_closed",
		"codex_transport_closed_or_limit",
		"codex_transport_invalid",
		"codex_unexpected_tool_execution",
		"codex_upstream_error",
		"generation_bridge_authentication_required",
		"generation_bridge_changed_revalidate",
		"invalid_request",
		"pi_authentication_required",
		"pi_auto_compaction_unexpected",
		"pi_cancelled",
		"pi_command_credential_unsupported",
		"pi_connection_failed",
		"pi_context_exceeded",
		"pi_event_unrecognized",
		"pi_interactive_request_rejected",
		"pi_model_failed",
		"pi_model_or_state_changed",
		"pi_native_schema_unconfirmed",
		"pi_output_limit",
		"pi_process_cleanup_unknown",
		"pi_process_unavailable",
		"pi_prompt_rejected",
		"pi_provider_configuration_invalid",
		"pi_provider_schema_unsupported",
		"pi_quota_exceeded",
		"pi_rate_limited",
		"pi_retry_or_terminal_invalid",
		"pi_rpc_rejected",
		"pi_schema_failed",
		"pi_sleep_interrupted",
		"pi_stream_disconnected",
		"pi_terminal_incomplete",
		"pi_timeout",
		"pi_tool_or_retry_rejected",
		"pi_tool_rejected",
		"pi_thinking_level_changed",
		"pi_transport_closed",
		"pi_transport_closed_or_limit",
		"pi_transport_invalid",
		"pi_unexpected_startup_event",
		"pi_upstream_error",
		"request_body_too_large",
		"traex_tools_not_isolated",
		"unsupported_generation_bridge":
		return true
	default:
		return false
	}
}

func classifiedError(err error) (*bridge.BridgeError, *agents.AgentError) {
	var be *bridge.BridgeError
	if errors.As(err, &be) && be != nil && safeCode(be.Code) && validErrorStatus(be.Status) {
		return be, nil
	}
	var ae *agents.AgentError
	if errors.As(err, &ae) && ae != nil && safeCode(ae.Code) && validErrorStatus(ae.Status) {
		return nil, ae
	}
	return nil, nil
}

func failureStatusAndCode(err error) (int, string) {
	if err == nil {
		return 200, "ok"
	}
	be, ae := classifiedError(err)
	switch {
	case be != nil:
		return be.Status, be.Code
	case ae != nil:
		return ae.Status, ae.Code
	default:
		return 502, "bridge_execution_failed"
	}
}
