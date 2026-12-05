package hooks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func createTestStoreKey(t *testing.T, storeRoot, filename, token string) string {
	t.Helper()
	keysDir := filepath.Join(storeRoot, "agent-keys")
	requireOK(t, os.MkdirAll(keysDir, 0o700))
	requireOK(t, os.Chmod(keysDir, 0o700))
	keyPath := filepath.Join(keysDir, filename)
	requireOK(t, os.WriteFile(keyPath, []byte(token+"\n"), 0o600))
	return keyPath
}

func TestHookBindingLifecycleAndStoreSwitch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	bindingPath := filepath.Join(stateDir, "hook-binding.json")

	storeA := filepath.Join(root, "store-a")
	storeB := filepath.Join(root, "store-b")
	keyACodex := createTestStoreKey(t, storeA, "codex-a.token", "tok-a-codex")
	keyATraeX := createTestStoreKey(t, storeA, "traex-a.token", "tok-a-traex")
	keyBCodex := createTestStoreKey(t, storeB, "codex-b.token", "tok-b-codex")

	codexProfile := filepath.Join(root, ".codex")
	traexProfile := filepath.Join(root, ".trae")
	requireOK(t, os.MkdirAll(codexProfile, 0o700))
	requireOK(t, os.MkdirAll(traexProfile, 0o700))

	// 1. Create binding file (0600).
	changed, err := UpsertHookBinding(bindingPath, storeA, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-1",
		KeyFile:    keyACodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	reject(t, err != nil || !changed, "first UpsertHookBinding: changed=%v err=%v", changed, err)
	info, err := os.Stat(bindingPath)
	requireOK(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("binding file perm = %04o, want 0600", info.Mode().Perm())
	}

	// Idempotent upsert reports changed=false.
	changed, err = UpsertHookBinding(bindingPath, storeA, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-1",
		KeyFile:    keyACodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	reject(t, err != nil || changed, "idempotent UpsertHookBinding: changed=%v err=%v", changed, err)

	// 2. Same-store merge preserves existing host and updates gateway_url.
	changed, err = UpsertHookBinding(bindingPath, storeA, "http://127.0.0.1:18791", HookBindingUpdate{
		Host:       HostTraeX,
		ProfileDir: traexProfile,
		AgentID:    "traex-1",
		KeyFile:    keyATraeX,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	reject(t, err != nil || !changed, "merge UpsertHookBinding: changed=%v err=%v", changed, err)
	file, codexEntry, found, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	reject(t, err != nil || !found, "ReadHookBinding codex after merge: found=%v err=%v", found, err)
	reject(t, file.GatewayURL != "http://127.0.0.1:18791" || codexEntry.GatewayURL != "http://127.0.0.1:18791", "expected port refresh on same-store merge, got file=%q entry=%q", file.GatewayURL, codexEntry.GatewayURL)

	// 3. Switching store clears old store's hosts completely.
	previewChanged, _, err := PreviewHookBindingUpsert(bindingPath, storeB, "http://127.0.0.1:18792", []HookBindingUpdate{{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-b",
		KeyFile:    keyBCodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	}}, false)
	reject(t, err != nil || !previewChanged, "PreviewHookBindingUpsert switch store: changed=%v err=%v", previewChanged, err)
	changed, err = UpsertHookBinding(bindingPath, storeB, "http://127.0.0.1:18792", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-b",
		KeyFile:    keyBCodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	reject(t, err != nil || !changed, "store switch UpsertHookBinding: changed=%v err=%v", changed, err)
	_, _, foundTraeX, err := ReadHookBinding(bindingPath, HostTraeX, traexProfile)
	reject(t, err != nil || foundTraeX, "expected old store traex entry cleared on store switch, found=%v err=%v", foundTraeX, err)
	_, codexB, foundCodexB, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	reject(t, err != nil || !foundCodexB || codexB.KeyFile != keyBCodex, "expected store B codex entry, found=%v entry=%+v err=%v", foundCodexB, codexB, err)

	// 4. Uninstall removes host entry cleanly.
	removed, err := RemoveHookBinding(bindingPath, HostCodex, codexProfile)
	reject(t, err != nil || !removed, "RemoveHookBinding: removed=%v err=%v", removed, err)
	_, _, foundAfterRemove, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	reject(t, err != nil || foundAfterRemove, "expected codex entry removed, found=%v err=%v", foundAfterRemove, err)
}

func TestHookBindingCanonicalProfileKeyAndSymlinkAlias(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	store := filepath.Join(root, "store")
	keyFile := createTestStoreKey(t, store, "codex.token", "tok-alias")

	realProfile := filepath.Join(root, "real-codex")
	requireOK(t, os.MkdirAll(realProfile, 0o700))
	aliasProfile := filepath.Join(root, "alias-codex")
	requireOK(t, os.Symlink(realProfile, aliasProfile))

	// Write via symlink alias, read via real path (and vice versa).
	if _, err := UpsertHookBinding(bindingPath, store, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: aliasProfile,
		KeyFile:    keyFile,
	}); err != nil {
		t.Fatal(err)
	}
	_, entry, found, err := ReadHookBinding(bindingPath, HostCodex, realProfile)
	reject(t, err != nil || !found || entry.KeyFile != keyFile, "ReadHookBinding via real path failed: found=%v entry=%+v err=%v", found, entry, err)

	// On macOS, /var/... and /private/var/... must resolve to the same canonical key.
	if runtime.GOOS == "darwin" && strings.HasPrefix(realProfile, "/var/") {
		privateProfile := "/private" + realProfile
		_, entry2, found2, err := ReadHookBinding(bindingPath, HostCodex, privateProfile)
		reject(t, err != nil || !found2 || entry2.KeyFile != keyFile, "ReadHookBinding via /private/var alias failed: found=%v err=%v", found2, err)
	}
}

func TestHookBindingConcurrentFlock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bindingPath := filepath.Join(root, "state", "hook-binding.json")
	store := filepath.Join(root, "store")

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			profile := filepath.Join(root, fmt.Sprintf("profile-%d", idx))
			if err := os.MkdirAll(profile, 0o700); err != nil {
				errs <- err
				return
			}
			keyFile := createTestStoreKey(t, store, fmt.Sprintf("codex-%d.token", idx), fmt.Sprintf("tok-%d", idx))
			_, err := UpsertHookBinding(bindingPath, store, "http://127.0.0.1:18790", HookBindingUpdate{
				Host:       HostCodex,
				ProfileDir: profile,
				KeyFile:    keyFile,
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UpsertHookBinding error: %v", err)
	}

	file, _, _, err := ReadHookBinding(bindingPath, "", "")
	reject(t, err != nil, "ReadHookBinding after concurrent writes: %v", err)
	reject(t, len(file.Hosts[HostCodex]) != workers, "expected %d codex bindings, got %d", workers, len(file.Hosts[HostCodex]))
}

func TestHookBindingSecurityRejections(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := filepath.Join(root, "store")
	goodKey := createTestStoreKey(t, store, "codex.token", "good-tok")
	profile := filepath.Join(root, ".codex")
	requireOK(t, os.MkdirAll(profile, 0o700))

	// 1. Pre-existing 0775 stateDir rejected with chmod 700 hint.
	wideState := filepath.Join(root, "wide-state")
	requireOK(t, os.MkdirAll(wideState, 0o700))
	requireOK(t, os.Chmod(wideState, 0o775))
	t.Cleanup(func() { _ = os.Chmod(wideState, 0o700) })
	_, err := UpsertHookBinding(filepath.Join(wideState, "hook-binding.json"), store, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: profile,
		KeyFile:    goodKey,
	})
	reject(t, err == nil || !strings.Contains(err.Error(), "chmod 700"), "expected 0775 stateDir error with chmod 700 hint, got: %v", err)

	// 2. Escaped key_file outside <store_root>/agent-keys/ rejected.
	outsideKey := filepath.Join(root, "outside.token")
	requireOK(t, os.WriteFile(outsideKey, []byte("secret"), 0o600))
	if _, err := ValidateBoundKeyFile(store, outsideKey); err == nil {
		t.Fatal("expected outside key_file to be rejected")
	}

	// 3. 0775 agent-keys dir rejected with chmod 700 hint.
	keysDir := filepath.Join(store, "agent-keys")
	requireOK(t, os.Chmod(keysDir, 0o775))
	_, err = ValidateBoundKeyFile(store, goodKey)
	reject(t, err == nil || !strings.Contains(err.Error(), "chmod 700"), "expected 0775 agent-keys error with chmod 700 hint, got: %v", err)
	requireOK(t, os.Chmod(keysDir, 0o700))

	// 4. Symlink and 0644 binding file rejected.
	stateDir := filepath.Join(root, "state")
	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	if _, err := UpsertHookBinding(bindingPath, store, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: profile,
		KeyFile:    goodKey,
	}); err != nil {
		t.Fatal(err)
	}
	symBinding := filepath.Join(stateDir, "sym-binding.json")
	requireOK(t, os.Symlink(bindingPath, symBinding))
	if _, _, _, err := ReadHookBinding(symBinding, HostCodex, profile); err == nil {
		t.Fatal("expected symlink binding file to be rejected")
	}
	requireOK(t, os.Chmod(bindingPath, 0o644))
	if _, _, _, err := ReadHookBinding(bindingPath, HostCodex, profile); err == nil {
		t.Fatal("expected 0644 binding file to be rejected")
	}
}

func TestUserStateDirAndResolveStableHookBinary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	customState := filepath.Join(root, "isolated-state")
	env := func(k string) string {
		if k == "MEMLANE_STATE_DIR" {
			return customState
		}
		return ""
	}
	gotState, err := UserStateDir(root, env)
	reject(t, err != nil || gotState != customState, "UserStateDir = (%q, %v), want %q", gotState, err, customState)

	// Installed app binary is preserved as-is.
	installed := "/Applications/Memlane.app/Contents/MacOS/Memlane"
	gotPath, isDev, err := ResolveStableHookBinary(installed, root, env)
	reject(t, err != nil || isDev || gotPath != installed, "ResolveStableHookBinary(installed) = (%q, %v, %v)", gotPath, isDev, err)

	// Ephemeral go-build binary resolves to <state_dir>/dev/...
	ephemeral := filepath.Join(os.TempDir(), "go-build12345", "b001", "exe", "memlane")
	gotPath, isDev, err = ResolveStableHookBinary(ephemeral, root, env)
	if err != nil || !isDev || gotPath != DevStagedExecutablePath(customState) {
		t.Fatalf("ResolveStableHookBinary(ephemeral) = (%q, %v, %v), want %q", gotPath, isDev, err, DevStagedExecutablePath(customState))
	}

	// ResolveHookBinary must not let legacy cache/dev-bin hijack an installed app fallback.
	store := filepath.Join(root, "store")
	legacyDevBin := filepath.Join(store, "cache", "dev-bin", "Memlane.app", "Contents", "MacOS", "Memlane")
	if err := RecordSyncedHookBinaries(store, []SyncedHookBinary{{
		Host:       HostCodex,
		ConfigDir:  filepath.Join(root, ".codex"),
		BinaryPath: legacyDevBin,
	}}); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveHookBinary(store, HostCodex, filepath.Join(root, ".codex"), installed); resolved != installed {
		t.Fatalf("ResolveHookBinary was hijacked by legacy cache/dev-bin: got %q, want %q", resolved, installed)
	}
}

