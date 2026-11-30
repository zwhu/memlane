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
		{Role: "cognee-engine", PID: 4242, State: daemonkit.StateStarting},
	}
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			statusMu.Lock()
			defer statusMu.Unlock()
			return map[string]any{"owner_pid": 100, "phase": "starting", "state": daemonkit.StateStarting, "services": currentServices}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Engine starting -> fast non-blocking response with gateway_ok=true, engine_ok=false, status=starting.
	body := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/api/health", "", http.StatusOK))
	if body["gateway_ok"] != true || body["gateway_ready"] != true || body["engine_ok"] != false || body["engine_ready"] != false || body["status"] != "starting" || body["ok"] != false {
		t.Fatalf("unexpected starting /api/health: %+v", body)
	}

	// 2. Engine exited -> status=exited with engine_error, no probe required.
	now := time.Now().UTC()
	statusMu.Lock()
	currentServices = []daemonkit.ServiceStatus{
		{Role: "cognee-engine", PID: 4242, State: daemonkit.StateExited, ExitedAt: &now, LastError: "python exited status 1"},
	}
	statusMu.Unlock()
	body = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/api/health", "", http.StatusOK))
	if body["gateway_ok"] != true || body["engine_ok"] != false || body["status"] != "exited" || body["engine_error"] == nil {
		t.Fatalf("unexpected exited /api/health: %+v", body)
	}

	// 3. Engine ready -> ok=true, gateway_ok=true, engine_ok=true, status=ready.
	statusMu.Lock()
	currentServices = []daemonkit.ServiceStatus{
		{Role: "cognee-engine", PID: 4242, State: daemonkit.StateReady},
	}
	statusMu.Unlock()
	body = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/api/health", "", http.StatusOK))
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
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Must not block 3 seconds waiting on a slow/unready engine.
	started := time.Now()
	first := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/capabilities", "", http.StatusOK))
	elapsed := time.Since(started)
	if elapsed > 300*time.Millisecond {
		t.Fatalf("/v1/capabilities blocked for %s (budget <300ms)", elapsed)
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
		second = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/capabilities", "", http.StatusOK))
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
		{Role: "cognee-engine", PID: 9001, State: daemonkit.StateStarting},
	}
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			statusMu.Lock()
			defer statusMu.Unlock()
			return map[string]any{"owner_pid": 100, "phase": "starting", "state": daemonkit.StateStarting, "services": currentServices}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Starting phase.
	mon := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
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
		{Role: "cognee-engine", PID: 9001, State: daemonkit.StateExited, ExitedAt: &now, LastError: "cognee_boot_failed"},
	}
	statusMu.Unlock()
	srv.RecordStartupEngineFailure(context.Background(), errors.New("cognee_boot_failed"))

	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["gateway_ok"] != true || mon["engine_ok"] != false || mon["engine_phase"] != "exited" || mon["state"] != "exited" {
		t.Fatalf("unexpected exited monitor payload: %+v", mon)
	}
	if mon["startup_error"] != "cognee_boot_failed" {
		t.Fatalf("expected startup_error=cognee_boot_failed, got %+v", mon["startup_error"])
	}
	inbox, _ = mon["inbox"].(map[string]any)
	if inbox["extraction_paused"] != true || inbox["pause_reason"] != "cognee_boot_failed" {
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
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{"owner_pid": 54321}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	body := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/api/health", "", http.StatusOK))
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
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv.RecordStartupPrepareFailure(context.Background(), errors.New("initial catalog projection failed"))
	srv.NotifyEngineStatus(true, "")

	mon := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["startup_error"] != "initial catalog projection failed" {
		t.Fatalf("engine health recovery must not clear startupPrepareErr: %+v", mon)
	}
	srv.ClearStartupPrepareFailure()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["startup_error"] == "initial catalog projection failed" {
		t.Fatalf("ClearStartupPrepareFailure did not clear prepare error: %+v", mon)
	}
}

func TestManagedEngineGateHoldsInboxPendingUntilReady(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ws := t.TempDir()
	proj := domain.Project{ID: "p-gate", Name: "Gate", DatasetID: "11111111-1111-4111-8111-111111111111", Aliases: []string{ws}, AutoCapture: true}
	if err := store.UpsertProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID:          "gate-item-1",
		ProjectID:   proj.ID,
		DatasetID:   proj.DatasetID,
		AgentID:     "codex",
		SessionID:   "gate-s1",
		MessageID:   "gate-m1",
		Kind:        string(engine.IngestKindCaptureQA),
		CaptureKey:  "gate-k1",
		PayloadJSON: `{"question":"q","answer":"a"}`,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	eng := &controllableHealthEngine{status: engine.HealthStatus{OK: true, Engine: "cognee"}}
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv.SetManagedEngineGate(false)
	worked, err := srv.Inbox().ProcessOnce(ctx)
	if err != nil || worked {
		t.Fatalf("expected gated ProcessOnce to skip claim, worked=%v err=%v", worked, err)
	}
	got, err := store.GetInboxItem(ctx, item.ID)
	if err != nil || got.Status != "pending" {
		t.Fatalf("expected item to remain pending while gated, got %+v err=%v", got, err)
	}
}

