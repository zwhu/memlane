package gateway

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/engine"
	daemonkit "github.com/zwhu/memlane/kit/daemon"
)

const (
	healthCacheTTL           = 2 * time.Second
	healthFirstWaitLimit     = 50 * time.Millisecond
	engineHealthProbeTimeout = 4 * time.Second
	busyEngineTimeoutGrace   = 30 * time.Second
)

type engineHealth struct {
	engine.HealthStatus
	Error string `json:"error,omitempty"`
}

func (s *Server) probeEngineHealth(ctx context.Context, timeout time.Duration) engineHealth {
	if timeout <= 0 {
		timeout = engineHealthProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state, err := s.cfg.Engine.Health(probeCtx)
	if err == nil {
		err = probeCtx.Err()
	}
	if err != nil {
		state.OK = false
	}
	return engineHealth{state, sanitizeError(err)}
}

func isEngineHealthTimeoutError(errText string) bool {
	lower := strings.ToLower(errText)
	return strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded")
}

func (s *Server) uptime() int64 { return int64(time.Since(s.since) / time.Second) }

// WaitLoopback blocks until ctx is canceled or the loopback HTTP server exits,
// propagating any unexpected listener error.
func (s *Server) WaitLoopback(ctx context.Context) error {
	s.mu.Lock()
	l := s.listener
	s.mu.Unlock()
	if l == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	case <-l.done:
		return l.err
	}
}

type runtimeMonitorHistory struct {
	mu                sync.Mutex
	lastOK, lastError time.Time

	hasSnapshot       bool
	cachedHealth      engineHealth
	cachedAt          time.Time
	busyTimeoutSince  time.Time
	busyTimeoutActive bool
	busyTimeoutGrace  time.Duration
	capabilitiesEpoch int64
	refreshBusyHint   bool
	refreshDone       chan struct{}
	refreshCancel     context.CancelFunc

	startupEngineErr  string
	startupPrepareErr string
}

func (h *runtimeMonitorHistory) effectiveBusyTimeoutGraceLocked() time.Duration {
	if h.busyTimeoutGrace > 0 {
		return h.busyTimeoutGrace
	}
	return busyEngineTimeoutGrace
}

func (h *runtimeMonitorHistory) record(checked, failure time.Time) (lastOK, lastError time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if failure.IsZero() && checked.After(h.lastOK) {
		h.lastOK = checked
	}
	if failure.After(h.lastError) {
		h.lastError = failure
	}
	return h.lastOK, h.lastError
}

func (h *runtimeMonitorHistory) storeSnapshotLocked(next engineHealth, now time.Time) {
	changed := !h.hasSnapshot || h.cachedHealth.OK != next.OK || !reflect.DeepEqual(h.cachedHealth.Capabilities, next.Capabilities)
	if changed && (next.OK || h.hasSnapshot) {
		h.capabilitiesEpoch++
	}
	h.hasSnapshot, h.cachedHealth, h.cachedAt = true, next, now
	h.busyTimeoutSince, h.busyTimeoutActive = time.Time{}, false
	if next.OK {
		h.lastOK = now
		h.startupEngineErr = ""
	}
}

// A busy, supervised engine can briefly time out while processing work.
func (h *runtimeMonitorHistory) applyProbeOutcomeLocked(next engineHealth, daemonReady, busyWork bool, now time.Time) {
	if !next.OK && daemonReady && busyWork && h.cachedHealth.OK && isEngineHealthTimeoutError(next.Error) {
		if h.busyTimeoutSince.IsZero() {
			h.busyTimeoutSince = now
		}
		if now.Sub(h.busyTimeoutSince) < h.effectiveBusyTimeoutGraceLocked() {
			h.cachedHealth.Error = ""
			h.cachedAt, h.busyTimeoutActive = now, true
			return
		}
	}
	h.storeSnapshotLocked(next, now)
}

func (h *runtimeMonitorHistory) snapshot() (health engineHealth, epoch int64, fresh bool, hasSnap bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.hasSnapshot {
		return engineHealth{}, h.capabilitiesEpoch, false, false
	}
	return h.cachedHealth, h.capabilitiesEpoch, time.Since(h.cachedAt) < healthCacheTTL, true
}

