package hooks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
