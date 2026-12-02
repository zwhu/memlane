package agents

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDisabledThirdPartyPluginsDoNotBlock(t *testing.T) {
	for _, test := range []struct {
		name, kind, config, template, active, inactive string
	}{
		{"codex-disabled", HostCodex, "config.toml", "[plugins.\"cognee@official\"]\n%s", "enabled = true\n", "enabled = false\n"},
		{"codex-missing-enabled", HostCodex, "config.toml", "[plugins.\"cognee@official\"]\n%s", "enabled = true\n", ""},
		{"traex-disabled", HostTraeX, "traecli.toml", "[plugins.\"cognee@official\"]\n%s", "enabled = true\n", "enabled = false\n"},
		{"claude-plugin", HostClaudeCode, "settings.json", `{"enabledPlugins":{"cognee@official":%s}}`, "true", "false"},
		{"antigravity-plugin", HostAntigravity, "config.json", `{"plugins":{"cognee":{"enabled":%s}}}`, "true", "false"},
		{"disabled-mcp", HostAntigravity, "mcp_config.json", `{"mcpServers":{"cognee":{"disabled":%s}}}`, "false", "true"},
		{"disabled-hook", HostClaudeCode, "settings.json", `{"hooks":{"PreToolUse":[{"hooks":[{"command":"cognee","disabled":%s}]}]}}`, "false", "true"},
		{"disabled-hook-group", HostClaudeCode, "hooks.json", `{"PreToolUse":[{"disabled":%s,"hooks":[{"command":"cognee"}]}]}`, "false", "true"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := DetectedHost{Kind: test.kind, ProfileDir: t.TempDir()}
			path := filepath.Join(host.ProfileDir, test.config)
			policy := ConflictPolicy{ConflictKeywords: []string{"cognee"}}

			putFile(t, path, fmt.Sprintf(test.template, test.active), 0o600)
			report, err := ScanHostConflicts(host, policy)
			if err != nil || !report.Blocked || len(report.ThirdPartyConflicts) != 1 {
				t.Fatalf("active entry: report %+v, error %v", report, err)
			}

			putFile(t, path, fmt.Sprintf(test.template, test.inactive), 0o600)
			report, err = ScanHostConflicts(host, policy)
			if err != nil || report.Blocked || len(report.ThirdPartyConflicts) != 0 {
				t.Fatalf("disabled entry: report %+v, error %v", report, err)
			}
		})
	}
}

