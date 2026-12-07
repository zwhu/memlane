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
	diagnostic     engine.ExtractionDiagnostic
	schemaReason   string
	schemaExpected string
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

var extractionDiagnosticCodes = wordSet(`
source_index_stripped lesson_rejected_no_valid_source lesson_rejected_falsified_evidence
source_phrase_omitted source_phrase_entry_unlisted source_phrase_unmatched
source_phrase_wrong_entry source_phrase_ambiguous source_phrase_role_repaired
lesson_source_repaired graph_endpoint_name_missing graph_endpoint_type_mismatch
group_graph_dependency_changed cancelled timeout missing_raw_entries model_unavailable extract_failed
adjudication_fallback_keep adjudication_index_invalid adjudication_target_invalid
adjudication_date_inversion adjudication_state_key_invalid`)

func sanitizeExtractionDiagnostic(d engine.ExtractionDiagnostic) engine.ExtractionDiagnostic {
	if !extractionDiagnosticCodes[d.Code] && !isDefiniteSessionOutputCode(d.Code) {
		d.Code = ""
	}
	if !sessionOutputPosition.MatchString(d.Field) {
		d.Field = ""
	}
	switch d.Role {
	case "user", "assistant", "tool":
	default:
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

var sessionOutputPosition = regexp.MustCompile(`^(lessons|entities|edges|decisions)(\[[0-9]{1,7}\](\.(title|statement|why_learned|lesson_type|state_key|source_indices|source_index|search_terms|source_entry_ids|source_phrases|entry_id|role|phrase|name|entity_type|summary|aliases|lesson_index|src_name|src_type|dst_name|dst_type|rel|fact_text|draft_index|action|reuse_state_key|supersede_ids)(\[[0-9]{1,7}\](\.(entry_id|source_index|role|phrase))?)?)?)?$`)

func validSchemaReason(reason string) bool {
	switch reason {
	case "invalid_json", "output_too_large", "missing_required",
		"additional_property", "type_mismatch", "schema_mismatch":
		return true
	default:
		return false
	}
}

func validSchemaExpected(expected string) bool {
	switch expected {
	case "object", "array", "string", "integer", "number", "boolean", "null":
		return true
	default:
		return false
	}
}

func bridgeOutputError(code, path string) error {
	return bridgeOutputDetailError(code, path, "", "")
}

func bridgeOutputDetailError(code, path, reason, expected string) error {
	if !validSchemaReason(reason) {
		reason = ""
	}
	if !validSchemaExpected(expected) {
		expected = ""
	}
	if sourceFieldPosition.MatchString(path) {
		return &outputDiagnosticError{
			schemaError:    &schemaError{"lesson_source_invalid"},
			diagnostic:     engine.ExtractionDiagnostic{Code: "lesson_source_invalid", Field: path},
			schemaReason:   reason,
			schemaExpected: expected,
		}
	}
	if sessionOutputPosition.MatchString(path) {
		return &outputDiagnosticError{
			schemaError:    &schemaError{code},
			diagnostic:     engine.ExtractionDiagnostic{Code: code, Field: path},
			schemaReason:   reason,
			schemaExpected: expected,
		}
	}
	if reason != "" || expected != "" {
		return &outputDiagnosticError{
			schemaError:    &schemaError{code},
			diagnostic:     engine.ExtractionDiagnostic{Code: code},
			schemaReason:   reason,
			schemaExpected: expected,
		}
	}
	return &schemaError{code}
}

func isDefiniteSessionOutputCode(code string) bool {
	return definiteSessionOutputCodes[code] || engine.IsBridgeHTTPDiagnosticCode(code) && engine.ClassifyCompletionFault(code, 0, nil) == engine.FaultSchemaInvalid
}

var definiteSessionOutputCodes = wordSet(`
completion_schema_invalid completion_response_invalid lesson_source_invalid evidence_rejected
lesson_invalid lesson_state_key_required lesson_type_invalid graph_entity_invalid
graph_edge_invalid graph_endpoint_invalid`)

func sessionErrorDiagnostic(err error) engine.ExtractionDiagnostic {
	var detail *outputDiagnosticError
	if errors.As(err, &detail) {
		return sanitizeExtractionDiagnostic(detail.diagnostic)
	}
	return sanitizeExtractionDiagnostic(engine.ExtractionDiagnostic{Code: sessionErrorCode(err)})
}

func sessionErrorCode(err error) string {
	var schema *schemaError
	if errors.As(err, &schema) {
		return schema.code
	}
	if code := completionErrorCode(err); isDefiniteSessionOutputCode(code) {
		return code
	}
	switch {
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
