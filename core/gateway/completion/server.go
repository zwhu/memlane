package completion

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/kit/agents/bridge"
)

type Config struct {
	SharedExecutor              *Executor
	Token                       string
	MaxConcurrency, MaxInflight int
	MaxBodyBytes                int64
	IdleTimeout, TurnTimeout    time.Duration
	Gate                        ActiveProfileGate
	Executor                    func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error)
	BridgeOptionsCustomizer     func(*bridge.ExecOptions)
	OnTrace                     func(bridge.TraceEvent)
}

type Server struct {
	exec     *Executor
	admitted *atomic.Int32
	auth     []byte
	mu       sync.Mutex
	listener *loopbackServer
}

type loopbackServer struct {
	server   *http.Server
	stop     context.CancelFunc
	done     chan struct{}
	serveErr error
}

func NewServer(cfg Config) (*Server, error) {
	if len(cfg.Token) < 24 {
		return nil, errors.New("completion token must contain at least 24 bytes")
	}
	exec := cfg.SharedExecutor
	if exec == nil {
		var err error
		exec, err = NewExecutor(ExecutorConfig{
			MaxConcurrency: cfg.MaxConcurrency, MaxInflight: cfg.MaxInflight,
			MaxBodyBytes: cfg.MaxBodyBytes, IdleTimeout: cfg.IdleTimeout, TurnTimeout: cfg.TurnTimeout,
			Gate: cfg.Gate, Executor: cfg.Executor,
			BridgeOptionsCustomizer: cfg.BridgeOptionsCustomizer, OnTrace: cfg.OnTrace,
		})
		if err != nil {
			return nil, err
		}
	}
	return &Server{exec: exec, admitted: &exec.admitted, auth: []byte("Bearer " + cfg.Token)}, nil
}

// These accessors expose the executor's state to the existing server tests.
func (s *Server) currentLimit() int { return s.exec.currentLimit() }

func (s *Server) effectiveLimitFor(active *ActiveProfile) int {
	return s.exec.effectiveLimitFor(active)
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			s.health(w, r)
		case "/v1/chat/completions":
			s.complete(w, r)
		default:
			writeError(w, "not_found", 404)
		}
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method_not_allowed", 405)
		return
	}
	body, err := s.exec.Health(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, 200, body)
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method_not_allowed", 405)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), s.auth) != 1 {
		writeError(w, "unauthorized", 401)
		return
	}
	res, err := s.exec.execute(r.Context(), ExecuteRequest{}, func() ([]byte, error) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.exec.cfg.MaxBodyBytes))
		if err == nil {
			return raw, nil
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, gatewayError("request_body_too_large", 413)
		}
		return nil, gatewayError("invalid_request", 400)
	})
	status, code := 200, "ok"
	if err != nil {
		status, code = failureStatusAndCode(err)
	}
	if err != nil {
		writeFailureHeaders(w, err)
	}
	receipt := writeReceipt(w, res.RequestID, code)
	if err != nil {
		if receipt == "" {
			writeError(w, code, status)
			return
		}
		writeJSON(w, status, map[string]any{"error": map[string]string{
			"code": code, "message": receipt, "type": "completion_error",
		}})
		return
	}
	writeJSON(w, 200, map[string]any{"id": "chatcmpl-" + res.RequestID, "object": "chat.completion", "created": time.Now().Unix(), "model": res.Model,
		"choices": []any{map[string]any{"index": 0, "message": bridge.Message{Role: "assistant", Content: res.Content}, "finish_reason": "stop"}}})
}

// Preserve the request reference across Cognee's error-text scrubber.
func writeReceipt(w http.ResponseWriter, id, code string) string {
	if len(id) != 32 {
		return ""
	}
	parts := make([]string, 0, 8)
	for start := 0; start < len(id); start += 4 {
		parts = append(parts, id[start:start+4])
	}
	receipt := "memlane-bridge " + code + " ref:" + strings.Join(parts, ".")
	w.Header().Set("X-Memlane-Bridge-Request-Id", id)
	w.Header().Set("X-Memlane-Bridge-Receipt", receipt)
	return receipt
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
func writeError(w http.ResponseWriter, code string, status int) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": code, "type": "completion_error"}})
}

func writeFailureHeaders(w http.ResponseWriter, err error) {
	var fault *bridge.BridgeError
	if !errors.As(err, &fault) || fault == nil {
		return
	}
	if bridge.ValidOutputSchemaLocation(fault.SchemaLocation) {
		w.Header().Set("X-Memlane-Output-Schema-Location", fault.SchemaLocation)
	}
	if bridge.ValidDispatchPhase(string(fault.Phase)) {
		w.Header().Set("X-Memlane-Bridge-Phase", string(fault.Phase))
	}
}

func writeFailure(w http.ResponseWriter, err error) {
	writeFailureHeaders(w, err)
	status, code := failureStatusAndCode(err)
	writeError(w, code, status)
}

func (s *Server) start(addr string) (string, *loopbackServer, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return "", nil, errors.New("completion listener requires 127.0.0.1")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", nil, errors.New("completion listener requires a numeric port")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return "", nil, errors.New("completion listener already started")
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return "", nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	instance := &loopbackServer{stop: stop, done: make(chan struct{})}
	instance.server = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	s.listener = instance
	go func() {
		err := instance.server.Serve(ln)
		if !errors.Is(err, http.ErrServerClosed) {
			instance.serveErr = err
		}
		close(instance.done)
	}()
	return ln.Addr().String(), instance, nil
}

func (s *Server) StartLoopback(addr string) (string, error) {
	actual, _, err := s.start(addr)
	return actual, err
}

func (s *Server) ListenAndServeLoopback(ctx context.Context, addr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, instance, err := s.start(addr)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return s.shutdownInstance(timeout, instance)
	case <-instance.done:
		return instance.serveErr
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	instance := s.listener
	s.mu.Unlock()
	if instance == nil {
		return nil
	}
	return s.shutdownInstance(ctx, instance)
}

func (s *Server) shutdownInstance(ctx context.Context, instance *loopbackServer) error {
	instance.stop()
	if err := instance.server.Shutdown(ctx); err != nil {
		return err
	}
	select {
	case <-instance.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	if s.listener == instance {
		s.listener = nil
	}
	s.mu.Unlock()
	return instance.serveErr
}
