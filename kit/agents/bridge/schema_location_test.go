package bridge

import (
	"strings"
	"testing"
)

func TestValidateOutputReportsOnlySchemaLocations(t *testing.T) {
	var schema map[string]any
	err := decode([]byte(`{"type":"object","properties":{"records":{"type":"array","items":{"type":"object","properties":{
		"identifier":{"type":"string","enum":["allowed"]}},"required":["identifier"],"additionalProperties":false}}},
		"required":["records"],"additionalProperties":false}`), &schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ raw, wantLoc, wantReason, wantExpected string }{
		{`{"records":[{"identifier":"allowed"},{"identifier":"private value"}]}`, "records[1].identifier", SchemaReasonSchemaMismatch, "string"},
		{`{"records":[{"private-key":"allowed","identifier":"allowed"}]}`, "records[0]", SchemaReasonAdditionalProperty, ""},
	} {
		_, err := ValidateOutput(test.raw, schema, schema, 0)
		if err == nil {
			t.Fatal("accepted the invalid response")
		}
		fault := outputSchemaFault("codex_schema_failed", err)
		if fault.OutputSchemaLocation() != test.wantLoc || !ValidOutputSchemaLocation(fault.OutputSchemaLocation()) ||
			fault.OutputSchemaReason() != test.wantReason || !ValidOutputSchemaReason(fault.OutputSchemaReason()) ||
			fault.OutputSchemaExpected() != test.wantExpected ||
			strings.Contains(fault.Error(), "private") {
			t.Fatal(fault.Error(), fault.OutputSchemaLocation(), fault.OutputSchemaReason(), fault.OutputSchemaExpected())
		}
	}
}

