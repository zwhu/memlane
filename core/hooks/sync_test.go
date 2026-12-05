package hooks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

func TestSyncManagedHookVersions(t *testing.T) {
	const url = "http://127.0.0.1:18790"
	for _, tc := range []struct {
		name                               string
		current, foreign, retired, deleted bool
		legacyConfig                       string
	}{
		{name: "outdated files"},
		{name: "current files", current: true},
		{name: "foreign store", foreign: true},
		{name: "retired profile", retired: true},
		{name: "deleted profile", deleted: true},
		{name: "legacy plugin requires confirmation", legacyConfig: "[plugins.memlane-cognee]\nenabled = true\n"},
		{name: "legacy MCP requires confirmation", legacyConfig: "[mcp_servers.memlane-cognee]\ncommand = 'legacy helper'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, store := t.TempDir(), t.TempDir()
			requireOK(t, os.Chmod(store, 0o700))
			profile := filepath.Join(home, ".codex")
			requireOK(t, os.Mkdir(profile, 0o700))
			bindingPath := filepath.Join(home, "hook-binding.json")
			binary := filepath.Join(home, "memlane")
			requireOK(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700))
			key := createTestStoreKey(t, store, "codex.token", "test-token")
			_, err := UpsertHookBinding(bindingPath, store, url, HookBindingUpdate{
				Host: HostCodex, ProfileDir: profile, KeyFile: key, BinaryPath: binary,
			})
			requireOK(t, err)
			if tc.current {
				_, err := InstallHostConfig(InstallOptions{Host: HostCodex, HomeDir: home, ProfileDir: profile,
					BinaryPath: binary, GatewayURL: url, KeyFile: key, Apply: true})
				requireOK(t, err)
			} else {
				requireOK(t, os.WriteFile(filepath.Join(profile, "hooks.json"), []byte("{}\n"), 0o600))
			}
			config := filepath.Join(profile, "config.toml")
			if tc.legacyConfig != "" {
				requireOK(t, os.WriteFile(config, []byte(tc.legacyConfig), 0o600))
			}
			hookFile := filepath.Join(profile, "hooks.json")
			before := readConfig(t, hookFile)
			mt := time.Unix(1600000000, 0)
			requireOK(t, os.Chtimes(hookFile, mt, mt))
			bindingBefore := readConfig(t, bindingPath)
			discovery := agents.DiscoveryOptions{Home: home, Environ: func(name string) string {
				if name == "MEMLANE_HOOK_BINDING_FILE" {
					return bindingPath
				}
				return ""
			}}
			target := store
			if tc.foreign {
				target = t.TempDir()
			}
			skill, err := MemlaneRecallSkillPath(home)
			requireOK(t, err)
			var installedSkill string
			if !tc.current && !tc.retired {
				requireOK(t, os.MkdirAll(filepath.Dir(skill), 0o700))
				official, err := os.ReadFile("testdata/memlane-recall-v2.md")
				requireOK(t, err)
				installedSkill = string(official)
				requireOK(t, os.WriteFile(skill, official, 0o600))
			}
			var bound []BoundAgent
			if tc.retired {
				bound = []BoundAgent{{Kind: HostCodex, ProfileDir: profile, KeyFile: key, Inactive: true}}
			}
			if tc.deleted {
				requireOK(t, os.RemoveAll(profile))
			}
			requireOK(t, SyncManagedIntegrations(target, url, binary, discovery, bound))
			if tc.deleted {
				if _, err := os.Stat(profile); !os.IsNotExist(err) || readConfig(t, bindingPath) != bindingBefore {
					t.Fatalf("sync changed a deleted profile or its binding: %v", err)
				}
				return
			}
			after := readConfig(t, hookFile)
			info, err := os.Stat(hookFile)
			requireOK(t, err)
			if tc.current || tc.foreign || tc.retired || tc.legacyConfig != "" {
				reject(t, after != before || !info.ModTime().Equal(mt), "hooks.json was rewritten")
			} else if after == before || !strings.Contains(after, "memlane") {
				t.Fatalf("hook template not upgraded: %s", after)
			}
			if tc.legacyConfig != "" {
				reject(t, readConfig(t, config) != tc.legacyConfig || readConfig(t, bindingPath) != bindingBefore, "background sync migrated a plugin without confirmation")
				return
			}
			if tc.foreign || tc.retired {
				reject(t, readConfig(t, bindingPath) != bindingBefore, "foreign binding changed")
				reject(t, tc.foreign && readConfig(t, skill) != installedSkill, "foreign store upgraded an existing skill")
				if tc.retired {
					expectMissingFile(t, os.Stat, skill)
				}
				return
			}
			_, entry, found, err := ReadHookBinding(bindingPath, HostCodex, profile)
			reject(t, err != nil || !found || entry.HooksVersion != ManagedHooksVersion, "binding after sync: %+v, %t, %v", entry, found, err)
			if _, got := parseSkillFrontmatter([]byte(readConfig(t, skill))); got != MemlaneRecallSkillVersion {
				t.Fatalf("skill version after sync = %d", got)
			}
			requireOK(t, os.Chtimes(skill, mt, mt))
			requireOK(t, SyncManagedIntegrations(target, url, binary, discovery, bound))
			skillInfo, err := os.Stat(skill)
			requireOK(t, err)
			reject(t, !skillInfo.ModTime().Equal(mt), "second sync rewrote the current skill")
		})
	}
}

