package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

type controllableProbeEngine struct {
	*fakeEngine
	probeFn func(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error)
}

func (e *controllableProbeEngine) ProbeModel(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
	if e.probeFn != nil {
		return e.probeFn(ctx, req)
	}
	return e.fakeEngine.ProbeModel(ctx, req)
}

func (e *controllableProbeEngine) configure(c *Config) {
	c.Engine, c.Models = e, e
}

func TestSyncValidateReleasesGenerationMuAndGuardsConflicts(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
		started <- struct{}{}
		select {
		case <-release:
			return engine.ProbeResult{Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true, StructuredMode: "json_schema"}, nil
		case <-ctx.Done():
			return engine.ProbeResult{}, ctx.Err()
		}
	}

	s, _, _ := testServer(t, ctrl.configure)
	manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"openai","model":"gpt-slow","endpoint":"https://provider.invalid/v1","api_key":"secret-key-p1"}`, http.StatusOK)
	manage(t, s, "PUT", "/api/generation/profiles/p2",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)

	done1 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done1 <- manage(t, s, "POST", "/api/generation/validate", `{"profile":{"id":"p1","revision":1},"operation_id":"op-sync-1"}`, http.StatusOK)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("sync ProbeModel did not start")
	}
	if !s.generationMu.TryLock() {
		t.Fatal("POST /api/generation/validate held generationMu across ProbeModel")
	}
	s.generationMu.Unlock()

	requireCode(t, manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-sync-1"}`, http.StatusConflict), "operation_id_conflict")
	requireCode(t, manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-sync-dup-profile"}`, http.StatusConflict), "validation_in_progress")

	// Different profile can validate concurrently without blocking.
	done2 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done2 <- manage(t, s, "POST", "/api/generation/validate", `{"profile":{"id":"p2","revision":1},"operation_id":"op-sync-2"}`, http.StatusOK)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("second profile ProbeModel did not start concurrently")
	}

	close(release)
	for _, ch := range []chan *httptest.ResponseRecorder{done1, done2} {
		select {
		case w := <-ch:
			body := decodeResponse[map[string]any](t, w)
			if body["status"] != "passed" || body["plain_passed"] != true || body["schema_passed"] != true || body["quality_passed"] != true {
				t.Fatalf("unexpected sync validate response: %+v", body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("sync validate did not finish")
		}
	}

	// Reusing completed operation_id still returns 409 operation_id_conflict.
	requireCode(t, manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-sync-1"}`, http.StatusConflict), "operation_id_conflict")
}

func TestSyncValidateClientCancelPreservesPriorPassed(t *testing.T) {
	var mode atomic.Value
	mode.Store("pass")
	started := make(chan struct{}, 2)
	var probeCanceled atomic.Bool

	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
		if mode.Load().(string) == "pass" {
			return engine.ProbeResult{Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true, StructuredMode: "json_schema"}, nil
		}
		started <- struct{}{}
		<-ctx.Done()
		probeCanceled.Store(true)
		return engine.ProbeResult{}, ctx.Err()
	}

	s, store, _ := testServer(t, ctrl.configure)
	manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"openai","model":"gpt-4o","endpoint":"https://provider.invalid/v1","api_key":"secret-key"}`, http.StatusOK)

	// 1. First validation passes.
	first := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-pass-1"}`, http.StatusOK))
	if first["status"] != "passed" {
		t.Fatalf("first validate = %+v", first)
	}

	// 2. Second validation cancelled via HTTP request context -> records validation_interrupted, preserves prior passed.
	mode.Store("hang")
	reqCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/generation/validate",
		strings.NewReader(`{"profile":{"id":"p1","revision":1},"operation_id":"op-cancel-2"}`))
	req.Header.Set("Authorization", "Bearer "+testManagement)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		done <- w
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("second probe did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled validate handler did not exit")
	}
	if !probeCanceled.Load() {
		t.Fatal("probe did not observe request context cancellation")
	}
	rec, err := store.GetGenerationValidation(context.Background(), "op-cancel-2")
	must(t, err)
	if rec.Status != "failed" || rec.ErrorCode != "validation_interrupted" {
		t.Fatalf("cancelled validation record = %+v", rec)
	}
	// Prior passed validation is still valid for activation!
	manage(t, s, "POST", "/api/generation/activate", `{"profile":{"id":"p1","revision":1},"operation_id":"op-act-after-cancel"}`, http.StatusOK)
}

