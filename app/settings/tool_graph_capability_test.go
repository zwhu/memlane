package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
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

	t.Run("engine_not_ready_zero_capabilities_does_not_latch_false", func(t *testing.T) {
		var caps ControlCapabilities
		if err := json.Unmarshal([]byte(`{"reading_contract":"catalog-cursor-v1","engine_ready":false,"capabilities":{}}`), &caps); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !caps.ToolGraphSupported() || !caps.CodeSearchSupported() {
			t.Fatalf("expected engine_ready=false to default supported=true")
		}
	})
}

func TestConfirmedCapabilitiesOverrideStaleUnsupportedLatch(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "management.token")
	if err := os.WriteFile(tokenFile, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	controlURL := "http://127.0.0.1:19991"
	t.Cleanup(func() { InvalidateControlCapabilitiesCache(controlURL) })

	ctrl := &Controller{config: Config{ProjectControl: &ProjectControlConfig{URL: controlURL, ManagementTokenFile: tokenFile}}}
	ctrl.toolGraph.Unsupported = true

	client, ok := ctrl.accessClient()
	if !ok {
		t.Fatal("expected accessClient")
	}
	cacheKey, _, err := client.capabilityCacheKey()
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	controlCapabilitiesCache.mu.Lock()
	controlCapabilitiesCache.entries[cacheKey] = cachedCapabilitiesEntry{
		supported: true,
		expiresAt: time.Now().Add(time.Minute),
		caps: ControlCapabilities{
			EngineReady:  true,
			Capabilities: &ControlEngineCapabilities{ToolGraph: &yes, CodeSearch: &yes},
		},
	}
	controlCapabilitiesCache.mu.Unlock()

	if !ctrl.toolGraphSupported() {
		t.Fatalf("expected confirmed tool_graph=true to override stale Unsupported latch")
	}
	if ctrl.toolGraph.Unsupported {
		t.Fatalf("expected stale Unsupported latch to be cleared")
	}
}

func TestProjectToolGraphSettingsRendersUnsupportedNotice(t *testing.T) {
	ctrl := &Controller{fallbackTokens: kitui.LightTokens()}
	ctrl.toolGraph.Unsupported = true
	tester := ui.NewTester(func(c *ui.Context) {
		ctrl.projectToolGraphSettings(c, AccessProject{ID: "p1", Name: "Demo"})
	}, 800, 600)
	if !tester.HasText(toolGraphUnsupportedNotice) {
		t.Fatalf("expected unsupported notice %q to be rendered", toolGraphUnsupportedNotice)
	}
	if tester.HasText("预览建图范围") {
		t.Fatalf("expected manual preview button to be hidden when unsupported")
	}
	if !tester.HasText("工具消息参与会话提炼") {
		t.Fatalf("expected session distillation toggle to remain visible")
	}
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

func TestSupportedToolGraphShowsPreviewAndStartActions(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(tokenFile, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	const controlURL = "http://127.0.0.1:19992"
	t.Cleanup(func() { InvalidateControlCapabilitiesCache(controlURL) })
	ctrl := &Controller{
		config:         Config{ProjectControl: &ProjectControlConfig{URL: controlURL, ManagementTokenFile: tokenFile}},
		fallbackTokens: kitui.LightTokens(),
	}
	client, ok := ctrl.accessClient()
	if !ok {
		t.Fatal("expected project control client")
	}
	cacheKey, _, err := client.capabilityCacheKey()
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	controlCapabilitiesCache.mu.Lock()
	controlCapabilitiesCache.entries[cacheKey] = cachedCapabilitiesEntry{
		supported: true,
		expiresAt: time.Now().Add(time.Minute),
		caps:      ControlCapabilities{EngineReady: true, Capabilities: &ControlEngineCapabilities{ToolGraph: &yes}},
	}
	controlCapabilitiesCache.mu.Unlock()

	settings := ui.NewTester(func(c *ui.Context) {
		ctrl.projectToolGraphSettings(c, AccessProject{ID: "p1", Name: "Demo"})
	}, 800, 600)
	if !settings.HasText("预览建图范围") || settings.HasText(toolGraphUnsupportedNotice) {
		t.Fatal("supported project settings did not show the tool graph preview action")
	}
	ctrl.SetToolGraphDialogForTest("p1", 1, 2)
	ctrl.toolGraph.Preview.Supported = &yes
	dialog := ui.NewTester(ctrl.toolGraphDialog, 800, 600)
	if !dialog.HasText("开始建图") || dialog.HasText(toolGraphUnsupportedNotice) {
		t.Fatal("supported preview did not show the start action")
	}
}
