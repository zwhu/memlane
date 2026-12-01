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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/profiles"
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

func pollValidationUntilTerminal(t *testing.T, s *Server, op string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res := manage(t, s, "GET", "/v1/generation/validations/"+op, "", http.StatusOK)
		body := decodeResponse[map[string]any](t, res)
		status, _ := body["status"].(string)
		if status != "running" && status != "queued" {
			return body
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("validation %s did not reach terminal state in time", op)
	return nil
}

func TestAsyncValidationDoesNotHoldGenerationMuOrWriteZombieSQLiteRows(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return engine.ProbeResult{
				Status:         "passed",
				PlainPassed:    true,
				SchemaPassed:   true,
				QualityPassed:  true,
				StructuredMode: "json_schema",
			}, nil
		case <-ctx.Done():
			return engine.ProbeResult{}, ctx.Err()
		}
	}

	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
	})

	manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"openai","model":"gpt-slow","endpoint":"https://provider.invalid/v1","api_key":"secret-key-p1"}`,
		http.StatusOK)

	// POST /v1/generation/validations returns HTTP 202 immediately without blocking on ProbeModel.
	accepted := manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-slow-1"}`, http.StatusAccepted)
	acceptedBody := decodeResponse[map[string]any](t, accepted)
	if acceptedBody["status"] != "running" || acceptedBody["operation_id"] != "op-slow-1" {
		t.Fatalf("unexpected 202 response: %+v", acceptedBody)
	}
	if startedAt, _ := acceptedBody["started_at"].(float64); startedAt <= 0 {
		t.Fatalf("missing started_at in 202 response: %+v", acceptedBody)
	}
	resultMap, _ := acceptedBody["result"].(map[string]any)
	if resultMap["operation_id"] != "op-slow-1" || resultMap["status"] != "running" {
		t.Fatalf("unexpected 202 result wrapper: %+v", acceptedBody)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("background ProbeModel did not start")
	}

	// 1. Zero queued/running rows written to SQLite (no zombie rows on crash).
	if n := countRows(t, store, "generation_validations"); n != 0 {
		t.Fatalf("generation_validations rows while running = %d, want 0", n)
	}

	// 2. GET /v1/generation/validations/{op} hits in-memory active state cleanly.
	running := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/validations/op-slow-1", "", http.StatusOK))
	if running["status"] != "running" || running["phase"] != "probe" {
		t.Fatalf("unexpected active validation view: %+v", running)
	}

	// 3. generationMu is NOT held during ProbeModel: concurrent writes and MCP TryLock succeed immediately!
	if !s.generationMu.TryLock() {
		t.Fatal("generationMu was held during slow ProbeModel (blocks MCP fast path)")
	}
	s.generationMu.Unlock()

	manage(t, s, "PUT", "/api/generation/profiles/p2",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`,
		http.StatusOK)

	// 4. Conflict guards: same operation_id -> 409 operation_id_conflict; same profile -> 409 validation_in_progress.
	requireCode(t, manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-slow-1"}`, http.StatusConflict), "operation_id_conflict")
	requireCode(t, manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-slow-dup-profile"}`, http.StatusConflict), "validation_in_progress")

	// 5. Different profile CAN validate concurrently without blocking.
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p2","revision":1},"operation_id":"op-other-profile"}`, http.StatusAccepted)

	// Release probes and observe clean terminal transition with zero 404 window.
	close(release)
	final := pollValidationUntilTerminal(t, s, "op-slow-1")
	if final["status"] != "passed" || final["plain_passed"] != true || final["schema_passed"] != true || final["quality_passed"] != true {
		t.Fatalf("unexpected terminal validation: %+v", final)
	}
	final2 := pollValidationUntilTerminal(t, s, "op-other-profile")
	if final2["status"] != "passed" {
		t.Fatalf("unexpected second profile terminal validation: %+v", final2)
	}

	// Reusing completed operation_id still returns 409 operation_id_conflict.
	requireCode(t, manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-slow-1"}`, http.StatusConflict), "operation_id_conflict")
}

func TestSyncValidateReleasesGenerationMuDuringProbe(t *testing.T) {
	started := make(chan struct{}, 1)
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

	s, _, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
	})
	manage(t, s, "PUT", "/api/generation/profiles/p-sync",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- manage(t, s, "POST", "/api/generation/validate", `{"profile_id":"p-sync","operation_id":"op-sync-1"}`, http.StatusOK)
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

	close(release)
	select {
	case w := <-done:
		body := decodeResponse[map[string]any](t, w)
		if body["status"] != "passed" || body["operation_id"] != "op-sync-1" {
			t.Fatalf("unexpected sync validate response: %+v", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sync validate did not finish")
	}
}

func TestDeleteCancelsSlowValidationWaitsForExitAndPreservesExistingPassed(t *testing.T) {
	ctx := context.Background()
	var probeExited atomic.Bool
	var mode atomic.Value
	mode.Store("pass")
	started := make(chan struct{}, 4)

	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(pCtx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
		if mode.Load().(string) == "pass" {
			return engine.ProbeResult{
				Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true, StructuredMode: "json_schema",
			}, nil
		}
		probeExited.Store(false)
		started <- struct{}{}
		<-pCtx.Done()
		// Simulate stopSubprocessGroup cleanup latency before returning.
		time.Sleep(60 * time.Millisecond)
		probeExited.Store(true)
		return engine.ProbeResult{}, pCtx.Err()
	}

	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
	})

	saved := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/p1",
		`{"mode":"provider","provider":"openai","model":"gpt-test","endpoint":"https://provider.invalid/v1","api_key":"secret-cancel-key"}`,
		http.StatusOK))
	saved2 := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/p2",
		`{"mode":"provider","provider":"ollama","model":"qwen-unval","endpoint":"http://127.0.0.1:11434"}`,
		http.StatusOK))

	// 1. Validate p1 first -> passed (registered_revision = 1).
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-p1-pass"}`, http.StatusAccepted)
	if got := pollValidationUntilTerminal(t, s, "op-p1-pass"); got["status"] != "passed" {
		t.Fatalf("initial pass failed: %+v", got)
	}
	valid, err := store.IsGenerationDigestValidated(ctx, saved.Digest)
	must(t, err)
	if !valid {
		t.Fatal("p1 should be validated")
	}

	// 2. Start slow re-validation on p1, advance generation_state.revision to make expected_revision stale,
	//    then DELETE with stale expected_revision -> must wait for probeExited, confirm local_process_exited=true,
	//    persist validation_interrupted with registered_revision=0, and NOT revoke existing passed!
	mode.Store("slow")
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p1","revision":1},"operation_id":"op-p1-cancel-1"}`, http.StatusAccepted)
	<-started

	// Advance state.revision while validation is in flight.
	must(t, store.SetActiveGeneration(ctx, saved.ProfileID, saved.Revision))

	delRes := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-p1-cancel-1",
		`{"expected_revision":0,"operation_id":"cancel-req-1"}`, http.StatusOK))
	if !probeExited.Load() {
		t.Fatal("DELETE returned before ProbeModel finished cleanup")
	}
	if delRes.Result.OperationID != "op-p1-cancel-1" || !delRes.Result.LocalProcessExited {
		t.Fatalf("unexpected DELETE receipt: %+v", delRes)
	}

	// Immediately query GET -> zero 404 gap, persisted terminal validation_interrupted at rev=0.
	gotCancel := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/validations/op-p1-cancel-1", "", http.StatusOK))
	if gotCancel["status"] != "failed" || gotCancel["error_code"] != "validation_interrupted" || gotCancel["registered_revision"] != float64(0) {
		t.Fatalf("unexpected cancelled revalidation receipt: %+v", gotCancel)
	}

	// Existing passed validation on p1 MUST remain intact (and activation still permitted).
	valid, err = store.IsGenerationDigestValidated(ctx, saved.Digest)
	must(t, err)
	if !valid {
		t.Fatal("cancelled revalidation revoked existing passed validation")
	}
	manage(t, s, "POST", "/api/generation/activate", `{"profile_id":"p1","revision":1}`, http.StatusOK)

	// Idempotent DELETE on already-terminal op returns 200 local_process_exited=true.
	idem := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-p1-cancel-1", "", http.StatusOK))
	if idem.Result.OperationID != "op-p1-cancel-1" || !idem.Result.LocalProcessExited {
		t.Fatalf("unexpected idempotent DELETE receipt: %+v", idem)
	}

	// DELETE on unknown op returns 404.
	requireCode(t, manage(t, s, "DELETE", "/v1/generation/validations/nonexistent-op", "", http.StatusNotFound), "generation_validation_not_found")

	// 3. Unvalidated p2: two consecutive cancellations get rev=1 and rev=2 (no 0==0 tie).
	for i, op := range []string{"op-p2-cancel-1", "op-p2-cancel-2"} {
		manage(t, s, "POST", "/v1/generation/validations",
			fmt.Sprintf(`{"profile":{"id":"p2","revision":1},"operation_id":%q}`, op), http.StatusAccepted)
		<-started
		manage(t, s, "DELETE", "/v1/generation/validations/"+op, "", http.StatusOK)
		rec, err := store.GetGenerationValidation(ctx, op)
		must(t, err)
		if rec.RegisteredRevision != i+1 || rec.ErrorCode != "validation_interrupted" {
			t.Fatalf("%s = %+v, want rev=%d validation_interrupted", op, rec, i+1)
		}
	}
	valid2, err := store.IsGenerationDigestValidated(ctx, saved2.Digest)
	must(t, err)
	if valid2 {
		t.Fatal("unvalidated p2 became validated after cancellations")
	}
}

