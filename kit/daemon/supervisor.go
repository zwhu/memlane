package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Config configures a Supervisor guarding one store root and its loopback services.
type Config struct {
	StoreRoot               string
	ConfigPath              string
	PhaseOnReady            string
	Endpoints               []string
	OwnerMetadata           json.RawMessage
	LockConfig              LockConfig
	LogRedactor             *LogRedactor
	LogDir                  string
	LogLimitBytes           int64
	MonitorInterval         time.Duration
	DescendantTrackInterval time.Duration
	ReadyPollInterval       time.Duration
	HealthFailureMax        int
	HealthTimeout           time.Duration
	ExternalOwner           bool
	KeepOnTimeout           bool
	OnCrash                 func(ServiceStatus)
}

// SupervisorSnapshot captures the supervisor's aggregate state and child statuses.
type SupervisorSnapshot struct {
	State    ServiceState    `json:"state"`
	OwnerPID int             `json:"owner_pid"`
	Phase    string          `json:"phase"`
	Services []ServiceStatus `json:"services"`
}

// Supervisor owns an exclusive store lock, ordered service groups, log trimming,
// and debounced loopback health monitoring without automatic restarts.
type Supervisor struct {
	cfg Config

	stopMu           sync.Mutex
	mu               sync.Mutex
	owner            *OwnerLock
	ownerPID         int
	ownerStarted     string
	canonicalCfg     string
	phase            string
	state            ServiceState
	order            []*ManagedProcess
	failedSpecs      map[string]ServiceStatus
	descendants      map[int]string
	monitorCancel    context.CancelFunc
	startupCancel    context.CancelFunc
	onEvent          func(ServiceStatus)
	ownerOnlyStarted bool
	servicesStarted  bool
	stopped          bool

	wg       sync.WaitGroup
	exitedCh chan ServiceStatus
}

// New constructs a Supervisor with production-safe defaults.
func New(cfg Config) *Supervisor {
	if cfg.PhaseOnReady == "" {
		cfg.PhaseOnReady = "ready"
	}
	if cfg.LogLimitBytes <= 0 {
		cfg.LogLimitBytes = DefaultLogLimitBytes
	}
	if cfg.MonitorInterval <= 0 {
		cfg.MonitorInterval = time.Second
	}
	if cfg.DescendantTrackInterval <= 0 {
		cfg.DescendantTrackInterval = 10 * time.Second
	}
	if cfg.ReadyPollInterval <= 0 {
		cfg.ReadyPollInterval = 50 * time.Millisecond
	}
	if cfg.HealthFailureMax <= 0 {
		cfg.HealthFailureMax = 3
	}
	if cfg.HealthTimeout <= 0 {
		cfg.HealthTimeout = time.Second
	}
	cfg.Endpoints = slices.Clone(cfg.Endpoints)
	cfg.OwnerMetadata = slices.Clone(cfg.OwnerMetadata)
	return &Supervisor{
		cfg:         cfg,
		state:       StatePending,
		failedSpecs: make(map[string]ServiceStatus),
		descendants: make(map[int]string),
		exitedCh:    make(chan ServiceStatus, 16),
	}
}

// ExternalOwner reports whether ownership is managed by another process.
func (s *Supervisor) ExternalOwner() bool {
	return s.cfg.ExternalOwner
}

// MarkStopping marks the supervisor as stopping before canceling an in-flight Start
// context so KeepOnTimeout cannot preserve a process whose shutdown was requested.
func (s *Supervisor) MarkStopping() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

// Exited returns a buffered notification channel emitting unexpected child exits.
func (s *Supervisor) Exited() <-chan ServiceStatus {
	return s.exitedCh
}

func (s *Supervisor) buildOwnerRecord(phase string) OwnerRecord {
	procs := s.order
	children := make([]int, 0, len(procs))
	serviceChildren := make(map[string]int, len(procs))
	childStartTimes := make(map[string]string, len(procs))
	for _, proc := range procs {
		if !proc.Exited() {
			children = append(children, proc.PID())
		}
		serviceChildren[proc.Spec().Role] = proc.PID()
		if started := proc.StartIdentity(); started != "" {
			childStartTimes[strconv.Itoa(proc.PID())] = started
		}
	}
	observed := make(map[string]string, len(s.descendants))
	for pid, started := range s.descendants {
		observed[strconv.Itoa(pid)] = started
	}
	return OwnerRecord{
		PID:                 s.ownerPID,
		Started:             s.ownerStarted,
		Phase:               phase,
		ConfigPath:          s.canonicalCfg,
		StoreRoot:           s.owner.StoreRoot(),
		Endpoints:           s.cfg.Endpoints,
		Metadata:            s.cfg.OwnerMetadata,
		Children:            children,
		ServiceChildren:     serviceChildren,
		ChildStartTimes:     childStartTimes,
		ObservedDescendants: observed,
	}
}

