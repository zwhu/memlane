package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type ServiceState string

const (
	StatePending  ServiceState = "pending"
	StateStarting ServiceState = "starting"
	StateReady    ServiceState = "ready"
	StateDegraded ServiceState = "degraded"
	StateStopped  ServiceState = "stopped"
	StateExited   ServiceState = "exited"
)

// ServiceSpec defines one managed background process supervised in its own process group.
type ServiceSpec struct {
	LogRedactor           *LogRedactor
	Role                  string
	Command, Dir, LogPath string
	Args, Env             []string
	LogLimitBytes         int64

	ReadyCheck     func(context.Context) (bool, error)
	HealthCheck    func(context.Context) error
	AllowCleanExit bool
	ReadyTimeout   time.Duration
	StopGrace      time.Duration
	KillWait       time.Duration
}

// ServiceStatus captures an immutable snapshot of a managed process.
type ServiceStatus struct {
	Role      string       `json:"role"`
	PID       int          `json:"pid"`
	State     ServiceState `json:"state"`
	StartedAt time.Time    `json:"started_at"`
	ExitedAt  *time.Time   `json:"exited_at,omitempty"`
	ExitCode  *int         `json:"exit_code,omitempty"`
	Signal    string       `json:"signal,omitempty"`
	TailLines []string     `json:"tail_lines,omitempty"`
	LastError string       `json:"last_error,omitempty"`
}

type SpawnOptions struct {
	Command, Dir, LogPath string
	Args, Env             []string
}