func TestDeleteReapsEphemeralAgentBridgeBeforeReturning(t *testing.T) {
	endpointCh := make(chan string, 1)
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		endpointCh <- req.Environment["LLM_ENDPOINT"]
		<-ctx.Done()
		return engine.ProbeResult{}, ctx.Err()
	}

	bridgeTokenFile := filepath.Join(t.TempDir(), "bridge.token")
	must(t, os.WriteFile(bridgeTokenFile, []byte("test-bridge-token-for-ephemeral-reap"), 0o600))
	s, _, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
		c.BridgeEndpoint = "http://127.0.0.1:18174/v1"
		c.BridgeTokenFile = bridgeTokenFile
	})

	manage(t, s, "PUT", "/api/generation/profiles/agent-codex",
		`{"mode":"agent_bridge","bridge_kind":"codex","model":"gpt-5.4"}`, http.StatusOK)

	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"agent-codex","revision":1},"operation_id":"op-bridge-reap"}`, http.StatusAccepted)

	var ep string
	select {
	case ep = <-endpointCh:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge probe did not receive ephemeral endpoint")
	}
	if !strings.HasPrefix(ep, "http://127.0.0.1:") || ep == "http://127.0.0.1:18174/v1" {
		t.Fatalf("expected isolated ephemeral bridge endpoint, got %q", ep)
	}

	delRes := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-bridge-reap", "", http.StatusOK))
	if !delRes.Result.LocalProcessExited {
		t.Fatalf("expected local_process_exited=true, got %+v", delRes)
	}

	// Ephemeral completion bridge MUST already be shut down before DELETE returned.
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(strings.TrimSuffix(ep, "/v1") + "/health")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("ephemeral completion bridge at %s is still accepting connections after DELETE returned", ep)
	}
}

func TestServerShutdownCancelsInFlightValidationsAndPersistsOwnerInterrupted(t *testing.T) {
	ctx := context.Background()
	started := make(chan string, 2)
	var mu sync.Mutex
	exited := map[string]bool{}

	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(pCtx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		model := req.Environment["LLM_MODEL"]
		if strings.HasSuffix(model, "fast-pass") {
			return engine.ProbeResult{Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true, StructuredMode: "json_schema"}, nil
		}
		started <- model
		<-pCtx.Done()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		exited[model] = true
		mu.Unlock()
		return engine.ProbeResult{}, pCtx.Err()
	}

	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
	})

	p1 := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/p-unval",
		`{"mode":"provider","provider":"ollama","model":"slow-unval","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK))
	p2 := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/p-passed",
		`{"mode":"provider","provider":"ollama","model":"fast-pass","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK))

	// First pass p2, then switch model behavior via another slow probe on p2? Use same digest by revalidating p2 after changing probeFn!
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p-passed","revision":1},"operation_id":"op-p2-pass"}`, http.StatusAccepted)
	if got := pollValidationUntilTerminal(t, s, "op-p2-pass"); got["status"] != "passed" {
		t.Fatalf("p2 initial pass failed: %+v", got)
	}

	// Switch probeFn so both p1 and p2 revalidation block until shutdown cancels them.
	ctrl.probeFn = func(pCtx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		model := req.Environment["LLM_MODEL"]
		started <- model
		<-pCtx.Done()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		exited[model] = true
		mu.Unlock()
		return engine.ProbeResult{}, pCtx.Err()
	}

	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p-unval","revision":1},"operation_id":"op-shut-unval"}`, http.StatusAccepted)
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p-passed","revision":1},"operation_id":"op-shut-passed"}`, http.StatusAccepted)
	<-started
	<-started

	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	must(t, s.Shutdown(shutCtx))

	mu.Lock()
	exitedCount := len(exited)
	mu.Unlock()
	if exitedCount != 2 {
		t.Fatalf("Shutdown returned before both probes exited: exited=%d", exitedCount)
	}

	rec1, err := store.GetGenerationValidation(ctx, "op-shut-unval")
	must(t, err)
	if rec1.Status != "result_unknown" || rec1.ErrorCode != "validation_owner_interrupted" || rec1.RegisteredRevision != 1 || rec1.Digest != p1.Digest {
		t.Fatalf("unexpected shutdown record for unvalidated profile: %+v", rec1)
	}

	rec2, err := store.GetGenerationValidation(ctx, "op-shut-passed")
	must(t, err)
	if rec2.Status != "result_unknown" || rec2.ErrorCode != "validation_owner_interrupted" || rec2.RegisteredRevision != 0 || rec2.Digest != p2.Digest {
		t.Fatalf("unexpected shutdown record for passed profile: %+v", rec2)
	}
	valid2, err := store.IsGenerationDigestValidated(ctx, p2.Digest)
	must(t, err)
	if !valid2 {
		t.Fatal("Shutdown interrupted revalidation revoked existing passed state")
	}

	// New validation requests after shutdown are rejected cleanly.
	requireCode(t, manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p-unval","revision":1},"operation_id":"op-after-shutdown"}`, http.StatusServiceUnavailable),
		"generation_validation_unavailable")
}

