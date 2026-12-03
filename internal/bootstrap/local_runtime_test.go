package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
	"time"
)

func nativeTestAssets() fstest.MapFS {
	return fstest.MapFS{
		"engine/agents/pi/memlane.ts":        {Data: []byte("export {}")},
		"engine/prompts/native.txt":          {Data: []byte("native prompt")},
		"web/official-graph/dist/index.html": {Data: []byte("<title>Graph</title>")},
	}
}

func TestPrepareAndOpenNativeLocalRuntime(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	root := privateTestRoot(t)
	config := filepath.Join(root, "runtime.json")
	components := filepath.Join(root, "components")
	assets := nativeTestAssets()
	opts := EnvironmentOptions{Root: components}
	status, err := InspectLocalRuntime(t.Context(), config, "", assets, opts)
	if err != nil || status.State != "stopped" || status.Detail != "" || len(status.Plan.Items) != 1 ||
		status.Plan.Items[0].Requirement.ID != "native-engine" || status.Plan.Items[0].Observation.Status != Available {
		t.Fatalf("inspect = %+v, %v", status, err)
	}
	if _, err := os.Stat(components); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspect wrote components: %v", err)
	}
	prepared, err := PrepareLocalRuntime(t.Context(), config, "", assets, opts)
	if err != nil || prepared.StoreRoot != filepath.Join(root, "library") {
		t.Fatalf("prepare = %+v, %v", prepared, err)
	}
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["engine"] != "native" || doc["store_root"] != prepared.StoreRoot ||
		doc["resources_dir"] != prepared.Resources || doc["gateway_url"] == "" || doc["gateway_url"] != doc["completion_url"] {
		t.Fatalf("unexpected runtime configuration: %v", doc)
	}
	for _, name := range []string{"python", "official_source", "official_archive", "service_environment_file", "service_url", "engine_url"} {
		if _, present := doc[name]; present {
			t.Fatalf("runtime configuration contains %s", name)
		}
	}
	for _, name := range []string{"owner.token", "completion.token", "management.token"} {
		file := filepath.Join(prepared.StoreRoot, name)
		if err := validatePrivateToken(file); err != nil {
			t.Fatalf("invalid %s: %v", name, err)
		}
	}
	opened, err := OpenLocalRuntime(config, "")
	if err != nil || opened.StoreRoot != prepared.StoreRoot || opened.Resources != prepared.Resources {
		t.Fatalf("open = %+v, %v", opened, err)
	}
	upgrades := nativeTestAssets()
	upgrades["engine/prompts/native.txt"].Data = []byte("updated native prompt")
	staged, err := PrepareLocalRuntimeForUpgrade(t.Context(), config, "", upgrades, opts)
	if err != nil || staged.StoreRoot != prepared.StoreRoot || staged.Resources == prepared.Resources {
		t.Fatalf("upgrade = %+v, %v", staged, err)
	}
	if after, err := os.ReadFile(config); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("upgrade staging changed binding: %v", err)
	}
	refreshed, err := PrepareLocalRuntime(t.Context(), config, "", upgrades, opts)
	if err != nil || refreshed.Resources != staged.Resources {
		t.Fatalf("refresh = %+v, %v", refreshed, err)
	}
	binding, err := loadFirstRuntimeConfig(config)
	if err != nil || binding.ResourcesDir != staged.Resources {
		t.Fatalf("daemon resource binding = %q, %v", binding.ResourcesDir, err)
	}
	doc["python"] = "/legacy/venv/bin/python"
	doc["official_source"] = "/legacy/source"
	legacyBytes, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, legacyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	legacyOpened, err := OpenLocalRuntime(config, "")
	if err != nil || legacyOpened.StoreRoot != prepared.StoreRoot {
		t.Fatalf("open legacy runtime.json = %+v, %v", legacyOpened, err)
	}

}

func TestStartLocalRuntimeUsesNativeHealthAndReusesOwner(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher_native", nil)
	cfg, err := loadFirstRuntimeConfig(fix.configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Root, cfg.StoreRoot = "", fix.storeRoot
	cfg.Engine, cfg.ServiceURL, cfg.TokenFile = "native", "", ""
	cfg.GatewayURL, cfg.CompletionURL = cfg.Control.URL, cfg.Control.URL
	writeBootstrapTestJSON(t, fix.configPath, cfg)
	assets := nativeTestAssets()
	opts := EnvironmentOptions{Root: filepath.Join(fix.parent, "components")}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ShutdownExternalRuntime(cleanup, fix.configPath); err != nil {
			t.Error(err)
		}
	})
	if err := StartLocalRuntime(ctx, fix.configPath, prepared.Executable, assets, opts); err != nil {
		t.Fatal(err)
	}
	first, err := InspectOwnerRuntimeStatus(ctx, fix.configPath, opts.Root, assets)
	if err != nil || first.State != "ready" || first.RunningRuntimeHash == "" {
		t.Fatalf("native owner = %+v, %v", first, err)
	}
	if err := StartLocalRuntime(ctx, fix.configPath, prepared.Executable, assets, opts); err != nil {
		t.Fatal(err)
	}
	second, err := InspectOwnerRuntimeStatus(ctx, fix.configPath, opts.Root, assets)
	if err != nil || second.OwnerFingerprint != first.OwnerFingerprint {
		t.Fatalf("start did not reuse owner: %+v, %v", second, err)
	}
}

