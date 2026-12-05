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

func reject(t *testing.T, failed bool, format string, values ...any) {
	t.Helper()
	if failed {
		t.Fatalf(format, values...)
	}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type checkedResult[T any] struct {
	value T
	err   error
}

func requireResult[T any](value T, err error) checkedResult[T] {
	return checkedResult[T]{value, err}
}

func (result checkedResult[T]) ok(t *testing.T) T {
	t.Helper()
	requireOK(t, result.err)
	return result.value
}

func writeConfig(t *testing.T, path, value string) {
	t.Helper()
	requireOK(t, os.WriteFile(path, []byte(value), 0o600))
}

func readConfig(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	requireOK(t, err)
	return string(b)
}

func expectMissingFile(t *testing.T, stat func(string) (os.FileInfo, error), path string) {
	t.Helper()
	_, err := stat(path)
	reject(t, !errors.Is(err, os.ErrNotExist), "%s should be absent: %v", path, err)
}

func expectFileContent(t *testing.T, path, want string) {
	t.Helper()
	if got := readConfig(t, path); got != want {
		t.Fatalf("%s: got %q, want %q", path, got, want)
	}
}

func expectUnchangedInstall(t *testing.T, opts InstallOptions) {
	t.Helper()
	repeat := requireResult(InstallHostConfig(opts)).ok(t)
	reject(t, len(repeat.Previews) != 0, "repeat install produced edits: %+v", repeat.Previews)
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
			reject(t, err != nil || len(preview.Previews) != want || preview.Applied, "%+v %v", preview, err)
			for _, p := range preview.Previews {
				expectMissingFile(t, os.Stat, p.Path)
			}
			opts.Apply = true
			result, err := InstallHostConfig(opts)
			reject(t, err != nil || !result.Applied, "%+v %v", result, err)
			expectUnchangedInstall(t, opts)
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
				requireResult(UninstallHostConfig(opts)).ok(t)
				for _, name := range []string{"host-binding.json", "index.ts", "tools.ts", "LICENSE.pi-cognee"} {
					expectMissingFile(t, os.Stat, filepath.Join(directory, name))
				}
				return
			}
			hooksPath := filepath.Join(opts.ProfileDir, "hooks.json")
			if host == HostTraeX {
				hooksPath = filepath.Join(opts.ProfileDir, "cli", "hooks.json")
				expectMissingFile(t, os.Stat, filepath.Join(opts.ProfileDir, "hooks.json"))
			}
			raw := readConfig(t, hooksPath)
			data, err := agents.ParseJSONC([]byte(raw))
			requireOK(t, err)
			if host == HostAntigravity {
				if _, hasLegacy := data["hooks"]; hasLegacy {
					t.Fatalf("antigravity hooks.json must use top-level named hooks, got: %s", raw)
				}
				memlane, ok := data["memlane"].(object)
				reject(t, !ok || len(memlane) != 4, "expected 4 events in antigravity memlane hook, got: %s", raw)
				for _, flat := range []string{SessionStart, PreInvocation, Stop} {
					rows, ok := memlane[flat].([]any)
					reject(t, !ok || len(rows) != 1, "expected flat array for %s, got: %s", flat, raw)
					handler, ok := rows[0].(object)
					reject(t, !ok || handler["type"] != "command" || !strings.Contains(stringField(handler, "command"), "hook antigravity "+flat), "unexpected %s handler: %+v", flat, rows[0])
				}
				postRows, ok := memlane[PostToolUse].([]any)
				reject(t, !ok || len(postRows) != 1, "expected grouped array for PostToolUse, got: %s", raw)
				postGroup, ok := postRows[0].(object)
				reject(t, !ok || postGroup["matcher"] != "*", "expected matcher '*' for PostToolUse, got: %+v", postRows[0])
				nested, ok := postGroup["hooks"].([]any)
				reject(t, !ok || len(nested) != 1 || !strings.Contains(stringField(nested[0].(object), "command"), "hook antigravity PostToolUse"), "unexpected PostToolUse nested hooks: %+v", postGroup["hooks"])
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
				reject(t, len(hooks) != len(wantEvents), "host %s: got %d events (%v), want %d (%v)\n%s", host, len(hooks), hooks, len(wantEvents), wantEvents, raw)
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
			requireResult(UninstallHostConfig(opts)).ok(t)
			afterUninstall := readConfig(t, hooksPath)
			reject(t, strings.Contains(afterUninstall, marker) || strings.Contains(afterUninstall, "hook "+host+" ") || strings.Contains(afterUninstall, PreCompact), "hook remains after uninstall: %s", afterUninstall)
			if host == HostTraeX {
				expectMissingFile(t, os.Stat, filepath.Join(opts.ProfileDir, "hooks.json"))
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
	reject(t, !errors.Is(err, ErrConflictBlocked) || !result.Blocked || result.Conflicts == nil || len(result.Conflicts.ThirdPartyConflicts) == 0, "%+v %v", result, err)
	reject(t, readConfig(t, toml) != userConfig+legacyConfig+foreignConfig || readConfig(t, hooksPath) != originalHooks, "blocked install wrote configuration")

	writeConfig(t, toml, userConfig+legacyConfig)
	opts.Apply = false
	result, err = InstallHostConfig(opts)
	reject(t, err != nil || len(result.Conflicts.ManagedLegacy) < 2 || result.Conflicts.UnrelatedCount == 0, "%+v %v", result, err)
	reject(t, readConfig(t, toml) != userConfig+legacyConfig, "preview changed TOML")
	opts.Apply = true
	requireResult(InstallHostConfig(opts)).ok(t)
	installed := readConfig(t, toml)
	installedDoc, err := agents.ParseTOML([]byte(installed))
	requireOK(t, err)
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
	requireResult(InstallHostConfig(opts)).ok(t)
	upgraded := readConfig(t, toml)
	upgradedDoc, err := agents.ParseTOML([]byte(upgraded))
	requireOK(t, err)
	upgradedMemlane := upgradedDoc["mcp_servers"].(object)["memlane"].(object)
	reject(t,
		strings.Contains(upgraded, "bearer_token_file") || strings.Contains(upgraded, "http://127.0.0.1:9123/mcp") ||
			upgradedMemlane["command"] != "/bin/memlane" || !strings.Contains(upgraded, `"mcp"`),
		"legacy HTTP MCP entry did not upgrade cleanly to stdio:\n%s", upgraded)
	expectUnchangedInstall(t, opts)

	writeConfig(t, toml, upgraded+foreignConfig)
	requireResult(UninstallHostConfig(opts)).ok(t)
	if got := readConfig(t, toml); !strings.Contains(got, userConfig) || !strings.Contains(got, foreignConfig) || strings.Contains(got, marker) || strings.Contains(got, "bearer_token_file") || strings.Contains(got, "/bin/memlane") {
		t.Fatal(got)
	}
	if got := readConfig(t, hooksPath); !strings.Contains(got, "echo keep") || strings.Contains(got, marker) {
		t.Fatal(got)
	}
}

func agyInstallOptions(profile string) InstallOptions {
	return InstallOptions{Host: HostAntigravity, ProfileDir: profile, BinaryPath: "/bin/memlane",
		GatewayURL: "http://127.0.0.1:18777", KeyFile: "/tmp/k", Apply: true}
}

func TestInstallAntigravityMigration(t *testing.T) {
	t.Run("zero-byte mcp and legacy plugin dir disabled in config.json", func(t *testing.T) {
		dir := t.TempDir()
		mcpPath := filepath.Join(dir, "mcp_config.json")
		cfgPath := filepath.Join(dir, "config.json")
		hooksPath := filepath.Join(dir, "hooks.json")
		pluginDir := filepath.Join(dir, "plugins", "memlane-cognee")
		requireOK(t, os.MkdirAll(pluginDir, 0o700))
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
		reject(t, err != nil || preview.Blocked || preview.Applied || len(preview.Previews) != 3, "preview: %+v %v", preview, err)
		reject(t, readConfig(t, mcpPath) != "" || readConfig(t, cfgPath) != origCfg, "preview mutated files")

		opts.Apply = true
		res, err := InstallHostConfig(opts)
		reject(t, err != nil || !res.Applied || len(res.Previews) != 3, "apply: %+v %v", res, err)
		// Idempotent reinstall produces zero previews.
		expectUnchangedInstall(t, opts)
		cfgDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, cfgPath)))).ok(t)
		plugins := cfgDoc["plugins"].(object)
		reject(t, plugins["memlane-cognee"].(object)["enabled"] != false, "legacy plugin not disabled: %+v", plugins)
		reject(t, plugins["swarm"].(object)["enabled"] != true || cfgDoc["theme"] != "dark", "unrelated config altered: %+v", cfgDoc)
		mcpDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, mcpPath)))).ok(t)
		memlaneMCP, ok := mcpDoc["mcpServers"].(object)["memlane"].(object)
		reject(t, !ok || memlaneMCP["command"] != opts.BinaryPath || memlaneMCP["serverUrl"] != nil, "mcp_config not populated with stdio bridge: %+v", mcpDoc)
		hooksDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, hooksPath)))).ok(t)
		reject(t, hooksDoc["memlane"] == nil || hooksDoc["hooks"] != nil, "unexpected hooks.json: %+v", hooksDoc)

		// Uninstall removes hooks & mcp entry but does NOT re-enable the legacy plugin.
		requireResult(UninstallHostConfig(opts)).ok(t)
		afterCfg := requireResult(agents.ParseJSONC([]byte(readConfig(t, cfgPath)))).ok(t)
		reject(t, afterCfg["plugins"].(object)["memlane-cognee"].(object)["enabled"] != false, "uninstall re-enabled legacy plugin: %+v", afterCfg)
	})

	t.Run("legacy plugin dir without config.json creates disabled entry", func(t *testing.T) {
		dir := t.TempDir()
		pluginDir := filepath.Join(dir, "plugins", "memlane-cognee")
		requireOK(t, os.MkdirAll(pluginDir, 0o700))
		writeConfig(t, filepath.Join(pluginDir, "plugin.json"), `{"name":"memlane-cognee"}`)
		opts := agyInstallOptions(dir)
		requireResult(InstallHostConfig(opts)).ok(t)
		cfgDoc, err := agents.ParseJSONC([]byte(readConfig(t, filepath.Join(dir, "config.json"))))
		reject(t, err != nil || cfgDoc["plugins"].(object)["memlane-cognee"].(object)["enabled"] != false, "expected disabled entry in created config.json: %+v %v", cfgDoc, err)
		expectUnchangedInstall(t, opts)
	})

	t.Run("stale config.json entry without plugin dir is deleted", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		writeConfig(t, cfgPath, `{"plugins":{"memlane-cognee":{"enabled":true},"swarm":{"enabled":true}}}`)
		opts := agyInstallOptions(dir)
		requireResult(InstallHostConfig(opts)).ok(t)
		cfgDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, cfgPath)))).ok(t)
		plugins := cfgDoc["plugins"].(object)
		if _, exists := plugins["memlane-cognee"]; exists {
			t.Fatalf("stale memlane-cognee remained: %+v", plugins)
		}
		reject(t, plugins["swarm"].(object)["enabled"] != true, "swarm plugin lost: %+v", plugins)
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
		opts := agyInstallOptions(dir)
		requireResult(InstallHostConfig(opts)).ok(t)
		doc := requireResult(agents.ParseJSONC([]byte(readConfig(t, hooksPath)))).ok(t)
		reject(t, doc["hooks"] != nil || doc["memlane-cognee"] != nil || doc["memlane"] == nil || doc["lint-checker"] == nil, "unexpected migrated hooks.json: %+v", doc)
		requireResult(UninstallHostConfig(opts)).ok(t)
		afterDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, hooksPath)))).ok(t)
		reject(t, afterDoc["memlane"] != nil || afterDoc["lint-checker"] == nil, "unexpected hooks.json after uninstall: %+v", afterDoc)
	})

	t.Run("coexists with an unmanaged memlane named group", func(t *testing.T) {
		dir := t.TempDir()
		hooksPath := filepath.Join(dir, "hooks.json")
		const orig = `{"memlane":{"Stop":[{"type":"command","command":"echo user-owned"}]}}`
		writeConfig(t, hooksPath, orig)
		opts := agyInstallOptions(dir)
		requireResult(InstallHostConfig(opts)).ok(t)
		installed := readConfig(t, hooksPath)
		reject(t, !strings.Contains(installed, "echo user-owned") || !strings.Contains(installed, "hook antigravity Stop"), "install did not preserve the unmanaged command alongside Memlane: %s", installed)
		requireResult(UninstallHostConfig(opts)).ok(t)
		before, err := agents.ParseJSONC([]byte(orig))
		requireOK(t, err)
		after, err := agents.ParseJSONC([]byte(readConfig(t, hooksPath)))
		reject(t, err != nil || !reflect.DeepEqual(before, after), "uninstall modified unmanaged memlane hook: %+v, %v", after, err)
	})
}

