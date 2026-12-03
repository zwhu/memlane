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
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(keysDir, filename)
	if err := os.WriteFile(keyPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(traexProfile, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Create binding file (0600).
	changed, err := UpsertHookBinding(bindingPath, storeA, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-1",
		KeyFile:    keyACodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	if err != nil || !changed {
		t.Fatalf("first UpsertHookBinding: changed=%v err=%v", changed, err)
	}
	info, err := os.Stat(bindingPath)
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil || changed {
		t.Fatalf("idempotent UpsertHookBinding: changed=%v err=%v", changed, err)
	}

	// 2. Same-store merge preserves existing host and updates gateway_url.
	changed, err = UpsertHookBinding(bindingPath, storeA, "http://127.0.0.1:18791", HookBindingUpdate{
		Host:       HostTraeX,
		ProfileDir: traexProfile,
		AgentID:    "traex-1",
		KeyFile:    keyATraeX,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	if err != nil || !changed {
		t.Fatalf("merge UpsertHookBinding: changed=%v err=%v", changed, err)
	}
	file, codexEntry, found, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	if err != nil || !found {
		t.Fatalf("ReadHookBinding codex after merge: found=%v err=%v", found, err)
	}
	if file.GatewayURL != "http://127.0.0.1:18791" || codexEntry.GatewayURL != "http://127.0.0.1:18791" {
		t.Fatalf("expected port refresh on same-store merge, got file=%q entry=%q", file.GatewayURL, codexEntry.GatewayURL)
	}

	// 3. Switching store clears old store's hosts completely.
	previewChanged, _, err := PreviewHookBindingUpsert(bindingPath, storeB, "http://127.0.0.1:18792", []HookBindingUpdate{{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-b",
		KeyFile:    keyBCodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	}}, false)
	if err != nil || !previewChanged {
		t.Fatalf("PreviewHookBindingUpsert switch store: changed=%v err=%v", previewChanged, err)
	}
	changed, err = UpsertHookBinding(bindingPath, storeB, "http://127.0.0.1:18792", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: codexProfile,
		AgentID:    "codex-b",
		KeyFile:    keyBCodex,
		BinaryPath: "/Applications/Memlane.app/Contents/MacOS/Memlane",
	})
	if err != nil || !changed {
		t.Fatalf("store switch UpsertHookBinding: changed=%v err=%v", changed, err)
	}
	_, _, foundTraeX, err := ReadHookBinding(bindingPath, HostTraeX, traexProfile)
	if err != nil || foundTraeX {
		t.Fatalf("expected old store traex entry cleared on store switch, found=%v err=%v", foundTraeX, err)
	}
	_, codexB, foundCodexB, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	if err != nil || !foundCodexB || codexB.KeyFile != keyBCodex {
		t.Fatalf("expected store B codex entry, found=%v entry=%+v err=%v", foundCodexB, codexB, err)
	}

	// 4. Uninstall removes host entry cleanly.
	removed, err := RemoveHookBinding(bindingPath, HostCodex, codexProfile)
	if err != nil || !removed {
		t.Fatalf("RemoveHookBinding: removed=%v err=%v", removed, err)
	}
	_, _, foundAfterRemove, err := ReadHookBinding(bindingPath, HostCodex, codexProfile)
	if err != nil || foundAfterRemove {
		t.Fatalf("expected codex entry removed, found=%v err=%v", foundAfterRemove, err)
	}
}

func TestHookBindingCanonicalProfileKeyAndSymlinkAlias(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	bindingPath := filepath.Join(stateDir, "hook-binding.json")
	store := filepath.Join(root, "store")
	keyFile := createTestStoreKey(t, store, "codex.token", "tok-alias")

	realProfile := filepath.Join(root, "real-codex")
	if err := os.MkdirAll(realProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasProfile := filepath.Join(root, "alias-codex")
	if err := os.Symlink(realProfile, aliasProfile); err != nil {
		t.Fatal(err)
	}

	// Write via symlink alias, read via real path (and vice versa).
	if _, err := UpsertHookBinding(bindingPath, store, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: aliasProfile,
		KeyFile:    keyFile,
	}); err != nil {
		t.Fatal(err)
	}
	_, entry, found, err := ReadHookBinding(bindingPath, HostCodex, realProfile)
	if err != nil || !found || entry.KeyFile != keyFile {
		t.Fatalf("ReadHookBinding via real path failed: found=%v entry=%+v err=%v", found, entry, err)
	}

	// On macOS, /var/... and /private/var/... must resolve to the same canonical key.
	if runtime.GOOS == "darwin" && strings.HasPrefix(realProfile, "/var/") {
		privateProfile := "/private" + realProfile
		_, entry2, found2, err := ReadHookBinding(bindingPath, HostCodex, privateProfile)
		if err != nil || !found2 || entry2.KeyFile != keyFile {
			t.Fatalf("ReadHookBinding via /private/var alias failed: found=%v err=%v", found2, err)
		}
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
	if err != nil {
		t.Fatalf("ReadHookBinding after concurrent writes: %v", err)
	}
	if len(file.Hosts[HostCodex]) != workers {
		t.Fatalf("expected %d codex bindings, got %d", workers, len(file.Hosts[HostCodex]))
	}
}

func TestHookBindingSecurityRejections(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := filepath.Join(root, "store")
	goodKey := createTestStoreKey(t, store, "codex.token", "good-tok")
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-existing 0775 stateDir rejected with chmod 700 hint.
	wideState := filepath.Join(root, "wide-state")
	if err := os.MkdirAll(wideState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wideState, 0o775); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wideState, 0o700) })
	_, err := UpsertHookBinding(filepath.Join(wideState, "hook-binding.json"), store, "http://127.0.0.1:18790", HookBindingUpdate{
		Host:       HostCodex,
		ProfileDir: profile,
		KeyFile:    goodKey,
	})
	if err == nil || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("expected 0775 stateDir error with chmod 700 hint, got: %v", err)
	}

	// 2. Escaped key_file outside <store_root>/agent-keys/ rejected.
	outsideKey := filepath.Join(root, "outside.token")
	if err := os.WriteFile(outsideKey, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateBoundKeyFile(store, outsideKey); err == nil {
		t.Fatal("expected outside key_file to be rejected")
	}

	// 3. 0775 agent-keys dir rejected with chmod 700 hint.
	keysDir := filepath.Join(store, "agent-keys")
	if err := os.Chmod(keysDir, 0o775); err != nil {
		t.Fatal(err)
	}
	_, err = ValidateBoundKeyFile(store, goodKey)
	if err == nil || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("expected 0775 agent-keys error with chmod 700 hint, got: %v", err)
	}
	if err := os.Chmod(keysDir, 0o700); err != nil {
		t.Fatal(err)
	}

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
	if err := os.Symlink(bindingPath, symBinding); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadHookBinding(symBinding, HostCodex, profile); err == nil {
		t.Fatal("expected symlink binding file to be rejected")
	}
	if err := os.Chmod(bindingPath, 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err != nil || gotState != customState {
		t.Fatalf("UserStateDir = (%q, %v), want %q", gotState, err, customState)
	}

	// Installed app binary is preserved as-is.
	installed := "/Applications/Memlane.app/Contents/MacOS/Memlane"
	gotPath, isDev, err := ResolveStableHookBinary(installed, root, env)
	if err != nil || isDev || gotPath != installed {
		t.Fatalf("ResolveStableHookBinary(installed) = (%q, %v, %v)", gotPath, isDev, err)
	}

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
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanHookBindingUpsert(path, store, gateway, []HookBindingUpdate{update}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, original); err != nil {
		t.Fatal(err)
	}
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
