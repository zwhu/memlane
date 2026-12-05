package gateway

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

func TestDesktopConnectionLifecycle(t *testing.T) {
	for _, kind := range []string{agents.HostCodex, agents.HostPi, agents.HostTraeIDE} {
		t.Run(kind, func(t *testing.T) {
			home, store := t.TempDir(), openTestStore(t)
			storeRoot := filepath.Dir(store.Path())
			must(t, os.Chmod(storeRoot, 0o700))
			bindingPath := filepath.Join(home, "hook-binding.json")
			profile := filepath.Join(home, "profile")
			must(t, os.Mkdir(profile, 0o700))
			must(t, store.UpsertRegistryDefaults(t.Context(), domain.RegistryDefaults{Access: domain.AccessNone, Revision: 7}))

			const gwURL = "http://127.0.0.1:18790"
			binary := "/usr/bin/true"
			s, err := NewServer(Config{Store: store, Engine: newFakeEngine(), ManagementToken: testManagement,
				GatewayURL: gwURL, HookBinaryPath: binary, DiscoveryOptions: agents.DiscoveryOptions{
					Home: home, AppDirs: []string{}, Kinds: []string{kind},
					RuntimeOverrides: map[string]agents.HostOverride{kind: {ProfileDir: profile, Executable: binary}},
					Environ: func(name string) string {
						if name == "MEMLANE_HOOK_BINDING_FILE" {
							return bindingPath
						}
						return ""
					},
				}})
			must(t, err)
			t.Cleanup(func() { must(t, s.Shutdown(t.Context())) })
			if kind == agents.HostTraeIDE && runtime.GOOS == "darwin" {
				must(t, os.MkdirAll(filepath.Join(home, "Library", "Application Support", "Trae CN", "User"), 0o700))
			}

			path := "/api/connections/" + kind
			requireConnectionStatus(t, s, kind, "not_connected")
			preview := manageJSON[connectionPreview](t, s, http.MethodGet, path+"/preview", "", 200)
			if !preview.OK || preview.ID != kind || preview.Kind != kind || preview.Status != "not_connected" ||
				preview.Target == "" || preview.Revision != 7 ||
				preview.RequiresTrust != (kind == agents.HostCodex) || !preview.RequiresReload || !preview.PreserveOthers {
				t.Fatalf("preview: %+v", preview)
			}

			keyFile := hooks.AgentKeyPath(storeRoot, kind, profile)
			skill, err := hooks.MemlaneRecallSkillPath(home)
			must(t, err)

			// Validation & conflict checks do not mutate any files.
			requireCode(t, manage(t, s, http.MethodPost, path+"/apply", `{"action":"invalid"}`, 400), "invalid_argument")
			requireCode(t, manage(t, s, http.MethodPost, path+"/apply", `{"action":"connect","expected_revision":6}`, 409), "revision_conflict")
			for _, filename := range []string{keyFile, bindingPath, skill, preview.Target} {
				if _, err := os.Stat(filename); !os.IsNotExist(err) {
					t.Fatalf("preview/rejected operation wrote %s: %v", filename, err)
				}
			}

			// Step 2: Apply connect atomically.
			applied := manageJSON[map[string]any](t, s, http.MethodPost, path+"/apply", `{"action":"connect","expected_revision":7}`, 200)
			if applied["applied"] != true || applied["action"] != "connect" || applied["revision"] != float64(8) {
				t.Fatalf("apply connect response: %+v", applied)
			}
			requireConnectionStatus(t, s, kind, "configured_pending_new_session")

			// Idempotent re-apply succeeds cleanly at updated revision.
			manage(t, s, http.MethodPost, path+"/apply", `{"action":"connect","expected_revision":8}`, 200)

			a, err := store.GetAgent(t.Context(), kind)
			must(t, err)
			if a.KeyFile != keyFile || a.HostProfile != profile || a.DefaultAccess != domain.AccessNone {
				t.Fatalf("registered agent: %+v", a)
			}
			token, err := hooks.ValidateBoundKeyFile(storeRoot, keyFile)
			must(t, err)
			key, err := hex.DecodeString(token)
			if err != nil || len(key) < 24 {
				t.Fatalf("unexpected bound key: len=%d err=%v", len(key), err)
			}
			if _, err := os.Stat(skill); err != nil {
				t.Fatalf("recall skill missing: %v", err)
			}

			// Disconnect cleanly removes host hooks & binding.
			disconnected := manageJSON[map[string]any](t, s, http.MethodPost, path+"/apply", `{"action":"disconnect"}`, 200)
			if disconnected["applied"] != true || disconnected["action"] != "disconnect" {
				t.Fatalf("disconnect response: %+v", disconnected)
			}
			connMap, _ := disconnected["connection"].(map[string]any)
			if connMap["status"] != "not_connected" {
				t.Fatalf("disconnected status = %v, want not_connected", connMap["status"])
			}
		})
	}
}