func TestDisableThirdPartyConflictsRejectsStaleConfig(t *testing.T) {
	for _, test := range []struct {
		name, kind, config, original, edited string
	}{
		{"toml", HostCodex, "config.toml",
			"[plugins.\"cognee@official\"]\nenabled = true\n",
			"# keep this unrelated edit\n[plugins.\"cognee@official\"]\nenabled = true\n"},
		{"json", HostClaudeCode, "settings.json",
			`{"enabledPlugins":{"cognee@official":true}}`,
			`{"enabledPlugins":{"cognee@official":true},"unrelated":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, unstamped := range []bool{false, true} {
				name := "edited-config"
				if unstamped {
					name = "unstamped-report"
				}
				t.Run(name, func(t *testing.T) {
					host := DetectedHost{Kind: test.kind, ProfileDir: t.TempDir()}
					path := filepath.Join(host.ProfileDir, test.config)
					policy := ConflictPolicy{ConflictKeywords: []string{"cognee"}, BackupDir: t.TempDir()}
					putFile(t, path, test.original, 0o600)
					report, err := ScanHostConflicts(host, policy)
					if err != nil || len(report.ThirdPartyConflicts) != 1 {
						t.Fatalf("initial report: %+v, error %v", report, err)
					}

					expected := test.original
					if unstamped {
						report.ThirdPartyConflicts[0].configDigest = ""
					} else {
						expected = test.edited
						putFile(t, path, expected, 0o600)
					}

					_, err = DisableThirdPartyConflicts(report, policy, true)
					if err == nil || !strings.Contains(err.Error(), "conflict report is stale") {
						t.Errorf("expected a stale report error, got %v", err)
					}
					actual, err := os.ReadFile(path)
					if err != nil || string(actual) != expected {
						t.Fatalf("expected file to stay %q, got %q, error %v", expected, actual, err)
					}
				})
			}
		})
	}
}

func TestConflictScanAndDisable(t *testing.T) {
	for _, test := range []struct{ kind, config, key string }{
		{HostCodex, "config.toml", "mcp_servers"}, {HostTraeX, "traecli.toml", "plugins"},
		{HostTraeIDE, "mcp_config.json", "mcpServers"}, {HostAntigravity, "config.json", "plugins"},
		{HostPi, "settings.json", "packages"}, {HostOpenCode, "opencode.json", "plugin"},
		{HostClaudeCode, "settings.json", "enabledPlugins"}, {HostCursor, "mcp.json", "mcpServers"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, test.config)
			var data string
			if strings.HasSuffix(path, ".toml") {
				data = "# retain\n[" + test.key + ".\"managed-memory\"]\nenabled = true\n[" + test.key + ".\"other-memory\"]\nenabled = true\n[" + test.key + ".\"third-party\"]\nenabled = true # untouched\n"
			} else {
				data = "// retain\n{\"" + test.key + "\": {\"managed-memory\": true, \"other-memory\": true, \"third-party\": true /* untouched */}}"
			}
			putFile(t, path, data, 0o600)
			policy := ConflictPolicy{ManagedMarkers: []string{"MANAGED-"}, ConflictKeywords: []string{"MEMORY"}, BackupDir: filepath.Join(t.TempDir(), "backups")}
			host := DetectedHost{Kind: test.kind, ProfileDir: home}
			report, err := ScanHostConflicts(host, policy)
			if err != nil || !report.Blocked || report.UnrelatedCount != 1 || len(report.ManagedLegacy) != 1 || len(report.ThirdPartyConflicts) != 1 {
				t.Fatalf("report: %+v %v", report, err)
			}
			finding := report.ThirdPartyConflicts[0]
			if finding.EntryName != "other-memory" || finding.ConfigPath != path || finding.Action != ActionBlock || !finding.Blocked ||
				report.ManagedLegacy[0].Action != ActionMigrate || report.ManagedLegacy[0].Blocked {
				t.Fatalf("findings: %+v", report)
			}
			if _, err = DisableThirdPartyConflicts(report, policy, false); err == nil {
				t.Fatal("confirmation bypassed")
			}
			noBackup := policy
			noBackup.BackupDir = ""
			if _, err = DisableThirdPartyConflicts(report, noBackup, true); err == nil {
				t.Fatal("backup requirement bypassed")
			}
			records, err := DisableThirdPartyConflicts(report, policy, true)
			if err != nil || len(records) != 1 {
				t.Fatalf("%+v %v", records, err)
			}
			backup, err := os.ReadFile(records[0].BackupPath)
			if err != nil || string(backup) != data {
				t.Fatalf("backup: %q %v", backup, err)
			}
			edited, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(edited), "other-memory") {
				t.Fatalf("edited: %q %v", edited, err)
			}
			for _, keep := range []string{"managed-memory", "third-party", "untouched", "retain"} {
				if !strings.Contains(string(edited), keep) {
					t.Errorf("lost %s", keep)
				}
			}
			report, err = ScanHostConflicts(host, policy)
			if err != nil || report.Blocked || report.UnrelatedCount != 1 || len(report.ManagedLegacy) != 1 {
				t.Fatalf("after: %+v %v", report, err)
			}
		})
	}
}

func TestConflictDirectoryMoved(t *testing.T) {
	home := t.TempDir()
	bad := filepath.Join(home, "extensions", "third-memory")
	good := filepath.Join(home, "extensions", "other")
	putFile(t, filepath.Join(bad, "index.ts"), "original", 0o600)
	putFile(t, filepath.Join(good, "index.ts"), "keep", 0o600)
	policy := ConflictPolicy{ConflictKeywords: []string{"memory"}, BackupDir: t.TempDir()}
	report, err := ScanHostConflicts(DetectedHost{Kind: HostPi, ProfileDir: home}, policy)
	if err != nil || len(report.ThirdPartyConflicts) != 1 || report.UnrelatedCount != 1 {
		t.Fatalf("%+v %v", report, err)
	}
	records, err := DisableThirdPartyConflicts(report, policy, true)
	if err != nil || len(records) != 1 {
		t.Fatalf("%+v %v", records, err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatalf("source remains: %v", err)
	}
	if actual, err := os.ReadFile(filepath.Join(records[0].BackupPath, "index.ts")); err != nil || string(actual) != "original" {
		t.Fatalf("backup: %s %v", actual, err)
	}
	if _, err := os.Stat(good); err != nil {
		t.Fatal(err)
	}
}

func TestConflictArraysPreserveNeighbors(t *testing.T) {
	for _, scenario := range []struct{ kind, file, input, keep string }{
		{HostOpenCode, "opencode.jsonc",
			"{\"plugin\":[\"first\", // keep leading\n \"other-memory\", // keep context\n \"last\" /* keep following */]}",
			"\"last\" /* keep following */"},
		{HostCodex, "config.toml",
			"plugins = [\n {name='first'}, # keep leading\n {name='other-memory'}, # keep context\n {name='last'} # keep following\n]\n",
			"{name='last'} # keep following"},
		{HostCodex, "config.toml",
			"[[plugins]] # keep leading\nname = 'first'\n[[plugins]] # keep context\nname = 'other-memory'\n[[plugins]] # keep following\nname = 'last'\n",
			"[[plugins]] # keep following\nname = 'last'"},
	} {
		t.Run(scenario.kind+"/"+scenario.file, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, scenario.file)
			putFile(t, path, scenario.input, 0o600)
			host := DetectedHost{Kind: scenario.kind, ProfileDir: home}
			policy := ConflictPolicy{ConflictKeywords: []string{"memory"}, BackupDir: t.TempDir()}
			report, err := ScanHostConflicts(host, policy)
			if err != nil || len(report.ThirdPartyConflicts) != 1 || report.UnrelatedCount != 2 {
				t.Fatalf("%+v %v", report, err)
			}
			backups, err := DisableThirdPartyConflicts(report, policy, true)
			if err != nil || len(backups) != 1 {
				t.Fatalf("%+v %v", backups, err)
			}
			data, err := os.ReadFile(path)
			actual := string(data)
			if err != nil || strings.Contains(actual, "other-memory") || !strings.Contains(actual, "keep leading") ||
				!strings.Contains(actual, "keep context") || !strings.Contains(actual, scenario.keep) {
				t.Fatalf("%s %v", data, err)
			}
		})
	}
}

func TestAntigravityEmptyConfigsNamedHooksAndDisabledPlugins(t *testing.T) {
	t.Run("empty json tolerated and malformed rejected", func(t *testing.T) {
		home := t.TempDir()
		putFile(t, filepath.Join(home, "mcp_config.json"), "", 0o600)
		putFile(t, filepath.Join(home, "settings.json"), "  \n\t ", 0o600)
		host := DetectedHost{Kind: HostAntigravity, ProfileDir: home}
		policy := ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}}

		report, err := ScanHostConflicts(host, policy)
		if err != nil || report.Blocked || len(report.ManagedLegacy) != 0 || len(report.ThirdPartyConflicts) != 0 {
			t.Fatalf("empty configs: %+v, %v", report, err)
		}

		putFile(t, filepath.Join(home, "mcp_config.json"), "{malformed", 0o600)
		if _, err := ScanHostConflicts(host, policy); err == nil {
			t.Fatal("malformed mcp_config.json unexpectedly succeeded")
		}
	})

	t.Run("named hooks scan and surgical disable", func(t *testing.T) {
		home := t.TempDir()
		hooksPath := filepath.Join(home, "hooks.json")
		putFile(t, hooksPath, `{
  "memlane": {
    "SessionStart": [{"type": "command", "command": "'/bin/memlane' hook antigravity SessionStart --gateway-url 'http://127.0.0.1:18777' --key-file '/tmp/k'"}],
    "PreInvocation": [{"type": "command", "command": "'/bin/memlane' hook antigravity PreInvocation --gateway-url 'http://127.0.0.1:18777' --key-file '/tmp/k'"}],
    "PostToolUse": [{"matcher": "*", "hooks": [{"type": "command", "command": "'/bin/memlane' hook antigravity PostToolUse --gateway-url 'http://127.0.0.1:18777' --key-file '/tmp/k'"}]}],
    "Stop": [{"type": "command", "command": "'/bin/memlane' hook antigravity Stop --gateway-url 'http://127.0.0.1:18777' --key-file '/tmp/k'"}]
  },
  "lint-checker": {
    "PostToolUse": [{"matcher": "run_command", "hooks": [{"type": "command", "command": "./scripts/lint.sh"}]}]
  },
  "disabled-cognee": {
    "enabled": false,
    "PreInvocation": [{"type": "command", "command": "cognee-hook"}]
  },
  "third-party-cognee": {
    "PreInvocation": [{"type": "command", "command": "./run.sh"}],
    "Stop": [{"type": "command", "command": "./stop.sh"}]
  },
  "mixed-tools": {
    "Stop": [{"type": "command", "command": "echo keep"}],
    "PostToolUse": [{"matcher": "*", "hooks": [{"type": "command", "command": "cognee-audit"}]}]
  }
}`, 0o600)
		host := DetectedHost{Kind: HostAntigravity, ProfileDir: home}
		policy := ConflictPolicy{
			ManagedMarkers:   []string{"memlane-cognee", "memlane hook", "memlane"},
			ConflictKeywords: []string{"cognee"},
			BackupDir:        t.TempDir(),
		}
		report, err := ScanHostConflicts(host, policy)
		if err != nil {
			t.Fatal(err)
		}
		if !report.Blocked || len(report.ManagedLegacy) != 1 || report.ManagedLegacy[0].EntryName != "memlane" || len(report.ThirdPartyConflicts) != 2 {
			t.Fatalf("unexpected report: %+v", report)
		}
		records, err := DisableThirdPartyConflicts(report, policy, true)
		if err != nil || len(records) != 2 {
			t.Fatalf("disable: %+v %v", records, err)
		}
		edited, err := os.ReadFile(hooksPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(edited)
		for _, want := range []string{`"memlane"`, `"lint-checker"`, `./scripts/lint.sh`, `"disabled-cognee"`, `echo keep`} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %s in:\n%s", want, got)
			}
		}
		for _, gone := range []string{`"third-party-cognee"`, `cognee-audit`} {
			if strings.Contains(got, gone) {
				t.Errorf("conflict %s remained in:\n%s", gone, got)
			}
		}
		after, err := ScanHostConflicts(host, policy)
		if err != nil || after.Blocked || len(after.ThirdPartyConflicts) != 0 || len(after.ManagedLegacy) != 1 {
			t.Fatalf("after disable: %+v %v", after, err)
		}
	})

	t.Run("disabled plugin directory does not block", func(t *testing.T) {
		home := t.TempDir()
		putFile(t, filepath.Join(home, "plugins", "cognee", "plugin.json"), `{"name":"cognee"}`, 0o600)
		putFile(t, filepath.Join(home, "plugins", "memlane-cognee", "plugin.json"), `{"name":"memlane-cognee"}`, 0o600)
		host := DetectedHost{Kind: HostAntigravity, ProfileDir: home}
		policy := ConflictPolicy{ManagedMarkers: []string{"memlane-cognee", "memlane"}, ConflictKeywords: []string{"cognee"}}

		// Active third-party plugins/cognee blocks by default (auto-discovered).
		report, err := ScanHostConflicts(host, policy)
		if err != nil || !report.Blocked || len(report.ThirdPartyConflicts) != 1 {
			t.Fatalf("active third-party dir: %+v %v", report, err)
		}

		// Disabling both in config.json prevents third-party blocking even when directories remain on disk.
		putFile(t, filepath.Join(home, "config.json"), `{"plugins":{"cognee":{"enabled":false},"memlane-cognee":{"enabled":false},"swarm":{"enabled":true}}}`, 0o600)
		report, err = ScanHostConflicts(host, policy)
		if err != nil || report.Blocked || len(report.ThirdPartyConflicts) != 0 {
			t.Fatalf("disabled dirs with managed policy: %+v %v", report, err)
		}
		// Even without ManagedMarkers, disabled memlane-cognee must not be a third-party conflict.
		noManaged := ConflictPolicy{ConflictKeywords: []string{"cognee"}}
		report, err = ScanHostConflicts(host, noManaged)
		if err != nil || report.Blocked || len(report.ThirdPartyConflicts) != 0 {
			t.Fatalf("disabled dirs without managed policy: %+v %v", report, err)
		}
	})
}

func TestTraeXCLIHooksConflictScanAndDisable(t *testing.T) {
	home := t.TempDir()
	cliHooksPath := filepath.Join(home, "cli", "hooks.json")
	legacyHooksPath := filepath.Join(home, "hooks.json")
	putFile(t, cliHooksPath, `{
  "hooks": {
    "SessionStart": [{"matcher": "*", "hooks": [{"type": "command", "command": "/opt/flux/flux-hook session-start"}]}],
    "Stop": [
      {"matcher": "*", "hooks": [{"type": "command", "command": "/opt/axis/axis-chat-log-hook"}, {"type": "command", "command": "third-party-cognee-hook Stop"}]}
    ]
  }
}`, 0o600)
	putFile(t, legacyHooksPath, `{
  "hooks": {
    "Stop": [{"_memlane_managed": "memlane-hook", "hooks": [{"type": "command", "command": "'/bin/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18790' --key-file '/tmp/k'", "_memlane_managed": "memlane-hook"}]}]
  }
}`, 0o600)

	host := DetectedHost{Kind: HostTraeX, ProfileDir: home}
	policy := ConflictPolicy{
		ManagedMarkers:   []string{"memlane-cognee", "memlane hook", "memlane"},
		ConflictKeywords: []string{"cognee"},
		BackupDir:        t.TempDir(),
	}
	report, err := ScanHostConflicts(host, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Blocked || len(report.ThirdPartyConflicts) != 1 || report.ThirdPartyConflicts[0].ConfigPath != cliHooksPath ||
		len(report.ManagedLegacy) != 1 || report.ManagedLegacy[0].ConfigPath != legacyHooksPath || report.UnrelatedCount != 2 {
		t.Fatalf("unexpected traex conflict report: %+v", report)
	}

	records, err := DisableThirdPartyConflicts(report, policy, true)
	if err != nil || len(records) != 1 || records[0].OriginalPath != cliHooksPath {
		t.Fatalf("disable traex cli/hooks.json conflict: %+v %v", records, err)
	}
	edited, err := os.ReadFile(cliHooksPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(edited)
	if strings.Contains(got, "third-party-cognee-hook") || !strings.Contains(got, "/opt/flux/flux-hook session-start") || !strings.Contains(got, "/opt/axis/axis-chat-log-hook") {
		t.Fatalf("unexpected cli/hooks.json after disabling conflict:\n%s", got)
	}
	after, err := ScanHostConflicts(host, policy)
	if err != nil || after.Blocked || len(after.ThirdPartyConflicts) != 0 || len(after.ManagedLegacy) != 1 {
		t.Fatalf("unexpected traex report after disable: %+v %v", after, err)
	}
}

func TestTOMLEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	input := `# heading
model = "old" # model comment
remove = true # retain this comment

[profiles."team.one"] # selected
model = 'profile'
lines = """
one
two"""
flags = [true, 8, 1.5, {label = 'x'}] # untouched

[obsolete] # retain section comment
enabled = false
[obsolete.child]
name = 'remove'

[unrelated]
key = "keep # literal"
`
	putFile(t, path, input, 0o600)
	doc, err := ParseTOML([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	profile := doc["profiles"].(map[string]any)["team.one"].(map[string]any)
	if profile["lines"] != "one\ntwo" || len(profile["flags"].([]any)) != 4 {
		t.Fatalf("%+v", profile)
	}
	changes := []TOMLChange{SetKey(nil, "model", "new"), DeleteKey(nil, "remove"), SetKey([]string{"profiles", "team.one"}, "new", int64(2)), DeleteTable([]string{"obsolete"})}
	preview, err := PreviewTOMLEdit(path, changes, "test")
	if err != nil || !preview.Changed {
		t.Fatalf("%+v %v", preview, err)
	}
	actual := string(preview.After)
	for _, want := range []string{"# heading\nmodel = \"new\" # model comment", "\n# retain this comment\n\n", "[profiles.\"team.one\"] # selected",
		"flags = [true, 8, 1.5, {label = 'x'}] # untouched", "# retain section comment", "[unrelated]\nkey = \"keep # literal\""} {
		if !strings.Contains(actual, want) {
			t.Errorf("missing %q in:\n%s", want, actual)
		}
	}
	if strings.Contains(actual, "[obsolete") {
		t.Fatalf("old table retained: %s", actual)
	}
	if err := ApplyEditPreview(preview, 0); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file permissions: %v %v", st, err)
	}
	if err := ApplyEditPreview(preview, 0); err == nil {
		t.Fatal("stale edit accepted")
	}
}

func TestJSONCEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	input := `// heading
{
  "nested": {
    "keep": "https://example.test", // keep comment
    "remove" /* key comment */ : /* value comment */ true, // trailing comment
  },
  "old": false,
  "last": 3 // last comment
}
// footer
`
	putFile(t, path, input, 0o600)
	preview, err := PreviewJSONEdit(path, func(doc map[string]any) error {
		nested := doc["nested"].(map[string]any)
		delete(nested, "remove")
		nested["new"] = true
		delete(doc, "last")
		doc["old"] = true
		doc["new"] = "added"
		return nil
	}, "update")
	if err != nil {
		t.Fatal(err)
	}
	for _, comment := range []string{"// heading", "// keep comment", "/* key comment */", "/* value comment */", "// trailing comment", "// last comment", "// footer"} {
		if !strings.Contains(string(preview.After), comment) {
			t.Errorf("lost %s", comment)
		}
	}
	doc, err := ParseJSONC(preview.After)
	if err != nil || doc["old"] != true || doc["last"] != nil || doc["new"] != "added" {
		t.Fatalf("%+v %v", doc, err)
	}
}

func TestJSONCEmptyAndWhitespaceTolerance(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "  \n\t\r\n  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseJSONC([]byte(tc.raw))
			if err != nil || len(doc) != 0 {
				t.Fatalf("ParseJSONC(%q) = %+v, %v", tc.raw, doc, err)
			}
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			putFile(t, path, tc.raw, 0o600)

			noop, err := PreviewJSONEdit(path, func(map[string]any) error { return nil }, "noop")
			if err != nil || noop.Changed || noop.Before == nil {
				t.Fatalf("noop preview: %+v, %v", noop, err)
			}

			preview, err := PreviewJSONEdit(path, func(d map[string]any) error {
				d["mcpServers"] = map[string]any{"memlane": map[string]any{"serverUrl": "http://127.0.0.1:18777/mcp"}}
				return nil
			}, "add server")
			if err != nil || !preview.Changed || preview.Before == nil {
				t.Fatalf("mutating preview: %+v, %v", preview, err)
			}
			if err := ApplyEditPreview(preview, 0o600); err != nil {
				t.Fatalf("ApplyEditPreview: %v", err)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := ParseJSONC(written)
			if err != nil || parsed["mcpServers"] == nil {
				t.Fatalf("written JSON invalid: %q %v", written, err)
			}
			if err := ApplyEditPreview(preview, 0o600); err == nil {
				t.Fatal("stale preview accepted after apply")
			}
		})
	}

	for _, malformed := range []string{"{", "}", "[]", "null", "123", `"str"`, "not json", "/* unterminated", `{"a":}`} {
		if _, err := ParseJSONC([]byte(malformed)); err == nil {
			t.Errorf("ParseJSONC(%q) unexpectedly succeeded", malformed)
		}
		path := filepath.Join(t.TempDir(), "broken.json")
		putFile(t, path, malformed, 0o600)
		if _, err := PreviewJSONEdit(path, func(map[string]any) error { return nil }, "noop"); err == nil {
			t.Errorf("PreviewJSONEdit(%q) unexpectedly succeeded", malformed)
		}
	}
}

func TestSafeConfigPaths(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real", "config.toml")
	putFile(t, real, "x = 1\n", 0o600)
	for _, path := range []string{filepath.Join(root, "file-link"), filepath.Join(root, "dir-link", "config.toml")} {
		link, target := path, real
		if filepath.Base(path) == "config.toml" {
			link, target = filepath.Dir(path), filepath.Dir(real)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := SafeReadFile(path, 64); err == nil {
			t.Fatalf("read followed %s", path)
		}
		if err := AtomicWriteFile(path, []byte("changed"), 0); err == nil {
			t.Fatalf("write followed %s", path)
		}
	}
	if _, err := SafeReadFile(real, 1); err == nil {
		t.Fatal("size limit bypassed")
	}
	if _, err := SafeReadFile(filepath.Dir(real), 64); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestMemlaneConflictScanCountsCommandsAndDisablesOnlyConflicts(t *testing.T) {
	const ideLegacy = "python3 -B /old/managed-marketplaces/trae_ide-0123456789abcdef01234567/0123456789abcdef0123/plugins/cognee/scripts/trae_ide_hook.py Stop"
	for _, tc := range []struct {
		kind, commandHost, config, group, legacy string
	}{
		{HostCodex, HostCodex, "hooks.json", "hooks", "/old/memlane-cognee/hook.py Stop"},
		{HostTraeX, HostTraeX, "cli/hooks.json", "hooks", "/old/memlane-memory/scripts/traex_hook.py Stop"},
		{HostTraeIDE, "trae-ide", "hooks.json", "hooks", ideLegacy},
		{HostAntigravity, HostAntigravity, "hooks.json", "memlane", "/old/memlane-hook antigravity Stop"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			profile := t.TempDir()
			path := filepath.Join(profile, tc.config)
			policy := ConflictPolicy{
				ManagedMarkers:   []string{"memlane", "memlane-cognee", "memlane_cognee", "managed-marketplaces/trae_ide-"},
				ConflictKeywords: []string{"cognee"},
				BackupDir:        t.TempDir(),
			}
			host := DetectedHost{Kind: tc.kind, ProfileDir: profile}
			current := "/bin/memlane hook " + tc.commandHost + " Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
			similar := strings.Replace(current, "/bin/memlane", "/other/binary", 1)
			extra := ""
			if tc.kind == HostAntigravity {
				extra = `,"memlane-cognee":{"Stop":[{"type":"command","command":"./scripts/run-agy-hook"}]}`
			}
			const users = `
				{"type":"command","command":"echo \"memlane hook\""},
				{"type":"command","command":"echo \"memlane-cognee\""},
				{"type":"command","command":"./memlane_cognee/custom.sh"},
				{"type":"command","command":"/usr/local/bin/my-tool --memlane-hook"},
				{"type":"command","command":"/opt/memlane-cognee/custom-review Stop"},
				{"type":"command","command":"cognee", "disabled":true},
				{"type":"command","command":%q}`
			const disabled = `{"disabled":true,"hooks":[{"type":"command","command":"cognee-audit"}]},
				{"disabled":true,"hooks":[]}`
			putFile(t, path, fmt.Sprintf(`{%q:{"Stop":[
				{"_memlane_managed":"memlane-hook","hooks":[`+users+`,
					{"type":"command","command":%q},
					{"type":"command","command":"external-cognee-hook"},
					{"type":"command","command":"echo \"memlane-cognee\" && external-cognee"},
					{"type":"command","command":"cognee-audit"},
					{"type":"command","command":"cognee"}
				]},
				{"disabled":true,"hooks":[{"type":"command","command":%q}]},
				`+disabled+`
			]}%s}`, tc.group, similar, current, tc.legacy, extra), 0o600)
			wantManaged := 2
			if extra != "" {
				wantManaged++
			}
			report, err := ScanHostConflicts(host, policy)
			if err != nil || !report.Blocked || len(report.ThirdPartyConflicts) != 4 ||
				len(report.ManagedLegacy) != wantManaged || report.UnrelatedCount != 8 {
				t.Fatalf("unexpected mixed report: %+v, %v", report, err)
			}
			records, err := DisableThirdPartyConflicts(report, policy, true)
			if err != nil || len(records) != 4 {
				t.Fatalf("disable conflicts: %+v, %v", records, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(after), current) || !strings.Contains(string(after), tc.legacy) ||
				!strings.Contains(string(after), similar) || strings.Contains(string(after), "external-cognee") ||
				!strings.Contains(string(after), `echo \"memlane-cognee\"`) ||
				!strings.Contains(string(after), "./memlane_cognee/custom.sh") ||
				strings.Count(string(after), "cognee-audit") != 1 || strings.Count(string(after), `"cognee"`) != 1 {
				t.Fatalf("surgical disable changed neighbors: %s, %v", after, err)
			}
			putFile(t, path, fmt.Sprintf(`{%q:{"Stop":[
				{"_memlane_managed":"memlane-hook","hooks":[`+users+`]},`+disabled+`
			]}}`, tc.group, similar), 0o600)
			report, err = ScanHostConflicts(host, policy)
			if err != nil || report.Blocked || len(report.ManagedLegacy) != 0 ||
				len(report.ThirdPartyConflicts) != 0 || report.UnrelatedCount != 8 {
				t.Fatalf("unexpected user-only report: %+v, %v", report, err)
			}
		})
	}
}