func TestServerShutdownCancelsInFlightValidationsAndPersistsOwnerInterrupted(t *testing.T) {
	started := make(chan struct{}, 1)
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return engine.ProbeResult{}, ctx.Err()
	}

	s, store, _ := testServer(t, ctrl.configure)
	manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)

	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/api/generation/validate",
			strings.NewReader(`{"profile":{"id":"p1","revision":1},"operation_id":"op-shutdown-1"}`))
		req.Header.Set("Authorization", "Bearer "+testManagement)
		req.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start before shutdown")
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, s.Shutdown(shutCtx))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("validate handler did not return on shutdown")
	}
	rec, err := store.GetGenerationValidation(context.Background(), "op-shutdown-1")
	must(t, err)
	if rec.Status != "result_unknown" || rec.ErrorCode != "validation_owner_interrupted" {
		t.Fatalf("shutdown validation record = %+v", rec)
	}
}

func TestSyncValidateSecretRedactionAndInvalidOpID(t *testing.T) {
	const secret = "sk-super-secret-token-99999"
	s, _, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/generation/profiles/p1",
		fmt.Sprintf(`{"mode":"provider","provider":"openai","model":"gpt-4o","endpoint":"https://provider.invalid/v1","api_key":%q}`, secret),
		http.StatusOK)

	// Operation ID containing secret is rejected.
	manage(t, s, "POST", "/api/generation/validate",
		fmt.Sprintf(`{"profile":{"id":"p1","revision":1},"operation_id":%q}`, "op-"+secret), http.StatusBadRequest)

	w := manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-clean-id"}`, http.StatusOK)
	if strings.Contains(w.Body.String(), secret) {
		t.Fatalf("POST /api/generation/validate leaked secret: %s", w.Body.String())
	}
	dir := manage(t, s, "GET", "/api/generation", "", http.StatusOK)
	if strings.Contains(dir.Body.String(), secret) {
		t.Fatalf("GET /api/generation leaked secret: %s", dir.Body.String())
	}
}

func TestSyncActivateAppliesAtomicallyAndEngineFailurePreservesActive(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"openai","model":"gpt-4o","endpoint":"https://provider.invalid/v1","api_key":"secret-k"}`, http.StatusOK)

	// Unvalidated provider profile cannot be activated.
	manage(t, s, "POST", "/api/generation/activate", `{"profile":{"id":"p1","revision":1}}`, http.StatusConflict)

	// Validate -> activate succeeds and commits active profile.
	manage(t, s, "POST", "/api/generation/validate", `{"profile":{"id":"p1","revision":1},"operation_id":"op-v1"}`, http.StatusOK)
	res := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/activate",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-a1"}`, http.StatusOK))
	if res["active_committed"] != true || res["profile_id"] != "p1" {
		t.Fatalf("activate response = %+v", res)
	}
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "p1" || state.ActiveRevision != 1 {
		t.Fatalf("active state = %+v", state)
	}

	// Engine ApplyModel failure preserves previous active profile in SQLite.
	manage(t, s, "PUT", "/api/generation/profiles/p2",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)
	manage(t, s, "POST", "/api/generation/validate", `{"profile":{"id":"p2","revision":1},"operation_id":"op-v2"}`, http.StatusOK)
	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{StatusCode: 409, Code: "generation_stop_unconfirmed", Err: engine.ErrConflict}
	fake.mu.Unlock()
	requireCode(t, manage(t, s, "POST", "/api/generation/activate",
		`{"profile":{"id":"p2","revision":1},"operation_id":"op-a2"}`, http.StatusConflict), "generation_stop_unconfirmed")
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "p1" || state.ActiveRevision != 1 {
		t.Fatalf("failed activate mutated active state: %+v", state)
	}
}

