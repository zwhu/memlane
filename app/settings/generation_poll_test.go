package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func generationPollingApp(t *testing.T, handler http.HandlerFunc) (*testHost, chan func()) {
	t.Helper()
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	requireNoErr(t, os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600))
	server := newTestHTTP(handler)

	a := newTestHost(Config{GenerationSetupOnly: true, GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 256)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.ValidationOperation = "ui-long-validation"
	a.integrations.Validation.Status = "running"
	a.integrations.Message = "正在验证"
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
		if r.URL.Path == "/api/generation" {
			writeJSON(w, GenerationDirectory{})
			return
		}
		status := "running"
		if reads.Add(1) > 90 {
			status = "passed"
		}
		writeJSON(w, GenerationValidation{Status: status, Plain: true, Schema: true, Quality: true})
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
	require(t, !(reads.Load() != 91 || mutations.Load() != 0 || a.integrations.Message != ""), "terminal reconciliation repeated a model operation")
}

func TestGenerationPollingDeadlineKeepsOriginalOperationWithoutCancellingModel(t *testing.T) {
	var mutations atomic.Int32
	a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations.Add(1)
		}
		writeJSON(w, GenerationValidation{Status: "running"})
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
	require(t, !(mutations.Load() != 0 || a.integrations.Validation.Status != "running" || a.integrations.ValidationOperation != "ui-long-validation"), "observation expiry changed or cancelled the backend operation")
}

func TestCancelGenerationValidationHandlesExitUnconfirmedAnd404(t *testing.T) {
	t.Run("local_process_exited true transitions to interrupted", func(t *testing.T) {
		prevInterval := generationValidationPollInterval
		generationValidationPollInterval = time.Millisecond
		t.Cleanup(func() { generationValidationPollInterval = prevInterval })

		var deleted atomic.Bool
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/generation/validations/ui-long-validation":
				deleted.Store(true)
				json.NewEncoder(w).Encode(map[string]any{
					"result": map[string]any{"operation_id": "ui-long-validation", "local_process_exited": true},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/generation/validations/ui-long-validation":
				if deleted.Load() {
					writeJSON(w, GenerationValidation{Status: "failed", ErrorCode: "validation_interrupted"})
					return
				}
				writeJSON(w, GenerationValidation{Status: "running"})
			case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
				writeJSON(w, GenerationDirectory{})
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
		requiref(t, !(a.integrations.Validation.ErrorCode != "validation_interrupted" || a.integrations.Message != ""), "unexpected cancelled state: val=%+v msg=%q", a.integrations.Validation, a.integrations.Message)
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
				writeJSON(w, GenerationValidation{Status: "running"})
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
	})

	t.Run("delete 404 allows retry", func(t *testing.T) {
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"error":"generation_validation_not_found"}`))
				return
			}
			writeJSON(w, GenerationDirectory{})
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
	})
}

func TestGenerationDirectoryValidatedAndLatestValidationWithCancelledRevalidations(t *testing.T) {
	ref := &GenerationRef{ID: "prov", Revision: 1}
	row := GenerationRow{
		Revision: 1,
		Digest:   "digest-passed",
		Profile:  GenerationProfile{Mode: "provider", Provider: "openai", Model: "gpt-test", Endpoint: "https://example.test/v1"},
	}
	dir := GenerationDirectory{
		Profiles: map[string][]GenerationRow{"prov": {row}},
		Validations: map[string]GenerationValidation{
			"op-pass":     {Status: "passed", Digest: "digest-passed", Plain: true, Schema: true, Quality: true, RegisteredRevision: 1},
			"op-cancel-1": {Status: "failed", Digest: "digest-passed", ErrorCode: "validation_interrupted", RegisteredRevision: 0},
			"op-cancel-2": {Status: "failed", Digest: "digest-passed", ErrorCode: "validation_interrupted", RegisteredRevision: 0},
		},
	}
	require(t, dir.validated(ref), "cancelled revalidations at rev=0 revoked existing passed validation")
	latestID, latest := dir.latestValidation("digest-passed")
	requiref(t, !(latestID != "op-pass" || latest.Status != "passed"), "latestValidation = (%q, %+v), want op-pass", latestID, latest)
}

func TestGenerationParameterRoundTripInvalidationAndExplicitZero(t *testing.T) {
	zero, limit := 0.0, 8192
	s := IntegrationState{}
	row := GenerationRow{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "synthetic", Endpoint: "http://127.0.0.1:11434", Temperature: &zero, MaxOutputTokens: &limit}}
	s.editProfile("local", row)
	require(t, !(s.Temperature != "0" || s.MaxOutputTokens != "8192" || !s.cleanSaved()), "saved parameters did not reopen cleanly")
	raw, err := json.Marshal(s.draftProfile())
	requiref(t, !(err != nil || !strings.Contains(string(raw), `"temperature":0`) || !strings.Contains(string(raw), `"max_output_tokens":8192`)), "explicit zero or token limit lost: %s, %v", raw, err)
	for _, value := range []string{"0.6", "NaN", "Inf", "-1", "3", "bad"} {
		s.Temperature = value
		requiref(t, !(s.cleanSaved()), "edited or invalid parameter retained validation: %q", value)
	}
	s.Temperature = "0"
	for _, value := range []string{"4096", "", "0", "-1", "8192.0", "131073", "bad"} {
		s.MaxOutputTokens = value
		requiref(t, !(s.cleanSaved()), "edited or invalid limit retained validation: %q", value)
	}
	s.editProfile("legacy", GenerationRow{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "old", Endpoint: "http://127.0.0.1:11434"}})
	require(t, !(s.Temperature != "" || s.MaxOutputTokens != "" || s.draftProfile().Temperature != nil || s.draftProfile().MaxOutputTokens != nil || !s.cleanSaved()), "legacy profile inherited another profile's parameters")
}

func TestGenerationInvalidParametersRejectBeforeRequest(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	requireNoErr(t, os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600))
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
		require(t, !(a.integrations.Error == "" || a.integrations.Busy || requests.Load() != 0), "invalid parameter reached the server")
	}
}