func TestInstallPreCompactPreservesUserHook(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX} {
		t.Run(host, func(t *testing.T) {
			dir := t.TempDir()
			hooksPath := filepath.Join(dir, "hooks.json")
			if host == HostTraeX {
				hooksPath = filepath.Join(dir, "cli", "hooks.json")
				requireOK(t, os.MkdirAll(filepath.Dir(hooksPath), 0o700))
			}
			writeConfig(t, hooksPath, `{"hooks":{"PreCompact":[{"hooks":[{"type":"command","command":"echo user-precompact"}]}]}}`)
			opts := InstallOptions{
				Host: host, ProfileDir: dir,
				BinaryPath: "/bin/memlane", GatewayURL: "http://127.0.0.1:18790", KeyFile: "/tmp/agent.key",
				Apply: true,
			}
			requireResult(InstallHostConfig(opts)).ok(t)
			installed := readConfig(t, hooksPath)
			reject(t, !strings.Contains(installed, "echo user-precompact") || !strings.Contains(installed, "hook "+host+" "+PreCompact), "unexpected PreCompact hooks after install: %s", installed)
			requireResult(UninstallHostConfig(opts)).ok(t)
			uninstalled := readConfig(t, hooksPath)
			reject(t, !strings.Contains(uninstalled, "echo user-precompact") || strings.Contains(uninstalled, "hook "+host+" "+PreCompact) || strings.Contains(uninstalled, marker), "unexpected PreCompact hooks after uninstall: %s", uninstalled)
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
		reject(t, err != nil || !res.Applied || len(res.Previews) != 2, "expected only cli/hooks.json and traecli.toml previews, got %+v %v", res, err)
		reject(t, readConfig(t, legacyHooksPath) != thirdPartyOnly, "third-party-only deprecated hooks.json was modified")
	})

	t.Run("third-party cognee conflict in cli/hooks.json blocks without mutating files", func(t *testing.T) {
		dir := t.TempDir()
		cliHooksPath := filepath.Join(dir, "cli", "hooks.json")
		legacyHooksPath := filepath.Join(dir, "hooks.json")
		requireOK(t, os.MkdirAll(filepath.Dir(cliHooksPath), 0o700))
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
		reject(t, !errors.Is(err, ErrConflictBlocked) || !res.Blocked || res.Applied, "expected ErrConflictBlocked, got %+v %v", res, err)
		reject(t, readConfig(t, cliHooksPath) != conflictCLI || readConfig(t, legacyHooksPath) != legacyHooks, "blocked install mutated traex hook files")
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
	reject(t, err != nil || preview.Blocked || preview.Applied || len(preview.Previews) != 2, "preview failed: %+v %v", preview, err)
	reject(t, readConfig(t, mcpPath) != origMCP, "preview mutated mcp.json")

	opts.Apply = true
	res, err := InstallHostConfig(opts)
	reject(t, err != nil || !res.Applied || len(res.Previews) != 2, "apply failed: %+v %v", res, err)
	expectUnchangedInstall(t, opts)
	doc := requireResult(agents.ParseJSONC([]byte(readConfig(t, mcpPath)))).ok(t)
	servers := doc["mcpServers"].(object)
	reject(t, servers["LarkDocs"] == nil, "unrelated LarkDocs server lost: %+v", servers)
	memlane := servers["memlane"].(object)
	reject(t, memlane["command"] != opts.BinaryPath || memlane["_memlane_managed"] != marker, "unexpected trae_ide mcp entry: %+v", memlane)

	// Third-party cognee MCP entry in TRAE CN User/mcp.json blocks without mutating files.
	const conflictMCP = `{"mcpServers":{"cognee":{"command":"external-cognee"}}}`
	writeConfig(t, mcpPath, conflictMCP)
	blocked, err := InstallHostConfig(opts)
	reject(t, !errors.Is(err, ErrConflictBlocked) || !blocked.Blocked || blocked.Applied, "expected ErrConflictBlocked, got %+v %v", blocked, err)
	reject(t, readConfig(t, mcpPath) != conflictMCP, "blocked install mutated mcp.json")

	// Uninstall removes only managed memlane entry while keeping LarkDocs.
	writeConfig(t, mcpPath, origMCP)
	requireResult(InstallHostConfig(opts)).ok(t)
	requireResult(UninstallHostConfig(opts)).ok(t)
	afterUninstall := readConfig(t, mcpPath)
	reject(t, !strings.Contains(afterUninstall, "LarkDocs") || strings.Contains(afterUninstall, marker) || strings.Contains(afterUninstall, `"memlane"`), "unexpected mcp.json after uninstall: %s", afterUninstall)
}

func TestManagedHooksPreserveMixedGroups(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX, HostAntigravity} {
		t.Run(host, func(t *testing.T) {
			profile := t.TempDir()
			path := filepath.Join(profile, "hooks.json")
			if host == HostTraeX {
				// Exercise the active file. Legacy root cleanup is covered by the contract tests.
				cli := filepath.Join(profile, "cli")
				requireOK(t, os.Mkdir(cli, 0o700))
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
			requireResult(InstallHostConfig(opts)).ok(t)
			first := readConfig(t, path)
			if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 || readConfig(t, path) != first {
				t.Fatalf("repeat install changed configuration: %+v, %v", repeat, err)
			}
			doc, err := agents.ParseJSONC([]byte(first))
			requireOK(t, err)
			edited := doc[key].(object)[Stop].([]any)[0].(object)
			rows := edited["hooks"].([]any)
			command := rows[1].(object)
			want := "'/new'\"'\"'s path/Memlane' hook " + host + " Stop"
			reject(t, command["command"] != want || command["timeout"] != float64(17), "installation did not update the matched command in place: %+v", rows)

			preview := opts
			preview.Apply = false
			for _, options := range []InstallOptions{preview, opts, opts} {
				result, err := UninstallHostConfig(options)
				reject(t, err != nil || !slices.Equal(result.RetainedHooks, []RetainedHook{{Path: path, Event: Stop}}), "retained hooks: %+v, %v", result.RetainedHooks, err)
				reject(t, !options.Apply && readConfig(t, path) != first, "preview modified configuration")
			}
			after := requireResult(agents.ParseJSONC([]byte(readConfig(t, path)))).ok(t)
			expected := doc[key].(object)[Stop].([]any)
			edited["hooks"] = []any{rows[0], rows[2], rows[3], rows[4]}
			delete(edited, "_memlane_managed")
			reject(t, !reflect.DeepEqual(after, object{key: object{Stop: expected}}), "uninstall altered unrelated rows or attributes: %+v", after)
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatalf("reinstall after uninstall: %v", err)
			}
			again := requireResult(agents.ParseJSONC([]byte(readConfig(t, path)))).ok(t)
			reinstalled := again[key].(object)[Stop].([]any)
			reject(t, len(reinstalled) != len(expected)+1 || !reflect.DeepEqual(reinstalled[:len(expected)], expected), "reinstall changed the user rows or failed to add a Memlane row: %+v", reinstalled)
			ownRow := reinstalled[len(expected)].(object)
			if children, grouped := ownRow["hooks"].([]any); grouped {
				ownRow = children[0].(object)
			}
			reject(t, ownRow["command"] != want, "reinstall did not restore the Memlane command: %+v", ownRow)
		})
	}
}

func TestPiInstallRefusesExistingUnknownCodeAndUninstallPreservesIt(t *testing.T) {
	opts := InstallOptions{Host: HostPi, ProfileDir: t.TempDir(), GatewayURL: "http://127.0.0.1:18790", KeyFile: "/key", Apply: true}
	dir := filepath.Join(opts.ProfileDir, "extensions", "memlane-cognee")
	requireOK(t, os.MkdirAll(dir, 0o700))
	index := filepath.Join(dir, "index.ts")
	unknown := "// locally modified Pi extension"
	writeConfig(t, index, unknown)
	if _, err := InstallHostConfig(opts); err == nil {
		t.Fatal("install accepted an unowned index")
	}
	for _, name := range []string{"tools.ts", "LICENSE.pi-cognee", "host-binding.json"} {
		expectMissingFile(t, os.Stat, filepath.Join(dir, name))
	}
	binding := filepath.Join(dir, "host-binding.json")
	writeConfig(t, binding, `{"managed_by":"memlane","gateway_url":"http://127.0.0.1:18790","token_file":"/key"}`)
	requireResult(UninstallHostConfig(opts)).ok(t)
	expectFileContent(t, index, unknown)
	expectMissingFile(t, os.Stat, binding)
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
			requireResult(InstallHostConfig(opts)).ok(t)
			dir := filepath.Join(opts.ProfileDir, "extensions", "memlane-cognee")
			writeConfig(t, filepath.Join(dir, tc.file), tc.content)
			want := map[string]string{}
			for _, name := range []string{"index.ts", "tools.ts", "LICENSE.pi-cognee", tc.file} {
				want[name] = readConfig(t, filepath.Join(dir, name))
			}
			opts.Apply = false
			preview, err := UninstallHostConfig(opts)
			requireOK(t, err)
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
			requireResult(UninstallHostConfig(opts)).ok(t)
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
				reject(t, report.TotalManaged != want || report.NeedsTrust() != (want > 0), "trust report: %+v", report)
			}
			checkTrust(1)
			if migrate {
				requireResult(InstallHostConfig(opts)).ok(t)
				doc := requireResult(agents.ParseJSONC([]byte(readConfig(t, path)))).ok(t)
				row := doc["hooks"].(object)[Stop].([]any)[0].(object)["hooks"].([]any)[0].(object)
				reject(t,
					row["command"] != "'/new/Memlane' hook codex Stop" ||
						row["statusMessage"] != "Memlane · 保存本轮对话" ||
						row["timeout"] != float64(12),
					"legacy handler not migrated in place: %+v", row)
				checkTrust(7)
			}
			if result, err := UninstallHostConfig(opts); err != nil || len(result.RetainedHooks) != 0 {
				t.Fatalf("uninstall: %+v, %v", result, err)
			}
			doc := requireResult(agents.ParseJSONC([]byte(readConfig(t, path)))).ok(t)
			group := doc["hooks"].(object)[Stop].([]any)[0].(object)
			want := object{"matcher": "keep", "hooks": []any{
				object{"type": "command", "command": `echo "memlane-hook"`},
				object{"type": "command", "command": "/usr/local/bin/my-tool --memlane-hook"},
			}}
			reject(t, !reflect.DeepEqual(group, want), "unexpected remaining handlers: %+v", group)
			checkTrust(0)
			report, err := agents.ScanHostConflicts(host, policy)
			reject(t, err != nil || report.Blocked || len(report.ManagedLegacy) != 0 || report.UnrelatedCount != 2, "uninstall conflict report: %+v, %v", report, err)
		})
	}
}