func TestGetGenerationValidationSinglePKAndSecretRedactionInvariants(t *testing.T) {
	ctx := context.Background()
	const secret1 = "secretalpha111222"
	const secret2 = "secretbeta333444"
	const bridgeSecret = "secretbridge555666"

	bridgeFile := filepath.Join(t.TempDir(), "bridge.token")
	must(t, os.WriteFile(bridgeFile, []byte(bridgeSecret), 0o600))
	s, store, _ := testServer(t, func(c *Config) {
		c.BridgeEndpoint = "http://127.0.0.1:18174/v1"
		c.BridgeTokenFile = bridgeFile
	})

	p1 := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/p1",
		fmt.Sprintf(`{"mode":"provider","provider":"openai","model":"m1","endpoint":"https://provider.invalid/v1","api_key":%q}`, secret1), http.StatusOK))
	manage(t, s, "PUT", "/api/generation/profiles/p2",
		fmt.Sprintf(`{"mode":"provider","provider":"openai","model":"m2","endpoint":"https://provider.invalid/v1","api_key":%q}`, secret2), http.StatusOK)

	// 1. Validation whose operation_id embeds a secret MUST be hidden as 404 (safeModelDigest filter).
	taintedOp := "op-" + secret1
	must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{
		OperationID: taintedOp, ProfileID: "p1", ProfileRevision: 1, Digest: p1.Digest,
		RegisteredRevision: 1, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
	}))
	requireCode(t, manage(t, s, "GET", "/v1/generation/validations/"+taintedOp, "", http.StatusNotFound), "generation_validation_not_found")
	requireCode(t, manage(t, s, "DELETE", "/v1/generation/validations/"+taintedOp, "", http.StatusNotFound), "generation_validation_not_found")

	// 2. Validation whose error_code / agent_defaults embeds another profile's secret or bridge token MUST be redacted.
	must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{
		OperationID: "op-clean-id", ProfileID: "p1", ProfileRevision: 1, Digest: p1.Digest,
		RegisteredRevision: 2, Status: "failed",
		ErrorCode:   "err_" + secret2,
		PayloadJSON: fmt.Sprintf(`{"agent_defaults":{"model":"gpt-%s","provider":"openai"}}`, bridgeSecret),
	}))
	w := manage(t, s, "GET", "/v1/generation/validations/op-clean-id", "", http.StatusOK)
	raw := w.Body.String()
	for _, secret := range []string{secret1, secret2, bridgeSecret} {
		if strings.Contains(raw, secret) {
			t.Fatalf("GET /v1/generation/validations leaked secret %q in %s", secret, raw)
		}
	}
	got := decodeResponse[map[string]any](t, w)
	if got["status"] != "failed" || got["error_code"] != "" || got["agent_defaults"] != nil {
		t.Fatalf("unexpected redacted validation view: %+v", got)
	}

	// 3. Registering a validation with an operation_id containing another profile's secret is rejected.
	requireCode(t, manage(t, s, "POST", "/v1/generation/validations",
		fmt.Sprintf(`{"profile":{"id":"p1","revision":1},"operation_id":"op-%s"}`, secret2), http.StatusBadRequest), "invalid_argument")

	// 4. Non-existent or malformed op returns 404.
	requireCode(t, manage(t, s, "GET", "/v1/generation/validations/does-not-exist", "", http.StatusNotFound), "generation_validation_not_found")
	requireCode(t, manage(t, s, "GET", "/v1/generation/validations/bad.op$id", "", http.StatusNotFound), "generation_validation_not_found")
}

func TestDeleteReportsCleanupUnconfirmedWhenSubprocessGroupFailsToExit(t *testing.T) {
	started := make(chan struct{}, 1)
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return engine.ProbeResult{}, fmt.Errorf("run engines.cognee.probe: %w",
			errors.Join(ctx.Err(), errors.New("Cognee subprocess group 4242 did not exit")))
	}

	s, _, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
	})
	manage(t, s, "PUT", "/api/generation/profiles/p-stuck",
		`{"mode":"provider","provider":"ollama","model":"qwen3","endpoint":"http://127.0.0.1:11434"}`, http.StatusOK)
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"p-stuck","revision":1},"operation_id":"op-stuck"}`, http.StatusAccepted)
	<-started

	delRes := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-stuck", "", http.StatusOK))
	if delRes.Result.LocalProcessExited {
		t.Fatalf("expected local_process_exited=false when subprocess group did not exit: %+v", delRes)
	}
	got := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/validations/op-stuck", "", http.StatusOK))
	if got["status"] != "result_unknown" || got["error_code"] != "validation_cleanup_unconfirmed" {
		t.Fatalf("unexpected cleanup_unconfirmed receipt: %+v", got)
	}
}

func TestDeleteReportsCleanupUnconfirmedWhenEphemeralBridgeCleanupFails(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	binDir := filepath.Join(root, "bin")
	codexDir := filepath.Join(home, ".codex")
	must(t, os.MkdirAll(binDir, 0o755))
	must(t, os.MkdirAll(codexDir, 0o700))
	codexBin := filepath.Join(binDir, "codex")
	must(t, os.WriteFile(codexBin, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("model = \"gpt-5.4\"\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"tokens":{"access_token":"test-tok"}}`), 0o600))

	execStarted := make(chan struct{}, 1)
	ctrl := &controllableProbeEngine{fakeEngine: newFakeEngine()}
	ctrl.probeFn = func(probeCtx context.Context, req engine.ProbeRequest) (engine.ProbeResult, error) {
		httpReq, err := http.NewRequestWithContext(
			probeCtx,
			http.MethodPost,
			req.Environment["LLM_ENDPOINT"]+"/chat/completions",
			strings.NewReader(`{"model":"gpt-5.4","messages":[{"role":"user","content":"ping"}]}`),
		)
		if err != nil {
			return engine.ProbeResult{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+req.Environment["LLM_API_KEY"])
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{}).Do(httpReq)
		if err == nil {
			_ = resp.Body.Close()
		}
		return engine.ProbeResult{}, probeCtx.Err()
	}

	bridgeTokenFile := filepath.Join(root, "bridge.token")
	must(t, os.WriteFile(bridgeTokenFile, []byte("test-bridge-token-for-cleanup-unknown"), 0o600))
	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = ctrl
		c.Models = ctrl
		c.BridgeEndpoint = "http://127.0.0.1:18174/v1"
		c.BridgeTokenFile = bridgeTokenFile
		c.DiscoveryOptions = agents.DiscoveryOptions{
			Home:  home,
			Kinds: []string{agents.HostCodex},
			LookPath: func(name string) (string, error) {
				if name == "codex" {
					return codexBin, nil
				}
				return "", errors.New("not found")
			},
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: codexDir},
			},
		}
	})
	s.probeBridgeExecutor = func(execCtx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
		select {
		case execStarted <- struct{}{}:
		default:
		}
		<-execCtx.Done()
		time.Sleep(30 * time.Millisecond)
		return "", &bridge.BridgeError{Code: "codex_process_cleanup_unknown", Status: http.StatusServiceUnavailable}
	}

	manage(t, s, "PUT", "/api/generation/profiles/agent-codex",
		`{"mode":"agent_bridge","bridge_kind":"codex","model":"gpt-5.4"}`, http.StatusOK)
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"agent-codex","revision":1},"operation_id":"op-bridge-cleanup-unknown"}`, http.StatusAccepted)

	select {
	case <-execStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("ephemeral bridge executor was not invoked")
	}

	delRes := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-bridge-cleanup-unknown", "", http.StatusOK))
	if delRes.Result.OperationID != "op-bridge-cleanup-unknown" || delRes.Result.LocalProcessExited {
		t.Fatalf("expected local_process_exited=false when bridge reports process_cleanup_unknown: %+v", delRes)
	}

	got := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/validations/op-bridge-cleanup-unknown", "", http.StatusOK))
	if got["status"] != "result_unknown" || got["error_code"] != "validation_cleanup_unconfirmed" {
		t.Fatalf("GET receipt = %+v, want result_unknown / validation_cleanup_unconfirmed", got)
	}
	rec, err := store.GetGenerationValidation(ctx, "op-bridge-cleanup-unknown")
	must(t, err)
	if rec.Status != "result_unknown" || rec.ErrorCode != "validation_cleanup_unconfirmed" {
		t.Fatalf("SQLite record = %+v, want result_unknown / validation_cleanup_unconfirmed", rec)
	}

	// Idempotent DELETE on persisted validation_cleanup_unconfirmed must continue reporting false.
	idem := decodeResponse[struct {
		Result struct {
			OperationID        string `json:"operation_id"`
			LocalProcessExited bool   `json:"local_process_exited"`
		} `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/op-bridge-cleanup-unknown", "", http.StatusOK))
	if idem.Result.LocalProcessExited {
		t.Fatalf("idempotent DELETE reported local_process_exited=true for cleanup_unconfirmed: %+v", idem)
	}
}