func TestValidateOutputHonorsOriginalOptionalFieldsAndReportsAllowlistedReasons(t *testing.T) {
	// Mirrors CodingDistillAndGraphSchema: top-level requires lessons/entities/edges,
	// entities items require all 4 fields, while lessons items intentionally omit required
	// so optional properties (e.g. source_phrases, search_terms) may be omitted by models.
	var originalSchema map[string]any
	err := decode([]byte(`{
		"type":"object","additionalProperties":false,"required":["lessons","entities","edges"],
		"properties":{
			"lessons":{"type":"array","items":{
				"type":"object","additionalProperties":false,
				"properties":{
					"title":{"type":"string"},
					"statement":{"type":"string"},
					"why_learned":{"type":"string"},
					"lesson_type":{"type":"string","enum":["pitfall","state","convention","location","change","constraint","other"]},
					"state_key":{"type":"string"},
					"source_indices":{"type":"array","items":{"type":"integer"}},
					"search_terms":{"type":"array","items":{"type":"string"}},
					"source_phrases":{"type":"array","items":{
						"type":"object","additionalProperties":false,
						"properties":{
							"source_index":{"type":"integer"},
							"role":{"type":"string"},
							"phrase":{"type":"string"}
						}
					}}
				}
			}},
			"entities":{"type":"array","items":{
				"type":"object","additionalProperties":false,"required":["name","entity_type","summary","aliases"],
				"properties":{
					"name":{"type":"string"},
					"entity_type":{"type":"string"},
					"summary":{"type":"string"},
					"aliases":{"type":"array","items":{"type":"string"}}
				}
			}},
			"edges":{"type":"array","items":{
				"type":"object","additionalProperties":false,
				"properties":{
					"lesson_index":{"type":"integer"},
					"src_name":{"type":"string"}
				}
			}}
		}
	}`), &originalSchema)
	if err != nil {
		t.Fatal(err)
	}
	transportSchema, err := StrictifySchema(originalSchema)
	if err != nil {
		t.Fatalf("StrictifySchema: %v", err)
	}

	// Before/after contrast: JSON omitting optional source_phrases/search_terms/state_key/source_indices
	// fails transportSchema (StrictifySchema forced all properties into required),
	// yet ValidateOutput MUST accept it because originalSchema permits omission.
	omittedOptional := `{"lessons":[{"title":"Keep","statement":"Use WAL","why_learned":"perf","lesson_type":"convention"}],"entities":[],"edges":[]}`
	var decoded any
	if err := decode([]byte(omittedOptional), &decoded); err != nil {
		t.Fatal(err)
	}
	if ValidateJSON(transportSchema, decoded) == nil {
		t.Fatal("expected StrictifySchema transportSchema to require omitted optional lesson properties")
	}
	got, err := ValidateOutput(omittedOptional, originalSchema, transportSchema, 0)
	if err != nil || got != omittedOptional {
		t.Fatalf("ValidateOutput rejected valid optional omission: out=%q err=%v", got, err)
	}

	// ValidateOutput MUST still reject originalSchema violations with safe allowlisted reasons, locations & expected types.
	cases := []struct {
		name         string
		raw          string
		maxBytes     int64
		wantLoc      string
		wantReason   string
		wantExpected string
		forbidden    string
	}{
		{
			name:         "missing_root_required",
			raw:          `{"lessons":[],"entities":[]}`,
			wantLoc:      "edges",
			wantReason:   SchemaReasonMissingRequired,
			wantExpected: "array",
		},
		{
			name:         "missing_nested_required",
			raw:          `{"lessons":[],"entities":[{"name":"Go","entity_type":"lang","summary":"s"}],"edges":[]}`,
			wantLoc:      "entities[0].aliases",
			wantReason:   SchemaReasonMissingRequired,
			wantExpected: "array",
		},
		{
			name:         "wrong_nested_field_type",
			raw:          `{"lessons":[{"title":"Keep","source_indices":["not-an-int"]}],"entities":[],"edges":[]}`,
			wantLoc:      "lessons[0].source_indices[0]",
			wantReason:   SchemaReasonTypeMismatch,
			wantExpected: "integer",
			forbidden:    "not-an-int",
		},
		{
			name:         "wrong_search_terms_type",
			raw:          `{"lessons":[{"title":"Keep","search_terms":"single-string-secret"}],"entities":[],"edges":[]}`,
			wantLoc:      "lessons[0].search_terms",
			wantReason:   SchemaReasonTypeMismatch,
			wantExpected: "array",
			forbidden:    "single-string-secret",
		},
		{
			name:         "enum_mismatch_keeps_schema_mismatch_and_string_expected",
			raw:          `{"lessons":[{"title":"Keep","lesson_type":"architecture_rule_secret"}],"entities":[],"edges":[]}`,
			wantLoc:      "lessons[0].lesson_type",
			wantReason:   SchemaReasonSchemaMismatch,
			wantExpected: "string",
			forbidden:    "architecture_rule_secret",
		},
		{
			name:         "wrong_root_type",
			raw:          `["not-an-object"]`,
			wantLoc:      "",
			wantReason:   SchemaReasonTypeMismatch,
			wantExpected: "object",
			forbidden:    "not-an-object",
		},
		{
			name:         "undeclared_nested_property",
			raw:          `{"lessons":[{"title":"Keep","secret_extra_key":"secret_val"}],"entities":[],"edges":[]}`,
			wantLoc:      "lessons[0]",
			wantReason:   SchemaReasonAdditionalProperty,
			wantExpected: "",
			forbidden:    "secret",
		},
		{
			name:         "undeclared_root_property",
			raw:          `{"lessons":[],"entities":[],"edges":[],"secret_root_key":"secret_val"}`,
			wantLoc:      "",
			wantReason:   SchemaReasonAdditionalProperty,
			wantExpected: "",
			forbidden:    "secret",
		},
		{
			name:         "markdown_fenced_json",
			raw:          "```json\n{\"lessons\":[],\"entities\":[],\"edges\":[]}\n```",
			wantLoc:      "",
			wantReason:   SchemaReasonInvalidJSON,
			wantExpected: "",
			forbidden:    "```",
		},
		{
			name:         "plain_non_json",
			raw:          "Here is the private summary you asked for",
			wantLoc:      "",
			wantReason:   SchemaReasonInvalidJSON,
			wantExpected: "",
			forbidden:    "private",
		},
		{
			name:         "output_too_large",
			raw:          `{"lessons":[],"entities":[],"edges":[]}`,
			maxBytes:     8,
			wantLoc:      "",
			wantReason:   SchemaReasonOutputTooLarge,
			wantExpected: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateOutput(tc.raw, originalSchema, transportSchema, tc.maxBytes)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			fault := outputSchemaFault("pi_schema_failed", err)
			if fault.Code != "pi_schema_failed" || fault.Status != 502 || fault.Phase != DispatchPhaseTerminal {
				t.Fatalf("unexpected fault envelope: %+v", fault)
			}
			if fault.OutputSchemaLocation() != tc.wantLoc {
				t.Fatalf("SchemaLocation = %q, want %q", fault.OutputSchemaLocation(), tc.wantLoc)
			}
			if fault.OutputSchemaReason() != tc.wantReason || !ValidOutputSchemaReason(fault.OutputSchemaReason()) {
				t.Fatalf("SchemaReason = %q, want %q", fault.OutputSchemaReason(), tc.wantReason)
			}
			if fault.OutputSchemaExpected() != tc.wantExpected {
				t.Fatalf("SchemaExpected = %q, want %q", fault.OutputSchemaExpected(), tc.wantExpected)
			}
			if tc.wantExpected != "" && !ValidOutputSchemaExpected(fault.OutputSchemaExpected()) {
				t.Fatalf("SchemaExpected %q failed allowlist", fault.OutputSchemaExpected())
			}
			if tc.forbidden != "" {
				if strings.Contains(fault.OutputSchemaLocation(), tc.forbidden) ||
					strings.Contains(fault.OutputSchemaReason(), tc.forbidden) ||
					strings.Contains(fault.OutputSchemaExpected(), tc.forbidden) ||
					strings.Contains(fault.Error(), tc.forbidden) {
					t.Fatalf("leaked forbidden token %q in fault %+v", tc.forbidden, fault)
				}
			}
		})
	}

	// Plain-text mode (originalSchema == nil) must continue validating against transportSchema.
	textTransport := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"text": map[string]any{"type": "string"}},
		"required":             []any{"text"},
		"additionalProperties": false,
	}
	if out, err := ValidateOutput(`{"text":"hello"}`, nil, textTransport, 0); err != nil || out != "hello" {
		t.Fatalf("plain-text valid: out=%q err=%v", out, err)
	}
	for _, tc := range []struct {
		raw, wantLoc, wantReason, wantExpected string
	}{
		{`{}`, "text", SchemaReasonMissingRequired, "string"},
		{`{"text":42}`, "text", SchemaReasonTypeMismatch, "string"},
		{`{"text":"hi","secret_key":1}`, "", SchemaReasonAdditionalProperty, ""},
	} {
		_, err := ValidateOutput(tc.raw, nil, textTransport, 0)
		if err == nil {
			t.Fatalf("plain-text accepted invalid %s", tc.raw)
		}
		fault := outputSchemaFault("pi_schema_failed", err)
		if fault.OutputSchemaLocation() != tc.wantLoc || fault.OutputSchemaReason() != tc.wantReason || fault.OutputSchemaExpected() != tc.wantExpected {
			t.Fatalf("plain-text %s: got loc=%q reason=%q expected=%q, want loc=%q reason=%q expected=%q",
				tc.raw, fault.OutputSchemaLocation(), fault.OutputSchemaReason(), fault.OutputSchemaExpected(), tc.wantLoc, tc.wantReason, tc.wantExpected)
		}
	}
}