func TestStartupApplyFailurePausesExtractionUntilRecovered(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	grantTestProject(t, s, domain.AccessMaintain)

	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{Code: "unavailable", Message: "engine down", Err: engine.ErrUnavailable}
	fake.mu.Unlock()

	if err := s.ApplyActiveGeneration(ctx); err == nil {
		t.Fatal("expected ApplyActiveGeneration to fail when engine is unavailable")
	}
	s.RecordStartupGenerationFailure(ctx, errors.New("startup_model_apply_failed"))

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-start","message_id":"m-start","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)

	processExpectedInboxWork(t, s)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("worker advanced extraction with an unverified startup model")
	}
	if len(fake.extract) != 0 {
		t.Fatalf("Extract was called while startup model was unverified: %+v", fake.extract)
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Work == nil || summary.Work.CapturePending != 0 || summary.Work.ExtractionPending != 1 || summary.Failed != 0 || summary.Succeeded != 1 {
		t.Fatalf("expected saved capture with pending extraction, got %+v (work: %+v)", summary, summary.Work)
	}

	fake.mu.Lock()
	fake.applyErr = nil
	fake.mu.Unlock()
	must(t, s.ApplyActiveGeneration(ctx))
	if len(fake.apply) != 2 || fake.apply[0].OperationID == fake.apply[1].OperationID || !strings.HasPrefix(fake.apply[1].OperationID, "startup-") {
		t.Fatalf("expected distinct startup-* operation_ids, got %+v", fake.apply)
	}

	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 {
		t.Fatalf("expected extraction to resume after startup recovery: worked=%v extracts=%d", worked, len(fake.extract))
	}
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.StartupError != "" {
		t.Fatalf("expected startup_error cleared, got %q", state.StartupError)
	}
}

