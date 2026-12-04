package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/setupcli"
	"github.com/zwhu/memlane/kit/agents"
)

func TestUninstallReportsRetainedHooks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
	t.Setenv("MEMLANE_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("CODEX_HOME", dir)
	if err := os.Mkdir(filepath.Join(dir, "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	configPath := filepath.Join(dir, "runtime.json")
	for path, contents := range map[string]string{
		configPath: `{"store_root":"store"}`,
		path: `{"hooks":{"Stop":[{"hooks":[
			{"type":"command","command":"/opt/memlane hook codex Stop --gateway-url http://localhost:18790 --key-file /tmp/key"},
			{"type":"command","command":"/opt/user-lint hook codex Stop --gateway-url http://localhost:18790 --key-file /tmp/key","_memlane_managed":"memlane-hook"}
		]}]}}`,
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	base := []string{"--host", "codex", "--config", configPath}
	if code := runUninstall(t.Context(), append(base, "--dry-run"), &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run exited %d: %s", code, stderr.String())
	}
	for _, part := range []string{"Retained Hook", path, "codex Stop"} {
		if !strings.Contains(stderr.String(), part) {
			t.Fatalf("missing %q in warning: %s", part, stderr.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := runUninstall(t.Context(), append(base, "--apply", "--json"), &stdout, &stderr); code != 0 {
		t.Fatalf("uninstall exited %d: %s", code, stderr.String())
	}
	var result struct {
		Hosts     []uninstalledHost `json:"hosts"`
		StoreRoot string            `json:"store_root"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || len(result.Hosts) != 1 {
		t.Fatalf("uninstall result %s: %v", stdout.String(), err)
	}
	if result.StoreRoot != filepath.Join(dir, "store") {
		t.Fatalf("uninstall did not preserve the configured library: %q", result.StoreRoot)
	}
	host := result.Hosts[0]
	if host.Host != "codex" || !host.Applied || len(host.RetainedHooks) != 1 ||
		host.RetainedHooks[0].Path != path || host.RetainedHooks[0].Event != "Stop" {
		t.Fatalf("unexpected uninstall result: %+v", host)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "/opt/memlane") || !strings.Contains(string(data), "/opt/user-lint") {
		t.Fatalf("unexpected hooks after uninstall: %s, %v", data, err)
	}
}

func TestUninstallPreviewResolvesUninitializedDefaultStoreReadOnly(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "")
	var stdout, stderr bytes.Buffer
	if code := runUninstall(t.Context(), []string{"--host", "codex", "--dry-run", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("preview exited %d: %s", code, stderr.String())
	}
	var result struct {
		StoreRoot string `json:"store_root"`
	}
	require(t, json.Unmarshal(stdout.Bytes(), &result))
	config, err := bootstrap.DefaultRuntimeConfig()
	require(t, err)
	root, err := bootstrap.ProspectiveStoreRoot(config)
	require(t, err)
	if want := setupcli.SanitizeString(root, home); result.StoreRoot != want {
		t.Fatalf("preserved library = %q, want %q", result.StoreRoot, want)
	}
	if _, err := os.Stat(filepath.Join(home, ".memlane")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created the default library parent: %v", err)
	}
}

func TestSetupUninstallRemovesHookBinding(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	home := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	storeRoot := filepath.Join(base, "store")
	profileDir := filepath.Join(home, ".codex")
	for _, dir := range []string{profileDir, stateDir, filepath.Join(storeRoot, "agent-keys")} {
		require(t, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	t.Setenv("CODEX_HOME", profileDir)

	keyFile := filepath.Join(storeRoot, "agent-keys", "codex-uninstall.token")
	require(t, os.WriteFile(keyFile, []byte("uninstall-secret-key"), 0o600))
	configPath := filepath.Join(base, "runtime.json")
	require(t, os.WriteFile(configPath, []byte(`{"store_root":`+`"`+storeRoot+`"}`), 0o600))
	_, err = hooks.InstallHostConfig(hooks.InstallOptions{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		HomeDir:    home,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
		GatewayURL: "http://127.0.0.1:18790",
		KeyFile:    keyFile,
		Apply:      true,
	})
	require(t, err)

	bindingPath, err := hooks.ResolveBindingFilePath(home, os.Getenv)
	require(t, err)
	_, err = hooks.UpsertHookBinding(bindingPath, storeRoot, "http://127.0.0.1:18790", hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    "codex-uninstall",
		KeyFile:    keyFile,
		GatewayURL: "http://127.0.0.1:18790",
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	require(t, err)

	var stdout, stderr bytes.Buffer
	if code := runUninstall(t.Context(), []string{"--host", "codex", "--config", configPath, "--apply", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("uninstall exited %d: %s", code, stderr.String())
	}
	_, _, found, err := hooks.ReadHookBinding(bindingPath, agents.HostCodex, profileDir)
	require(t, err)
	if found {
		t.Fatalf("expected codex binding to be removed from %s after uninstall", bindingPath)
	}
}

func TestUninstallRegisteredProfilesAndLastHostSkill(t *testing.T) {
	for _, managed := range []bool{true, false} {
		name := "user-owned skill"
		if managed {
			name = "managed skill"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			home, store, state := filepath.Join(base, "home"), filepath.Join(base, "store"), filepath.Join(base, "state")
			codex, extra, pi := filepath.Join(home, ".codex"), filepath.Join(home, "custom-codex"), filepath.Join(home, "custom-pi")
			for _, profile := range []string{codex, extra, pi} {
				require(t, os.MkdirAll(profile, 0o700))
			}
			t.Setenv("HOME", home)
			t.Setenv("CODEX_HOME", codex)
			t.Setenv("MEMLANE_STATE_DIR", state)
			t.Setenv("MEMLANE_HOOK_BINDING_FILE", "")
			bindingPath := filepath.Join(state, "hook-binding.json")
			configPath := filepath.Join(base, "runtime.json")
			require(t, os.WriteFile(configPath, []byte(fmt.Sprintf(`{"store_root":%q}`, store)), 0o600))
			const gateway = "http://127.0.0.1:18790"
			const binary = "/Applications/Memlane.app/Contents/MacOS/Memlane"
			registry, err := domain.OpenStore(filepath.Join(store, "memlane.sqlite3"))
			require(t, err)
			for _, profile := range []struct{ host, path string }{
				{hooks.HostCodex, codex}, {hooks.HostCodex, extra}, {hooks.HostPi, pi},
			} {
				key := createCmdTestKey(t, store, filepath.Base(profile.path)+".token", "secret")
				_, err := hooks.InstallHostConfig(hooks.InstallOptions{
					Host: profile.host, ProfileDir: profile.path, HomeDir: home, BinaryPath: binary,
					GatewayURL: gateway, KeyFile: key, Apply: true,
				})
				require(t, err)
				if profile.host == hooks.HostPi {
					require(t, registry.ConnectAgent(t.Context(), domain.Agent{ID: "custom-pi", Kind: hooks.HostPi,
						Name: "custom-pi", HostProfile: profile.path, KeyFile: key}))
					continue
				}
				_, err = hooks.UpsertHookBinding(bindingPath, store, gateway, hooks.HookBindingUpdate{
					Host: profile.host, ProfileDir: profile.path, KeyFile: key, BinaryPath: binary,
				})
				require(t, err)
			}
			require(t, registry.Close())
			skill, err := hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: home})
			require(t, err)
			const userSkill = "# My custom skill\nThe former file used managed-by: memlane.\n"
			if !managed {
				require(t, os.WriteFile(skill.Path, []byte(userSkill), 0o600))
			}
			uninstall := func(host string) {
				t.Helper()
				var out, notes bytes.Buffer
				code := runUninstall(t.Context(), []string{"--host", host, "--config", configPath, "--apply", "--json"}, &out, &notes)
				if code != 0 {
					t.Fatalf("uninstall %s: exit=%d stdout=%s stderr=%s", host, code, out.String(), notes.String())
				}
			}
			uninstall(hooks.HostCodex)
			file, _, _, err := hooks.ReadHookBinding(bindingPath, "", "")
			require(t, err)
			if len(file.Hosts[hooks.HostCodex]) != 0 || len(file.Hosts[hooks.HostPi]) != 0 {
				t.Fatalf("unexpected registered profiles after Codex uninstall: %+v", file.Hosts)
			}
			for _, profile := range []string{codex, extra} {
				post, err := hooks.UninstallHostConfig(hooks.InstallOptions{Host: hooks.HostCodex, ProfileDir: profile, BinaryPath: binary})
				require(t, err)
				if len(post.Previews) != 0 || len(post.RetainedHooks) != 0 {
					t.Fatalf("managed Codex configuration remains in %s: %+v", profile, post)
				}
			}
			_, err = os.Stat(skill.Path)
			require(t, err)
			uninstall(hooks.HostPi)
			file, _, _, err = hooks.ReadHookBinding(bindingPath, "", "")
			require(t, err)
			if len(file.Hosts) != 0 {
				t.Fatalf("registered profiles remain after Pi uninstall: %+v", file.Hosts)
			}
			if _, installed, repair := hooks.InspectPiExtension(pi); installed || repair {
				t.Fatal("managed Pi profile extension remains")
			}
			raw, err := os.ReadFile(skill.Path)
			if managed {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("managed skill should be removed: %v", err)
				}
			} else {
				require(t, err)
				if string(raw) != userSkill {
					t.Fatalf("user skill was modified: %q", raw)
				}
			}
		})
	}
}

func TestUninstallKeepsPiProfilesBoundToAnotherStore(t *testing.T) {
	base := t.TempDir()
	home, store, other := filepath.Join(base, "home"), filepath.Join(base, "store"), filepath.Join(base, "other")
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("MEMLANE_HOOK_BINDING_FILE", filepath.Join(base, "hook-binding.json"))
	configPath := filepath.Join(base, "runtime.json")
	require(t, os.WriteFile(configPath, []byte(fmt.Sprintf(`{"store_root":%q}`, store)), 0o600))
	registry, err := domain.OpenStore(filepath.Join(store, "memlane.sqlite3"))
	require(t, err)
	custom := filepath.Join(home, "custom-pi")
	require(t, registry.ConnectAgent(t.Context(), domain.Agent{ID: "custom-pi", Kind: hooks.HostPi, Name: "custom-pi", HostProfile: custom}))
	require(t, registry.Close())

	const gateway = "http://127.0.0.1:18790"
	key := createCmdTestKey(t, other, "pi.token", "other-store-secret")
	defaultProfile := agents.DefaultProfileDir(agents.HostPi, agents.DiscoveryOptions{Home: home})
	for _, profile := range []string{defaultProfile, custom} {
		_, err := hooks.InstallHostConfig(hooks.InstallOptions{Host: hooks.HostPi, ProfileDir: profile, GatewayURL: gateway, KeyFile: key, Apply: true})
		require(t, err)
	}
	skill, err := hooks.InstallHostSkill(hooks.SkillInstallOptions{HomeDir: home})
	require(t, err)
	var stdout, stderr bytes.Buffer
	if code := runUninstall(t.Context(), []string{"--host", "pi", "--config", configPath, "--apply", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("uninstall exited %d: %s", code, stderr.String())
	}
	for _, profile := range []string{defaultProfile, custom} {
		if _, installed, repair, mismatch := hooks.InspectPiExtensionWithExpected(profile, gateway, key); !installed || repair || mismatch {
			t.Fatalf("uninstall changed the foreign Pi extension at %s", profile)
		}
	}
	_, err = os.Stat(skill.Path)
	require(t, err)
}
