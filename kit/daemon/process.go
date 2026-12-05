package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ServiceState describes the lifecycle state of a managed process or supervisor.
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
	LogRedactor    *LogRedactor
	Role           string
	Command        string
	Args           []string
	Dir            string
	Env            []string
	LogPath        string
	LogLimitBytes  int64
	BindURL        string
	HealthURL      string
	HealthHeaders  map[string]string
	ReadyCheck     func(context.Context) (bool, error)
	HealthCheck    func(context.Context) error
	AllowCleanExit bool
	ReadyTimeout   time.Duration
	StopGrace      time.Duration
	KillWait       time.Duration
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

func parseLoopbackURL(raw string, requireRootPath bool) (origin string, port string, target string, err error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", err
	}
	portNum, portErr := strconv.Atoi(parsed.Port())
	if portErr != nil || portNum < 1 || portNum > 65535 ||
		parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", "", errors.New("service URL must be an explicit loopback HTTP endpoint")
	}
	if requireRootPath && parsed.Path != "" && parsed.Path != "/" {
		return "", "", "", errors.New("service origin must not carry a path")
	}
	origin = "http://127.0.0.1:" + parsed.Port()
	path := parsed.Path
	if path == "" {
		path = "/"
	}
	return origin, parsed.Port(), origin + path, nil
}

// ValidateLoopbackURL verifies raw is an http://127.0.0.1:<port> origin with no query, userinfo, or sub-path.
func ValidateLoopbackURL(raw string) (string, error) {
	origin, _, _, err := parseLoopbackURL(raw, true)
	return origin, err
}

// CheckPortFree verifies nobody is currently listening on the validated loopback port.
func CheckPortFree(rawURL string) error {
	_, port, _, err := parseLoopbackURL(rawURL, true)
	if err != nil {
		return err
	}
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:"+port)
	if err != nil {
		return err
	}
	return ln.Close()
}

// ManagedProcess owns one child started in a detached session/process group.
type ManagedProcess struct {
	spec          ServiceSpec
	pid           int
	startIdentity string
	done          chan struct{}

	mu           sync.Mutex
	stopping     bool
	exited       bool
	groupCleared bool
	status       ServiceStatus
}

// StartManagedProcess launches spec inside its own macOS session/process group
// with private 0600 log output and a reaper goroutine that never auto-restarts.
func StartManagedProcess(spec ServiceSpec, onUnexpectedExit func(ServiceStatus)) (*ManagedProcess, error) {
	if strings.TrimSpace(spec.Role) == "" {
		return nil, errors.New("service role is required")
	}
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("service command is required")
	}
	if spec.LogPath == "" {
		return nil, errors.New("service log path is required")
	}
	if err := spec.LogRedactor.TrimServiceLog(spec.LogPath, spec.LogLimitBytes); err != nil {
		return nil, err
	}
	_, _ = EnsureFileDescriptorLimit(DefaultTargetNoFileLimit)
	logFile, err := OpenPrivateLog(spec.LogPath)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, slices.Clone(spec.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = logFile, logFile

	startedAt := time.Now().UTC()
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return nil, err
	}

	specCopy := spec
	specCopy.Args = slices.Clone(spec.Args)
	specCopy.Env = slices.Clone(spec.Env)
	startCtx, startCancel := context.WithTimeout(context.Background(), time.Second)
	startIdentity, _ := ProcessStartTime(startCtx, cmd.Process.Pid)
	startCancel()
	proc := &ManagedProcess{
		spec:          specCopy,
		pid:           cmd.Process.Pid,
		startIdentity: startIdentity,
		done:          make(chan struct{}),
		status: ServiceStatus{
			Role:      spec.Role,
			PID:       cmd.Process.Pid,
			State:     StateStarting,
			StartedAt: startedAt,
		},
	}

	go func() {
		waitErr := cmd.Wait()
		exitedAt := time.Now().UTC()

		var exitCodePtr *int
		var signalName string
		if ps := cmd.ProcessState; ps != nil {
			exitCodePtr = new(ps.ExitCode())
			if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				signalName = ws.Signal().String()
			}
		}
		tail, _ := proc.spec.LogRedactor.ReadLogTail(proc.spec.LogPath, 50, 64*1024)

		proc.mu.Lock()
		stoppedByUs := proc.stopping
		cleanAllowed := proc.spec.AllowCleanExit && exitCodePtr != nil && *exitCodePtr == 0 && signalName == ""
		proc.exited = true
		proc.status.State = StateStopped
		if !stoppedByUs && !cleanAllowed {
			proc.status.State = StateExited
			if waitErr != nil {
				proc.status.LastError = waitErr.Error()
			}
		}
		proc.status.ExitedAt, proc.status.ExitCode = &exitedAt, exitCodePtr
		proc.status.Signal, proc.status.TailLines = signalName, tail
		proc.groupCleared = proc.groupCleared || !ProcessGroupExists(proc.pid)
		snapshot := cloneServiceStatus(proc.status)
		proc.mu.Unlock()

		close(proc.done)
		if !stoppedByUs && !cleanAllowed && onUnexpectedExit != nil {
			onUnexpectedExit(snapshot)
		}
	}()

	return proc, nil
}