func TestExpectedDigestStoreOnlyBlocksRogueEngineDigest(t *testing.T) {
	s, _, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

	// Engine advertises a rogue/different digest on ModelStatus & Health.
	fake.mu.Lock()
	fake.modelDigest = "rogue-engine-digest-not-in-store"
	fake.mu.Unlock()

	wantDigest, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if wantDigest == "" || wantDigest == "rogue-engine-digest-not-in-store" {
		t.Fatalf("expected Store-derived digest, got %q", wantDigest)
	}

	// Simulate Cognee's verify_expected_digest rejecting the mismatch with 409.
	fake.mu.Lock()
	fake.extractErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "model_digest_mismatch",
		Message:    "expected_model_digest does not match active engine digest",
		Err:        engine.ErrModelDigestMismatch,
	}
	fake.mu.Unlock()

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-rogue","message_id":"m-rogue","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected 409 model_digest_mismatch to requeue item and return worked=false")
	}
	if len(fake.extract) != 1 {
		t.Fatalf("extract calls = %d, want 1", len(fake.extract))
	}
	if fake.extract[0].ExpectedModelDigest != wantDigest {
		t.Fatalf("Extract received ExpectedModelDigest=%q, want Store digest %q (must never endorse engine digest)",
			fake.extract[0].ExpectedModelDigest, wantDigest)
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 1 || summary.Failed != 0 || summary.Succeeded != 0 {
		t.Fatalf("expected 409 mismatch to preserve pending item without failing, summary=%+v", summary)
	}
	// Backoff must prevent tight spinning on immediate retry.
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || len(fake.extract) != 1 {
		t.Fatalf("expected backoff to suppress immediate retry: worked=%v extracts=%d", worked, len(fake.extract))
	}
}

func TestStartupApplyFailurePausesExtractionUntilRecovered(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{Code: "unavailable", Message: "engine down", Err: engine.ErrUnavailable}
	fake.mu.Unlock()

	if err := s.ApplyActiveGeneration(ctx); err == nil {
		t.Fatal("expected ApplyActiveGeneration to fail when engine is unavailable")
	}
	s.RecordStartupGenerationFailure(ctx, errors.New("startup_model_apply_failed"))

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-start","message_id":"m-start","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)

	// Extraction must remain paused and keep the item pending (zero data loss).
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected ProcessOnce to pause while startup_error is set")
	}
	if len(fake.extract) != 0 {
		t.Fatalf("Extract was called while startup model was unverified: %+v", fake.extract)
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 1 || summary.Failed != 0 || summary.Succeeded != 0 {
		t.Fatalf("expected item preserved as pending, got %+v", summary)
	}

	// Recover startup model apply: must generate a fresh unique operation_id and resume extraction.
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

func TestHotSwitchTransportErrorResultUnknownPausesAndReconciles(t *testing.T) {
	ctx := context.Background()

	t.Run("transport error engine switched then reconciled to applied", func(t *testing.T) {
		s, store, fake := testServer(t, nil)
		manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

		nextProfile, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID:  "agent-traex",
			Mode:       "agent_bridge",
			BridgeKind: "traex",
			Model:      "traex-v2",
		})
		must(t, err)
		targetDigest, err := s.expectedProfileDigest(ctx, nextProfile.ProfileID, nextProfile.Revision)
		must(t, err)

		// Engine switches internally but gateway loses the HTTP reply (transport error).
		fake.mu.Lock()
		fake.applyErr = &engine.EngineError{Code: "engine_timeout", Message: "connection reset", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
		fake.modelDigest = "" // Engine briefly unreachable for status too.
		fake.mu.Unlock()

		res := manage(t, s, "POST", "/v1/generation/handoffs",
			fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-switch-lost"}`, nextProfile.ProfileID, nextProfile.Revision),
			http.StatusOK)
		body := decodeResponse[map[string]any](t, res)
		handoff := body["handoff"].(map[string]any)
		if handoff["status"] != "unknown" || handoff["reason"] != "model_apply_unconfirmed" {
			t.Fatalf("expected status=unknown reason=model_apply_unconfirmed, got %+v", handoff)
		}

		// Active profile must NOT be mutated while unconfirmed.
		state, err := store.GetGenerationState(ctx)
		must(t, err)
		if state.ActiveProfileID != "default-bridge" {
			t.Fatalf("active profile mutated during result_unknown: %+v", state)
		}

		// GET /api/generation must expose active_handoff so Settings shows "正在确认使用的模型".
		genRes := decodeResponse[map[string]any](t, manage(t, s, "GET", "/api/generation", "", http.StatusOK))
		activeHandoff, ok := genRes["active_handoff"].(map[string]any)
		if !ok || activeHandoff["status"] != "unknown" || activeHandoff["operation_id"] != "op-switch-lost" {
			t.Fatalf("GET /api/generation missing active_handoff: %+v", genRes["active_handoff"])
		}

		// InboxWorker must pause Extract while handoff is result_unknown (preserving pending item).
		agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-unk","message_id":"m-unk","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if worked || len(fake.extract) != 0 {
			t.Fatalf("expected Extract paused during result_unknown: worked=%v extracts=%d", worked, len(fake.extract))
		}

		// Engine becomes reachable and reports targetDigest -> explicit poll reconciles and commits active!
		fake.mu.Lock()
		fake.modelDigest = targetDigest
		fake.mu.Unlock()

		pollRes := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-switch-lost", "", http.StatusOK))
		pollHandoff := pollRes["handoff"].(map[string]any)
		if pollHandoff["status"] != "applied" {
			t.Fatalf("expected reconciled status=applied, got %+v", pollHandoff)
		}
		state, err = store.GetGenerationState(ctx)
		must(t, err)
		if state.ActiveProfileID != nextProfile.ProfileID || state.ActiveRevision != nextProfile.Revision {
			t.Fatalf("reconcile did not commit new active profile: %+v", state)
		}

		// InboxWorker resumes and passes the new targetDigest to Extract.
		worked, err = s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked || len(fake.extract) != 1 || fake.extract[0].ExpectedModelDigest != targetDigest {
			t.Fatalf("expected resumed Extract with targetDigest=%q, worked=%v extracts=%+v", targetDigest, worked, fake.extract)
		}
	})

	t.Run("explicit 4xx engine rejection marks not_applied without pausing", func(t *testing.T) {
		s, store, fake := testServer(t, nil)
		manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

		nextProfile, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID:  "agent-traex",
			Mode:       "agent_bridge",
			BridgeKind: "traex",
			Model:      "bad-model",
		})
		must(t, err)

		fake.mu.Lock()
		fake.applyErr = &engine.EngineError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_argument",
			Message:    "invalid generation config",
			Err:        engine.ErrInvalidArgument,
		}
		fake.mu.Unlock()

		res := manage(t, s, "POST", "/v1/generation/handoffs",
			fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-reject-422"}`, nextProfile.ProfileID, nextProfile.Revision),
			http.StatusOK)
		body := decodeResponse[map[string]any](t, res)
		handoff := body["handoff"].(map[string]any)
		if handoff["status"] != "not_applied" || handoff["reason"] != "model_apply_failed" {
			t.Fatalf("expected explicit 4xx rejection -> not_applied, got %+v", handoff)
		}

		// Extraction must continue using the previous active profile without pausing.
		prevDigest, err := s.expectedActiveModelDigest(ctx)
		must(t, err)
		agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-422","message_id":"m-422","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked || len(fake.extract) != 1 || fake.extract[0].ExpectedModelDigest != prevDigest {
			t.Fatalf("expected extraction to continue with previous digest=%q, worked=%v extracts=%+v", prevDigest, worked, fake.extract)
		}
	})

	t.Run("draining old digest stays unknown until idempotent replay confirms rejection or applied", func(t *testing.T) {
		s, store, fake := testServer(t, nil)
		manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

		prevDigest, err := s.expectedActiveModelDigest(ctx)
		must(t, err)
		nextProfile, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID:  "agent-traex",
			Mode:       "agent_bridge",
			BridgeKind: "traex",
			Model:      "traex-v2",
		})
		must(t, err)

		// Initial apply loses reply while engine is still draining (ModelStatus still shows prevDigest).
		fake.mu.Lock()
		fake.applyErr = &engine.EngineError{Code: "unavailable", Message: "broken pipe", Err: engine.ErrUnavailable}
		fake.modelDigest = prevDigest
		fake.mu.Unlock()

		res := manage(t, s, "POST", "/v1/generation/handoffs",
			fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-drain-busy"}`, nextProfile.ProfileID, nextProfile.Revision),
			http.StatusOK)
		body := decodeResponse[map[string]any](t, res)
		if body["handoff"].(map[string]any)["status"] != "unknown" {
			t.Fatalf("expected unknown before reconcile, got %+v", body)
		}

		// R1-03: During _drain(), ModelStatus still returns prevDigest and replay returns 409 generation_handoff_busy.
		// Reconcile MUST keep status=unknown and NOT mark failed!
		fake.mu.Lock()
		fake.applyErr = &engine.EngineError{
			StatusCode: http.StatusConflict,
			Code:       "conflict",
			Message:    "generation_handoff_busy",
			Err:        engine.ErrConflict,
		}
		fake.mu.Unlock()

		pollBusy := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-drain-busy", "", http.StatusOK))
		if pollBusy["handoff"].(map[string]any)["status"] != "unknown" {
			t.Fatalf("draining 409 busy with old ModelStatus must stay unknown, got %+v", pollBusy)
		}

		// Once engine finishes and returns explicit 422 rejection on replay, reconcile transitions to not_applied.
		fake.mu.Lock()
		fake.applyErr = &engine.EngineError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_argument",
			Message:    "invalid_generation_config",
			Err:        engine.ErrInvalidArgument,
		}
		fake.mu.Unlock()

		pollRejected := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-drain-busy", "", http.StatusOK))
		if pollRejected["handoff"].(map[string]any)["status"] != "not_applied" {
			t.Fatalf("expected explicit 422 replay rejection -> not_applied, got %+v", pollRejected)
		}
		state, err := store.GetGenerationState(ctx)
		must(t, err)
		if state.ActiveProfileID != "default-bridge" {
			t.Fatalf("expected previous active profile preserved, got %+v", state)
		}
		agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-prev","message_id":"m-prev","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked || len(fake.extract) != 1 || fake.extract[0].ExpectedModelDigest != prevDigest {
			t.Fatalf("expected extraction resumed with prevDigest=%q, worked=%v extracts=%+v", prevDigest, worked, fake.extract)
		}
	})
}

