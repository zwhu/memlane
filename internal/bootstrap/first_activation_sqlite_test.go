package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestFirstActivationUsesSQLiteSelectionAndValidation(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if config.Engine != "native" || config.StoreRoot != config.Root {
		t.Fatalf("activation did not load the native store: %+v", config)
	}
	config.GenerationFile = filepath.Join(config.Root, "generation.json")
	store, err := domain.OpenStore(filepath.Join(config.Root, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	profile, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
		ProfileID: "candidate", Mode: "provider", Provider: "ollama", Model: "llama3", Endpoint: "http://127.0.0.1:11434",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordGenerationValidationAutoRevision(t.Context(), domain.GenerationValidation{
		OperationID: "case-verified", ProfileID: profile.ProfileID, ProfileRevision: profile.Revision,
		Digest: profile.Digest, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(t.Context(), `UPDATE registry SET next_profile_id=?,next_revision=?,generation_revision=generation_revision+1
		WHERE record_kind='global' AND generation_present=1`, profile.ProfileID, profile.Revision); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetGenerationConfiguration(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	request := FirstActivationRequest{
		Reference: FirstGenerationReference{ID: profile.ProfileID, Revision: int64(profile.Revision)},
		Digest:    profile.Digest, Revision: int64(state.Revision), Status: "approved",
	}
	if _, err := checkActivationGeneration(t.Context(), config, request); err != nil {
		t.Fatalf("SQLite staged activation was rejected: %v", err)
	}
	outdated := request
	outdated.Revision--
	if _, err := checkActivationGeneration(t.Context(), config, outdated); err == nil {
		t.Fatal("activation accepted a different selection revision")
	}
	if err := store.SetActiveGeneration(t.Context(), profile.ProfileID, profile.Revision); err != nil {
		t.Fatal(err)
	}
	request.Status = "starting"
	if _, err := checkActivationGeneration(t.Context(), config, request); err != nil {
		t.Fatalf("could not confirm committed SQLite activation: %v", err)
	}
	config.First.Setup, config.GenerationMode, config.Model = false, profile.Mode, profile.Model
	writeBootstrapTestJSON(t, prepared.ConfigPath, config)
	writeBootstrapTestJSON(t, filepath.Join(config.Root, "client-state.json"), map[string]any{
		"schema_version": 1, "initialization_completed_at": time.Now().Format(time.RFC3339Nano),
		"first_used_date": "2026-12-01", "first_used_timezone": "UTC",
	})
	if complete, err := FirstInitializationComplete(prepared.ConfigPath); err != nil || !complete {
		t.Fatalf("SQLite activation completion = %v, %v", complete, err)
	}
	if _, err := os.Lstat(config.GenerationFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completion created a legacy generation file: %v", err)
	}
}
