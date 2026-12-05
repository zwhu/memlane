package setupcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway"
)

type generationTestEngine struct {
	engine.MemoryEngine
	failValidation bool
}

func (generationTestEngine) ModelStatus(context.Context) (engine.ModelStatusResult, error) {
	return engine.ModelStatusResult{OK: true}, nil
}

func (m generationTestEngine) ProbeModel(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	if m.failValidation {
		return engine.ProbeResult{Status: "failed"}, nil
	}
	return engine.ProbeResult{Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true}, nil
}

func (generationTestEngine) ApplyModel(_ context.Context, req engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	return engine.ApplyModelResult{OK: true, Applied: true, OperationID: req.OperationID}, nil
}

func TestGenerationProductionGateway(t *testing.T) {
	for _, test := range []struct {
		name                  string
		setup, failValidation bool
		want                  int
	}{
		{"first setup selects next before bootstrap activation", true, false, ExitNeedsReview},
		{"running service handoff", false, false, ExitOK},
		{"failed validation preserves running generation", false, true, ExitActionRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			f.doc.First.Setup = test.setup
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
			models := generationTestEngine{failValidation: test.failValidation}
			daemon, err := gateway.NewServer(gateway.Config{Store: store, Engine: models, Models: models, ManagementToken: testToken})
			requireNoError(t, err)
			f.transport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				daemon.Handler().ServeHTTP(w, req)
				return w.Result(), nil
			})
			result := f.command(test.want, "generation", "--apply", "--saved-profile", candidate.ProfileID)
			state, err := store.GetGenerationConfiguration(t.Context())
			requireNoError(t, err)
			if test.failValidation {
				failIf(t, !hasBlocker(result, "generation_validation_failed") || state.ActiveProfileID != old.ProfileID || state.NextProfileID != "", "failed validation changed generation: %+v", state)
			} else if test.setup {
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