// ProcessGroupExists reports whether any process remains in process group pid.
func ProcessGroupExists(pid int) bool {
	if pid <= 1 {
		return false
	}
	switch err := syscall.Kill(-pid, 0); {
	case err == nil:
		return true
	case errors.Is(err, syscall.EPERM):
		out, psErr := exec.Command("/bin/ps", "-axo", "pgid=").Output()
		if psErr != nil {
			return true
		}
		return slices.Contains(strings.Fields(string(out)), strconv.Itoa(pid))
	}
	return false
}

func signalProcess(send func(int, syscall.Signal) error, pid int, sig syscall.Signal) error {
	err := send(pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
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

// partitionStopBudget bounds grace + killWait to fit inside ctx's deadline while
// reserving a slice for SIGKILL escalation so SIGTERM never starves SIGKILL.
func partitionStopBudget(ctx context.Context, grace, killWait time.Duration) (time.Duration, time.Duration) {
	grace = positiveOr(grace, 15*time.Second)
	killWait = positiveOr(killWait, 5*time.Second)
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return grace, killWait
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, 0
	}
	if grace+killWait <= remaining {
		return grace, killWait
	}
	effKill := remaining / 3
	if remaining >= 900*time.Millisecond && effKill < 500*time.Millisecond {
		effKill = 500 * time.Millisecond
	}
	effKill = min(effKill, killWait, remaining/2)
	return remaining - effKill, effKill
}

// StopGroup terminates the entire child process group using SIGTERM then SIGKILL,
// respecting ctx's deadline while reserving time for SIGKILL escalation.
func (p *ManagedProcess) StopGroup(ctx context.Context, grace, killWait time.Duration) error {
	if p == nil {
		return nil
	}
	ctx = backgroundIfNil(ctx)

	p.mu.Lock()
	p.stopping = true
	if p.exited {
		p.status.State = StateStopped
	}
	cleared := p.groupCleared
	p.mu.Unlock()

	gone := func() bool { return cleared || (isChannelClosed(p.done) && !ProcessGroupExists(p.pid)) }
	if !cleared && isChannelClosed(p.done) {
		cleared = p.groupGone(ctx)
	}
	if !cleared {
		err := stopInPhases(ctx, grace, killWait, func(sig syscall.Signal) (bool, error) {
			cleared = isChannelClosed(p.done) && p.groupGone(ctx)
			if cleared {
				return true, nil
			}
			err := signalProcess(syscall.Kill, -p.pid, sig)
			if errors.Is(err, syscall.EPERM) && !ProcessGroupExists(p.pid) {
				err = nil
			}
			return false, err
		}, func() (bool, error) { return gone(), nil })
		if err != nil {
			return err
		}
	}
	if !gone() {
		return unconfirmedExit(ctx, "process group", p.pid)
	}
	p.mu.Lock()
	p.groupCleared = true
	p.mu.Unlock()
	return nil
}

func unconfirmedExit(ctx context.Context, target string, pid int) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("owned %s exit unconfirmed: %d: %w", target, pid, err)
	}
	return fmt.Errorf("owned %s exit unconfirmed: %d", target, pid)
}

