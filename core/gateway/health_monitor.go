package gateway

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/engine"
	daemonkit "github.com/zwhu/memlane/kit/daemon"
)

type engineHealth struct {
	engine.HealthStatus
	Error string `json:"error,omitempty"`
}

type runtimeMonitorHistory struct {
	mu                                  sync.Mutex
	lastOK, lastError                   time.Time
	startupEngineErr, startupPrepareErr string
	capabilities                        engine.Capabilities
	engineReady                         bool
	epoch                               int64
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

func (s *Server) NotifyEngineStatus(ok bool, message string) {
	h := &s.monitorHistory
	h.mu.Lock()
	defer h.mu.Unlock()
	h.startupEngineErr = ""
	if !ok {
		h.startupEngineErr = sanitizeError(errors.New(cmp.Or(message, "engine_unavailable")))
	}
}

func (s *Server) RecordStartupEngineFailure(_ context.Context, err error) {
	if err != nil {
		s.NotifyEngineStatus(false, cmp.Or(err.Error(), "engine_startup_failed"))
	}
}

func (s *Server) RecordStartupPrepareFailure(_ context.Context, err error) {
	if err != nil {
		s.setStartupPrepareError(cmp.Or(sanitizeError(err), "gateway_startup_prepare_failed"))
	}
}

func (s *Server) ClearStartupPrepareFailure() { s.setStartupPrepareError("") }

func (s *Server) setStartupPrepareError(message string) {
	h := &s.monitorHistory
	h.mu.Lock()
	defer h.mu.Unlock()
	h.startupPrepareErr = message
}

type runtimeReadiness struct {
	health                                                                         engineHealth
	phase, status, engineError, lastError, startupError, prepareError, pauseReason string
}

func (s *Server) daemonStatus(ctx context.Context) map[string]any {
	if s.cfg.DaemonStatus != nil {
		return s.cfg.DaemonStatus(ctx)
	}
	return nil
}

func (s *Server) readEngine(ctx context.Context, daemon map[string]any) runtimeReadiness {
	h := &s.monitorHistory
	h.mu.Lock()
	startup, prepare := h.startupEngineErr, h.startupPrepareErr
	h.mu.Unlock()
	phase := "ready"
	var health engineHealth
	switch daemon["state"] {
	case daemonkit.StateStarting, "starting":
		phase = "starting"
	case daemonkit.StateExited, "exited":
		phase = "exited"
		health.Error = startup
	default:
		if startup != "" {
			health.Error = startup
		} else {
			probe, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			state, err := s.cfg.Engine.Health(probe)
			if err == nil {
				err = s.store.Reader().PingContext(probe)
			}
			if err == nil {
				err = probe.Err()
			}
			state.OK = state.OK && err == nil
			health = engineHealth{state, sanitizeError(err)}
		}
		if !health.OK {
			phase = "degraded"
		}
	}
	return runtimeReadiness{health: health, phase: phase, status: phase, engineError: health.Error,
		lastError: health.Error, startupError: cmp.Or(startup, prepare), prepareError: prepare, pauseReason: cmp.Or(startup, prepare)}
}

func (s *Server) readiness(ctx context.Context, daemon map[string]any) (runtimeReadiness, error) {
	r := s.readEngine(ctx, daemon)
	if r.phase == "starting" || r.phase == "exited" {
		r.pauseReason = cmp.Or(r.pauseReason, "engine_"+r.phase)
		return r, nil
	}
	pending, err := s.hasPendingGenerationHandoffs(ctx)
	if err != nil {
		return r, err
	}
	switch {
	case pending:
		r.status, r.engineError, r.lastError, r.pauseReason = "degraded", "model_handoff_unknown", "model_handoff_unknown", "handoff_unconfirmed"
	case r.prepareError != "":
		r.status, r.engineError, r.lastError, r.pauseReason = "degraded", "catalog_publish_failed", r.prepareError, r.prepareError
	case !r.health.OK:
		r.lastError = cmp.Or(r.lastError, "engine_unavailable")
	case r.health.Mode == engine.HealthModeSetupReady:
		r.pauseReason = "no_active_profile"
	}
	return r, nil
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
	health := s.readEngine(ctx, s.daemonStatus(ctx)).health
	h := &s.monitorHistory
	h.mu.Lock()
	if h.engineReady != health.OK || !reflect.DeepEqual(h.capabilities, health.Capabilities) {
		h.epoch++
		h.engineReady, h.capabilities = health.OK, health.Capabilities
	}
	epoch := h.epoch
	h.mu.Unlock()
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
		"api_versions":       []string{"v2"},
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

func (s *Server) monitor(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	inbox, err := s.inbox.Summary(ctx, "")
	if writeDomainError(w, err) {
		return
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	pid := os.Getpid()
	daemon := map[string]any{"pid": pid, "uptime_seconds": s.uptime(), "goroutines": runtime.NumGoroutine(), "mem_alloc_bytes": memory.Alloc}
	maps.Copy(daemon, s.daemonStatus(ctx))
	if services, ok := daemon["services"].([]daemonkit.ServiceStatus); ok {
		safe := slices.Clone(services)
		for i := range safe {
			service := &safe[i]
			if service.LastError != "" {
				service.LastError = sanitizeError(errors.New(service.LastError))
			}
			service.TailLines = slices.Clone(service.TailLines)
			for j, line := range service.TailLines {
				service.TailLines[j] = daemonkit.RedactLogLine(line)
			}
		}
		daemon["services"] = safe
	}

	start := time.Now()
	r, err := s.readiness(ctx, daemon)
	if writeDomainError(w, err) {
		return
	}
	checked := time.Now()
	summary, next := "提炼服务运行正常", ""
	switch {
	case r.phase == "starting":
		summary = "记忆引擎启动中，已可正常浏览和采集"
	case r.phase == "exited":
		summary, next = "记忆引擎已退出，服务未自动重启", "请在服务日志中核对退出原因，再手动重启服务。"
	case r.engineError == "model_handoff_unknown":
		summary = "模型交接结果待确认"
	case r.engineError == "catalog_publish_failed":
		summary = "记忆目录发布失败"
	case r.status == "degraded":
		_, summary, next = describeInboxFailure(r.lastError)
	}
	h := &s.monitorHistory
	h.mu.Lock()
	switch r.status {
	case "ready":
		if checked.After(h.lastOK) {
			h.lastOK = checked
		}
	case "degraded", "exited":
		if checked.After(h.lastError) {
			h.lastError = checked
		}
	}
	lastOK, lastError := h.lastOK, h.lastError
	h.mu.Unlock()

	today := checked.Format(time.DateOnly)
	projects, err := s.store.CountRegisteredProjects(ctx)
	if writeDomainError(w, err) {
		return
	}
	knowledge, err := s.store.CountDatedKnowledge(ctx, today)
	if writeDomainError(w, err) {
		return
	}
	queues, err := s.store.MonitorProjectQueues(ctx)
	if writeDomainError(w, err) {
		return
	}
	config, configErr := s.store.GetGenerationConfiguration(ctx)
	modelError := cmp.Or(s.startupModelError(), strings.TrimSpace(config.StartupError))
	r.startupError = cmp.Or(r.startupError, modelError)
	r.pauseReason = cmp.Or(r.pauseReason, modelError)
	if r.pauseReason == "" && configErr == nil && (config.ActiveProfileID == "" || config.ActiveRevision <= 0) {
		r.pauseReason = "no_active_profile"
	}
	resp := map[string]any{
		"ok": r.health.OK, "status": r.status, "state": r.status, "project_queues": queues,
		"gateway_ok": true, "engine_ok": r.health.OK, "engine_phase": r.phase,
		"startup_error": r.startupError, "daemon": daemon, "engine": r.health,
		"owner_pid": cmp.Or(daemon["owner_pid"], any(pid)), "owner_phase": daemon["phase"],
		"processes": map[string]any{"control": map[string]any{"pid": pid, "alive": true}},
		"inbox": struct {
			InboxSummary
			AwaitingPublish  int    `json:"awaiting_publish"`
			PublishFailed    int    `json:"publish_failed"`
			ExtractionPaused bool   `json:"extraction_paused"`
			PauseReason      string `json:"pause_reason,omitempty"`
		}{InboxSummary: inbox, ExtractionPaused: r.pauseReason != "", PauseReason: r.pauseReason},
		"checked_at": monitorUnix(checked), "last_ok_at": monitorUnix(lastOK),
		"latency_ms": float64(checked.Sub(start).Microseconds()) / 1000, "last_error": r.lastError,
		"checked_at_iso": monitorISO(checked), "last_ok_at_iso": monitorISO(lastOK), "last_error_at": monitorISO(lastError),
		"status_summary": summary, "next_action": next, "log_tail": nil,
		"summary": map[string]any{"projects_count": projects, "today_day": today, "today_knowledge_count": knowledge,
			"project_queues": queues, "filtered_count": inbox.FilteredCount, "recent_filtered": inbox.RecentFiltered},
	}
	if r.health.VectorMode != "" {
		resp["vector_mode"] = r.health.VectorMode
	}
	writeJSON(w, 200, resp)
}

func (s *Server) health(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	inbox, err := s.inbox.Summary(ctx, "")
	if writeDomainError(w, err) {
		return
	}
	daemon := s.daemonStatus(ctx)
	r, err := s.readiness(ctx, daemon)
	if writeDomainError(w, err) {
		return
	}
	resp := map[string]any{"ok": r.health.OK, "gateway_ok": true, "gateway_ready": true, "engine_ok": r.health.OK, "engine_ready": r.health.OK,
		"owner_pid": healthOwnerPID(daemon["owner_pid"]), "status": r.status, "uptime_seconds": s.uptime(), "inbox": inbox}
	if r.status == "ready" && r.health.Mode == engine.HealthModeSetupReady {
		resp["setup_required"] = true
	}
	if r.engineError != "" {
		resp["engine_error"] = r.engineError
	}
	writeJSON(w, 200, resp)
}

func healthOwnerPID(owner any) int {
	var pid int
	switch value := owner.(type) {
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