func (h *runtimeMonitorHistory) snapshotWithBusy() (health engineHealth, busyGrace bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.hasSnapshot {
		return engineHealth{}, false
	}
	return h.cachedHealth, h.busyTimeoutActive
}

func (h *runtimeMonitorHistory) startupErrors() (engineErr, prepareErr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startupEngineErr, h.startupPrepareErr
}

// NotifyEngineStatus updates readiness and supersedes any probe already in flight.
func (s *Server) NotifyEngineStatus(ok bool, errMsg string) {
	h := &s.monitorHistory
	h.mu.Lock()
	next := h.cachedHealth
	next.OK, next.Error = ok, ""
	if !ok && strings.TrimSpace(errMsg) != "" {
		next.Error = sanitizeError(errors.New(errMsg))
	}
	h.storeSnapshotLocked(next, time.Now())
	if ok {
		h.cachedAt = time.Time{}
	}
	if h.refreshDone != nil {
		h.finishRefreshLocked()
	}
	h.mu.Unlock()

	if ok {
		s.triggerEngineHealthRefresh(engineHealthProbeTimeout)
	}
}

func (h *runtimeMonitorHistory) finishRefreshLocked() {
	h.refreshCancel()
	close(h.refreshDone)
	h.refreshDone, h.refreshCancel, h.refreshBusyHint = nil, nil, false
}

// RecordStartupEngineFailure records an engine startup/reachability failure so
// /api/health and /v1/runtime/monitor expose the exact reason while the gateway stays up.
func (s *Server) RecordStartupEngineFailure(_ context.Context, err error) {
	if err == nil {
		return
	}
	msg := sanitizeError(err)
	if msg == "" {
		msg = "engine_startup_failed"
	}
	s.monitorHistory.mu.Lock()
	s.monitorHistory.startupEngineErr = msg
	s.monitorHistory.mu.Unlock()
	s.NotifyEngineStatus(false, msg)
}

// RecordStartupPrepareFailure records an initial gateway preparation failure
// (such as initial catalog projection failure) separately from engine health
// so subsequent engine health probes cannot erase it until preparation succeeds.
func (s *Server) RecordStartupPrepareFailure(_ context.Context, err error) {
	if err == nil {
		return
	}
	msg := sanitizeError(err)
	if msg == "" {
		msg = "gateway_startup_prepare_failed"
	}
	s.monitorHistory.mu.Lock()
	s.monitorHistory.startupPrepareErr = msg
	s.monitorHistory.mu.Unlock()
}

// ClearStartupPrepareFailure clears any recorded startup preparation error.
func (s *Server) ClearStartupPrepareFailure() {
	s.monitorHistory.mu.Lock()
	s.monitorHistory.startupPrepareErr = ""
	s.monitorHistory.mu.Unlock()
}

func (s *Server) triggerEngineHealthRefresh(timeout time.Duration) <-chan struct{} {
	return s.triggerEngineHealthRefreshWithHint(timeout, false)
}

