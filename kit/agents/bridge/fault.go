package bridge

import (
	"context"
	"errors"
	"strings"
)

// FaultClass describes the failure independently of the bridge host.
type FaultClass string

const (
	FaultSchemaUnsupported FaultClass = "schema_unsupported"
	FaultSchemaInvalid     FaultClass = "schema_invalid"
	FaultTimeout           FaultClass = "timeout"
	FaultAuthRequired      FaultClass = "auth_required"
	FaultRateLimited       FaultClass = "rate_limited"
	FaultContextExceeded   FaultClass = "context_exceeded"
	FaultUnavailable       FaultClass = "unavailable"
	FaultModelFailed       FaultClass = "model_failed"
)

func diagnosticKind(code string) (kind string, hostCode bool) {
	prefix, suffix, ok := strings.Cut(code, "_")
	if ok {
		switch prefix {
		case "codex", "traex", "pi", "antigravity":
			return suffix, true
		}
	}
	return code, false
}

// IsWatchdogTimeout distinguishes a bridge-owned timeout from an unconfirmed
// timeout between the engine and its caller.
func IsWatchdogTimeout(code string, err error) bool {
	kind, host := diagnosticKind(code)
	return host && kind == "timeout" || errors.Is(err, ErrIdleTimeout) || errors.Is(err, ErrTurnTimeout)
}

func ClassifyFault(code string, status int, cause error) FaultClass {
	kind, _ := diagnosticKind(code)
	switch {
	case IsWatchdogTimeout(code, cause):
		return FaultTimeout
	case errors.Is(cause, ErrRemoteInterrupted), errors.Is(cause, ErrPoolClosing), errors.Is(cause, ErrSystemSleep):
		return FaultUnavailable
	case errors.Is(cause, context.DeadlineExceeded):
		return FaultTimeout
	case code == "bridge_busy" || IsProviderRateLimit(code):
		return FaultRateLimited
	}
	switch kind {
	case "schema_unsupported", "response_format_unsupported", "provider_schema_unsupported", "completion_schema_unsupported":
		return FaultSchemaUnsupported
	case "schema_invalid", "schema_failed", "structured_output_missing", "native_schema_unconfirmed", "schema_not_bound",
		"completion_schema_invalid", "completion_response_invalid":
		return FaultSchemaInvalid
	case "authentication_required", "unauthorized", "auth_failed", "auth_unavailable", "authentication_failed":
		return FaultAuthRequired
	case "context_exceeded", "completion_input_limit", "context_length_exceeded":
		return FaultContextExceeded
	case "model_unavailable", "model_not_found", "process_unavailable", "cli_unavailable", "remote_interrupted", "sleep_interrupted",
		"engine_unavailable", "temporary_disconnect", "connection_reset", "connection_failed", "stream_disconnected", "upstream_error",
		"transport_closed", "transport_closed_or_limit",
		"bridge_inactive", "generation_not_configured", "process_cleanup_unknown", "502", "503", "http_502", "http_503":
		return FaultUnavailable
	case "timeout", "deadline_exceeded", "provider_timeout", "engine_timeout", "extract_timeout":
		return FaultTimeout
	case "model_failed", "cancelled", "bridge_execution_failed":
		return FaultModelFailed
	}
	switch status {
	case 401, 403:
		return FaultAuthRequired
	case 408, 504:
		return FaultTimeout
	case 429:
		return FaultRateLimited
	case 502, 503, 529:
		if code == "" {
			return FaultUnavailable
		}
	}
	return FaultModelFailed
}

// IsHTTPDiagnosticCode allowlists fixed codes before importing an HTTP error
// into the engine. Provider-supplied arbitrary code strings remain private.
func IsHTTPDiagnosticCode(code string) bool {
	if IsExtractionFailure(code) {
		return true
	}
	switch code {
	case "bridge_busy", "bridge_inactive", "generation_not_configured", "generation_handoff_in_progress",
		"bridge_execution_failed", "completion_schema_invalid", "completion_response_invalid", "lesson_source_invalid",
		"evidence_rejected", "lesson_invalid", "lesson_state_key_required", "lesson_type_invalid",
		"graph_entity_invalid", "graph_edge_invalid", "graph_endpoint_invalid":
		return true
	}
	kind, host := diagnosticKind(code)
	if !host {
		return false
	}
	switch kind {
	case "schema_unsupported", "provider_schema_unsupported", "response_format_unsupported", "schema_invalid", "schema_failed",
		"authentication_required", "authentication_failed", "quota_exceeded", "model_unavailable", "process_unavailable", "cli_unavailable", "model_failed",
		"timeout", "cancelled", "process_cleanup_unknown", "context_exceeded", "rate_limited", "remote_interrupted", "sleep_interrupted",
		"connection_failed", "stream_disconnected", "upstream_error", "transport_closed", "transport_closed_or_limit", "terminal_incomplete":
		return true
	}
	return false
}

// IsExtractionFailure reports which terminal bridge codes may leave the
// runner's extraction route with a request reference.
func IsExtractionFailure(code string) bool {
	switch code {
	case "antigravity_authentication_required", "antigravity_schema_failed", "antigravity_structured_output_missing", "antigravity_timeout", "antigravity_tool_rejected", "antigravity_tools_not_isolated",
		"codex_authentication_required", "codex_context_exceeded", "codex_event_unrecognized", "codex_model_or_permissions_changed", "codex_process_cleanup_unknown", "codex_schema_failed", "codex_timeout", "codex_tool_or_rpc_rejected", "codex_unexpected_tool_execution",
		"pi_authentication_required", "pi_auto_compaction_unexpected", "pi_context_exceeded", "pi_event_unrecognized", "pi_output_limit", "pi_schema_failed", "pi_timeout", "pi_tool_or_retry_rejected", "pi_tool_rejected", "traex_tools_not_isolated":
		return true
	}
	return false
}

// IsTransientUnavailable distinguishes process and transport availability
// from an unavailable model or missing CLI.
func IsTransientUnavailable(code string) bool {
	kind, _ := diagnosticKind(code)
	switch kind {
	case "process_unavailable", "remote_interrupted", "sleep_interrupted", "engine_unavailable", "temporary_disconnect", "connection_reset",
		"connection_failed", "stream_disconnected", "upstream_error", "transport_closed", "transport_closed_or_limit",
		"502", "503", "http_502", "http_503":
		return true
	}
	return false
}

// IsProviderRateLimit identifies stable upstream diagnostic codes for throttling.
func IsProviderRateLimit(code string) bool {
	kind, _ := diagnosticKind(code)
	switch kind {
	case "rate_limited", "rate_limit", "rate_limit_exceeded", "quota_exceeded", "rate_or_quota_limit", "http_429", "429":
		return true
	}
	return false
}
