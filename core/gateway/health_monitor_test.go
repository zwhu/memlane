package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
	daemonkit "github.com/zwhu/memlane/kit/daemon"
)

type controllableHealthEngine struct {
	fakeEngine
	mu     sync.Mutex
	delay  time.Duration
	status engine.HealthStatus
	err    error
	probes int
}

func (e *controllableHealthEngine) Health(ctx context.Context) (engine.HealthStatus, error) {
	e.mu.Lock()
	delay := e.delay
	st := e.status
	err := e.err
	e.probes++
	e.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return engine.HealthStatus{}, ctx.Err()
		}
	}
	return st, err
}

func TestHealthEndpointDecouplesGatewayAndEngine(t *testing.T) {
	store := openTestStore(t)
	eng := &controllableHealthEngine{
		status: engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}},
	}
	state := daemonkit.StateStarting
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{"owner_pid": 100, "state": state}
		},
	})

	// 1. Engine starting -> fast non-blocking response with gateway_ok=true, engine_ok=false, status=starting.
	body := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	if body["gateway_ok"] != true || body["gateway_ready"] != true || body["engine_ok"] != false || body["engine_ready"] != false || body["status"] != "starting" || body["ok"] != false {
		t.Fatalf("unexpected starting /api/health: %+v", body)
	}

	// 2. Engine exited -> status=exited with engine_error, no probe required.
	state = daemonkit.StateExited
	srv.RecordStartupEngineFailure(t.Context(), errors.New("native_boot_failed"))
	body = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	if body["gateway_ok"] != true || body["engine_ok"] != false || body["status"] != "exited" || body["engine_error"] == nil {
		t.Fatalf("unexpected exited /api/health: %+v", body)
	}

	// 3. Engine ready -> ok=true, gateway_ok=true, engine_ok=true, status=ready.
	state = daemonkit.StateReady
	srv.NotifyEngineStatus(true, "")
	body = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	if body["gateway_ok"] != true || body["engine_ok"] != true || body["engine_ready"] != true || body["ok"] != true || body["status"] != "ready" {
		t.Fatalf("unexpected ready /api/health: %+v", body)
	}
}

func TestCapabilitiesEndpointNonBlockingAndEpochRefresh(t *testing.T) {
	store := openTestStore(t)
	eng := &controllableHealthEngine{
		delay:  2 * time.Second,
		status: engine.HealthStatus{OK: false},
		err:    errors.New("engine booting"),
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
	})

	// Must not block 3 seconds waiting on a slow/unready engine.
	started := time.Now()
	first := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/capabilities", "", http.StatusOK)
	elapsed := time.Since(started)
	if elapsed > 300*time.Millisecond {
		t.Fatalf("/api/capabilities blocked for %s (budget <300ms)", elapsed)
	}
	if first["engine_ready"] != false {
		t.Fatalf("expected engine_ready=false while engine is slow/unready, got %+v", first)
	}
	initialEpoch, _ := first["capabilities_epoch"].(float64)

	// Engine recovers and daemon notifies gateway -> capabilities and epoch update.
	eng.mu.Lock()
	eng.delay = 0
	eng.err = nil
	eng.status = engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true, ToolGraph: true}}
	eng.mu.Unlock()

	srv.NotifyEngineStatus(true, "")

	deadline := time.Now().Add(2 * time.Second)
	var second map[string]any
	for time.Now().Before(deadline) {
		second = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/capabilities", "", http.StatusOK)
		caps, _ := second["capabilities"].(map[string]any)
		if second["engine_ready"] == true && caps["hybrid_recall"] == true {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	caps, _ := second["capabilities"].(map[string]any)
	nextEpoch, _ := second["capabilities_epoch"].(float64)
	if second["engine_ready"] != true || caps["hybrid_recall"] != true || nextEpoch <= initialEpoch {
		t.Fatalf("expected refreshed capabilities and incremented epoch, initial=%v second=%+v", initialEpoch, second)
	}
}

func TestRuntimeMonitorExposesGatewayEnginePhaseStartupErrorAndInboxPause(t *testing.T) {
	store := openTestStore(t)
	eng := &controllableHealthEngine{
		status: engine.HealthStatus{OK: true, Engine: "cognee"},
	}
	state := daemonkit.StateStarting
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{"owner_pid": 100, "state": state}
		},
	})

	// 1. Starting phase.
	mon := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
	if mon["gateway_ok"] != true || mon["engine_ok"] != false || mon["engine_phase"] != "starting" || mon["state"] != "starting" {
		t.Fatalf("unexpected starting monitor payload: %+v", mon)
	}
	inbox, _ := mon["inbox"].(map[string]any)
	if inbox["extraction_paused"] != true || inbox["pause_reason"] != "engine_starting" {
		t.Fatalf("expected extraction_paused=true/engine_starting, got %+v", inbox)
	}
	if _, ok := inbox["awaiting_publish"]; !ok {
		t.Fatalf("missing awaiting_publish in monitor inbox: %+v", inbox)
	}
	if _, ok := inbox["publish_failed"]; !ok {
		t.Fatalf("missing publish_failed in monitor inbox: %+v", inbox)
	}

	// 2. Startup engine failure recorded while exited.
	state = daemonkit.StateExited
	srv.RecordStartupEngineFailure(context.Background(), errors.New("native_boot_failed"))

	mon = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
	if mon["gateway_ok"] != true || mon["engine_ok"] != false || mon["engine_phase"] != "exited" || mon["state"] != "exited" {
		t.Fatalf("unexpected exited monitor payload: %+v", mon)
	}
	if mon["startup_error"] != "native_boot_failed" {
		t.Fatalf("expected startup_error=native_boot_failed, got %+v", mon["startup_error"])
	}
	inbox, _ = mon["inbox"].(map[string]any)
	if inbox["extraction_paused"] != true || inbox["pause_reason"] != "native_boot_failed" {
		t.Fatalf("expected extraction_paused with startup_error reason, got %+v", inbox)
	}
}

