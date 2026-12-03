package hooks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func writeConfig(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readConfig(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallAllHosts(t *testing.T) {
	for _, host := range []string{HostTraeIDE, HostTraeX, HostCodex, HostAntigravity, HostPi} {
		t.Run(host, func(t *testing.T) {
			opts := InstallOptions{Host: host, ProfileDir: t.TempDir(), BinaryPath: "/path with space/memlane", GatewayURL: "http://localhost:18790", KeyFile: "/key's directory/key"}
			want := 2
			if host == HostTraeIDE {
				want = 1
			} else if host == HostPi {
				want = 4
			}
			preview, err := InstallHostConfig(opts)
			if err != nil || len(preview.Previews) != want || preview.Applied {
				t.Fatalf("%+v %v", preview, err)
			}
			for _, p := range preview.Previews {
				if _, err := os.Stat(p.Path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("preview wrote %s", p.Path)
				}
			}
			opts.Apply = true
			result, err := InstallHostConfig(opts)
			if err != nil || !result.Applied {
				t.Fatalf("%+v %v", result, err)
			}
			if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
				t.Fatalf("repeat %+v %v", repeat, err)
			}
			if host == HostPi {
				directory := filepath.Join(opts.ProfileDir, "extensions", "memlane-cognee")
				binding := filepath.Join(directory, "host-binding.json")
				for _, name := range []string{"index.ts", "tools.ts", "LICENSE.pi-cognee"} {
					if body := readConfig(t, filepath.Join(directory, name)); strings.TrimSpace(body) == "" {
						t.Fatalf("empty Pi extension asset %s", name)
					}
				}
				if got := readConfig(t, binding); strings.Contains(got, "python") || !strings.Contains(got, "token_file") {
					t.Fatal(got)
				}
				if _, err := UninstallHostConfig(opts); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"host-binding.json", "index.ts", "tools.ts", "LICENSE.pi-cognee"} {
					if _, err := os.Stat(filepath.Join(directory, name)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Pi managed asset %s survived uninstall: %v", name, err)
					}
				}
				return
			}
			hooksPath := filepath.Join(opts.ProfileDir, "hooks.json")
			if host == HostTraeX {
				hooksPath = filepath.Join(opts.ProfileDir, "cli", "hooks.json")
				if _, err := os.Stat(filepath.Join(opts.ProfileDir, "hooks.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("traex clean install must not create deprecated hooks.json, stat err=%v", err)
				}
			}
			raw := readConfig(t, hooksPath)
			data, err := agents.ParseJSONC([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if host == HostAntigravity {
				if _, hasLegacy := data["hooks"]; hasLegacy {
					t.Fatalf("antigravity hooks.json must use top-level named hooks, got: %s", raw)
				}
				memlane, ok := data["memlane"].(object)
				if !ok || len(memlane) != 4 {
					t.Fatalf("expected 4 events in antigravity memlane hook, got: %s", raw)
				}
				for _, flat := range []string{SessionStart, PreInvocation, Stop} {
					rows, ok := memlane[flat].([]any)
					if !ok || len(rows) != 1 {
						t.Fatalf("expected flat array for %s, got: %s", flat, raw)
					}
					handler, ok := rows[0].(object)
					if !ok || handler["type"] != "command" || !strings.Contains(stringField(handler, "command"), "hook antigravity "+flat) {
						t.Fatalf("unexpected %s handler: %+v", flat, rows[0])
					}
				}
				postRows, ok := memlane[PostToolUse].([]any)
				if !ok || len(postRows) != 1 {
					t.Fatalf("expected grouped array for PostToolUse, got: %s", raw)
				}
				postGroup, ok := postRows[0].(object)
				if !ok || postGroup["matcher"] != "*" {
					t.Fatalf("expected matcher '*' for PostToolUse, got: %+v", postRows[0])
				}
				nested, ok := postGroup["hooks"].([]any)
				if !ok || len(nested) != 1 || !strings.Contains(stringField(nested[0].(object), "command"), "hook antigravity PostToolUse") {
					t.Fatalf("unexpected PostToolUse nested hooks: %+v", postGroup["hooks"])
				}
				for _, forbidden := range []string{UserPromptSubmit, PostToolUseFailure, PreCompact, SessionEnd} {
					if _, exists := memlane[forbidden]; exists {
						t.Fatalf("unexpected non-antigravity event %s in: %s", forbidden, raw)
					}
				}
			} else {
				hooks := data["hooks"].(object)
				wantEvents := []string{SessionStart, UserPromptSubmit, PostToolUse, Stop}
				if host != HostTraeIDE {
					wantEvents = append(wantEvents, PostToolUseFailure, PreCompact, SessionEnd)
				}
				if len(hooks) != len(wantEvents) {
					t.Fatalf("host %s: got %d events (%v), want %d (%v)\n%s", host, len(hooks), hooks, len(wantEvents), wantEvents, raw)
				}
				for _, ev := range wantEvents {
					if _, exists := hooks[ev]; !exists || !strings.Contains(raw, "hook "+host+" "+ev) {
						t.Fatalf("host %s missing event %s in: %s", host, ev, raw)
					}
				}
				if host == HostTraeIDE {
					for _, forbidden := range []string{PostToolUseFailure, PreCompact, SessionEnd} {
						if _, exists := hooks[forbidden]; exists {
							t.Fatalf("TRAE IDE must not install unsupported event %s: %s", forbidden, raw)
						}
					}
				}
			}
			if _, err := UninstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			afterUninstall := readConfig(t, hooksPath)
			if strings.Contains(afterUninstall, marker) || strings.Contains(afterUninstall, "hook "+host+" ") || strings.Contains(afterUninstall, PreCompact) {
				t.Fatalf("hook remains after uninstall: %s", afterUninstall)
			}
			if host == HostTraeX {
				if _, err := os.Stat(filepath.Join(opts.ProfileDir, "hooks.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("traex uninstall must not create deprecated hooks.json, stat err=%v", err)
				}
			}
		})
	}
}

func TestInstallConflictTiers(t *testing.T) {
	dir := t.TempDir()
	opts := InstallOptions{Host: HostCodex, ProfileDir: dir, BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:9123", KeyFile: "/agent.key", Apply: true}
	toml := filepath.Join(dir, "config.toml")
	hooksPath := filepath.Join(dir, "hooks.json")
	const userConfig = "# shared config\n[mcp_servers.user]\nurl = \"http://localhost:9910\" # keep endpoint\n"
	const legacyConfig = "[mcp_servers.memlane-cognee]\ncommand = \"legacy helper\"\n"
	const foreignConfig = "[mcp_servers.cognee]\ncommand = \"external-cognee\"\n"
	const originalHooks = `{"hooks":{"Stop":[{"matcher":"*", "hooks":[{"type":"command","command":"echo keep"}, {"type":"command","command":"/p/memlane-cognee/legacy-hook Stop"}]}]}}`
	writeConfig(t, toml, userConfig+legacyConfig+foreignConfig)
	writeConfig(t, hooksPath, originalHooks)
	result, err := InstallHostConfig(opts)
	if !errors.Is(err, ErrConflictBlocked) || !result.Blocked || result.Conflicts == nil || len(result.Conflicts.ThirdPartyConflicts) == 0 {
		t.Fatalf("%+v %v", result, err)
	}
	if readConfig(t, toml) != userConfig+legacyConfig+foreignConfig || readConfig(t, hooksPath) != originalHooks {
		t.Fatal("blocked install wrote configuration")
	}

	writeConfig(t, toml, userConfig+legacyConfig)
	opts.Apply = false
	result, err = InstallHostConfig(opts)
	if err != nil || len(result.Conflicts.ManagedLegacy) < 2 || result.Conflicts.UnrelatedCount == 0 {
		t.Fatalf("%+v %v", result, err)
	}
	if readConfig(t, toml) != userConfig+legacyConfig {
		t.Fatal("preview changed TOML")
	}
	opts.Apply = true
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	installed := readConfig(t, toml)
	installedDoc, err := agents.ParseTOML([]byte(installed))
	if err != nil {
		t.Fatal(err)
	}
	installedMemlane := installedDoc["mcp_servers"].(object)["memlane"].(object)
	if !strings.Contains(installed, userConfig) || strings.Contains(installed, "legacy helper") ||
		installedMemlane["command"] != "/bin/memlane" || installedMemlane["url"] != nil || installedMemlane["bearer_token_file"] != nil {
		t.Fatal(installed)
	}
	if got := readConfig(t, hooksPath); !strings.Contains(got, "echo keep") || strings.Contains(got, "legacy-hook") {
		t.Fatal(got)
	}

	// Legacy HTTP [mcp_servers.memlane] (url + bearer_token_file) upgrades cleanly to stdio.
	legacyHTTP := userConfig + "[mcp_servers.memlane]\nurl = \"http://127.0.0.1:9123/mcp\"\nbearer_token_file = \"/agent.key\"\n_memlane_managed = \"memlane-hook\"\n"
	writeConfig(t, toml, legacyHTTP)
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	upgraded := readConfig(t, toml)
	upgradedDoc, err := agents.ParseTOML([]byte(upgraded))
	if err != nil {
		t.Fatal(err)
	}
	upgradedMemlane := upgradedDoc["mcp_servers"].(object)["memlane"].(object)
	if strings.Contains(upgraded, "bearer_token_file") || strings.Contains(upgraded, "http://127.0.0.1:9123/mcp") ||
		upgradedMemlane["command"] != "/bin/memlane" || !strings.Contains(upgraded, `"mcp"`) {
		t.Fatalf("legacy HTTP MCP entry did not upgrade cleanly to stdio:\n%s", upgraded)
	}
	if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
		t.Fatalf("repeat after stdio upgrade not idempotent: %+v %v", repeat, err)
	}

	writeConfig(t, toml, upgraded+foreignConfig)
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	if got := readConfig(t, toml); !strings.Contains(got, userConfig) || !strings.Contains(got, foreignConfig) || strings.Contains(got, marker) || strings.Contains(got, "bearer_token_file") || strings.Contains(got, "/bin/memlane") {
		t.Fatal(got)
	}
	if got := readConfig(t, hooksPath); !strings.Contains(got, "echo keep") || strings.Contains(got, marker) {
		t.Fatal(got)
	}
}

func TestInstallAntigravityMigration(t *testing.T) {
	t.Run("zero-byte mcp and legacy plugin dir disabled in config.json", func(t *testing.T) {
		dir := t.TempDir()
		mcpPath := filepath.Join(dir, "mcp_config.json")
		cfgPath := filepath.Join(dir, "config.json")
		hooksPath := filepath.Join(dir, "hooks.json")
		pluginDir := filepath.Join(dir, "plugins", "memlane-cognee")
		if err := os.MkdirAll(pluginDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, filepath.Join(pluginDir, "plugin.json"), `{"name":"memlane-cognee"}`)
		writeConfig(t, mcpPath, "")
		const origCfg = "{\n  \"theme\": \"dark\",\n  \"plugins\": {\n    \"memlane-cognee\": {\"enabled\": true},\n    \"swarm\": {\"enabled\": true}\n  }\n}\n"
		writeConfig(t, cfgPath, origCfg)

		opts := InstallOptions{
			Host: HostAntigravity, ProfileDir: dir,
			BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
			GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/antigravity.token",
		}
		preview, err := InstallHostConfig(opts)
		if err != nil || preview.Blocked || preview.Applied || len(preview.Previews) != 3 {
			t.Fatalf("preview: %+v %v", preview, err)
		}
		if readConfig(t, mcpPath) != "" || readConfig(t, cfgPath) != origCfg {
			t.Fatal("preview mutated files")
		}

		opts.Apply = true
		res, err := InstallHostConfig(opts)
		if err != nil || !res.Applied || len(res.Previews) != 3 {
			t.Fatalf("apply: %+v %v", res, err)
		}
		// Idempotent reinstall produces zero previews.
		if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("repeat: %+v %v", repeat, err)
		}
		cfgDoc, err := agents.ParseJSONC([]byte(readConfig(t, cfgPath)))
		if err != nil {
			t.Fatal(err)
		}
		plugins := cfgDoc["plugins"].(object)
		if plugins["memlane-cognee"].(object)["enabled"] != false {
			t.Fatalf("legacy plugin not disabled: %+v", plugins)
		}
		if plugins["swarm"].(object)["enabled"] != true || cfgDoc["theme"] != "dark" {
			t.Fatalf("unrelated config altered: %+v", cfgDoc)
		}
		mcpDoc, err := agents.ParseJSONC([]byte(readConfig(t, mcpPath)))
		if err != nil {
			t.Fatal(err)
		}
		memlaneMCP, ok := mcpDoc["mcpServers"].(object)["memlane"].(object)
		if !ok || memlaneMCP["command"] != opts.BinaryPath || memlaneMCP["serverUrl"] != nil {
			t.Fatalf("mcp_config not populated with stdio bridge: %+v", mcpDoc)
		}
		hooksDoc, err := agents.ParseJSONC([]byte(readConfig(t, hooksPath)))
		if err != nil {
			t.Fatal(err)
		}
		if hooksDoc["memlane"] == nil || hooksDoc["hooks"] != nil {
			t.Fatalf("unexpected hooks.json: %+v", hooksDoc)
		}

		// Uninstall removes hooks & mcp entry but does NOT re-enable the legacy plugin.
		if _, err := UninstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		afterCfg, err := agents.ParseJSONC([]byte(readConfig(t, cfgPath)))
		if err != nil {
			t.Fatal(err)
		}
		if afterCfg["plugins"].(object)["memlane-cognee"].(object)["enabled"] != false {
			t.Fatalf("uninstall re-enabled legacy plugin: %+v", afterCfg)
		}
	})

	t.Run("legacy plugin dir without config.json creates disabled entry", func(t *testing.T) {
		dir := t.TempDir()
		pluginDir := filepath.Join(dir, "plugins", "memlane-cognee")
		if err := os.MkdirAll(pluginDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, filepath.Join(pluginDir, "plugin.json"), `{"name":"memlane-cognee"}`)
		opts := InstallOptions{
			Host: HostAntigravity, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/k", Apply: true,
		}
		if _, err := InstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		cfgDoc, err := agents.ParseJSONC([]byte(readConfig(t, filepath.Join(dir, "config.json"))))
		if err != nil || cfgDoc["plugins"].(object)["memlane-cognee"].(object)["enabled"] != false {
			t.Fatalf("expected disabled entry in created config.json: %+v %v", cfgDoc, err)
		}
		if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("repeat: %+v %v", repeat, err)
		}
	})

	t.Run("stale config.json entry without plugin dir is deleted", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		writeConfig(t, cfgPath, `{"plugins":{"memlane-cognee":{"enabled":true},"swarm":{"enabled":true}}}`)
		opts := InstallOptions{
			Host: HostAntigravity, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/k", Apply: true,
		}
		if _, err := InstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		cfgDoc, err := agents.ParseJSONC([]byte(readConfig(t, cfgPath)))
		if err != nil {
			t.Fatal(err)
		}
		plugins := cfgDoc["plugins"].(object)
		if _, exists := plugins["memlane-cognee"]; exists {
			t.Fatalf("stale memlane-cognee remained: %+v", plugins)
		}
		if plugins["swarm"].(object)["enabled"] != true {
			t.Fatalf("swarm plugin lost: %+v", plugins)
		}
	})

	t.Run("migrates stale wrapper hooks and preserves user named hooks", func(t *testing.T) {
		dir := t.TempDir()
		hooksPath := filepath.Join(dir, "hooks.json")
		writeConfig(t, hooksPath, `{
  "hooks": {
    "UserPromptSubmit": [{"_memlane_managed": "memlane-hook", "hooks": [{"type": "command", "command": "'/old/memlane' hook antigravity UserPromptSubmit", "_memlane_managed": "memlane-hook"}]}]
  },
  "memlane-cognee": {
    "PreInvocation": [{"type": "command", "command": "./scripts/run-agy-hook"}]
  },
  "lint-checker": {
    "PostToolUse": [{"matcher": "run_command", "hooks": [{"type": "command", "command": "./scripts/lint.sh"}]}]
  }
}`)
		opts := InstallOptions{
			Host: HostAntigravity, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/k", Apply: true,
		}
		if _, err := InstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		doc, err := agents.ParseJSONC([]byte(readConfig(t, hooksPath)))
		if err != nil {
			t.Fatal(err)
		}
		if doc["hooks"] != nil || doc["memlane-cognee"] != nil || doc["memlane"] == nil || doc["lint-checker"] == nil {
			t.Fatalf("unexpected migrated hooks.json: %+v", doc)
		}
		if _, err := UninstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		afterDoc, err := agents.ParseJSONC([]byte(readConfig(t, hooksPath)))
		if err != nil {
			t.Fatal(err)
		}
		if afterDoc["memlane"] != nil || afterDoc["lint-checker"] == nil {
			t.Fatalf("unexpected hooks.json after uninstall: %+v", afterDoc)
		}
	})

	t.Run("coexists with an unmanaged memlane named group", func(t *testing.T) {
		dir := t.TempDir()
		hooksPath := filepath.Join(dir, "hooks.json")
		const orig = `{"memlane":{"Stop":[{"type":"command","command":"echo user-owned"}]}}`
		writeConfig(t, hooksPath, orig)
		opts := InstallOptions{
			Host: HostAntigravity, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/k", Apply: true,
		}
		if _, err := InstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		installed := readConfig(t, hooksPath)
		if !strings.Contains(installed, "echo user-owned") || !strings.Contains(installed, "hook antigravity Stop") {
			t.Fatalf("install did not preserve the unmanaged command alongside Memlane: %s", installed)
		}
		if _, err := UninstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		before, err := agents.ParseJSONC([]byte(orig))
		if err != nil {
			t.Fatal(err)
		}
		after, err := agents.ParseJSONC([]byte(readConfig(t, hooksPath)))
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("uninstall modified unmanaged memlane hook: %+v, %v", after, err)
		}
	})
}

