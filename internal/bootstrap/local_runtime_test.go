package bootstrap

import (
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
		piExtensionPath:                      {Data: []byte("export {}")},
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
	requireTestf(t, err == nil && prepared.StoreRoot == filepath.Join(root, "library"), "prepare = %+v, %v", prepared, err)
	data := readTestFile(t, config)
	var doc map[string]any
	requireNoError(t, json.Unmarshal(data, &doc))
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
	requireTestf(t, err == nil && opened.StoreRoot == prepared.StoreRoot && opened.Resources == prepared.Resources, "open = %+v, %v", opened, err)
	upgrades := nativeTestAssets()
	upgrades["engine/prompts/native.txt"].Data = []byte("updated native prompt")
	staged, err := PrepareLocalRuntimeForUpgrade(t.Context(), config, "", upgrades, opts)
	requireTestf(t, err == nil && staged.StoreRoot == prepared.StoreRoot && staged.Resources != prepared.Resources, "upgrade = %+v, %v", staged, err)
	requireFileContent(t, config, data)
	refreshed, err := PrepareLocalRuntime(t.Context(), config, "", upgrades, opts)
	requireTestf(t, err == nil && refreshed.Resources == staged.Resources, "refresh = %+v, %v", refreshed, err)
	binding, err := loadFirstRuntimeConfig(config)
	requireTestf(t, err == nil && binding.ResourcesDir == staged.Resources, "daemon resource binding = %q, %v", binding.ResourcesDir, err)
	doc["python"] = "/legacy/venv/bin/python"
	doc["official_source"] = "/legacy/source"
	legacyBytes, err := json.MarshalIndent(doc, "", "  ")
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(config, legacyBytes, 0600))
	legacyOpened, err := OpenLocalRuntime(config, "")
	requireTestf(t, err == nil && legacyOpened.StoreRoot == prepared.StoreRoot, "open legacy runtime.json = %+v, %v", legacyOpened, err)
}

func TestStartLocalRuntimeUsesNativeHealthAndReusesOwner(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher_native", nil)
	cfg := mustLoadRuntimeConfig(t, fix.configPath)
	cfg.Root, cfg.StoreRoot = "", fix.storeRoot
	cfg.Engine, cfg.TokenFile = "native", ""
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
	requireNoError(t, StartLocalRuntime(ctx, fix.configPath, prepared.Executable, assets, opts))
	first, err := InspectOwnerRuntimeStatus(ctx, fix.configPath, opts.Root, assets)
	requireTestf(t, err == nil && first.State == "ready" && first.RunningRuntimeHash != "", "native owner = %+v, %v", first, err)
	requireNoError(t, StartLocalRuntime(ctx, fix.configPath, prepared.Executable, assets, opts))
	second, err := InspectOwnerRuntimeStatus(ctx, fix.configPath, opts.Root, assets)
	requireTestf(t, err == nil && second.OwnerFingerprint == first.OwnerFingerprint, "start did not reuse owner: %+v, %v", second, err)
}

func TestNativeSetupDefaults(t *testing.T) {
	requireEqual(t, DefaultVersion, "0.1.0-beta.3")
	requireTestf(t, len(ComponentIDs()) == 1 && ComponentIDs()[0] == "native-engine", "unexpected component IDs: %v", ComponentIDs())
}