func TestHealthEndpointBoundedWaitNotStalledBySlowProbe(t *testing.T) {
	store := openTestStore(t)
	eng := &controllableHealthEngine{
		delay:  2 * time.Second,
		status: engine.HealthStatus{OK: false},
		err:    errors.New("slow engine"),
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{"owner_pid": 54321}
		},
	})

	started := time.Now()
	body := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	elapsed := time.Since(started)
	if elapsed > 400*time.Millisecond {
		t.Fatalf("/api/health stalled for %s waiting on slow probe", elapsed)
	}
	if body["gateway_ok"] != true || body["owner_pid"] != float64(54321) {
		t.Fatalf("unexpected bounded /api/health response: %+v", body)
	}
}

func TestStartupPrepareErrorSurvivesEngineHealthRecovery(t *testing.T) {
	store := openTestStore(t)
	eng := &controllableHealthEngine{
		status: engine.HealthStatus{OK: true, Engine: "cognee"},
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
	})

	srv.RecordStartupPrepareFailure(context.Background(), errors.New("initial catalog projection failed"))
	srv.NotifyEngineStatus(true, "")

	mon := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
	if mon["startup_error"] != "initial catalog projection failed" {
		t.Fatalf("engine health recovery must not clear startupPrepareErr: %+v", mon)
	}
	srv.ClearStartupPrepareFailure()
	mon = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
	if mon["startup_error"] == "initial catalog projection failed" {
		t.Fatalf("ClearStartupPrepareFailure did not clear prepare error: %+v", mon)
	}
}

func TestRuntimeMonitorReportsInProcessTimeoutDuringWork(t *testing.T) {
	eng := &controllableHealthEngine{status: engine.HealthStatus{OK: true}}
	s, _, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	s.inbox.active.Store(true)
	defer s.inbox.active.Store(false)
	monitor := func() map[string]any {
		return manageJSON[map[string]any](t, s, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
	}
	requireJSONFields(t, monitor(), map[string]any{"state": "ready", "engine_ok": true})
	eng.mu.Lock()
	eng.err = context.DeadlineExceeded
	eng.mu.Unlock()
	requireJSONFields(t, monitor(), map[string]any{
		"state": "degraded", "engine_ok": false, "status_summary": "提炼服务连接超时",
	})
	eng.mu.Lock()
	eng.err = nil
	eng.mu.Unlock()
	requireJSONFields(t, monitor(), map[string]any{"state": "ready", "engine_ok": true})
}

func TestRuntimeMonitorEventTimes(t *testing.T) {
	var e *monitorTestEngine
	var service daemonkit.ServiceStatus
	s, _, _ := testServer(t, func(cfg *Config) {
		e = &monitorTestEngine{MemoryEngine: cfg.Engine, err: context.DeadlineExceeded}
		cfg.Engine = e
		cfg.DaemonStatus = func(context.Context) map[string]any {
			return map[string]any{"services": []daemonkit.ServiceStatus{service}}
		}
	})
	probe := func() map[string]any {
		return manageJSON[map[string]any](t, s, "GET", "/api/runtime/monitor?include_logs=1", "", 200)
	}
	first := probe()
	if first["state"] != "degraded" || first["last_ok_at_iso"] != "" || first["last_error_at"] != first["checked_at_iso"] ||
		!strings.Contains(fmt.Sprint(first["status_summary"]), "超时") || first["next_action"] == "" {
		t.Fatal(first)
	}
	e.err = nil
	healthy := probe()
	if healthy["state"] != "ready" || healthy["last_ok_at_iso"] != healthy["checked_at_iso"] || healthy["last_error_at"] != first["last_error_at"] {
		t.Fatal(healthy)
	}
	service = daemonkit.ServiceStatus{Role: "native-engine", State: daemonkit.StateExited, TailLines: []string{"error with Bearer test-private-token"}}
	got := probe()
	if got["state"] != "ready" || got["last_error_at"] != first["last_error_at"] || got["log_tail"] != nil ||
		!strings.Contains(fmt.Sprint(got["daemon"]), "[REDACTED]") || strings.Contains(fmt.Sprint(got), "test-private-token") {
		t.Fatal(got)
	}
}
