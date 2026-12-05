package gateway

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/controlplane"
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

			const url = "http://127.0.0.1:18790"
			binary := "/usr/bin/true"
			s, err := NewServer(Config{Store: store, Engine: newFakeEngine(), ManagementToken: testManagement,
				GatewayURL: url, HookBinaryPath: binary, DiscoveryOptions: agents.DiscoveryOptions{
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
			post := func(action, op string, revision int, sha string, status int) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"expected_revision":%d,"operation_id":%q,"proposed_sha256":%q,"reviewed_sha":%q}`, revision, op, sha, sha)
				return manage(t, s, http.MethodPost, path+"/"+action, body, status)
			}
			requireConnectionStatus(t, s, kind, "not_connected")
			preview := manageJSON[connectionPreview](t, s, http.MethodGet, path+"/preview", "", 200)
			if !preview.OK || preview.ID != kind || preview.Kind != kind || preview.Status != "not_connected" ||
				preview.Target == "" || preview.Revision != 7 ||
				preview.ProposedSHA == "" || preview.BaselineSHA == "" || preview.ProposedSHA == preview.BaselineSHA ||
				preview.RequiresTrust != (kind == agents.HostCodex) || !preview.RequiresReload || !preview.PreserveOthers {
				t.Fatalf("preview: %+v", preview)
			}
			keyFile := hooks.AgentKeyPath(storeRoot, kind, profile)
			skill, err := hooks.MemlaneRecallSkillPath(home)
			must(t, err)
			requireCode(t, post("prepare", "wrong-revision", 6, "", 409), "revision_conflict")
			requireCode(t, post("prepare", strings.Repeat("界", 43), 7, "", 400), "invalid_argument")
			prepared := decodeResponse[map[string]json.RawMessage](t, post("prepare", "prepare", 7, "", 200))
			row := decodeTestJSON[connectionView](t, prepared["connection"])
			if row.Status != "prepared" || row.Preview == nil || row.Preview.ProposedSHA != preview.ProposedSHA {
				t.Fatalf("prepared response: %+v", row)
			}
			if got := requireConnectionStatus(t, s, kind, "prepared"); got.Preview == nil || got.Preview.ProposedSHA != preview.ProposedSHA {
				t.Fatalf("prepared listing: %+v", got)
			}
			requireCode(t, post("activate", "wrong-sha", 7, "stale", 409), "reviewed_preview_required")
			rejected := manageJSON[connectionOperation](t, s, http.MethodGet, "/api/connections/operations/wrong-sha", "", 200)
			if !rejected.Recorded || rejected.Status != "complete" || rejected.Outcome != "rejected" || rejected.Phase != "pre_mutation" {
				t.Fatalf("rejected receipt: %+v", rejected)
			}
			for _, filename := range []string{keyFile, bindingPath, skill, preview.Target} {
				if _, err := os.Stat(filename); !os.IsNotExist(err) {
					t.Fatalf("preview/rejected operation wrote %s: %v", filename, err)
				}
			}
			if kind == agents.HostCodex {
				config := filepath.Join(profile, "config.toml")
				const changed = "# written after the user reviewed the connection\n"
				must(t, os.WriteFile(config, []byte(changed), 0o600))
				requireCode(t, post("activate", "changed-config", 7, preview.ProposedSHA, 409), "reviewed_preview_required")
				if readConnectionFile(t, config) != changed {
					t.Fatal("stale activation overwrote the host configuration")
				}
				preview = manageJSON[connectionPreview](t, s, http.MethodGet, "/api/connections/codex/preview", "", 200)
			}
			if kind == agents.HostCodex {
				post("prepare", "prepare-updated", 7, "", 200)
			}
			post("activate", "activate", 7, preview.ProposedSHA, 200)
			post("activate", "activate", 7, preview.ProposedSHA, 200)
			requireCode(t, post("activate", "activate", 7, "different", 409), "operation_id_conflict")
			requireConnectionStatus(t, s, kind, "configured_pending_new_session")
			receipt := manageJSON[connectionOperation](t, s, http.MethodGet, "/api/connections/operations/activate", "", 200)
			if !receipt.Recorded || receipt.Status != "complete" || receipt.Outcome != "applied" || receipt.Result == nil {
				t.Fatalf("activation receipt: %+v", receipt)
			}
			unrecorded := manageJSON[connectionOperation](t, s, http.MethodGet, "/api/connections/operations/preview", "", 200)
			if unrecorded.Recorded || unrecorded.Status != "unrecorded" || !unrecorded.Reconcilable {
				t.Fatalf("unknown operation: %+v", unrecorded)
			}
			a, err := store.GetAgent(t.Context(), kind)
			must(t, err)
			if a.KeyFile != keyFile || a.HostProfile != profile || a.DefaultAccess != domain.AccessNone {
				t.Fatalf("registered agent: %+v", a)
			}
			token, err := hooks.ValidateBoundKeyFile(storeRoot, keyFile)
			must(t, err)
			key, err := hex.DecodeString(token)
			must(t, err)
			if len(key) != 32 || !strings.Contains(readConnectionFile(t, skill), fmt.Sprintf("\nversion: %d\n", hooks.MemlaneRecallSkillVersion)) {
				t.Fatal("token or skill version missing")
			}
			if kind == agents.HostPi {
				binding, installed, repair, mismatch := hooks.InspectPiExtensionWithExpected(profile, url, keyFile)
				if !installed || repair || mismatch || !strings.Contains(readConnectionFile(t, binding), "token_file") {
					t.Fatalf("Pi not installed: %t %t %t", installed, repair, mismatch)
				}
				return
			}
			_, entry, found, err := hooks.ReadHookBinding(bindingPath, kind, profile)
			if err != nil || !found || entry.HooksVersion != hooks.ManagedHooksVersion {
				t.Fatalf("hook binding: %+v, %t, %v", entry, found, err)
			}
			hookFile := filepath.Join(profile, "hooks.json")
			if !strings.Contains(readConnectionFile(t, hookFile), "memlane") {
				t.Fatal("managed hooks missing")
			}
			if kind == agents.HostCodex {
				raw := readConnectionFile(t, filepath.Join(profile, "config.toml"))
				doc, err := agents.ParseTOML([]byte(raw))
				must(t, err)
				servers, _ := doc["mcp_servers"].(map[string]any)
				memlane, _ := servers["memlane"].(map[string]any)
				if memlane["command"] != binary {
					t.Fatalf("Codex MCP config missing: %s", raw)
				}
				must(t, os.Rename(profile, profile+"-removed"))
				withoutHost := Server{cfg: s.cfg, store: s.store}
				withoutHost.cfg.DiscoveryOptions.Kinds = []string{agents.HostPi}
				plan, err := withoutHost.planConnection(t.Context(), kind, 8)
				must(t, err)
				gone := plan.view
				if gone.OK || len(gone.Blockers) != 1 || gone.Blockers[0] != "connection_target_unavailable" {
					t.Fatalf("deleted profile still available: %+v", gone)
				}
				return
			}
			if runtime.GOOS == "darwin" {
				mcp := hooks.DefaultHostMCPConfigPath(kind, home)
				if !strings.Contains(readConnectionFile(t, mcp), "memlane") {
					t.Fatal("TRAE MCP config missing")
				}
			}
			repairTraeConnection(t, s, path, hookFile)
		})
	}
}

func requireConnectionStatus(t *testing.T, s *Server, id, status string) connectionView {
	t.Helper()
	dir := manageJSON[struct{ Connections []connectionView }](t, s, http.MethodGet, "/api/connections", "", 200)
	for _, row := range dir.Connections {
		if row.ID == id && row.Status == status {
			return row
		}
	}
	t.Fatalf("missing connection %s with status %s: %+v", id, status, dir)
	return connectionView{}
}

func readConnectionFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return string(b)
}

func repairTraeConnection(t *testing.T, s *Server, path, hookFile string) {
	t.Helper()
	legacy := decodeTestJSON[map[string]any](t, []byte(readConnectionFile(t, hookFile)))
	groups := legacy["hooks"].(map[string]any)
	groups["Stop"] = append(groups["Stop"].([]any), map[string]any{"hooks": []map[string]string{{"type": "command", "command": "echo third-party"}}})
	data, err := json.Marshal(groups)
	must(t, err)
	must(t, os.WriteFile(hookFile, data, 0o600))
	requireConnectionStatus(t, s, agents.HostTraeIDE, "configured_pending_new_session")
	path += "/repair-trae-hooks"
	preview := decodeResponse[struct {
		Repairable                bool   `json:"repairable"`
		NeedsRepair               bool   `json:"needs_hook_repair"`
		ReviewedSHA               string `json:"reviewed_sha"`
		BaselineSHA               string `json:"baseline_sha256"`
		PreservedThirdPartyGroups int    `json:"preserved_third_party_groups"`
	}](t, manage(t, s, http.MethodPost, path, `{"dry_run":true}`, 200))
	if !preview.Repairable || !preview.NeedsRepair || preview.ReviewedSHA == "" || preview.BaselineSHA == "" ||
		preview.PreservedThirdPartyGroups == 0 || readConnectionFile(t, hookFile) != string(data) {
		t.Fatalf("TRAE repair preview: %+v", preview)
	}
	body := func(rev int, operation, sha string) string {
		return fmt.Sprintf(`{"expected_revision":%d,"operation_id":%q,"reviewed_sha":%q}`, rev, operation, sha)
	}
	requireCode(t, manage(t, s, http.MethodPost, path, body(6, "repair-revision", preview.ReviewedSHA), 409), "revision_conflict")
	requireCode(t, manage(t, s, http.MethodPost, path, body(8, "repair-sha", "stale"), 409), "reviewed_preview_required")
	repaired := decodeResponse[struct {
		Revision    int    `json:"revision"`
		Repaired    bool   `json:"repaired"`
		OperationID string `json:"operation_id"`
		BackupPath  string `json:"backup_path"`
	}](t, manage(t, s, http.MethodPost, path, body(8, "repair", preview.ReviewedSHA), 200))
	if repaired.Revision != 9 || !repaired.Repaired || repaired.OperationID != "repair" || repaired.BackupPath == "" {
		t.Fatalf("TRAE repair result: %+v", repaired)
	}
	got := readConnectionFile(t, hookFile)
	migrated := decodeTestJSON[map[string]json.RawMessage](t, []byte(got))
	if migrated["hooks"] == nil || migrated["Stop"] != nil {
		t.Fatalf("TRAE events still flat: %s", got)
	}
	if !strings.Contains(got, `"version": 1`) || !strings.Contains(got, "echo third-party") ||
		readConnectionFile(t, filepath.Join(repaired.BackupPath, "0-hooks.json")) != string(data) {
		t.Fatalf("TRAE repair lost config or backup: %s", got)
	}
	row := requireConnectionStatus(t, s, agents.HostTraeIDE, "configured_pending_new_session")
	if row.NeedsHookRepair {
		t.Fatalf("TRAE still needs repair: %+v", row)
	}
}

func TestDesktopBatchReconcileAndRestart(t *testing.T) {
	home, store := t.TempDir(), openTestStore(t)
	must(t, os.Chmod(filepath.Dir(store.Path()), 0o700))
	binding := filepath.Join(home, "hook-binding.json")
	codex := filepath.Join(home, "codex")
	trae := filepath.Join(home, "trae")
	for _, dir := range []string{codex, trae} {
		must(t, os.Mkdir(dir, 0o700))
	}
	must(t, os.WriteFile(filepath.Join(codex, "config.toml"), []byte("[plugins.memlane-cognee]\nenabled = true\n"), 0o600))
	must(t, store.UpsertRegistryDefaults(t.Context(), domain.RegistryDefaults{Access: domain.AccessNone, Revision: 3}))
	cfg := Config{Store: store, Engine: newFakeEngine(), ManagementToken: testManagement, GatewayURL: "http://127.0.0.1:18790",
		HookBinaryPath: "/usr/bin/true", DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostCodex, agents.HostTraeIDE},
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex:   {ProfileDir: codex, Executable: "/usr/bin/true"},
				agents.HostTraeIDE: {ProfileDir: trae, Executable: "/usr/bin/true"},
			},
			Environ: func(name string) string {
				if name == "MEMLANE_HOOK_BINDING_FILE" {
					return binding
				}
				return ""
			},
		}}
	s, err := NewServer(cfg)
	must(t, err)
	t.Cleanup(func() { must(t, s.Shutdown(t.Context())) })
	managementFile := filepath.Join(home, "management.token")
	must(t, os.WriteFile(managementFile, []byte(testManagement), 0o600))
	client := controlplane.NewClient(controlplane.Config{URL: cfg.GatewayURL, ManagementTokenFile: managementFile})
	client.HTTP = &http.Client{Transport: connectionTestTransport(func(r *http.Request) (*http.Response, error) {
		recorder := recordTestRequest(s.Handler(), r)
		return recorder.Result(), nil
	})}
	ctx := t.Context()
	connectionPath := func(id, action string) string {
		return "/api/connections/" + url.PathEscape(id) + "/" + action
	}
	previewConnection := func(id string) (controlplane.ConnectionPreview, error) {
		var result controlplane.ConnectionPreview
		err := client.Request(ctx, http.MethodGet, connectionPath(id, "preview"), nil, &result)
		return result, err
	}
	connectionAction := func(action, id string, rev int64, op string, sha ...string) (controlplane.ConnectionActionResult, error) {
		input := map[string]any{"expected_revision": rev, "operation_id": op}
		if len(sha) != 0 {
			input["proposed_sha256"] = sha[0]
		}
		var result controlplane.ConnectionActionResult
		err := client.Request(ctx, http.MethodPost, connectionPath(id, action), input, &result)
		return result, err
	}
	operationPath := func(op string) string {
		return "/api/connections/operations/" + url.PathEscape(op)
	}
	connectionOperation := func(op string) (controlplane.ConnectionOperationReceipt, error) {
		var result controlplane.ConnectionOperationReceipt
		err := client.Request(ctx, http.MethodGet, operationPath(op), nil, &result)
		return result, err
	}
	reconcile := func(op, id, action string, revision ...int64) (controlplane.ConnectionOperationReceipt, error) {
		input := map[string]any{"instance_id": id, "action": action}
		if len(revision) == 0 {
			input["dry_run"] = true
		} else {
			input["expected_revision"] = revision[0]
		}
		var result controlplane.ConnectionOperationReceipt
		err := client.Request(ctx, http.MethodPost, operationPath(op)+"/reconcile", input, &result)
		return result, err
	}

	codexPreview, err := previewConnection(agents.HostCodex)
	must(t, err)
	if len(codexPreview.DisabledPlugins) != 1 || codexPreview.DisabledPlugins[0] != "memlane-cognee" {
		t.Fatalf("Codex migration missing from preview: %+v", codexPreview)
	}
	traePreview, err := previewConnection(agents.HostTraeIDE)
	must(t, err)
	if _, err := connectionAction("activate", agents.HostCodex, 3, "no-prepare", codexPreview.ProposedSHA256); err == nil {
		t.Fatal("activated before prepare")
	}
	rev := int64(3)
	for _, preview := range []controlplane.ConnectionPreview{codexPreview, traePreview} {
		prepareID := "prepare-" + preview.Kind
		prepared, err := connectionAction("prepare", preview.InstanceID, rev, prepareID)
		must(t, err)
		if prepared.Connection.Preview == nil || prepared.Connection.Preview.ProposedSHA != preview.ProposedSHA256 {
			t.Fatalf("%s prepared digest changed: %+v", preview.Kind, prepared)
		}
		if preview.Kind == agents.HostCodex {
			must(t, s.Shutdown(ctx))
			s, err = NewServer(cfg)
			must(t, err)
			_, err = connectionAction("prepare", preview.InstanceID, rev, prepareID)
			must(t, err)
		} else {
			a, err := store.GetAgent(ctx, agents.HostCodex)
			must(t, err)
			token := readConnectionFile(t, a.KeyFile)
			must(t, os.Remove(a.KeyFile))
			_, err = connectionAction("activate", preview.InstanceID, rev, "missing-other-key", preview.ProposedSHA256)
			var rejected *controlplane.ControlError
			if !errors.As(err, &rejected) || rejected.Status != 409 || rejected.Phase != "pre_mutation" {
				t.Fatalf("unrelated missing key did not produce a pre-mutation conflict: %v", err)
			}
			receipt, err := connectionOperation("missing-other-key")
			must(t, err)
			if receipt.Status != "complete" || receipt.Outcome != "rejected" || receipt.Phase != "pre_mutation" {
				t.Fatalf("missing key receipt: %+v", receipt)
			}
			if _, err := os.Stat(hooks.AgentKeyPath(filepath.Dir(store.Path()), agents.HostTraeIDE, trae)); !os.IsNotExist(err) {
				t.Fatalf("preflight wrote the new key: %v", err)
			}
			must(t, os.WriteFile(a.KeyFile, []byte(token), 0o600))
		}
		applied, err := connectionAction("activate", preview.InstanceID, rev, "activate-"+preview.Kind, preview.ProposedSHA256)
		if err != nil {
			t.Fatalf("%s activate: %#v", preview.Kind, err)
		}
		rev++
		if applied.Revision != rev || !applied.Connection.AgentRegistered {
			t.Fatalf("%s activation: %+v", preview.Kind, applied)
		}
	}
	codexAgent, err := store.GetAgent(ctx, agents.HostCodex)
	must(t, err)
	codexAgent.DefaultAccess = domain.AccessRead
	must(t, store.UpsertAgent(ctx, codexAgent))
	cliID := strings.TrimSuffix(filepath.Base(codexAgent.KeyFile), ".token")
	body, err := json.Marshal(map[string]any{"id": cliID, "kind": agents.HostCodex, "reconcile": true,
		"host_profile": filepath.Dir(codex) + "/./" + filepath.Base(codex), "key_file": codexAgent.KeyFile})
	must(t, err)
	reconciled := manageJSON[agentView](t, s, http.MethodPost, "/api/agents", string(body), 200)
	registered, err := store.ListAgents(ctx, false)
	must(t, err)
	if reconciled.ID != codexAgent.ID || reconciled.PrincipalID != codexAgent.PrincipalID ||
		reconciled.DefaultAccess != domain.AccessRead || len(registered) != 2 {
		t.Fatalf("CLI reconcile changed Codex identity or added another agent: %+v, %+v", reconciled, registered)
	}
	file, _, _, err := hooks.ReadHookBinding(binding, "", "")
	must(t, err)
	if len(file.Hosts) != 2 {
		t.Fatalf("batch lost a binding: %+v", file.Hosts)
	}
	// Query the original operation through a new server instance.
	must(t, s.Shutdown(ctx))
	s, err = NewServer(cfg)
	must(t, err)
	opID := "activate-" + agents.HostTraeIDE
	receipt, err := connectionOperation(opID)
	must(t, err)
	if !receipt.Recorded || receipt.Status != "complete" || receipt.Outcome != "applied" ||
		receipt.Revision != rev || receipt.Result == nil || receipt.Result.Connection.ID != agents.HostTraeIDE {
		t.Fatalf("restart receipt: %+v", receipt)
	}
	review, err := connectionAction("review", agents.HostTraeIDE, rev, "review-after-restart")
	must(t, err)
	if review.Connection.Status != "configured_pending_new_session" {
		t.Fatalf("review returned stale state: %+v", review)
	}
	checked, err := reconcile(opID, agents.HostTraeIDE, "activate", rev)
	must(t, err)
	if !checked.AlreadyComplete {
		t.Fatalf("reconcile lost the completed operation: %+v", checked)
	}
	preview, err := reconcile("dropped-before-server", agents.HostCodex, "activate")
	must(t, err)
	if preview.Recorded || !preview.Reconcilable || preview.Revision != rev {
		t.Fatalf("reconcile preview mutated the receipt: %+v", preview)
	}
	unlocked, err := reconcile("dropped-before-server", agents.HostCodex, "activate", rev)
	must(t, err)
	if !unlocked.Recorded || !unlocked.Reconciled || unlocked.Outcome != "rejected" {
		t.Fatalf("reconcile failed to unlock an unrecorded operation: %+v", unlocked)
	}

	// Move one host to a second library with an already registered legacy key.
	// The shared binding should be the only host configuration file backed up.
	other := openTestStore(t)
	must(t, os.Chmod(filepath.Dir(other.Path()), 0o700))
	must(t, other.UpsertRegistryDefaults(ctx, domain.RegistryDefaults{Access: domain.AccessNone, Revision: 10}))
	const legacyToken = "original-private-agent-token"
	legacy := filepath.Join(home, "old-codex.token")
	must(t, os.WriteFile(legacy, []byte(legacyToken), 0o644))
	codexAgent.ID, codexAgent.KeyFile = cliID, legacy
	codexAgent.HostProfile = filepath.Dir(codex) + "/./" + filepath.Base(codex)
	must(t, other.UpsertAgent(ctx, codexAgent))
	before := readConnectionFile(t, binding)
	must(t, s.Shutdown(ctx))
	cfg.Store = other
	s, err = NewServer(cfg)
	must(t, err)
	preview, err = reconcile("activate-codex", agents.HostCodex, "activate")
	must(t, err)
	if preview.Recorded {
		t.Fatal("other library returned the first library's receipt")
	}
	var repairPreview controlplane.TraeHooksRepairResult
	err = client.Request(ctx, http.MethodPost, connectionPath(agents.HostTraeIDE, "repair-trae-hooks"), map[string]bool{"dry_run": true}, &repairPreview)
	must(t, err)
	if !repairPreview.Repairable || !strings.Contains(repairPreview.DiffSummary, hooks.HostCodex) {
		t.Fatalf("TRAE repair lost the store-switch summary: %+v", repairPreview)
	}
	switchPreview, err := previewConnection(agents.HostCodex)
	must(t, err)
	if len(switchPreview.DisabledPlugins) != 2 || !strings.Contains(switchPreview.DiffSummary, hooks.HostTraeIDE) {
		t.Fatalf("store-switch impact missing: %+v", switchPreview)
	}
	_, err = connectionAction("prepare", agents.HostCodex, 10, "prepare-switch")
	must(t, err)
	_, err = connectionAction("activate", agents.HostCodex, 10, "bad-legacy-key", switchPreview.ProposedSHA256)
	var rejected *controlplane.ControlError
	if !errors.As(err, &rejected) || rejected.Status != 409 || rejected.Phase != "pre_mutation" {
		t.Fatalf("bad legacy key was not rejected before mutation: %#v", err)
	}
	if readConnectionFile(t, binding) != before {
		t.Fatal("rejected operation changed the binding")
	}
	must(t, os.Chmod(legacy, 0o600))
	switched, err := connectionAction("activate", agents.HostCodex, 10, "activate-switch", switchPreview.ProposedSHA256)
	must(t, err)
	if switched.Revision != 11 || switched.BackupPath == "" ||
		readConnectionFile(t, filepath.Join(switched.BackupPath, "0-hook-binding.json")) != before {
		t.Fatalf("store-switch revision or backup missing: %+v", switched)
	}
	a, err := other.GetAgent(ctx, codexAgent.ID)
	must(t, err)
	registered, err = other.ListAgents(ctx, false)
	must(t, err)
	if switched.Connection.ID != agents.HostCodex || len(registered) != 1 {
		t.Fatalf("desktop activation changed the response ID or duplicated the CLI agent: %+v, %+v", switched.Connection, registered)
	}
	key, err := hooks.ValidateBoundKeyFile(filepath.Dir(other.Path()), a.KeyFile)
	must(t, err)
	if key != legacyToken || readConnectionFile(t, legacy) != legacyToken {
		t.Fatal("legacy token was not preserved")
	}
	file, entry, found, err := hooks.ReadHookBinding(binding, agents.HostCodex, codex)
	must(t, err)
	if !found || entry.AgentID != cliID || len(file.Hosts) != 1 || len(file.Hosts[agents.HostCodex]) != 1 {
		t.Fatalf("store switch left stale connections: %+v", file.Hosts)
	}
	plan, err := s.planConnection(ctx, agents.HostCodex, 11)
	must(t, err)
	if plan.agent.ID != a.ID || plan.agent.KeyFile != a.KeyFile {
		t.Fatalf("desktop preview changed identity or existing key: %+v", plan.agent)
	}
}

func TestConnectionOperationByteLimit(t *testing.T) {
	s := Server{store: openTestStore(t)}
	for i := range 3 {
		op := storedConnectionOperation{connectionOperation: connectionOperation{
			OperationID: fmt.Sprint(i), Recorded: true, Status: "complete", Result: strings.Repeat("x", 100<<10),
		}}
		must(t, s.saveConnectionOperation(op))
	}
	ops, err := s.connectionOperations()
	must(t, err)
	raw := readConnectionFile(t, s.connectionOperationsPath())
	if len(raw) > 256<<10 || len(ops) != 2 || ops[0].OperationID != "1" || ops[1].OperationID != "2" {
		t.Fatalf("receipt retention = %d bytes, %d operations", len(raw), len(ops))
	}
	pruned, found, err := s.connectionReceipt("0")
	must(t, err)
	if found || pruned.Reconcilable {
		t.Fatalf("a pruned operation is unsafe to reconcile: %+v", pruned)
	}
}

type connectionTestTransport func(*http.Request) (*http.Response, error)

func (f connectionTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