func TestAntigravityMixedNamedHookConflicts(t *testing.T) {
	for _, explicitConflict := range []bool{false, true} {
		t.Run(fmt.Sprint(explicitConflict), func(t *testing.T) {
			profile := t.TempDir()
			path := filepath.Join(profile, "hooks.json")
			host := DetectedHost{Kind: HostAntigravity, ProfileDir: profile}
			policy := ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}, BackupDir: t.TempDir()}
			const managed = "/bin/memlane hook antigravity Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
			extra := ""
			want := []string{"./run.sh", "./stop.sh"}
			if explicitConflict {
				extra = `,{"type":"command","command":"external-cognee"}`
				want = append(want, "external-cognee")
			}
			putFile(t, path, fmt.Sprintf(`{"third-party-cognee":{
				"PreInvocation":[{"type":"command","command":"./run.sh"}],
				"Stop":[{"type":"command","command":%q},{"type":"command","command":"./stop.sh"},
					{"type":"command","command":"./disabled.sh","disabled":true}%s]
			}}`, managed, extra), 0o600)
			report, err := ScanHostConflicts(host, policy)
			if err != nil || !report.Blocked || len(report.ManagedLegacy) != 1 || len(report.ThirdPartyConflicts) != len(want) {
				t.Fatalf("mixed group scan: %+v, %v", report, err)
			}
			checkConflictCommands(t, report, want)
			if records, err := DisableThirdPartyConflicts(report, policy, true); err != nil || len(records) != len(want) {
				t.Fatalf("disable: %+v, %v", records, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), managed) || !strings.Contains(string(raw), "./disabled.sh") {
				t.Fatalf("preserved commands: %s, %v", raw, err)
			}
			report, err = ScanHostConflicts(host, policy)
			if err != nil || report.Blocked || len(report.ThirdPartyConflicts) != 0 || len(report.ManagedLegacy) != 1 {
				t.Fatalf("scan after disable: %+v, %v", report, err)
			}
		})
	}
}