func TestInstallPreCompactPreservesUserHook(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX} {
		t.Run(host, func(t *testing.T) {
			dir := t.TempDir()
			hooksPath := filepath.Join(dir, "hooks.json")
			if host == HostTraeX {
				hooksPath = filepath.Join(dir, "cli", "hooks.json")
				if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			writeConfig(t, hooksPath, `{"hooks":{"PreCompact":[{"hooks":[{"type":"command","command":"echo user-precompact"}]}]}}`)
			opts := InstallOptions{
				Host: host, ProfileDir: dir,
				BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18790", KeyFile: "/tmp/agent.key",
				Apply: true,
			}
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			installed := readConfig(t, hooksPath)
			if !strings.Contains(installed, "echo user-precompact") || !strings.Contains(installed, "hook "+host+" "+PreCompact) {
				t.Fatalf("unexpected PreCompact hooks after install: %s", installed)
			}
			if _, err := UninstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			uninstalled := readConfig(t, hooksPath)
			if !strings.Contains(uninstalled, "echo user-precompact") || strings.Contains(uninstalled, "hook "+host+" "+PreCompact) || strings.Contains(uninstalled, marker) {
				t.Fatalf("unexpected PreCompact hooks after uninstall: %s", uninstalled)
			}
		})
	}
}