// SpawnDetached starts a new session with private log output. The caller owns Cmd.Wait.
func SpawnDetached(opts SpawnOptions) (*exec.Cmd, error) {
	log, err := OpenPrivateLog(opts.LogPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	// A system limit may prevent raising the soft limit; the launch can still proceed.
	_, _ = EnsureFileDescriptorLimit(DefaultTargetNoFileLimit)
	cmd := exec.Command(opts.Command, opts.Args...)
	cmd.Dir, cmd.Env = opts.Dir, slices.Clone(opts.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func isChannelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func backgroundIfNil(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func positiveOr[T ~int | ~int64](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

// HTTPStatusError reports a non-200 HTTP response from a loopback probe.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("loopback endpoint returned HTTP %d", e.StatusCode)
}

// ExitedBeforeReadyError reports a managed process that exited before readiness succeeded.
type ExitedBeforeReadyError struct {
	Status ServiceStatus
}

func (e *ExitedBeforeReadyError) Error() string {
	msg := fmt.Sprintf("owned service %s exited before readiness", e.Status.Role)
	if e.Status.LastError != "" {
		msg += ": " + e.Status.LastError
	} else if e.Status.Signal != "" {
		msg += ": signal " + e.Status.Signal
	} else if e.Status.ExitCode != nil {
		msg += fmt.Sprintf(": exit status %d", *e.Status.ExitCode)
	}
	return msg
}

func ValidateLoopbackURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("service URL must be an explicit loopback HTTP origin")
	}
	return "http://127.0.0.1:" + parsed.Port(), nil
}

var loopbackProbeTransport = &http.Transport{DisableCompression: true}

func newLoopbackClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: positiveOr(timeout, time.Second), Transport: loopbackProbeTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// LoopbackGetJSON sends a GET request to a validated 127.0.0.1 HTTP origin + endpoint
// and decodes a bounded (<= 2 MiB) JSON object response without following redirects.
func LoopbackGetJSON(ctx context.Context, origin, endpoint string, headers map[string]string, timeout time.Duration) (map[string]any, error) {
	validOrigin, err := ValidateLoopbackURL(origin)
	if err != nil {
		return nil, err
	}
	path, err := url.Parse(endpoint)
	if err != nil || !strings.HasPrefix(endpoint, "/") || strings.HasPrefix(endpoint, "//") ||
		path.IsAbs() || path.Host != "" || path.RawQuery != "" || path.ForceQuery || path.Fragment != "" {
		return nil, errors.New("loopback request requires an absolute path")
	}
	req, err := http.NewRequestWithContext(backgroundIfNil(ctx), http.MethodGet, validOrigin+endpoint, nil)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := newLoopbackClient(timeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	const maxBodyBytes = 2 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBodyBytes {
		return nil, errors.New("loopback JSON response exceeds size limit")
	}
	var result map[string]any
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// WaitReady polls check until it returns (true, nil), a fatal error, context expiry,
// or unexpected exit of proc. If timeout <= 0, wait honors ctx's own deadline directly.
func WaitReady(ctx context.Context, proc *ManagedProcess, check func(context.Context) (bool, error), timeout, pollInterval time.Duration, allowCleanExit bool) error {
	if check == nil {
		return errors.New("readiness check is required")
	}
	pollInterval = positiveOr(pollInterval, 50*time.Millisecond)
	waitCtx := backgroundIfNil(ctx)
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var procDone <-chan struct{}
	if proc != nil {
		procDone = proc.Done()
	}

	checkExited := func() error {
		if !isChannelClosed(procDone) {
			return nil
		}
		st := proc.Status()
		if allowCleanExit && st.ExitCode != nil && *st.ExitCode == 0 && st.Signal == "" {
			procDone = nil
			return nil
		}
		return &ExitedBeforeReadyError{Status: st}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if err := cmp.Or(checkExited(), waitCtx.Err()); err != nil {
			return err
		}
		ready, err := check(waitCtx)
		if err != nil {
			return cmp.Or(checkExited(), waitCtx.Err(), err)
		}
		if ready {
			return cmp.Or(checkExited(), waitCtx.Err())
		}
		select {
		case <-procDone:
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func ProcessGroupExists(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if errors.Is(err, syscall.EPERM) {
		out, err := exec.Command("/bin/ps", "-axo", "pgid=").Output()
		return err != nil || slices.Contains(strings.Fields(string(out)), strconv.Itoa(pid))
	}
	return err == nil
}

type ManagedProcess struct {
	spec                   ServiceSpec
	pid                    int
	startIdentity          string
	done                   chan struct{}
	stopMu, mu             sync.Mutex
	stopping, groupCleared bool
	status                 ServiceStatus
}

func startManagedProcess(spec ServiceSpec) (*ManagedProcess, error) {
	if strings.TrimSpace(spec.Role) == "" || strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("service role and command are required")
	}
	if err := spec.LogRedactor.TrimServiceLog(spec.LogPath, spec.LogLimitBytes); err != nil {
		return nil, err
	}
	startedAt := time.Now().UTC()
	cmd, err := SpawnDetached(SpawnOptions{Command: spec.Command, Args: spec.Args, Dir: spec.Dir, Env: spec.Env, LogPath: spec.LogPath})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pid := cmd.Process.Pid
	start, _ := ProcessStartTime(ctx, pid)
	p := &ManagedProcess{spec: spec, pid: pid, startIdentity: start, done: make(chan struct{}),
		status: ServiceStatus{Role: spec.Role, PID: pid, State: StateStarting, StartedAt: startedAt}}
	go p.reap(cmd)
	return p, nil
}

func (p *ManagedProcess) reap(cmd *exec.Cmd) {
	err := cmd.Wait()
	at := time.Now().UTC()
	tail, _ := p.spec.LogRedactor.ReadLogTail(p.spec.LogPath, 50, 64*1024)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status.ExitedAt, p.status.TailLines = &at, tail
	if state := cmd.ProcessState; state != nil {
		p.status.ExitCode = new(state.ExitCode())
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			p.status.Signal = ws.Signal().String()
		}
	}
	p.status.State = StateStopped
	clean := p.status.ExitCode != nil && *p.status.ExitCode == 0
	if !p.stopping && !(p.spec.AllowCleanExit && clean) {
		p.status.State = StateExited
		if err != nil {
			p.status.LastError = err.Error()
		}
	}
	p.groupCleared = !ProcessGroupExists(p.pid)
	close(p.done)
}

func (p *ManagedProcess) PID() int              { return p.pid }
func (p *ManagedProcess) Done() <-chan struct{} { return p.done }

func (p *ManagedProcess) Status() ServiceStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	status := p.status
	status.TailLines = slices.Clone(status.TailLines)
	if status.ExitedAt != nil {
		status.ExitedAt = new(*status.ExitedAt)
	}
	if status.ExitCode != nil {
		status.ExitCode = new(*status.ExitCode)
	}
	return status
}

func (p *ManagedProcess) setHealth(state ServiceState, message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stopping && !isChannelClosed(p.done) {
		p.status.State, p.status.LastError = state, message
	}
}

func (p *ManagedProcess) groupGone(ctx context.Context) bool {
	if !ProcessGroupExists(p.pid) {
		return true
	}
	if p.startIdentity != "" {
		match, err := boundedStartMatch(ctx, p.pid, p.startIdentity)
		return err == nil && !match
	}
	return false
}

func (p *ManagedProcess) StopGroup(ctx context.Context, grace, kill time.Duration) error {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	p.mu.Lock()
	p.stopping = true
	cleared := p.groupCleared
	p.mu.Unlock()
	ctx = backgroundIfNil(ctx)
	done := func() (bool, error) {
		return cleared || isChannelClosed(p.done) && !ProcessGroupExists(p.pid), nil
	}
	send := func(sig syscall.Signal) error {
		if cleared || isChannelClosed(p.done) && p.groupGone(context.WithoutCancel(ctx)) {
			cleared = true
			return nil
		}
		if err := syscall.Kill(-p.pid, sig); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	if err := terminate(ctx, grace, kill, send, done); err != nil {
		return fmt.Errorf("owned process group %d exit unconfirmed: %w", p.pid, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.groupCleared, p.status.State = true, StateStopped
	return nil
}

type OwnerSessionConfig struct {
	StoreRoot, ConfigPath, PhaseOnReady string
	Endpoints                           []string
	OwnerMetadata                       json.RawMessage
	LockConfig                          LockConfig
	LogDir                              string
	LogLimitBytes                       int64
	LogRedactor                         *LogRedactor
	MonitorInterval                     time.Duration
}

type SupervisorSnapshot struct {
	State    ServiceState    `json:"state"`
	OwnerPID int             `json:"owner_pid"`
	Phase    string          `json:"phase"`
	Services []ServiceStatus `json:"services"`
}

type OwnerSession struct {
	mu     sync.Mutex
	lock   *OwnerLock
	record OwnerRecord
	phase  string
	state  ServiceState
	cancel context.CancelFunc
	done   <-chan struct{}
}

func AcquireOwnerSession(ctx context.Context, cfg OwnerSessionConfig) (*OwnerSession, error) {
	session, err := acquireSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	session.cancel, session.done = monitor(cfg.MonitorInterval, func(context.Context) { trimLogs(cfg, "") })
	return session, nil
}

func validateSessionConfig(cfg OwnerSessionConfig) (string, error) {
	for _, endpoint := range cfg.Endpoints {
		if endpoint != "" {
			if _, err := ValidateLoopbackURL(endpoint); err != nil {
				return "", err
			}
		}
	}
	return canonicalPath(cfg.ConfigPath, true)
}

func acquireSession(ctx context.Context, cfg OwnerSessionConfig) (*OwnerSession, error) {
	path, err := validateSessionConfig(cfg)
	if err != nil {
		return nil, err
	}
	started, err := ProcessStartTime(ctx, os.Getpid())
	if err != nil {
		return nil, err
	}
	lock, err := cfg.LockConfig.AcquireOwner(cfg.StoreRoot)
	if err != nil {
		return nil, err
	}
	rec := OwnerRecord{PID: os.Getpid(), Started: started, Phase: "starting", ConfigPath: path, StoreRoot: lock.StoreRoot(),
		Endpoints: slices.Clone(cfg.Endpoints), Metadata: slices.Clone(cfg.OwnerMetadata)}
	if err := lock.WriteRecord(rec); err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	return &OwnerSession{lock: lock, record: rec, phase: cmp.Or(cfg.PhaseOnReady, "ready"), state: StateStarting}, nil
}

func (s *OwnerSession) MarkReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.record
	rec.Phase = s.phase
	if err := s.lock.WriteRecord(rec); err != nil {
		return err
	}
	s.record, s.state = rec, StateReady
	return nil
}

func (s *OwnerSession) Snapshot() SupervisorSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SupervisorSnapshot{State: s.state, Phase: s.record.Phase, OwnerPID: s.record.PID, Services: []ServiceStatus{}}
}

func (s *OwnerSession) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
	s.record, s.state = OwnerRecord{}, StateStopped
	return errors.Join(s.lock.RemoveRecord(), s.lock.Release())
}

func monitor(interval time.Duration, tick func(context.Context)) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(positiveOr(interval, time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick(ctx)
			}
		}
	}()
	return cancel, done
}

func trimLogs(cfg OwnerSessionConfig, except string) {
	for _, dir := range slices.Compact([]string{filepath.Clean(cfg.LogDir), filepath.Join(cfg.StoreRoot, "logs")}) {
		if filepath.IsAbs(dir) {
			_ = cfg.LogRedactor.TrimServiceLogDir(dir, cfg.LogLimitBytes, except)
		}
	}
}

type Config struct {
	OwnerSessionConfig
	ReadyPollInterval, HealthTimeout time.Duration
	ExternalOwner, KeepOnTimeout     bool
}

type Supervisor struct {
	cfg                        Config
	mu, stopMu                 sync.Mutex
	owner                      *OwnerSession
	proc                       *ManagedProcess
	state                      ServiceState
	cancelStart, cancelMonitor context.CancelFunc
	monitorDone                <-chan struct{}
	stopping                   bool
}

func New(cfg Config) *Supervisor {
	cfg.Endpoints, cfg.OwnerMetadata = slices.Clone(cfg.Endpoints), slices.Clone(cfg.OwnerMetadata)
	cfg.PhaseOnReady = cmp.Or(cfg.PhaseOnReady, "ready")
	return &Supervisor{cfg: cfg, state: StatePending}
}

func (s *Supervisor) MarkStopping() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = true
	if s.cancelStart != nil {
		s.cancelStart()
	}
	if s.cancelMonitor != nil {
		s.cancelMonitor()
	}
}

var errSupervisorStopping = errors.New("supervisor stopped during start")

func (s *Supervisor) Start(ctx context.Context, specs []ServiceSpec) error {
	if len(specs) > 1 {
		return errors.New("supervisor supports one launcher")
	}
	ctx, cancel := context.WithCancel(backgroundIfNil(ctx))
	defer cancel()
	s.mu.Lock()
	if s.stopping || s.state != StatePending {
		s.mu.Unlock()
		return errors.New("supervisor already started or stopping")
	}
	s.state, s.cancelStart = StateStarting, cancel
	err := s.launch(ctx, specs)
	proc := s.proc
	s.mu.Unlock()
	if err == nil && proc != nil && proc.spec.ReadyCheck != nil {
		spec := proc.spec
		err = WaitReady(ctx, proc, spec.ReadyCheck, spec.ReadyTimeout, s.cfg.ReadyPollInterval, spec.AllowCleanExit)
	}
	s.mu.Lock()
	keep := s.cfg.KeepOnTimeout && proc != nil && !isChannelClosed(proc.done) &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
	if s.stopping {
		err = errors.Join(errSupervisorStopping, err)
	} else {
		if err == nil {
			err = s.markReady()
		}
		if err == nil || keep {
			s.watch(proc)
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()
	return errors.Join(err, s.Stop(context.Background()))
}

func (s *Supervisor) launch(ctx context.Context, specs []ServiceSpec) (err error) {
	cfg := s.cfg.OwnerSessionConfig
	if s.cfg.ExternalOwner {
		_, err = validateSessionConfig(cfg)
	} else {
		s.owner, err = acquireSession(ctx, cfg)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil || len(specs) == 0 {
		return err
	}
	spec := specs[0]
	spec.LogRedactor = cmp.Or(spec.LogRedactor, s.cfg.LogRedactor)
	spec.LogLimitBytes = positiveOr(spec.LogLimitBytes, s.cfg.LogLimitBytes)
	s.proc, err = startManagedProcess(spec)
	if err == nil && s.owner != nil {
		s.owner.record.Children = []int{s.proc.pid}
		err = s.owner.lock.WriteRecord(s.owner.record)
	}
	return err
}

func (s *Supervisor) markReady() error {
	if s.owner != nil {
		if err := s.owner.MarkReady(); err != nil {
			return err
		}
	}
	s.state = StateReady
	if s.proc != nil {
		s.proc.setHealth(StateReady, "")
	}
	return nil
}

func (s *Supervisor) WaitReady(ctx context.Context, check func(context.Context) (bool, error)) error {
	s.mu.Lock()
	p := s.proc
	s.mu.Unlock()
	if err := WaitReady(ctx, p, check, 0, s.cfg.ReadyPollInterval, p != nil && p.spec.AllowCleanExit); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopping && s.state == StateStarting {
		return s.markReady()
	}
	return nil
}

func (s *Supervisor) watch(p *ManagedProcess) {
	var failures int
	var logPath string
	if p != nil {
		logPath = filepath.Clean(p.spec.LogPath)
	}
	s.cancelMonitor, s.monitorDone = monitor(s.cfg.MonitorInterval, func(ctx context.Context) {
		trimLogs(s.cfg.OwnerSessionConfig, logPath)
		if p == nil {
			return
		}
		spec := p.spec
		_ = spec.LogRedactor.TrimServiceLog(spec.LogPath, spec.LogLimitBytes)
		if spec.HealthCheck == nil || isChannelClosed(p.done) && !spec.AllowCleanExit {
			return
		}
		probe, cancel := context.WithTimeout(ctx, positiveOr(s.cfg.HealthTimeout, time.Second))
		err := spec.HealthCheck(probe)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			if failures >= 3 {
				p.setHealth(StateDegraded, spec.LogRedactor.RedactLine(err.Error()))
			}
			return
		}
		failures = 0
		p.setHealth(StateReady, "")
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.stopping && s.state == StateStarting {
			_ = s.markReady()
		}
	})
}

func (s *Supervisor) Stop(ctx context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	s.MarkStopping()
	if s.monitorDone != nil {
		<-s.monitorDone
	}
	s.mu.Lock()
	p, owner := s.proc, s.owner
	s.mu.Unlock()
	if p != nil {
		if err := p.StopGroup(ctx, p.spec.StopGrace, p.spec.KillWait); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.proc, s.owner = StateStopped, nil, nil
	if owner != nil {
		return owner.Stop()
	}
	return nil
}

func (s *Supervisor) Snapshot() SupervisorSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := SupervisorSnapshot{State: s.state, Services: []ServiceStatus{}}
	if s.state == StateStarting {
		out.Phase = "starting"
	} else if s.state == StateReady {
		out.Phase = s.cfg.PhaseOnReady
	}
	if s.owner != nil {
		out.OwnerPID = s.owner.record.PID
	}
	if s.proc != nil {
		st := s.proc.Status()
		out.Services = append(out.Services, st)
		out.OwnerPID = cmp.Or(out.OwnerPID, st.PID)
		if st.State == StateExited || st.State == StateDegraded {
			out.State = st.State
		}
	}
	return out
}