func TestComputeApplyModelDigestMatchesPythonCanonicalJSON(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]any
		want string
	}{
		{
			name: "temperature_zero",
			cfg:  map[string]any{"mode": "provider", "model": "gpt-5", "temperature": float64(0)},
			want: "4ebf44294c900d15db7e96aedde85cdc35e96a344df3a2ecff81fda0647fd1d8",
		},
		{
			name: "temperature_one",
			cfg:  map[string]any{"mode": "provider", "model": "gpt-5", "temperature": float64(1.0)},
			want: "711e8cfbbe45a3acb5726dc1a2c7aa6791ae350c6e6ef0f606581fc621a36fee",
		},
		{
			name: "temperature_scientific_1e-05",
			cfg:  map[string]any{"mode": "provider", "model": "gpt-5", "temperature": 0.00001},
			want: "0e02969038a271711bd47ccde68adda64de7cf1f67afc9ed26bcd1e9058b8a86",
		},
		{
			name: "temperature_decimal_0.0001",
			cfg:  map[string]any{"mode": "provider", "model": "gpt-5", "temperature": 0.0001},
			want: "474d62f3d15883ca3509bd6bd901075acaed2d925fa36a1284559d1b3aa3232b",
		},
		{
			name: "unicode_line_separators_and_ollama_evidence",
			cfg: map[string]any{
				"mode":  "provider",
				"model": "m\u2028\u2029x",
				"ollama_schema_evidence": map[string]string{
					"status":   "verified",
					"contract": "ollama-native-nonce-v1",
				},
			},
			want: "fe5c73a360fdff7ac6c92fedac2f6db693d1f4dd18f32ddb655018f4c319d565",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := computeApplyModelDigest(tc.cfg)
			must(t, err)
			if got != tc.want {
				t.Fatalf("computeApplyModelDigest(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestOllamaRevalidationFailureDoesNotMutateActiveDigest(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()

	ollama, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "ollama-local",
		Mode:      "provider",
		Provider:  "ollama",
		Model:     "qwen3:8b",
		Endpoint:  "http://localhost:11434",
	})
	must(t, err)
	must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{
		OperationID:        "val-pass-1",
		ProfileID:          ollama.ProfileID,
		ProfileRevision:    ollama.Revision,
		Digest:             ollama.Digest,
		RegisteredRevision: 1,
		Status:             "passed",
		PlainPassed:        true,
		SchemaPassed:       true,
		QualityPassed:      true,
		PayloadJSON:        `{"ollama_schema_evidence":{"contract":"ollama-native-nonce-v1","status":"verified","model":"ollama_chat/qwen3:8b","endpoint_sha256":"abc"}}`,
	}))

	manage(t, s, "POST", "/api/generation/activate",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-ollama-activate"}`, ollama.ProfileID, ollama.Revision),
		http.StatusOK)

	digestBefore, err := s.expectedActiveModelDigest(ctx)
	must(t, err)

	must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{
		OperationID:        "val-timeout-2",
		ProfileID:          ollama.ProfileID,
		ProfileRevision:    ollama.Revision,
		Digest:             ollama.Digest,
		RegisteredRevision: 2,
		Status:             "result_unknown",
		ErrorCode:          "validation_timeout",
		PayloadJSON:        `{}`,
	}))

	digestAfter, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if digestAfter != digestBefore {
		t.Fatalf("failed revalidation mutated active digest: before=%q after=%q", digestBefore, digestAfter)
	}
	s.freezeActiveDigest("", 0, "")
	digestAfterRestart, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if digestAfterRestart != digestBefore {
		t.Fatalf("failed revalidation mutated applyConfig digest: before=%q afterRestart=%q", digestBefore, digestAfterRestart)
	}
}

func TestFollowAgentDefaultsDoesNotBlockExtraction(t *testing.T) {
	home := t.TempDir()
	traeDir := filepath.Join(home, ".trae")
	must(t, os.MkdirAll(filepath.Join(traeDir, "cli"), 0o700))
	must(t, os.WriteFile(filepath.Join(traeDir, "cli", "auth.json"), []byte(`{"token":"fake"}`), 0o600))
	must(t, os.WriteFile(filepath.Join(traeDir, "traecli.toml"), []byte("model = \"GPT-6.1-Sol\"\nmodel_provider = \"trae\"\n"), 0o600))
	exe := filepath.Join(home, "bin", "traecli")
	must(t, os.MkdirAll(filepath.Dir(exe), 0o700))
	must(t, os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	s, store, fake := testServer(t, func(c *Config) {
		c.DiscoveryOptions = agents.DiscoveryOptions{
			Home:    home,
			AppDirs: []string{},
			Kinds:   []string{agents.HostTraeX},
			LookPath: func(name string) (string, error) {
				if name == "traecli" {
					return exe, nil
				}
				return "", os.ErrNotExist
			},
		}
	})
	ctx := context.Background()
	grantTestProject(t, s, domain.AccessMaintain)

	p, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID:  "agent-traex",
		Mode:       "agent_bridge",
		BridgeKind: agents.HostTraeX,
		Model:      "GPT-6.1-Sol",
	})
	must(t, err)
	must(t, store.SetActiveGeneration(ctx, p.ProfileID, p.Revision))

	digestBefore, err := s.expectedActiveModelDigest(ctx)
	must(t, err)

	must(t, os.WriteFile(filepath.Join(traeDir, "traecli.toml"), []byte("model = \"GPT-6.2-Astra\"\nmodel_provider = \"trae\"\n"), 0o600))

	digestAfter, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if digestAfter != digestBefore {
		t.Fatalf("expected Store route digest stable under FollowAgentDefaults: before=%q after=%q", digestBefore, digestAfter)
	}

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-follow","message_id":"m-follow","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 {
		t.Fatalf("FollowAgentDefaults live CLI change blocked extraction: worked=%v extracts=%+v", worked, fake.extract)
	}
}

