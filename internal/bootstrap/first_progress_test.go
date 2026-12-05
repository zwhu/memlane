package bootstrap

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLegacySetupProgressIsPreservedOnFirstUnifiedWrite(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	cfg := mustLoadRuntimeConfig(t, prepared.ConfigPath)
	wizard := filepath.Join(cfg.Root, "first-install-wizard.json")
	deferred := filepath.Join(cfg.Root, "first-install-deferred.json")
	writeBootstrapTestJSON(t, wizard, map[string]any{"schema": 1, "store_id": cfg.First.StoreID, "step": 1})
	writeBootstrapTestJSON(t, deferred, map[string]any{"schema": 1, "store_id": cfg.First.StoreID, "deferred": true})
	oldWizard, oldDeferred := readTestFile(t, wizard), readTestFile(t, deferred)
	assertWizardState(t, prepared.ConfigPath, FirstWizardState{Step: 2, Stage: WizardStagePrepareEnv})
	requireNoError(t, SaveFirstWizardState(prepared.ConfigPath, 3, ""))
	got, err := FirstSetupDeferred(prepared.ConfigPath)
	requireTest(t, got && err == nil, got, err)
	requireNoError(t, ClearFirstSetupDeferred(prepared.ConfigPath))
	got, err = FirstSetupDeferred(prepared.ConfigPath)
	requireTest(t, !got && err == nil, got, err)
	requireFileContent(t, wizard, oldWizard)
	requireFileContent(t, deferred, oldDeferred)
}

func TestUnifiedWizardAndDeferredState(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	configPath := prepared.ConfigPath
	assertWizardState(t, configPath, FirstWizardState{Step: 3, Stage: WizardStageConnectAndEnable})
	for i, stage := range []string{WizardStageSelectAgent, WizardStagePrepareEnv, WizardStageConnectAndEnable} {
		requireNoError(t, SaveFirstWizardState(configPath, i+1, stage))
		assertWizardState(t, configPath, FirstWizardState{Step: i + 1, Stage: stage})
	}
	requireTest(t, SaveFirstWizardState(configPath, 2, "unknown") != nil, "invalid stage accepted")
	requireNoError(t, SaveFirstSetupDeferred(configPath))
	requireNoError(t, SaveFirstWizardState(configPath, 2, ""))
	deferred, err := FirstSetupDeferred(configPath)
	requireTest(t, deferred && err == nil, deferred, err)
	requireNoError(t, ClearFirstSetupDeferred(configPath))
	assertWizardState(t, configPath, FirstWizardState{Step: 2, Stage: WizardStagePrepareEnv})
	deferred, err = FirstSetupDeferred(configPath)
	requireTest(t, !deferred && err == nil, deferred, err)
	cfg := mustLoadRuntimeConfig(t, configPath)
	writeBootstrapTestJSON(t, cfg.appStatePath(), appState{clientInitializationReceipt: clientInitializationReceipt{Schema: 1}, StoreID: "foreign"})
	_, err = FirstSetupDeferred(configPath)
	requireTest(t, err != nil, "foreign state accepted")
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
