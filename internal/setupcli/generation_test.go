package setupcli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/internal/bootstrap"

	"github.com/zwhu/memlane/internal/controlplane"
)

func TestGenerationListsSanitizedModelsAndLeavesActiveUnchangedOnValidationFailure(t *testing.T) {
	f := newFixture(t)
	old := controlplane.GenerationRef{ID: "previous", Revision: 1}
	candidate := controlplane.GenerationRef{ID: "candidate", Revision: 3}
	digest := strings.Repeat("a", 64)
	directory := controlplane.GenerationDirectory{
		Active: &old, Revision: 9,
		AgentBridges: map[string]controlplane.GenerationProfile{
			"pi": {Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-v4-flash", Endpoint: "https://example.test/?token=private-value"},
		},
		Profiles: map[string][]controlplane.GenerationRow{
			candidate.ID: {{Revision: candidate.Revision, Digest: digest, Profile: controlplane.GenerationProfile{Mode: "provider", Provider: "ollama", Model: "llama3", Endpoint: "http://127.0.0.1:11434/private-value", CredentialVersion: "private-value"}}},
		},
		Validations: map[string]controlplane.GenerationValidation{},
	}
	generationTestTransport(f, func(r *http.Request, body generationTestRequest) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation/snapshot":
			return productionGenerationResponse(directory)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/validations":
			directory.Validations[body.OperationID] = controlplane.GenerationValidation{
				Status: "failed", Reference: &candidate, Digest: digest, RegisteredRevision: directory.Revision,
			}
			return response(http.StatusAccepted, map[string]any{"result": map[string]string{"operation_id": body.OperationID}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/validations/"):
			return response(http.StatusOK, directory.Validations[strings.TrimPrefix(r.URL.Path, "/v1/generation/validations/")])
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return response(http.StatusInternalServerError, nil)
		}
	})
	out := f.rawCommand(ExitOK, []string{"generation", "--json"})
	for _, want := range []string{"candidate", "llama3", "pi", "deepseek-v4-flash", "本机算力"} {
		if !strings.Contains(out.raw, want) {
			t.Errorf("missing list field %q", want)
		}
	}
	if strings.Contains(out.raw, "private-value") || f.writes != 0 {
		t.Fatalf("list exposed private input or attempted a mutation: %s", out.raw)
	}
	out = f.rawCommand(ExitActionRequired, []string{"generation", "--saved-profile", candidate.ID, "--apply", "--json"})
	if out.Generation.Active == nil || out.Generation.Active.ID != old.ID || *directory.Active != old || f.writes != 1 {
		t.Fatalf("failed model validation changed active configuration: %s", out.raw)
	}
}

type generationTestRequest struct {
	OperationID string                     `json:"operation_id"`
	Revision    int64                      `json:"expected_revision"`
	Profile     controlplane.GenerationRef `json:"profile"`
}

func generationTestTransport(f *fixture, fn func(*http.Request, generationTestRequest) (*http.Response, error)) {
	f.r.ControlClientFn = func(config controlplane.Config) *controlplane.Client {
		return &controlplane.Client{Config: config, HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			var body generationTestRequest
			if req.Body != nil {
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				f.writes++
			}
			return fn(req, body)
		})}}
	}
}