func (p *ManagedProcess) groupGone(ctx context.Context) bool {
	if !ProcessGroupExists(p.pid) {
		return true
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	table, err := ProcessTable(probeCtx)
	if err != nil {
		return false
	}
	// A different lstart means the original session has already disappeared.
	info, exists := table[p.pid]
	return (exists && p.startIdentity != "" && info.Started != p.startIdentity) || !tableHasGroup(table, p.pid)
}

func tableHasGroup(table map[int]ProcessInfo, pid int) bool {
	for _, info := range table {
		if info.PGID == pid {
			return true
		}
	}
	return false
}

func pollUntil(ctx context.Context, duration, interval time.Duration, check func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if done, err := check(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// stopInPhases reserves time for SIGKILL and still escalates after cancellation.
func stopInPhases(ctx context.Context, grace, killWait time.Duration,
	signal func(syscall.Signal) (bool, error), gone func() (bool, error),
) error {
	wait := func(ctx context.Context, duration time.Duration) bool {
		return pollUntil(ctx, duration, 25*time.Millisecond, func() (bool, error) {
			done, err := gone()
			return done && err == nil, nil
		}) == nil
	}
	grace, killWait = partitionStopBudget(ctx, grace, killWait)
	if grace > 0 && ctx.Err() == nil {
		done, err := signal(syscall.SIGTERM)
		if err != nil || done || wait(ctx, grace) {
			return err
		}
	}
	killCtx := ctx
	if killWait <= 0 || ctx.Err() != nil {
		killCtx, killWait = context.Background(), 250*time.Millisecond
	}
	done, err := signal(syscall.SIGKILL)
	if err == nil && !done {
		wait(killCtx, killWait)
	}
	return err
}

func TrackDescendantsFromTable(roots []int, known map[int]string, table map[int]ProcessInfo) bool {
	if known == nil {
		return false
	}
	changed := false
	for pid, started := range known {
		if pid <= 1 || started == "" || table[pid].Started != started {
			delete(known, pid)
			changed = true
		}
	}
	rootsSet := make(map[int]bool, len(roots))
	for _, pid := range roots {
		if pid > 1 {
			rootsSet[pid] = true
		}
	}
	seen := maps.Clone(rootsSet)
	for added := len(seen) > 0; added; {
		added = false
		for pid, info := range table {
			if pid <= 1 || seen[pid] || (!seen[info.PPID] && !rootsSet[info.PGID]) {
				continue
			}
			seen[pid], added = true, true
			if info.Started != "" && known[pid] != info.Started {
				known[pid], changed = info.Started, true
			}
		}
	}
	return changed
}

// StopTrackedDescendants sends SIGTERM then SIGKILL to previously observed
// descendants whose kernel start identity still matches known.
func StopTrackedDescendants(ctx context.Context, known map[int]string, grace, killWait time.Duration) error {
	return StopTrackedDescendantsWith(ctx, known, grace, killWait, ProcessTable, syscall.Kill)
}

func StopTrackedDescendantsWith(
	ctx context.Context,
	known map[int]string,
	grace, killWait time.Duration,
	tableFn func(context.Context) (map[int]ProcessInfo, error),
	signalFn func(int, syscall.Signal) error,
) error {
	if len(known) == 0 {
		return nil
	}
	ctx = backgroundIfNil(ctx)
	grace = positiveOr(grace, 5*time.Second)
	killWait = positiveOr(killWait, 5*time.Second)
	remaining := maps.Clone(known)
	maps.DeleteFunc(remaining, func(pid int, started string) bool { return pid <= 1 || started == "" })
	probe := func() (bool, error) {
		if len(remaining) == 0 {
			return true, nil
		}
		table, err := probeProcessTable(ctx, tableFn)
		if err != nil {
			return false, err
		}
		maps.DeleteFunc(remaining, func(pid int, started string) bool { return table[pid].Started != started })
		return len(remaining) == 0, nil
	}
	signal := func(sig syscall.Signal) (bool, error) {
		if done, err := probe(); done || err != nil {
			return done, err
		}
		for pid := range remaining {
			if err := signalProcess(signalFn, pid, sig); err != nil && !errors.Is(err, syscall.EPERM) {
				return false, err
			}
		}
		return false, nil
	}
	if err := stopInPhases(ctx, grace, killWait, signal, probe); err != nil {
		return err
	}
	if _, err := probe(); err != nil {
		return err
	}
	for pid := range remaining {
		return unconfirmedExit(ctx, "descendant process", pid)
	}
	return nil
}

func probeProcessTable(ctx context.Context, inspect func(context.Context) (map[int]ProcessInfo, error)) (map[int]ProcessInfo, error) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return inspect(ctx)
}

// PID returns the OS process identifier of the direct child.
func (p *ManagedProcess) PID() int {
	return p.pid
}

// StartIdentity returns the kernel lstart recorded when this child was spawned.
func (p *ManagedProcess) StartIdentity() string {
	if p == nil {
		return ""
	}
	return p.startIdentity
}

// Spec returns a defensive copy of the process specification.
func (p *ManagedProcess) Spec() ServiceSpec {
	return p.spec
}

// Done closes once cmd.Wait completes and status fields are populated.
func (p *ManagedProcess) Done() <-chan struct{} {
	return p.done
}

// Exited reports whether cmd.Wait has already completed.
func (p *ManagedProcess) Exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

// SetHealthState updates health-derived state only while the process is still running.
func (p *ManagedProcess) SetHealthState(state ServiceState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.exited && !p.stopping {
		p.status.State = state
		if state == StateReady {
			p.status.LastError = ""
		}
	}
}

func (p *ManagedProcess) updateHealth(state ServiceState, diagnostic string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited || p.stopping {
		return false
	}
	changed := p.status.State != state
	p.status.State, p.status.LastError = state, diagnostic
	return changed
}

// SetLastError records the most recent diagnostic message if still running.
func (p *ManagedProcess) SetLastError(msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited || p.stopping {
		return
	}
	p.status.LastError = msg
}

// Status returns a deep-copied snapshot of the process status.
func (p *ManagedProcess) Status() ServiceStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneServiceStatus(p.status)
}

func cloneServiceStatus(in ServiceStatus) ServiceStatus {
	out := in
	out.ExitedAt = clonePointer(in.ExitedAt)
	out.ExitCode = clonePointer(in.ExitCode)
	out.TailLines = slices.Clone(in.TailLines)
	return out
}

func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

var loopbackProbeTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}()