func TestRuntimeMonitorBusyEngineTimeoutGraceAndExpiry(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ws := t.TempDir()
	proj := domain.Project{ID: "p-busy", Name: "Busy", DatasetID: "22222222-2222-4222-8222-222222222222", Aliases: []string{ws}, AutoCapture: true}
	if err := store.UpsertProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	eng := &controllableHealthEngine{
		status: engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}},
	}
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: testManagement,
		DaemonStatus: func(context.Context) map[string]any {
			return map[string]any{
				"owner_pid": 100,
				"phase":     "ready",
				"state":     daemonkit.StateReady,
				"services": []daemonkit.ServiceStatus{
					{Role: "cognee-engine", PID: 4242, State: daemonkit.StateReady},
				},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.monitorHistory.mu.Lock()
	srv.monitorHistory.busyTimeoutGrace = 250 * time.Millisecond
	srv.monitorHistory.mu.Unlock()

	// 1. Prime healthy snapshot.
	mon := decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "ready" || mon["engine_ok"] != true {
		t.Fatalf("expected initial ready monitor, got %+v", mon)
	}

	// 2. Idle engine timeout must still surface degraded immediately.
	eng.mu.Lock()
	eng.status = engine.HealthStatus{OK: false}
	eng.err = &engine.EngineError{Code: "engine_timeout", Message: "engine request timed out", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "degraded" || mon["engine_ok"] != false || mon["status_summary"] != "提炼服务连接超时" {
		t.Fatalf("idle engine timeout must flip degraded immediately, got %+v", mon)
	}

	// 3. Recover healthy, then mark active extraction work in flight.
	eng.mu.Lock()
	eng.status = engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}}
	eng.err = nil
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "ready" || mon["engine_ok"] != true {
		t.Fatalf("expected recovery to ready, got %+v", mon)
	}

	srv.inbox.markExtractActive(proj.DatasetID)
	defer srv.inbox.releaseExtract(proj.DatasetID)

	// 4. Transient timeout while alive & actively extracting stays ready within grace window.
	eng.mu.Lock()
	eng.status = engine.HealthStatus{OK: false}
	eng.err = &engine.EngineError{Code: "engine_timeout", Message: "engine request timed out", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "ready" || mon["engine_ok"] != true || mon["last_error"] != "" {
		t.Fatalf("transient busy timeout should stay ready within grace, got %+v", mon)
	}
	if mon["status_summary"] != "记忆引擎正在处理提炼任务，运行正常" {
		t.Fatalf("expected busy-healthy summary, got %q", mon["status_summary"])
	}

	// 5. Non-timeout connection failure while busy still flips degraded immediately, and a
	// follow-up timeout MUST NOT resurrect the degraded snapshot back to ready.
	eng.mu.Lock()
	eng.err = errors.New("dial tcp 127.0.0.1:18171: connection refused")
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "degraded" || mon["engine_ok"] != false {
		t.Fatalf("non-timeout error while busy must degrade immediately, got %+v", mon)
	}
	eng.mu.Lock()
	eng.err = &engine.EngineError{Code: "engine_timeout", Message: "engine request timed out", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "degraded" || mon["engine_ok"] != false {
		t.Fatalf("timeout after non-timeout degradation must NOT resurrect ready, got %+v", mon)
	}

	// 6. Recover, then verify sustained timeout beyond grace window DOES degrade and stays degraded on follow-up timeouts.
	eng.mu.Lock()
	eng.status = engine.HealthStatus{OK: true, Engine: "cognee", Capabilities: engine.Capabilities{HybridRecall: true}}
	eng.err = nil
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "ready" {
		t.Fatalf("expected ready before expiry check, got %+v", mon)
	}

	eng.mu.Lock()
	eng.status = engine.HealthStatus{OK: false}
	eng.err = &engine.EngineError{Code: "engine_timeout", Message: "engine request timed out", Err: errors.Join(engine.ErrUnavailable, context.DeadlineExceeded)}
	eng.mu.Unlock()
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "ready" {
		t.Fatalf("first timeout inside grace should stay ready, got %+v", mon)
	}
	time.Sleep(280 * time.Millisecond)
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "degraded" || mon["engine_ok"] != false || mon["status_summary"] != "提炼服务连接超时" {
		t.Fatalf("sustained timeout past grace window must degrade, got %+v", mon)
	}
	// Immediate follow-up timeout MUST stay degraded (never re-arm a fresh grace window).
	mon = decodeResponse[map[string]any](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))
	if mon["state"] != "degraded" || mon["engine_ok"] != false || mon["status_summary"] != "提炼服务连接超时" {
		t.Fatalf("follow-up timeout after grace expiry must stay degraded, got %+v", mon)
	}
}

func TestRuntimeMonitorReportsLiveTodayKnowledgeCountAndProjectQueues(t *testing.T) {
	srv, store, _ := testServer(t, nil)
	ctx := context.Background()
	now := time.Now()
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1)

	// 1 project knowledge today + 1 common knowledge today = 2 counted.
	// Yesterday knowledge, raw_doc today, and unmanaged dataset today must be excluded.
	seedDoc(t, store, "ds", "today-proj", "knowledge", "code_change", now, -10)
	seedDoc(t, store, "common", "today-common", "common", "experience", now, -20)
	seedDoc(t, store, "ds", "yesterday-proj", "knowledge", "code_change", yesterday, -30)
	seedDoc(t, store, "ds", "today-raw", "raw_doc", "", now, -40)
	seedDoc(t, store, "foreign", "today-foreign", "knowledge", "code_change", now, -50)

	// Seed 1 pending capture_inbox + 1 processing session_flush_job + 1 pending catalog_publish_state.
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO capture_messages(id,project_id,dataset_id,agent_id,session_id,message_id,kind,payload_json,status,attempts,created_at,updated_at)
		VALUES('inb-1','p','ds','agent','s1','m1','capture_qa','{}','pending',0,?,?)`, domain.NowUTCNS(), domain.NowUTCNS()); err != nil {
		t.Fatalf("insert capture_inbox: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO capture_messages(id,project_id,dataset_id,session_id,extract_work_phase,extract_attempts,extract_ready_at,extract_first_queued_at,created_at,updated_at,message_id,kind,extract_target,extract_batch_id)
		VALUES('flush-1','p','ds','s2','claimed',1,?,?,?,?,'m2','capture_qa','session','flush:1')`, domain.NowUTCNS(), domain.NowUTCNS(), domain.NowUTCNS(), domain.NowUTCNS()); err != nil {
		t.Fatalf("insert session_flush_jobs: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO catalog(dataset_id,project_id,publish_phase,publish_updated_at)
		VALUES('ds','p','pending',?)`, domain.NowUTCNS()); err != nil {
		t.Fatalf("insert catalog_publish_state: %v", err)
	}

	mon := decodeResponse[struct {
		Summary struct {
			ProjectsCount       int    `json:"projects_count"`
			TodayDay            string `json:"today_day"`
			TodayKnowledgeCount *int   `json:"today_knowledge_count"`
			ProjectQueues       []struct {
				ProjectID      string `json:"project_id"`
				DatasetID      string `json:"dataset_id"`
				Pending        int    `json:"pending"`
				Processing     int    `json:"processing"`
				Failed         int    `json:"failed"`
				PublishPending int    `json:"publish_pending"`
				PublishFailed  int    `json:"publish_failed"`
			} `json:"project_queues"`
		} `json:"summary"`
	}](t, manage(t, srv, http.MethodGet, "/v1/runtime/monitor", "", http.StatusOK))

	if mon.Summary.TodayDay != today || mon.Summary.TodayKnowledgeCount == nil || *mon.Summary.TodayKnowledgeCount != 2 {
		t.Fatalf("unexpected monitor today summary: day=%q count=%v (want day=%q count=2)", mon.Summary.TodayDay, mon.Summary.TodayKnowledgeCount, today)
	}
	if len(mon.Summary.ProjectQueues) != 1 {
		t.Fatalf("expected 1 project queue summary, got %+v", mon.Summary.ProjectQueues)
	}
	pq := mon.Summary.ProjectQueues[0]
	if pq.ProjectID != "p" || pq.Pending != 1 || pq.Processing != 1 || pq.Failed != 0 || pq.PublishPending != 1 || pq.PublishFailed != 0 {
		t.Fatalf("unexpected monitor project queue counts: %+v", pq)
	}

	// Verify exact parity with /v1/overview/bootstrap day_buckets[today].
	ov := decodeResponse[struct {
		DayBuckets []dayBucket `json:"day_buckets"`
	}](t, manage(t, srv, http.MethodGet, "/v1/overview/bootstrap", "", http.StatusOK))
	ovToday := 0
	for _, b := range ov.DayBuckets {
		if b.Day == today {
			ovToday = b.Count
		}
	}
	if ovToday != *mon.Summary.TodayKnowledgeCount {
		t.Fatalf("monitor today count (%d) != overview day_buckets[%s] (%d)", *mon.Summary.TodayKnowledgeCount, today, ovToday)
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
		return decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/runtime/monitor?include_logs=1", "", 200))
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
	service = daemonkit.ServiceStatus{Role: "cognee-engine", ExitedAt: &exit, TailLines: []string{"error with Bearer test-private-token"}}
	got := probe()
	if got["state"] != "exited" || got["last_error_at"] != exit.Format(time.RFC3339Nano) || got["last_ok_at_iso"] != healthy["last_ok_at_iso"] ||
		!strings.Contains(fmt.Sprint(got["log_tail"]), "[REDACTED]") || strings.Contains(fmt.Sprint(got), "test-private-token") {
		t.Fatal(got)
	}
}