func TestConnectionRepairTraeIDEAndStoreSwitchBackup(t *testing.T) {
	home, store := t.TempDir(), openTestStore(t)
	storeRoot := filepath.Dir(store.Path())
	must(t, os.Chmod(storeRoot, 0o700))
	bindingPath := filepath.Join(home, "hook-binding.json")
	profile := filepath.Join(home, ".trae-cn")
	must(t, os.MkdirAll(profile, 0o700))
	if runtime.GOOS == "darwin" {
		must(t, os.MkdirAll(filepath.Join(home, "Library", "Application Support", "Trae CN", "User"), 0o700))
	}
	must(t, store.UpsertRegistryDefaults(t.Context(), domain.RegistryDefaults{Access: domain.AccessNone, Revision: 3}))
	must(t, store.UpsertAgent(t.Context(), domain.Agent{
		ID: "agent-trae", Kind: agents.HostTraeIDE, Name: "TRAE CN", HostProfile: profile,
	}))
	// Write a broken/unsupported managed hook so needs_hook_repair=true.
	hooksFile := filepath.Join(profile, "hooks.json")
	must(t, os.WriteFile(hooksFile, []byte(`{
		"version": 1,
		"hooks": {
			"PreCompact": [{"_memlane_managed": "memlane-hook", "hooks": [{"type": "command", "command": "/usr/bin/true hook trae_ide PreCompact", "_memlane_managed": "memlane-hook"}]}],
			"Stop": [{"hooks": [{"type": "command", "command": "/usr/bin/echo keep-third-party"}]}]
		}
	}`), 0o600))

	// Seed a binding from a previous store to verify store-switch diff_summary and backup.
	oldStore := filepath.Join(t.TempDir(), "old-store")
	oldKeyDir := filepath.Join(oldStore, "agent-keys")
	must(t, os.MkdirAll(oldKeyDir, 0o700))
	oldKey := filepath.Join(oldKeyDir, "codex.token")
	must(t, os.WriteFile(oldKey, []byte(strings.Repeat("a", 48)), 0o600))
	_, err := hooks.UpsertHookBinding(bindingPath, oldStore, "http://127.0.0.1:18791", hooks.HookBindingUpdate{
		Host: agents.HostCodex, ProfileDir: filepath.Join(home, ".codex"), KeyFile: oldKey, GatewayURL: "http://127.0.0.1:18791",
	})
	must(t, err)

	binary := "/usr/bin/true"
	s, err := NewServer(Config{
		Store: store, Engine: newFakeEngine(), ManagementToken: testManagement,
		GatewayURL: "http://127.0.0.1:18790", HookBinaryPath: binary,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, AppDirs: []string{}, Kinds: []string{agents.HostTraeIDE},
			RuntimeOverrides: map[string]agents.HostOverride{agents.HostTraeIDE: {ProfileDir: profile, Executable: binary}},
			Environ: func(name string) string {
				if name == "MEMLANE_HOOK_BINDING_FILE" {
					return bindingPath
				}
				return ""
			},
		},
	})
	must(t, err)
	t.Cleanup(func() { must(t, s.Shutdown(t.Context())) })

	preview := manageJSON[connectionPreview](t, s, http.MethodGet, "/api/connections/agent-trae/preview", "", 200)
	if !preview.OK || !preview.NeedsRepair || preview.DiffSummary == "" || len(preview.DisabledPlugins) == 0 {
		t.Fatalf("unexpected repair preview: %+v", preview)
	}

	repaired := manageJSON[map[string]any](t, s, http.MethodPost, "/api/connections/agent-trae/apply",
		fmt.Sprintf(`{"action":"repair","expected_revision":%d}`, preview.Revision), 200)
	if repaired["repaired"] != true || repaired["needs_hook_repair"] != false {
		t.Fatalf("repair response = %+v", repaired)
	}
	backupDir, _ := repaired["backup_path"].(string)
	if backupDir == "" {
		t.Fatalf("expected backup_path after repair: %+v", repaired)
	}
	entries, err := os.ReadDir(backupDir)
	must(t, err)
	if len(entries) < 2 {
		t.Fatalf("expected backups of hooks.json and previous hook-binding.json, got %d", len(entries))
	}
	// Third-party hook is preserved while unsupported PreCompact managed hook is removed.
	afterHooks := readConnectionFile(t, hooksFile)
	if !strings.Contains(afterHooks, "keep-third-party") || strings.Contains(afterHooks, "PreCompact") {
		t.Fatalf("repaired hooks.json unexpected:\n%s", afterHooks)
	}
}

func requireConnectionStatus(t *testing.T, s *Server, id, want string) connectionView {
	t.Helper()
	got := manageJSON[struct {
		Connections []connectionView `json:"connections"`
	}](t, s, http.MethodGet, "/api/connections", "", 200)
	for _, row := range got.Connections {
		if row.ID == id {
			if row.Status != want {
				t.Fatalf("connection %s status = %q, want %q", id, row.Status, want)
			}
			return row
		}
	}
	t.Fatalf("connection %s not found in %+v", id, got.Connections)
	return connectionView{}
}

type connectionTestTransport func(*http.Request) (*http.Response, error)

func (f connectionTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readConnectionFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	return string(raw)
}
