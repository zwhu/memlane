package settings

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestControlCapabilitiesNativeParity(t *testing.T) {
	t.Run("native_capabilities_decoded", func(t *testing.T) {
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
			"engine_ready": true,
			"capabilities_epoch": 1,
			"features": {"file_sync": true, "catalog_cursor": true}
		}`
		var caps ControlCapabilities
		if err := json.Unmarshal([]byte(raw), &caps); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if caps.ToolGraphSupported() {
			t.Fatalf("expected ToolGraphSupported=false")
		}
		if caps.CodeSearchSupported() {
			t.Fatalf("expected CodeSearchSupported=false")
		}
		if caps.Capabilities == nil || !caps.Capabilities.FileSync || !caps.Capabilities.HybridRecall || len(caps.Capabilities.SearchModes) != 3 {
			t.Fatalf("unexpected capabilities: %+v", caps.Capabilities)
		}
	})

	t.Run("legacy_omitted_capabilities_defaults_supported", func(t *testing.T) {
		var caps ControlCapabilities
		if err := json.Unmarshal([]byte(`{"reading_contract":"catalog-cursor-v1","engine_ready":true}`), &caps); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !caps.ToolGraphSupported() || !caps.CodeSearchSupported() {
			t.Fatalf("expected legacy omitted capabilities to default true")
		}
	})
}

func TestToolGraphPreviewSupportedSemantics(t *testing.T) {
	var unsupported ToolGraphPreview
	if err := json.Unmarshal([]byte(`{"supported":false,"session_count":0,"tool_steps":0,"review_token":""}`), &unsupported); err != nil {
		t.Fatalf("unmarshal unsupported: %v", err)
	}
	if unsupported.IsSupported() {
		t.Fatalf("expected IsSupported=false")
	}

	var legacy ToolGraphPreview
	if err := json.Unmarshal([]byte(`{"session_count":2,"tool_steps":5,"review_token":"tok"}`), &legacy); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	if !legacy.IsSupported() {
		t.Fatalf("expected legacy preview without supported field to default true")
	}

	err501 := &ControlResponseError{Status: http.StatusNotImplemented, Code: "unsupported_capability", Message: "unsupported"}
	if !IsUnsupportedCapabilityError(err501) {
		t.Fatalf("expected IsUnsupportedCapabilityError=true for 501 unsupported_capability")
	}
	err503 := &ControlResponseError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: "down"}
	if IsUnsupportedCapabilityError(err503) {
		t.Fatalf("expected IsUnsupportedCapabilityError=false for 503")
	}
}
