package bootstrap

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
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

func TestWriteFirstRuntimeConfigSeedsDefaultCommonDataset(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	root := filepath.Join(base, "library-native")
	requireNoError(t, os.MkdirAll(root, 0o700))
	tokenFile := filepath.Join(root, "owner.token")
	requireNoError(t, ensurePrivateToken(tokenFile))
	configPath := filepath.Join(base, "runtime.json")
	store := StoreResult{
		Receipt:   StoreReceipt{Schema: 1, StoreID: "0123456789abcdef0123456789abcdef", StorageInitialized: true},
		Root:      root,
		TokenFile: tokenFile,
		Resources: filepath.Join(base, "resources"),
	}
	requireNoError(t, writeFirstRuntimeConfig(configPath, store))

	raw, err := os.ReadFile(configPath)
	requireNoError(t, err)
	var parsed struct {
		CommonDatasets []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			DatasetID string `json:"dataset_id"`
		} `json:"common_datasets"`
	}
	requireNoError(t, json.Unmarshal(raw, &parsed))
	if len(parsed.CommonDatasets) != 1 ||
		parsed.CommonDatasets[0].ID != domain.DefaultCommonID ||
		parsed.CommonDatasets[0].Name != domain.DefaultCommonName ||
		parsed.CommonDatasets[0].DatasetID != domain.DefaultCommonDatasetID {
		t.Fatalf("common_datasets = %+v, want single default common entry", parsed.CommonDatasets)
	}
}
