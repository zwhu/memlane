package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
)

func generationPollingApp(t *testing.T, handler http.HandlerFunc) (*testHost, chan func()) {
	t.Helper()
	root := t.TempDir()
	token := filepath.Join(root, "manager")
	if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	server := newTestHTTP(handler)

	a := newTestHost(Config{GenerationSetupOnly: true, GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 256)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.ValidationOperation = "ui-long-validation"
	a.integrations.Validation.Status = "running"
	a.integrations.Message = "正在验证"
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-long-validation", Kind: "validations", Profile: "local", Revision: 3}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if a.integrations.ValidationCancel != nil {
			a.integrations.ValidationCancel()
		}
	})
	return a, updates
}

func TestGenerationPollingReceivesOriginalTerminalAfterNinetyRunningReads(t *testing.T) {
	var reads, mutations atomic.Int32
	a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations.Add(1)
			http.Error(w, "unexpected mutation", 500)
			return
		}
		if r.URL.Path == "/v1/generation" {
			json.NewEncoder(w).Encode(GenerationDirectory{})
			return
		}
		status := "running"
		if reads.Add(1) > 90 {
			status = "passed"
		}
		json.NewEncoder(w).Encode(GenerationValidation{Status: status, Plain: true, Schema: true, Quality: true})
	})
	a.pollGenerationValidationWithTiming("ui-long-validation", time.Nanosecond, 5*time.Second)
	deadline := time.After(5 * time.Second)
	for a.integrations.Validation.Status != "passed" {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("observation ended before the original terminal receipt")
		}
	}
	pending, err := a.loadGenerationOperations()
	if reads.Load() != 91 || mutations.Load() != 0 || err != nil || len(pending) != 0 || a.integrations.Message != "" {
		t.Fatal("terminal reconciliation repeated a model operation or lost its journal state")
	}
}

func TestGenerationPollingDeadlineKeepsOriginalOperationWithoutCancellingModel(t *testing.T) {
	var mutations atomic.Int32
	a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations.Add(1)
		}
		json.NewEncoder(w).Encode(GenerationValidation{Status: "running"})
	})
	a.pollGenerationValidationWithTiming("ui-long-validation", time.Hour, 30*time.Millisecond)
	deadline := time.After(3 * time.Second)
	for !strings.Contains(a.integrations.Error, "核对原验证") {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("observation expiry did not explain how to reconcile the original receipt")
		}
	}
	pending, err := a.loadGenerationOperations()
	if err != nil || len(pending) != 1 || mutations.Load() != 0 || a.integrations.Validation.Status != "running" || a.integrations.ValidationOperation != "ui-long-validation" {
		t.Fatal("observation expiry changed or cancelled the backend operation")
	}
}