func (s *Supervisor) refreshDescendants(ctx context.Context, procs []*ManagedProcess, persistOwner bool) {
	if !slices.ContainsFunc(procs, liveService) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	table, err := ProcessTable(probeCtx)
	cancel()
	if err != nil {
		return
	}
	var roots []int
	for _, proc := range procs {
		info, exists := table[proc.PID()]
		if expected := proc.StartIdentity(); liveService(proc) && exists && (expected == "" || info.Started == expected) {
			roots = append(roots, proc.PID())
		}
	}
	if len(roots) == 0 {
		return
	}
	s.mu.Lock()
	changed := TrackDescendantsFromTable(roots, s.descendants, table)
	if changed && persistOwner && !s.stopped {
		_ = s.writeOwnerLocked(s.phase)
	}
	s.mu.Unlock()
}

func liveService(proc *ManagedProcess) bool {
	return proc.PID() > 1 && !proc.Exited()
}

func (s *Supervisor) writeOwnerLocked(phase string) error {
	if s.owner == nil {
		return nil
	}
	return s.owner.WriteRecord(s.buildOwnerRecord(phase))
}

func (s *Supervisor) teardownProcesses(ctx context.Context, procs []*ManagedProcess, errPrefix string) (bool, []error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Capture any detached-PGID grandchildren before killing parent process groups
	// severs PPID ancestry.
	s.refreshDescendants(ctx, procs, false)

	s.mu.Lock()
	descendants := s.descendants
	s.descendants = nil
	s.mu.Unlock()

	deadline, hasDeadline := ctx.Deadline()
	var descReserve time.Duration
	if hasDeadline && len(descendants) > 0 {
		remaining := max(0, time.Until(deadline))
		descReserve = remaining / 4
		if descReserve < 500*time.Millisecond {
			descReserve = remaining / 3
		}
		descReserve = min(descReserve, 3*time.Second)
	}

	var errs []error
	var descGrace, descKillWait time.Duration
	for i := len(procs) - 1; i >= 0; i-- {
		proc := procs[i]
		spec := proc.Spec()
		descGrace = max(descGrace, spec.StopGrace)
		descKillWait = max(descKillWait, spec.KillWait)
		procCtx := ctx
		var procCancel context.CancelFunc
		if hasDeadline {
			if budget := (time.Until(deadline) - descReserve) / time.Duration(i+1); budget > 0 {
				procCtx, procCancel = context.WithTimeout(ctx, budget)
			}
		}
		stopErr := proc.StopGroup(procCtx, spec.StopGrace, spec.KillWait)
		if procCancel != nil {
			procCancel()
		}
		if stopErr != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", errPrefix, spec.Role, stopErr))
		}
	}

	if err := StopTrackedDescendants(ctx, descendants, min(descGrace, 5*time.Second), min(descKillWait, 5*time.Second)); err != nil {
		errs = append(errs, fmt.Errorf("%s descendants: %w", errPrefix, err))
	}
	return len(errs) == 0, errs
}

func validateSupervisorInputs(endpoints []string, specs []ServiceSpec) error {
	for _, origin := range endpoints {
		if origin == "" {
			continue
		}
		if _, err := ValidateLoopbackURL(origin); err != nil {
			return err
		}
	}
	seenRoles := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		if spec.Role == "" {
			return errors.New("service spec requires a role")
		}
		if _, dup := seenRoles[spec.Role]; dup {
			return fmt.Errorf("duplicate service role: %s", spec.Role)
		}
		seenRoles[spec.Role] = struct{}{}
		if spec.BindURL != "" {
			if _, err := ValidateLoopbackURL(spec.BindURL); err != nil {
				return fmt.Errorf("service %s invalid bind_url: %w", spec.Role, err)
			}
		}
		if spec.HealthURL != "" {
			if _, _, _, err := parseLoopbackURL(spec.HealthURL, false); err != nil {
				return fmt.Errorf("service %s invalid health_url: %w", spec.Role, err)
			}
		}
	}
	return nil
}

