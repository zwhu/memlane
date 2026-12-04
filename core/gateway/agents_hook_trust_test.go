package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

func writeFakeHookTrustCLI(t *testing.T, path, respFile, counterFile string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	counterLine := ""
	if counterFile != "" {
		counterLine = fmt.Sprintf("echo 1 >> %q\n", counterFile)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "app-server" ]; then exit 0; fi
%swhile IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, counterLine, respFile)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeHooksListJSON(t *testing.T, path, hooksPath, hostKind string, specs []struct {
	event       string
	trustStatus string
	enabled     bool
}) {
	t.Helper()
	items := make([]map[string]any, 0, len(specs))
	for _, sp := range specs {
		items = append(items, map[string]any{
			"key":         hooksPath + ":" + sp.event + ":0:0",
			"eventName":   sp.event,
			"command":     fmt.Sprintf("'/bin/memlane' hook %s %s", hostKind, sp.event),
			"sourcePath":  hooksPath,
			"enabled":     sp.enabled,
			"trustStatus": sp.trustStatus,
		})
	}
	raw, err := json.Marshal(map[string]any{
		"id":     2,
		"result": map[string]any{"data": []any{map[string]any{"hooks": items}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionsNeedsHookTrustOverridesHistoricalReceiptAndCaches(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")

	codexProfile := filepath.Join(home, ".codex")
	codexHooks := filepath.Join(codexProfile, "hooks.json")
	codexTOML := filepath.Join(codexProfile, "config.toml")
	traexProfile := filepath.Join(home, ".trae")
	traexHooks := filepath.Join(traexProfile, "cli", "hooks.json")
	for kind, profile := range map[string]string{agents.HostCodex: codexProfile, agents.HostTraeX: traexProfile} {
		if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
			Host: kind, ProfileDir: profile, BinaryPath: "/bin/memlane",
			GatewayURL: "http://127.0.0.1:18174", KeyFile: "/tmp/k", Apply: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(codexTOML, []byte("model = \"gpt-5.4\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	codexRespFile := filepath.Join(home, "codex_hooks_list.json")
	codexCountFile := filepath.Join(home, "codex_calls.log")
	writeHooksListJSON(t, codexRespFile, codexHooks, agents.HostCodex, []struct {
		event, trustStatus string
		enabled            bool
	}{
		{"SessionStart", "untrusted", true},
		{"UserPromptSubmit", "untrusted", true},
		{"PostToolUse", "untrusted", true},
		{"PostToolUseFailure", "modified", true},
		{"Stop", "modified", true},
		{"PreCompact", "modified", true},
		{"SessionEnd", "trusted", true},
	})
	codexBin := writeFakeHookTrustCLI(t, filepath.Join(binDir, "codex"), codexRespFile, codexCountFile)

	traexRespFile := filepath.Join(home, "traex_hooks_list.json")
	writeHooksListJSON(t, traexRespFile, traexHooks, agents.HostTraeX, []struct {
		event, trustStatus string
		enabled            bool
	}{
		{"SessionStart", "untrusted", true},
		{"UserPromptSubmit", "untrusted", true},
		{"PostToolUse", "untrusted", true},
		{"PostToolUseFailure", "untrusted", true},
		{"Stop", "untrusted", true},
		{"PreCompact", "untrusted", true},
		{"SessionEnd", "untrusted", true},
	})
	traexBin := writeFakeHookTrustCLI(t, filepath.Join(binDir, "traecli"), traexRespFile, "")

	eng := newContractMockEngine()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex", PrincipalID: "u-codex", DefaultAccess: domain.AccessMaintain}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-traex", Kind: agents.HostTraeX, Name: "TRAE CLI", PrincipalID: "u-traex", DefaultAccess: domain.AccessMaintain}); err != nil {
		t.Fatal(err)
	}
	// Seed historical saved receipts for BOTH hosts to prove needs_hook_trust never masks as healthy.
	for _, item := range []struct{ key, user, sess string }{
		{"hist-codex", "u-codex", "sess-codex-old"},
		{"hist-traex", "u-traex", "sess-traex-old"},
	} {
		if _, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: item.key, UserID: item.user, DatasetID: "ds-1", SessionID: item.sess,
			MessageID: "m-1", PayloadSHA256: "sha-1", EntryType: "capture_qa",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkCaptureReceiptSaved(ctx, item.key, "entry-"+item.key); err != nil {
			t.Fatal(err)
		}
	}

	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		Projector:       eng,
		ManagementToken: contractMgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:  home,
			Kinds: []string{agents.HostCodex, agents.HostTraeX},
			LookPath: func(name string) (string, error) {
				p := filepath.Join(binDir, name)
				if _, err := os.Stat(p); err == nil {
					return p, nil
				}
				return "", errors.New("not found")
			},
			Environ: func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: codexProfile},
				agents.HostTraeX: {Executable: traexBin, ProfileDir: traexProfile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	fetch := func(path string) map[string]map[string]any {
		t.Helper()
		code, resp := doHTTPJSON(t, srv, http.MethodGet, path, "", mgmtHeaders())
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d: %+v", path, code, resp)
		}
		byID := map[string]map[string]any{}
		for _, raw := range resp["connections"].([]any) {
			row := raw.(map[string]any)
			byID[row["instance_id"].(string)] = row
		}
		return byID
	}
	countCodexCalls := func() int {
		raw, err := os.ReadFile(codexCountFile)
		if err != nil {
			return 0
		}
		return len(strings.Fields(string(raw)))
	}

	// 1. First request probes app-server and overrides historical healthy receipt with needs_hook_trust.
	byID := fetch("/v1/connections")
	codexRow := byID["agent-codex"]
	codexCap, _ := codexRow["capture"].(map[string]any)
	if codexRow["needs_hook_trust"] != true ||
		codexRow["untrusted_hook_count"] != float64(3) ||
		codexRow["modified_hook_count"] != float64(3) ||
		codexRow["environment_verified"] != nil ||
		codexCap == nil || codexCap["state"] != "needs_hook_trust" {
		t.Fatalf("codex row should be needs_hook_trust (3 untrusted + 3 modified), got %+v", codexRow)
	}
	traexRow := byID["agent-traex"]
	traexCap, _ := traexRow["capture"].(map[string]any)
	if traexRow["needs_hook_trust"] != true ||
		traexRow["untrusted_hook_count"] != float64(7) ||
		traexRow["environment_verified"] != nil ||
		traexCap == nil || traexCap["state"] != "needs_hook_trust" {
		t.Fatalf("traex row should be needs_hook_trust (7 untrusted), got %+v", traexRow)
	}
	if calls := countCodexCalls(); calls != 1 {
		t.Fatalf("codex probe calls = %d, want 1", calls)
	}

	// 2. Second non-forced request hits in-memory cache (no new subprocess launch).
	_ = fetch("/v1/connections")
	if calls := countCodexCalls(); calls != 1 {
		t.Fatalf("cached GET /v1/connections spawned extra probe: calls = %d, want 1", calls)
	}

	// 3. force=1 bypasses cache and re-probes.
	_ = fetch("/v1/connections?force=1")
	if calls := countCodexCalls(); calls != 2 {
		t.Fatalf("GET /v1/connections?force=1 did not refresh probe: calls = %d, want 2", calls)
	}

	// 4. Updating config.toml (simulating user running /hooks -> trust all) invalidates cache automatically without force=1.
	writeHooksListJSON(t, codexRespFile, codexHooks, agents.HostCodex, []struct {
		event, trustStatus string
		enabled            bool
	}{
		{"SessionStart", "trusted", true},
		{"UserPromptSubmit", "trusted", true},
		{"PostToolUse", "trusted", true},
		{"PostToolUseFailure", "trusted", true},
		{"Stop", "trusted", true},
		{"PreCompact", "trusted", true},
		{"SessionEnd", "trusted", true},
	})
	if err := os.WriteFile(codexTOML, []byte("model = \"gpt-5.4\"\n# trusted in CLI\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	byID = fetch("/v1/connections")
	if calls := countCodexCalls(); calls != 3 {
		t.Fatalf("config.toml change did not invalidate hook trust cache: calls = %d, want 3", calls)
	}
	codexRow = byID["agent-codex"]
	codexCap, _ = codexRow["capture"].(map[string]any)
	if codexRow["needs_hook_trust"] != nil || codexRow["environment_verified"] != true || codexCap == nil || codexCap["state"] != "healthy" {
		t.Fatalf("codex row did not recover to healthy after trusting all hooks: %+v", codexRow)
	}
}

func TestConnectionsHookBindingAgainstHistoricalReceipt(t *testing.T) {
	const expectedURL = "http://127.0.0.1:18174/"
	const matchingURL = "http://localhost:18174"
	const wrongPort = "http://localhost:18175"
	for _, tc := range []struct {
		name, host, hookURL, variant string
		oldKey, deprecated           bool
		missingAsset, modifiedAsset  bool
		noExpectations, wantMismatch bool
	}{
		{name: "Codex old key", host: agents.HostCodex, hookURL: matchingURL, oldKey: true, wantMismatch: true},
		{name: "Codex wrong port", host: agents.HostCodex, hookURL: wrongPort, wantMismatch: true},
		{name: "Codex matching aliases", host: agents.HostCodex, hookURL: matchingURL},
		{name: "Codex equals flags", host: agents.HostCodex, hookURL: wrongPort, variant: "--gateway-url={url} --key-file={key}", wantMismatch: true},
		{name: "Codex single dash flags", host: agents.HostCodex, hookURL: matchingURL, variant: "-gateway-url {url} -key-file {key}", oldKey: true, wantMismatch: true},
		{name: "Codex swapped flags", host: agents.HostCodex, hookURL: wrongPort, variant: "--key-file {key} --gateway-url {url}", wantMismatch: true},
		{name: "Codex matching flag variant", host: agents.HostCodex, hookURL: matchingURL, variant: "-key-file={key} --gateway-url={url}"},
		{name: "Codex missing flag", host: agents.HostCodex, hookURL: matchingURL, variant: "--gateway-url {url}", wantMismatch: true},
		{name: "Codex duplicate flag", host: agents.HostCodex, hookURL: matchingURL, variant: "--gateway-url {url} --key-file {key} -key-file {key}", wantMismatch: true},
		{name: "Codex shell-expanded binding", host: agents.HostCodex, variant: `--gateway-url="$OLD_URL" --key-file "$OLD_KEY"`, wantMismatch: true},
		{name: "Codex shell expansion without expectations", host: agents.HostCodex, variant: `--gateway-url="$OLD_URL" --key-file "$OLD_KEY"`, noExpectations: true},
		{name: "Pi old key", host: agents.HostPi, hookURL: matchingURL, oldKey: true, wantMismatch: true},
		{name: "Pi wrong port", host: agents.HostPi, hookURL: wrongPort, wantMismatch: true},
		{name: "Pi stale binding and missing index", host: agents.HostPi, hookURL: wrongPort, missingAsset: true, wantMismatch: true},
		{name: "Pi stale binding and modified tools", host: agents.HostPi, hookURL: matchingURL, oldKey: true, modifiedAsset: true, wantMismatch: true},
		{name: "TRAE CLI wrong port", host: agents.HostTraeX, hookURL: wrongPort, wantMismatch: true},
		{name: "TRAE CLI deprecated file only affects repair", host: agents.HostTraeX, hookURL: matchingURL, deprecated: true},
		{name: "Antigravity named group", host: agents.HostAntigravity, hookURL: wrongPort, wantMismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home := t.TempDir()
			profile := filepath.Join(home, "profile")
			key := filepath.Join(home, "current-store", "agent.key")
			writeHookStatusConfig(t, key, "test-key")
			hookDir := filepath.Join(home, "hook-store")
			hookKey := filepath.Join(hookDir, "agent.key")
			if tc.oldKey {
				hookKey = filepath.Join(home, "old-store", "agent.key")
				writeHookStatusConfig(t, hookKey, "test-key")
			} else if err := os.Symlink(filepath.Dir(key), hookDir); err != nil {
				t.Fatal(err)
			}

			executable := filepath.Join(home, "bin", tc.host)
			counter := filepath.Join(home, "trust-probe.log")
			pluginVersion := "memlane-hook"
			if tc.host == agents.HostPi {
				pluginVersion = "memlane-pi"
				executable = writeSyntheticExecutable(t, executable)
				if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
					Host: tc.host, ProfileDir: profile, GatewayURL: tc.hookURL, KeyFile: hookKey, Apply: true,
				}); err != nil {
					t.Fatal(err)
				}
				extensionDir := filepath.Join(profile, "extensions", "memlane-cognee")
				if tc.missingAsset {
					if err := os.Remove(filepath.Join(extensionDir, "index.ts")); err != nil {
						t.Fatal(err)
					}
				}
				if tc.modifiedAsset {
					writeHookStatusConfig(t, filepath.Join(extensionDir, "tools.ts"), "// modified extension")
				}
			} else {
				hookPath := filepath.Join(profile, "hooks.json")
				if tc.host == agents.HostTraeX {
					hookPath = filepath.Join(profile, "cli", "hooks.json")
				}
				command := fmt.Sprintf("/bin/memlane hook %s Stop --gateway-url '%s' --key-file '%s'", tc.host, tc.hookURL, hookKey)
				var extraEvent string
				if tc.variant != "" {
					flags := strings.NewReplacer("{url}", fmt.Sprintf("%q", tc.hookURL), "{key}", fmt.Sprintf("%q", hookKey)).Replace(tc.variant)
					command = fmt.Sprintf("/bin/memlane hook %s Stop %s", tc.host, flags)
					healthy := fmt.Sprintf("/bin/memlane hook %s SessionStart --gateway-url %q --key-file %q", tc.host, matchingURL, key)
					extraEvent = fmt.Sprintf(`,"SessionStart":[{"hooks":[{"type":"command","command":%q}]}]`, healthy)
				}
				group := "hooks"
				if tc.host == agents.HostAntigravity {
					group = "memlane"
				}
				writeHookStatusConfig(t, hookPath, fmt.Sprintf(`{%q:{"Stop":[{"hooks":[{"type":"command","command":%q}]}]%s}}`, group, command, extraEvent))
				if tc.deprecated {
					oldCommand := strings.Replace(command, matchingURL, wrongPort, 1)
					writeHookStatusConfig(t, filepath.Join(profile, "hooks.json"), fmt.Sprintf(`{"hooks":{"Stop":[{"type":"command","command":%q}]}}`, oldCommand))
				}
				trustStatus := "trusted"
				if tc.wantMismatch {
					trustStatus = "untrusted"
				}
				response := fmt.Sprintf(`{"id":2,"result":{"data":[{"hooks":[{"eventName":"Stop","key":%q,"command":%q,"sourcePath":%q,"enabled":true,"trustStatus":%q}]}]}}`,
					hookPath+":Stop:0:0", command, hookPath, trustStatus)
				responsePath := filepath.Join(home, "hooks-list.json")
				writeHookStatusConfig(t, responsePath, response+"\n")
				executable = writeFakeHookTrustCLI(t, executable, responsePath, counter)
			}

			store := openHookConnectionStore(t)
			gatewayExpectation, keyExpectation := " "+expectedURL+" ", key
			if tc.noExpectations {
				gatewayExpectation, keyExpectation = "", ""
			}
			if err := store.UpsertAgent(ctx, domain.Agent{
				ID: "agent-" + tc.host, Kind: tc.host, Name: tc.host, PrincipalID: "u-binding",
				DefaultAccess: domain.AccessMaintain, HostProfile: profile, KeyFile: keyExpectation,
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
				CaptureKey: "historical-binding", UserID: "u-binding", DatasetID: "ds-1", SessionID: "old-session",
				MessageID: "m-1", PayloadSHA256: "sha-1", EntryType: "capture_qa",
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.MarkCaptureReceiptSaved(ctx, "historical-binding", "entry-1"); err != nil {
				t.Fatal(err)
			}
			eng := newContractMockEngine()
			srv, err := gateway.NewServer(gateway.Config{
				Store: store, Engine: eng, Projector: eng, ManagementToken: contractMgmtToken, GatewayURL: gatewayExpectation,
				DiscoveryOptions: agents.DiscoveryOptions{
					Home: home, Kinds: []string{tc.host}, AppDirs: []string{home},
					LookPath: func(string) (string, error) { return "", os.ErrNotExist },
					Environ:  func(string) string { return "" },
					RuntimeOverrides: map[string]agents.HostOverride{
						tc.host: {Executable: executable, ProfileDir: profile},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			code, body := doHTTPJSON(t, srv, http.MethodGet, "/v1/connections?force=1", "", mgmtHeaders())
			if code != http.StatusOK {
				t.Fatalf("GET /v1/connections = %d: %+v", code, body)
			}
			var row map[string]any
			for _, item := range body["connections"].([]any) {
				candidate := item.(map[string]any)
				if candidate["instance_id"] == "agent-"+tc.host {
					row = candidate
					break
				}
			}
			wantRepair := tc.wantMismatch || tc.deprecated || tc.variant != "" || tc.host != agents.HostPi
			assertHookConnection(t, row, tc.host, "configured_pending_new_session", wantRepair)
			capture, _ := row["capture"].(map[string]any)
			lastReceipt, _ := row["last_receipt_at"].(float64)
			checkedAt, _ := capture["checked_at"].(float64)
			if row["plugin_version"] != pluginVersion || row["new_sessions"] != float64(1) || lastReceipt <= 0 ||
				capture["last_saved_at"] != lastReceipt || capture["saved_count"] != float64(1) ||
				capture["permission"] != "observed" || checkedAt <= 0 {
				t.Fatalf("expected installed plugin and historical receipt: %+v", row)
			}
			if tc.wantMismatch {
				if row["environment_verified"] == true || capture["state"] != "needs_hook_repair" || capture["reason"] != "hook_binding_mismatch" {
					t.Fatalf("expected binding repair to override trust and historical capture: %+v", row)
				}
				if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("binding mismatch should skip the trust probe, counter stat = %v", err)
				}
			} else {
				if row["environment_verified"] != true || capture["state"] != "healthy" || capture["reason"] != nil {
					t.Fatalf("expected healthy capture with matching active binding: %+v", row)
				}
				if _, err := os.Stat(counter); err != nil {
					t.Fatalf("matching active binding should probe trust: %v", err)
				}
			}
		})
	}
}

func TestReconcileManagedAgentBinding(t *testing.T) {
	ctx := t.Context()
	const gatewayURL = "http://localhost:18174"
	home := t.TempDir()
	profile := filepath.Join(home, "profile")
	executable := writeSyntheticExecutable(t, filepath.Join(home, "bin", "pi"))
	oldKey, newKey := filepath.Join(home, "old.key"), filepath.Join(home, "new.key")
	writeHookStatusConfig(t, oldKey, "old-test-key")
	writeHookStatusConfig(t, newKey, "new-test-key")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostPi, ProfileDir: profile, GatewayURL: gatewayURL, KeyFile: newKey, Apply: true,
	})
	check(err)
	store := openHookConnectionStore(t)
	original := domain.Agent{
		ID: "agent-pi", Kind: agents.HostPi, Name: "My Pi", PrincipalID: "u-pi",
		KeyFile: oldKey, ControlTokenFile: "/existing/control.token", DefaultAccess: domain.AccessMaintain,
		HostProfileFingerprint: "existing-fingerprint", CapabilitiesJSON: `{"capture":true}`,
		EntrypointsJSON: `["capture"]`, InstallationJSON: `{"managed":true}`, ExtraJSON: `{"custom":true}`,
	}
	check(store.UpsertAgent(ctx, original))
	project := domain.Project{ID: "project", Name: "Project"}
	check(store.UpsertProject(ctx, project))
	common := domain.CommonConfig{ID: "common", Name: "Common"}
	check(store.UpsertCommonConfig(ctx, common))
	access, capture := domain.AccessRead, false
	overrides := []domain.ACLOverride{
		{TargetKind: "project", TargetID: project.ID, AgentID: original.ID, Access: &access, Capture: &capture},
		{TargetKind: "common", TargetID: common.ID, AgentID: original.ID, Access: &access, Capture: &capture},
	}
	for _, override := range overrides {
		check(store.SetACLOverride(ctx, override))
	}
	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: newContractMockEngine(), ManagementToken: contractMgmtToken, GatewayURL: gatewayURL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostPi}, AppDirs: []string{home},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostPi: {Executable: executable, ProfileDir: profile},
			},
		},
	})
	check(err)
	connection := func() map[string]any {
		t.Helper()
		code, body := doHTTPJSON(t, srv, http.MethodGet, "/api/connections", "", mgmtHeaders())
		if code != http.StatusOK {
			t.Fatalf("GET /api/connections = %d: %+v", code, body)
		}
		for _, item := range body["connections"].([]any) {
			if row := item.(map[string]any); row["instance_id"] == original.ID {
				return row
			}
		}
		t.Fatalf("Pi connection missing: %+v", body)
		return nil
	}
	row := connection()
	if capture, ok := row["capture"].(map[string]any); !ok || capture["reason"] != "hook_binding_mismatch" {
		t.Fatalf("expected stale registered key to require repair: %+v", row)
	}
	post := func(t *testing.T, id, kind, keyFile, hostProfile string, wantCode int) map[string]any {
		t.Helper()
		input := fmt.Sprintf(`{"id":%q,"kind":%q,"key_file":%q,"host_profile":%q,"reconcile":true}`, id, kind, keyFile, hostProfile)
		code, body := doHTTPJSON(t, srv, http.MethodPost, "/api/agents", input, mgmtHeaders())
		if code != wantCode {
			t.Fatalf("POST /api/agents = %d, want %d: %+v", code, wantCode, body)
		}
		return body
	}
	insecureKey := filepath.Join(home, "insecure.key")
	emptyKey := filepath.Join(home, "empty.key")
	whitespaceKey := filepath.Join(home, "whitespace.key")
	linkedKey := filepath.Join(home, "linked.key")
	writeHookStatusConfig(t, insecureKey, "test-key")
	check(os.Chmod(insecureKey, 0o644))
	writeHookStatusConfig(t, emptyKey, "")
	writeHookStatusConfig(t, whitespaceKey, "\n")
	check(os.Symlink(newKey, linkedKey))
	for _, tc := range []struct {
		name, keyFile, hostProfile string
	}{
		{"missing key file", filepath.Join(home, "missing.key"), profile},
		{"relative key path", filepath.Base(newKey), profile},
		{"insecure key permissions", insecureKey, profile},
		{"empty key file", emptyKey, profile},
		{"whitespace-only key file", whitespaceKey, profile},
		{"leaf symlink key file", linkedKey, profile},
		{"relative host profile", newKey, filepath.Base(profile)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post(t, original.ID, original.Kind, tc.keyFile, tc.hostProfile, http.StatusBadRequest)
			if got, err := store.GetAgent(ctx, original.ID); err != nil || got != original {
				t.Fatalf("invalid reconcile changed existing agent: %+v, %v", got, err)
			}
		})
	}
	updated := post(t, original.ID, original.Kind, " "+newKey+" ", " "+profile+" ", http.StatusOK)
	if updated["principal_id"] != original.PrincipalID || updated["default_access"] != string(original.DefaultAccess) {
		t.Fatalf("reconcile changed access or identity: %+v", updated)
	}
	got, err := store.GetAgent(ctx, original.ID)
	check(err)
	want := original
	want.KeyFile, want.HostProfile = newKey, profile
	if got != want {
		t.Fatalf("reconciled agent = %+v, want %+v", got, want)
	}
	for _, override := range overrides {
		got, err := store.GetACLOverride(ctx, override.TargetKind, override.TargetID, override.AgentID)
		check(err)
		if !reflect.DeepEqual(got, override) {
			t.Fatalf("reconcile changed %s ACL: %+v", override.TargetKind, got)
		}
	}
	row = connection()
	assertHookConnection(t, row, agents.HostPi, "configured_pending_new_session", false)
	if capture, ok := row["capture"].(map[string]any); !ok || capture["reason"] != nil || capture["state"] != "waiting_session" {
		t.Fatalf("expected repaired binding awaiting capture: %+v", row)
	}

	for _, tc := range []struct {
		name, kind, retiredAt string
		archived              bool
	}{
		{name: "kind mismatch", kind: agents.HostCodex},
		{name: "retired", kind: agents.HostPi, retiredAt: "2026-12-01T12:00:00Z"},
		{name: "archived", kind: agents.HostPi, archived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := original
			agent.ID = "agent-conflict"
			agent.Kind, agent.RetiredAt, agent.Archived = tc.kind, tc.retiredAt, tc.archived
			if err := store.UpsertAgent(ctx, agent); err != nil {
				t.Fatal(err)
			}
			post(t, agent.ID, agents.HostPi, newKey, profile, http.StatusConflict)
			if got, err := store.GetAgent(ctx, agent.ID); err != nil || got != agent {
				t.Fatalf("conflicting agent changed: %+v, %v", got, err)
			}
		})
	}
	matched := post(t, "new-agent", agents.HostPi, newKey, profile, http.StatusOK)
	if matched["id"] != original.ID || matched["default_access"] != string(original.DefaultAccess) {
		t.Fatalf("reconcile should reuse the active agent and its access: %+v", matched)
	}
	otherKey := filepath.Join(filepath.Dir(newKey), "unregistered-pi.token")
	check(os.WriteFile(otherKey, []byte("unregistered-pi"), 0o600))
	created := post(t, "new-agent", agents.HostPi, otherKey, filepath.Join(profile, "other"), http.StatusCreated)
	if created["default_access"] != string(domain.AccessNone) {
		t.Fatalf("a new profile should register with default access none: %+v", created)
	}
}