func TestSyncManagedPiWithoutHookBinding(t *testing.T) {
	home, store := t.TempDir(), t.TempDir()
	requireOK(t, os.Chmod(store, 0o700))
	discovery := agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }}
	profile := filepath.Join(home, "custom-pi")
	bound := []BoundAgent{{ID: "custom-pi", Kind: HostPi, ProfileDir: profile}}
	key := createTestStoreKey(t, store, "pi.token", "test-token")
	const url = "http://127.0.0.1:18790"
	requireOK(t, SyncManagedIntegrations(store, url, "", discovery, bound))
	skill, err := MemlaneRecallSkillPath(home)
	requireOK(t, err)
	expectMissingFile(t, os.Stat, skill)
	_, err = InstallHostConfig(InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: url, KeyFile: key, Apply: true})
	requireOK(t, err)
	requireOK(t, os.Remove(filepath.Join(piExtensionDir(profile), "index.ts")))
	requireOK(t, SyncManagedIntegrations(t.TempDir(), url, "", discovery, bound))
	if _, _, repair, _ := InspectPiExtensionWithExpected(profile, url, key); !repair {
		t.Fatal("another library repaired the Pi binding")
	}
	requireOK(t, SyncManagedIntegrations(store, url, "", discovery, bound))
	if _, installed, repair, _ := InspectPiExtensionWithExpected(profile, url, key); !installed || repair {
		t.Fatalf("Pi after sync: installed=%t repair=%t", installed, repair)
	}
	if _, got := parseSkillFrontmatter([]byte(readConfig(t, skill))); got != MemlaneRecallSkillVersion {
		t.Fatalf("Pi skill version = %d", got)
	}
}

func TestLegacyKeyProvisionRejectsSymlinkedParent(t *testing.T) {
	store, legacy := t.TempDir(), t.TempDir()
	requireOK(t, os.Chmod(store, 0o700))
	requireOK(t, os.Chmod(legacy, 0o700))
	oldKey := filepath.Join(legacy, "old.token")
	requireOK(t, os.WriteFile(oldKey, []byte("legacy-token"), 0o600))
	link := filepath.Join(store, "linked")
	requireOK(t, os.Symlink(legacy, link))
	key := AgentKeyPath(store, HostCodex, "/profile")
	requireOK(t, ValidateAgentKeyProvision(store, key, oldKey))
	if err := ValidateAgentKeyProvision(store, key, filepath.Join(link, filepath.Base(oldKey))); err == nil {
		t.Fatal("accepted a legacy key through a symlinked parent")
	}
}

func TestDisabledLegacyMCPJSON(t *testing.T) {
	preview := agents.EditPreview{Path: "mcp.json",
		Before: []byte(`{"mcpServers":{"memlane_cognee":{"command":"legacy"},"other":{"command":"other"}}}`),
		After:  []byte(`{"mcpServers":{"other":{"command":"other"}}}`)}
	if got := DisabledLegacyPlugins(InstallResult{Previews: []agents.EditPreview{preview}}); len(got) != 1 || got[0] != "memlane_cognee" {
		t.Fatalf("disabled legacy MCP servers: %v", got)
	}
}

func TestPiAssetPreviewRejectsSwitchedBinding(t *testing.T) {
	profile, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	const url = "http://127.0.0.1:18790"
	opts := InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: url,
		KeyFile: createTestStoreKey(t, first, "pi.token", "original"), Apply: true}
	_, err := InstallHostConfig(opts)
	requireOK(t, err)
	index := filepath.Join(piExtensionDir(profile), "index.ts")
	requireOK(t, os.Remove(index))
	opts.Apply = false
	reviewed, err := InstallHostConfig(opts)
	requireOK(t, err)
	reject(t, len(reviewed.Previews) != 1 || reviewed.Previews[0].Path != index, "expected only the missing asset to change: %+v", reviewed.Previews)
	opts.Apply = true
	opts.KeyFile = createTestStoreKey(t, second, "pi.token", "replacement")
	_, err = InstallHostConfig(opts)
	requireOK(t, err)
	requireOK(t, os.Remove(index))
	if err := ApplyHostInstallResult(reviewed); !errors.Is(err, ErrHookBindingChanged) {
		t.Fatalf("applying an old asset preview: %v", err)
	}
	expectMissingFile(t, os.Stat, index)
}