// StartOwner synchronously acquires the canonical .service-owner flock (unless
// Config.ExternalOwner is set) and persists the initial "starting" owner record
// without launching child processes yet. Call StartServicesAsync afterwards to
// launch and monitor services asynchronously while keeping the owner alive.
func (s *Supervisor) StartOwner(ctx context.Context) error {
	if err := validateSupervisorInputs(s.cfg.Endpoints, nil); err != nil {
		return err
	}
	return s.startOwner(ctx, false)
}

func (s *Supervisor) startOwner(ctx context.Context, synchronous bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	canonical, err := canonicalPathMaybeMissing(s.cfg.ConfigPath)
	if err != nil {
		return err
	}
	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errSupervisorStopping
	}
	if s.state != StatePending {
		return errors.New("supervisor already active")
	}
	s.state = StateStarting
	s.canonicalCfg = canonical
	s.phase = "starting"
	if !s.cfg.ExternalOwner {
		s.owner, err = s.cfg.LockConfig.AcquireOwner(s.cfg.StoreRoot)
		if err == nil {
			s.ownerPID = os.Getpid()
			s.ownerStarted, err = ProcessStartTime(ctx, s.ownerPID)
			if err == nil {
				if err = s.writeOwnerLocked(s.phase); err != nil {
					_ = s.owner.RemoveRecord()
				}
			}
		}
		if err != nil {
			_ = s.owner.Release()
			s.owner = nil
			s.ownerPID = 0
			s.state = StateStopped
			s.stopped = true
			return err
		}
	}
	s.ownerOnlyStarted = !synchronous
	return nil
}

var errSupervisorStopping = errors.New("supervisor stopped during start")

// UpdateOwnerMetadata persists metadata for the currently owned store.
func (s *Supervisor) UpdateOwnerMetadata(metadata json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("supervisor stopped")
	}
	s.cfg.OwnerMetadata = slices.Clone(metadata)
	return s.writeOwnerLocked(s.phase)
}

// StartServicesAsync launches services after StartOwner. Startup failures are
// reported through onEvent, and the owner remains active until Stop.
func (s *Supervisor) StartServicesAsync(ctx context.Context, specs []ServiceSpec, onEvent func(ServiceStatus)) error {
	if err := validateSupervisorInputs(s.cfg.Endpoints, specs); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errSupervisorStopping
	}
	if !s.ownerOnlyStarted {
		return errors.New("StartServicesAsync requires prior StartOwner")
	}
	if s.servicesStarted {
		return errors.New("supervisor services already started")
	}
	s.onEvent = onEvent
	if len(specs) == 0 {
		if err := s.markReadyLocked(); err != nil {
			return err
		}
		s.servicesStarted = true
		s.startMonitorLocked()
		return nil
	}
	startCtx := s.beginStartupLocked(ctx)
	s.wg.Add(1)
	specs = slices.Clone(specs)
	go func() {
		defer s.wg.Done()
		defer s.finishStartup()
		_, _ = s.runStartup(startCtx, specs, true)
	}()
	return nil
}

func (s *Supervisor) emitEvent(status ServiceStatus) {
	s.mu.Lock()
	cb := s.onEvent
	stopped := s.stopped
	s.mu.Unlock()
	if !stopped && cb != nil {
		cb(status)
	}
}

func (s *Supervisor) recordFailedSpec(spec ServiceSpec, err error) ServiceStatus {
	now := time.Now().UTC()
	msg := ""
	if err != nil {
		msg = RedactLogLine(err.Error())
	}
	status := ServiceStatus{
		Role:      spec.Role,
		State:     StateExited,
		StartedAt: now,
		ExitedAt:  &now,
		LastError: msg,
	}
	s.mu.Lock()
	s.failedSpecs[spec.Role] = status
	if !s.stopped {
		s.state = StateExited
	}
	s.mu.Unlock()
	return status
}

