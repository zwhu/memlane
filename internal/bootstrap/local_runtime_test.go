package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/internal/supervisor"
)

func TestLocalRuntimeAcceptsCogneePythonRange(t *testing.T) {
	for _, version := range []string{"3.10.0", "3.11.6", "3.12.12", "3.13.0", "3.14.1"} {
		if !supportedLocalPython(version) {
			t.Errorf("rejected Cognee-supported Python %s", version)
		}
	}
	for _, version := range []string{"3.9.21", "3.15.0", "4.10.0", "3.12", "invalid"} {
		if supportedLocalPython(version) {
			t.Errorf("accepted unsupported Python %s", version)
		}
	}
}

func TestLocalSourceStagingVerifiesArchiveAndPreservesExistingTree(t *testing.T) {
	archive, _, digest := sourceFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "components")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	env := &environment{
		Options: EnvironmentOptions{Root: root},
		source:  SourceSpec{Commit: "fixed", SHA256: digest, Packages: []string{"cognee"}},
	}
	ctx := context.Background()
	destination := filepath.Join(root, "source-component")
	req := Requirement{ID: "cognee-source", Destination: destination}
	bad := filepath.Join(root, "corrupt.tar.gz")
	if err := os.WriteFile(bad, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageLocalSource(ctx, env, req, bad); err == nil {
		t.Fatal("unverified bundled archive accepted")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed staging published component: %v", err)
	}
	source, staged, err := stageLocalSource(ctx, env, req, archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySource(staged, source, digest, []string{"cognee"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageLocalSource(ctx, env, req, filepath.Join(root, "missing-bundle")); err != nil {
		t.Fatalf("valid staged source should be reusable: %v", err)
	}
	location := filepath.Join(source, "cognee", "__init__.py")
	if err := os.WriteFile(location, []byte("# preserve modified tree"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageLocalSource(ctx, env, req, archive); err == nil {
		t.Fatal("existing dirty tree accepted")
	}
	if got, err := os.ReadFile(location); err != nil || string(got) != "# preserve modified tree" {
		t.Fatalf("existing tree was replaced: %q, %v", got, err)
	}
}

func TestInspectLocalRuntimeReportsMissingBundleAndPythonWithoutWrites(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	components := filepath.Join(root, "components")
	config := filepath.Join(root, "runtime.json")
	executable := filepath.Join(root, "Memlane.app", "Contents", "MacOS", "Memlane")
	status, err := InspectLocalRuntime(context.Background(), config, executable, memlane.RuntimeAssets, EnvironmentOptions{
		Root: components, Python: filepath.Join(root, "missing-python"),
	})
	if err != nil || status.State != "error" {
		t.Fatalf("state=%+v err=%v", status, err)
	}
	reported := map[string]Status{}
	for _, item := range status.Plan.Items {
		reported[item.Requirement.ID] = item.Observation.Status
	}
	for _, id := range []string{"python", "runtime", "cognee-source", "embedding"} {
		if reported[id] != Missing {
			t.Errorf("missing %s should be reported, observed %q", id, reported[id])
		}
	}
	for _, path := range []string{components, config, filepath.Join(root, "library")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("inspection wrote to %s: %v", path, err)
		}
	}
}

func TestDefaultLocalPythonFindsHomeVenvFromFinder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("CONDA_PREFIX", "")
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	t.Chdir(t.TempDir())
	python := filepath.Join(home, ".venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(python), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(python, []byte("#!/bin/sh"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := defaultLocalPython(); got != python {
		t.Fatalf("Finder-style launch picked %q, want %q", got, python)
	}
}

func TestLocalModelStagingVerifiesFilesAndCreatesOfflineRefs(t *testing.T) {
	bundle, spec := modelFixture(t)
	env := &environment{Options: EnvironmentOptions{Root: privateTestRoot(t)}, model: spec}
	destination := filepath.Join(env.Options.Root, "embedding-fixture")
	got, err := stageLocalModel(t.Context(), env, destination, bundle)
	if err != nil || got != destination {
		t.Fatalf("stage model=%q err=%v", got, err)
	}
	if err := VerifyModelFiles(t.Context(), got, spec); err != nil {
		t.Fatal(err)
	}
	repo := spec.Repositories[0]
	snapshot := modelSnapshot(got, repo)
	ref := filepath.Join(filepath.Dir(filepath.Dir(snapshot)), "refs", "main")
	if data, err := os.ReadFile(ref); err != nil || string(data) != repo.Revision {
		t.Fatalf("offline model ref=%q err=%v", data, err)
	}
	if _, err := stageLocalModel(t.Context(), env, destination, "/missing"); err != nil {
		t.Fatalf("verified local model did not get reused: %v", err)
	}
}

func TestDefaultLocalPythonUsesPATHWhenNoVenv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("CONDA_PREFIX", "")
	t.Chdir(t.TempDir())
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	python := filepath.Join(bin, "python3")
	if err := os.WriteFile(python, []byte("#!/bin/sh"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := defaultLocalPython(); got != python {
		t.Fatalf("default launch picked %q, want PATH interpreter %q", got, python)
	}
}

func TestReplaceStoppedRuntimePythonPreservesConfigAndRespectsOwner(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	raw, err := os.ReadFile(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["additional_config"] = map[string]any{"selection": "keep"}
	writeBootstrapTestJSON(t, prepared.ConfigPath, doc)
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := supervisor.AcquireOwner(prepared.StoreRoot)
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(prepared.HostHome, "new", "python")
	replaceErr := replaceStoppedRuntimePython(prepared.ConfigPath, config, python)
	if err := owner.Release(); err != nil {
		t.Fatal(err)
	}
	if replaceErr == nil {
		t.Fatal("changed Python while an owner had the store locked")
	}
	if err := replaceStoppedRuntimePython(prepared.ConfigPath, config, python); err != nil {
		t.Fatal(err)
	}
	if err := replaceStoppedRuntimePython(prepared.ConfigPath, config, python); err != nil {
		t.Fatalf("identical replacement was not idempotent: %v", err)
	}
	replaced, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil || replaced.Python != python || replaced.receipt != config.receipt {
		t.Fatalf("runtime identity changed: %v", err)
	}
	raw, err = os.ReadFile(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var current map[string]any
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	additional, ok := current["additional_config"].(map[string]any)
	if !ok || additional["selection"] != "keep" {
		t.Fatal("replacement dropped existing configuration")
	}
}

func TestColdRuntimePreparationRecognizesPeerBindingWithoutReinitializing(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	cfg, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.GenerationFile = filepath.Join(cfg.Root, "generation.json")
	model := ModelSpec{Schema: 1, Model: "fixed-model"}
	writeBootstrapTestJSON(t, filepath.Join(cfg.Root, "first-install-input.json"), firstStoreInput{
		StoreIdentity: StoreIdentity{Schema: 1, StoreID: cfg.First.StoreID, SourceCommit: cfg.Commit, ModelDigest: model.Digest()},
		Root:          cfg.Root, Source: filepath.Join(cfg.Root, "source"), Archive: filepath.Join(cfg.Root, "service.tar.gz"), ModelCache: filepath.Join(cfg.Root, "models"),
	})
	if err := os.Remove(prepared.ConfigPath); err != nil {
		t.Fatal(err)
	}
	prospective, err := ProspectiveStoreRoot(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	env := environment{
		Options:          EnvironmentOptions{Root: filepath.Join(prepared.HostHome, "components")},
		source:           SourceSpec{Commit: cfg.Commit},
		prospectiveStore: prospective,
		model:            model,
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