func TestCancelGenerationValidationHandlesExitUnconfirmedAnd404(t *testing.T) {
	t.Run("local_process_exited true transitions to interrupted and clears journal", func(t *testing.T) {
		prevInterval := generationValidationPollInterval
		generationValidationPollInterval = time.Millisecond
		t.Cleanup(func() { generationValidationPollInterval = prevInterval })

		var deleted atomic.Bool
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/generation/validations/ui-long-validation":
				deleted.Store(true)
				json.NewEncoder(w).Encode(map[string]any{
					"result": map[string]any{"operation_id": "ui-long-validation", "local_process_exited": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/generation/validations/ui-long-validation":
				if deleted.Load() {
					json.NewEncoder(w).Encode(GenerationValidation{Status: "failed", ErrorCode: "validation_interrupted"})
					return
				}
				json.NewEncoder(w).Encode(GenerationValidation{Status: "running"})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
				json.NewEncoder(w).Encode(GenerationDirectory{})
			default:
				http.NotFound(w, r)
			}
		})

		a.cancelGenerationValidation()
		deadline := time.After(5 * time.Second)
		for a.integrations.Busy || a.integrations.Validation.Status != "failed" {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("cancel did not reach terminal interrupted state: busy=%v val=%+v", a.integrations.Busy, a.integrations.Validation)
			}
		}
		if a.integrations.Validation.ErrorCode != "validation_interrupted" || a.integrations.Message != "" {
			t.Fatalf("unexpected cancelled state: val=%+v msg=%q", a.integrations.Validation, a.integrations.Message)
		}
		if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 0 {
			t.Fatalf("cancelled validation left pending op: %v (%v)", pending, err)
		}
	})

	t.Run("local_process_exited false surfaces unconfirmed exit error", func(t *testing.T) {
		prevInterval := generationValidationPollInterval
		generationValidationPollInterval = time.Hour
		t.Cleanup(func() { generationValidationPollInterval = prevInterval })

		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodDelete:
				json.NewEncoder(w).Encode(map[string]any{
					"result": map[string]any{"operation_id": "ui-long-validation", "local_process_exited": false},
				})
			case http.MethodGet:
				json.NewEncoder(w).Encode(GenerationValidation{Status: "running"})
			}
		})
		a.cancelGenerationValidation()
		deadline := time.After(5 * time.Second)
		for a.integrations.Busy || !strings.Contains(a.integrations.Error, "尚未确认验证进程已退出") {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("expected unconfirmed exit error, got busy=%v err=%q", a.integrations.Busy, a.integrations.Error)
			}
		}
		if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 1 {
			t.Fatalf("unconfirmed exit should keep pending operation: %v (%v)", pending, err)
		}
	})

	t.Run("delete 404 clears journal and allows retry", func(t *testing.T) {
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"error":"generation_validation_not_found"}`))
				return
			}
			json.NewEncoder(w).Encode(GenerationDirectory{})
		})
		a.cancelGenerationValidation()
		deadline := time.After(5 * time.Second)
		for a.integrations.Busy || a.integrations.Validation.ErrorCode != "validation_not_recorded" {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("delete 404 did not transition to validation_not_recorded: busy=%v val=%+v", a.integrations.Busy, a.integrations.Validation)
			}
		}
		if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 0 {
			t.Fatalf("delete 404 did not clear pending journal: %v (%v)", pending, err)
		}
	})
}

func TestGenerationDirectoryValidatedAndLatestValidationWithCancelledRevalidations(t *testing.T) {
	ref := &GenerationRef{ID: "prov", Revision: 1}
	row := GenerationRow{
		Revision: 1,
		Digest:   "digest-passed",
		Profile:  GenerationProfile{Mode: "provider", Provider: "openai", Model: "gpt-test", Endpoint: "https://example.test/v1"},
	}

	// Existing passed at rev=1 plus two cancelled revalidations at rev=0 must preserve validated=true and unique latestValidation.
	dir := GenerationDirectory{
		Profiles: map[string][]GenerationRow{"prov": {row}},
		Validations: map[string]GenerationValidation{
			"op-pass":     {Status: "passed", Digest: "digest-passed", Plain: true, Schema: true, Quality: true, RegisteredRevision: 1},
			"op-cancel-1": {Status: "failed", Digest: "digest-passed", ErrorCode: "validation_interrupted", RegisteredRevision: 0},
			"op-cancel-2": {Status: "failed", Digest: "digest-passed", ErrorCode: "validation_interrupted", RegisteredRevision: 0},
		},
	}
	if !dir.validated(ref) {
		t.Fatal("cancelled revalidations at rev=0 revoked existing passed validation")
	}
	latestID, latest := dir.latestValidation("digest-passed")
	if latestID != "op-pass" || latest.Status != "passed" {
		t.Fatalf("latestValidation = (%q, %+v), want op-pass", latestID, latest)
	}

	// Unvalidated digest with consecutive cancellations at rev=1 and rev=2 must not tie at 0==0.
	unvalRow := GenerationRow{Revision: 1, Digest: "digest-unval", Profile: row.Profile}
	unvalDir := GenerationDirectory{
		Profiles: map[string][]GenerationRow{"prov": {unvalRow}},
		Validations: map[string]GenerationValidation{
			"op-c1": {Status: "failed", Digest: "digest-unval", ErrorCode: "validation_interrupted", RegisteredRevision: 1},
			"op-c2": {Status: "failed", Digest: "digest-unval", ErrorCode: "validation_interrupted", RegisteredRevision: 2},
		},
	}
	if unvalDir.validated(ref) {
		t.Fatal("cancelled-only digest reported as validated")
	}
	latestID, latest = unvalDir.latestValidation("digest-unval")
	if latestID != "op-c2" || latest.ErrorCode != "validation_interrupted" {
		t.Fatalf("unvalidated latestValidation = (%q, %+v), want op-c2", latestID, latest)
	}
}

func TestValidationCleanupUnconfirmedSurvivesPollAndRefresh(t *testing.T) {
	row := GenerationRow{
		Revision: 3,
		Digest:   "digest-unconfirmed",
		Profile:  GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3", Endpoint: "http://127.0.0.1:11434"},
	}
	cleanupReceipt := GenerationValidation{
		Reference: &GenerationRef{ID: "local", Revision: 3},
		Digest:    row.Digest,
		Status:    "result_unknown",
		ErrorCode: "validation_cleanup_unconfirmed",
	}
	dir := GenerationDirectory{
		Revision:    5,
		Profiles:    map[string][]GenerationRow{"local": {row}},
		Validations: map[string]GenerationValidation{"ui-long-validation": cleanupReceipt},
	}

	t.Run("settings poll and subsequent RefreshIntegrations preserve pending journal", func(t *testing.T) {
		var refreshes atomic.Int32
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/generation/validations/ui-long-validation":
				json.NewEncoder(w).Encode(cleanupReceipt)
			case "/v1/generation":
				refreshes.Add(1)
				json.NewEncoder(w).Encode(dir)
			default:
				http.NotFound(w, r)
			}
		})
		a.pollGenerationValidationWithTiming("ui-long-validation", time.Millisecond, 5*time.Second)
		deadline := time.After(5 * time.Second)
		for refreshes.Load() == 0 || a.integrations.Loading || a.integrations.Validation.ErrorCode != "validation_cleanup_unconfirmed" {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("did not complete poll+refresh: refreshes=%d loading=%v val=%+v",
					refreshes.Load(), a.integrations.Loading, a.integrations.Validation)
			}
		}
		pending, err := a.loadGenerationOperations()
		if err != nil || len(pending) != 1 || pending[0].Operation != "ui-long-validation" {
			t.Fatalf("RefreshIntegrations cleared validation_cleanup_unconfirmed pending op: %+v (%v)", pending, err)
		}
		if len(a.integrations.PendingOperations) != 1 {
			t.Fatalf("in-memory PendingOperations lost cleanup_unconfirmed lock: %+v", a.integrations.PendingOperations)
		}
	})

	t.Run("onboarding validate and subsequent RefreshIntegrations preserve pending journal", func(t *testing.T) {
		var opID atomic.Value
		var refreshes atomic.Int32
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/validations":
				var body struct {
					OperationID string `json:"operation_id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				opID.Store(body.OperationID)
				w.WriteHeader(http.StatusAccepted)
				json.NewEncoder(w).Encode(map[string]any{
					"status":       "running",
					"operation_id": body.OperationID,
					"result":       map[string]any{"operation_id": body.OperationID, "status": "running"},
				})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/validations/"):
				json.NewEncoder(w).Encode(cleanupReceipt)
			case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
				refreshes.Add(1)
				id, _ := opID.Load().(string)
				out := dir
				if id != "" {
					out.Validations = map[string]GenerationValidation{id: cleanupReceipt}
				}
				json.NewEncoder(w).Encode(out)
			default:
				http.NotFound(w, r)
			}
		})
		// Start from a clean journal for onboarding run.
		if !a.finishGenerationOperation("ui-long-validation") {
			t.Fatal("failed to clear seed operation")
		}
		a.initialSetup = true
		controlClient, ok := a.accessClient()
		if !ok {
			t.Fatal("missing onboarding control client")
		}
		run := onboardingGenerationRun{
			client:     controlClient,
			directory:  dir,
			operations: a.generationOperationsDir(),
			ref:        &GenerationRef{ID: "local", Revision: 3},
		}
		err := run.validate(context.Background(), func(GenerationValidation, time.Time) {}, func() bool { return true })
		if err == nil {
			t.Fatal("expected onboarding validate to fail on validation_cleanup_unconfirmed")
		}
		recordedOp, _ := opID.Load().(string)
		if recordedOp == "" {
			t.Fatal("missing recorded onboarding validation op")
		}
		beforeRefresh := refreshes.Load()
		a.RefreshIntegrations()
		deadline := time.After(5 * time.Second)
		for refreshes.Load() == beforeRefresh || a.integrations.Loading {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("onboarding RefreshIntegrations did not complete: refreshes=%d loading=%v", refreshes.Load(), a.integrations.Loading)
			}
		}
		pending, loadErr := a.loadGenerationOperations()
		if loadErr != nil || len(pending) != 1 || pending[0].Operation != recordedOp {
			t.Fatalf("onboarding RefreshIntegrations cleared validation_cleanup_unconfirmed op: %+v (%v)", pending, loadErr)
		}
	})

	t.Run("DELETE with missing operation_id is fail-closed", func(t *testing.T) {
		prevInterval := generationValidationPollInterval
		generationValidationPollInterval = time.Hour
		t.Cleanup(func() { generationValidationPollInterval = prevInterval })

		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodDelete:
				w.Write([]byte(`{"result":{}}`))
			case http.MethodGet:
				json.NewEncoder(w).Encode(GenerationValidation{Status: "running"})
			}
		})
		a.cancelGenerationValidation()
		deadline := time.After(5 * time.Second)
		for a.integrations.Busy || !strings.Contains(a.integrations.Error, "尚未确认验证进程已退出") {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("malformed DELETE receipt did not fail closed: busy=%v err=%q", a.integrations.Busy, a.integrations.Error)
			}
		}
		if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 1 {
			t.Fatalf("malformed DELETE receipt cleared pending journal: %+v (%v)", pending, err)
		}
	})

	t.Run("sync POST result_unknown validation_cleanup_unconfirmed keeps journal", func(t *testing.T) {
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/validations":
				json.NewEncoder(w).Encode(cleanupReceipt)
			case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
				json.NewEncoder(w).Encode(dir)
			default:
				http.NotFound(w, r)
			}
		})
		if !a.finishGenerationOperation("ui-long-validation") {
			t.Fatal("failed to clear seed op")
		}
		a.integrations.Generation = dir
		a.integrations.editProfile("local", row)
		a.generationAction("validations")
		deadline := time.After(5 * time.Second)
		for a.integrations.Busy || a.integrations.Validation.ErrorCode != "validation_cleanup_unconfirmed" {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("generationAction did not finish: busy=%v val=%+v", a.integrations.Busy, a.integrations.Validation)
			}
		}
		if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 1 {
			t.Fatalf("generationAction cleared validation_cleanup_unconfirmed journal: %+v (%v)", pending, err)
		}
	})
}

