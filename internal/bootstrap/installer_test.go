package bootstrap

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
)

func TestDiagnosticsWithoutRuntimeAndRedaction(t *testing.T) {
	t.Parallel()
	code := 1
	r, prompt, err := Diagnostics(DiagnosticInput{Operation: "op", Stage: "native-engine", ExitCode: &code, Error: "bundled resource verification failed", InstallerLog: "Authorization: Bearer private-token\nAPI_KEY=top-secret\nhttps://user:pw@example.com/file?custom=unknown-secret#fragment\n/Users/private-user/cache\nsk-testsecret123456\neyJtest.abc.def"})
	if err != nil || !json.Valid([]byte(r)) {
		t.Fatal(r, err)
	}
	for _, secret := range []string{"private-token", "top-secret", "user:pw", "unknown-secret", "private-user", "sk-testsecret", "eyJtest"} {
		if strings.Contains(r, secret) || strings.Contains(prompt, secret) {
			t.Fatalf("leaked %s", secret)
		}
	}
	if !strings.Contains(prompt, "复查环境和服务") || !strings.Contains(r, "bundled resource verification failed") {
		t.Fatal(prompt)
	}
}

func TestRedactInstallerTextCoversProxyURLsAndSocksSchemes(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		"HTTP_PROXY=http://alice:topsecret@corp-proxy.internal:8080",
		"HTTPS_PROXY=https://bob:pw123@10.20.30.40:8443",
		"ALL_PROXY=socks5h://carol:s3cr3t@10.0.0.5:1080",
		"failed via proxy http://192.168.55.9:7890",
		"Get https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz: proxyconnect tcp: dial tcp 172.16.8.4:3128: i/o timeout",
		"dial socks5://dave:pw456@198.51.100.7:1081 refused",
		"socks5h://127.0.0.1:7891 handshake failed",
		"bare cred url http://eve:secretpass@private-host.corp:9090/internal",
	}, "\n")

	out := RedactInstallerText(input)
	for _, leaked := range []string{
		"alice", "topsecret", "corp-proxy.internal", "8080",
		"bob", "pw123", "10.20.30.40", "8443",
		"carol", "s3cr3t", "10.0.0.5", "1080",
		"192.168.55.9", "7890",
		"172.16.8.4", "3128",
		"dave", "pw456", "198.51.100.7", "1081",
		"127.0.0.1:7891",
		"eve", "secretpass", "private-host.corp", "9090",
	} {
		if strings.Contains(out, leaked) {
			t.Fatalf("proxy or credential token %q leaked in redacted output:\n%s", leaked, out)
		}
	}
	if !strings.Contains(out, "https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz") {
		t.Fatalf("public download URL should remain readable:\n%s", out)
	}
	if !strings.Contains(out, "socks5://[代理已脱敏]") || !strings.Contains(out, "socks5h://[代理已脱敏]") {
		t.Fatalf("expected socks proxy placeholders in redacted output:\n%s", out)
	}
}

