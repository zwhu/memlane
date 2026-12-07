package native

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

type paritySchemaNode struct {
	Type                 string                      `json:"type"`
	Properties           map[string]paritySchemaNode `json:"properties"`
	Items                *paritySchemaNode           `json:"items"`
	Required             []string                    `json:"required"`
	Enum                 []string                    `json:"enum"`
	AdditionalProperties *bool                       `json:"additionalProperties"`
}

func collectStructJSONFields(t reflect.Type) map[string]reflect.Type {
	out := make(map[string]reflect.Type)
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() && !f.Anonymous {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				for k, v := range collectStructJSONFields(ft) {
					out[k] = v
				}
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

func assertReflectTypeMatchesSchema(t *testing.T, schemaName, templatePath string, node paritySchemaNode, goType reflect.Type, allowStructOnly map[string]bool, usedAllowlist map[string]bool) {
	t.Helper()
	if goType.Kind() == reflect.Pointer {
		goType = goType.Elem()
	}
	switch node.Type {
	case "object":
		if goType.Kind() != reflect.Struct {
			t.Errorf("%s %s: schema type object, Go type %s", schemaName, templatePath, goType)
			return
		}
		if node.AdditionalProperties == nil || *node.AdditionalProperties {
			t.Errorf("%s %s: object schema must declare additionalProperties=false", schemaName, templatePath)
		}
		for _, req := range node.Required {
			if _, ok := node.Properties[req]; !ok {
				t.Errorf("%s %s: required property %q missing from properties", schemaName, templatePath, req)
			}
		}
		goFields := collectStructJSONFields(goType)
		for _, prop := range slices.Sorted(maps.Keys(node.Properties)) {
			childPath := prop
			if templatePath != "" {
				childPath = templatePath + "." + prop
			}
			ft, ok := goFields[prop]
			if !ok {
				t.Errorf("%s %s: schema property missing on Go struct %s", schemaName, childPath, goType.Name())
				continue
			}
			assertReflectTypeMatchesSchema(t, schemaName, childPath, node.Properties[prop], ft, allowStructOnly, usedAllowlist)
		}
		for _, fieldName := range slices.Sorted(maps.Keys(goFields)) {
			if _, ok := node.Properties[fieldName]; ok {
				continue
			}
			childPath := fieldName
			if templatePath != "" {
				childPath = templatePath + "." + fieldName
			}
			if allowStructOnly[childPath] {
				usedAllowlist[childPath] = true
				continue
			}
			t.Errorf("%s %s: Go struct field on %s not declared in schema (and not allowlisted)", schemaName, childPath, goType.Name())
		}
	case "array":
		if goType.Kind() != reflect.Slice {
			t.Errorf("%s %s: schema type array, Go type %s", schemaName, templatePath, goType)
			return
		}
		if node.Items == nil {
			t.Errorf("%s %s: array schema missing items", schemaName, templatePath)
			return
		}
		assertReflectTypeMatchesSchema(t, schemaName, templatePath+"[]", *node.Items, goType.Elem(), allowStructOnly, usedAllowlist)
	case "string":
		if goType.Kind() != reflect.String {
			t.Errorf("%s %s: schema type string, Go type %s", schemaName, templatePath, goType)
		}
	case "integer":
		switch goType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		default:
			t.Errorf("%s %s: schema type integer, Go type %s", schemaName, templatePath, goType)
		}
	case "number":
		switch goType.Kind() {
		case reflect.Float32, reflect.Float64:
		default:
			t.Errorf("%s %s: schema type number, Go type %s", schemaName, templatePath, goType)
		}
	case "boolean":
		if goType.Kind() != reflect.Bool {
			t.Errorf("%s %s: schema type boolean, Go type %s", schemaName, templatePath, goType)
		}
	default:
		t.Errorf("%s %s: unsupported schema type %q", schemaName, templatePath, node.Type)
	}
}

func walkSchemaPaths(node paritySchemaNode, path string, visit func(path string, node paritySchemaNode)) {
	if path != "" {
		visit(path, node)
	}
	if node.Type == "object" {
		for _, prop := range slices.Sorted(maps.Keys(node.Properties)) {
			childPath := prop
			if path != "" {
				childPath = path + "." + prop
			}
			walkSchemaPaths(node.Properties[prop], childPath, visit)
		}
	}
	if node.Type == "array" && node.Items != nil {
		walkSchemaPaths(*node.Items, fmt.Sprintf("%s[0]", path), visit)
	}
}

func TestNativeSchemasStructAndDiagnosticsParity(t *testing.T) {
	// Legacy decode-only fields kept for backward compatibility with older inputs,
	// plus documented split-schema / document-graph omissions.
	sessionLegacyAllow := map[string]bool{
		"lessons[].source_entry_ids":        true,
		"lessons[].source_phrases[].entry_id": true,
	}
	distillOnlyAllow := map[string]bool{
		"lessons[].source_entry_ids":        true,
		"lessons[].source_phrases[].entry_id": true,
		"entities":                          true,
		"edges":                             true,
	}
	documentGraphAllow := map[string]bool{
		"edges[].lesson_index": true,
	}

	schemas := []struct {
		name      string
		raw       json.RawMessage
		goType    reflect.Type
		allowlist map[string]bool
	}{
		{
			name:      "CodingDistillAndGraphSchema",
			raw:       CodingDistillAndGraphSchema,
			goType:    reflect.TypeFor[distillOutput](),
			allowlist: sessionLegacyAllow,
		},
		{
			name:      "CodingDistillOnlySchema",
			raw:       CodingDistillOnlySchema,
			goType:    reflect.TypeFor[distillOutput](),
			allowlist: distillOnlyAllow,
		},
		{
			name:   "sessionGraphSchema",
			raw:    sessionGraphSchema,
			goType: reflect.TypeFor[graphOutput](),
		},
		{
			name:      "GraphExtractionSchema",
			raw:       GraphExtractionSchema,
			goType:    reflect.TypeFor[graphOutput](),
			allowlist: documentGraphAllow,
		},
		{
			name:   "LessonAdjudicationSchema",
			raw:    LessonAdjudicationSchema,
			goType: reflect.TypeFor[adjudicationOutput](),
		},
	}

	for _, tc := range schemas {
		t.Run(tc.name, func(t *testing.T) {
			var root paritySchemaNode
			if err := json.Unmarshal(tc.raw, &root); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.name, err)
			}
			usedAllow := make(map[string]bool)
			assertReflectTypeMatchesSchema(t, tc.name, "", root, tc.goType, tc.allowlist, usedAllow)
			for _, allowed := range slices.Sorted(maps.Keys(tc.allowlist)) {
				if !usedAllow[allowed] {
					t.Errorf("%s: stale struct-only allowlist entry %q", tc.name, allowed)
				}
			}

			pathCount := 0
			walkSchemaPaths(root, "", func(path string, node paritySchemaNode) {
				pathCount++
				if !sessionOutputPosition.MatchString(path) {
					t.Errorf("%s: sessionOutputPosition rejected schema path %q", tc.name, path)
				}
				if !engine.ValidExtractionDiagnosticField(path) {
					t.Errorf("%s: engine.ValidExtractionDiagnosticField rejected schema path %q", tc.name, path)
				}
				if !engine.ValidOutputSchemaLocation(path) {
					t.Errorf("%s: bridge.ValidOutputSchemaLocation rejected schema path %q", tc.name, path)
				}
				gotType, gotEnum := lookupSchemaNode(tc.raw, path)
				if gotType != node.Type || !slices.Equal(gotEnum, node.Enum) {
					t.Errorf("%s: lookupSchemaNode(%q) = (%q, %v), want (%q, %v)", tc.name, path, gotType, gotEnum, node.Type, node.Enum)
				}
			})
			if pathCount == 0 {
				t.Fatalf("%s: walked 0 paths", tc.name)
			}
		})
	}
}