func TestDiscardDraftDuringActiveAsyncValidationPreservesProgressAndStopButton(t *testing.T) {
	prevInterval := generationValidationPollInterval
	generationValidationPollInterval = time.Hour
	t.Cleanup(func() { generationValidationPollInterval = prevInterval })

	row := GenerationRow{
		Revision: 3,
		Digest:   "digest-active",
		Profile:  GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3", Endpoint: "http://127.0.0.1:11434"},
	}
	dir := GenerationDirectory{
		Revision: 4,
		Profiles: map[string][]GenerationRow{"local": {row}},
	}
	var pollReads atomic.Int32
	a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/generation/validations/ui-long-validation":
			pollReads.Add(1)
			json.NewEncoder(w).Encode(GenerationValidation{Status: "running", Phase: "probe"})
		case "/v1/generation":
			json.NewEncoder(w).Encode(dir)
		default:
			http.NotFound(w, r)
		}
	})
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.integrations.Generation = dir
	a.integrations.editProfile("local", row)
	a.integrations.ValidationOperation = "ui-long-validation"
	a.integrations.Validation = GenerationValidation{Status: "running", Phase: "probe"}
	a.integrations.ValidationStartedAt = time.Now()
	a.integrations.Model = "edited-draft-model"

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationSettings(c) })
	}, 1200, 820)
	tt.Frame()
	if !tt.HasText("停止验证") || tt.HasText("待核对操作") {
		t.Fatalf("active validation editor should show 停止验证 without duplicate 待核对操作: %v", tt.Texts())
	}

	clickProjectUI(t, tt, "取消修改")
	deadline := time.After(5 * time.Second)
	for pollReads.Load() == 0 {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("discarding draft did not resume polling for active validation")
		}
	}
	// Drain queued UI update from poll response.
	for len(updates) > 0 {
		(<-updates)()
	}
	if a.integrations.Model != "qwen3" {
		t.Fatalf("draft model was not restored: got %q, want qwen3", a.integrations.Model)
	}
	if a.integrations.ValidationOperation != "ui-long-validation" || !generationValidationActive(a.integrations.Validation) {
		t.Fatalf("active validation state lost after discarding draft: op=%q val=%+v",
			a.integrations.ValidationOperation, a.integrations.Validation)
	}
	tt.Frame()
	if !tt.HasText("停止验证") || tt.HasText("待核对操作") {
		t.Fatalf("after discarding draft, expected 停止验证 visible without duplicate 待核对操作: %v", tt.Texts())
	}
}

