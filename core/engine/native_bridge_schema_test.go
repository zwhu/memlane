package engine_test

import (
	"encoding/json"
	"testing"

	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestSessionShortIndexBridgeSchemaValidation(t *testing.T) {
	const raw = `{"lessons":[
		{"title":"Keep","statement":"Keep this","why_learned":"why","lesson_type":"convention","state_key":"","source_indices":[1,-2,99],
		 "source_phrases":[{"source_index":0,"role":"user","phrase":"zero"},{"source_index":-1,"role":"user","phrase":"negative"},{"source_index":99,"role":"user","phrase":"unclaimed"},{"source_index":1,"role":"user","phrase":"SQLite WAL."}],"search_terms":["WAL 检查点"]}
	]}`
	var schema map[string]any
	if err := json.Unmarshal(native.CodingDistillSchema, &schema); err != nil {
		t.Fatalf("unmarshal CodingDistillSchema: %v", err)
	}
	transport, err := bridge.StrictifySchema(schema)
	if err != nil {
		t.Fatalf("bridge.StrictifySchema: %v", err)
	}
	validated, err := bridge.ValidateOutput(raw, schema, transport, 0)
	if err != nil {
		t.Fatalf("bridge.ValidateOutput should accept out-of-range source_index for downstream tolerant validation: %v", err)
	}
	if validated == "" {
		t.Fatal("bridge.ValidateOutput returned empty payload")
	}

	const missingWhy = `{"lessons":[{"title":"Keep","statement":"Keep this","lesson_type":"convention","source_indices":[1]}]}`
	if _, err := bridge.ValidateOutput(missingWhy, schema, transport, 0); err == nil {
		t.Fatal("bridge.ValidateOutput should reject lesson omitting required why_learned")
	}
}