func TestInitializeNativeStoreReusesIdentityAndToken(t *testing.T) {
	parent := privateTestRoot(t)
	env := environment{Options: EnvironmentOptions{Root: filepath.Join(parent, "components")},
		plan: Plan{Items: []Item{{Observation: Observation{Status: Available}}}},
	}
	root := filepath.Join(parent, "library")
	first, err := env.InitializeStore(t.Context(), root, nativeTestAssets())
	if err != nil {
		t.Fatal(err)
	}
	token, err := readFirstRuntimeSecretFile(first.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := env.InitializeStore(t.Context(), root, nativeTestAssets())
	if err != nil || first != second || second.Receipt.SourceCommit != "native" ||
		second.Receipt.OwnerID != "native-local" || second.Receipt.KeyID != "native-local" || !second.Receipt.StorageInitialized {
		t.Fatalf("native receipt changed on retry: %+v, %v", second, err)
	}
	if again, err := readFirstRuntimeSecretFile(second.TokenFile); err != nil || !bytes.Equal(again, token) {
		t.Fatalf("owner token changed on retry: %v", err)
	}
}

func TestInitializeNativeStoreRejectsLegacyLocations(t *testing.T) {
	home := privateTestRoot(t)
	t.Setenv("HOME", home)
	env := environment{Options: EnvironmentOptions{Root: filepath.Join(home, "components")},
		plan: Plan{Items: []Item{{Observation: Observation{Status: Available}}}},
	}
	legacy := filepath.Join(home, ".memlane", "library")
	if _, err := env.InitializeStore(t.Context(), legacy, nativeTestAssets()); err == nil {
		t.Fatal("native initialization accepted the legacy default library")
	}
	for _, marker := range []string{"cognee_db", "cache.db", "system/databases/cognee_db", "cognee.lancedb", "cognee_graph_kuzu"} {
		root := privateTestRoot(t)
		path := filepath.Join(root, marker)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("legacy"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := env.InitializeStore(t.Context(), root, nativeTestAssets()); err == nil {
			t.Fatalf("native initialization accepted legacy marker %s", marker)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "legacy" {
			t.Fatalf("legacy marker %s changed: %q, %v", marker, got, err)
		}
		if _, err := os.Stat(filepath.Join(root, ".memlane-first-store.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy library claimed: %v", err)
		}
	}
}
func TestColdRuntimePreparationRecognizesPeerBindingWithoutReinitializing(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	cfg, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.GenerationFile = filepath.Join(cfg.Root, "generation.json")
	if err := os.Remove(prepared.ConfigPath); err != nil {
		t.Fatal(err)
	}
	prospective, err := ProspectiveStoreRoot(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	env := environment{
		Options:          EnvironmentOptions{Root: filepath.Join(prepared.HostHome, "components")},
		prospectiveStore: prospective,
	}
	// The second caller observed absence. The first caller publishes the
	// complete binding before either of the second caller's rechecks runs.
	writeBootstrapTestJSON(t, prepared.ConfigPath, cfg)
	checks := []struct {
		name    string
		prepare func() error
	}{
		{"after preflight", func() error {
			_, err := env.PrepareFirstRuntime(t.Context(), prepared.ConfigPath, nil)
			return err
		}},
		{"after acquiring publication lock", func() error {
			_, err := env.initializeRuntimeBinding(t.Context(), prepared.ConfigPath, prospective, nil)
			return err
		}},
	}
	raw, err := os.ReadFile(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			err := check.prepare()
			var binding concurrentRuntimeBinding
			if !errors.As(err, &binding) || binding.verify(cfg) != nil {
				t.Fatalf("verified peer binding was not reused: %v", err)
			}
		})
	}
	if data, err := os.ReadFile(prepared.ConfigPath); err != nil || !bytes.Equal(data, raw) {
		t.Fatal("peer's configuration changed", err)
	}
	if _, err := os.Stat(env.Options.Root); !os.IsNotExist(err) {
		t.Fatalf("peer adoption tried to prepare another component or store: %v", err)
	}
	env.prospectiveStore = filepath.Join(prepared.HostHome, "other-library")
	var binding concurrentRuntimeBinding
	if _, err := env.PrepareFirstRuntime(t.Context(), prepared.ConfigPath, nil); err == nil || errors.As(err, &binding) {
		t.Fatalf("accepted a peer configuration bound to another store: %v", err)
	}
}