func TestGenerationModelStatusOutputLanguage(t *testing.T) {
	const secret, bridgeToken = "abc123", "def456"
	bridgeTokenFile := filepath.Join(t.TempDir(), "bridge-token")
	must(t, os.WriteFile(bridgeTokenFile, []byte(bridgeToken), 0o600))
	s, _, fake := testServer(t, func(c *Config) {
		c.BridgeEndpoint = "http://127.0.0.1:12345"
		c.BridgeTokenFile = bridgeTokenFile
	})
	profile := fmt.Sprintf(`{"mode":"provider","provider":"openai","model":"model","endpoint":"https://provider.invalid/v1","api_key":%q}`, secret)
	manage(t, s, "PUT", "/api/generation/profiles/p1", profile, 200)
	for _, tc := range []struct{ name, language, want string }{
		{"valid tag", "zh-CN", "zh-CN"},
		{"invalid tag", "zh_CN", ""},
		{"tag containing a credential", "zh-CN-" + secret, ""},
		{"tag containing the bridge token", "zh-CN-" + bridgeToken, ""},
		{"credential-shaped tag", "sk-abcdef12-xyz", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.outputLanguage = tc.language
			res := manage(t, s, "GET", "/api/generation", "", http.StatusOK)
			got := decodeResponse[struct {
				ModelStatus engine.ModelStatusResult `json:"model_status"`
			}](t, res).ModelStatus
			body := res.Body.String()
			if !got.OK || got.OutputLanguage != tc.want || strings.Contains(body, secret) || strings.Contains(body, bridgeToken) {
				t.Fatalf("unexpected model status for %s", tc.name)
			}
		})
	}
}

func TestInProcessValidationPreservesCustomSelectionAndCleanupFailure(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	must(t, os.Mkdir(codexHome, 0o700))
	must(t, os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte("{}"), 0o600))
	must(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model = \"model-a\"\n"), 0o600))
	exe := filepath.Join(home, "codex")
	must(t, os.WriteFile(exe, []byte(`#!/bin/sh
read -r init
echo '{"id":1,"result":{}}'
read -r initialized
read -r request
echo '{"id":2,"result":{"data":[{"model":"model-b","supportedReasoningEfforts":[{"reasoningEffort":"high"}]}]}}'
`), 0o700))

	received := make(chan engine.ProbeRequest, 1)
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine(), probeFn: func(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		received <- req
		if err := ctx.Err(); err != nil {
			return engine.ProbeResult{}, err
		}
		return engine.ProbeResult{Status: "failed", ErrorCode: "probe_plain_failed"},
			fmt.Errorf("probe execution: %w", &bridge.BridgeError{Code: "codex_process_cleanup_unknown", Status: http.StatusServiceUnavailable})
	}}
	s, store, _ := testServer(t, func(c *Config) {
		c.Models = ctrl
		c.InProcessBridge = true
		c.DiscoveryOptions = agents.DiscoveryOptions{Home: home, AppDirs: []string{},
			Environ: func(string) string { return "" },
			LookPath: func(name string) (string, error) {
				if name == "codex" {
					return exe, nil
				}
				return "", os.ErrNotExist
			},
		}
	})
	manage(t, s, "PUT", "/api/generation/profiles/custom-inprocess",
		`{"mode":"agent_bridge","bridge_kind":"codex","agent_model_mode":"custom","model":"model-b","reasoning_effort":"high","max_concurrent_requests":3}`, http.StatusOK)
	profile, err := store.GetGenerationProfile(t.Context(), "custom-inprocess", 1)
	must(t, err)
	const op = "op-inprocess-cleanup-unknown"
	result := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/generation/validate",
		fmt.Sprintf(`{"profile":{"id":"custom-inprocess","revision":1},"operation_id":%q}`, op), http.StatusOK))
	select {
	case req := <-received:
		if req.AgentModelMode != "custom" || req.BridgeProvider != profile.BridgeProvider ||
			req.ReasoningEffort != "high" || req.SelectionDigest != profile.Digest ||
			req.BackendKind != agents.HostCodex || req.Environment["LLM_MODEL"] != "openai/model-b" ||
			req.MaxConcurrentRequests != 3 {
			t.Fatalf("probe selection = %+v", req)
		}
	default:
		t.Fatalf("probe was not called: %+v", result)
	}
	if result["status"] != "result_unknown" || result["error_code"] != "validation_cleanup_unconfirmed" {
		t.Fatalf("validation = %+v", result)
	}
	record, err := store.GetGenerationValidation(t.Context(), op)
	must(t, err)
	if record.Status != "result_unknown" || record.ErrorCode != "validation_cleanup_unconfirmed" {
		t.Fatalf("persisted validation = %+v", record)
	}
}

