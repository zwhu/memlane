package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

func TestDynamicHookBindingGatewayDiagnostics(t *testing.T) {
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	storeA := filepath.Join(base, "store-a")
	storeB := filepath.Join(base, "store-b")
	for _, dir := range []string{
		filepath.Join(home, ".codex"),
		stateDir,
		filepath.Join(storeA, "agent-keys"),
		filepath.Join(storeB, "agent-keys"),
		filepath.Join(base, "bin"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	fakeCodex := filepath.Join(base, "bin", "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\necho codex 0.173.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	stableBin := filepath.Join(base, "bin", "Memlane")
	if err := os.WriteFile(stableBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyDevBin := filepath.Join(storeA, "cache", "dev-bin", "Memlane.app", "Contents", "MacOS", "Memlane")
	if err := os.MkdirAll(filepath.Dir(legacyDevBin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyDevBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	keyA := filepath.Join(storeA, "agent-keys", "codex-a.token")
	keyB := filepath.Join(storeB, "agent-keys", "codex-b.token")
	if err := os.WriteFile(keyA, []byte("tok-a-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyB, []byte("tok-b-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	profileDir := filepath.Join(home, ".codex")
	const gatewayA = "http://127.0.0.1:18791"
	const gatewayB = "http://127.0.0.1:18792"
	const mgmtToken = "binding-diag-mgmt-token-24bytes-minimum"

	store, err := domain.OpenStore(filepath.Join(storeA, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAgent(ctx, domain.Agent{
		ID:          "codex-a",
		Name:        "Codex",
		Kind:        agents.HostCodex,
		KeyFile:     keyA,
		HostProfile: profileDir,
	}); err != nil {
		t.Fatal(err)
	}

	envMap := map[string]string{
		"PATH":              filepath.Join(base, "bin"),
		"MEMLANE_STATE_DIR": stateDir,
	}
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          &fakeEngine{},
		ManagementToken: mgmtToken,
		GatewayURL:      gatewayA,
		HookBinaryPath:  stableBin,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(k string) string { return envMap[k] },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	fetchCodex := func(t *testing.T) connectionView {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/connections", nil)
		req.Header.Set("Authorization", "Bearer "+mgmtToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/connections status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Connections []connectionView `json:"connections"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, c := range resp.Connections {
			if c.Kind == agents.HostCodex {
				return c
			}
		}
		t.Fatalf("codex connection not found in %+v", resp.Connections)
		return connectionView{}
	}

	bindingPath, err := hooks.ResolveBindingFilePath(home, func(k string) string { return envMap[k] })
	if err != nil {
		t.Fatal(err)
	}

	// 1. V2 dynamic hook + matching hook-binding.json => healthy/waiting_session, no repair, no mismatch.
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		HomeDir:    home,
		BinaryPath: stableBin,
		GatewayURL: gatewayA,
		KeyFile:    keyA,
		Apply:      true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.UpsertHookBinding(bindingPath, storeA, gatewayA, hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    "codex-a",
		KeyFile:    keyA,
		GatewayURL: gatewayA,
		BinaryPath: stableBin,
	}); err != nil {
		t.Fatal(err)
	}
	row := fetchCodex(t)
	if row.NeedsHookRepair {
		t.Fatalf("V2 matching binding should not need hook repair: %+v", row)
	}
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		t.Fatalf("V2 matching binding should not report mismatch: %+v", row.Capture)
	}

	// 2. V2 dynamic hook switched to store B => needs_hook_repair + hook_binding_mismatch (anti false-green).
	if _, err := hooks.UpsertHookBinding(bindingPath, storeB, gatewayB, hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    "codex-b",
		KeyFile:    keyB,
		GatewayURL: gatewayB,
		BinaryPath: stableBin,
	}); err != nil {
		t.Fatal(err)
	}
	row = fetchCodex(t)
	if !row.NeedsHookRepair || row.Capture == nil || row.Capture.State != "needs_hook_repair" || row.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("V2 switched store should report needs_hook_repair/hook_binding_mismatch, got %+v capture=%+v", row, row.Capture)
	}

	// 3. V2 dynamic hook with missing hook-binding.json => needs_hook_repair + hook_binding_mismatch.
	if err := os.Remove(bindingPath); err != nil {
		t.Fatal(err)
	}
	row = fetchCodex(t)
	if !row.NeedsHookRepair || row.Capture == nil || row.Capture.State != "needs_hook_repair" || row.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("V2 missing binding should report needs_hook_repair/hook_binding_mismatch, got %+v capture=%+v", row, row.Capture)
	}

	// 4. V2 dynamic hook pointing to legacy cache/dev-bin with matching binding => NeedsHookRepair=true, NOT mismatch.
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		HomeDir:    home,
		BinaryPath: legacyDevBin,
		GatewayURL: gatewayA,
		KeyFile:    keyA,
		Apply:      true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.UpsertHookBinding(bindingPath, storeA, gatewayA, hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    "codex-a",
		KeyFile:    keyA,
		GatewayURL: gatewayA,
		BinaryPath: legacyDevBin,
	}); err != nil {
		t.Fatal(err)
	}
	row = fetchCodex(t)
	if !row.NeedsHookRepair {
		t.Fatalf("V2 legacy cache/dev-bin should set NeedsHookRepair=true: %+v", row)
	}
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		t.Fatalf("V2 legacy cache/dev-bin with matching binding should not be hook_binding_mismatch: %+v", row.Capture)
	}

	// 5. V1 static hook matching current store => NeedsHookRepair=true, NOT mismatch.
	v1Match := map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":             "command",
							"command":          "'" + stableBin + "' hook codex SessionStart --gateway-url '" + gatewayA + "' --key-file '" + keyA + "'",
							"_memlane_managed": "memlane-hook",
						},
					},
				},
			},
		},
	}
	rawV1Match, err := json.Marshal(v1Match)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "hooks.json"), rawV1Match, 0o600); err != nil {
		t.Fatal(err)
	}
	row = fetchCodex(t)
	if !row.NeedsHookRepair {
		t.Fatalf("V1 matching static hook should set NeedsHookRepair=true for V2 upgrade: %+v", row)
	}
	if row.Capture != nil && row.Capture.Reason == "hook_binding_mismatch" {
		t.Fatalf("V1 matching static hook should NOT be hook_binding_mismatch: %+v", row.Capture)
	}

	// 6. V1 static hook mismatched => NeedsHookRepair=true + hook_binding_mismatch.
	v1Mismatch := map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":             "command",
							"command":          "'" + stableBin + "' hook codex SessionStart --gateway-url '" + gatewayB + "' --key-file '" + keyB + "'",
							"_memlane_managed": "memlane-hook",
						},
					},
				},
			},
		},
	}
	rawV1Mismatch, err := json.Marshal(v1Mismatch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "hooks.json"), rawV1Mismatch, 0o600); err != nil {
		t.Fatal(err)
	}
	row = fetchCodex(t)
	if !row.NeedsHookRepair || row.Capture == nil || row.Capture.State != "needs_hook_repair" || row.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("V1 mismatched static hook should report hook_binding_mismatch, got %+v capture=%+v", row, row.Capture)
	}
}