func TestReopenWithPendingAsyncValidationShowsReviewAndRecoversOrUnlocks(t *testing.T) {
	prevInterval := generationValidationPollInterval
	generationValidationPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { generationValidationPollInterval = prevInterval })

	row := GenerationRow{
		Revision: 3,
		Digest:   "digest-reopen",
		Profile:  GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3", Endpoint: "http://127.0.0.1:11434"},
	}
	dir := GenerationDirectory{
		Revision: 4,
		Profiles: map[string][]GenerationRow{"local": {row}},
	}
	var finished atomic.Bool
	a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/generation":
			out := dir
			if finished.Load() {
				out.Validations = map[string]GenerationValidation{
					"ui-long-validation": {
						Reference: &GenerationRef{ID: "local", Revision: 3},
						Digest:    row.Digest,
						Status:    "passed",
						Plain:     true,
						Schema:    true,
						Quality:   true,
					},
				}
			}
			json.NewEncoder(w).Encode(out)
		case "/v1/generation/validations/ui-long-validation":
			if finished.Load() {
				json.NewEncoder(w).Encode(GenerationValidation{
					Reference: &GenerationRef{ID: "local", Revision: 3},
					Digest:    row.Digest,
					Status:    "passed",
					Plain:     true,
					Schema:    true,
					Quality:   true,
				})
				return
			}
			json.NewEncoder(w).Encode(GenerationValidation{Status: "running", Phase: "probe"})
		default:
			http.NotFound(w, r)
		}
	})
	// Simulate cold reopen: journal still holds ui-long-validation on disk, but UI memory is blank.
	a.integrations = IntegrationState{}
	a.RefreshIntegrations()
	deadline := time.After(5 * time.Second)
	for !a.integrations.GenerationLoaded || a.integrations.Loading {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("reopen RefreshIntegrations did not complete")
		}
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationSettings(c) })
	}, 1200, 820)
	tt.Frame()
	if !tt.HasText("待核对操作") || !tt.HasText("验证配置 · local") || !tt.HasText("核对原操作") {
		t.Fatalf("reopened pending async validation missing review card: %v", tt.Texts())
	}

	// Click "核对原操作" -> resumes active polling, displays "停止验证", hides duplicate pending card.
	clickProjectUI(t, tt, "核对原操作")
	deadline = time.After(5 * time.Second)
	for !generationValidationActive(a.integrations.Validation) {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatalf("reviewing pending validation did not recover running state: val=%+v", a.integrations.Validation)
		}
	}
	tt.Frame()
	if !tt.HasText("停止验证") || tt.HasText("待核对操作") {
		t.Fatalf("recovered active validation should show 停止验证 without duplicate 待核对操作: %v", tt.Texts())
	}

	// Once backend completes, poller clears .ui-operations and unlocks buttons.
	finished.Store(true)
	deadline = time.After(5 * time.Second)
	for a.integrations.Validation.Status != "passed" || a.integrations.Loading || len(a.integrations.PendingOperations) != 0 {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatalf("recovered validation did not unlock upon completion: val=%+v loading=%v pending=%+v",
				a.integrations.Validation, a.integrations.Loading, a.integrations.PendingOperations)
		}
	}
	if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 0 {
		t.Fatalf("completed validation left pending journal on disk: %+v (%v)", pending, err)
	}
}