func TestComputeApplyModelDigestMatchesPythonCanonicalJSON(t *testing.T) {
	// Reference SHA-256 digests generated by Python's
	// json.dumps(obj, sort_keys=True, ensure_ascii=False, separators=(',', ':'), allow_nan=False).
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
				t.Fatalf("computeApplyModelDigest(%s) = %q, want Python digest %q", tc.name, got, tc.want)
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

	// Activate Ollama profile -> freezes evidence & applied digest.
	manage(t, s, "POST", "/v1/generation/handoffs",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-ollama-activate"}`, ollama.ProfileID, ollama.Revision),
		http.StatusOK)

	digestBefore, err := s.expectedActiveModelDigest(ctx)
	must(t, err)

	// Re-validating the same revision times out / fails with empty payload_json.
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

	// Both in-memory frozen digest and fresh Store-based applyConfig must keep the exact same digest.
	digestAfter, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if digestAfter != digestBefore {
		t.Fatalf("failed revalidation mutated active digest: before=%q after=%q", digestBefore, digestAfter)
	}
	s.freezeActiveDigest("", 0, "")
	digestAfterRestart, err := s.expectedProfileDigest(ctx, ollama.ProfileID, ollama.Revision)
	must(t, err)
	if digestAfterRestart != digestBefore {
		t.Fatalf("failed revalidation mutated applyConfig digest: before=%q afterRestart=%q", digestBefore, digestAfterRestart)
	}
}

func TestConcurrentSecondSwitchRejectedWhileHandoffUnconfirmed(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	profileB, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-b",
	})
	must(t, err)
	profileC, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-pi", Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-c",
	})
	must(t, err)

	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{Code: "engine_timeout", Message: "timeout", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	fake.modelDigest = ""
	fake.mu.Unlock()

	// First switch A -> B enters result_unknown.
	manage(t, s, "POST", "/v1/generation/handoffs",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-ab"}`, profileB.ProfileID, profileB.Revision),
		http.StatusOK)

	// Second concurrent switch A -> C must be rejected with 409 generation_handoff_in_progress on both routes.
	resHandoff := manage(t, s, "POST", "/v1/generation/handoffs",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-ac-1"}`, profileC.ProfileID, profileC.Revision),
		http.StatusConflict)
	requireCode(t, resHandoff, "generation_handoff_in_progress")

	resActivate := manage(t, s, "POST", "/api/generation/activate",
		fmt.Sprintf(`{"profile_id":%q,"revision":%d,"operation_id":"op-ac-2"}`, profileC.ProfileID, profileC.Revision),
		http.StatusConflict)
	requireCode(t, resActivate, "generation_handoff_in_progress")
}

func TestExtractHandoff409RequeuesItemAndSessionFlushWithBackoff(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

	// Seed a saved capture receipt so session flush needs consolidation.
	_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "flush-key", UserID: "u", DatasetID: "ds", SessionID: "sess-flush",
		MessageID: "m1", PayloadSHA256: "sha1", EntryType: "capture_trace",
	})
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, "flush-key", "entry-1"))
	if !s.Inbox().ScheduleSessionFlush("ds", "sess-flush") {
		t.Fatal("failed to schedule session flush")
	}

	fake.mu.Lock()
	fake.extractErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "conflict",
		Message:    "generation_handoff_in_progress",
		Err:        engine.ErrConflict,
	}
	fake.mu.Unlock()

	// Session flush hits 409 -> must NOT be dropped and must enter backoff.
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected 409 session flush to pause and return worked=false")
	}
	if !s.Inbox().hasQueuedSessionFlushes() {
		t.Fatal("session flush was dropped on 409 generation_handoff_in_progress")
	}

	// Recover engine and reset backoff -> session flush succeeds.
	fake.mu.Lock()
	fake.extractErr = nil
	fake.mu.Unlock()
	s.Inbox().resetExtractBackoff()

	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || s.Inbox().hasQueuedSessionFlushes() {
		t.Fatalf("expected session flush to complete after recovery: worked=%v stillQueued=%v", worked, s.Inbox().hasQueuedSessionFlushes())
	}
}

func TestStartupErrorDoesNotBlockPendingHandoffReconcile(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

	// Simulate startup_error set from failed startup apply.
	must(t, store.SetGenerationStartupError(ctx, "startup_model_apply_failed"))
	s.setStartupModelError("startup_model_apply_failed")

	// User initiates switch to profile B, transport drops -> result_unknown.
	profileB, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-recovered",
	})
	must(t, err)
	targetDigest, err := s.expectedProfileDigest(ctx, profileB.ProfileID, profileB.Revision)
	must(t, err)

	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{Code: "unavailable", Message: "eof", Err: engine.ErrUnavailable}
	fake.modelDigest = ""
	fake.mu.Unlock()

	manage(t, s, "POST", "/v1/generation/handoffs",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-recover-b"}`, profileB.ProfileID, profileB.Revision),
		http.StatusOK)

	// Engine now reports targetDigest (B actually applied!).
	fake.mu.Lock()
	fake.applyErr = nil
	fake.modelDigest = targetDigest
	fake.mu.Unlock()

	// R1-06: expectedActiveModelDigest must reconcile pending handoff BEFORE checking startup_error,
	// committing B and clearing startup_error so background extraction unblocks!
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-rec","message_id":"m-rec","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 || fake.extract[0].ExpectedModelDigest != targetDigest {
		t.Fatalf("expected startup_error cleared via background reconcile: worked=%v extracts=%+v", worked, fake.extract)
	}
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.StartupError != "" || state.ActiveProfileID != profileB.ProfileID {
		t.Fatalf("expected active=%s startup_error='', got %+v", profileB.ProfileID, state)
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
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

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

	// User switches live CLI default model on disk (FollowAgentDefaults: true).
	must(t, os.WriteFile(filepath.Join(traeDir, "traecli.toml"), []byte("model = \"GPT-6.2-Astra\"\nmodel_provider = \"trae\"\n"), 0o600))

	digestAfter, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	if digestAfter != digestBefore {
		t.Fatalf("expected Store route digest stable under FollowAgentDefaults: before=%q after=%q", digestBefore, digestAfter)
	}

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-follow","message_id":"m-follow","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 || fake.extract[0].ExpectedModelDigest != digestBefore {
		t.Fatalf("FollowAgentDefaults live CLI change blocked extraction: worked=%v extracts=%+v", worked, fake.extract)
	}
}