func TestUninstallReportsRetainedModifiedStandaloneLegacyHook(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	const original = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/bin/memlane-hook codex Stop; echo keep"}]}]}}`
	writeConfig(t, path, original)

	result, err := UninstallHostConfig(InstallOptions{Host: HostCodex, ProfileDir: profile, Apply: true})
	reject(t, err != nil || !slices.Equal(result.RetainedHooks, []RetainedHook{{Path: path, Event: Stop}}), "retained hooks: %+v, %v", result.RetainedHooks, err)
	expectFileContent(t, path, original)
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
	requireResult(InstallHostConfig(opts)).ok(t)
	installed := readConfig(t, path)
	reject(t, strings.Contains(installed, "/old/memlane-hook") || !strings.Contains(installed, "hook antigravity Stop"), "flat/wrapped managed hook left behind: %s", installed)
	requireResult(UninstallHostConfig(opts)).ok(t)
	doc := requireResult(agents.ParseJSONC([]byte(readConfig(t, path)))).ok(t)
	want := object{
		Stop:      []any{object{"type": "command", "command": "echo keep flat"}},
		"memlane": object{Stop: []any{object{"type": "command", "command": "echo keep named"}}},
	}
	reject(t, !reflect.DeepEqual(doc, want), "uninstall changed user handlers: %+v", doc)
}