func TestBindingRejectsOutsideKeyBeforePublishing(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	outsideKey := createTestStoreKey(t, filepath.Join(root, "other-store"), "codex.token", "secret")
	path := filepath.Join(root, "state", "hook-binding.json")
	update := HookBindingUpdate{Host: HostCodex, ProfileDir: filepath.Join(root, ".codex"), KeyFile: outsideKey}
	const gateway = "http://127.0.0.1:18790"
	if _, _, err := PreviewHookBindingUpsert(path, store, gateway, []HookBindingUpdate{update}, false); err == nil {
		t.Fatal("preview accepted a key from another store")
	}
	if _, err := UpsertHookBinding(path, store, gateway, update); err == nil {
		t.Fatal("publish accepted a key from another store")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected binding should not be published: %v", err)
	}
}

func TestBindingApplyRejectsChangedBaselineBeforeHostEdit(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	path := filepath.Join(root, "state", "hook-binding.json")
	update := HookBindingUpdate{
		Host: HostCodex, ProfileDir: filepath.Join(root, ".codex"),
		KeyFile: createTestStoreKey(t, store, "codex.token", "secret"),
	}
	plan, err := PlanHookBindingUpsert(path, store, "http://127.0.0.1:18790", []HookBindingUpdate{update}, false)
	requireOK(t, err)
	if _, err := UpsertHookBinding(path, store, "http://127.0.0.1:18791", update); err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Apply(func() error {
		t.Fatal("host edit ran with a stale binding baseline")
		return nil
	}); !errors.Is(err, ErrHookBindingChanged) {
		t.Fatalf("apply with stale baseline returned %v", err)
	}
}