func TestIngestHandoff409RequeuesPendingWithBackoff(t *testing.T) {
	s, _, fake := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)

	fake.mu.Lock()
	fake.ingestErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "conflict",
		Message:    "generation_handoff_in_progress",
		Err:        engine.ErrConflict,
	}
	fake.mu.Unlock()

	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s-ing409","message_id":"m-ing409","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked {
		t.Fatal("expected 409 on Ingest to requeue and return worked=false")
	}
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 1 || summary.Failed != 0 || summary.Succeeded != 0 {
		t.Fatalf("expected item preserved as pending on Ingest 409, got %+v", summary)
	}
	// Backoff must suppress immediate retry.
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if worked || len(fake.ingest) != 1 {
		t.Fatalf("expected backoff after Ingest 409: worked=%v ingests=%d", worked, len(fake.ingest))
	}
}

func TestGenerationStopUnconfirmedMarksNotApplied(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	nextProfile, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-stop",
	})
	must(t, err)

	fake.mu.Lock()
	fake.applyErr = &engine.EngineError{
		StatusCode: http.StatusConflict,
		Code:       "generation_stop_unconfirmed",
		Message:    "generation_stop_unconfirmed",
		Err:        engine.ErrConflict,
	}
	fake.mu.Unlock()

	res := manage(t, s, "POST", "/v1/generation/handoffs",
		fmt.Sprintf(`{"profile":{"id":%q,"revision":%d},"operation_id":"op-stop-unconfirmed"}`, nextProfile.ProfileID, nextProfile.Revision),
		http.StatusOK)
	body := decodeResponse[map[string]any](t, res)
	handoff := body["handoff"].(map[string]any)
	if handoff["status"] != "not_applied" || handoff["reason"] != "generation_stop_unconfirmed" {
		t.Fatalf("expected 409 generation_stop_unconfirmed -> not_applied, got %+v", handoff)
	}
}

func TestStartupApplyReconcilesPendingHandoffBeforeRestoringOldActive(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	profileB, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-b",
	})
	must(t, err)
	digestB, err := s.expectedProfileDigest(ctx, profileB.ProfileID, profileB.Revision)
	must(t, err)

	// Record a result_unknown handoff A -> B while live engine already switched to B.
	must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
		OperationID: "op-restart-b", ProfileID: profileB.ProfileID, ProfileRevision: profileB.Revision,
		Digest: profileB.Digest, PreviousProfileID: "default-bridge", PreviousRevision: 1,
		Status: "result_unknown", Reason: "model_apply_unconfirmed",
	}))
	fake.mu.Lock()
	fake.modelDigest = digestB
	fake.mu.Unlock()

	// An Agent can list candidate models without authorizing a pending switch.
	manage(t, s, "GET", "/v1/generation/snapshot", "", http.StatusOK)
	before, err := store.GetGenerationState(ctx)
	must(t, err)
	if before.ActiveProfileID != "default-bridge" || len(fake.apply) != 0 {
		t.Fatalf("listing models changed a pending handoff: active=%s applies=%d", before.ActiveProfileID, len(fake.apply))
	}

	// ApplyActiveGeneration must reconcile pending handoff first, committing B instead of overwriting B with old A.
	must(t, s.ApplyActiveGeneration(ctx))
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != profileB.ProfileID || state.ActiveRevision != profileB.Revision {
		t.Fatalf("ApplyActiveGeneration overwrote live B with old A: %+v", state)
	}
	if len(fake.apply) == 0 || fake.apply[len(fake.apply)-1].GenerationConfig["model"] != "traex-b" {
		t.Fatalf("expected startup ApplyModel to apply reconciled B, got %+v", fake.apply)
	}
}

func TestReconcileReplayRequiresLiveModelStatusMatch(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	digestA, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	profileB, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-cached",
	})
	must(t, err)
	digestB, err := s.expectedProfileDigest(ctx, profileB.ProfileID, profileB.Revision)
	must(t, err)

	// Seed a result_unknown handoff for B. Engine's ApplyModel returns a stale cached receipt
	// (applied: true), while live ModelStatus is still on digestA!
	must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
		OperationID: "op-stale-cache", ProfileID: profileB.ProfileID, ProfileRevision: profileB.Revision,
		Digest: profileB.Digest, PreviousProfileID: "default-bridge", PreviousRevision: 1,
		Status: "result_unknown", Reason: "model_apply_unconfirmed",
	}))
	fake.mu.Lock()
	fake.applyErr = nil
	fake.keepDigestOnApply = true
	fake.modelDigest = digestA // Engine is actually still on A!
	fake.mu.Unlock()

	poll := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-stale-cache", "", http.StatusOK))
	if poll["handoff"].(map[string]any)["status"] != "unknown" {
		t.Fatalf("stale cached replay receipt must not commit B when live ModelStatus is A: %+v", poll)
	}
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "default-bridge" {
		t.Fatalf("active profile wrongly mutated to B despite live ModelStatus=A: %+v", state)
	}

	// Once live ModelStatus confirms digestB, reconcile commits B cleanly.
	fake.mu.Lock()
	fake.modelDigest = digestB
	fake.mu.Unlock()
	poll2 := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-stale-cache", "", http.StatusOK))
	if poll2["handoff"].(map[string]any)["status"] != "applied" {
		t.Fatalf("expected applied once live ModelStatus matches digestB: %+v", poll2)
	}
}

func TestRemoveProfileBlockedByPendingHandoffAndOrphanUnlocked(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	digestA, err := s.expectedActiveModelDigest(ctx)
	must(t, err)
	profileB, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-orphan",
	})
	must(t, err)

	must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
		OperationID: "op-ref-b", ProfileID: profileB.ProfileID, ProfileRevision: profileB.Revision,
		Digest: profileB.Digest, PreviousProfileID: "default-bridge", PreviousRevision: 1,
		Status: "result_unknown", Reason: "model_apply_unconfirmed",
	}))

	// Deleting a profile referenced by a pending handoff must be rejected with 409.
	delRes := manage(t, s, "DELETE", "/api/generation/profiles/"+profileB.ProfileID, "", http.StatusConflict)
	requireCode(t, delRes, "pending_handoff_profile_cannot_be_removed")

	// Simulate a legacy DB where profileB was already marked removed before this guard existed.
	_, err = store.DB().ExecContext(ctx, `UPDATE registry SET removed=1 WHERE record_kind='model' AND profile_id=?`, profileB.ProfileID)
	must(t, err)
	fake.mu.Lock()
	fake.modelDigest = digestA
	fake.mu.Unlock()

	// Reconcile must unlock the orphaned handoff as not_applied instead of deadlocking forever.
	poll := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/generation/handoffs/op-ref-b", "", http.StatusOK))
	if poll["handoff"].(map[string]any)["status"] != "not_applied" {
		t.Fatalf("expected orphaned removed-profile handoff unlocked to not_applied, got %+v", poll)
	}
}

