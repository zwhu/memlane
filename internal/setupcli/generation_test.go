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

func TestGenerationValidationAndHandoff(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		succeed bool
		digest  string
	}{
		{"redacted list and failed validation", false, testSHA},
		{"lost validation receipt and idempotent handoff", true, strings.Repeat("b", 64)},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newFixture(t)
			if scenario.succeed {
				f.leaveFirstSetup()
			}
			old := controlplane.GenerationRef{ID: "previous", Revision: 1}
			candidate := controlplane.GenerationRef{ID: "candidate", Revision: 3}
			profile := generationProvider()
			directory := generationDirectory(candidate, scenario.digest, profile)
			directory.Active = &old
			if !scenario.succeed {
				directory.AgentBridges = map[string]controlplane.GenerationProfile{
					"pi": {Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-v4-flash", Endpoint: "https://example.test/?token=private-value"},
				}
				profile.Endpoint, profile.CredentialVersion = "http://127.0.0.1:11434/private-value", "private-value"
				directory.Profiles[candidate.ID][0].Profile = profile
			}
			loseValidationRead := scenario.succeed
			f.mockGeneration(&directory, func(route string, body generationTestRequest) (*http.Response, error) {
				switch {
				case route == "POST /v1/generation/validations":
					status := "failed"
					if scenario.succeed {
						failIf(t, body.Profile != candidate || body.Revision != 9, "validation was not bound to the requested revision: %+v", body)
						directory.Revision++
						status = "passed"
					}
					directory.Validations[body.OperationID] = controlplane.GenerationValidation{
						Status: status, Reference: &candidate, Digest: scenario.digest, RegisteredRevision: directory.Revision,
						Plain: scenario.succeed, Schema: scenario.succeed, Quality: scenario.succeed,
					}
					return validationAccepted(body.OperationID)
				case strings.HasPrefix(route, "GET /v1/generation/validations/"):
					if loseValidationRead {
						loseValidationRead = false
						return nil, errors.New("synthetic receipt response loss")
					}
					return response(200, directory.Validations[strings.TrimPrefix(route, "GET /v1/generation/validations/")])
				case route == "POST /v1/generation/handoffs" && scenario.succeed:
					failIf(t, body.Profile != candidate || body.Revision != directory.Revision || *directory.Active != old || len(directory.Validations) != 1, "handoff lost validation, original active revision, or CAS: %+v", body)
					directory.Active = &candidate
					directory.Revision++
					return response(200, map[string]any{"handoff": map[string]any{"operation_id": body.OperationID, "reference": candidate, "status": "applied"}})
				}
				return nil, nil
			})
			if !scenario.succeed {
				out := f.rawCommand(ExitOK, []string{"generation", "--json"})
				assertText(t, out.raw, []string{"candidate", "llama3", "pi", "deepseek-v4-flash", "本机算力"}, []string{"private-value"})
				failIf(t, f.writes != 0, "listing attempted %d mutations", f.writes)
				out = f.rawCommand(ExitActionRequired, generationApplyArgs(candidate.ID))
				failIf(t, out.Generation.Active == nil || out.Generation.Active.ID != old.ID || *directory.Active != old || f.writes != 1, "failed validation changed active configuration: %s", out.raw)
				return
			}
			lost := f.generationApply(ExitNeedsReview, candidate.ID)
			failIf(t, lost.Generation.Active == nil || lost.Generation.Active.ID != old.ID || f.writes != 1, "losing a validation receipt changed the active model or submitted a handoff: %+v", lost.Generation.Active)
			for range 2 {
				out := f.generationApply(ExitOK, candidate.ID)
				failIf(t, out.Generation.Active == nil || out.Generation.Active.ID != candidate.ID ||
					out.Generation.Active.Revision != candidate.Revision || f.writes != 2, "activation result %+v with %d writes", out.Generation.Active, f.writes)
			}
		})
	}
}

type generationTestRequest struct {
	OperationID string                     `json:"operation_id"`
	Revision    int64                      `json:"expected_revision"`
	Profile     controlplane.GenerationRef `json:"profile"`
}

func generationProvider() controlplane.GenerationProfile {
	return controlplane.GenerationProfile{Mode: "provider", Provider: "ollama", Model: "llama3"}
}

func generationDirectory(ref controlplane.GenerationRef, digest string, profile controlplane.GenerationProfile) controlplane.GenerationDirectory {
	return controlplane.GenerationDirectory{
		Revision: 9, Validations: map[string]controlplane.GenerationValidation{},
		Profiles: map[string][]controlplane.GenerationRow{ref.ID: {{Revision: ref.Revision, Digest: digest, Profile: profile}}},
	}
}

func generationApplyArgs(id string) []string {
	return []string{"generation", "--saved-profile", id, "--apply", "--json"}
}

func (f *fixture) generationApply(want int, id string) envelope {
	f.t.Helper()
	return f.command(want, generationApplyArgs(id)...)
}

func (f *fixture) mockGeneration(dir *controlplane.GenerationDirectory, handle func(string, generationTestRequest) (*http.Response, error)) {
	f.transport(func(req *http.Request) (*http.Response, error) {
		route := req.Method + " " + req.URL.Path
		if route == "GET /v1/generation/snapshot" {
			return productionGenerationResponse(*dir)
		}
		var body generationTestRequest
		if req.Body != nil {
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			f.writes++
		}
		if handle != nil {
			if res, err := handle(route, body); res != nil || err != nil {
				return res, err
			}
		}
		f.t.Errorf("unexpected request: %s", route)
		return response(500, nil)
	})
}