func TestInstallTraeXCLIHooksMigrationAndCleanup(t *testing.T) {

	t.Run("third-party-only deprecated hooks.json is untouched and excluded from previews", func(t *testing.T) {
		dir := t.TempDir()
		legacyHooksPath := filepath.Join(dir, "hooks.json")
		const thirdPartyOnly = "{\n  \"hooks\": {\n    \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"echo third-party-only\"}]}]\n  }\n}\n"
		writeConfig(t, legacyHooksPath, thirdPartyOnly)

		opts := InstallOptions{
			Host: HostTraeX, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18790", KeyFile: "/tmp/traex.key",
			Apply: true,
		}
		res, err := InstallHostConfig(opts)
		if err != nil || !res.Applied || len(res.Previews) != 2 {
			t.Fatalf("expected only cli/hooks.json and traecli.toml previews, got %+v %v", res, err)
		}
		if readConfig(t, legacyHooksPath) != thirdPartyOnly {
			t.Fatalf("third-party-only deprecated hooks.json was modified")
		}
	})

	t.Run("third-party cognee conflict in cli/hooks.json blocks without mutating files", func(t *testing.T) {
		dir := t.TempDir()
		cliHooksPath := filepath.Join(dir, "cli", "hooks.json")
		legacyHooksPath := filepath.Join(dir, "hooks.json")
		if err := os.MkdirAll(filepath.Dir(cliHooksPath), 0o700); err != nil {
			t.Fatal(err)
		}
		const conflictCLI = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"external-cognee-hook Stop"}]}]}}`
		const legacyHooks = `{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/old/memlane' hook traex Stop","_memlane_managed":"memlane-hook"}]}]}}`
		writeConfig(t, cliHooksPath, conflictCLI)
		writeConfig(t, legacyHooksPath, legacyHooks)

		opts := InstallOptions{
			Host: HostTraeX, ProfileDir: dir,
			BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18790", KeyFile: "/tmp/traex.key",
			Apply: true,
		}
		res, err := InstallHostConfig(opts)
		if !errors.Is(err, ErrConflictBlocked) || !res.Blocked || res.Applied {
			t.Fatalf("expected ErrConflictBlocked, got %+v %v", res, err)
		}
		if readConfig(t, cliHooksPath) != conflictCLI || readConfig(t, legacyHooksPath) != legacyHooks {
			t.Fatal("blocked install mutated traex hook files")
		}
	})
}

