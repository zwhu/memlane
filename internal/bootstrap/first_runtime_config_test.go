package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