func (s *Supervisor) startService(spec ServiceSpec) (*ManagedProcess, error) {
	if spec.LogRedactor == nil {
		spec.LogRedactor = s.cfg.LogRedactor
	}
	if spec.LogLimitBytes <= 0 {
		spec.LogLimitBytes = s.cfg.LogLimitBytes
	}
	if spec.BindURL != "" {
		if err := CheckPortFree(spec.BindURL); err != nil {
			return nil, fmt.Errorf("service %s bind check failed: %w", spec.Role, err)
		}
	}
	proc, err := StartManagedProcess(spec, s.handleUnexpectedExit)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Role, err)
	}
	return proc, nil
}

func (s *Supervisor) waitServiceReady(ctx context.Context, proc *ManagedProcess, spec ServiceSpec) error {
	if spec.ReadyCheck != nil {
		return WaitReady(ctx, proc, spec.ReadyCheck, spec.ReadyTimeout, s.cfg.ReadyPollInterval, spec.AllowCleanExit)
	}
	if spec.HealthURL != "" {
		return WaitHTTPReady(ctx, proc, spec.HealthURL, spec.HealthHeaders, spec.ReadyTimeout)
	}
	return nil
}

func (s *Supervisor) beginStartupLocked(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, s.startupCancel = context.WithCancel(ctx)
	s.servicesStarted = true
	return ctx
}

func (s *Supervisor) finishStartup() {
	s.mu.Lock()
	s.startupCancel()
	s.startupCancel = nil
	s.mu.Unlock()
}

func (s *Supervisor) startMonitorLocked() {
	ctx, cancel := context.WithCancel(context.Background())
	s.monitorCancel = cancel
	s.wg.Add(1)
	go s.runMonitor(ctx)
}

func (s *Supervisor) markReadyLocked() error {
	if err := s.writeOwnerLocked(s.cfg.PhaseOnReady); err != nil {
		return err
	}
	s.phase, s.state = s.cfg.PhaseOnReady, StateReady
	return nil
}

func (s *Supervisor) startupError(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errSupervisorStopping
	}
	return ctx.Err()
}

func (s *Supervisor) launchService(ctx context.Context, spec ServiceSpec) (*ManagedProcess, error) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil, errSupervisorStopping
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	// Stop waits for the process registration even during synchronous startup.
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()

	proc, err := s.startService(spec)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, proc)
	if s.owner == nil && s.ownerPID == 0 {
		s.ownerPID = proc.PID()
	}
	if s.stopped {
		return proc, errSupervisorStopping
	}
	return proc, s.writeOwnerLocked(s.phase)
}

func (s *Supervisor) handleUnrecordedService(proc *ManagedProcess, err error) {
	spec := proc.Spec()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if proc.StopGroup(ctx, spec.StopGrace, spec.KillWait) == nil {
		s.mu.Lock()
		s.order = slices.DeleteFunc(s.order, func(p *ManagedProcess) bool { return p == proc })
		s.mu.Unlock()
	}
	s.emitEvent(s.recordFailedSpec(spec, fmt.Errorf("write owner record for %s: %w", spec.Role, err)))
}

func (s *Supervisor) reportReadinessFailure(proc *ManagedProcess, err error) {
	state := StateExited
	if !proc.Exited() {
		state = StateDegraded
		proc.SetLastError(RedactLogLine(err.Error()))
		proc.SetHealthState(state)
	}
	s.mu.Lock()
	if !s.stopped && s.state != StateExited {
		s.state = state
	}
	s.mu.Unlock()
	s.emitEvent(proc.Status())
}

