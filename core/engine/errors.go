package engine

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrModelDigestMismatch   = errors.New("model digest mismatch")
	ErrUnauthorized          = errors.New("unauthorized")
	ErrForbidden             = errors.New("forbidden")
	ErrNotFound              = errors.New("not found")
	ErrConflict              = errors.New("conflict")
	ErrUnavailable           = errors.New("engine unavailable")
	ErrInternal              = errors.New("engine internal error")
	ErrInvalidArgument       = errors.New("invalid argument")
	ErrPathDenied            = errors.New("path denied")
	ErrContentTooLarge       = errors.New("content too large")
	ErrNotUTF8Text           = errors.New("content is not UTF-8 text")
	ErrUnknownEngine         = errors.New("unknown engine")
	ErrUnsupportedCapability = errors.New("unsupported engine capability")
	ErrDatasetNotProvisioned = errors.New("dataset not provisioned")
)

type EngineError struct {
	StatusCode int
	Code       string
	Message    string
	Err        error
}

func (e *EngineError) Error() string {
	var parts []string
	if e.StatusCode != 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.StatusCode))
	}
	if e.Code != "" {
		parts = append(parts, e.Code)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	} else if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	if len(parts) == 0 {
		return "engine error"
	}
	return strings.Join(parts, ": ")
}

func (e *EngineError) Unwrap() error { return e.Err }

// IsBridgeExtractionFailure reports which terminal bridge codes may leave the
// runner's extraction route with a request reference.
func IsBridgeExtractionFailure(code string) bool {
	switch code {
	case "antigravity_authentication_required", "antigravity_schema_failed", "antigravity_structured_output_missing", "antigravity_timeout", "antigravity_tool_rejected", "antigravity_tools_not_isolated",
		"codex_authentication_required", "codex_context_exceeded", "codex_event_unrecognized", "codex_model_or_permissions_changed", "codex_process_cleanup_unknown", "codex_schema_failed", "codex_timeout", "codex_tool_or_rpc_rejected", "codex_unexpected_tool_execution",
		"pi_auto_compaction_unexpected", "pi_event_unrecognized", "pi_schema_failed", "pi_timeout", "pi_tool_or_retry_rejected", "pi_tool_rejected", "traex_tools_not_isolated":
		return true
	}
	return false
}

// ExtractionCompletionClass identifies known provider failures that may be
// scheduled again once the caller has established that the result is known.
func ExtractionCompletionClass(code string, status int) (string, bool) {
	switch code {
	case "":
		switch status {
		case 429, 502, 503:
			return fmt.Sprint(status), true
		case 401:
			return "unauthorized", false
		}
	case "codex_model_unavailable", "model_not_found", "unauthorized", "auth_failed",
		"codex_authentication_required", "antigravity_authentication_required":
		return code, false
	case "codex_timeout", "pi_timeout", "antigravity_timeout", "traex_timeout", "timeout", "deadline_exceeded",
		"rate_limit", "rate_limit_exceeded", "http_429", "http_502", "http_503", "connection_reset", "codex_rate_limited", "rate_or_quota_limit", "429", "502", "503", "temporary_disconnect", "remote_interrupted",
		"codex_remote_interrupted", "pi_remote_interrupted", "antigravity_remote_interrupted", "traex_remote_interrupted":
		return code, true
	}
	return "", false
}