func validationAccepted(op string) (*http.Response, error) {
	return response(http.StatusAccepted, map[string]any{"result": map[string]string{"operation_id": op}})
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
	f.recordOperation(controlplane.UIOperation{
		Operation: operation, Kind: "save", Profile: ref.ID,
	})
	f.mockGeneration(&directory, func(route string, body generationTestRequest) (*http.Response, error) {
		switch route {
		case "GET /v1/generation/operations/" + operation:
			return response(http.StatusOK, map[string]any{"recorded": true, "result": map[string]any{
				"id": ref.ID, "revision": ref.Revision, "digest": digest,
			}})
		default:
			return nil, nil
		}
	})
	f.command(ExitOK, "generation", "--bridge", "pi", "--apply", "--json")
	ops, err := controlplane.LoadUIOperations(f.ops)
	failIf(t, err != nil || len(ops) != 0 || f.writes != 0, "known committed save must reconcile without writes (ops=%v, err=%v, writes=%d)", ops, err, f.writes)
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
	type flatProfile struct {
		controlplane.GenerationProfile
		ID       string `json:"profile_id"`
		Revision int64  `json:"revision"`
		Digest   string `json:"digest"`
	}
	profiles := []flatProfile{}
	for id, rows := range directory.Profiles {
		for _, row := range rows {
			profiles = append(profiles, flatProfile{row.Profile, id, row.Revision, row.Digest})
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
			requireNoError(t, err)
			t.Cleanup(func() { store.Close() })
			old, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
				ProfileID: "previous", Mode: "agent_bridge", BridgeKind: "codex", Model: "previous-model",
			})
			requireNoError(t, err)
			requireNoError(t, store.SetActiveGeneration(t.Context(), old.ProfileID, old.Revision))
			candidate, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{
				ProfileID: "candidate", Mode: "provider", Provider: "ollama", Model: "llama3", Endpoint: "http://127.0.0.1:11434",
			})
			requireNoError(t, err)
			const priorNext = "ui-cli-next-unsent"
			if setup {
				if _, err := store.RecordGenerationValidationAutoRevision(t.Context(), domain.GenerationValidation{
					OperationID: "prior-validation", ProfileID: candidate.ProfileID, ProfileRevision: candidate.Revision,
					Digest: candidate.Digest, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
				}, false); err != nil {
					t.Fatal(err)
				}
				f.recordOperation(controlplane.UIOperation{
					Operation: priorNext, Kind: "next", Profile: candidate.ProfileID, Revision: int64(candidate.Revision),
				})
			}
			models := generationTestEngine{}
			daemon, err := gateway.NewServer(gateway.Config{Store: store, Engine: models, Models: models, ManagementToken: testToken})
			requireNoError(t, err)
			f.transport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				daemon.Handler().ServeHTTP(w, req)
				return w.Result(), nil
			})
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
			result := f.generationApply(want, candidate.ProfileID)
			state, err := store.GetGenerationConfiguration(t.Context())
			requireNoError(t, err)
			if setup {
				if _, err := store.GetGenerationOperation(t.Context(), priorNext); err != nil {
					t.Fatalf("the gateway did not record the same Next operation: %v", err)
				}
				failIf(t, len(result.Blockers) != 1 || result.Blockers[0].Code != "generation_runtime_unavailable" ||
					state.NextProfileID != candidate.ProfileID || state.NextRevision != candidate.Revision ||
					state.ActiveProfileID != old.ProfileID || state.ActiveRevision != old.Revision, "first activation did not preserve the active model while recording next: result=%+v state=%+v", result.Generation, state)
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
	directory := generationDirectory(ref, digest, generationProvider())
	f.recordOperation(controlplane.UIOperation{
		Operation: op, Kind: "validations", Profile: ref.ID, Revision: ref.Revision,
	})
	f.mockGeneration(&directory, func(route string, body generationTestRequest) (*http.Response, error) {
		switch route {
		case "GET /v1/generation/validations/" + op:
			if validation, exists := directory.Validations[op]; exists {
				return response(http.StatusOK, validation)
			}
			return response(http.StatusNotFound, map[string]string{"code": "generation_validation_not_found"})
		case "POST /v1/generation/validations":
			failIf(t, body.OperationID != op || body.Profile != ref || body.Revision != directory.Revision, "resend did not reuse its approved operation and reference: %+v", body)
			directory.Validations[op] = controlplane.GenerationValidation{
				Status: "failed", Reference: &ref, Digest: digest, RegisteredRevision: directory.Revision,
			}
			return validationAccepted(op)
		default:
			t.Fatalf("unexpected request: %s", route)
			return nil, nil
		}
	})
	f.generationApply(ExitActionRequired, ref.ID)
	failIf(t, f.writes != 1 || directory.Active != nil, "resend did not submit exactly one validation or changed the active profile")
}

func TestGenerationResumesFirstActivationDespiteCommittedActiveReference(t *testing.T) {
	f := newFixture(t)
	f.leaveFirstSetup()
	ref := controlplane.GenerationRef{ID: "candidate", Revision: 1}
	digest := strings.Repeat("a", 64)
	writeJSON(t, filepath.Join(f.store, "first-install-activation.json"), bootstrap.FirstActivationRequest{
		Schema: 1, StoreID: f.doc.First.StoreID, Operation: "first-approved",
		Reference: bootstrap.FirstGenerationReference(ref), Digest: digest, Revision: 8, Status: "starting",
	})
	directory := generationDirectory(ref, digest, generationProvider())
	directory.Active = &ref
	f.mockGeneration(&directory, nil)
	got := f.generationApply(ExitNeedsReview, ref.ID)
	failIf(t, f.writes != 0 || len(got.Blockers) != 1 || got.Blockers[0].Code != "generation_runtime_unavailable", "pending first activation did not reach bound runtime recovery: %+v", got.Blockers)
}
