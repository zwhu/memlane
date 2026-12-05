package bootstrap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshManagedGraphAssetsCAS(t *testing.T) {
	root := privateTestRoot(t)
	install := filepath.Join(root, "installation")
	next := filepath.Join(install, "runtime-0123456789abcdef")
	requireNoError(t, os.MkdirAll(next, 0700))
	config := filepath.Join(root, "runtime.json")
	old := filepath.Join(install, "runtime-aaaaaaaaaaaaaaaa", graphAssetsSuffix)
	target := filepath.Join(next, graphAssetsSuffix)
	for _, tc := range []struct {
		path    string
		changed bool
	}{
		{old, true}, {"", true}, {target, false},
		{filepath.Join(root, "dev checkout", graphAssetsSuffix), false},
		{filepath.Join(root, "installation-other", "runtime-aaaaaaaaaaaaaaaa", graphAssetsSuffix), false},
	} {
		original := fmt.Sprintf(`{"graph_assets":%q,"other":{"count":9007199254740993,"id":"kept"}}`, tc.path)
		writeTestText(t, config, original)
		got, err := RefreshManagedGraphAssets(config, install, next)
		requireTest(t, got == tc.changed && err == nil, tc, got, err)
		raw := readTestFile(t, config)
		requireTest(t, got || string(raw) == original, "unchanged config rewritten")
		requireTest(t, !got || !(!strings.Contains(string(raw), fmt.Sprintf("%q", target)) || !strings.Contains(string(raw), "9007199254740993") || !strings.HasSuffix(string(raw), "\n")), string(raw))
	}
	linked := filepath.Join(install, "runtime-bbbbbbbbbbbbbbbb")
	requireNoError(t, os.Symlink(next, linked))
	if _, err := RefreshManagedGraphAssets(config, install, linked); err == nil {
		t.Fatal("linked runtime accepted")
	}
}

func TestRefreshManagedGraphAssetsConcurrentCalls(t *testing.T) {
	root := privateTestRoot(t)
	install := filepath.Join(root, "installation")
	next := filepath.Join(install, "runtime-0123456789abcdef")
	config := filepath.Join(root, "runtime.json")
	writeBootstrapTestJSON(t, config, map[string]any{"graph_assets": ""})
	type result struct {
		changed bool
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			changed, err := RefreshManagedGraphAssets(config, install, next)
			results <- result{changed, err}
		}()
	}
	changes := 0
	for range 2 {
		result := <-results
		requireTest(t, result.err == nil, result.err)
		if result.changed {
			changes++
		}
	}
	requireTest(t, changes == 1, "expected one write, got", changes)
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "runtime.json" {
		t.Fatal(entries, err)
	}
}

func TestColdRuntimePreparationRecognizesPeerBindingWithoutReinitializing(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	cfg := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	cfg.GenerationFile = filepath.Join(cfg.Root, "generation.json")
	requireNoError(t, os.Remove(prepared.ConfigPath))
	prospective, err := ProspectiveStoreRoot(prepared.ConfigPath)
	requireNoError(t, err)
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
			_, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, nil, false)
			return err
		}},
		{"after acquiring publication lock", func() error {
			_, err := env.initializeRuntimeBinding(t.Context(), prepared.ConfigPath, prospective, nil)
			return err
		}},
	}
	raw := readTestFile(t, prepared.ConfigPath)
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			err := check.prepare()
			var binding concurrentRuntimeBinding
			requireTestf(t, errors.As(err, &binding) && binding.verify(cfg) == nil, "verified peer binding was not reused: %v", err)
		})
	}
	requireFileContent(t, prepared.ConfigPath, raw)
	if _, err := os.Stat(env.Options.Root); !os.IsNotExist(err) {
		t.Fatalf("peer adoption tried to prepare another component or store: %v", err)
	}
	env.prospectiveStore = filepath.Join(prepared.HostHome, "other-library")
	var binding concurrentRuntimeBinding
	if _, err := env.prepareFirstRuntime(t.Context(), prepared.ConfigPath, nil, false); err == nil || errors.As(err, &binding) {
		t.Fatalf("accepted a peer configuration bound to another store: %v", err)
	}
}