func TestBindingPlanAndApplyRejectSymlinkAncestors(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	update := HookBindingUpdate{
		Host: HostCodex, ProfileDir: filepath.Join(root, ".codex"),
		KeyFile: createTestStoreKey(t, store, "codex.token", "secret"),
	}
	const gateway = "http://127.0.0.1:18790"
	original := filepath.Join(root, "profiles")
	real := filepath.Join(root, "moved")
	path := filepath.Join(original, "private", "hook-binding.json")
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0o700))
	plan, err := PlanHookBindingUpsert(path, store, gateway, []HookBindingUpdate{update}, false)
	requireOK(t, err)
	requireOK(t, os.Rename(original, real))
	requireOK(t, os.Symlink(real, original))
	if _, err := PlanHookBindingUpsert(path, store, gateway, []HookBindingUpdate{update}, false); err == nil {
		t.Fatal("preview accepted a symlink ancestor")
	}
	if _, err := plan.Apply(func() error {
		t.Fatal("host edit ran after the binding ancestor became a symlink")
		return nil
	}); err == nil {
		t.Fatal("apply accepted a symlink ancestor")
	}
	if _, _, _, _, err := ResolveHookBinding(path, HostCodex, update.ProfileDir); err == nil || errors.Is(err, ErrHookBindingMissing) {
		t.Fatalf("reader did not fail closed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(real, "private", "hook-binding.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("binding was published through the symlink: %v", err)
	}
}