func (s *Server) triggerEngineHealthRefreshWithHint(timeout time.Duration, busyHint bool) <-chan struct{} {
	h := &s.monitorHistory
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refreshBusyHint = h.refreshBusyHint || busyHint
	if h.refreshDone != nil {
		return h.refreshDone
	}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	h.refreshDone, h.refreshCancel = done, cancel

	go func() {
		next := s.probeEngineHealth(ctx, timeout)
		var daemonReady, busyWork bool
		if !next.OK && isEngineHealthTimeoutError(next.Error) {
			_, phase, _, _ := s.inspectDaemonEngine(ctx)
			daemonReady = phase == "ready"
			busyWork = s.inbox != nil && s.inbox.ActiveWorkCount() > 0
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.refreshDone == done {
			h.applyProbeOutcomeLocked(next, daemonReady, busyWork || h.refreshBusyHint, time.Now())
			h.finishRefreshLocked()
		}
	}()
	return done
}

func (s *Server) probeAndCacheEngineHealth(ctx context.Context, timeout time.Duration, busyHint bool) (engineHealth, bool) {
	done := s.triggerEngineHealthRefreshWithHint(timeout, busyHint)
	select {
	case <-done:
		return s.monitorHistory.snapshotWithBusy()
	case <-ctx.Done():
		return engineHealth{Error: sanitizeError(ctx.Err())}, false
	}
}

func (s *Server) inspectDaemonEngine(ctx context.Context) (map[string]any, string, string, *daemonkit.ServiceStatus) {
	if s.cfg.DaemonStatus == nil {
		return nil, "", "", nil
	}
	daemon := s.cfg.DaemonStatus(ctx)
	services, _ := daemon["services"].([]daemonkit.ServiceStatus)
	for _, service := range services {
		if service.Role != "native-engine" && service.Role != "cognee-engine" {
			continue
		}
		state := service.State
		switch {
		case service.ExitedAt != nil:
			state = daemonkit.StateExited
		case state == daemonkit.StatePending:
			state = daemonkit.StateStarting
		}
		switch state {
		case daemonkit.StateExited, daemonkit.StateStarting, daemonkit.StateDegraded, daemonkit.StateReady:
			message := ""
			if service.LastError != "" {
				message = sanitizeError(errors.New(service.LastError))
			}
			return daemon, string(state), message, &service
		}
	}
	if state := daemon["state"]; state == daemonkit.StateStarting || state == string(daemonkit.StateStarting) {
		return daemon, "starting", "", nil
	}
	return daemon, "", "", nil
}

func resolveOwnerPID(daemon map[string]any) int {
	var pid int
	switch value := daemon["owner_pid"].(type) {
	case int:
		pid = value
	case int64:
		pid = int(value)
	case float64:
		pid = int(value)
	}
	if pid > 0 {
		return pid
	}
	return os.Getpid()
}

func (s *Server) completionHealth(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CompletionHandler == nil {
		writeError(w, http.StatusNotFound, "not_configured", "completion handler is not configured")
		return
	}
	req := r.Clone(r.Context())
	req.RequestURI = ""
	req.URL.Path = "/health"
	req.URL.RawPath = ""
	req.Header.Del("Authorization")
	req.Header.Del("X-Memlane-Management")
	s.cfg.CompletionHandler.ServeHTTP(w, req)
}

func (s *Server) capabilities(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, daemonPhase, _, _ := s.inspectDaemonEngine(ctx)
	health, epoch, fresh, hasSnap := s.monitorHistory.snapshot()
	switch daemonPhase {
	case "starting", "exited":
		health.OK = false
	default:
		if !fresh {
			done := s.triggerEngineHealthRefresh(engineHealthProbeTimeout)
			if !hasSnap {
				timer := time.NewTimer(healthFirstWaitLimit)
				select {
				case <-done:
					health, epoch, _, _ = s.monitorHistory.snapshot()
				case <-timer.C:
				case <-ctx.Done():
				}
				timer.Stop()
			}
		}
	}
	caps := health.Capabilities
	var capabilityResponse any = caps
	if health.OK {
		capabilityResponse = struct {
			engine.Capabilities
			HybridRecall   bool `json:"hybrid_recall"`
			SessionContext bool `json:"session_context"`
			CodeSearch     bool `json:"code_search"`
			FileSync       bool `json:"file_sync"`
		}{caps, caps.HybridRecall, caps.SessionContext, caps.CodeSearch, caps.FileSync}
	}
	writeJSON(w, 200, map[string]any{
		"api_versions":       []string{"v2", "v1"},
		"reading_contract":   "catalog-cursor-v1",
		"capabilities":       capabilityResponse,
		"engine_ready":       health.OK,
		"capabilities_epoch": epoch,
		"features": map[string]bool{
			"catalog_cursor":   true,
			"async_capture":    true,
			"model_controller": s.cfg.Models != nil,
			"local_body":       true,
			"completion":       s.cfg.CompletionHandler != nil,
			"mcp":              s.cfg.MCPHandler != nil,
			"file_sync":        false,
			"profiles":         s.cfg.ProfilesHandler != nil,
		},
	})
}

func monitorUnix(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixMilli()) / 1000
}

