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

	"github.com/zwhu/memlane/core/domain"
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
	var statusMu sync.Mutex
	currentServices := []daemonkit.ServiceStatus{
		{Role: "native-engine", PID: 4242, State: daemonkit.StateStarting},
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			statusMu.Lock()
			defer statusMu.Unlock()
			return map[string]any{"owner_pid": 100, "phase": "starting", "state": daemonkit.StateStarting, "services": currentServices}
		},
	})

	// 1. Engine starting -> fast non-blocking response with gateway_ok=true, engine_ok=false, status=starting.
	body := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	if body["gateway_ok"] != true || body["gateway_ready"] != true || body["engine_ok"] != false || body["engine_ready"] != false || body["status"] != "starting" || body["ok"] != false {
		t.Fatalf("unexpected starting /api/health: %+v", body)
	}

	// 2. Engine exited -> status=exited with engine_error, no probe required.
	now := time.Now().UTC()
	statusMu.Lock()
	currentServices = []daemonkit.ServiceStatus{
		{Role: "native-engine", PID: 4242, State: daemonkit.StateExited, ExitedAt: &now, LastError: "native engine exited status 1"},
	}
	statusMu.Unlock()
	body = manageJSON[map[string]any](t, srv, http.MethodGet, "/api/health", "", http.StatusOK)
	if body["gateway_ok"] != true || body["engine_ok"] != false || body["status"] != "exited" || body["engine_error"] == nil {
		t.Fatalf("unexpected exited /api/health: %+v", body)
	}

	// 3. Engine ready -> ok=true, gateway_ok=true, engine_ok=true, status=ready.
	statusMu.Lock()
	currentServices = []daemonkit.ServiceStatus{
		{Role: "native-engine", PID: 4242, State: daemonkit.StateReady},
	}
	statusMu.Unlock()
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
	var statusMu sync.Mutex
	currentServices := []daemonkit.ServiceStatus{
		{Role: "native-engine", PID: 9001, State: daemonkit.StateStarting},
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			statusMu.Lock()
			defer statusMu.Unlock()
			return map[string]any{"owner_pid": 100, "phase": "starting", "state": daemonkit.StateStarting, "services": currentServices}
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
	now := time.Now().UTC()
	statusMu.Lock()
	currentServices = []daemonkit.ServiceStatus{
		{Role: "native-engine", PID: 9001, State: daemonkit.StateExited, ExitedAt: &now, LastError: "native_boot_failed"},
	}
	statusMu.Unlock()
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

func TestRuntimeMonitorBusyEngineTimeoutGraceAndExpiry(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ws := t.TempDir()
	proj := domain.Project{ID: "p-busy", Name: "Busy", DatasetID: "22222222-2222-4222-8222-222222222222", Aliases: []string{ws}, AutoCapture: true}
	must(t, store.UpsertProject(ctx, proj))
	eng := &controllableHealthEngine{
		status: engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}},
	}
	srv := newTestGateway(t, Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{
				"owner_pid": 100,
				"phase":     "ready",
				"state":     daemonkit.StateReady,
				"services": []daemonkit.ServiceStatus{
					{Role: "native-engine", PID: 4242, State: daemonkit.StateReady},
				},
			}
		},
	})
	srv.monitorHistory.mu.Lock()
	srv.monitorHistory.busyTimeoutGrace = 250 * time.Millisecond
	srv.monitorHistory.mu.Unlock()

	healthy := engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}}
	timeout := &engine.EngineError{Code: "engine_timeout", Message: "engine request timed out", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	disconnected := errors.New("dial tcp 127.0.0.1:18171: connection refused")
	ready := map[string]any{"state": "ready", "engine_ok": true}
	readyState := map[string]any{"state": "ready"}
	degraded := map[string]any{"state": "degraded", "engine_ok": false}
	degradedTimeout := map[string]any{"state": "degraded", "engine_ok": false, "status_summary": "提炼服务连接超时"}
	busyReady := map[string]any{"state": "ready", "engine_ok": true, "last_error": "", "status_summary": "记忆引擎正在处理提炼任务，运行正常"}

	// Each request updates the same health history so later requests can detect
	// recovery, grace expiry, and an accidental reset of the grace window.
	defer srv.inbox.active.Store(false)
	for _, tc := range []struct {
		name   string
		busy   bool
		fault  error
		delay  time.Duration
		fields map[string]any
	}{
		{"initial", false, nil, 0, ready},
		{"idle timeout", false, timeout, 0, degradedTimeout},
		{"recover while idle", false, nil, 0, ready},
		{"busy within grace", true, timeout, 0, busyReady},
		{"busy disconnected", true, disconnected, 0, degraded},
		{"timeout after disconnect", true, timeout, 0, degraded},
		{"recover while busy", true, nil, 0, readyState},
		{"busy grace restarts after recovery", true, timeout, 0, readyState},
		{"busy grace expires", true, timeout, 280 * time.Millisecond, degradedTimeout},
		{"follow-up timeout stays degraded", true, timeout, 0, degradedTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.inbox.active.Store(tc.busy)
			eng.mu.Lock()
			eng.status, eng.err = engine.HealthStatus{}, tc.fault
			if tc.fault == nil {
				eng.status = healthy
			}
			eng.mu.Unlock()
			time.Sleep(tc.delay)
			mon := manageJSON[map[string]any](t, srv, http.MethodGet, "/api/runtime/monitor", "", http.StatusOK)
			requireJSONFields(t, mon, tc.fields)
		})
	}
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
	exit := time.Now().UTC()
	service = daemonkit.ServiceStatus{Role: "native-engine", ExitedAt: &exit, TailLines: []string{"error with Bearer test-private-token"}}
	got := probe()
	if got["state"] != "exited" || got["last_error_at"] != exit.Format(time.RFC3339Nano) || got["last_ok_at_iso"] != healthy["last_ok_at_iso"] ||
		!strings.Contains(fmt.Sprint(got["log_tail"]), "[REDACTED]") || strings.Contains(fmt.Sprint(got), "test-private-token") {
		t.Fatal(got)
	}
}