func checkConflictCommands(t *testing.T, report ConflictReport, want []string) {
	t.Helper()
	var got []string
	for _, f := range report.ThirdPartyConflicts {
		if !f.Blocked || f.Action != ActionBlock || f.Tier != TierThirdPartyConflict {
			t.Fatalf("invalid conflict: %+v", f)
		}
		got = append(got, f.EntryName)
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("conflict commands = %q, want %q", got, want)
	}
}

func TestHookConflictsMatchExecutedTargets(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	host := DetectedHost{Kind: HostCodex, ProfileDir: profile}
	policy := ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}, BackupDir: t.TempDir()}
	unrelated := []string{
		`/usr/bin/logger 'migrated memlane-cognee to cognee'`,
		`echo 'migrated to cognee'`,
		`printf 'cognee\n'`,
		`echo '; external-cognee | other-cognee'`,
		`echo external\;cognee`,
		`echo '$(external-cognee)'`,
		`echo "\$(external-cognee)"`,
		`python -c 'print("cognee")'`,
		`node --eval 'console.log("cognee")'`,
		`curl 'https://cognee.example'`,
		`command -v external-cognee`,
		`sudo -l external-cognee`,
		`php -f report.php cognee`,
		`sh -c 'echo cognee' cognee`,
		`/opt/memlane-cognee/custom-review Stop`,
	}
	conflicts := []string{
		`sh -c '/opt/cognee/hook.sh Stop'`,
		`bash -lc 'echo ok | /opt/cognee/run.sh'`,
		`sh -- /opt/cognee/hook.sh`,
		`python3 -B /opt/cognee/hook.py Stop`,
		`python3.12 -W ignore -X dev -m cognee.hooks`,
		`node /Users/u/.cognee/plugin.js`,
		`node --require cognee/loader ordinary.js`,
		`bun run /opt/cognee/hook.ts`,
		`deno run --allow-read /opt/cognee/hook.ts`,
		`env -i -u VAR FOO=1 /opt/cognee/run.sh`,
		`FOO=1 exec nohup command time -p nice -n 2 timeout 5 sudo -n -u nobody /opt/cognee/run.sh`,
		`php -f /opt/cognee/hook.php Stop`,
		`perl -w /opt/cognee/hook.pl Stop`,
		`osascript -l JavaScript /opt/cognee/hook.js`,
		"echo ok & logger safe || first\n/opt/cognee/hook.sh",
		`logger "$(echo "$(external-cognee)")"`,
		`uv run --python 3.12 /opt/cognee/tool.py`,
		`pipx run --spec example /opt/cognee/hook`,
		`npx -y cognee-hook`,
		`pnpx --package cognee-hook ordinary`,
		`uvx --from cognee-hook ordinary`,
		`ruby -w /opt/cognee/hook.rb`,
		`echo "memlane-cognee" && external-cognee`,
		`logger "$(printf hi; external-cognee)"`,
		"logger `external-cognee`",
	}
	var rows []map[string]string
	for _, command := range append(slices.Clone(unrelated), conflicts...) {
		rows = append(rows, map[string]string{"type": "command", "command": command})
	}
	raw, err := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": rows}})
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, path, string(raw), 0o600)
	report, err := ScanHostConflicts(host, policy)
	if err != nil || !report.Blocked {
		t.Fatalf("expected active conflicts: %+v, %v", report, err)
	}
	checkConflictCommands(t, report, conflicts)
	keywordOnly, err := ScanHostConflicts(host, ConflictPolicy{ConflictKeywords: policy.ConflictKeywords})
	if err != nil || keywordOnly.UnrelatedCount != len(unrelated) {
		t.Fatalf("keyword-only scan: %+v, %v", keywordOnly, err)
	}
	checkConflictCommands(t, keywordOnly, conflicts)
	if report.UnrelatedCount != len(unrelated) {
		t.Fatalf("unrelated count = %d, want %d", report.UnrelatedCount, len(unrelated))
	}
	if records, err := DisableThirdPartyConflicts(report, policy, true); err != nil || len(records) != len(conflicts) {
		t.Fatalf("disable: %+v, %v", records, err)
	}
	var saved struct {
		Hooks map[string][]map[string]string
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after, &saved); err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, row := range saved.Hooks["Stop"] {
		remaining = append(remaining, row["command"])
	}
	if !slices.Equal(remaining, unrelated) {
		t.Fatalf("hooks after disable = %q, want %q", remaining, unrelated)
	}
}