func TestGenerationValidationAndActivation(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	_, err := store.DB().ExecContext(ctx, `UPDATE registry SET active_profile_id='', active_revision=0, generation_revision=0 WHERE record_kind='global' AND generation_present=1`)
	must(t, err)
	secret := "privatecredentialabc123"
	profile := fmt.Sprintf(`{"mode":"provider","provider":"openai","model":"model","endpoint":"https://provider.invalid/v1","api_key":%q,"temperature":0}`, secret)
	save := manage(t, s, "PUT", "/api/generation/profiles/p1", profile, 200)
	var encoded map[string]json.RawMessage
	must(t, json.Unmarshal(save.Body.Bytes(), &encoded))
	if string(encoded["temperature"]) != "0" || encoded["max_output_tokens"] != nil ||
		encoded["max_concurrent_requests"] != nil || string(encoded["has_credential"]) != "true" {
		t.Fatal(save.Body)
	}
	saved := decodeResponse[generationView](t, save)
	credential := filepath.Join(filepath.Dir(store.Path()), "generation-credentials", saved.CredentialRef+"-"+saved.CredentialVersion)
	info, err := os.Stat(credential)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatal(info.Mode())
	}
	key, err := os.ReadFile(credential)
	must(t, err)
	if string(key) != secret {
		t.Fatal("credential differs")
	}
	initial, err := store.GetGenerationState(ctx)
	must(t, err)
	if initial.ActiveProfileID != "" || initial.ActiveRevision != 0 || initial.Revision != 0 {
		t.Fatal(initial)
	}

	candidate := `{"profile_id":"p1"}`
	requireCode(t, manage(t, s, "POST", "/api/generation/activate", candidate, 409), "validation_required")
	valid := manage(t, s, "POST", "/v1/generation/validations", candidate, http.StatusAccepted)
	validAccepted := decodeResponse[map[string]any](t, valid)
	validOp, _ := validAccepted["operation_id"].(string)
	if validAccepted["status"] != "running" || validOp == "" {
		t.Fatalf("expected async 202 running validation receipt, got %+v", validAccepted)
	}
	validFinal := pollValidationUntilTerminal(t, s, validOp)
	if validFinal["status"] != "passed" {
		t.Fatal(validFinal)
	}
	if len(fake.probe) != 1 || fake.probe[0].Environment["LLM_API_KEY"] != secret || fake.probe[0].Environment["LLM_TEMPERATURE"] != "0" ||
		fake.probe[0].Environment["LLM_MAX_COMPLETION_TOKENS"] != "" {
		t.Fatal("probe did not receive the selected options")
	}
	var errorCode, payload string
	must(t, store.DB().QueryRow("SELECT error_code,payload_json FROM generation_validations").Scan(&errorCode, &payload))
	if strings.Contains(errorCode+payload, secret) {
		t.Fatal("validation leaked a key")
	}
	fake.applyErr = errors.New("upstream rejected " + secret)
	failed := manage(t, s, "PUT", "/v1/generation/next", candidate, 502)
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "" {
		t.Fatal(state)
	}
	fake.applyErr = nil
	applied := manage(t, s, "POST", "/api/generation/activate", candidate, 200)
	if got := decodeResponse[map[string]any](t, applied)["active_committed"]; got != true {
		t.Fatal(got)
	}
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "p1" || state.ActiveRevision != 1 || state.Revision != 1 {
		t.Fatal(state)
	}
	config := fake.apply[1].GenerationConfig
	if config["temperature"] != float64(0) || config["max_output_tokens"] != nil || config["api_key"] != secret {
		t.Fatal("apply request fields differ")
	}

	remove := manage(t, s, "DELETE", "/api/generation/profiles/p1", "", 409)
	requireCode(t, remove, "active_profile_cannot_be_removed")
	unset := strings.Replace(profile, `,"temperature":0`, "", 1)
	second := manage(t, s, "PUT", "/api/generation/profiles/p1", unset, 200)
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveRevision != 1 || state.Revision != 1 || strings.Contains(second.Body.String(), "temperature") {
		t.Fatal("saving selected a profile or added unset options")
	}
	requireCode(t, manage(t, s, "POST", "/api/generation/activate", candidate, 409), "validation_required")
	fake.modelDigest = secret
	get := manage(t, s, "GET", "/v1/generation", "", 200)
	for _, body := range []string{save.Body.String(), valid.Body.String(), failed.Body.String(), applied.Body.String(), get.Body.String(), second.Body.String()} {
		if strings.Contains(body, secret) || strings.Contains(body, `"api_key"`) {
			t.Fatal("generation response leaked a key")
		}
	}
	handoffs, err := store.ListGenerationHandoffs(ctx)
	must(t, err)
	if len(handoffs) != 2 {
		t.Fatal(handoffs)
	}
	states := map[string]bool{}
	for _, h := range handoffs {
		states[h.Status] = h.ActiveCommitted
	}
	if !states["applied"] || states["failed"] || strings.Contains(fmt.Sprint(handoffs), secret) {
		t.Fatal("invalid handoff receipts")
	}

	manage(t, s, "PUT", "/api/generation/profiles/p2", `{"mode":"agent_bridge","bridge_kind":"codex","model":"bridge-model"}`, 200)
	// Local Agent CLIs activate directly without prior validation; provider profiles still require validation.
	directBridge := manage(t, s, "POST", "/v1/generation/handoffs", `{"profile":{"id":"p2","revision":1}}`, 200)
	handoffBody := decodeResponse[map[string]any](t, directBridge)
	if h, ok := handoffBody["handoff"].(map[string]any); !ok || h["status"] != "applied" {
		t.Fatalf("expected direct agent_bridge handoff applied, got %+v", handoffBody)
	}
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	if state.ActiveProfileID != "p2" || state.ActiveRevision != 1 {
		t.Fatalf("expected active p2/1 after direct bridge handoff, got %+v", state)
	}
	// Restore p1 as active so p2 can be deleted below.
	manage(t, s, "POST", "/api/generation/activate", `{"profile_id":"p1","revision":1}`, 200)
	manage(t, s, "POST", "/v1/generation/profiles/p2/delete", "", 204)
	manage(t, s, "POST", "/api/generation/validate", `{"profile_id":"p2"}`, 403)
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

func TestApplyActiveGenerationStartup(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()
	_, err := store.DB().ExecContext(ctx, `UPDATE registry SET active_profile_id='', active_revision=0 WHERE record_kind='global' AND generation_present=1`)
	must(t, err)
	must(t, s.ApplyActiveGeneration(ctx))
	if len(fake.apply) != 0 {
		t.Fatal("unselected generation was applied")
	}

	const secret = "private-startup-provider-key"
	saved := decodeResponse[generationView](t, manage(t, s, "PUT", "/api/generation/profiles/active",
		fmt.Sprintf(`{"mode":"provider","provider":"anthropic","model":"sample","endpoint":"https://provider.invalid","api_key":%q,"temperature":0,"max_output_tokens":42}`, secret), 200))
	must(t, store.SetActiveGeneration(ctx, saved.ProfileID, saved.Revision))
	fake.applyErr = errors.New("adapter failure " + secret)
	if err := s.ApplyActiveGeneration(ctx); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("expected a sanitized startup error")
	}
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.StartupError != "startup_model_apply_failed" {
		t.Fatal("expected a sanitized persisted error code")
	}
	fake.applyErr = nil
	must(t, s.ApplyActiveGeneration(ctx))
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	if state.StartupError != "" || state.ActiveRevision != saved.Revision {
		t.Fatal(state)
	}
	request := fake.apply[1]
	if !strings.HasPrefix(request.OperationID, "startup-") || request.OperationID == fake.apply[0].OperationID || request.OutputLanguage != "zh-CN" ||
		request.GenerationConfig["temperature"] != float64(0) || request.GenerationConfig["max_output_tokens"] != 42 ||
		request.GenerationConfig["max_concurrent_requests"] != nil || request.GenerationConfig["api_key"] != secret {
		t.Fatal("startup request does not match the selected revision")
	}

	ollama, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{ProfileID: "ollama", Mode: "provider",
		Provider: "ollama", Model: "model", Endpoint: "http://localhost:11434"})
	must(t, err)
	must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{OperationID: "legacy", Digest: ollama.Digest, Status: "passed",
		RegisteredRevision: 1, PayloadJSON: `{"native_schema_evidence":{"status":"verified"}}`}))
	must(t, store.SetActiveGeneration(ctx, ollama.ProfileID, ollama.Revision))
	must(t, s.ApplyActiveGeneration(ctx))
	if !strings.HasPrefix(fake.apply[2].OperationID, "startup-") || fake.apply[2].OperationID == fake.apply[1].OperationID {
		t.Fatalf("consecutive startup calls reused operation_id: %q vs %q", fake.apply[1].OperationID, fake.apply[2].OperationID)
	}
	evidence, ok := fake.apply[2].GenerationConfig["ollama_schema_evidence"].(map[string]string)
	if !ok || evidence["status"] != "verified" {
		t.Fatal("missing imported Ollama evidence")
	}
}