func TestGenerationAddAndEditStayInlineAndDiscardRemovesSecret(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.integrations.Generation.Profiles = map[string][]GenerationRow{"provider": {{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "openai", Model: "saved-model"}}}}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Gap(16).Children(func() { a.generationSettings(c) })
	}, 1200, 820)
	if !tt.HasText("供应商协议") {
		t.Fatal("saved Provider fields are not inline")
	}
	clickProjectUI(t, tt, "添加配置")
	if !a.integrations.Editor || !tt.HasText("Provider 配置") || !tt.HasText("供应商协议") {
		t.Fatal("new Provider fields missing inline")
	}
	// A new form must not turn omitted options into client-selected values.
	raw, err := json.Marshal(a.integrations.draftProfile())
	if err != nil || strings.Contains(string(raw), `"temperature"`) || strings.Contains(string(raw), `"max_output_tokens"`) {
		t.Fatalf("new Provider form synthesized generation parameters: %s, %v", raw, err)
	}
	fixtureImage(t, tt, "generation-add-modal")
	a.integrations.APIKey = "private-unsaved-key"
	clickProjectUI(t, tt, "取消修改")
	if a.integrations.APIKey != "" || !tt.HasText("供应商协议") {
		t.Fatal("dismissed editor kept a live credential field")
	}
	clickProjectUI(t, tt, "配置模型：provider")
	if !tt.HasText("Provider 配置") || a.integrations.Model != "saved-model" {
		t.Fatal("existing profile did not open in the shared editor")
	}
}