// The installed App has no checkout disk reserve. Development callers may still
// supply a guard, covered by the cancellation and pre-install guard tests above.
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
			config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(prepared.StoreRoot, "first-install-activation.json")
			existing := FirstActivationRequest{
				Schema: 1, StoreID: config.First.StoreID, Operation: "first-original",
				Reference: FirstGenerationReference{ID: "profile", Revision: 1},
				Digest:    strings.Repeat("a", 64), Revision: 1, Status: tc.status, Phase: tc.phase,
			}
			writeBootstrapTestJSON(t, path, existing)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Continue through the real receipt path without launching a runtime.
			lock, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			reference, digest, revision := existing.Reference, existing.Digest, existing.Revision
			if !tc.matching {
				reference.Revision++
				digest = strings.Repeat("b", 64)
				revision++
			}
			err = ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
			if tc.supersede || (tc.matching && tc.status == "approved") {
				if !errors.Is(err, supervisor.ErrUpgradeLocked) {
					t.Fatalf("activation did not proceed to startup: %v", err)
				}
			} else if tc.matching && tc.phase == "pre_mutation" {
				if !errors.Is(err, ErrFirstActivationRejected) {
					t.Fatalf("matching rejection could not be reconciled: %v", err)
				}
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("acknowledged pre_mutation rejection should be cleared for same-revision retry, got stat err=%v", statErr)
				}
				// Retrying with the exact same (reference, digest, revision) must now create a fresh operation.
				retryErr := ActivateFirstRuntime(t.Context(), prepared, reference, digest, revision)
				if !errors.Is(retryErr, supervisor.ErrUpgradeLocked) {
					t.Fatalf("same-revision retry after pre_mutation rejection did not proceed: %v", retryErr)
				}
				return
			} else if err == nil || err.Error() != "原启用操作尚待核对，未创建另一项操作" {
				t.Fatalf("activation did not refuse the retained receipt: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.supersede {
				if !bytes.Equal(before, after) {
					t.Fatal("activation changed the retained receipt")
				}
				return
			}
			var got FirstActivationRequest
			if err := json.Unmarshal(after, &got); err != nil {
				t.Fatal(err)
			}
			suffix, ok := strings.CutPrefix(got.Operation, "first-")
			id, err := hex.DecodeString(suffix)
			if !ok || err != nil || len(id) != 16 || got.Operation == existing.Operation {
				t.Fatalf("invalid replacement operation ID: %q", got.Operation)
			}
			want := FirstActivationRequest{
				Schema: 1, StoreID: existing.StoreID, Operation: got.Operation,
				Reference: reference, Digest: digest, Revision: revision, Status: "approved",
			}
			if got != want {
				t.Fatalf("replacement receipt = %+v, want %+v", got, want)
			}
		})
	}
}

func TestFirstProgressRequiresAppliedGenerationAndDurableClientReceipt(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "library")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, value any) {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	storeID := strings.Repeat("a", 32)
	write(filepath.Join(root, "store-identity.json"), StoreReceipt{Schema: 1, StoreID: storeID, SourceCommit: "fixed", OwnerID: "synthetic-owner", KeyID: "synthetic-key", StorageInitialized: true})
	configPath := filepath.Join(parent, "runtime.json")
	first := &FirstInstallation{Schema: 1, StoreID: storeID, Setup: true}
	config := map[string]any{"first_install": first, "official_data": root, "service_commit": "fixed", "token_file": filepath.Join(root, "owner.token"), "generation_file": filepath.Join(root, "generation.json"), "generation_mode": "agent_bridge", "model": "synthetic-model"}
	write(configPath, config)
	state := map[string]any{"schema_version": 1, "initialization_completed_at": "2026-11-18T02:00:00Z", "first_used_date": "2026-11-18", "first_used_timezone": "UTC"}
	write(filepath.Join(root, "client-state.json"), state)
	assertComplete := func(expected bool, expectError bool) {
		t.Helper()
		complete, err := FirstInitializationComplete(configPath)
		if complete != expected || (err != nil) != expectError {
			t.Fatalf("complete=%v error=%v", complete, err)
		}
	}
	assertComplete(false, false) // An old client date cannot bypass setup.
	first.Setup = false
	write(configPath, config)
	assertComplete(false, false) // No generation receipt yet.
	generation := map[string]any{"schema_version": 2, "active": nil, "profiles": map[string]any{"candidate": []any{map[string]any{"revision": 1, "profile": map[string]any{"mode": "agent_bridge", "model": "synthetic-model"}}}}}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(false, false) // Saving a profile is not activation.
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 2}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(false, true)
	generation["active"] = FirstGenerationReference{ID: "candidate", Revision: 1}
	write(filepath.Join(root, "generation.json"), generation)
	assertComplete(true, false)
	state["initialization_completed_at"] = "2026-11-18T02:00:00"
	write(filepath.Join(root, "client-state.json"), state)
	assertComplete(false, true) // Completion requires an explicit timezone.
	if step, err := ReadFirstWizardState(configPath); err != nil || step.Step != 3 {
		t.Fatal(step, err)
	}
	if err := SaveFirstWizardState(configPath, 3, ""); err != nil {
		t.Fatal(err)
	}
	if step, err := ReadFirstWizardState(configPath); err != nil || step.Step != 3 {
		t.Fatal(step, err)
	}
	write(filepath.Join(root, "first-install-wizard.json"), firstWizardProgress{Schema: 1, StoreID: "another-store", Step: 3})
	if _, err := ReadFirstWizardState(configPath); err == nil {
		t.Fatal("foreign wizard receipt accepted")
	}
}

