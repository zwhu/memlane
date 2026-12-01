package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestNativeCapabilitiesAndErrorHelpers(t *testing.T) {
	raw := `{
		"api_versions": ["v2", "v1"],
		"reading_contract": "catalog-cursor-v1",
		"capabilities": {
			"tool_graph": false,
			"language_egress": false,
			"model_handoff": true,
			"hybrid_recall": true,
			"session_context": true,
			"code_search": false,
			"file_sync": true,
			"search_modes": ["chunks", "hybrid", "graph"]
		},
		"features": {"file_sync": true}
	}`
	var resp CapabilitiesResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if resp.Capabilities.ToolGraph || resp.Capabilities.CodeSearch || !resp.Capabilities.FileSync || !resp.Capabilities.HybridRecall || !resp.Capabilities.SessionContext {
		t.Fatalf("unexpected capabilities: %+v", resp.Capabilities)
	}
	if len(resp.Capabilities.SearchModes) != 3 {
		t.Fatalf("unexpected search_modes: %+v", resp.Capabilities.SearchModes)
	}

	var health EngineHealth
	if err := json.Unmarshal([]byte(`{"ok":true,"engine":"native","mode":"ready","vector_mode":"fts_fallback"}`), &health); err != nil {
		t.Fatalf("unmarshal engine health: %v", err)
	}
	if health.VectorMode != "fts_fallback" {
		t.Fatalf("unexpected vector_mode: %q", health.VectorMode)
	}

	err501 := &APIError{Status: http.StatusNotImplemented, Code: "unsupported_capability", Message: "not supported", Endpoint: "/api/projects/p/code-index"}
	if !err501.IsUnsupportedCapability() || !IsUnsupportedCapability(fmt.Errorf("wrap: %w", err501)) {
		t.Fatalf("expected IsUnsupportedCapability=true")
	}
	err503 := &APIError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: "down", Endpoint: "/api/projects/p/code-index"}
	if err503.IsUnsupportedCapability() || IsUnsupportedCapability(err503) {
		t.Fatalf("expected IsUnsupportedCapability=false for 503")
	}
}