func TestValidOutputSchemaExpectedAndBridgeErrorDetail(t *testing.T) {
	allowed := []string{"object", "array", "string", "integer", "number", "boolean", "null"}
	for _, kind := range allowed {
		if !ValidOutputSchemaExpected(kind) {
			t.Fatalf("expected %q to be allowed", kind)
		}
		be := NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, DispatchPhaseTerminal, nil, "lessons[0].search_terms", SchemaReasonTypeMismatch, kind)
		if be.OutputSchemaLocation() != "lessons[0].search_terms" || be.OutputSchemaReason() != SchemaReasonTypeMismatch || be.OutputSchemaExpected() != kind {
			t.Fatalf("unexpected BridgeError for %q: %+v", kind, be)
		}
	}
	for _, bad := range []string{"", "ARRAY", "float", "int", "string|null", "secret\narray", "array "} {
		if ValidOutputSchemaExpected(bad) {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
	scrubbed := NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, "bad phase", nil, "bad\nloc", "bad reason", "secret type")
	if scrubbed.Phase != DispatchPhaseUnknown || scrubbed.OutputSchemaLocation() != "" || scrubbed.OutputSchemaReason() != "" || scrubbed.OutputSchemaExpected() != "" {
		t.Fatalf("dirty detail not scrubbed: %+v", scrubbed)
	}

	// Union type arrays do not have a single allowlisted scalar type; expected stays empty.
	unionSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"note"},
		"properties": map[string]any{
			"note": map[string]any{"type": []any{"string", "null"}},
		},
	}
	_, err := ValidateOutput(`{"note":123}`, unionSchema, unionSchema, 0)
	if err == nil {
		t.Fatal("expected union type mismatch")
	}
	fault := outputSchemaFault("pi_schema_failed", err)
	if fault.OutputSchemaLocation() != "note" || fault.OutputSchemaReason() != SchemaReasonTypeMismatch || fault.OutputSchemaExpected() != "" {
		t.Fatalf("union type mismatch fault = %+v", fault)
	}
}