func TestGenerationValidatedHandoffIsReadBackAndIdempotent(t *testing.T) {
	f := newFixture(t)
	f.doc.First.Setup = false
	f.writeConfig()
	old := controlplane.GenerationRef{ID: "previous", Revision: 1}
	candidate := controlplane.GenerationRef{ID: "candidate", Revision: 3}
	digest := strings.Repeat("b", 64)
	directory := controlplane.GenerationDirectory{
		Active: &old, Revision: 9,
		Profiles: map[string][]controlplane.GenerationRow{
			candidate.ID: {{Revision: candidate.Revision, Digest: digest, Profile: controlplane.GenerationProfile{Mode: "provider", Provider: "ollama", Model: "llama3"}}},
		},
		Validations: map[string]controlplane.GenerationValidation{},
	}
	loseValidationRead := true
	generationTestTransport(f, func(r *http.Request, body generationTestRequest) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation/snapshot":
			return productionGenerationResponse(directory)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/validations":
			if body.Profile != candidate || body.Revision != 9 {
				t.Fatalf("validation was not bound to the requested revision: %+v", body)
			}
			directory.Revision++
			directory.Validations[body.OperationID] = controlplane.GenerationValidation{
				Status: "passed", Reference: &candidate, Digest: digest, RegisteredRevision: directory.Revision,
				Plain: true, Schema: true, Quality: true,
			}
			return response(http.StatusAccepted, map[string]any{"result": map[string]string{"operation_id": body.OperationID}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/validations/"):
			if loseValidationRead {
				loseValidationRead = false
				return nil, errors.New("synthetic receipt response loss")
			}
			return response(http.StatusOK, directory.Validations[strings.TrimPrefix(r.URL.Path, "/v1/generation/validations/")])
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/handoffs":
			if body.Profile != candidate || body.Revision != directory.Revision || *directory.Active != old || len(directory.Validations) != 1 {
				t.Fatalf("handoff lost validation, original active revision, or CAS: %+v", body)
			}
			directory.Active = &candidate
			directory.Revision++
			return response(http.StatusOK, map[string]any{"handoff": map[string]any{
				"operation_id": body.OperationID, "reference": candidate, "status": "applied",
			}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return response(http.StatusInternalServerError, nil)
		}
	})
	args := []string{"generation", "--saved-profile", candidate.ID, "--apply", "--json"}
	lost := f.command(ExitNeedsReview, args...)
	if lost.Generation.Active == nil || lost.Generation.Active.ID != old.ID || f.writes != 1 {
		t.Fatalf("losing a validation receipt changed the active model or submitted a handoff: %+v", lost.Generation.Active)
	}
	for range 2 {
		out := f.command(ExitOK, args...)
		if out.Generation.Active == nil || out.Generation.Active.ID != candidate.ID ||
			out.Generation.Active.Revision != candidate.Revision || f.writes != 2 {
			t.Fatalf("activation result %+v with %d writes", out.Generation.Active, f.writes)
		}
	}
}

func TestGenerationReconcilesRecordedBridgeSaveBeforeValidation(t *testing.T) {
	f := newFixture(t)
	const operation = "ui-cli-bridge-save"
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ref := controlplane.GenerationRef{ID: "agent-pi", Revision: 2}
	profile := controlplane.GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-v4-flash"}
	directory := controlplane.GenerationDirectory{
		Active: &ref, Revision: 9,
		AgentBridges: map[string]controlplane.GenerationProfile{"pi": profile},
		Profiles: map[string][]controlplane.GenerationRow{
			ref.ID: {{Revision: ref.Revision, Digest: digest, Profile: profile}},
		},
	}
	if _, err := controlplane.RecordUIOperation(f.ops, controlplane.UIOperation{
		Operation: operation, Kind: "save", Profile: ref.ID,
	}); err != nil {
		t.Fatal(err)
	}
	generationTestTransport(f, func(r *http.Request, body generationTestRequest) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/generation/snapshot":
			return productionGenerationResponse(directory)
		case "GET /v1/generation/operations/" + operation:
			return response(http.StatusOK, map[string]any{"recorded": true, "result": map[string]any{
				"id": ref.ID, "revision": ref.Revision, "digest": digest,
			}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return response(http.StatusInternalServerError, nil)
		}
	})
	f.command(ExitOK, "generation", "--bridge", "pi", "--apply", "--json")
	ops, err := controlplane.LoadUIOperations(f.ops)
	if err != nil || len(ops) != 0 || f.writes != 0 {
		t.Fatalf("known committed save must reconcile without writes (ops=%v, err=%v, writes=%d)", ops, err, f.writes)
	}
}

// This is the flat profile list and nested state returned by gateway.generation.
func productionGenerationResponse(directory controlplane.GenerationDirectory) (*http.Response, error) {
	state := map[string]any{"revision": directory.Revision}
	if directory.Active != nil {
		state["active_profile_id"], state["active_revision"] = directory.Active.ID, directory.Active.Revision
	}
	if directory.Next != nil {
		state["next_profile_id"], state["next_revision"] = directory.Next.ID, directory.Next.Revision
	}
	profiles := []struct {
		controlplane.GenerationProfile
		ID       string `json:"profile_id"`
		Revision int64  `json:"revision"`
		Digest   string `json:"digest"`
	}{}
	for id, rows := range directory.Profiles {
		for _, row := range rows {
			profiles = append(profiles, struct {
				controlplane.GenerationProfile
				ID       string `json:"profile_id"`
				Revision int64  `json:"revision"`
				Digest   string `json:"digest"`
			}{row.Profile, id, row.Revision, row.Digest})
		}
	}
	return response(http.StatusOK, map[string]any{
		"state": state, "profiles": profiles, "agent_bridges": directory.AgentBridges, "validations": directory.Validations,
	})
}

type generationTestEngine struct{ engine.MemoryEngine }

func (generationTestEngine) ModelStatus(context.Context) (engine.ModelStatusResult, error) {
	return engine.ModelStatusResult{OK: true}, nil
}

func (generationTestEngine) ProbeModel(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true}, nil
}

func (generationTestEngine) ApplyModel(_ context.Context, req engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	return engine.ApplyModelResult{OK: true, Applied: true, OperationID: req.OperationID}, nil
}

func TestGenerationProductionGateway(t *testing.T) {
	for _, setup := range []bool{true, false} {
		name := "running service handoff"
		if setup {
			name = "first setup selects next before bootstrap activation"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.doc.First.Setup = setup
			f.writeConfig()
			store, err := domain.OpenStore(filepath.Join(t.TempDir(), "gateway.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			old, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
				ProfileID: "previous", Mode: "agent_bridge", BridgeKind: "codex", Model: "previous-model",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetActiveGeneration(t.Context(), old.ProfileID, old.Revision); err != nil {
				t.Fatal(err)
			}
			candidate, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
				ProfileID: "candidate", Mode: "provider", Provider: "ollama", Model: "llama3", Endpoint: "http://127.0.0.1:11434",
			})
			if err != nil {
				t.Fatal(err)
			}
			const priorNext = "ui-cli-next-unsent"
			if setup {
				if _, err := store.RecordGenerationValidationAutoRevision(t.Context(), domain.GenerationValidation{
					OperationID: "prior-validation", ProfileID: candidate.ProfileID, ProfileRevision: candidate.Revision,
					Digest: candidate.Digest, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
				}, false); err != nil {
					t.Fatal(err)
				}
				if _, err := controlplane.RecordUIOperation(f.ops, controlplane.UIOperation{
					Operation: priorNext, Kind: "next", Profile: candidate.ProfileID, Revision: int64(candidate.Revision),
				}); err != nil {
					t.Fatal(err)
				}
			}
			models := generationTestEngine{}
			daemon, err := gateway.NewServer(gateway.Config{Store: store, Engine: models, Models: models, ManagementToken: testToken})
			if err != nil {
				t.Fatal(err)
			}
			f.r.ControlClientFn = func(config controlplane.Config) *controlplane.Client {
				return &controlplane.Client{Config: config, HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					daemon.Handler().ServeHTTP(w, req)
					return w.Result(), nil
				})}}
			}
			f.r.SleepFn = func(context.Context, time.Duration) error {
				time.Sleep(10 * time.Millisecond)
				return nil
			}
			want := ExitOK
			if setup {
				// This harness deliberately has no real runtime binding, so it can
				// verify the ready-to-activate receipt without stopping or launching a service.
				want = ExitNeedsReview
			}
			result := f.command(want, "generation", "--saved-profile", candidate.ProfileID, "--apply", "--json")
			state, err := store.GetGenerationConfiguration(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if setup {
				if _, err := store.GetGenerationOperation(t.Context(), priorNext); err != nil {
					t.Fatalf("the gateway did not record the same Next operation: %v", err)
				}
				if len(result.Blockers) != 1 || result.Blockers[0].Code != "generation_runtime_unavailable" ||
					state.NextProfileID != candidate.ProfileID || state.NextRevision != candidate.Revision ||
					state.ActiveProfileID != old.ProfileID || state.ActiveRevision != old.Revision {
					t.Fatalf("first activation did not preserve the active model while recording next: result=%+v state=%+v", result.Generation, state)
				}
			} else if result.Generation.Active == nil || result.Generation.Active.ID != candidate.ProfileID ||
				state.ActiveProfileID != candidate.ProfileID || state.ActiveRevision != candidate.Revision {
				t.Fatalf("handoff not confirmed through real gateway: result=%+v, state=%+v", result.Generation.Active, state)
			}
		})
	}
}

