package bootstrap

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/daemon"
)

func TestFirstActivationUsesSQLiteSelectionAndValidation(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	requireTestf(t, config.Engine == "native" && config.StoreRoot == config.Root, "activation did not load the native store: %+v", config)
	config.GenerationFile = filepath.Join(config.Root, "generation.json")

	request, store := stageSQLiteGeneration(t, config.Root)
	defer store.Close()
	if _, _, err := checkActivationGeneration(t.Context(), config, request.Reference, request.Digest, request.Revision); err != nil {
		t.Fatalf("SQLite staged activation was rejected: %v", err)
	}
	outdated := request
	outdated.Revision--
	if _, _, err := checkActivationGeneration(t.Context(), config, outdated.Reference, outdated.Digest, outdated.Revision); err == nil {
		t.Fatal("activation accepted a different selection revision")
	}
	requireNoError(t, store.SetActiveGeneration(t.Context(), request.Reference.ID, int(request.Reference.Revision)))
	config.First.Setup, config.GenerationMode, config.Model = false, "provider", "llama3"
	writeBootstrapTestJSON(t, prepared.ConfigPath, config)
	requireNoError(t, SaveFirstWizardState(prepared.ConfigPath, 3, ""))
	legacy := filepath.Join(config.Root, "client-state.json")
	writeBootstrapTestJSON(t, legacy, clientInitializationReceipt{Schema: 1, Completed: time.Now().Format(time.RFC3339Nano), Date: "2026-12-01", Zone: "UTC"})
	before := readTestFile(t, legacy)
	complete, err := FirstInitializationComplete(prepared.ConfigPath)
	requireTest(t, complete && err == nil, complete, err)
	requireFileContent(t, legacy, before)
	requireMissing(t, config.GenerationFile)
}

type stagedGeneration struct {
	Reference FirstGenerationReference
	Digest    string
	Revision  int64
}

func stageSQLiteGeneration(t *testing.T, root string) (stagedGeneration, *domain.Store) {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	requireNoError(t, err)
	profile, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
		ProfileID: "candidate", Mode: "provider", Provider: "ollama", Model: "llama3", Endpoint: "http://127.0.0.1:11434",
	})
	requireNoError(t, err)
	if _, err := store.RecordGenerationValidationAutoRevision(t.Context(), domain.GenerationValidation{
		OperationID: "case-verified", ProfileID: profile.ProfileID, ProfileRevision: profile.Revision,
		Digest: profile.Digest, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
	}, false); err != nil {
		t.Fatal(err)
	}
	requireNoError(t, store.SelectNextGeneration(t.Context(), profile.ProfileID, profile.Revision, "case-select", nil))
	state, err := store.GetGenerationConfiguration(t.Context())
	requireNoError(t, err)
	return stagedGeneration{
		Reference: FirstGenerationReference{ID: profile.ProfileID, Revision: int64(profile.Revision)},
		Digest:    profile.Digest, Revision: int64(state.Revision),
	}, store
}

func TestFirstActivationStartsStoppedOwnerAndHotActivatesRunningOwner(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher_hot_activation", nil)
			ctx := testContext(t, 12*time.Second)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				requireNoError(t, shutdownRuntimeForTest(cleanup, fix.configPath))
			})
			request, store := stageSQLiteGeneration(t, fix.storeRoot)
			defer store.Close()
			var pid int
			if running {
				requireNoError(t, StartFirstRuntimeDetached(ctx, prepared))
				owner, err := daemon.VerifyOwnerRecord(ctx, fix.storeRoot, fix.configPath)
				requireNoError(t, err)
				pid = owner.PID
			}
			activate := func() error {
				return ActivateFirstRuntime(ctx, prepared, request.Reference, request.Digest, request.Revision)
			}
			requireNoError(t, activate())
			owner, err := daemon.VerifyOwnerRecord(ctx, fix.storeRoot, fix.configPath)
			requireNoError(t, err)
			if running {
				requireEqual(t, owner.PID, pid)
			}
			complete, err := FirstInitializationComplete(fix.configPath)
			requireTest(t, complete && err == nil, complete, err)
			path := filepath.Join(fix.storeRoot, "app-state.json")
			state := readTestFile(t, path)
			requireNoError(t, activate())
			requireFileContent(t, path, state)
			requireMissing(t, filepath.Join(fix.storeRoot, "first-install-activation.json"))
			requireMissing(t, filepath.Join(fix.storeRoot, "client-state.json"))
		})
	}
}