func TestProviderDeletionConfirmsExactProfileAndReconcilesUnknownWithoutResending(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "unknown"}[unknown], func(t *testing.T) {
			root := t.TempDir()
			key := filepath.Join(root, "token")
			if err := os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			var posts atomic.Int32
			profile := GenerationRow{Revision: 2, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "reviewed-model"}}
			server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					posts.Add(1)
					var payload map[string]any
					json.NewDecoder(r.Body).Decode(&payload)
					if r.URL.Path != "/v1/generation/profiles/provider/delete" || payload["profile_revision"] != float64(2) || payload["expected_revision"] != float64(5) {
						t.Error("delete did not preserve the reviewed profile and directory version")
					}
					if unknown {
						w.WriteHeader(503)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"id": "provider", "deleted": true}})
				} else if strings.Contains(r.URL.Path, "/operations/") {
					json.NewEncoder(w).Encode(map[string]any{"recorded": true, "result": map[string]any{"id": "provider", "deleted": true}})
				} else {
					// Failed writes may still have committed; an unchanged list is not a receipt.
					json.NewEncoder(w).Encode(GenerationDirectory{Revision: 5, Profiles: map[string][]GenerationRow{"provider": {profile}}})
				}
			})

			a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key}}, nil)
			a.client.HTTP = server.client
			a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: GenerationDirectory{Revision: 5, Profiles: map[string][]GenerationRow{"provider": {profile}}}}
			updates := make(chan func(), 16)
			a.dispatch = func(fn func()) { updates <- fn }
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Padding(24).Gap(16).Children(func() { a.generationSettings(c) })
			}, 1200, 820)
			clickProjectUI(t, tt, "删除模型：provider")
			if posts.Load() != 0 || !tt.HasText("删除模型配置？") {
				t.Fatal("delete skipped explicit confirmation")
			}
			if !unknown {
				fixtureImage(t, tt, "generation-delete-modal")
			}
			clickProjectUI(t, tt, "确认删除模型：provider")
			drainReading(t, updates, func() bool { return !a.integrations.Busy })
			if unknown {
				if !a.integrations.pendingGenerationProfile("provider") || len(a.integrations.Generation.Profiles["provider"]) == 0 {
					t.Fatal("unknown deletion was silently hidden or lost its operation")
				}
				a.reviewPendingGeneration(a.integrations.PendingOperations[0])
				drainReading(t, updates, func() bool { return !a.integrations.Busy })
			}
			if posts.Load() != 1 || len(a.integrations.Generation.Profiles["provider"]) != 0 || a.integrations.pendingGenerationProfile("provider") {
				t.Fatal("deletion was not acknowledged or recovery repeated the write")
			}
		})
	}
}

func TestProviderDeletionProtectsEveryActiveRevisionAndPendingWork(t *testing.T) {
	s := IntegrationState{Generation: GenerationDirectory{Active: &GenerationRef{ID: "provider", Revision: 1}}}
	if s.generationDeleteBlock("provider") == "" {
		t.Fatal("active profile can be deleted via a later revision")
	}
	s.Generation.Active, s.Generation.Next = nil, &GenerationRef{ID: "provider", Revision: 1}
	if s.generationDeleteBlock("provider") == "" {
		t.Fatal("next startup profile can be deleted")
	}
	s.Generation.Next = nil
	s.Generation.Validations = map[string]GenerationValidation{"unknown": {Reference: &GenerationRef{ID: "provider", Revision: 1}, Status: "result_unknown"}}
	if s.generationDeleteBlock("provider") == "" {
		t.Fatal("unknown validation can lose its configuration")
	}
}

func generationUpdate(t *testing.T, updates <-chan func()) {
	t.Helper()
	select {
	case f := <-updates:
		f()
	case <-time.After(5 * time.Second):
		t.Fatal("missing generation update")
	}
}