func monitorISO(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

type monitorInboxView struct {
	InboxSummary
	AwaitingPublish  int    `json:"awaiting_publish"`
	PublishFailed    int    `json:"publish_failed"`
	ExtractionPaused bool   `json:"extraction_paused"`
	PauseReason      string `json:"pause_reason,omitempty"`
}

func (s *Server) extractionPauseState(ctx context.Context, enginePhase, startupEngineErr, startupPrepareErr string) (paused bool, reason string) {
	if startupEngineErr != "" {
		return true, startupEngineErr
	}
	if startupPrepareErr != "" {
		return true, startupPrepareErr
	}
	if enginePhase == "starting" {
		return true, "engine_starting"
	}
	if enginePhase == "exited" {
		return true, "engine_exited"
	}
	if code := s.startupModelError(); code != "" {
		return true, code
	}
	if state, err := s.store.GetGenerationConfiguration(ctx); err == nil {
		if strings.TrimSpace(state.StartupError) != "" {
			return true, strings.TrimSpace(state.StartupError)
		}
		if state.ActiveProfileID == "" || state.ActiveRevision <= 0 {
			return true, "no_active_profile"
		}
	}
	return false, ""
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Server) monitor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	inbox, err := s.inbox.Summary(ctx, "")
	if writeDomainError(w, err) {
		return
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	daemon := map[string]any{"pid": os.Getpid(), "uptime_seconds": s.uptime(), "goroutines": runtime.NumGoroutine(), "mem_alloc_bytes": memory.Alloc}
	daemonExtra, daemonPhase, svcErr, engineService := s.inspectDaemonEngine(ctx)
	maps.Copy(daemon, daemonExtra)
	started := time.Now()
	var health engineHealth
	var busyGrace bool
	if daemonPhase != "starting" && daemonPhase != "exited" {
		busyHint := inbox.Processing > 0 || (s.inbox != nil && s.inbox.ActiveWorkCount() > 0)
		health, busyGrace = s.probeAndCacheEngineHealth(ctx, engineHealthProbeTimeout, busyHint)
	}
	latency := float64(time.Since(started).Microseconds()) / 1000
	checked := time.Now()

	state, enginePhase, statusSummary := "ready", "ready", "提炼服务运行正常"
	if health.OK && busyGrace {
		statusSummary = "记忆引擎正在处理提炼任务，运行正常"
	}
	var failure time.Time
	var nextAction string
	lastErrorText := health.Error
	startupEngineErr, startupPrepareErr := s.monitorHistory.startupErrors()
	var pauseOverride string

	switch daemonPhase {
	case "starting":
		state, enginePhase = "starting", "starting"
		statusSummary = "记忆引擎启动中，已可正常浏览和采集"
		lastErrorText = ""
	case "exited":
		state, enginePhase, failure = "exited", "exited", checked
		statusSummary = "记忆引擎已退出，服务未自动重启"
		nextAction = "请在服务日志中核对退出原因，再手动重启服务。"
		lastErrorText = firstNonEmptyString(svcErr, startupEngineErr, lastErrorText)
		if engineService != nil && engineService.ExitedAt != nil {
			failure = *engineService.ExitedAt
		}
	default:
		hasPendingHandoffs, err := s.hasPendingGenerationHandoffs(ctx)
		if writeDomainError(w, err) {
			return
		}
		switch {
		case hasPendingHandoffs:
			state, failure = "degraded", checked
			lastErrorText, pauseOverride = "model_handoff_unknown", "handoff_unconfirmed"
			statusSummary = "模型交接结果待确认"
		case startupPrepareErr != "":
			state, failure = "degraded", checked
			lastErrorText = startupPrepareErr
			pauseOverride = startupPrepareErr
			statusSummary = "记忆目录发布失败"
		case !health.OK || startupEngineErr != "":
			state, enginePhase, failure = "degraded", "degraded", checked
			if lastErrorText == "" {
				lastErrorText = firstNonEmptyString(svcErr, startupEngineErr, "engine_unavailable")
			}
			_, statusSummary, nextAction = describeInboxFailure(lastErrorText)
		case health.Mode == engine.HealthModeSetupReady:
			pauseOverride = "no_active_profile"
		}
		if !health.OK {
			enginePhase = "degraded"
		}
	}

	processes := map[string]any{"control": map[string]any{"pid": os.Getpid(), "alive": true}}
	var logTail []string
	if services, ok := daemon["services"].([]daemonkit.ServiceStatus); ok {
		safe := make([]daemonkit.ServiceStatus, len(services))
		for i, service := range services {
			if service.LastError != "" {
				service.LastError = sanitizeError(errors.New(service.LastError))
			}
			service.TailLines = nil
			for _, line := range services[i].TailLines {
				service.TailLines = append(service.TailLines, daemonkit.RedactLogLine(line))
			}
			safe[i] = service
		}
		daemon["services"] = safe
	}
	if engineService != nil {
		processes["official"] = map[string]any{"pid": engineService.PID, "alive": daemonPhase != "exited"}
		if r.URL.Query().Get("include_logs") == "1" {
			for _, line := range engineService.TailLines {
				logTail = append(logTail, daemonkit.RedactLogLine(line))
			}
		}
	}

	lastOK, lastError := s.monitorHistory.record(checked, failure)
	owner := daemon["owner_pid"]
	if owner == nil {
		owner = os.Getpid()
	}
	projects, err := s.store.CountRegisteredProjects(ctx)
	if writeDomainError(w, err) {
		return
	}
	today := checked.Format(time.DateOnly)
	todayKnowledge, err := s.store.CountDatedKnowledge(ctx, today)
	if writeDomainError(w, err) {
		return
	}
	projectQueues, err := s.store.MonitorProjectQueues(ctx)
	if writeDomainError(w, err) {
		return
	}

	startupError := firstNonEmptyString(startupEngineErr, startupPrepareErr, s.startupModelError())
	if startupError == "" {
		if genState, genErr := s.store.GetGenerationConfiguration(ctx); genErr == nil {
			startupError = strings.TrimSpace(genState.StartupError)
		}
	}
	paused, pauseReason := true, pauseOverride
	if pauseOverride == "" {
		paused, pauseReason = s.extractionPauseState(ctx, enginePhase, startupEngineErr, startupPrepareErr)
	}
	inboxView := monitorInboxView{
		InboxSummary: inbox,

		ExtractionPaused: paused,
		PauseReason:      pauseReason,
	}

	resp := map[string]any{
		"ok":             health.OK,
		"status":         state,
		"project_queues": projectQueues,
		"gateway_ok":     true,
		"engine_ok":      health.OK,
		"engine_phase":   enginePhase,
		"startup_error":  startupError,
		"daemon":         daemon,
		"engine":         health,
		"inbox":          inboxView,
		"state":          state,
		"owner_pid":      owner,
		"owner_phase":    daemon["phase"],
		"processes":      processes,
		"checked_at":     monitorUnix(checked),
		"last_ok_at":     monitorUnix(lastOK),
		"latency_ms":     latency,
		"last_error":     lastErrorText,
		"checked_at_iso": monitorISO(checked),
		"last_ok_at_iso": monitorISO(lastOK),
		"last_error_at":  monitorISO(lastError),
		"status_summary": statusSummary,
		"next_action":    nextAction,
		"log_tail":       logTail,
		"summary": map[string]any{
			"projects_count":        projects,
			"today_day":             today,
			"today_knowledge_count": todayKnowledge,
			"project_queues":        projectQueues,
			"filtered_count":        inbox.FilteredCount,
			"recent_filtered":       inbox.RecentFiltered,
		},
	}
	if health.VectorMode != "" {
		resp["vector_mode"] = health.VectorMode
	}
	writeJSON(w, 200, resp)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if !s.management(w, r) {
		return
	}
	inbox, err := s.inbox.Summary(r.Context(), "")
	if writeDomainError(w, err) {
		return
	}
	daemon, phase, serviceErr, _ := s.inspectDaemonEngine(r.Context())
	var health engineHealth
	switch phase {
	case "starting", "exited":
		health.Error = serviceErr
	default:
		ctx, cancel := context.WithTimeout(r.Context(), healthFirstWaitLimit)
		health, _ = s.probeAndCacheEngineHealth(ctx, engineHealthProbeTimeout, false)
		cancel()
		if ctx.Err() == context.DeadlineExceeded {
			health, _, _, _ = s.monitorHistory.snapshot()
		}
		phase = "degraded"
		if health.OK {
			phase = "ready"
		}
	}
	resp := map[string]any{"ok": health.OK, "gateway_ok": true, "gateway_ready": true, "engine_ok": health.OK, "engine_ready": health.OK,
		"owner_pid": resolveOwnerPID(daemon), "status": phase, "uptime_seconds": s.uptime(), "inbox": inbox,
		"setup_required": health.OK && health.Mode == engine.HealthModeSetupReady}
	if health.Error != "" {
		resp["engine_error"] = health.Error
	}
	writeJSON(w, 200, resp)
}
