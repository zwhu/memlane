package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

var errSchema = errors.New("JSON schema validation failed")

var namedSubschemas = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas"}
var singleSubschemas = []string{"items", "contains", "not", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "additionalProperties"}
var listSubschemas = []string{"anyOf", "allOf", "oneOf", "prefixItems"}
var schemaRefs = []string{"$ref", "$dynamicRef", "$recursiveRef"}
var lengthBounds = []string{"minLength", "maxLength", "minItems", "maxItems"}
var numericBounds = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}

func StrictifySchema(source map[string]any) (map[string]any, error) {
	root := normalizedSchema(source)
	if root == nil {
		return nil, fault("codex_schema_invalid", 400)
	}
	if err := strictNode(root, 0); err != nil {
		return nil, err
	}
	return root, nil
}

func strictNode(node map[string]any, depth int) error {
	invalid := fault("codex_schema_invalid", 400)
	unsupported := fault("codex_schema_unsupported", 400)
	if depth > 64 || !validKeywords(node) {
		return invalid
	}
	for _, key := range schemaRefs {
		if value, ok := node[key]; ok && !strings.HasPrefix(text(value), "#") {
			return unsupported
		}
	}
	delete(node, "default")
	if value, ok := node["oneOf"]; ok {
		if _, found := node["anyOf"]; found || object(node["discriminator"]) == nil {
			return unsupported
		}
		node["anyOf"] = value
		delete(node, "oneOf")
	}
	delete(node, "discriminator")
	props, hasProps := node["properties"]
	if node["type"] == "object" || hasProps {
		if !hasProps {
			if node["additionalProperties"] != false {
				return unsupported
			}
			props = map[string]any{}
			node["properties"] = props
		}
		properties := object(props)
		if properties == nil {
			return invalid
		}
		if value, ok := node["additionalProperties"]; ok && value != false {
			return unsupported
		}
		node["additionalProperties"] = false
		required := append([]any{}, array(node["required"])...)
		missing := maps.Clone(properties)
		for _, key := range required {
			name := text(key)
			if _, exists := missing[name]; !exists {
				return invalid
			}
			delete(missing, name)
		}
		for _, name := range slices.Sorted(maps.Keys(missing)) {
			required = append(required, name)
		}
		node["required"] = required
	}
	for _, key := range namedSubschemas {
		if raw, present := node[key]; present {
			children := object(raw)
			if children == nil {
				return invalid
			}
			for _, child := range children {
				if err := strictChild(child, depth+1); err != nil {
					return err
				}
			}
		}
	}
	for _, key := range singleSubschemas {
		if child, present := node[key]; present {
			if err := strictChild(child, depth+1); err != nil {
				return err
			}
		}
	}
	for _, key := range listSubschemas {
		if raw, present := node[key]; present {
			children := array(raw)
			if len(children) == 0 {
				return invalid
			}
			for _, child := range children {
				if err := strictChild(child, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func strictChild(raw any, depth int) error {
	switch child := raw.(type) {
	case bool:
		return nil
	case map[string]any:
		return strictNode(child, depth)
	default:
		return fault("codex_schema_invalid", 400)
	}
}

func validKeywords(node map[string]any) bool {
	if raw, ok := node["type"]; ok {
		if kind, scalar := raw.(string); scalar {
			if !validType(kind) {
				return false
			}
		} else if kinds := array(raw); len(kinds) == 0 || !uniqueStrings(kinds, validType) {
			return false
		}
	}
	if raw, ok := node["required"]; ok && !uniqueStrings(array(raw), nil) {
		return false
	}
	if raw, ok := node["enum"]; ok && len(array(raw)) == 0 {
		return false
	}
	if raw, ok := node["pattern"]; ok {
		pattern, isString := raw.(string)
		if _, err := regexp.Compile(pattern); !isString || err != nil {
			return false
		}
	}
	for _, key := range lengthBounds {
		if raw, ok := node[key]; ok {
			n := number(raw)
			if n == nil || !n.IsInt() || n.Sign() < 0 {
				return false
			}
		}
	}
	for _, key := range numericBounds {
		if raw, ok := node[key]; ok && number(raw) == nil {
			return false
		}
	}
	return true
}

func uniqueStrings(values []any, valid func(string) bool) bool {
	if values == nil {
		return false
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		s, ok := value.(string)
		if !ok || seen[s] || valid != nil && !valid(s) {
			return false
		}
		seen[s] = true
	}
	return true
}

func validType(s string) bool {
	return ValidOutputSchemaExpected(s)
}

func hasType(name string, value any) bool {
	switch name {
	case "null":
		return value == nil
	case "object":
		return object(value) != nil
	case "array":
		_, ok := value.([]any)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		return number(value) != nil
	case "integer":
		n := number(value)
		return n != nil && n.IsInt()
	default:
		return false
	}
}

type validator struct {
	root      map[string]any
	budget    int
	exhausted bool
}

func (v *validator) reference(ref string) any {
	if ref == "#" {
		return v.root
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	pointer, err := url.PathUnescape(ref[2:])
	if err != nil {
		return nil
	}
	var target any = v.root
	for _, key := range strings.Split(pointer, "/") {
		target = object(target)[strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")]
	}
	return target
}

func (v *validator) matches(schema, value any, depth int) bool {
	v.budget--
	if depth > 128 || v.budget < 0 {
		v.exhausted = true
		return false
	}
	if b, ok := schema.(bool); ok {
		return b
	}
	node := object(schema)
	if node == nil {
		return false
	}
	for _, name := range schemaRefs {
		if ref, ok := node[name]; ok && !v.matches(v.reference(text(ref)), value, depth+1) {
			return false
		}
	}
	if t, ok := node["type"]; ok && !matchesType(t, value) {
		return false
	}
	if raw, ok := node["const"]; ok && !equalJSON(raw, value) {
		return false
	}
	if raw, ok := node["enum"]; ok && !slices.ContainsFunc(array(raw), func(a any) bool { return equalJSON(a, value) }) {
		return false
	}
	for _, key := range []string{"anyOf", "allOf", "oneOf"} {
		if raw, ok := node[key]; ok {
			choices := array(raw)
			if len(choices) == 0 {
				return false
			}
			count := 0
			for _, child := range choices {
				if v.matches(child, value, depth+1) {
					count++
				}
			}
			if key == "anyOf" && count == 0 || key == "allOf" && count != len(choices) || key == "oneOf" && count != 1 {
				return false
			}
		}
	}
	if child, ok := node["not"]; ok && v.matches(child, value, depth+1) {
		return false
	}
	if child, ok := node["if"]; ok {
		key := "else"
		if v.matches(child, value, depth+1) {
			key = "then"
		}
		if branch, ok := node[key]; ok && !v.matches(branch, value, depth+1) {
			return false
		}
	}
	switch x := value.(type) {
	case map[string]any:
		return v.object(node, x, depth)
	case []any:
		return v.list(node, x, depth)
	case string:
		if !bounds(node, "minLength", "maxLength", utf8.RuneCountInString(x)) {
			return false
		}
		if raw, ok := node["pattern"]; ok {
			pattern, err := regexp.Compile(text(raw))
			return err == nil && pattern.MatchString(x)
		}
	}
	if n := number(value); n != nil {
		for _, key := range numericBounds {
			if raw, ok := node[key]; ok {
				bound := number(raw)
				if bound == nil {
					return false
				}
				cmp := n.Cmp(bound)
				if key == "minimum" && cmp < 0 || key == "maximum" && cmp > 0 || key == "exclusiveMinimum" && cmp <= 0 || key == "exclusiveMaximum" && cmp >= 0 {
					return false
				}
			}
		}
	}
	return true
}

func bounds(node map[string]any, minKey, maxKey string, length int) bool {
	n := number(length)
	for _, key := range []string{minKey, maxKey} {
		if raw, ok := node[key]; ok {
			b := number(raw)
			if b == nil || key == minKey && n.Cmp(b) < 0 || key == maxKey && n.Cmp(b) > 0 {
				return false
			}
		}
	}
	return true
}

func (v *validator) object(node, value map[string]any, depth int) bool {
	for _, key := range array(node["required"]) {
		if _, ok := value[text(key)]; !ok {
			return false
		}
	}
	props := object(node["properties"])
	for key, item := range value {
		found := false
		if schema, ok := props[key]; ok {
			found = true
			if !v.matches(schema, item, depth+1) {
				return false
			}
		}
		for pattern, schema := range object(node["patternProperties"]) {
			p, err := regexp.Compile(pattern)
			if err != nil {
				return false
			}
			if p.MatchString(key) {
				found = true
				if !v.matches(schema, item, depth+1) {
					return false
				}
			}
		}
		if schema, ok := node["additionalProperties"]; ok && !found && !v.matches(schema, item, depth+1) {
			return false
		}
		if schema, ok := node["propertyNames"]; ok && !v.matches(schema, key, depth+1) {
			return false
		}
	}
	for key, schema := range object(node["dependentSchemas"]) {
		if _, ok := value[key]; ok && !v.matches(schema, value, depth+1) {
			return false
		}
	}
	return true
}

func (v *validator) list(node map[string]any, value []any, depth int) bool {
	if !bounds(node, "minItems", "maxItems", len(value)) {
		return false
	}
	prefix := array(node["prefixItems"])
	for i, item := range value {
		if i < len(prefix) {
			if !v.matches(prefix[i], item, depth+1) {
				return false
			}
		} else if schema, ok := node["items"]; ok && !v.matches(schema, item, depth+1) {
			return false
		}
	}
	if schema, ok := node["contains"]; ok {
		return slices.ContainsFunc(value, func(item any) bool { return v.matches(schema, item, depth+1) })
	}
	return true
}

func normalizedSchema(schema map[string]any) map[string]any {
	raw, err := json.Marshal(schema)
	var root map[string]any
	if err != nil || decode(raw, &root) != nil {
		return nil
	}
	return root
}

func ValidateJSON(schema map[string]any, value any) error {
	v := validator{root: normalizedSchema(schema), budget: 100000}
	if !v.matches(v.root, value, 0) || v.exhausted {
		return errSchema
	}
	return nil
}

const (
	SchemaReasonInvalidJSON        = "invalid_json"
	SchemaReasonOutputTooLarge     = "output_too_large"
	SchemaReasonMissingRequired    = "missing_required"
	SchemaReasonAdditionalProperty = "additional_property"
	SchemaReasonTypeMismatch       = "type_mismatch"
	SchemaReasonSchemaMismatch     = "schema_mismatch"
)

// ValidOutputSchemaReason limits egress to fixed allowlisted schema failure reason codes.
func ValidOutputSchemaReason(reason string) bool {
	switch reason {
	case SchemaReasonInvalidJSON,
		SchemaReasonOutputTooLarge,
		SchemaReasonMissingRequired,
		SchemaReasonAdditionalProperty,
		SchemaReasonTypeMismatch,
		SchemaReasonSchemaMismatch:
		return true
	default:
		return false
	}
}

// ValidOutputSchemaExpected limits egress to the 7 JSON Schema primitive/container types.
func ValidOutputSchemaExpected(expected string) bool {
	switch expected {
	case "object", "array", "string", "integer", "number", "boolean", "null":
		return true
	default:
		return false
	}
}

func matchesType(t, value any) bool {
	switch types := t.(type) {
	case string:
		return hasType(types, value)
	case []any:
		return slices.ContainsFunc(types, func(item any) bool { return hasType(text(item), value) })
	default:
		return false
	}
}

func ValidateOutput(rawJSON string, originalSchema, transportSchema map[string]any, maxBytes int64) (string, error) {
	if maxBytes == 0 {
		maxBytes = MaxBodyBytes
	}
	if int64(len(rawJSON)) > maxBytes {
		return "", outputSchemaError{reason: SchemaReasonOutputTooLarge}
	}
	if !utf8.ValidString(rawJSON) {
		return "", outputSchemaError{reason: SchemaReasonInvalidJSON}
	}
	var value any
	if decode([]byte(rawJSON), &value) != nil {
		return "", outputSchemaError{reason: SchemaReasonInvalidJSON}
	}
	if originalSchema != nil {
		if ValidateJSON(originalSchema, value) != nil {
			return "", validatedOutputError(value, originalSchema)
		}
		return rawJSON, nil
	}
	if ValidateJSON(transportSchema, value) != nil {
		return "", validatedOutputError(value, transportSchema)
	}
	result, ok := object(value)["text"].(string)
	if !ok {
		return "", outputSchemaError{location: "text", reason: SchemaReasonTypeMismatch, expected: "string"}
	}
	return result, nil
}

type outputSchemaError struct {
	location string
	reason   string
	expected string
}

func (e outputSchemaError) Error() string { return errSchema.Error() }
func (e outputSchemaError) Unwrap() error { return errSchema }

// Report schema-declared field names, array indexes, allowlisted reason codes, and expected JSON types.
// Model values and undeclared object keys never become part of the location, reason, or expected type.
func validatedOutputError(value any, schema map[string]any) error {
	root := normalizedSchema(schema)
	if root == nil {
		return outputSchemaError{reason: SchemaReasonSchemaMismatch}
	}
	v := validator{root: root, budget: 100000}
	location, reason, expected := invalidOutputDetail(&v, root, value, "", 0)
	if !ValidOutputSchemaLocation(location) {
		location = ""
	}
	if !ValidOutputSchemaReason(reason) {
		reason = SchemaReasonSchemaMismatch
	}
	if !ValidOutputSchemaExpected(expected) {
		expected = ""
	}
	return outputSchemaError{location: location, reason: reason, expected: expected}
}

func schemaExpectedType(v *validator, rawSchema any, depth int) string {
	if depth > 8 {
		return ""
	}
	schema := object(rawSchema)
	if schema == nil {
		return ""
	}
	if t, ok := schema["type"].(string); ok && ValidOutputSchemaExpected(t) {
		return t
	}
	for _, name := range schemaRefs {
		if ref, ok := schema[name]; ok {
			if expected := schemaExpectedType(v, v.reference(text(ref)), depth+1); expected != "" {
				return expected
			}
		}
	}
	return ""
}

var schemaPropertyName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,47}$`)

func joinSchemaPath(path, key string) string {
	if !schemaPropertyName.MatchString(key) {
		return path
	}
	candidate := key
	if path != "" {
		candidate = path + "." + key
	}
	if !ValidOutputSchemaLocation(candidate) {
		return path
	}
	return candidate
}

func joinSchemaIndex(path string, index int) string {
	candidate := fmt.Sprintf("%s[%d]", path, index)
	if !ValidOutputSchemaLocation(candidate) {
		return path
	}
	return candidate
}

func invalidOutputDetail(v *validator, rawSchema, value any, path string, depth int) (string, string, string) {
	if depth > 8 || len(path) > 120 || v.exhausted {
		return path, SchemaReasonSchemaMismatch, ""
	}
	schema := object(rawSchema)
	if schema == nil {
		return path, SchemaReasonSchemaMismatch, ""
	}
	for _, name := range schemaRefs {
		if ref, ok := schema[name]; ok {
			target := v.reference(text(ref))
			if !v.matches(target, value, depth+1) {
				return invalidOutputDetail(v, target, value, path, depth+1)
			}
		}
	}
	if t, ok := schema["type"]; ok && !matchesType(t, value) {
		return path, SchemaReasonTypeMismatch, schemaExpectedType(v, schema, 0)
	}
	if fields := object(value); fields != nil {
		properties := object(schema["properties"])
		var missing []string
		for _, rawKey := range array(schema["required"]) {
			key := text(rawKey)
			if _, present := fields[key]; !present {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			return joinSchemaPath(path, missing[0]), SchemaReasonMissingRequired, schemaExpectedType(v, properties[missing[0]], 0)
		}
		for _, key := range slices.Sorted(maps.Keys(properties)) {
			child, present := fields[key]
			if !present {
				continue
			}
			shape := properties[key]
			if !v.matches(shape, child, depth+1) {
				return invalidOutputDetail(v, shape, child, joinSchemaPath(path, key), depth+1)
			}
		}
		patternProps := object(schema["patternProperties"])
		addlSchema, hasAddl := schema["additionalProperties"]
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			_, found := properties[key]
			item := fields[key]
			for _, pattern := range slices.Sorted(maps.Keys(patternProps)) {
				p, err := regexp.Compile(pattern)
				if err != nil {
					return path, SchemaReasonSchemaMismatch, schemaExpectedType(v, schema, 0)
				}
				if p.MatchString(key) {
					found = true
					if !v.matches(patternProps[pattern], item, depth+1) {
						return invalidOutputDetail(v, patternProps[pattern], item, path, depth+1)
					}
				}
			}
			if hasAddl && !found && !v.matches(addlSchema, item, depth+1) {
				return path, SchemaReasonAdditionalProperty, ""
			}
		}
	}
	if items := array(value); items != nil {
		prefix := array(schema["prefixItems"])
		itemShape, hasItems := schema["items"]
		for i, child := range items {
			var shape any
			if i < len(prefix) {
				shape = prefix[i]
			} else if hasItems {
				shape = itemShape
			} else {
				continue
			}
			if !v.matches(shape, child, depth+1) {
				return invalidOutputDetail(v, shape, child, joinSchemaIndex(path, i), depth+1)
			}
		}
	}
	return path, SchemaReasonSchemaMismatch, schemaExpectedType(v, schema, 0)
}

func outputSchemaFault(code string, err error) *BridgeError {
	out := terminalFault(code)
	var located outputSchemaError
	if errors.As(err, &located) {
		if ValidOutputSchemaLocation(located.location) {
			out.SchemaLocation = located.location
		}
		if ValidOutputSchemaReason(located.reason) {
			out.SchemaReason = located.reason
		}
		if ValidOutputSchemaExpected(located.expected) {
			out.SchemaExpected = located.expected
		}
	}
	return out
}

var outputSchemaLocation = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]{0,47})?(\[[0-9]{1,7}\])*(\.[a-zA-Z_][a-zA-Z0-9_]{0,47}(\[[0-9]{1,7}\])*)*$`)

// ValidOutputSchemaLocation limits egress to schema field names and array indexes.
func ValidOutputSchemaLocation(location string) bool {
	return len(location) > 0 && len(location) <= 120 && outputSchemaLocation.MatchString(location)
}