// NewLoopbackClient bounds requests, disables proxies and refuses redirects.
func NewLoopbackClient(timeout time.Duration) *http.Client {
	timeout = positiveOr(timeout, time.Second)
	return &http.Client{
		Timeout:   timeout,
		Transport: loopbackProbeTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// LoopbackGetJSON sends a GET request to a validated 127.0.0.1 HTTP origin + endpoint
// and decodes a bounded (<= 2 MiB) JSON object response without following redirects.
func LoopbackGetJSON(ctx context.Context, origin, endpoint string, headers map[string]string, timeout time.Duration) (map[string]any, error) {
	validOrigin, err := ValidateLoopbackURL(origin)
	if err != nil {
		return nil, err
	}
	target := strings.TrimRight(validOrigin, "/") + endpoint
	if _, _, _, err := parseLoopbackURL(target, false); err != nil {
		return nil, err
	}
	resp, err := loopbackGet(ctx, NewLoopbackClient(timeout), target, headers)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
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
	waitCtx := ctx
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
		if err := checkExited(); err != nil {
			return err
		}
		if waitCtx.Err() != nil {
			return waitCtx.Err()
		}
		ready, err := check(waitCtx)
		if err != nil {
			if exitErr := checkExited(); exitErr != nil {
				return exitErr
			}
			if waitCtx.Err() != nil {
				return waitCtx.Err()
			}
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-procDone:
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

// WaitHTTPReady polls a validated loopback HTTP endpoint until HTTP 200 or proc exits.
func WaitHTTPReady(ctx context.Context, proc *ManagedProcess, rawURL string, headers map[string]string, timeout time.Duration) error {
	_, _, targetURL, err := parseLoopbackURL(rawURL, false)
	if err != nil {
		return err
	}
	timeout = positiveOr(timeout, 60*time.Second)
	client := NewLoopbackClient(time.Second)
	err = WaitReady(ctx, proc, func(ctx context.Context) (bool, error) {
		return probeHTTP(ctx, client, targetURL, headers) == nil, nil
	}, timeout, 0, false)
	var exited *ExitedBeforeReadyError
	switch {
	case errors.As(err, &exited):
		return fmt.Errorf("owned service %s exited before readiness", exited.Status.Role)
	case err != nil:
		return fmt.Errorf("service readiness timed out: %s (%w)", targetURL, err)
	default:
		return nil
	}
}

func loopbackGet(ctx context.Context, client *http.Client, target string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return client.Do(req)
}

func probeHTTP(ctx context.Context, client *http.Client, target string, headers map[string]string) error {
	resp, err := loopbackGet(ctx, client, target, headers)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check returned HTTP %d", resp.StatusCode)
	}
	return nil
}