func TestFirstWizardStageBeta2Compat(t *testing.T) {
	prepared := newReadOnlyRuntimeFixture(t)
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	wizard := filepath.Join(config.Root, "first-install-wizard.json")
	assertState := func(step int, stage string) {
		t.Helper()
		if got, err := ReadFirstWizardState(prepared.ConfigPath); err != nil || got != (FirstWizardState{Step: step, Stage: stage}) {
			t.Fatal(got, err)
		}
	}
	assertState(3, WizardStageConnectAndEnable)
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 2})
	assertState(3, WizardStageConnectAndEnable)
	if got, err := ReadFirstWizardState(prepared.ConfigPath); got.Step != 3 || err != nil {
		t.Fatal(got, err)
	}
	writeBootstrapTestJSON(t, wizard, firstWizardProgress{Schema: 1, StoreID: config.First.StoreID, Step: 1})
	assertState(2, WizardStagePrepareEnv)
	for i, stage := range []string{WizardStageSelectAgent, WizardStagePrepareEnv, WizardStageConnectAndEnable} {
		if err := SaveFirstWizardState(prepared.ConfigPath, i+1, stage); err != nil {
			t.Fatal(err)
		}
		assertState(i+1, stage)
	}
	if err := SaveFirstWizardState(prepared.ConfigPath, 2, "unknown"); err == nil {
		t.Fatal("invalid stage accepted")
	}
	client := filepath.Join(config.Root, "client-state.json")
	if err := os.WriteFile(client, []byte("client state"), 0600); err != nil {
		t.Fatal(err)
	}
	assertDeferred := func(want bool) {
		t.Helper()
		if got, err := FirstSetupDeferred(prepared.ConfigPath); got != want || err != nil {
			t.Fatal(got, err)
		}
	}
	assertDeferred(false)
	if err := SaveFirstSetupDeferred(prepared.ConfigPath); err != nil {
		t.Fatal(err)
	}
	assertDeferred(true)
	writeBootstrapTestJSON(t, filepath.Join(config.Root, firstSetupDeferredFilename), firstSetupDeferredReceipt{Schema: 1, StoreID: "foreign", Deferred: true})
	if _, err := FirstSetupDeferred(prepared.ConfigPath); err == nil {
		t.Fatal("foreign deferred receipt accepted")
	}
	for range 2 {
		if err := ClearFirstSetupDeferred(prepared.ConfigPath); err != nil {
			t.Fatal(err)
		}
		assertDeferred(false)
	}
	if data, err := os.ReadFile(client); string(data) != "client state" || err != nil {
		t.Fatal(string(data), err)
	}
}

func TestFirstMemoryGuideFollowsWizardAndStaysDismissedOnRestart(t *testing.T) {
	cfg := newReadOnlyRuntimeFixture(t).ConfigPath
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatalf("existing installation opened first memory guide: %v %v", got, err)
	}
	if err := SaveFirstWizardState(cfg, 2, ""); err != nil {
		t.Fatal(err)
	}
	since, err := FirstMemoryGuideSince(cfg)
	if err != nil || since.IsZero() {
		t.Fatal(since, err)
	}
	if err := SaveFirstWizardState(cfg, 3, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.Equal(since) {
		t.Fatal(got, err)
	}
	if err := DismissFirstMemoryGuide(cfg, since.Add(time.Second)); err == nil {
		t.Fatal("dismissed a different guide")
	}
	if err := DismissFirstMemoryGuide(cfg, since); err != nil {
		t.Fatal(err)
	}
	if err := SaveFirstWizardState(cfg, 3, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := FirstMemoryGuideSince(cfg); err != nil || !got.IsZero() {
		t.Fatal(got, err)
	}
}
