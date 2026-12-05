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
			syncMust(t, os.Chmod(store, 0o700))
			profile := filepath.Join(home, ".codex")
			syncMust(t, os.Mkdir(profile, 0o700))
			bindingPath := filepath.Join(home, "hook-binding.json")
			binary := filepath.Join(home, "memlane")
			syncMust(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700))
			key := createTestStoreKey(t, store, "codex.token", "test-token")
			_, err := UpsertHookBinding(bindingPath, store, url, HookBindingUpdate{
				Host: HostCodex, ProfileDir: profile, KeyFile: key, BinaryPath: binary,
			})
			syncMust(t, err)
			if tc.current {
				_, err := InstallHostConfig(InstallOptions{Host: HostCodex, HomeDir: home, ProfileDir: profile,
					BinaryPath: binary, GatewayURL: url, KeyFile: key, Apply: true})
				syncMust(t, err)
			} else {
				syncMust(t, os.WriteFile(filepath.Join(profile, "hooks.json"), []byte("{}\n"), 0o600))
			}
			config := filepath.Join(profile, "config.toml")
			if tc.legacyConfig != "" {
				syncMust(t, os.WriteFile(config, []byte(tc.legacyConfig), 0o600))
			}
			hookFile := filepath.Join(profile, "hooks.json")
			before := syncRead(t, hookFile)
			mt := time.Unix(1600000000, 0)
			syncMust(t, os.Chtimes(hookFile, mt, mt))
			bindingBefore := syncRead(t, bindingPath)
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
			syncMust(t, err)
			var installedSkill string
			if !tc.current && !tc.retired {
				syncMust(t, os.MkdirAll(filepath.Dir(skill), 0o700))
				official, err := os.ReadFile("testdata/memlane-recall-v2.md")
				syncMust(t, err)
				installedSkill = string(official)
				syncMust(t, os.WriteFile(skill, official, 0o600))
			}
			var bound []BoundAgent
			if tc.retired {
				bound = []BoundAgent{{Kind: HostCodex, ProfileDir: profile, KeyFile: key, Inactive: true}}
			}
			if tc.deleted {
				syncMust(t, os.RemoveAll(profile))
			}
			syncMust(t, SyncManagedIntegrations(target, url, binary, discovery, bound))
			if tc.deleted {
				if _, err := os.Stat(profile); !os.IsNotExist(err) || syncRead(t, bindingPath) != bindingBefore {
					t.Fatalf("sync changed a deleted profile or its binding: %v", err)
				}
				return
			}
			after := syncRead(t, hookFile)
			info, err := os.Stat(hookFile)
			syncMust(t, err)
			if tc.current || tc.foreign || tc.retired || tc.legacyConfig != "" {
				if after != before || !info.ModTime().Equal(mt) {
					t.Fatal("hooks.json was rewritten")
				}
			} else if after == before || !strings.Contains(after, "memlane") {
				t.Fatalf("hook template not upgraded: %s", after)
			}
			if tc.legacyConfig != "" {
				if syncRead(t, config) != tc.legacyConfig || syncRead(t, bindingPath) != bindingBefore {
					t.Fatal("background sync migrated a plugin without confirmation")
				}
				return
			}
			if tc.foreign || tc.retired {
				if syncRead(t, bindingPath) != bindingBefore {
					t.Fatal("foreign binding changed")
				}
				if tc.foreign && syncRead(t, skill) != installedSkill {
					t.Fatal("foreign store upgraded an existing skill")
				}
				if tc.retired {
					if _, err := os.Stat(skill); !os.IsNotExist(err) {
						t.Fatalf("skill written for retired profile: %v", err)
					}
				}
				return
			}
			_, entry, found, err := ReadHookBinding(bindingPath, HostCodex, profile)
			if err != nil || !found || entry.HooksVersion != ManagedHooksVersion {
				t.Fatalf("binding after sync: %+v, %t, %v", entry, found, err)
			}
			if _, got := parseSkillFrontmatter([]byte(syncRead(t, skill))); got != MemlaneRecallSkillVersion {
				t.Fatalf("skill version after sync = %d", got)
			}
			syncMust(t, os.Chtimes(skill, mt, mt))
			syncMust(t, SyncManagedIntegrations(target, url, binary, discovery, bound))
			skillInfo, err := os.Stat(skill)
			syncMust(t, err)
			if !skillInfo.ModTime().Equal(mt) {
				t.Fatal("second sync rewrote the current skill")
			}
		})
	}
}