func (s *Supervisor) runStartup(ctx context.Context, specs []ServiceSpec, asynchronous bool) (keep bool, err error) {
	allReady, anyStarted := true, false
	for _, spec := range specs {
		proc, err := s.launchService(ctx, spec)
		if err != nil {
			if !asynchronous {
				return false, err
			}
			if canceled := s.startupError(ctx); canceled != nil {
				return false, canceled
			}
			allReady = false
			if proc == nil {
				s.emitEvent(s.recordFailedSpec(spec, err))
			} else {
				s.handleUnrecordedService(proc, err)
			}
			continue
		}
		anyStarted = true
		s.emitEvent(proc.Status())
		if err := s.waitServiceReady(ctx, proc, spec); err != nil {
			if !asynchronous {
				s.mu.Lock()
				keep := !s.stopped && s.cfg.KeepOnTimeout && !proc.Exited() &&
					(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
				if keep {
					s.startMonitorLocked()
				}
				s.mu.Unlock()
				return keep, err
			}
			if canceled := s.startupError(ctx); canceled != nil {
				return false, canceled
			}
			allReady = false
			s.reportReadinessFailure(proc, err)
			continue
		}
		proc.SetHealthState(StateReady)
		s.emitEvent(proc.Status())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || (asynchronous && ctx.Err() != nil) {
		return false, errSupervisorStopping
	}
	if allReady {
		if err := s.markReadyLocked(); err != nil && !asynchronous {
			return false, err
		}
	}
	if anyStarted || !asynchronous {
		s.startMonitorLocked()
	}
	return true, nil
}

// Start acquires the owner lock, starts services in order and rolls back startup
// failures unless KeepOnTimeout applies.
func (s *Supervisor) Start(ctx context.Context, specs []ServiceSpec) error {
	if err := validateSupervisorInputs(s.cfg.Endpoints, specs); err != nil {
		return err
	}
	if err := s.startOwner(ctx, true); err != nil {
		return err
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errSupervisorStopping
	}
	startCtx := s.beginStartupLocked(ctx)
	s.mu.Unlock()

	defer s.finishStartup()
	keep, err := s.runStartup(startCtx, specs, false)
	if err != nil && !keep {
		return errors.Join(err, s.stop(context.Background(), "rollback"))
	}
	return err
}

// WaitReady waits until check succeeds while also observing exit of the primary
// supervised process (if any). Useful when retrying readiness after KeepOnTimeout.
func (s *Supervisor) WaitReady(ctx context.Context, check func(context.Context) (bool, error)) error {
	s.mu.Lock()
	var primary *ManagedProcess
	var allowClean bool
	if len(s.order) > 0 {
		primary = s.order[0]
		allowClean = primary.Spec().AllowCleanExit
	}
	pollInterval := s.cfg.ReadyPollInterval
	s.mu.Unlock()

	if err := WaitReady(ctx, primary, check, 0, pollInterval, allowClean); err != nil {
		return err
	}
	s.mu.Lock()
	if !s.stopped && s.state == StateStarting {
		s.state = StateReady
		s.phase = s.cfg.PhaseOnReady
	}
	s.mu.Unlock()
	if primary != nil {
		primary.SetHealthState(StateReady)
	}
	return nil
}

func (s *Supervisor) handleUnexpectedExit(status ServiceStatus) {
	s.mu.Lock()
	stopped := s.stopped
	onCrash := s.cfg.OnCrash
	onEvent := s.onEvent
	if !stopped && (s.state == StateStarting || s.state == StateReady || s.state == StateDegraded) {
		s.state = StateExited
	}
	s.mu.Unlock()

	if stopped {
		return
	}
	select {
	case s.exitedCh <- status:
	default:
	}
	if onEvent != nil {
		onEvent(status)
	}
	if onCrash != nil {
		onCrash(status)
	}
}

func (s *Supervisor) runMonitor(ctx context.Context) {
	defer s.wg.Done()
	client := NewLoopbackClient(s.cfg.HealthTimeout)
	failures := make(map[string]int)

	ticker := time.NewTicker(s.cfg.MonitorInterval)
	defer ticker.Stop()
	var lastDescendantTrack time.Time
	logRedactors := make(map[string]*LogRedactor)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		s.mu.Lock()
		procs := slices.Clone(s.order)
		s.mu.Unlock()

		clear(logRedactors)
		for _, proc := range procs {
			if ctx.Err() != nil {
				return
			}
			spec := proc.Spec()
			if spec.LogPath != "" {
				_ = spec.LogRedactor.TrimServiceLog(spec.LogPath, spec.LogLimitBytes)
				logRedactors[filepath.Clean(spec.LogPath)] = spec.LogRedactor
			}
		}
		if s.cfg.LogDir != "" {
			_ = s.cfg.LogRedactor.trimServiceLogDir(s.cfg.LogDir, s.cfg.LogLimitBytes, logRedactors)
		}
		if s.cfg.StoreRoot != "" {
			storeLogsDir := filepath.Join(s.cfg.StoreRoot, "logs")
			if filepath.Clean(storeLogsDir) != filepath.Clean(s.cfg.LogDir) {
				_ = s.cfg.LogRedactor.trimServiceLogDir(storeLogsDir, s.cfg.LogLimitBytes, logRedactors)
			}
		}
		if len(procs) > 0 && (lastDescendantTrack.IsZero() || time.Since(lastDescendantTrack) >= s.cfg.DescendantTrackInterval) {
			lastDescendantTrack = time.Now()
			s.refreshDescendants(ctx, procs, !s.cfg.ExternalOwner)
		}

		allReady := len(procs) > 0
		for _, proc := range procs {
			if ctx.Err() != nil {
				return
			}
			spec := proc.Spec()
			if proc.Exited() && !spec.AllowCleanExit {
				allReady = false
				continue
			}
			if spec.HealthCheck == nil && spec.HealthURL == "" {
				continue
			}

			var probeErr error
			if spec.HealthCheck != nil {
				probeCtx, cancel := context.WithTimeout(ctx, s.cfg.HealthTimeout)
				probeErr = spec.HealthCheck(probeCtx)
				cancel()
			} else {
				probeErr = probeEndpointOnce(ctx, client, spec.HealthURL, spec.HealthHeaders)
			}
			if ctx.Err() != nil {
				return
			}
			if proc.Exited() && !spec.AllowCleanExit {
				allReady = false
				continue
			}
			if probeErr == nil {
				prevState := proc.Status().State
				failures[spec.Role] = 0
				proc.SetHealthState(StateReady)
				if prevState != StateReady {
					s.emitEvent(proc.Status())
				}
				continue
			}
			allReady = false
			failures[spec.Role]++
			if failures[spec.Role] >= s.cfg.HealthFailureMax {
				prevState := proc.Status().State
				proc.SetLastError(RedactLogLine(probeErr.Error()))
				proc.SetHealthState(StateDegraded)
				if prevState != StateDegraded {
					s.emitEvent(proc.Status())
				}
			}
		}

		if allReady {
			s.mu.Lock()
			if !s.stopped && (s.state == StateStarting || s.state == StateDegraded) {
				_ = s.markReadyLocked()
			}
			s.mu.Unlock()
		}
	}
}

func probeEndpointOnce(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) error {
	_, _, targetURL, err := parseLoopbackURL(rawURL, false)
	if err != nil {
		return err
	}
	return probeHTTP(ctx, client, targetURL, headers)
}

// Stop stops background monitoring, shuts down children in strict reverse startup order,
// and removes the owner receipt only when every process group exits cleanly.
func (s *Supervisor) Stop(ctx context.Context) error {
	return s.stop(ctx, "stop")
}

func (s *Supervisor) stop(ctx context.Context, operation string) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.mu.Lock()
	s.stopped = true
	if s.startupCancel != nil {
		s.startupCancel()
	}
	if s.monitorCancel != nil {
		s.monitorCancel()
		s.monitorCancel = nil
	}
	s.mu.Unlock()
	s.wg.Wait()

	s.mu.Lock()
	procs, lock := s.order, s.owner
	s.order, s.owner = nil, nil
	clear(s.failedSpecs)
	s.phase = ""
	s.mu.Unlock()

	allStopped, errs := s.teardownProcesses(ctx, procs, operation)
	if lock != nil {
		if allStopped {
			errs = append(errs, lock.RemoveRecord())
		}
		errs = append(errs, lock.Release())
	}

	s.mu.Lock()
	s.ownerPID, s.state = 0, StateStopped
	s.mu.Unlock()
	return errors.Join(errs...)
}

// Snapshot returns a defensive view of aggregate supervisor and service state.
func (s *Supervisor) Snapshot() SupervisorSnapshot {
	s.mu.Lock()
	baseState := s.state
	ownerPID := s.ownerPID
	phase := s.phase
	procs := slices.Clone(s.order)
	failed := maps.Clone(s.failedSpecs)
	s.mu.Unlock()

	statuses := make([]ServiceStatus, 0, len(procs)+len(failed))
	aggState := baseState
	anyDegraded := false
	anyExited := false
	for _, proc := range procs {
		st := proc.Status()
		statuses = append(statuses, st)
	}
	statuses = slices.AppendSeq(statuses, maps.Values(failed))
	for _, st := range statuses {
		switch st.State {
		case StateExited:
			anyExited = true
		case StateDegraded:
			anyDegraded = true
		}
	}
	if baseState != StateStopped {
		switch {
		case anyExited:
			aggState = StateExited
		case anyDegraded:
			aggState = StateDegraded
		}
	}
	return SupervisorSnapshot{
		State:    aggState,
		OwnerPID: ownerPID,
		Phase:    phase,
		Services: statuses,
	}
}
