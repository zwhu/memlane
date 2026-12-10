package engine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/zwhu/memlane/kit/agents/bridge"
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

// FaultClass is the provider-neutral completion classification.
type FaultClass = bridge.FaultClass

const (
	FaultSchemaUnsupported = bridge.FaultSchemaUnsupported
	FaultSchemaInvalid     = bridge.FaultSchemaInvalid
)

func ClassifyCompletionFault(code string, status int, cause error) FaultClass {
	return bridge.ClassifyFault(code, status, cause)
}

func IsBridgeHTTPDiagnosticCode(code string) bool { return bridge.IsHTTPDiagnosticCode(code) }

// IsBridgeExtractionFailure reports whether the runner can attach its request reference.
func IsBridgeExtractionFailure(code string) bool { return bridge.IsExtractionFailure(code) }

var extractionDiagnosticField = regexp.MustCompile(`^(lessons|decisions)(\[[0-9]+\])?(\.[a-z_]+(\[[0-9]+\])?)*$`)

// ValidExtractionDiagnosticField reports whether field is an allowlisted
// extraction diagnostic path safe for user-facing failure formatting and prompts.
func ValidExtractionDiagnosticField(field string) bool {
	return extractionDiagnosticField.MatchString(field)
}

// ValidOutputSchemaLocation reports whether location matches the bridge schema
// location allowlist.
func ValidOutputSchemaLocation(location string) bool {
	return bridge.ValidOutputSchemaLocation(location)
}

// DiagnosticCode extracts a safe structured diagnostic code from typed engine errors.
func DiagnosticCode(err error) string {
	var remote *EngineError
	if errors.As(err, &remote) && remote != nil && remote.Code != "" {
		return remote.Code
	}
	var coded interface{ DiagnosticCode() string }
	if errors.As(err, &coded) && coded != nil {
		return coded.DiagnosticCode()
	}
	return ""
}

// CompletionFault normalizes typed completion errors and preserves their diagnostic code.
func CompletionFault(err error) FaultClass {
	var fault interface{ FaultClass() FaultClass }
	if errors.As(err, &fault) {
		return fault.FaultClass()
	}
	var remote *EngineError
	if errors.As(err, &remote) {
		return bridge.ClassifyFault(remote.Code, remote.StatusCode, err)
	}
	return bridge.ClassifyFault("", 0, err)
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
	}
	if bridge.IsProviderRateLimit(code) || bridge.IsWatchdogTimeout(code, nil) || bridge.IsTransientUnavailable(code) {
		return code, true
	}
	switch code {
	case "timeout", "deadline_exceeded":
		return code, true
	case "model_not_found", "unauthorized", "auth_failed":
		return code, false
	}
	if bridge.IsHTTPDiagnosticCode(code) {
		switch bridge.ClassifyFault(code, status, nil) {
		case bridge.FaultAuthRequired, bridge.FaultUnavailable:
			return code, false
		}
	}
	return "", false
}
