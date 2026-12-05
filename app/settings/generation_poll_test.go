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

func TestValidateGenerationSynchronousSuccessAndClientCancel(t *testing.T) {
	t.Run("synchronous validate completes and refreshes directory", func(t *testing.T) {
		var postCount atomic.Int32
		ref := GenerationRef{ID: "p1", Revision: 1}
		row := GenerationRow{Revision: 1, Digest: "d1", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3", Endpoint: "http://127.0.0.1:11434"}}
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "POST /api/generation/validate":
				postCount.Add(1)
				writeJSON(w, GenerationValidation{Status: "passed", Reference: &ref, Digest: "d1", Plain: true, Schema: true, Quality: true})
			case "GET /api/generation":
				writeJSON(w, GenerationDirectory{
					Profiles:    map[string][]GenerationRow{"p1": {row}},
					Validations: map[string]GenerationValidation{"op": {Status: "passed", Digest: "d1", Plain: true, Schema: true, Quality: true}},
				})
			default:
				http.NotFound(w, r)
			}
		})
		a.integrations.ValidationOperation = ""
		a.integrations.Validation = GenerationValidation{}
		a.integrations.editProfile("p1", row)
		a.validateGeneration()
		deadline := time.After(5 * time.Second)
		for a.integrations.Validation.Status != "passed" {
			select {
			case fn := <-updates:
				fn()
			case <-deadline:
				t.Fatalf("sync validate did not finish: %+v", a.integrations.Validation)
			}
		}
		require(t, postCount.Load() == 1 && a.integrations.Message == "" && a.integrations.Error == "", "unexpected sync validate state")
	})

	t.Run("cancelGenerationValidation cancels in-flight HTTP request", func(t *testing.T) {
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		row := GenerationRow{Revision: 1, Digest: "d1", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3", Endpoint: "http://127.0.0.1:11434"}}
		a, updates := generationPollingApp(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/generation/validate" {
				started <- struct{}{}
				<-r.Context().Done()
				canceled <- struct{}{}
				return
			}
			writeJSON(w, GenerationDirectory{})
		})
		a.integrations.ValidationOperation = ""
		a.integrations.Validation = GenerationValidation{}
		a.integrations.editProfile("p1", row)
		a.validateGeneration()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("validate request did not start")
		}
		a.cancelGenerationValidation()
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelGenerationValidation did not cancel HTTP request context")
		}
		requiref(t, a.integrations.Validation.Status == "failed" && a.integrations.Validation.ErrorCode == "validation_interrupted",
			"unexpected cancelled state: %+v", a.integrations.Validation)
		// Drain background dispatch cleanly.
		select {
		case fn := <-updates:
			fn()
		case <-time.After(time.Second):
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