func TestInstallTraeIDEMCPConfig(t *testing.T) {
	profileDir := t.TempDir()
	userDir := t.TempDir()
	mcpPath := filepath.Join(userDir, "mcp.json")
	const origMCP = "{\n  \"mcpServers\": {\n    \"LarkDocs\": {\n      \"command\": \"npx\",\n      \"args\": [\"-y\", \"lark-docs\"]\n    }\n  }\n}\n"
	writeConfig(t, mcpPath, origMCP)

	opts := InstallOptions{
		Host:          HostTraeIDE,
		ProfileDir:    profileDir,
		BinaryPath:    "/Applications/Memlane.app/Contents/MacOS/Memlane",
		GatewayURL:    "http://127.0.0.1:18777",
		KeyFile:       "/tmp/trae_ide.token",
		MCPConfigPath: mcpPath,
	}
	preview, err := InstallHostConfig(opts)
	if err != nil || preview.Blocked || preview.Applied || len(preview.Previews) != 2 {
		t.Fatalf("preview failed: %+v %v", preview, err)
	}
	if readConfig(t, mcpPath) != origMCP {
		t.Fatal("preview mutated mcp.json")
	}

	opts.Apply = true
	res, err := InstallHostConfig(opts)
	if err != nil || !res.Applied || len(res.Previews) != 2 {
		t.Fatalf("apply failed: %+v %v", res, err)
	}
	if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
		t.Fatalf("repeat not idempotent: %+v %v", repeat, err)
	}
	doc, err := agents.ParseJSONC([]byte(readConfig(t, mcpPath)))
	if err != nil {
		t.Fatal(err)
	}
	servers := doc["mcpServers"].(object)
	if servers["LarkDocs"] == nil {
		t.Fatalf("unrelated LarkDocs server lost: %+v", servers)
	}
	memlane := servers["memlane"].(object)
	if memlane["command"] != opts.BinaryPath || memlane["_memlane_managed"] != marker {
		t.Fatalf("unexpected trae_ide mcp entry: %+v", memlane)
	}

	// Third-party cognee MCP entry in TRAE CN User/mcp.json blocks without mutating files.
	const conflictMCP = `{"mcpServers":{"cognee":{"command":"external-cognee"}}}`
	writeConfig(t, mcpPath, conflictMCP)
	blocked, err := InstallHostConfig(opts)
	if !errors.Is(err, ErrConflictBlocked) || !blocked.Blocked || blocked.Applied {
		t.Fatalf("expected ErrConflictBlocked, got %+v %v", blocked, err)
	}
	if readConfig(t, mcpPath) != conflictMCP {
		t.Fatal("blocked install mutated mcp.json")
	}

	// Uninstall removes only managed memlane entry while keeping LarkDocs.
	writeConfig(t, mcpPath, origMCP)
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	afterUninstall := readConfig(t, mcpPath)
	if !strings.Contains(afterUninstall, "LarkDocs") || strings.Contains(afterUninstall, marker) || strings.Contains(afterUninstall, `"memlane"`) {
		t.Fatalf("unexpected mcp.json after uninstall: %s", afterUninstall)
	}
}