func TestNativeSchemaEnumParityAndStrictPreservation(t *testing.T) {
	wantLessonTypes := []string{"pitfall", "state", "convention", "location", "change", "constraint", "other"}
	wantRoles := []string{"user", "assistant", "tool"}
	wantActions := []string{"keep", "drop_duplicate", "supersede"}

	for _, schema := range []json.RawMessage{
		CodingDistillAndGraphSchema,
		strictSessionSchema(CodingDistillAndGraphSchema),
		CodingDistillOnlySchema,
		strictSessionSchema(CodingDistillOnlySchema),
	} {
		typ, enum := lookupSchemaNode(schema, "lessons[0].lesson_type")
		if typ != "string" || !slices.Equal(enum, wantLessonTypes) {
			t.Fatalf("lesson_type schema = (%q, %v), want (string, %v)", typ, enum, wantLessonTypes)
		}
		roleType, roleEnum := lookupSchemaNode(schema, "lessons[0].source_phrases[0].role")
		if roleType != "string" || !slices.Equal(roleEnum, wantRoles) {
			t.Fatalf("source_phrases.role schema = (%q, %v), want (string, %v)", roleType, roleEnum, wantRoles)
		}
	}

	for _, lt := range wantLessonTypes {
		lesson := lessonOutput{Type: lt, StateKey: "k"}
		if code, _ := lesson.normalizeType(); code != "" {
			t.Errorf("normalizeType rejected schema enum lesson_type %q with %q", lt, code)
		}
	}
	if code, _ := (&lessonOutput{Type: "architecture_rule"}).normalizeType(); code != "lesson_type_invalid" {
		t.Errorf("normalizeType accepted non-enum lesson_type: %q", code)
	}

	for _, schema := range []json.RawMessage{
		LessonAdjudicationSchema,
		strictSessionSchema(LessonAdjudicationSchema),
	} {
		typ, enum := lookupSchemaNode(schema, "decisions[0].action")
		if typ != "string" || !slices.Equal(enum, wantActions) {
			t.Fatalf("decisions.action schema = (%q, %v), want (string, %v)", typ, enum, wantActions)
		}
	}
}
