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
		requiref(t, !(caps.ToolGraphSupported()), "expected ToolGraphSupported=false")
		requiref(t, !(caps.CodeSearchSupported()), "expected CodeSearchSupported=false")
		requiref(t, !(caps.Capabilities == nil || !caps.Capabilities.FileSync || !caps.Capabilities.HybridRecall || len(caps.Capabilities.SearchModes) != 3), "unexpected capabilities: %+v", caps.Capabilities)
	})

	t.Run("engine_not_ready_zero_capabilities_does_not_latch_false", func(t *testing.T) {
		var caps ControlCapabilities
		if err := json.Unmarshal([]byte(`{"reading_contract":"catalog-cursor-v1","engine_ready":false,"capabilities":{}}`), &caps); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		requiref(t, !(!caps.ToolGraphSupported() || !caps.CodeSearchSupported()), "expected engine_ready=false to default supported=true")
	})
}

func TestConfirmedCapabilitiesOverrideStaleUnsupportedLatch(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "management.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("0123456789abcdef0123456789abcdef"), 0o600))
	controlURL := "http://127.0.0.1:19991"
	t.Cleanup(func() { InvalidateControlCapabilitiesCache(controlURL) })

	ctrl := &Controller{config: Config{ProjectControl: &ProjectControlConfig{URL: controlURL, ManagementTokenFile: tokenFile}}}
	ctrl.toolGraph.Unsupported = true

	client, ok := ctrl.accessClient()
	require(t, ok, "expected accessClient")
	cacheKey, _, err := client.capabilityCacheKey()
	requireNoErr(t, err)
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

	requiref(t, ctrl.toolGraphSupported(), "expected confirmed tool_graph=true to override stale Unsupported latch")
	requiref(t, !(ctrl.toolGraph.Unsupported), "expected stale Unsupported latch to be cleared")
}

func TestProjectToolGraphSettingsRendersUnsupportedNotice(t *testing.T) {
	ctrl := &Controller{fallbackTokens: kitui.LightTokens()}
	ctrl.toolGraph.Unsupported = true
	tester := ui.NewTester(func(c *ui.Context) {
		ctrl.projectToolGraphSettings(c, AccessProject{ID: "p1", Name: "Demo"})
	}, 800, 600)
	requiref(t, tester.HasText(toolGraphUnsupportedNotice), "expected unsupported notice %q to be rendered", toolGraphUnsupportedNotice)
	requiref(t, !(tester.HasText("预览建图范围")), "expected manual preview button to be hidden when unsupported")
	requiref(t, tester.HasText("工具消息参与会话提炼"), "expected session distillation toggle to remain visible")
}

func TestToolGraphPreviewSupportedSemantics(t *testing.T) {
	var unsupported ToolGraphPreview
	if err := json.Unmarshal([]byte(`{"supported":false,"session_count":0,"tool_steps":0,"review_token":""}`), &unsupported); err != nil {
		t.Fatalf("unmarshal unsupported: %v", err)
	}
	requiref(t, !(unsupported.IsSupported()), "expected IsSupported=false")

	var legacy ToolGraphPreview
	if err := json.Unmarshal([]byte(`{"session_count":2,"tool_steps":5,"review_token":"tok"}`), &legacy); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	requiref(t, legacy.IsSupported(), "expected legacy preview without supported field to default true")

	err501 := &ControlResponseError{Status: http.StatusNotImplemented, Code: "unsupported_capability", Message: "unsupported"}
	requiref(t, IsUnsupportedCapabilityError(err501), "expected IsUnsupportedCapabilityError=true for 501 unsupported_capability")
	err503 := &ControlResponseError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: "down"}
	requiref(t, !(IsUnsupportedCapabilityError(err503)), "expected IsUnsupportedCapabilityError=false for 503")
}

func TestSupportedToolGraphShowsPreviewAndStartActions(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "management.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("0123456789abcdef0123456789abcdef"), 0o600))
	const controlURL = "http://127.0.0.1:19992"
	t.Cleanup(func() { InvalidateControlCapabilitiesCache(controlURL) })
	ctrl := &Controller{
		config:         Config{ProjectControl: &ProjectControlConfig{URL: controlURL, ManagementTokenFile: tokenFile}},
		fallbackTokens: kitui.LightTokens(),
	}
	client, ok := ctrl.accessClient()
	require(t, ok, "expected project control client")
	cacheKey, _, err := client.capabilityCacheKey()
	requireNoErr(t, err)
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
	require(t, !(!settings.HasText("预览建图范围") || settings.HasText(toolGraphUnsupportedNotice)), "supported project settings did not show the tool graph preview action")
	ctrl.SetToolGraphDialogForTest("p1", 1, 2)
	ctrl.toolGraph.Preview.Supported = &yes
	dialog := ui.NewTester(ctrl.toolGraphDialog, 800, 600)
	require(t, !(!dialog.HasText("开始建图") || dialog.HasText(toolGraphUnsupportedNotice)), "supported preview did not show the start action")
}