func TestAgentCompletionProfileAntigravityCustom(t *testing.T) {
	home := t.TempDir()
	agyConfig := filepath.Join(home, ".gemini", "config")
	must(t, os.MkdirAll(agyConfig, 0o700))
	exe := filepath.Join(home, "agy")
	must(t, os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	discovery := agents.DiscoveryOptions{
		Home:    home,
		AppDirs: []string{},
		LookPath: func(name string) (string, error) {
			if name == "agy" {
				return exe, nil
			}
			return "", os.ErrNotExist
		},
	}
	p := domain.GenerationProfile{
		Mode:            "agent_bridge",
		BridgeKind:      agents.HostAntigravity,
		Model:           "gemini-4-neon",
		AgentModelMode:  "custom",
		ReasoningEffort: "low",
		Digest:          "digest-agy-custom",
	}
	active := AgentCompletionProfile(p, discovery, true)
	if active.FollowAgentDefaults || active.Defaults == nil ||
		active.Defaults.Model != "gemini-4-neon" || active.Defaults.Provider != "google" ||
		active.Defaults.Source != agents.ExplicitModelSource || active.Defaults.ReasoningEffort != "low" {
		t.Fatalf("AgentCompletionProfile custom antigravity = %+v (defaults=%+v)", active, active.Defaults)
	}
}

func TestValidateProfileSyncPersistsSafeFailureDiagnostics(t *testing.T) {
	ctrl := &controllableProbeEngine{
		fakeEngine: newFakeEngine(),
		probeFn: func(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
			return engine.ProbeResult{
				Status:    "failed",
				ErrorCode: "traex_tools_not_isolated",
				Details: map[string]any{
					"failed_phase":      "plain",
					"bridge_error_code": "traex_tools_not_isolated",
					"http_status":       409,
				},
			}, nil
		},
	}
	s, store, _ := testServer(t, ctrl.configure)
	manage(t, s, "PUT", "/api/generation/profiles/p-diag",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)

	rec := manage(t, s, "POST", "/api/generation/validate",
		`{"profile":{"id":"p-diag","revision":1},"operation_id":"op-diag-1"}`, http.StatusOK)
	var resp validationView
	must(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	if resp.Status != "failed" || resp.ErrorCode != "traex_tools_not_isolated" ||
		resp.FailedPhase != "plain" || resp.BridgeErrorCode != "traex_tools_not_isolated" || resp.HTTPStatus != 409 {
		t.Fatalf("unexpected validation diagnostic response: %+v", resp)
	}
	stored, err := store.GetGenerationValidation(t.Context(), "op-diag-1")
	must(t, err)
	reloaded := validationViewFromRecord(stored, nil)
	if reloaded.FailedPhase != "plain" || reloaded.BridgeErrorCode != "traex_tools_not_isolated" || reloaded.HTTPStatus != 409 {
		t.Fatalf("persisted validation lost diagnostics: %+v", reloaded)
	}
}