func TestConnectionsStaleReceiptDowngradesAfterHookRewrite(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	appsDir := filepath.Join(home, "Applications")

	traeApp := filepath.Join(appsDir, "Trae CN.app")
	writeSyntheticExecutable(t, filepath.Join(traeApp, "Contents", "MacOS", "Electron"))
	if err := os.WriteFile(filepath.Join(traeApp, "Contents", "Info.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>1.9.8</string></dict></plist>`), 0o600); err != nil {
		t.Fatal(err)
	}

	traeProfile := filepath.Join(home, ".trae-cn")
	traeHooks := filepath.Join(traeProfile, "hooks.json")
	if err := os.MkdirAll(traeProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(traeHooks, []byte(`{"version":1,"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook trae-ide Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	codexProfile := filepath.Join(home, ".codex")
	codexHooks := filepath.Join(codexProfile, "hooks.json")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexHooks, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex Stop","_memlane_managed":"memlane-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	codexBin := writeSyntheticExecutable(t, filepath.Join(binDir, "codex"))

	eng := newContractMockEngine()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-trae", Kind: agents.HostTraeIDE, Name: "TRAE CN", PrincipalID: "u-trae", DefaultAccess: domain.AccessMaintain}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex", PrincipalID: "u-codex", DefaultAccess: domain.AccessMaintain}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ key, user, sess string }{
		{"stale-trae", "u-trae", "sess-trae-old"},
		{"stale-codex", "u-codex", "sess-codex-old"},
	} {
		if _, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
			CaptureKey: item.key, UserID: item.user, DatasetID: "ds-1", SessionID: item.sess,
			MessageID: "m-1", PayloadSHA256: "sha-1", EntryType: "capture_qa",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkCaptureReceiptSaved(ctx, item.key, "entry-"+item.key); err != nil {
			t.Fatal(err)
		}
	}
	// Backdate receipts by 10 minutes so hooks.json mtime is clearly newer than last receipt.
	oldTimestamp := domain.FormatUTCNS(time.Now().Add(-10 * time.Minute))
	if _, err := store.DB().ExecContext(ctx, `UPDATE conversation SET receipt_updated_at = ?`, oldTimestamp); err != nil {
		t.Fatal(err)
	}

	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		Projector:       eng,
		ManagementToken: contractMgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    home,
			AppDirs: []string{appsDir},
			Kinds:   []string{agents.HostTraeIDE, agents.HostCodex},
			LookPath: func(name string) (string, error) {
				if name == "codex" {
					return codexBin, nil
				}
				return "", errors.New("not found")
			},
			Environ: func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: codexProfile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	code, resp := doHTTPJSON(t, srv, http.MethodGet, "/v1/connections", "", mgmtHeaders())
	if code != http.StatusOK {
		t.Fatalf("GET /v1/connections = %d: %+v", code, resp)
	}
	byID := map[string]map[string]any{}
	for _, raw := range resp["connections"].([]any) {
		row := raw.(map[string]any)
		byID[row["instance_id"].(string)] = row
	}
	for _, id := range []string{"agent-trae", "agent-codex"} {
		row := byID[id]
		capState, _ := row["capture"].(map[string]any)
		if capState == nil || capState["state"] != "waiting_session" ||
			capState["reason"] != "hook_config_updated_after_receipt" ||
			row["environment_verified"] != nil {
			t.Fatalf("%s with hook config newer than receipt must fall back to waiting_session, got %+v", id, row)
		}
	}

	// Once a real codex app-server confirms all managed hooks are trusted, codex recovers to healthy.
	codexRespFile := filepath.Join(home, "codex_trusted.json")
	writeHooksListJSON(t, codexRespFile, codexHooks, agents.HostCodex, []struct {
		event, trustStatus string
		enabled            bool
	}{
		{"Stop", "trusted", true},
	})
	writeFakeHookTrustCLI(t, codexBin, codexRespFile, "")
	code, resp = doHTTPJSON(t, srv, http.MethodGet, "/v1/connections?force=1", "", mgmtHeaders())
	if code != http.StatusOK {
		t.Fatalf("GET /v1/connections?force=1 = %d: %+v", code, resp)
	}
	for _, raw := range resp["connections"].([]any) {
		row := raw.(map[string]any)
		if row["instance_id"] == "agent-codex" {
			capState, _ := row["capture"].(map[string]any)
			if capState == nil || capState["state"] != "healthy" || row["environment_verified"] != true {
				t.Fatalf("app-server verified codex should be healthy, got %+v", row)
			}
		}
	}
}

func TestConnectionsHookTrustDoesNotCacheCanceledOrUnevaluatedProbe(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")

	codexProfile := filepath.Join(home, ".codex")
	codexHooks := filepath.Join(codexProfile, "hooks.json")
	codexTOML := filepath.Join(codexProfile, "config.toml")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexHooks, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex Stop","_memlane_managed":"memlane-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexTOML, []byte("model = \"gpt-5.4\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// External mode/response/marker files outside hookTrustFilesStamp so the cache key stays
	// byte-for-byte identical between requests without force=1.
	modeFile := filepath.Join(home, "probe_mode.txt")
	startedFile := filepath.Join(home, "slow_started.txt")
	respFile := filepath.Join(home, "codex_untrusted.json")
	countFile := filepath.Join(home, "codex_calls.log")
	writeHooksListJSON(t, respFile, codexHooks, agents.HostCodex, []struct {
		event, trustStatus string
		enabled            bool
	}{
		{"Stop", "untrusted", true},
	})
	codexBin := filepath.Join(binDir, "codex")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "app-server" ]; then exit 0; fi
echo 1 >> %q
mode=""
if [ -f %q ]; then
  IFS= read -r mode < %q
fi
case "$mode" in
  slow)
    : > %q
    sleep 30
    exit 0
    ;;
  fail)
    exit 0
    ;;
esac
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, countFile, modeFile, modeFile, startedFile, respFile)
	if err := os.WriteFile(codexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	eng := newContractMockEngine()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex", PrincipalID: "u-codex", DefaultAccess: domain.AccessMaintain}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "hist-codex-cache", UserID: "u-codex", DatasetID: "ds-1", SessionID: "sess-old",
		MessageID: "m-1", PayloadSHA256: "sha-1", EntryType: "capture_qa",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCaptureReceiptSaved(ctx, "hist-codex-cache", "entry-1"); err != nil {
		t.Fatal(err)
	}

	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		Projector:       eng,
		ManagementToken: contractMgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:  home,
			Kinds: []string{agents.HostCodex},
			LookPath: func(name string) (string, error) {
				if name == "codex" {
					return codexBin, nil
				}
				return "", errors.New("not found")
			},
			Environ: func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: codexProfile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	countCalls := func() int {
		raw, err := os.ReadFile(countFile)
		if err != nil {
			return 0
		}
		return len(strings.Fields(string(raw)))
	}
	getCodexRow := func(reqCtx context.Context) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/connections", nil).WithContext(reqCtx)
		for k, v := range mgmtHeaders() {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/connections = %d: %s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, raw := range body["connections"].([]any) {
			row := raw.(map[string]any)
			if row["instance_id"] == "agent-codex" {
				return row
			}
		}
		t.Fatalf("missing agent-codex in response: %+v", body)
		return nil
	}

	// 1. Canceled request aborts mid-probe (Source:"none", ctx.Err()!=nil) -> must NOT pollute cache.
	if err := os.WriteFile(modeFile, []byte("slow\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	rowCh := make(chan map[string]any, 1)
	go func() {
		rowCh <- getCodexRow(cancelCtx)
	}()
	startDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		if time.Now().After(startDeadline) {
			cancel()
			t.Fatal("timed out waiting for fake codex probe to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	row := <-rowCh
	if row["needs_hook_trust"] != nil {
		t.Fatalf("canceled probe should not falsely flag needs_hook_trust, got %+v", row)
	}
	if calls := countCalls(); calls != 1 {
		t.Fatalf("expected 1 probe call after canceled request, got %d", calls)
	}

	// 2. Non-canceled probe that exits without response (Evaluated:false, Source:"none") -> must NOT pollute cache.
	if err := os.WriteFile(modeFile, []byte("fail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	row = getCodexRow(ctx)
	if row["needs_hook_trust"] != nil {
		t.Fatalf("unevaluated probe should not flag needs_hook_trust, got %+v", row)
	}
	if calls := countCalls(); calls != 2 {
		t.Fatalf("expected second probe call (first was canceled, not cached), got %d", calls)
	}

	// 3. Immediate next normal request (no force=1, identical file stamp) MUST re-probe and return real untrusted state.
	if err := os.WriteFile(modeFile, []byte("untrusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	row = getCodexRow(ctx)
	capState, _ := row["capture"].(map[string]any)
	if row["needs_hook_trust"] != true || row["untrusted_hook_count"] != float64(1) || capState == nil || capState["state"] != "needs_hook_trust" {
		t.Fatalf("expected immediate recovery to needs_hook_trust without force=1, got %+v", row)
	}
	if calls := countCalls(); calls != 3 {
		t.Fatalf("expected third probe call (unevaluated result must not be cached), got %d", calls)
	}

	// 4. Now that an evaluated result was returned, subsequent normal request hits the cache.
	row = getCodexRow(ctx)
	if row["needs_hook_trust"] != true {
		t.Fatalf("cached evaluated result mismatch: %+v", row)
	}
	if calls := countCalls(); calls != 3 {
		t.Fatalf("evaluated result should be cached, got %d calls want 3", calls)
	}
}

func TestConnectionsHookOwnershipThroughInstallAndUninstall(t *testing.T) {
	store := openHookConnectionStore(t)
	eng := newContractMockEngine()
	for _, host := range []string{agents.HostCodex, agents.HostTraeX, agents.HostTraeIDE, agents.HostAntigravity} {
		t.Run(host, func(t *testing.T) {
			row, profile := hookConnectionHarness(t, host, store, eng)
			active := filepath.Join(profile, "hooks.json")
			if host == agents.HostTraeX {
				active = filepath.Join(profile, "cli", "hooks.json")
			}
			layout := "hooks"
			if host == agents.HostAntigravity {
				layout = "memlane"
			}
			version := ""
			if host == agents.HostTraeIDE {
				version = `"version":1,`
			}
			userOnly := fmt.Sprintf(`{%s%q:{"Stop":[
				{"_memlane_managed":"memlane-hook","hooks":[
					{"type":"command","command":"echo \"memlane hook\""},
					{"type":"command","command":"/usr/local/bin/my-tool --memlane-hook"},
					{"type":"command","command":"/other/binary hook %s Stop --gateway-url http://localhost:18174 --key-file /tmp/k","_memlane_managed":"memlane-hook"}
				]}
			]}}`, version, layout, hooks.CanonicalHost(host))
			writeHookStatusConfig(t, active, userOnly)
			if host == agents.HostTraeX {
				writeHookStatusConfig(t, filepath.Join(profile, "hooks.json"), userOnly)
			}
			options := hooks.InstallOptions{Host: host, ProfileDir: profile, BinaryPath: "/bin/memlane",
				KeyFile: "/tmp/k", GatewayURL: "http://localhost:18174", Apply: true}
			hostConfig := agents.DetectedHost{Kind: host, ProfileDir: profile}
			policy := agents.ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}}
			check := func(status string, wantManaged int) {
				t.Helper()
				assertHookConnection(t, row(), host, status, false)
				if host == agents.HostCodex || host == agents.HostTraeX {
					if got := agents.HasManagedHostHooks(host, profile, nil); got != (wantManaged > 0) {
						t.Fatalf("trust identifies managed hooks = %v, want %d managed", got, wantManaged)
					}
				}
				report, err := agents.ScanHostConflicts(hostConfig, policy)
				managed, users := 0, 3
				for _, finding := range report.ManagedLegacy {
					if finding.Surface == "hook" {
						managed++
					}
				}
				if host == agents.HostTraeX {
					users *= 2
				}
				if err != nil || report.Blocked || managed != wantManaged || report.UnrelatedCount != users {
					t.Fatalf("hook conflict scan = %+v, %v, want %d managed hooks and %d user commands", report, err, wantManaged, users)
				}
			}
			check("staging_not_complete", 0)
			if _, err := hooks.InstallHostConfig(options); err != nil {
				t.Fatal(err)
			}
			wantManaged := 7
			if host == agents.HostTraeIDE || host == agents.HostAntigravity {
				wantManaged = 4
			}
			check("configured_pending_new_session", wantManaged)
			if _, err := hooks.UninstallHostConfig(options); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(active)
			if err != nil {
				t.Fatal(err)
			}
			// The separate user-only group and its stale marker survive the round trip.
			got, err := agents.ParseJSONC(raw)
			if err != nil {
				t.Fatal(err)
			}
			want, err := agents.ParseJSONC([]byte(userOnly))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("user config changed: %s, error %v", raw, err)
			}
			check("staging_not_complete", 0)
		})
	}
}

func TestConnectionsLegacyAndMisplacedManagedHooksNeedRepair(t *testing.T) {
	const flags = " --gateway-url http://localhost:18174 --key-file /tmp/k"
	const codexCurrent = "/bin/memlane hook codex Stop" + flags
	const traexCurrent = "/bin/memlane hook traex Stop" + flags
	const ideCurrent = "/bin/memlane hook trae_ide Stop" + flags
	const agyStop = "/bin/memlane hook antigravity Stop" + flags
	const ideLegacy = "python3 -B /old/managed-marketplaces/trae_ide-0123456789abcdef01234567/0123456789abcdef0123/plugins/cognee/scripts/trae_ide_hook.py Stop"
	rows := func(event, command string) string {
		return fmt.Sprintf(`{%q:[{"type":"command","command":%q}]}`, event, command)
	}
	wrap := func(group, events string) string {
		return fmt.Sprintf(`{%q:%s}`, group, events)
	}
	store := openHookConnectionStore(t)
	eng := newContractMockEngine()
	for _, tc := range []struct{ name, host, file, content, status string }{
		{"codex script", agents.HostCodex, "hooks.json", wrap("hooks", rows("Stop", "/old/memlane-cognee/scripts/hook.py Stop")), ""},
		{"codex legacy executable", agents.HostCodex, "hooks.json", wrap("hooks", rows("Stop", "/old/memlane-hook codex Stop")), ""},
		{"codex legacy helper", agents.HostCodex, "hooks.json", wrap("hooks", rows("Stop", "/old/memlane-memory/legacy-hook Stop")), ""},
		{"codex marked four words", agents.HostCodex, "hooks.json", `{"hooks":{"Stop":[{"type":"command","command":"/bin/memlane hook codex Stop","_memlane_managed":"memlane-hook"}]}}`, ""},
		{"codex wrong event", agents.HostCodex, "hooks.json", wrap("hooks", rows("SessionStart", codexCurrent)), "staging_not_complete"},
		{"traex script", agents.HostTraeX, "cli/hooks.json", wrap("hooks", rows("Stop", "/old/memlane-cognee/scripts/traex_hook.py Stop")), ""},
		{"traex deprecated file", agents.HostTraeX, "hooks.json", wrap("hooks", rows("Stop", traexCurrent)), "staging_not_complete"},
		{"ide script", agents.HostTraeIDE, "hooks.json", `{"version":1,"hooks":` + rows("Stop", ideLegacy) + "}", ""},
		{"ide missing version", agents.HostTraeIDE, "hooks.json", wrap("hooks", rows("Stop", ideCurrent)), ""},
		{"ide wrong version", agents.HostTraeIDE, "hooks.json", `{"version":2,"hooks":` + rows("Stop", ideCurrent) + "}", ""},
		{"ide flat", agents.HostTraeIDE, "hooks.json", rows("Stop", ideCurrent), ""},
		{"ide unsupported event", agents.HostTraeIDE, "hooks.json", `{"version":1,"hooks":` +
			rows("PreCompact", "/bin/memlane hook trae-ide PreCompact"+flags) + "}", ""},
		{"agy old named group", agents.HostAntigravity, "hooks.json", fmt.Sprintf(`{"memlane":%s,"memlane-cognee":%s}`, rows("Stop", agyStop), rows("PreInvocation", "./scripts/run-agy-hook")), ""},
		{"agy wrapper alongside healthy group", agents.HostAntigravity, "hooks.json", fmt.Sprintf(`{"memlane":%s,"hooks":%s}`, rows("Stop", agyStop), rows("Stop", agyStop)), ""},
		{"agy wrong name", agents.HostAntigravity, "hooks.json", wrap("alternate", rows("Stop", agyStop)), ""},
		{"agy flat", agents.HostAntigravity, "hooks.json", rows("Stop", agyStop), ""},
		{"agy unsupported event", agents.HostAntigravity, "hooks.json", wrap("memlane", rows("UserPromptSubmit", "/bin/memlane hook antigravity UserPromptSubmit"+flags)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, profile := hookConnectionHarness(t, tc.host, store, eng)
			writeHookStatusConfig(t, filepath.Join(profile, tc.file), tc.content)
			status := tc.status
			if status == "" {
				status = "configured_pending_new_session"
			}
			assertHookConnection(t, row(), tc.host, status, tc.name != "codex wrong event" && tc.name != "codex marked four words")
		})
	}
}

const (
	hookErrorAgentID     = "agent-pi"
	hookErrorProjectID   = "hook-diagnostics-project"
	hookErrorToken       = "hook-diagnostics-agent-key"
	hookErrorPrompt      = "private-hook-diagnostics-prompt"
	hookErrorAnswer      = "private-hook-diagnostics-answer"
	hookErrorWorkspace   = "private-hook-diagnostics-workspace"
	hookErrorUnlinked    = "private-hook-diagnostics-unlinked"
	hookErrorSession     = "private-hook-diagnostics-session"
	hookErrorProjectPath = "/api/projects/" + hookErrorProjectID
)

func TestConnectionsLastHookErrorForWriteDenials(t *testing.T) {
	for _, path := range []string{"/ingest", "/session-end"} {
		for _, tc := range []struct {
			name, acl, reason, state string
			projectPaused, protected bool
		}{
			{name: "read ACL", acl: `{"access":"read"}`, reason: "dataset_write_denied", state: "project_write_denied"},
			{name: "project paused", projectPaused: true, reason: "capture_paused", state: "project_disabled"},
			{name: "agent capture paused", acl: `{"access":"maintain","capture":false}`, reason: "capture_paused", state: "project_disabled"},
			{name: "protected project", protected: true, reason: "project_protected", state: "project_write_denied"},
		} {
			t.Run(strings.TrimPrefix(path, "/")+"/"+tc.name, func(t *testing.T) {
				h := newHookErrorHarness(t, tc.protected)
				if tc.acl != "" {
					h.setACL(tc.acl)
				}
				if tc.projectPaused {
					h.setAutoCapture(false)
				}
				h.hook(path, "", http.StatusForbidden, tc.reason)
				h.assertDiagnostic(path, tc.reason, tc.state)
			})
		}
	}
}

func TestConnectionsLastHookErrorForRecallKeepsCaptureStatus(t *testing.T) {
	h := newHookErrorHarness(t, false)
	if _, _, err := h.store.ReserveCaptureReceipt(t.Context(), domain.CaptureReceipt{
		CaptureKey: "saved-hook-diagnostics", UserID: h.agent.PrincipalID, DatasetID: h.project.DatasetID,
		SessionID: "saved-hook-session", MessageID: "saved-message", PayloadSHA256: "saved-sha", EntryType: "capture_qa",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkCaptureReceiptSaved(t.Context(), "saved-hook-diagnostics", "saved-entry"); err != nil {
		t.Fatal(err)
	}
	h.setACL(`{"access":"none"}`)
	h.hook("/recall", "", http.StatusForbidden, "dataset_read_denied")
	row := h.assertDiagnostic("/recall", "dataset_read_denied", "healthy")
	capture, _ := row["capture"].(map[string]any)
	if capture["reason"] != nil || capture["saved_count"] != float64(1) {
		t.Fatalf("recall denial changed the capture status: %+v", capture)
	}
	// Grant read directly so the successful recall itself has to clear the record.
	access := domain.AccessRead
	override := domain.ACLOverride{TargetKind: "project", TargetID: h.project.ID, AgentID: h.agent.ID, Access: &access}
	if err := h.store.SetACLOverride(t.Context(), override); err != nil {
		t.Fatal(err)
	}
	h.hook("/recall", "", http.StatusOK, "")
	access = domain.AccessNone
	if err := h.store.SetACLOverride(t.Context(), override); err != nil {
		t.Fatal(err)
	}
	if rec := h.connection()["last_hook_error"]; rec != nil {
		t.Fatalf("successful recall did not clear read denial: %+v", rec)
	}
}

func TestConnectionsRecallDenialDoesNotHideCaptureDenial(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.saveReceipt(h.project.DatasetID, "historical", time.Now().Add(-time.Minute))
	h.setACL(`{"access":"none"}`)
	h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
	h.hook("/recall", "", http.StatusForbidden, "dataset_read_denied")
	row := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	if row["environment_verified"] == true || row["last_receipt_at"] == nil {
		t.Fatalf("historical receipt concealed current capture denial: %+v", row)
	}

	// Restoring capture on the original project reveals the recall denial on the other project.
	other := domain.Project{ID: "other", Name: "Other", DatasetID: "other-dataset", AutoCapture: true, Aliases: []string{t.TempDir()}}
	if err := h.store.UpsertProject(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	none := domain.AccessNone
	if err := h.store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project", TargetID: other.ID, AgentID: h.agent.ID, Access: &none,
	}); err != nil {
		t.Fatal(err)
	}
	h.request(http.MethodPost, "/recall", h.payload(other.Aliases[0], ""), agentHeaders(hookErrorToken),
		http.StatusForbidden, "dataset_read_denied")
	h.setACL(`{"access":"maintain"}`)
	h.assertDiagnostic("/recall", "dataset_read_denied", "healthy")
}

func TestConnectionsLastHookErrorRequiresAssociatedAuthenticatedHook(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setACL(`{"access":"none"}`)
	h.request(http.MethodPost, "/ingest", h.payload(h.workspace, ""), agentHeaders("wrong-key"),
		http.StatusForbidden, "agent_not_registered")
	h.assertClear()

	unlinked := filepath.Join(filepath.Dir(h.workspace), hookErrorUnlinked)
	if err := os.Mkdir(unlinked, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, reason string }{
		{"/ingest", "project_access_denied"},
		{"/recall", "dataset_read_denied"},
		{"/session-end", "project_access_denied"},
	} {
		h.request(http.MethodPost, tc.path, h.payload(unlinked, ""), agentHeaders(hookErrorToken), http.StatusForbidden, tc.reason)
		h.assertClear()
	}
}

func TestConnectionsLastHookErrorClearsWhenPolicyChanges(t *testing.T) {
	t.Run("project ACL", func(t *testing.T) {
		h := newHookErrorHarness(t, false)
		h.setACL(`{"access":"read"}`)
		h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
		h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
		h.setACL(`{"access":"maintain","capture":true}`)
		h.assertClear()
	})
	t.Run("project auto-capture", func(t *testing.T) {
		h := newHookErrorHarness(t, false)
		h.setAutoCapture(false)
		h.hook("/session-end", "", http.StatusForbidden, "capture_paused")
		h.assertDiagnostic("/session-end", "capture_paused", "project_disabled")
		h.setAutoCapture(true)
		h.assertClear()
	})
	t.Run("live database ACL", func(t *testing.T) {
		h := newHookErrorHarness(t, false)
		h.setACL(`{"access":"read","capture":true}`)
		h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
		h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
		result, err := h.store.DB().ExecContext(t.Context(), `UPDATE registry SET access='maintain'
			WHERE record_kind='acl' AND target_kind='project' AND target_id=? AND agent_id=?`, h.project.ID, h.agent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			t.Fatalf("live ACL update changed %d rows: %v", changed, err)
		}
		h.assertClear()
	})
}

func TestConnectionsWriteDenialSurvivesUnrelatedPolicyChanges(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setAutoCapture(false)
	h.setACL(`{"access":"read"}`)
	h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
	h.setACL(`{"access":"read"}`)
	h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	h.request(http.MethodPut, "/v1/projects/"+h.project.ID+"/overrides",
		fmt.Sprintf(`{"agent_id":%q,"fields":{"auto_process":true}}`, h.agent.ID), mgmtHeaders(), http.StatusOK, "")
	h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	h.setAutoCapture(true)
	h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	h.setAutoCapture(false)
	h.request(http.MethodPatch, hookErrorProjectPath, `{"auto_capture":true}`, mgmtHeaders(), http.StatusOK, "")
	h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")

	h.request(http.MethodDelete, hookErrorProjectPath+"/acl/"+h.agent.ID, "", mgmtHeaders(), http.StatusNoContent, "")
	acl, err := h.store.EvaluateProjectACL(t.Context(), h.project.ID, h.agent.ID)
	if err != nil || acl.Access != domain.AccessMaintain {
		t.Fatalf("deleting override must restore the legacy policy: %+v, %v", acl, err)
	}
	// Reapply the denial before polling to prove DELETE cleared the old diagnostic immediately.
	read := domain.AccessRead
	if err := h.store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project", TargetID: h.project.ID, AgentID: h.agent.ID, Access: &read,
	}); err != nil {
		t.Fatal(err)
	}
	h.assertClear()
}

func TestConnectionsAutoCaptureEnableKeepsUnresolvedDenials(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setACL(`{"access":"maintain","capture":false}`)
	h.setAutoCapture(false)
	h.hook("/session-end", "", http.StatusForbidden, "capture_paused")
	h.setAutoCapture(true)
	h.assertDiagnostic("/session-end", "capture_paused", "project_disabled")
	h.setACL(`{"access":"maintain","capture":true}`)
	h.assertClear()
	h.setACL(`{"access":"none"}`)
	h.hook("/recall", "", http.StatusForbidden, "dataset_read_denied")
	h.setAutoCapture(true)
	h.assertDiagnostic("/recall", "dataset_read_denied", "waiting_session")
}

func TestConnectionsLastHookErrorClearsOnAcceptedIngest(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setAutoCapture(false)
	h.hook("/ingest", "", http.StatusForbidden, "capture_paused")
	h.assertDiagnostic("/ingest", "capture_paused", "project_disabled")
	h.hook("/ingest", "manual", http.StatusAccepted, "")
	h.assertClear()
}

func TestConnectionsLastHookErrorClearsOnSavedReceiptAtSameMicrosecond(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setAutoCapture(false)
	h.hook("/ingest", "", http.StatusForbidden, "capture_paused")
	row := h.assertDiagnostic("/ingest", "capture_paused", "project_disabled")
	at := row["last_hook_error"].(map[string]any)["at"].(float64)
	const captureKey = "saved-receipt-microsecond"
	if _, _, err := h.store.ReserveCaptureReceipt(t.Context(), domain.CaptureReceipt{
		CaptureKey: captureKey, UserID: h.agent.PrincipalID, DatasetID: h.project.DatasetID,
		SessionID: "saved-receipt-session", MessageID: "saved-receipt-message", PayloadSHA256: "saved-sha", EntryType: "capture_qa",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkCaptureReceiptSaved(t.Context(), captureKey, "saved-entry"); err != nil {
		t.Fatal(err)
	}
	savedAt := domain.FormatUTCMicro(time.UnixMicro(int64(math.Round(at * 1e6))))
	if _, err := h.store.DB().ExecContext(t.Context(), `UPDATE conversation SET receipt_updated_at=?,capture_phase_at=?
		WHERE record_kind='message' AND capture_key=?`, savedAt, savedAt, captureKey); err != nil {
		t.Fatal(err)
	}
	row = h.connection()
	if row["last_hook_error"] != nil || row["last_receipt_at"] != at {
		t.Fatalf("receipt at %f did not supersede denial: %+v", at, row)
	}
}

func TestConnectionsOtherProjectCaptureAndReceiptKeepDenial(t *testing.T) {
	h := newHookErrorHarness(t, false)
	other := domain.Project{ID: "allowed-project", Name: "Allowed", DatasetID: "allowed-dataset", AutoCapture: true, Aliases: []string{t.TempDir()}}
	if err := h.store.UpsertProject(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	h.setACL(`{"access":"read"}`)
	h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
	row := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	at := row["last_hook_error"].(map[string]any)["at"].(float64)

	out := h.request(http.MethodPost, "/ingest", h.payload(other.Aliases[0], "manual"), agentHeaders(hookErrorToken),
		http.StatusAccepted, "")
	if out["accepted"] != true || out["project_id"] != other.ID {
		t.Fatalf("expected an accepted ingest for %s, got %+v", other.ID, out)
	}
	h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")

	h.saveReceipt(other.DatasetID, "other-project", time.UnixMicro(int64(math.Round(at*1e6))+1))
	row = h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	if savedAt, _ := row["last_receipt_at"].(float64); savedAt <= at || row["environment_verified"] == true {
		t.Fatalf("later receipt for another project concealed the denial: %+v", row)
	}
}

func TestConnectionsUnattributedReceiptsKeepWriteDenial(t *testing.T) {
	for _, name := range []string{"shared principal with another agent", "legacy shared principal", "legacy empty user"} {
		t.Run(name, func(t *testing.T) {
			h := newHookErrorHarness(t, false)
			ctx := t.Context()
			const codexToken = "hook-diagnostics-codex-token"
			codex := domain.Agent{
				ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex",
				PrincipalID: h.agent.PrincipalID, DefaultAccess: domain.AccessMaintain,
				KeyFile: filepath.Join(t.TempDir(), "codex.key"),
			}
			if name == "legacy empty user" {
				h.agent.PrincipalID = ""
				if err := h.store.UpsertAgent(ctx, h.agent); err != nil {
					t.Fatal(err)
				}
			} else {
				writeHookStatusConfig(t, codex.KeyFile, codexToken+"\n")
				if err := h.store.UpsertAgent(ctx, codex); err != nil {
					t.Fatal(err)
				}
			}
			h.setACL(`{"access":"read"}`)
			h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
			row := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
			at := row["last_hook_error"].(map[string]any)["at"].(float64)
			later := time.UnixMicro(int64(math.Round(at*1e6)) + 1)

			switch name {
			case "shared principal with another agent":
				out := h.request(http.MethodPost, "/ingest", h.payload(h.workspace, "manual"), agentHeaders(codexToken), http.StatusAccepted, "")
				inboxID, _ := out["inbox_id"].(string)
				item, err := h.store.GetInboxItem(ctx, inboxID)
				if err != nil || item.AgentID != codex.ID || item.ProjectID != h.project.ID {
					t.Fatalf("expected Codex capture for %s, got %+v, %v", h.project.ID, item, err)
				}
				if err := h.store.MarkCaptureReceiptSaved(ctx, item.CaptureKey, "codex-entry"); err != nil {
					t.Fatal(err)
				}
				receipt, err := h.store.GetCaptureReceipt(ctx, item.CaptureKey)
				if err != nil || receipt.UserID != codex.PrincipalID || receipt.Status != "saved" || receipt.UpdatedAt < domain.FormatUTCMicro(later) {
					t.Fatalf("expected a later saved receipt for the shared principal, got %+v, %v", receipt, err)
				}
			case "legacy shared principal":
				h.saveReceipt(h.project.DatasetID, "shared-principal-receipt", later)
			case "legacy empty user":
				if _, err := h.store.DB().ExecContext(ctx, `INSERT INTO conversation
					(capture_key,dataset_id,agent_id,user_id,capture_phase,receipt_status,receipt_updated_at)
					VALUES ('empty-user-receipt',?,'','','saved','saved',?)`, h.project.DatasetID, domain.FormatUTCMicro(later)); err != nil {
					t.Fatal(err)
				}
			}
			h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
		})
	}
}

func TestConnectionsReconcileBindingClearsHookErrors(t *testing.T) {
	for _, field := range []string{"key_file", "host_profile"} {
		t.Run(field, func(t *testing.T) {
			h := newHookErrorHarness(t, false)
			h.setACL(`{"access":"none"}`)
			h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
			h.hook("/recall", "", http.StatusForbidden, "dataset_read_denied")
			originalBinding := piHookErrorBindingPath(h.agent.HostProfile)
			info, err := os.Stat(originalBinding)
			if err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"id": h.agent.ID, "kind": h.agent.Kind, "reconcile": true}
			reconcile := func() {
				body, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				h.request(http.MethodPost, "/api/agents", string(body), mgmtHeaders(), http.StatusOK, "")
			}
			reconcile()
			h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")

			keyFile, profile := h.agent.KeyFile, h.agent.HostProfile
			if field == "key_file" {
				keyFile = filepath.Join(t.TempDir(), "replacement.key")
				writeHookStatusConfig(t, keyFile, hookErrorToken+"\n")
				request[field] = keyFile
			} else {
				profile = t.TempDir()
				request[field] = profile
			}
			if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
				Host: agents.HostPi, ProfileDir: profile, GatewayURL: hookErrorGatewayURL, KeyFile: keyFile, Apply: true,
			}); err != nil {
				t.Fatal(err)
			}
			// Keep the original mtime so config inspection cannot clear the slots on its own.
			if err := os.Chtimes(piHookErrorBindingPath(profile), info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			reconcile()
			h.assertClear()
		})
	}
}

func TestConnectionsHookConfigRewriteClearsPreUpdateDenial(t *testing.T) {
	h := newHookErrorHarness(t, false)
	h.setACL(`{"access":"read"}`)
	h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
	row := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
	at := row["last_hook_error"].(map[string]any)["at"].(float64)
	changed := time.UnixMicro(int64(math.Round(at*1e6)) + 1)
	binding := piHookErrorBindingPath(h.agent.HostProfile)
	data, err := os.ReadFile(binding)
	if err != nil {
		t.Fatal(err)
	}
	writeHookStatusConfig(t, binding, string(data)+"\n")
	if err := os.Chtimes(binding, changed, changed); err != nil {
		t.Fatal(err)
	}
	h.assertClear()
}

func TestConnectionsHookErrorLiveCheckFailureRetainsDiagnostic(t *testing.T) {
	for _, view := range []string{"registered_projects", "project_acl_overrides"} {
		t.Run(view, func(t *testing.T) {
			h := newHookErrorHarness(t, false)
			h.saveReceipt(h.project.DatasetID, "historical", time.Now().Add(-time.Minute))
			h.setACL(`{"access":"read"}`)
			h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
			record := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")["last_hook_error"]

			db := h.store.DB()
			var restoreSQL string
			if err := db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE type='view' AND name=?", view).Scan(&restoreSQL); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), "DROP VIEW "+view); err != nil {
				t.Fatal(err)
			}
			row := h.connection()
			capture := row["capture"].(map[string]any)
			if capture["state"] != "check_failed" || capture["reason"] != "hook_error_check_failed" ||
				capture["permission"] != "observed" || capture["saved_count"] != float64(1) || row["plugin_version"] != "memlane-pi" ||
				row["environment_verified"] == true || !reflect.DeepEqual(record, row["last_hook_error"]) {
				t.Fatalf("live check failure lost the diagnostic or showed healthy capture: %+v", row)
			}
			if _, err := db.ExecContext(t.Context(), restoreSQL); err != nil {
				t.Fatal(err)
			}
			if got := h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")["last_hook_error"]; !reflect.DeepEqual(record, got) {
				t.Fatalf("diagnostic changed across transient failure: got %+v, want %+v", got, record)
			}
		})
	}
}

func TestConnectionsLastHookErrorClearsOnProjectDeletionAndAgentRetirement(t *testing.T) {
	t.Run("deleted project", func(t *testing.T) {
		h := newHookErrorHarness(t, false)
		h.setACL(`{"access":"read"}`)
		h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
		h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
		h.request(http.MethodDelete, hookErrorProjectPath, "", mgmtHeaders(), http.StatusNoContent, "")
		if err := h.store.UpsertProject(t.Context(), h.project); err != nil {
			t.Fatal(err)
		}
		access := domain.AccessRead
		if err := h.store.SetACLOverride(t.Context(), domain.ACLOverride{
			TargetKind: "project", TargetID: h.project.ID, AgentID: h.agent.ID, Access: &access,
		}); err != nil {
			t.Fatal(err)
		}
		h.assertClear()
	})
	t.Run("retired agent", func(t *testing.T) {
		h := newHookErrorHarness(t, false)
		h.setACL(`{"access":"read"}`)
		h.hook("/ingest", "", http.StatusForbidden, "dataset_write_denied")
		h.assertDiagnostic("/ingest", "dataset_write_denied", "project_write_denied")
		h.request(http.MethodPost, "/api/agents/"+h.agent.ID+"/retire", "", mgmtHeaders(), http.StatusOK, "")
		if row := h.connection(); row != nil {
			t.Fatalf("retired agent still returned in connections: %+v", row)
		}
		h.hook("/ingest", "", http.StatusForbidden, "agent_retired")
		if err := h.store.UpsertAgent(t.Context(), h.agent); err != nil {
			t.Fatal(err)
		}
		h.assertClear()
	})
}

type hookErrorHarness struct {
	t         *testing.T
	srv       *gateway.Server
	store     *domain.Store
	agent     domain.Agent
	project   domain.Project
	workspace string
}

const hookErrorGatewayURL = "http://127.0.0.1:18174"

func piHookErrorBindingPath(profile string) string {
	return filepath.Join(profile, "extensions", "memlane-cognee", "host-binding.json")
}

func newHookErrorHarness(t *testing.T, protected bool) *hookErrorHarness {
	t.Helper()
	home := t.TempDir()
	profile := filepath.Join(home, "pi-profile")
	workspace := filepath.Join(home, hookErrorWorkspace)
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	executable := writeSyntheticExecutable(t, filepath.Join(home, "bin", "pi"))
	keyFile := filepath.Join(home, "pi.key")
	writeHookStatusConfig(t, keyFile, hookErrorToken+"\n")
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostPi, ProfileDir: profile, GatewayURL: hookErrorGatewayURL, KeyFile: keyFile, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	store := openHookConnectionStore(t)
	agent := domain.Agent{
		ID: hookErrorAgentID, Kind: agents.HostPi, Name: "Pi", PrincipalID: "u-diagnostic",
		DefaultAccess: domain.AccessMaintain, KeyFile: keyFile, HostProfile: profile,
	}
	if err := store.UpsertAgent(t.Context(), agent); err != nil {
		t.Fatal(err)
	}
	project := domain.Project{
		ID: hookErrorProjectID, Name: "Hook diagnostics", DatasetID: "hook-diagnostics-dataset",
		AutoCapture: true, Aliases: []string{workspace},
	}
	if protected {
		project.DatasetName = "ml-user-profiles"
	}
	if err := store.UpsertProject(t.Context(), project); err != nil {
		t.Fatal(err)
	}
	eng := newContractMockEngine()
	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, ManagementToken: contractMgmtToken, GatewayURL: hookErrorGatewayURL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostPi}, AppDirs: []string{home},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostPi: {Executable: executable, ProfileDir: profile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	h := &hookErrorHarness{t: t, srv: srv, store: store, agent: agent, project: project, workspace: workspace}
	assertHookConnection(t, h.connection(), agents.HostPi, "configured_pending_new_session", false)
	return h
}

func (h *hookErrorHarness) setACL(body string) {
	h.t.Helper()
	h.request(http.MethodPut, hookErrorProjectPath+"/acl/"+h.agent.ID, body, mgmtHeaders(), http.StatusOK, "")
}

func (h *hookErrorHarness) saveReceipt(datasetID, key string, at time.Time) {
	h.t.Helper()
	ctx := h.t.Context()
	if _, _, err := h.store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: key, UserID: h.agent.PrincipalID, DatasetID: datasetID, SessionID: key,
		MessageID: "saved-message", PayloadSHA256: "saved-sha", EntryType: "capture_qa",
	}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.store.MarkCaptureReceiptSaved(ctx, key, "saved-entry"); err != nil {
		h.t.Fatal(err)
	}
	savedAt := domain.FormatUTCMicro(at)
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE conversation SET receipt_updated_at=?,capture_phase_at=?
		WHERE record_kind='message' AND capture_key=?`, savedAt, savedAt, key); err != nil {
		h.t.Fatal(err)
	}
}

func (h *hookErrorHarness) setAutoCapture(enabled bool) {
	h.t.Helper()
	h.request(http.MethodPut, hookErrorProjectPath+"/auto-capture", fmt.Sprintf(`{"auto_capture":%t}`, enabled),
		mgmtHeaders(), http.StatusOK, "")
}

func (h *hookErrorHarness) payload(workspace, mode string) string {
	return fmt.Sprintf(`{"workspace":%q,"session_id":%q,"message_id":"diagnostics-message","mode":%q,
		"query":%q,"content":{"question":%q,"answer":%q}}`, workspace, hookErrorSession, mode,
		hookErrorPrompt, hookErrorPrompt, hookErrorAnswer)
}

func (h *hookErrorHarness) hook(path, mode string, status int, reason string) {
	h.t.Helper()
	h.request(http.MethodPost, path, h.payload(h.workspace, mode), agentHeaders(hookErrorToken), status, reason)
}

func (h *hookErrorHarness) request(method, path, body string, headers map[string]string, status int, reason string) map[string]any {
	h.t.Helper()
	code, out := doHTTPJSON(h.t, h.srv, method, path, body, headers)
	if code != status || (reason != "" && out["error"] != reason) {
		h.t.Fatalf("%s %s = %d %+v, want %d %q", method, path, code, out, status, reason)
	}
	return out
}

func (h *hookErrorHarness) connection() map[string]any {
	h.t.Helper()
	out := h.request(http.MethodGet, "/api/connections", "", mgmtHeaders(), http.StatusOK, "")
	raw, err := json.Marshal(out)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, private := range []string{hookErrorPrompt, hookErrorAnswer, hookErrorWorkspace, hookErrorUnlinked, hookErrorSession, hookErrorToken} {
		if strings.Contains(string(raw), private) {
			h.t.Fatalf("connections exposed %q: %s", private, raw)
		}
	}
	for _, item := range out["connections"].([]any) {
		row := item.(map[string]any)
		if row["instance_id"] == h.agent.ID {
			return row
		}
	}
	return nil
}

func (h *hookErrorHarness) assertDiagnostic(path, reason, state string) map[string]any {
	h.t.Helper()
	row := h.connection()
	last, _ := row["last_hook_error"].(map[string]any)
	at, _ := last["at"].(float64)
	script := strings.ReplaceAll(strings.TrimPrefix(path, "/"), "-", "_")
	errorType := state
	if path == "/recall" {
		errorType = reason
	}
	if len(last) != 4 || at <= 0 || last["reason"] != reason ||
		last["script"] != script || last["error_type"] != errorType {
		h.t.Fatalf("last_hook_error = %+v, want script %q, error_type %q, reason %q and timestamp", last, script, errorType, reason)
	}
	capture, _ := row["capture"].(map[string]any)
	if capture["state"] != state {
		h.t.Fatalf("capture = %+v, want state %q", capture, state)
	}
	if reason != "dataset_read_denied" && (capture["reason"] != reason || capture["project_id"] != h.project.ID) {
		h.t.Fatalf("capture = %+v, want reason %q for project %q", capture, reason, h.project.ID)
	}
	return row
}

func (h *hookErrorHarness) assertClear() {
	h.t.Helper()
	row := h.connection()
	capture, _ := row["capture"].(map[string]any)
	if row == nil || row["last_hook_error"] != nil || capture["state"] != "waiting_session" || capture["reason"] != nil {
		h.t.Fatalf("expected connection to wait for capture without a diagnostic: %+v", row)
	}
}

func openHookConnectionStore(t *testing.T) *domain.Store {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, host := range []string{agents.HostCodex, agents.HostTraeX, agents.HostTraeIDE, agents.HostAntigravity} {
		if err := store.UpsertAgent(context.Background(), domain.Agent{
			ID: "agent-" + host, Kind: host, Name: host, PrincipalID: "u-hook", DefaultAccess: domain.AccessMaintain,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func hookConnectionHarness(t *testing.T, host string, store *domain.Store, eng *contractMockEngine) (func() map[string]any, string) {
	t.Helper()
	profile := t.TempDir()
	executable := writeSyntheticExecutable(t, filepath.Join(profile, "bin", "host"))
	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Projector: eng, ManagementToken: contractMgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: profile, Kinds: []string{host}, AppDirs: []string{profile},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				host: {Executable: executable, ProfileDir: profile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return func() map[string]any {
		t.Helper()
		code, body := doHTTPJSON(t, srv, http.MethodGet, "/v1/connections?force=1", "", mgmtHeaders())
		if code != http.StatusOK {
			t.Fatalf("GET /v1/connections = %d: %+v", code, body)
		}
		for _, item := range body["connections"].([]any) {
			row := item.(map[string]any)
			if row["instance_id"] == "agent-"+host {
				return row
			}
		}
		t.Fatalf("GET /v1/connections missing agent-%s: %+v", host, body)
		return nil
	}, profile
}

func writeHookStatusConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertHookConnection(t *testing.T, row map[string]any, host, status string, repair bool) {
	t.Helper()
	if row["instance_id"] != "agent-"+host || row["detected"] != true || row["status"] != status ||
		row["needs_hook_repair"] != repair || row["needs_hook_trust"] != nil {
		t.Fatalf("want %s, repair=%v, got %+v", status, repair, row)
	}
	if status == "registered" && row["capture"] != nil {
		t.Fatalf("unexpected capture status on registered host: %+v", row)
	}
}

func TestCustomHookBinaryInConnectionAndConflictDiagnostics(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	profile := filepath.Join(home, ".codex")
	hookPath := filepath.Join(profile, "hooks.json")
	const binary = "/opt/memlane-beta"
	const flags = " hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
	const current, thirdParty, standard = binary + flags, "/other/binary" + flags, "/bin/memlane" + flags
	writeHooks := func(commands ...string) {
		t.Helper()
		rows := make([]map[string]string, 0, len(commands))
		for _, command := range commands {
			rows = append(rows, map[string]string{"type": "command", "command": command})
		}
		raw, err := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": rows}}}})
		if err != nil {
			t.Fatal(err)
		}
		writeHookStatusConfig(t, hookPath, string(raw))
	}
	writeHooks(current, thirdParty)
	responsePath := filepath.Join(home, "response.json")
	writeRPC := func(includeStandard bool) {
		t.Helper()
		items := []map[string]any{
			{"key": hookPath + ":stop:0:0", "eventName": "stop", "command": current, "trustStatus": "untrusted"},
			{"key": hookPath + ":stop:0:1", "eventName": "stop", "command": thirdParty, "trustStatus": "modified"},
		}
		if includeStandard {
			items = append(items, map[string]any{
				"key": hookPath + ":stop:0:2", "eventName": "stop", "command": standard, "trustStatus": "trusted",
			})
		}
		raw, err := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"hooks": items}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(responsePath, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeRPC(false)
	codexBin := writeFakeHookTrustCLI(t, filepath.Join(home, "bin", "codex"), responsePath, "")
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAgent(ctx, domain.Agent{ID: "codex-beta", Kind: agents.HostCodex, Name: "Codex", HostProfile: profile}); err != nil {
		t.Fatal(err)
	}
	eng := newContractMockEngine()
	selectedBinary := " "
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Projector: eng, ManagementToken: contractMgmtToken,
		HookBinaryPath: binary, HookBinaryPathFn: func(_, _ string) string { return selectedBinary },
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostCodex}, Environ: func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{agents.HostCodex: {Executable: codexBin, ProfileDir: profile}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(path string) map[string]any {
		t.Helper()
		code, body := doHTTPJSON(t, server, http.MethodGet, path, "", mgmtHeaders())
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d: %+v", path, code, body)
		}
		return body
	}
	connection := func() map[string]any {
		t.Helper()
		rows := fetch("/api/connections")["connections"].([]any)
		if len(rows) != 1 {
			t.Fatalf("expected one connection, got %+v", rows)
		}
		return rows[0].(map[string]any)
	}
	checkNeedsTrust := func() {
		t.Helper()
		row := connection()
		if row["status"] != "configured_pending_new_session" || row["plugin_version"] != "memlane-hook" ||
			row["needs_hook_trust"] != true || row["untrusted_hook_count"] != float64(1) || row["modified_hook_count"] != nil {
			t.Fatalf("expected one installed untrusted custom hook, got %+v", row)
		}
	}
	checkNeedsTrust()
	conflicts := fetch("/api/agents/conflicts")
	managed := conflicts["managed_legacy"].([]any)
	if len(managed) != 1 || managed[0].(map[string]any)["entry_name"] != current ||
		conflicts["blocked"] != false || conflicts["unrelated_count"] != float64(1) {
		t.Fatalf("expected a managed custom hook and one unrelated command, got %+v", conflicts)
	}

	// Keep a standard hook installed so every request probes or hits the cache.
	// Only the selected binary changes between these requests.
	writeHooks(current, thirdParty, standard)
	writeRPC(true)
	checkNeedsTrust()
	selectedBinary = " /opt/memlane-next "
	row := connection()
	if row["status"] != "configured_pending_new_session" || row["needs_hook_trust"] != nil {
		t.Fatalf("cache reused trust for previous hook binary: %+v", row)
	}
	selectedBinary = ""
	checkNeedsTrust()
}

func TestConnectionAndConflictDiagnosticsUseEachSyncedBinary(t *testing.T) {
	ctx := context.Background()
	home, cacheRoot := t.TempDir(), t.TempDir()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hostKinds := []string{agents.HostCodex, agents.HostTraeX}
	binaries := []string{"/opt/cognee-codex-hook", "/opt/cognee-trae-hook"}
	overrides := make(map[string]agents.HostOverride)
	type expected struct{ own, other string }
	commands := make(map[string]expected)
	var synced []hooks.SyncedHookBinary
	for i, kind := range hostKinds {
		profile := filepath.Join(home, kind)
		synced = append(synced, hooks.SyncedHookBinary{Host: kind, ConfigDir: profile, BinaryPath: binaries[i]})
		paths, _ := agents.HookTrustConfigFiles(kind, profile)
		path := paths[0]
		args := " hook " + kind + " Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
		own, other := binaries[i]+args, binaries[1-i]+args
		commands[kind] = expected{own, other}
		writeHookStatusConfig(t, path, fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[
			{"type":"command","command":%q},{"type":"command","command":%q}]}]}}`, own, other))
		resp := filepath.Join(profile, "response.json")
		raw, err := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"hooks": []map[string]any{
			{"key": path + ":stop:0:0", "command": own, "trustStatus": "untrusted"},
			{"key": path + ":stop:0:1", "command": other, "trustStatus": "modified"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(resp, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		bin := writeFakeHookTrustCLI(t, filepath.Join(home, "bin", kind), resp, "")
		overrides[kind] = agents.HostOverride{Executable: bin, ProfileDir: profile}
		if err := store.UpsertAgent(ctx, domain.Agent{ID: "agent-" + kind, Kind: kind, Name: kind, HostProfile: profile}); err != nil {
			t.Fatal(err)
		}
	}
	if err := hooks.RecordSyncedHookBinaries(cacheRoot, synced); err != nil {
		t.Fatal(err)
	}
	eng := newContractMockEngine()
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Projector: eng, ManagementToken: contractMgmtToken,
		HookBinaryPath: "/usr/local/bin/memlane",
		HookBinaryPathFn: func(kind, profile string) string {
			return hooks.ReadSyncedHookBinary(cacheRoot, kind, profile)
		},
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: hostKinds, Environ: func(string) string { return "" }, RuntimeOverrides: overrides,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := doHTTPJSON(t, server, http.MethodGet, "/api/connections", "", mgmtHeaders())
	if code != http.StatusOK {
		t.Fatalf("connections HTTP %d: %+v", code, body)
	}
	rows := body["connections"].([]any)
	if len(rows) != 2 {
		t.Fatalf("expected two connections, got %+v", rows)
	}
	for _, raw := range rows {
		row := raw.(map[string]any)
		if row["status"] != "configured_pending_new_session" || row["needs_hook_trust"] != true ||
			row["untrusted_hook_count"] != float64(1) || row["modified_hook_count"] != nil {
			t.Errorf("only this host's own binary should require trust: %+v", row)
		}
	}
	code, body = doHTTPJSON(t, server, http.MethodGet, "/api/agents/conflicts", "", mgmtHeaders())
	if code != http.StatusOK {
		t.Fatalf("conflicts HTTP %d: %+v", code, body)
	}
	for key, use := range map[string]func(expected) string{
		"managed_legacy":        func(c expected) string { return c.own },
		"third_party_conflicts": func(c expected) string { return c.other },
	} {
		findings, _ := body[key].([]any)
		if len(findings) != 2 {
			t.Errorf("expected two %s entries, got %+v", key, findings)
		}
		for _, raw := range findings {
			finding := raw.(map[string]any)
			kind, _ := finding["host_kind"].(string)
			if finding["entry_name"] != use(commands[kind]) {
				t.Errorf("incorrect %s entry for %s: %+v", key, kind, finding)
			}
		}
	}
}
