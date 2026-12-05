package bootstrap

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestColdRuntimePreparationRecognizesPeerBindingWithoutReinitializing(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	cfg := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	prospective, err := ProspectiveStoreRoot(prepared.ConfigPath)
	requireNoError(t, err)
	env := environment{
		Options:          EnvironmentOptions{Root: filepath.Join(prepared.HostHome, "components")},
		prospectiveStore: prospective,
	}
	// A peer published the configuration after preflight and before staging.
	raw := readTestFile(t, prepared.ConfigPath)
	resources, peer, err := env.initializeRuntimeBinding(t.Context(), prepared.ConfigPath, prospective, nil)
	requireTestf(t, err == nil && resources == "" && peer.First != nil && peer.sameStore(cfg), "peer binding was not reused: %v", err)
	requireMissing(t, env.Options.Root)

	binding, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, testRuntimeAssets("peer"), true)
	requireNoError(t, err)
	requireEqual(t, binding.StoreRoot, cfg.Root)
	requireFileContent(t, prepared.ConfigPath, raw)
	requireMissing(t, filepath.Join(cfg.Root, ".memlane-first-store.json"))

	env.prospectiveStore = filepath.Join(prepared.HostHome, "other-library")
	_, err = env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, nil, false)
	if !errors.Is(err, errStoreBindingChanged) {
		t.Fatalf("accepted a peer configuration bound to another store: %v", err)
	}
}