func TestV2InstallStatusMessageProfileAndEmptyBinaryUninstall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	customProfile := filepath.Join(root, "custom-codex")
	requireOK(t, os.MkdirAll(customProfile, 0o700))
	keyFile := filepath.Join(root, "agent.token")
	requireOK(t, os.WriteFile(keyFile, []byte("tok\n"), 0o600))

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
	requireOK(t, err)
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
		reject(t, row["command"] != wantCmd, "%s command = %q, want %q", ev, row["command"], wantCmd)
		reject(t, row["statusMessage"] != wantMsg, "%s statusMessage = %v, want %q", ev, row["statusMessage"], wantMsg)
	}

	// Uninstall with BinaryPath == "" must still cleanly remove all V2 managed hooks.
	uninstOpts := InstallOptions{
		Host:       HostCodex,
		ProfileDir: customProfile,
		Apply:      true,
	}
	res, err := UninstallHostConfig(uninstOpts)
	reject(t, err != nil || len(res.RetainedHooks) != 0, "UninstallHostConfig(BinaryPath=\"\"): res=%+v err=%v", res, err)
	afterDoc := requireResult(agents.ParseJSONC([]byte(readConfig(t, filepath.Join(customProfile, "hooks.json"))))).ok(t)
	if afterHooks, _ := afterDoc["hooks"].(object); len(afterHooks) != 0 {
		t.Fatalf("expected all codex hooks removed, got %+v", afterHooks)
	}

	// Antigravity and TraeIDE must NOT write statusMessage.
	for _, host := range []string{HostAntigravity, HostTraeIDE} {
		p := filepath.Join(root, host+"-profile")
		requireOK(t, os.MkdirAll(p, 0o700))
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
		reject(t, strings.Contains(raw, "statusMessage"), "%s hooks.json must not contain statusMessage: %s", host, raw)
	}
}