func TestSyncManagedPiWithoutHookBinding(t *testing.T) {
	home, store := t.TempDir(), t.TempDir()
	syncMust(t, os.Chmod(store, 0o700))
	discovery := agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }}
	profile := filepath.Join(home, "custom-pi")
	bound := []BoundAgent{{ID: "custom-pi", Kind: HostPi, ProfileDir: profile}}
	key := createTestStoreKey(t, store, "pi.token", "test-token")
	const url = "http://127.0.0.1:18790"
	syncMust(t, SyncManagedIntegrations(store, url, "", discovery, bound))
	skill, err := MemlaneRecallSkillPath(home)
	syncMust(t, err)
	if _, err := os.Stat(skill); !os.IsNotExist(err) {
		t.Fatalf("skill installed without a binding: %v", err)
	}
	_, err = InstallHostConfig(InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: url, KeyFile: key, Apply: true})
	syncMust(t, err)
	syncMust(t, os.Remove(filepath.Join(piExtensionDir(profile), "index.ts")))
	syncMust(t, SyncManagedIntegrations(t.TempDir(), url, "", discovery, bound))
	if _, _, repair, _ := InspectPiExtensionWithExpected(profile, url, key); !repair {
		t.Fatal("another library repaired the Pi binding")
	}
	syncMust(t, SyncManagedIntegrations(store, url, "", discovery, bound))
	if _, installed, repair, _ := InspectPiExtensionWithExpected(profile, url, key); !installed || repair {
		t.Fatalf("Pi after sync: installed=%t repair=%t", installed, repair)
	}
	if _, got := parseSkillFrontmatter([]byte(syncRead(t, skill))); got != MemlaneRecallSkillVersion {
		t.Fatalf("Pi skill version = %d", got)
	}
}

func TestLegacyKeyProvisionRejectsSymlinkedParent(t *testing.T) {
	store, legacy := t.TempDir(), t.TempDir()
	syncMust(t, os.Chmod(store, 0o700))
	syncMust(t, os.Chmod(legacy, 0o700))
	oldKey := filepath.Join(legacy, "old.token")
	syncMust(t, os.WriteFile(oldKey, []byte("legacy-token"), 0o600))
	link := filepath.Join(store, "linked")
	syncMust(t, os.Symlink(legacy, link))
	key := AgentKeyPath(store, HostCodex, "/profile")
	syncMust(t, ValidateAgentKeyProvision(store, key, oldKey))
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

func syncMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func syncRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	syncMust(t, err)
	return string(data)
}

func TestPiAssetPreviewRejectsSwitchedBinding(t *testing.T) {
	profile, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	const url = "http://127.0.0.1:18790"
	opts := InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: url,
		KeyFile: createTestStoreKey(t, first, "pi.token", "original"), Apply: true}
	_, err := InstallHostConfig(opts)
	syncMust(t, err)
	index := filepath.Join(piExtensionDir(profile), "index.ts")
	syncMust(t, os.Remove(index))
	opts.Apply = false
	reviewed, err := InstallHostConfig(opts)
	syncMust(t, err)
	if len(reviewed.Previews) != 1 || reviewed.Previews[0].Path != index {
		t.Fatalf("expected only the missing asset to change: %+v", reviewed.Previews)
	}
	opts.Apply = true
	opts.KeyFile = createTestStoreKey(t, second, "pi.token", "replacement")
	_, err = InstallHostConfig(opts)
	syncMust(t, err)
	syncMust(t, os.Remove(index))
	if err := ApplyHostInstallResult(reviewed); !errors.Is(err, ErrHookBindingChanged) {
		t.Fatalf("applying an old asset preview: %v", err)
	}
	if _, err := os.Stat(index); !os.IsNotExist(err) {
		t.Fatalf("old preview wrote the asset: %v", err)
	}
}
