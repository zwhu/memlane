package native

import (
	"errors"
	"fmt"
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

func isAllowedDiagnosticRole(role string) bool {
	return role == "user" || role == "assistant" || role == "tool"
}

func isAllowedDiagnosticReason(reason string) bool {
	return reason == "qa_header_match"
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
	if !isAllowedDiagnosticRole(d.Role) {
		d.Role = ""
	}
	if !isAllowedDiagnosticReason(d.Reason) {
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

func sessionCorrectionRule(code string) string {
	switch code {
	case "lesson_source_invalid", "evidence_rejected":
		return "只引用本窗 [#N] 条目，在 source_indices 中填写序号，并核对每条引文的 source_index、角色和原文。"
	case "lesson_invalid":
		return "为每条 lesson 填写具体标题、独立可理解的 statement 和至少一个可认领的来源 ID。"
	case "lesson_state_key_required":
		return "为 state 类型的 lesson 填写可长期复用的 state_key。"
	case "lesson_type_invalid":
		return "从 JSON Schema 规定的枚举中选择 lesson_type。"
	case "graph_entity_invalid":
		return "为每个实体填写非空名称和有效类型，优先沿用 ENTITY GLOSSARY。"
	case "graph_edge_invalid":
		return "检查零基 lesson_index、关系名和事实描述，确保边的两端是不同实体。"
	case "graph_endpoint_name_missing":
		return "边的两个端点必须使用实体列表或 ENTITY GLOSSARY 中已有的名称，缺少证据时省略该边。"
	case "graph_endpoint_type_mismatch":
		return "使边的端点类型与实体列表或 ENTITY GLOSSARY 中同名实体的类型一致。"
	case "graph_endpoint_invalid":
		return "使边的端点名称和类型与实体列表或 ENTITY GLOSSARY 完全一致。"
	case "completion_schema_invalid", "completion_response_invalid", "codex_schema_failed", "pi_schema_failed",
		"antigravity_schema_failed", "antigravity_structured_output_missing":
		return "只输出符合指定 JSON Schema 的对象，检查必填字段、字段类型和枚举值。"
	case "source_phrase_wrong_entry":
		return "按 entry_id 和 role 核对每条引文，逐字摘录对应条目的原文，无法核实时省略引文。"
	default:
		return ""
	}
}

func sessionCorrectionFeedback(lastFailure string, detail *engine.ExtractionDiagnostic) string {
	code := lastFailure
	if detail != nil {
		safe := sanitizeExtractionDiagnostic(*detail)
		detail = &safe
		if sessionCorrectionRule(detail.Code) != "" {
			code = detail.Code
		}
	}
	rule := sessionCorrectionRule(code)
	if rule == "" {
		return ""
	}
	fields := []string{"code=" + code}
	if detail != nil {
		if detail.Field != "" {
			fields = append(fields, "field="+detail.Field)
		}
		if detail.Role != "" {
			fields = append(fields, "role="+detail.Role)
		}
		if detail.Reason != "" {
			fields = append(fields, "reason="+detail.Reason)
		}
		if detail.SourcePosition > 0 {
			fields = append(fields, fmt.Sprintf("source_position=%d", detail.SourcePosition))
		}
		if detail.OtherPosition > 0 {
			fields = append(fields, fmt.Sprintf("other_position=%d", detail.OtherPosition))
		}
	}
	return "上次输出校验失败，本次为纠错重试（" + strings.Join(fields, ", ") + "）。请修正：" + rule
}

func isDefiniteSessionOutputError(err error) bool {
	var schema *schemaError
	if errors.As(err, &schema) {
		return isDefiniteSessionOutputCode(schema.code)
	}
	return isDefiniteSessionOutputCode(completionErrorCode(err))
}

func sessionErrorDiagnostic(err error) engine.ExtractionDiagnostic {
	var detail *outputDiagnosticError
	if errors.As(err, &detail) {
		return sanitizeExtractionDiagnostic(detail.diagnostic)
	}
	return sanitizeExtractionDiagnostic(engine.ExtractionDiagnostic{Code: extractErrorClass(engine.ExtractModeSessions, err)})
}