func TestManagedHooksPreserveMixedGroups(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX, HostAntigravity} {
		t.Run(host, func(t *testing.T) {
			profile := t.TempDir()
			path := filepath.Join(profile, "hooks.json")
			if host == HostTraeX {
				// Exercise the active file. Legacy root cleanup is covered by the contract tests.
				cli := filepath.Join(profile, "cli")
				if err := os.Mkdir(cli, 0o700); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(cli, "hooks.json")
			}
			old := "'/old path/Memlane' hook " + host + " Stop --gateway-url 'http://localhost:18789' --key-file '/old key'"
			opts := InstallOptions{
				Host: host, ProfileDir: profile, BinaryPath: "/new's path/Memlane",
				GatewayURL: "http://127.0.0.1:18790", KeyFile: "/new's key/file", Apply: true,
			}
			groupMarker := `"_memlane_managed":"memlane-hook",`
			key := "hooks"
			if host == HostAntigravity {
				key = "memlane"
			}
			writeConfig(t, path, fmt.Sprintf(`{%q:{
				"Stop":[
					{%s"matcher":"user-scope","description":"keep group","hooks":[
						{"type":"command","command":"echo memlane hook --gateway-url here --key-file here","timeout":8},
						{"type":"command","command":%q,"timeout":17},
						{"type":"command","command":"/other/binary hook %s Stop --gateway-url http://localhost:18789 --key-file /old.key"},
						{"type":"command","command":"/other/binary hook %s Stop --gateway-url http://localhost:18789 --key-file /old.key","_memlane_managed":"memlane-hook"},
						{"type":"command","command":%q,"_memlane_managed":"memlane-hook"}
					]},
					{"matcher":"keep empty","hooks":[]}
				]
			}}`, key, groupMarker, old, host, host, old+"; echo keep-custom"))
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			first := readConfig(t, path)
			if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 || readConfig(t, path) != first {
				t.Fatalf("repeat install changed configuration: %+v, %v", repeat, err)
			}
			doc, err := agents.ParseJSONC([]byte(first))
			if err != nil {
				t.Fatal(err)
			}
			edited := doc[key].(object)[Stop].([]any)[0].(object)
			rows := edited["hooks"].([]any)
			command := rows[1].(object)
			want := "'/new'\"'\"'s path/Memlane' hook " + host + " Stop"
			if command["command"] != want || command["timeout"] != float64(17) {
				t.Fatalf("installation did not update the matched command in place: %+v", rows)
			}

			preview := opts
			preview.Apply = false
			for _, options := range []InstallOptions{preview, opts, opts} {
				result, err := UninstallHostConfig(options)
				if err != nil || !slices.Equal(result.RetainedHooks, []RetainedHook{{Path: path, Event: Stop}}) {
					t.Fatalf("retained hooks: %+v, %v", result.RetainedHooks, err)
				}
				if !options.Apply && readConfig(t, path) != first {
					t.Fatal("preview modified configuration")
				}
			}
			after, err := agents.ParseJSONC([]byte(readConfig(t, path)))
			if err != nil {
				t.Fatal(err)
			}
			expected := doc[key].(object)[Stop].([]any)
			edited["hooks"] = []any{rows[0], rows[2], rows[3], rows[4]}
			delete(edited, "_memlane_managed")
			if !reflect.DeepEqual(after, object{key: object{Stop: expected}}) {
				t.Fatalf("uninstall altered unrelated rows or attributes: %+v", after)
			}
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatalf("reinstall after uninstall: %v", err)
			}
			again, err := agents.ParseJSONC([]byte(readConfig(t, path)))
			if err != nil {
				t.Fatal(err)
			}
			reinstalled := again[key].(object)[Stop].([]any)
			if len(reinstalled) != len(expected)+1 || !reflect.DeepEqual(reinstalled[:len(expected)], expected) {
				t.Fatalf("reinstall changed the user rows or failed to add a Memlane row: %+v", reinstalled)
			}
			ownRow := reinstalled[len(expected)].(object)
			if children, grouped := ownRow["hooks"].([]any); grouped {
				ownRow = children[0].(object)
			}
			if ownRow["command"] != want {
				t.Fatalf("reinstall did not restore the Memlane command: %+v", ownRow)
			}
		})
	}
}