func TestGenerationResendsUnregisteredValidationWithPriorOperation(t *testing.T) {
	f := newFixture(t)
	const op = "ui-cli-validation-unsent"
	ref := controlplane.GenerationRef{ID: "candidate", Revision: 1}
	digest := strings.Repeat("a", 64)
	directory := controlplane.GenerationDirectory{
		Revision: 9, Profiles: map[string][]controlplane.GenerationRow{
			ref.ID: {{Revision: ref.Revision, Digest: digest, Profile: controlplane.GenerationProfile{Mode: "provider", Provider: "ollama", Model: "llama3"}}},
		},
		Validations: map[string]controlplane.GenerationValidation{},
	}
	if _, err := controlplane.RecordUIOperation(f.ops, controlplane.UIOperation{
		Operation: op, Kind: "validations", Profile: ref.ID, Revision: ref.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	generationTestTransport(f, func(r *http.Request, body generationTestRequest) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/generation/snapshot":
			return productionGenerationResponse(directory)
		case "GET /v1/generation/validations/" + op:
			if validation, exists := directory.Validations[op]; exists {
				return response(http.StatusOK, validation)
			}
			return response(http.StatusNotFound, map[string]string{"code": "generation_validation_not_found"})
		case "POST /v1/generation/validations":
			if body.OperationID != op || body.Profile != ref || body.Revision != directory.Revision {
				t.Fatalf("resend did not reuse its approved operation and reference: %+v", body)
			}
			directory.Validations[op] = controlplane.GenerationValidation{
				Status: "failed", Reference: &ref, Digest: digest, RegisteredRevision: directory.Revision,
			}
			return response(http.StatusAccepted, map[string]any{"result": map[string]string{"operation_id": op}})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	})
	f.command(ExitActionRequired, "generation", "--saved-profile", ref.ID, "--apply", "--json")
	if f.writes != 1 || directory.Active != nil {
		t.Fatal("resend did not submit exactly one validation or changed the active profile")
	}
}

func TestGenerationResumesFirstActivationDespiteCommittedActiveReference(t *testing.T) {
	f := newFixture(t)
	f.doc.First.Setup = false
	f.writeConfig()
	ref := controlplane.GenerationRef{ID: "candidate", Revision: 1}
	digest := strings.Repeat("a", 64)
	writeJSON(t, filepath.Join(f.store, "first-install-activation.json"), bootstrap.FirstActivationRequest{
		Schema: 1, StoreID: f.doc.First.StoreID, Operation: "first-approved",
		Reference: bootstrap.FirstGenerationReference(ref), Digest: digest, Revision: 8, Status: "starting",
	})
	directory := controlplane.GenerationDirectory{
		Active: &ref, Revision: 9, Profiles: map[string][]controlplane.GenerationRow{
			ref.ID: {{Revision: ref.Revision, Digest: digest, Profile: controlplane.GenerationProfile{Mode: "provider", Provider: "ollama", Model: "llama3"}}},
		},
	}
	generationTestTransport(f, func(r *http.Request, _ generationTestRequest) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/generation/snapshot" {
			t.Fatalf("pending first activation entered ordinary model handoff: %s %s", r.Method, r.URL.Path)
		}
		return productionGenerationResponse(directory)
	})
	got := f.command(ExitNeedsReview, "generation", "--saved-profile", ref.ID, "--apply", "--json")
	if f.writes != 0 || len(got.Blockers) != 1 || got.Blockers[0].Code != "generation_runtime_unavailable" {
		t.Fatalf("pending first activation did not reach bound runtime recovery: %+v", got.Blockers)
	}
}
