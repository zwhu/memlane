package bootstrap

import (
	"path/filepath"
	"testing"
	"time"
)

func TestFirstProgressRequiresAppliedGenerationAndDurableClientReceipt(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	configPath, root := prepared.ConfigPath, prepared.StoreRoot
	config := mustLoadRuntimeConfig(t, configPath)
	config.GenerationFile = filepath.Join(root, "generation.json")
	config.GenerationMode, config.Model = "agent_bridge", "synthetic-model"
	writeBootstrapTestJSON(t, configPath, config)
	state := map[string]any{"schema_version": 1, "initialization_completed_at": "2026-11-18T02:00:00Z", "first_used_date": "2026-11-18", "first_used_timezone": "UTC"}
	writeBootstrapTestJSON(t, filepath.Join(root, "client-state.json"), state)
	assertComplete := func(expected bool, expectError bool) {
		t.Helper()
		complete, err := FirstInitializationComplete(configPath)
		requireTestf(t, complete == expected && (err != nil) == expectError, "complete=%v error=%v", complete, err)
	}
	assertComplete(false, false) // An old client date cannot bypass setup.
	config.First.Setup = false
	writeBootstrapTestJSON(t, configPath, config)
	assertComplete(false, false) // No generation receipt yet.
	generation := map[string]any{"schema_version": 2, "active": nil, "profiles": map[string]any{"candidate": []any{map[string]any{"revision": 1, "profile": map[string]any{"mode": "agent_bridge", "model": "synthetic-model"}}}}}
	writeBootstrapTestJSON(t, filepath.Join(root, "generation.json"), generation)
	assertComplete(false, false) // Saving a profile is not activation.
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 2}
	writeBootstrapTestJSON(t, filepath.Join(root, "generation.json"), generation)
	assertComplete(false, true)
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 1}
	writeBootstrapTestJSON(t, filepath.Join(root, "generation.json"), generation)
	assertComplete(true, false)
	state["initialization_completed_at"] = "2026-11-18T02:00:00"
	writeBootstrapTestJSON(t, filepath.Join(root, "client-state.json"), state)
	assertComplete(false, true) // Completion requires an explicit timezone.
	expected := FirstWizardState{Step: 3, Stage: WizardStageConnectAndEnable}
	assertWizardState(t, configPath, expected)
	requireNoError(t, SaveFirstWizardState(configPath, 3, ""))
	assertWizardState(t, configPath, expected)
	writeBootstrapTestJSON(t, filepath.Join(root, "first-install-wizard.json"), firstWizardProgress{Schema: 1, StoreID: "another-store", Step: 3})
	_, err := ReadFirstWizardState(configPath)
	requireTest(t, err != nil, "foreign wizard receipt accepted")
}

func TestFirstWizardStageBeta2Compat(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	wizard := filepath.Join(config.Root, "first-install-wizard.json")
	assertState := func(step int, stage string) {
		t.Helper()
		assertWizardState(t, prepared.ConfigPath, FirstWizardState{Step: step, Stage: stage})
	}
	assertState(3, WizardStageConnectAndEnable)
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 2})
	assertState(3, WizardStageConnectAndEnable)
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 1})
	assertState(2, WizardStagePrepareEnv)
	for i, stage := range []string{WizardStageSelectAgent, WizardStagePrepareEnv, WizardStageConnectAndEnable} {
		requireNoError(t, SaveFirstWizardState(prepared.ConfigPath, i+1, stage))
		assertState(i+1, stage)
	}
	requireTest(t, SaveFirstWizardState(prepared.ConfigPath, 2, "unknown") != nil, "invalid stage accepted")
	client := filepath.Join(config.Root, "client-state.json")
	writeTestText(t, client, "client state")
	assertDeferred := func(want bool) {
		t.Helper()
		if got, err := FirstSetupDeferred(prepared.ConfigPath); got != want || err != nil {
			t.Fatal(got, err)
		}
	}
	assertDeferred(false)
	requireNoError(t, SaveFirstSetupDeferred(prepared.ConfigPath))
	assertDeferred(true)
	writeBootstrapTestJSON(t, filepath.Join(config.Root, firstSetupDeferredFilename), firstSetupDeferredReceipt{Schema: 1, StoreID: "foreign", Deferred: true})
	if _, err := FirstSetupDeferred(prepared.ConfigPath); err == nil {
		t.Fatal("foreign deferred receipt accepted")
	}
	for range 2 {
		requireNoError(t, ClearFirstSetupDeferred(prepared.ConfigPath))
		assertDeferred(false)
	}
	requireFileContent(t, client, []byte("client state"))
}

func TestFirstMemoryGuideFollowsWizardAndStaysDismissedOnRestart(t *testing.T) {
	cfg := newReadOnlyRuntimeFixture(t).ConfigPath
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatalf("existing installation opened first memory guide: %v %v", got, err)
	}
	requireNoError(t, SaveFirstWizardState(cfg, 2, ""))
	since, err := FirstMemoryGuideSince(cfg)
	requireTest(t, err == nil && !since.IsZero(), since, err)
	requireNoError(t, SaveFirstWizardState(cfg, 3, ""))
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.Equal(since) {
		t.Fatal(got, err)
	}
	requireTest(t, DismissFirstMemoryGuide(cfg, since.Add(time.Second)) != nil, "dismissed a different guide")
	requireNoError(t, DismissFirstMemoryGuide(cfg, since))
	requireNoError(t, SaveFirstWizardState(cfg, 3, ""))
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatal(got, err)
	}
}

func assertWizardState(t *testing.T, path string, want FirstWizardState) {
	t.Helper()
	got, err := ReadFirstWizardState(path)
	requireNoError(t, err)
	requireEqual(t, got, want)
}