func TestPiInstallRefusesExistingUnknownCodeAndUninstallPreservesIt(t *testing.T) {
	opts := InstallOptions{Host: HostPi, ProfileDir: t.TempDir(), GatewayURL: "http://127.0.0.1:18790", KeyFile: "/key", Apply: true}
	dir := filepath.Join(opts.ProfileDir, "extensions", "memlane-cognee")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "index.ts")
	unknown := "// locally modified Pi extension"
	writeConfig(t, index, unknown)
	if _, err := InstallHostConfig(opts); err == nil {
		t.Fatal("install accepted an unowned index")
	}
	for _, name := range []string{"tools.ts", "LICENSE.pi-cognee", "host-binding.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("conflict wrote companion file %s: %v", name, err)
		}
	}
	binding := filepath.Join(dir, "host-binding.json")
	writeConfig(t, binding, `{"managed_by":"memlane","gateway_url":"http://127.0.0.1:18790","token_file":"/key"}`)
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	if got := readConfig(t, index); got != unknown {
		t.Fatalf("uninstall changed unowned code: %q", got)
	}
	if _, err := os.Stat(binding); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed binding survived uninstall: %v", err)
	}
}

func TestPiUninstallPreservesUserOwnedExtensionsAndTheirCompanions(t *testing.T) {
	for _, tc := range []struct {
		name, file, content string
		keepBinding         bool
	}{
		{
			name: "explicit third-party binding", file: "host-binding.json",
			content: `{"managed_by":"local-owner","gateway_url":"http://127.0.0.1:18790","token_file":"/local-key"}`, keepBinding: true,
		},
		{name: "custom index uses the bundled tools", file: "index.ts", content: `import "./tools.ts"`},
		{name: "alternate entry point uses the same companion files", file: "index.js", content: `import "./tools.ts"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := InstallOptions{Host: HostPi, ProfileDir: t.TempDir(), GatewayURL: "http://127.0.0.1:18790", KeyFile: "/key", Apply: true}
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(opts.ProfileDir, "extensions", "memlane-cognee")
			writeConfig(t, filepath.Join(dir, tc.file), tc.content)
			want := map[string]string{}
			for _, name := range []string{"index.ts", "tools.ts", "LICENSE.pi-cognee", tc.file} {
				want[name] = readConfig(t, filepath.Join(dir, name))
			}
			opts.Apply = false
			preview, err := UninstallHostConfig(opts)
			if err != nil {
				t.Fatal(err)
			}
			var removalNames []string
			for _, change := range preview.Previews {
				removalNames = append(removalNames, filepath.Base(change.Path))
			}
			var wantRemovals []string
			if !tc.keepBinding {
				wantRemovals = []string{"host-binding.json"}
			}
			if !slices.Equal(removalNames, wantRemovals) {
				t.Errorf("uninstall preview removals = %v, want %v", removalNames, wantRemovals)
			}
			opts.Apply = true
			if _, err := UninstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			for name, original := range want {
				if got := readConfig(t, filepath.Join(dir, name)); got != original {
					t.Errorf("uninstall changed the user's %s", name)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "host-binding.json")); !tc.keepBinding && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("owned binding survived uninstall: %v", err)
			}
		})
	}
}

func TestStandaloneLegacyHookMigrationAndUninstall(t *testing.T) {
	for _, migrate := range []bool{true, false} {
		t.Run(fmt.Sprintf("migrate=%v", migrate), func(t *testing.T) {
			profile := t.TempDir()
			path := filepath.Join(profile, "hooks.json")
			writeConfig(t, path, `{"hooks":{"Stop":[{"matcher":"keep","_memlane_managed":"memlane-hook","hooks":[
				{"type":"command","command":"/old/bin/memlane-hook codex Stop","timeout":12},
				{"type":"command","command":"echo \"memlane-hook\""},
				{"type":"command","command":"/usr/local/bin/my-tool --memlane-hook"}
			]}]}}`)
			configPath := filepath.Join(profile, "config.toml")
			writeConfig(t, configPath, fmt.Sprintf("[hooks.state.%q]\nenabled = true\n", path+":stop:0:1"))
			host := agents.DetectedHost{Kind: HostCodex, ProfileDir: profile}
			policy := agents.ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}}
			opts := InstallOptions{Host: HostCodex, ProfileDir: profile, BinaryPath: "/new/Memlane",
				GatewayURL: "http://localhost:18174", KeyFile: "/new/key", Apply: true}
			checkTrust := func(want int) {
				t.Helper()
				if got := agents.HasManagedHostHooks(HostCodex, profile, nil); got != (want > 0) {
					t.Fatalf("HasManagedHostHooks = %v with %d expected managed", got, want)
				}
				report := agents.ProbeHostHookTrust(t.Context(), HostCodex, "", profile, nil)
				if report.TotalManaged != want || report.NeedsTrust() != (want > 0) {
					t.Fatalf("trust report: %+v", report)
				}
			}
			checkTrust(1)
			if migrate {
				if _, err := InstallHostConfig(opts); err != nil {
					t.Fatal(err)
				}
				doc, err := agents.ParseJSONC([]byte(readConfig(t, path)))
				if err != nil {
					t.Fatal(err)
				}
				row := doc["hooks"].(object)[Stop].([]any)[0].(object)["hooks"].([]any)[0].(object)
				if row["command"] != "'/new/Memlane' hook codex Stop" ||
					row["statusMessage"] != "Memlane · 保存本轮对话" ||
					row["timeout"] != float64(12) {
					t.Fatalf("legacy handler not migrated in place: %+v", row)
				}
				checkTrust(7)
			}
			if result, err := UninstallHostConfig(opts); err != nil || len(result.RetainedHooks) != 0 {
				t.Fatalf("uninstall: %+v, %v", result, err)
			}
			doc, err := agents.ParseJSONC([]byte(readConfig(t, path)))
			if err != nil {
				t.Fatal(err)
			}
			group := doc["hooks"].(object)[Stop].([]any)[0].(object)
			want := object{"matcher": "keep", "hooks": []any{
				object{"type": "command", "command": `echo "memlane-hook"`},
				object{"type": "command", "command": "/usr/local/bin/my-tool --memlane-hook"},
			}}
			if !reflect.DeepEqual(group, want) {
				t.Fatalf("unexpected remaining handlers: %+v", group)
			}
			checkTrust(0)
			report, err := agents.ScanHostConflicts(host, policy)
			if err != nil || report.Blocked || len(report.ManagedLegacy) != 0 || report.UnrelatedCount != 2 {
				t.Fatalf("uninstall conflict report: %+v, %v", report, err)
			}
		})
	}
}

func TestUninstallReportsRetainedModifiedStandaloneLegacyHook(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	const original = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/bin/memlane-hook codex Stop; echo keep"}]}]}}`
	writeConfig(t, path, original)

	result, err := UninstallHostConfig(InstallOptions{Host: HostCodex, ProfileDir: profile, Apply: true})
	if err != nil || !slices.Equal(result.RetainedHooks, []RetainedHook{{Path: path, Event: Stop}}) {
		t.Fatalf("retained hooks: %+v, %v", result.RetainedHooks, err)
	}
	if got := readConfig(t, path); got != original {
		t.Fatalf("uninstall changed the retained hook: %s", got)
	}
}

func TestAntigravityMovesFlatManagedHooksIntoNamedGroup(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	writeConfig(t, path, `{
		"Stop":[
			{"type":"command","command":"/old/memlane-hook Stop"},
			{"type":"command","command":"echo keep flat"}
		],
		"hooks":{"Stop":[{"type":"command","command":"/old/memlane-hook antigravity Stop"}]},
		"memlane":{"Stop":[{"type":"command","command":"echo keep named"}]}
	}`)
	opts := InstallOptions{Host: HostAntigravity, ProfileDir: profile, BinaryPath: "/bin/memlane",
		GatewayURL: "http://localhost:18174", KeyFile: "/tmp/k", Apply: true}
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	installed := readConfig(t, path)
	if strings.Contains(installed, "/old/memlane-hook") || !strings.Contains(installed, "hook antigravity Stop") {
		t.Fatalf("flat/wrapped managed hook left behind: %s", installed)
	}
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	doc, err := agents.ParseJSONC([]byte(readConfig(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	want := object{
		Stop:      []any{object{"type": "command", "command": "echo keep flat"}},
		"memlane": object{Stop: []any{object{"type": "command", "command": "echo keep named"}}},
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("uninstall changed user handlers: %+v", doc)
	}
}

func TestV2InstallStatusMessageProfileAndEmptyBinaryUninstall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	customProfile := filepath.Join(root, "custom-codex")
	if err := os.MkdirAll(customProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(root, "agent.token")
	if err := os.WriteFile(keyFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := InstallOptions{
		Host:       HostCodex,
		ProfileDir: customProfile,
		HomeDir:    home,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
		GatewayURL: "http://127.0.0.1:18790",
		KeyFile:    keyFile,
		Apply:      true,
	}
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatalf("InstallHostConfig codex custom profile: %v", err)
	}
	_, canonicalProfile := CanonicalHookProfileKey(customProfile)
	hooksRaw := readConfig(t, filepath.Join(customProfile, "hooks.json"))
	doc, err := agents.ParseJSONC([]byte(hooksRaw))
	if err != nil {
		t.Fatal(err)
	}
	hooksMap := doc["hooks"].(object)
	wantStatus := map[string]string{
		SessionStart:       "Memlane · 会话恢复",
		UserPromptSubmit:   "Memlane · 记忆召回",
		PostToolUse:        "Memlane · 记录工具调用",
		PostToolUseFailure: "Memlane · 记录工具失败",
		Stop:               "Memlane · 保存本轮对话",
		PreCompact:         "Memlane · 压缩前锚定记忆",
		SessionEnd:         "Memlane · 会话结束整理",
	}
	for ev, wantMsg := range wantStatus {
		row := hooksMap[ev].([]any)[0].(object)["hooks"].([]any)[0].(object)
		wantCmd := "'/Applications/Memlane.app/Contents/MacOS/Memlane' hook codex " + ev + " --profile " + shellWord(canonicalProfile)
		if row["command"] != wantCmd {
			t.Fatalf("%s command = %q, want %q", ev, row["command"], wantCmd)
		}
		if row["statusMessage"] != wantMsg {
			t.Fatalf("%s statusMessage = %v, want %q", ev, row["statusMessage"], wantMsg)
		}
	}

	// Uninstall with BinaryPath == "" must still cleanly remove all V2 managed hooks.
	uninstOpts := InstallOptions{
		Host:       HostCodex,
		ProfileDir: customProfile,
		Apply:      true,
	}
	res, err := UninstallHostConfig(uninstOpts)
	if err != nil || len(res.RetainedHooks) != 0 {
		t.Fatalf("UninstallHostConfig(BinaryPath=\"\"): res=%+v err=%v", res, err)
	}
	afterDoc, err := agents.ParseJSONC([]byte(readConfig(t, filepath.Join(customProfile, "hooks.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if afterHooks, _ := afterDoc["hooks"].(object); len(afterHooks) != 0 {
		t.Fatalf("expected all codex hooks removed, got %+v", afterHooks)
	}

	// Antigravity and TraeIDE must NOT write statusMessage.
	for _, host := range []string{HostAntigravity, HostTraeIDE} {
		p := filepath.Join(root, host+"-profile")
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := InstallHostConfig(InstallOptions{
			Host:       host,
			ProfileDir: p,
			BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
			GatewayURL: "http://127.0.0.1:18790",
			KeyFile:    keyFile,
			Apply:      true,
		}); err != nil {
			t.Fatalf("InstallHostConfig(%s): %v", host, err)
		}
		raw := readConfig(t, filepath.Join(p, "hooks.json"))
		if strings.Contains(raw, "statusMessage") {
			t.Fatalf("%s hooks.json must not contain statusMessage: %s", host, raw)
		}
	}
}
