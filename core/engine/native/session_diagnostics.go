package native

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

type outputDiagnosticError struct {
	*schemaError
	diagnostic engine.ExtractionDiagnostic
}

func (e *outputDiagnosticError) Unwrap() error { return e.schemaError }

func sourceDiagnostic(code, field string, source, other int) error {
	return &outputDiagnosticError{
		schemaError: &schemaError{code},
		diagnostic: engine.ExtractionDiagnostic{
			Code: code, Field: field, SourcePosition: source, OtherPosition: other,
		},
	}
}

func recordExtractionDiagnostic(dst *[]engine.ExtractionDiagnostic, diagnostic engine.ExtractionDiagnostic) {
	if dst != nil && len(*dst) < 64 {
		if diagnostic = sanitizeExtractionDiagnostic(diagnostic); diagnostic.Code != "" {
			*dst = append(*dst, diagnostic)
		}
	}
}

func isAllowedDiagnosticCode(code string) bool {
	switch code {
	case "source_index_stripped", "lesson_rejected_no_valid_source", "lesson_rejected_falsified_evidence",
		"source_phrase_omitted", "source_phrase_entry_unlisted", "source_phrase_unmatched",
		"source_phrase_wrong_entry", "source_phrase_ambiguous", "source_phrase_role_repaired",
		"lesson_source_repaired", "graph_endpoint_name_missing", "graph_endpoint_type_mismatch",
		"group_graph_dependency_changed", "cancelled", "timeout", "missing_raw_entries",
		"model_unavailable", "extract_failed":
		return true
	default:
		return isDefiniteSessionOutputCode(code)
	}
}

func sanitizeExtractionDiagnostic(d engine.ExtractionDiagnostic) engine.ExtractionDiagnostic {
	if !isAllowedDiagnosticCode(d.Code) {
		d.Code = ""
	}
	if !sessionOutputPosition.MatchString(d.Field) {
		d.Field = ""
	}
	if d.Role != "user" && d.Role != "assistant" && d.Role != "tool" {
		d.Role = ""
	}
	if d.Reason != "qa_header_match" {
		d.Reason = ""
	}
	d.Group = max(0, d.Group)
	d.SourcePosition = max(0, d.SourcePosition)
	d.OtherPosition = max(0, d.OtherPosition)
	return d
}

func schemaFailureCode(path string) string {
	if strings.Contains(path, ".source_entry_ids[") || strings.HasSuffix(path, ".entry_id") {
		return "lesson_source_invalid"
	}
	return "completion_schema_invalid"
}

var sourceFieldPosition = regexp.MustCompile(`^lessons\[[0-9]{1,7}\]\.(source_entry_ids\[[0-9]{1,7}\]|source_phrases\[[0-9]{1,7}\]\.entry_id)$`)

var sessionOutputPosition = regexp.MustCompile(`^(lessons|entities|edges)(\[[0-9]{1,7}\](\.(title|statement|why_learned|lesson_type|state_key|source_indices|source_index|source_entry_ids|source_phrases|entry_id|role|phrase|name|entity_type|summary|aliases|lesson_index|src_name|src_type|dst_name|dst_type|rel|fact_text)(\[[0-9]{1,7}\](\.(entry_id|source_index|role|phrase))?)?)?)?$`)

func bridgeOutputError(code, path string) error {
	if sourceFieldPosition.MatchString(path) {
		return sourceDiagnostic("lesson_source_invalid", path, 0, 0)
	}
	if sessionOutputPosition.MatchString(path) {
		return sourceDiagnostic(code, path, 0, 0)
	}
	return &schemaError{code}
}

func isDefiniteSessionOutputCode(code string) bool {
	switch code {
	case "codex_schema_failed", "pi_schema_failed", "antigravity_schema_failed", "antigravity_structured_output_missing",
		"completion_schema_invalid", "completion_response_invalid", "lesson_source_invalid", "evidence_rejected",
		"lesson_invalid", "lesson_state_key_required", "lesson_type_invalid", "graph_entity_invalid",
		"graph_edge_invalid", "graph_endpoint_invalid":
		return true
	}
	return false
}
func sessionErrorDiagnostic(err error) engine.ExtractionDiagnostic {
	var detail *outputDiagnosticError
	if errors.As(err, &detail) {
		return sanitizeExtractionDiagnostic(detail.diagnostic)
	}
	return sanitizeExtractionDiagnostic(engine.ExtractionDiagnostic{Code: sessionErrorCode(err)})
}

func sessionErrorCode(err error) string {
	var schema *schemaError
	switch {
	case errors.As(err, &schema):
		return schema.code
	case isDefiniteSessionOutputCode(completionErrorCode(err)):
		return completionErrorCode(err)
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, engine.ErrNotFound):
		return "missing_raw_entries"
	case errors.Is(err, ErrCompleterUnavailable):
		return "model_unavailable"
	default:
		return "extract_failed"
	}
}