func TestHookConflictsHandleInterpreterOptionsAndHereDocuments(t *testing.T) {
	profile := t.TempDir()
	host := DetectedHost{Kind: HostCodex, ProfileDir: profile}
	policy := ConflictPolicy{ConflictKeywords: []string{"cognee"}}
	for _, tc := range []struct {
		name, command string
		blocked       bool
	}{
		{"node title", "node --title cognee-logger logger.js", false},
		{"node heap limit and title", "node --max-old-space-size 4096 --title cognee-worker logger.js", false},
		{"node title before real hook", "node --title logger /opt/cognee/hook.js", true},
		{"node optional inspector flag", "node --inspect /opt/cognee/hook.js", true},
		{"node short syntax check", "node -c /opt/cognee/hook.js cognee", false},
		{"node long syntax check", "node --check /opt/cognee/hook.js", false},
		{"JS preload", "tsx --preload cognee/loader logger.js", true},
		{"non-node config", "bun run -c cognee-config logger.js", false},
		{"python warning filter", "python3 -W cognee-warn logger.py", false},
		{"python bundled warning filter", "python3 -BW cognee-warn logger.py", false},
		{"python bundled warning filter before real hook", "python3 -uW ignore /opt/cognee/hook.py", true},
		{"heredoc before data", "python3 /opt/cognee/hook.py <<EOF\n{\"event\":\"stop\"}\nEOF", true},
		{"heredoc quoted delimiter and tabs", "python3 /opt/cognee/hook.py <<-'EOF'\n\tpayload\n\tEOF", true},
		{"heredoc before pipe", "cat <<EOF | python3 /opt/cognee/hook.py\nhello\nEOF", true},
		{"here string", "python3 /opt/cognee/hook.py <<< 'hello'", true},
		{"after heredoc", "cat <<EOF\nhello\nEOF\npython3 /opt/cognee/hook.py", true},
		{"after CRLF heredoc", "cat <<EOF\r\nhello\r\nEOF\r\npython3 /opt/cognee/hook.py", true},
		{"heredoc data", "cat <<EOF\npython3 /opt/cognee/hook.py\nEOF", false},
		{"grouped heredoc data", "(cat <<EOF)\nexternal-cognee\nEOF", false},
		{"substitution heredoc data", "logger \"$(cat <<EOF)\"\nexternal-cognee\nEOF", false},
		{"multiple heredocs", "cat <<E\\OF <<\"END\"\nexternal-cognee\nEOF\r\nexternal-cognee\nEND\nlogger ok", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"Stop": []map[string]string{{"type": "command", "command": tc.command}}})
			if err != nil {
				t.Fatal(err)
			}
			putFile(t, filepath.Join(profile, "hooks.json"), string(raw), 0o600)
			report, err := ScanHostConflicts(host, policy)
			if err != nil || report.Blocked != tc.blocked {
				t.Fatalf("scan blocked=%t, want %t (err=%v): %q", report.Blocked, tc.blocked, err, tc.command)
			}
			if tc.blocked {
				checkConflictCommands(t, report, []string{tc.command})
			} else if report.UnrelatedCount != 1 {
				t.Fatalf("expected one unrelated hook, got %+v", report)
			}
		})
	}
}
