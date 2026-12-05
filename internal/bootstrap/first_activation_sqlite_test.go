package bootstrap

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/zwhu/memlane/internal/supervisor"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestFirstActivationUsesSQLiteSelectionAndValidation(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	requireTestf(t, config.Engine == "native" && config.StoreRoot == config.Root, "activation did not load the native store: %+v", config)
	config.GenerationFile = filepath.Join(config.Root, "generation.json")
	store, err := domain.OpenStore(filepath.Join(config.Root, "memlane.sqlite3"))
	requireNoError(t, err)
	t.Cleanup(func() { store.Close() })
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
	requireNoError(t, store.SetActiveGeneration(t.Context(), profile.ProfileID, profile.Revision))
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
	requireMissing(t, config.GenerationFile)
}

func TestActivateFirstRuntimeReceiptRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, status, phase string
		matching, supersede bool
	}{
		{name: "pre-mutation rejection", status: "rejected", phase: "pre_mutation", supersede: true},
		{name: "check matching pre-mutation rejection", status: "rejected", phase: "pre_mutation", matching: true},
		{name: "legacy rejection", status: "rejected"},
		{name: "post-mutation rejection", status: "rejected", phase: "post_mutation"},
		{name: "approved mismatch", status: "approved"},
		{name: "stopping mismatch", status: "stopping"},
		{name: "starting mismatch", status: "starting"},
		{name: "unknown result mismatch", status: "result_unknown"},
		{name: "unknown result match", status: "result_unknown", matching: true},
		{name: "approved retry", status: "approved", matching: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared := newReadOnlyRuntimeFixture(t)
			prepared.Resources = filepath.Join(prepared.HostHome, "installation", "runtime")
			config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
			path := filepath.Join(prepared.StoreRoot, "first-install-activation.json")
			existing := FirstActivationRequest{
				Schema: 1, StoreID: config.First.StoreID, Operation: "first-original",
				Reference: FirstGenerationReference{ID: "profile", Revision: 1},
				Digest:    strings.Repeat("a", 64), Revision: 1, Status: tc.status, Phase: tc.phase,
			}
			writeBootstrapTestJSON(t, path, existing)
			before := readTestFile(t, path)
			// Continue through the real receipt path without launching a runtime.
			lock, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
			requireNoError(t, err)
			defer lock.Release()
			reference, digest, revision := existing.Reference, existing.Digest, existing.Revision
			if !tc.matching {
				reference.Revision++
				digest = strings.Repeat("b", 64)
				revision++
			}
			err = ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
			if tc.supersede || (tc.matching && tc.status == "approved") {
				requireTestf(t, errors.Is(err, supervisor.ErrUpgradeLocked), "activation did not proceed to startup: %v", err)
			} else if tc.matching && tc.phase == "pre_mutation" {
				requireTestf(t, errors.Is(err, ErrFirstActivationRejected), "matching rejection could not be reconciled: %v", err)
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("acknowledged pre_mutation rejection should be cleared for same-revision retry, got stat err=%v", statErr)
				}
				// Retrying with the exact same (reference, digest, revision) must now create a fresh operation.
				retryErr := ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
				requireTestf(t, errors.Is(retryErr, supervisor.ErrUpgradeLocked), "same-revision retry after pre_mutation rejection did not proceed: %v", retryErr)
				return
			} else if err == nil || err.Error() != "原启用操作尚待核对，未创建另一项操作" {
				t.Fatalf("activation did not refuse the retained receipt: %v", err)
			}
			after := readTestFile(t, path)
			if !tc.supersede {
				requireTest(t, bytes.Equal(before, after), "activation changed the retained receipt")
				return
			}
			var got FirstActivationRequest
			requireNoError(t, json.Unmarshal(after, &got))
			suffix, ok := strings.CutPrefix(got.Operation, "first-")
			id, err := hex.DecodeString(suffix)
			requireTestf(t, ok && err == nil && len(id) == 16 && got.Operation != existing.Operation, "invalid replacement operation ID: %q", got.Operation)
			want := FirstActivationRequest{
				Schema: 1, StoreID: existing.StoreID, Operation: got.Operation,
				Reference: reference, Digest: digest, Revision: revision, Status: "approved",
			}
			requireTestf(t, got == want, "replacement receipt = %+v, want %+v", got, want)
		})
	}
}