func TestHistoricalWorkWithoutIdentityDoesNotBlockProfilesOrModels(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	target, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "remove-after-legacy", Mode: "agent_bridge", BridgeKind: "traex", Model: "traex-test",
	})
	must(t, err)
	_, err = store.DB().Exec(`
		INSERT INTO operations(kind,instance_id,operation_id,op_status,dataset_id) VALUES
			('profile_current',NULL,'orphan-1','queued',''),('profile_current',NULL,'orphan-2','ready',''),
			('profile_current','','orphan-blank','queued',''),('profile_current','codex','restart-profile','queued',''),
			('profile_attempt','codex',NULL,'failed',''),('profile_attempt','codex',NULL,'unknown',''),
			('profile_attempt','codex','','failed','');
		INSERT INTO operations(kind,operation_id,op_status,digest,registered_revision,plain_passed,schema_passed,quality_passed) VALUES
			('validation',NULL,'unknown','digest',99,0,0,0),('validation',NULL,'failed','digest',98,0,0,0),
			('validation','','unknown','digest',0,0,0,0),('validation','valid-receipt','passed','digest',1,1,1,1);
		INSERT INTO operations(kind,operation_id,profile_id,op_status,started_epoch) VALUES
			('handoff',NULL,'remove-after-legacy','applying',1),('handoff',NULL,'remove-after-legacy','result_unknown',2),
			('handoff','','remove-after-legacy','applying',3),('handoff',char(9)||'  ','remove-after-legacy','result_unknown',4);
	`)
	must(t, err)
	t.Run("profiles startup and listing", func(t *testing.T) {
		service, err := profiles.NewService(profiles.Config{Store: store, Engine: fake})
		must(t, err)
		res := httptest.NewRecorder()
		service.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/profiles", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("profile listing failed: %d %s", res.Code, res.Body.String())
		}
		current, err := store.GetUserProfile(ctx, "codex")
		must(t, err)
		attempts, err := store.ListUserProfileAttempts(ctx, "codex")
		must(t, err)
		if current.Status != "unknown" || len(attempts) != 2 || attempts[0].OperationID != "" ||
			attempts[1].OperationID != "restart-profile" || attempts[1].Status != "unknown" {
			t.Fatalf("startup lost current or historical profiles: %+v %+v", current, attempts)
		}
	})
	t.Run("models settings", func(t *testing.T) {
		validated, err := store.IsGenerationDigestValidated(ctx, "digest")
		must(t, err)
		if !validated {
			t.Fatal("unidentified newer records replaced a valid model validation")
		}

		settings := decodeResponse[struct {
			Validations map[string]validationView `json:"validations"`
		}](t, manage(t, s, "GET", "/api/generation", "", http.StatusOK))
		if len(settings.Validations) != 1 || settings.Validations["valid-receipt"].Status != "passed" {
			t.Fatalf("settings omitted the identified validation: %+v", settings.Validations)
		}
	})
	t.Run("pending gates and recovery", func(t *testing.T) {
		pending, err := s.hasPendingGenerationHandoffs(ctx)
		must(t, err)
		if pending {
			t.Fatal("unidentified historical rows blocked model activity")
		}
		if row, found, err := s.latestPendingHandoff(ctx); err != nil || found {
			t.Fatalf("unidentified handoff was selected for recovery: %+v found=%v err=%v", row, found, err)
		}
		manage(t, s, "DELETE", "/api/generation/profiles/"+target.ProfileID, "", http.StatusNoContent)
		must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{OperationID: "recoverable", Status: "applying"}))
		if row, found, err := s.latestPendingHandoff(ctx); err != nil || !found || row.OperationID != "recoverable" {
			t.Fatalf("identified handoff was not selected for recovery: %+v found=%v err=%v", row, found, err)
		}
		var unchanged int
		must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM generation_handoffs WHERE profile_id='remove-after-legacy'`).Scan(&unchanged))
		if unchanged != 4 {
			t.Fatalf("historical pending rows were discarded: %d", unchanged)
		}
	})
}

func TestGenerationValidationIgnoresUnidentifiedRevisionsAndOllamaEvidence(t *testing.T) {
	for _, realPasses := range []bool{true, false} {
		t.Run(fmt.Sprintf("identified_passes=%t", realPasses), func(t *testing.T) {
			s, store, _ := testServer(t, nil)
			ctx := t.Context()
			status, other := "failed", "passed"
			if realPasses {
				status, other = other, status
			}
			must(t, store.RecordGenerationValidation(ctx, domain.GenerationValidation{
				OperationID: "actual", Digest: "validation-digest", RegisteredRevision: 1,
				Status: status, PlainPassed: realPasses, SchemaPassed: realPasses, QualityPassed: realPasses,
				PayloadJSON: `{"ollama_schema_evidence":{"source":"actual"}}`,
			}))
			for i, orphanID := range []any{nil, "", "\t", " \u2003\n"} {
				orphanPassed := !realPasses
				_, err := store.DB().Exec(`INSERT INTO operations(kind,operation_id,op_status,digest,registered_revision,
					plain_passed,schema_passed,quality_passed,payload_json) VALUES('validation',?,?,?,?,?,?,?,?)`,
					orphanID, other, "validation-digest", 90+i, orphanPassed, orphanPassed, orphanPassed,
					`{"ollama_schema_evidence":{"source":"orphan"}}`)
				must(t, err)
			}
			currentlyPassed, err := store.IsGenerationDigestValidated(ctx, "validation-digest")
			must(t, err)
			if currentlyPassed != realPasses {
				t.Errorf("identified validation passed=%v, digest accepted=%v", realPasses, currentlyPassed)
			}
			evidence, err := s.latestOllamaSchemaEvidence(ctx, "validation-digest")
			must(t, err)
			if (realPasses && evidence["source"] != "actual") || (!realPasses && len(evidence) != 0) {
				t.Errorf("identified validation passed=%v, evidence=%v", realPasses, evidence)
			}
			next, err := store.RecordGenerationValidationAutoRevision(ctx, domain.GenerationValidation{
				OperationID: "interrupted", Digest: "validation-digest", Status: "failed",
			}, true)
			must(t, err)
			wantRevision := 2
			if realPasses {
				wantRevision = 0
			}
			if next.RegisteredRevision != wantRevision {
				t.Errorf("next registered revision=%d, want %d", next.RegisteredRevision, wantRevision)
			}
		})
	}
}

func TestLatestAppliedHandoffKeepsIdentifiedDigestAndEvidence(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{
		OperationID: "applied", ProfileID: "p", ProfileRevision: 1, Status: "applied", StartedAt: 1,
		PayloadJSON: `{"applied_model_digest":"expected","ollama_schema_evidence":{"source":"expected"}}`,
	}))
	for i, orphanID := range []any{nil, "", "\t", " \u2003\n"} {
		_, err := store.DB().Exec(`INSERT INTO operations(kind,operation_id,profile_id,profile_revision,op_status,started_epoch,payload_json)
			VALUES('handoff',?,'p',1,'applied',?,?)`, orphanID, i+2,
			`{"applied_model_digest":"orphan","ollama_schema_evidence":{"source":"orphan"}}`)
		must(t, err)
	}
	payload := s.latestAppliedPayloadForProfile(ctx, "p", 1)
	if payload.AppliedModelDigest != "expected" || payload.OllamaSchemaEvidence["source"] != "expected" {
		t.Fatalf("unidentified handoff replaced the identified applied model or evidence: %+v", payload)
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
	manage(t, s, "PUT", "/v1/generation/profiles/custom-inprocess",
		`{"mode":"agent_bridge","bridge_kind":"codex","agent_model_mode":"custom","model":"model-b","reasoning_effort":"high","max_concurrent_requests":3}`, http.StatusOK)
	profile, err := store.GetGenerationProfile(t.Context(), "custom-inprocess", 1)
	must(t, err)
	const op = "op-inprocess-cleanup-unknown"
	manage(t, s, "POST", "/v1/generation/validations",
		`{"profile":{"id":"custom-inprocess","revision":1},"operation_id":"`+op+`"}`, http.StatusAccepted)
	result := pollValidationUntilTerminal(t, s, op)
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
	deleted := decodeResponse[struct {
		Result map[string]any `json:"result"`
	}](t, manage(t, s, "DELETE", "/v1/generation/validations/"+op, "", http.StatusOK))
	if deleted.Result["local_process_exited"] != false {
		t.Fatalf("cleanup receipt = %+v", deleted)
	}
}