func TestGenerationUnknownOperationsSurviveReopenAndOnlyReadOriginalReceipts(t *testing.T) {
	for _, kind := range []string{"save", "next", "validations"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			token := filepath.Join(root, "manager.token")
			if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			row := GenerationRow{Revision: 1, Digest: "digest", Profile: GenerationProfile{Mode: "provider", Provider: "custom", Model: "model", Endpoint: "https://example.test/v1", CredentialConfigured: true, CredentialVersion: "v1"}}
			directory := GenerationDirectory{Revision: 2, Active: &GenerationRef{ID: "old", Revision: 1}, Profiles: map[string][]GenerationRow{"api": {row}}}
			if kind == "next" {
				directory.Validations = map[string]GenerationValidation{
					"probe": {Digest: row.Digest, Status: "passed", Plain: true, Schema: true, Quality: true},
				}
			}
			cfg := Config{GenerationFile: filepath.Join(root, "generation.json")}
			var mutations atomic.Int32
			var confirmed atomic.Bool
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != "GET" {
					mutations.Add(1)
					pending, err := newTestHost(cfg, nil).loadGenerationOperations()
					if err != nil || len(pending) != 1 || pending[0].Kind != kind {
						t.Error("request preceded durable receipt", pending, err)
					}
					if len(pending) == 1 {
						b, _ := os.ReadFile(filepath.Join(cfg.GenerationFile+".ui-operations", pending[0].Operation+".json"))
						if strings.Contains(string(b), "synthetic-secret") || strings.Contains(string(b), "api_key") || strings.Contains(string(b), "endpoint") {
							t.Error("request body leaked into journal")
						}
					}
					w.WriteHeader(503)
					fmt.Fprint(w, `{"error":"result_unknown"}`)
					return
				}
				switch {
				case r.URL.Path == "/v1/connections":
					fmt.Fprint(w, `{"revision":2,"connections":[]}`)
				case r.URL.Path == "/v1/generation":
					json.NewEncoder(w).Encode(directory)
				case strings.HasPrefix(r.URL.Path, "/v1/generation/operations/"):
					if kind == "save" {
						fmt.Fprint(w, `{"recorded":true,"result":{"id":"api","revision":1}}`)
					} else {
						fmt.Fprint(w, `{"recorded":true,"result":{"next":{"id":"api","revision":1}}}`)
					}
				case strings.HasPrefix(r.URL.Path, "/v1/generation/validations/"):
					status := "result_unknown"
					if confirmed.Load() {
						status = "passed"
					}
					json.NewEncoder(w).Encode(GenerationValidation{Status: status})
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			cfg.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}
			a := newTestHost(cfg, nil)
			updates := make(chan func(), 16)
			a.client.HTTP = &http.Client{Transport: transport}
			a.dispatch = func(f func()) { updates <- f }
			a.integrations.Generation = directory
			a.integrations.editProfile("api", row)
			if kind == "save" {
				a.integrations.APIKey = "synthetic-secret"
				a.saveGeneration()
			} else {
				a.generationAction(kind)
			}
			generationUpdate(t, updates)
			if kind == "validations" {
				generationUpdate(t, updates)
			}
			if mutations.Load() != 1 {
				t.Fatal("initial request missing")
			}
			b := newTestHost(cfg, nil)
			reopened := make(chan func(), 16)
			b.client.HTTP = &http.Client{Transport: transport}
			b.dispatch = func(f func()) { reopened <- f }
			b.RefreshIntegrations()
			generationUpdate(t, reopened)
			if len(b.integrations.PendingOperations) != 1 {
				t.Fatal("reopen lost the unknown operation", b.integrations.PendingOperations)
			}
			pending := b.integrations.PendingOperations[0]
			confirmed.Store(true)
			b.reviewPendingGeneration(pending)
			generationUpdate(t, reopened)
			if mutations.Load() != 1 {
				t.Fatal("review repeated a mutation")
			}
			recovered, err := b.loadGenerationOperations()
			if err != nil || len(recovered) != 0 {
				t.Fatal("confirmed receipt not cleared", recovered, err)
			}
			if b.integrations.Generation.Active.ID != "old" {
				t.Fatal("review switched active configuration")
			}
			if kind == "save" && (b.integrations.Saved == nil || b.integrations.Saved.ID != "api" || b.integrations.APIKey != "") {
				t.Fatal("save receipt did not restore safe profile")
			}
		})
	}
}

func TestGenerationOperationJournalRejectsDuplicateAndDamagedMetadata(t *testing.T) {
	a := newTestHost(Config{GenerationFile: filepath.Join(t.TempDir(), "generation.json")}, nil)
	first := generationUIOperation{Operation: "ui-original", Kind: "save", Profile: "api"}
	if err := a.recordGenerationOperation(first); err != nil {
		t.Fatal(err)
	}
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-retry", Kind: "validations", Profile: "api"}); err == nil {
		t.Fatal("unknown profile operation implicitly repeated")
	}
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-other", Kind: "save", Profile: "other"}); err != nil {
		t.Fatal("unrelated profile blocked", err)
	}
	path := filepath.Join(a.generationOperationsDir(), first.Operation+".json")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.loadGenerationOperations(); err == nil {
		t.Fatal("public journal accepted")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-another", Kind: "save", Profile: "third"}); err == nil {
		t.Fatal("corrupt recovery metadata ignored before a mutation")
	}
}

func TestConnectionAndProviderPendingOperationsRemainIndependent(t *testing.T) {
	a := newTestHost(Config{GenerationFile: filepath.Join(t.TempDir(), "generation.json")}, nil)
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-agent", Kind: "connection_prepare", Profile: "same-id"}); err != nil {
		t.Fatal(err)
	}
	if a.integrations.pendingGenerationProfile("same-id") || a.integrations.hasPendingGeneration() {
		t.Fatal("Agent pending operation blocked provider configuration")
	}
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-provider", Kind: "save", Profile: "same-id"}); err != nil {
		t.Fatal("Provider blocked by unrelated Agent receipt", err)
	}
	if a.integrations.pendingConnection("same-id") == nil || !a.integrations.pendingGenerationProfile("same-id") {
		t.Fatal("shared journal lost distinct pending operations")
	}
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-agent-again", Kind: "connection_activate", Profile: "same-id"}); err == nil {
		t.Fatal("unknown Agent operation implicitly replaced")
	}
}

func TestGenerationOperationRecoveryProcess(t *testing.T) {
	if file := os.Getenv("MEMLANE_TEST_GENERATION_JOURNAL"); file != "" {
		rows, err := newTestHost(Config{GenerationFile: file}, nil).loadGenerationOperations()
		if err != nil || len(rows) != 1 || rows[0].Operation != "ui-crashed" {
			t.Fatal("process recovery failed", rows, err)
		}
		fmt.Println("independent-process-recovered-original-operation")
		return
	}
	file := filepath.Join(t.TempDir(), "generation.json")
	a := newTestHost(Config{GenerationFile: file}, nil)
	if err := a.recordGenerationOperation(generationUIOperation{Operation: "ui-crashed", Kind: "next", Profile: "api", Revision: 2}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestGenerationOperationRecoveryProcess$")
	cmd.Env = append(os.Environ(), "MEMLANE_TEST_GENERATION_JOURNAL="+file)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "independent-process-recovered-original-operation") {
		t.Fatal("independent process lost recovery", string(output), err)
	}
}

func TestGenerationJournalSharesAtomicRepairRecordsWithControlPlane(t *testing.T) {
	a := newTestHost(Config{GenerationFile: filepath.Join(t.TempDir(), "generation.json")}, nil)
	op := generationUIOperation{Operation: "ui-trae-repair", Kind: "connection_repair_trae_hooks", Profile: "trae"}
	if !op.Valid() || !op.IsConnection() {
		t.Fatal("repair journal kind must be recognized as a connection operation")
	}
	if err := a.recordGenerationOperation(op); err != nil {
		t.Fatal(err)
	}
	root := a.generationOperationsDir()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != op.Operation+".json" {
		t.Fatalf("expected only the committed journal entry, got %v, %v", entries, err)
	}
	shared, err := controlplane.LoadUIOperations(root)
	if err != nil || len(shared) != 1 || shared[0] != controlplane.UIOperation(op) {
		t.Fatalf("shared journal could not recover repair: %v, %v", shared, err)
	}
	if !a.finishGenerationOperation(op.Operation) {
		t.Fatal(a.integrations.Error)
	}
	shared, err = controlplane.LoadUIOperations(root)
	if err != nil || len(shared) != 0 {
		t.Fatalf("finished entry remains: %v, %v", shared, err)
	}
}

func TestGenerationParameterRoundTripInvalidationAndExplicitZero(t *testing.T) {
	zero, limit := 0.0, 8192
	s := IntegrationState{}
	row := GenerationRow{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "synthetic", Endpoint: "http://127.0.0.1:11434", Temperature: &zero, MaxOutputTokens: &limit}}
	s.editProfile("local", row)
	if s.Temperature != "0" || s.MaxOutputTokens != "8192" || !s.cleanSaved() {
		t.Fatal("saved parameters did not reopen cleanly")
	}
	raw, err := json.Marshal(s.draftProfile())
	if err != nil || !strings.Contains(string(raw), `"temperature":0`) || !strings.Contains(string(raw), `"max_output_tokens":8192`) {
		t.Fatalf("explicit zero or token limit lost: %s, %v", raw, err)
	}
	for _, value := range []string{"0.6", "NaN", "Inf", "-1", "3", "bad"} {
		s.Temperature = value
		if s.cleanSaved() {
			t.Fatalf("edited or invalid parameter retained validation: %q", value)
		}
	}
	s.Temperature = "0"
	for _, value := range []string{"4096", "", "0", "-1", "8192.0", "131073", "bad"} {
		s.MaxOutputTokens = value
		if s.cleanSaved() {
			t.Fatalf("edited or invalid limit retained validation: %q", value)
		}
	}
	s.editProfile("legacy", GenerationRow{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "old", Endpoint: "http://127.0.0.1:11434"}})
	if s.Temperature != "" || s.MaxOutputTokens != "" || s.draftProfile().Temperature != nil || s.draftProfile().MaxOutputTokens != nil || !s.cleanSaved() {
		t.Fatal("legacy profile inherited another profile's parameters")
	}
}

func TestGenerationInvalidParametersRejectBeforeJournalOrRequest(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(500)
	})

	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	a.integrations = IntegrationState{Loaded: true, Editor: true, GenerationProviderDialog: true, ProfileID: "local", DraftMode: "provider", ProviderLabel: "Ollama", Model: "synthetic", Endpoint: "http://127.0.0.1:11434"}
	for _, values := range [][2]string{{"NaN", "8192"}, {"0.6", "0"}, {"0.6", "8192.0"}} {
		a.integrations.Temperature, a.integrations.MaxOutputTokens = values[0], values[1]
		a.saveGeneration()
		if a.integrations.Error == "" || a.integrations.Busy || a.integrations.SaveOperation != "" || len(a.integrations.PendingOperations) != 0 || requests.Load() != 0 {
			t.Fatal("invalid parameter created a pending write or reached the server")
		}
	}
}
