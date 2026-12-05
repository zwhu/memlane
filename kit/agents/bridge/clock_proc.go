package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/daemon"
)

var errLineLimit = errors.New("process output limit")

type ActivityClock struct {
	mu                  sync.Mutex
	now                 func() time.Duration
	idleTimeout, idleAt time.Duration
	hasHard             bool
	hardAt              time.Duration
	maxWaitStep         time.Duration
	expiredErr          error
}

func NewActivityClock(timeout time.Duration) *ActivityClock {
	return NewExecutionClock(timeout, 0)
}

func NewExecutionClock(idleTimeout, turnTimeout time.Duration) *ActivityClock {
	return newActivityClock(idleTimeout, turnTimeout, nil, 0)
}

func newActivityClock(idleTimeout, turnTimeout time.Duration, now func() time.Duration, maxWaitStep time.Duration) *ActivityClock {
	if now == nil {
		now = elapsedNow
	}
	if maxWaitStep <= 0 {
		maxWaitStep = 10 * time.Second
	}
	start := now()
	return &ActivityClock{
		now: now, idleTimeout: idleTimeout, idleAt: deadlineAfter(start, idleTimeout),
		hasHard: turnTimeout > 0, hardAt: deadlineAfter(start, turnTimeout), maxWaitStep: maxWaitStep,
	}
}

func deadlineAfter(start, timeout time.Duration) time.Duration {
	if timeout > 0 && start > time.Duration(math.MaxInt64)-timeout {
		return time.Duration(math.MaxInt64)
	}
	return start + timeout
}

type executionClockKey struct{}

func WithExecutionClock(ctx context.Context, clock *ActivityClock) context.Context {
	return context.WithValue(ctx, executionClockKey{}, clock)
}

func errorKind(kind string) string {
	if kind == "traex" {
		return "codex"
	}
	return kind
}

func prepareExecution(ctx context.Context, opts ExecOptions, req *ParsedRequest, kind string) (ExecOptions, *ActivityClock, error) {
	if opts.BridgeKind == "" {
		opts.BridgeKind = kind
	}
	if errorKind(opts.BridgeKind) != kind {
		return opts, nil, fault("unsupported_generation_bridge", 400)
	}
	if err := ctx.Err(); err != nil {
		return opts, nil, executionFailure(kind, DispatchPhasePreDispatch, err)
	}
	opts, err := prepareOptions(opts, req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return opts, nil, executionFailure(kind, DispatchPhasePreDispatch, ctxErr)
	}
	if err != nil {
		return opts, nil, err
	}
	clock, _ := ctx.Value(executionClockKey{}).(*ActivityClock)
	if clock == nil {
		clock = NewExecutionClock(opts.IdleTimeout, opts.TurnTimeout)
	}
	return opts, clock, preflightFailure(ctx, clock, kind)
}

func (c *ActivityClock) nextDeadline() (time.Duration, error) {
	if c.hasHard && c.hardAt <= c.idleAt {
		return c.hardAt, ErrTurnTimeout
	}
	return c.idleAt, ErrIdleTimeout
}

func (c *ActivityClock) remainingLocked(now time.Duration) (time.Duration, error) {
	deadline, cause := c.nextDeadline()
	if c.expiredErr == nil && now >= deadline {
		c.expiredErr = cause
	}
	if c.expiredErr != nil {
		return 0, c.expiredErr
	}
	return deadline - now, nil
}

func (c *ActivityClock) Touch()         { c.TryTouch() }
func (c *ActivityClock) TryTouch() bool { return c.renew(nil) }

// Reset changes the idle interval while the clock is live.
func (c *ActivityClock) Reset(timeout time.Duration) { c.renew(&timeout) }

func (c *ActivityClock) renew(timeout *time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, err := c.remainingLocked(now); err != nil {
		return false
	}
	if timeout != nil {
		c.idleTimeout = *timeout
	}
	c.idleAt = deadlineAfter(now, c.idleTimeout)
	return true
}

func (c *ActivityClock) remaining() (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remainingLocked(c.now())
}

func (c *ActivityClock) Remaining() time.Duration {
	remaining, _ := c.remaining()
	return remaining
}

func (c *ActivityClock) Err() error {
	_, err := c.remaining()
	return err
}

func (c *ActivityClock) Expired() bool { return c.Err() != nil }

func (c *ActivityClock) nextWait() (time.Duration, error) {
	remaining, err := c.remaining()
	return min(remaining, c.maxWaitStep), err
}

func (c *ActivityClock) probeClock() *ActivityClock {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	deadline, _ := c.nextDeadline()
	return &ActivityClock{now: c.now, idleAt: min(deadline, deadlineAfter(now, 5*time.Second)), maxWaitStep: c.maxWaitStep}
}

func executionErr(ctx context.Context, clock *ActivityClock) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return clock.Err()
}

func withIdle[T any](ctx context.Context, clock *ActivityClock, operation func() (T, error)) (T, error) {
	return withCancelableIdle(ctx, clock, operation, nil)
}

func withCancelableIdle[T any](ctx context.Context, clock *ActivityClock, operation func() (T, error), interrupt func() bool) (T, error) {
	var zero T
	if err := executionErr(ctx, clock); err != nil {
		return zero, err
	}
	done := make(chan struct{})
	var value T
	var operationErr error
	go func() {
		value, operationErr = operation()
		close(done)
	}()
	if err := waitForDone(ctx, clock, done); err != nil {
		if interrupt != nil && interrupt() {
			<-done
		}
		return zero, err
	}
	return value, operationErr
}

func waitForDone(ctx context.Context, clock *ActivityClock, done <-chan struct{}) error {
	next, err := clock.nextWait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	timer := time.NewTimer(next)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return executionErr(ctx, clock)
		case <-timer.C:
			next, err = clock.nextWait()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			timer.Reset(next)
		}
	}
}

type activityReader struct {
	io.Reader
	clock *ActivityClock
}

func (r activityReader) Read(data []byte) (int, error) {
	n, err := r.Reader.Read(data)
	if n > 0 {
		r.clock.Touch()
	}
	return n, err
}

// ReadLineWithIdle consumes a newline-delimited record. Pass the same buffered
// reader across calls. For chunk-level activity, wrap its underlying reader.
func ReadLineWithIdle(ctx context.Context, reader *bufio.Reader, clock *ActivityClock, maxLineBytes int) ([]byte, error) {
	return readLineWithClock(ctx, reader, clock, maxLineBytes, true)
}

func readLineWithClock(ctx context.Context, reader *bufio.Reader, clock *ActivityClock, maxLineBytes int, touchBytes bool) ([]byte, error) {
	return withIdle(ctx, clock, func() ([]byte, error) {
		var line []byte
		for {
			if err := executionErr(ctx, clock); err != nil {
				return nil, err
			}
			fragment, err := reader.ReadSlice('\n')
			if err := executionErr(ctx, clock); err != nil {
				return nil, err
			}
			if touchBytes && len(fragment) > 0 {
				clock.Touch()
			}
			if len(fragment) > maxLineBytes-len(line) {
				return nil, errLineLimit
			}
			line = append(line, fragment...)
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) && len(line) > 0 {
				err = nil
			}
			return line, err
		}
	})
}

func WriteAllWithIdle(ctx context.Context, writer io.Writer, data []byte, clock *ActivityClock) error {
	interrupt := func() bool {
		if pipe, ok := writer.(*os.File); ok {
			return pipe.SetWriteDeadline(time.Now()) == nil
		}
		if closer, ok := writer.(io.Closer); ok {
			return closer.Close() == nil
		}
		return false
	}
	_, err := withCancelableIdle(ctx, clock, func() (struct{}, error) {
		for len(data) > 0 {
			if err := executionErr(ctx, clock); err != nil {
				return struct{}{}, err
			}
			n, e := writer.Write(data)
			if e != nil {
				return struct{}{}, e
			}
			if n <= 0 || n > len(data) {
				return struct{}{}, io.ErrShortWrite
			}
			data = data[n:]
		}
		return struct{}{}, executionErr(ctx, clock)
	}, interrupt)
	return err
}

// IsolatedProcess owns all three pipes and its session leader. Wait has no
// pipe dependencies because the parent owns the reading ends.
type IsolatedProcess struct {
	PID            int
	Stdin          *os.File
	Stdout         *bufio.Reader
	Clock          *ActivityClock
	stdout, stderr *os.File
	done, drained  chan struct{}
	waitErr        error
	diagnostic     bytes.Buffer
	reapOnce       sync.Once
	reapErr        error
}

func StartIsolatedProcess(ctx context.Context, cmd *exec.Cmd, clock *ActivityClock) (*IsolatedProcess, error) {
	return startIsolatedProcess(ctx, cmd, clock, true)
}

func startIsolatedProcess(ctx context.Context, cmd *exec.Cmd, clock *ActivityClock, stdoutByteActivity bool) (*IsolatedProcess, error) {
	if err := executionErr(ctx, clock); err != nil {
		return nil, err
	}
	var parent [3]*os.File
	for i, target := range []*io.Writer{nil, &cmd.Stdout, &cmd.Stderr} {
		read, write, err := os.Pipe()
		if err != nil {
			for _, pipe := range parent[:i] {
				pipe.Close()
			}
			return nil, err
		}
		if target == nil {
			cmd.Stdin = read
			defer read.Close()
			parent[i] = write
		} else {
			*target = write
			defer write.Close()
			parent[i] = read
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err := executionErr(ctx, clock)
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		for _, pipe := range parent {
			pipe.Close()
		}
		return nil, err
	}
	in, stdout, stderr := parent[0], parent[1], parent[2]

	var reader io.Reader = stdout
	if stdoutByteActivity {
		reader = activityReader{stdout, clock}
	}
	p := &IsolatedProcess{PID: cmd.Process.Pid, Stdin: in, Stdout: bufio.NewReader(reader),
		Clock: clock, stdout: stdout, stderr: stderr, done: make(chan struct{}), drained: make(chan struct{})}
	go func() { p.waitErr = cmd.Wait(); close(p.done) }()
	go func() {
		defer close(p.drained)
		_, _ = io.CopyN(&p.diagnostic, stderr, 16<<10)
		_, _ = io.Copy(io.Discard, stderr)
	}()
	return p, nil
}

func (p *IsolatedProcess) Reap(ctx context.Context, termGrace, killWait time.Duration) error {
	p.reapOnce.Do(func() {
		defer p.stdout.Close()
		defer p.stderr.Close()
		p.Stdin.Close()
		if !p.stopGroup(ctx, syscall.SIGTERM, termGrace) && !p.stopGroup(ctx, syscall.SIGKILL, killWait) {
			p.reapErr = ErrCleanupUnknown
			return
		}
		// Once the group is gone, it has closed the remaining pipe writers.
		select {
		case <-p.drained:
		case <-ctx.Done():
			p.reapErr = ErrCleanupUnknown
		}
	})
	return p.reapErr
}

func (p *IsolatedProcess) stopGroup(ctx context.Context, sig syscall.Signal, wait time.Duration) bool {
	if p.groupReaped() {
		return true
	}
	// Poll even if the group exits between the existence check and the signal.
	_ = syscall.Kill(-p.PID, sig)
	timer := time.NewTimer(max(0, wait))
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !p.groupReaped() {
		select {
		case <-ctx.Done():
			return p.groupReaped()
		case <-timer.C:
			return p.groupReaped()
		case <-ticker.C:
		}
	}
	return true
}

func (p *IsolatedProcess) groupReaped() bool {
	return p.exited() && !daemon.ProcessGroupExists(p.PID)
}

func (p *IsolatedProcess) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *IsolatedProcess) diagnostics() []byte {
	select {
	case <-p.drained:
		return p.diagnostic.Bytes()
	default:
		return nil
	}
}

var secretPattern = regexp.MustCompile(`(?i)(bearer[ \t]+[^\s"'\x60,;]+|sk-[a-z0-9_\-]+|["']?(?:x-api-key|authorization|api[_-]?key|access[_-]?token|refresh[_-]?token|password)["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|(?:Bearer\s+)?[^\s,;]+))`)

func ScrubSecrets(s string) string { return secretPattern.ReplaceAllString(s, "[redacted]") }

type workspace struct {
	root, home, private, task string
	transport                 *transport
	retain                    bool
}

func (w *workspace) close(err *error) bool {
	if w.transport != nil && !w.transport.cleanup(err) {
		w.retain = true
	}
	if !w.retain {
		_ = os.RemoveAll(w.root)
	}
	return !w.retain
}

func createWorkspace(opts ExecOptions, privateName, failure string) (workspace, error) {
	root, err := os.MkdirTemp(opts.WorkspaceRoot, opts.TempPrefix+"-")
	if err != nil {
		return workspace{}, fault(failure, 503)
	}
	w := workspace{root: root, home: filepath.Join(root, "home"), private: filepath.Join(root, privateName), task: filepath.Join(root, "task")}
	for _, path := range []string{w.home, w.private, w.task} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return workspace{}, fault(failure, 503)
		}
	}
	return w, nil
}

func writeWorkspaceFiles(files map[string][]byte) error {
	for path, body := range files {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return err
		}
	}
	return nil
}

var forwardedEnv = []string{"LANG", "LC_ALL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"}

func (w workspace) environment(opts ExecOptions) []string {
	env := []string{"HOME=" + w.home, "TMPDIR=" + w.root, "PATH=" + buildChildPath(opts)}
	for _, key := range forwardedEnv {
		if value := opts.Environ(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	switch opts.BridgeKind {
	case "codex":
		env = append(env, "CODEX_HOME="+w.private)
	case "traex":
		env = append(env, "TRAE_HOME="+w.private, "TRAECLI_HOME="+filepath.Join(w.private, "cli"))
	case "pi":
		env = append(env, "PI_CODING_AGENT_DIR="+w.private, "PI_OFFLINE=1", "PI_TELEMETRY=0")
	}
	return append(env, opts.ProcessingEnvKey+"=1")
}

// buildChildPath keeps the isolated bridge PATH minimal while preserving the
// pre-symlink launcher directory (e.g. nvm/volta/Homebrew bin holding `node`)
// and, for `#!/usr/bin/env <interp>` scripts, the single directory owning that
// interpreter if it is not already reachable in the minimal PATH.
func buildChildPath(opts ExecOptions) string {
	dirs := make([]string, 0, 5)
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if opts.Executable != "" {
		addDir(filepath.Dir(opts.Executable))
	}
	addDir(opts.LauncherDir)
	if interp := envShebangInterpreter(opts.Executable); interp != "" && opts.Environ != nil &&
		findInterpreterDir(interp, append(slices.Clone(dirs), "/usr/bin", "/bin")) == "" {
		dir := findInterpreterDir(interp, filepath.SplitList(opts.Environ("PATH")))
		if dir != "" {
			if resolved, err := filepath.EvalSymlinks(dir); err == nil && filepath.IsAbs(resolved) {
				dir = resolved
			}
			addDir(dir)
		}
	}
	addDir("/usr/bin")
	addDir("/bin")
	return strings.Join(dirs, string(os.PathListSeparator))
}

func envShebangInterpreter(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [256]byte
	n, _ := f.Read(buf[:])
	header := buf[:n]
	if !bytes.HasPrefix(header, []byte("#!")) {
		return ""
	}
	if idx := bytes.IndexByte(header, '\n'); idx >= 0 {
		header = header[:idx]
	}
	fields := strings.Fields(strings.TrimSpace(string(header[2:])))
	if len(fields) < 2 || (fields[0] != "/usr/bin/env" && fields[0] != "/bin/env") {
		return ""
	}
	for _, token := range fields[1:] {
		if strings.HasPrefix(token, "-") || strings.Contains(token, "=") {
			continue
		}
		if strings.ContainsAny(token, "/\\\x00") {
			return ""
		}
		return token
	}
	return ""
}

func isExecutableRegular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func findInterpreterDir(name string, dirs []string) string {
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if filepath.IsAbs(dir) && isExecutableRegular(filepath.Join(dir, name)) {
			return dir
		}
	}
	return ""
}

type transport struct {
	process                              *IsolatedProcess
	kind                                 string
	lineLimit, totalLimit, bytesReceived int
	stdoutByteActivity, issued           bool
}

func (t *transport) read(ctx context.Context, clock *ActivityClock) (map[string]any, error) {
	line, err := readLineWithClock(ctx, t.process.Stdout, clock, t.lineLimit, t.stdoutByteActivity)
	switch {
	case t.kind == "codex" && errors.Is(err, errLineLimit):
		return nil, t.fault("codex_output_limit")
	case t.kind != "codex" && (errors.Is(err, io.EOF) || errors.Is(err, errLineLimit)):
		return nil, t.fault(t.kind + "_transport_closed_or_limit")
	case err != nil:
		return nil, executionFailure(t.kind, t.phase(), err)
	}
	t.bytesReceived += len(line)
	if t.bytesReceived > t.totalLimit {
		return nil, t.fault(t.kind + "_output_limit")
	}
	var row map[string]any
	decodeErr := decode(line, &row)
	if err := t.check(ctx, clock); err != nil {
		return nil, err
	}
	if decodeErr != nil || row == nil {
		return nil, t.fault(t.kind + "_transport_invalid")
	}
	return row, nil
}

func (t *transport) validateOutput(ctx context.Context, clock *ActivityClock, raw string, req *ParsedRequest) (string, error) {
	out, err := ValidateOutput(raw, req.OriginalSchema, req.TransportSchema, MaxBodyBytes)
	if budgetErr := t.check(ctx, clock); budgetErr != nil {
		return "", budgetErr
	}
	if err != nil {
		return "", outputSchemaFault(t.kind+"_schema_failed", err)
	}
	return out, nil
}

func (t *transport) send(ctx context.Context, clock *ActivityClock, row map[string]any, dispatch bool) error {
	encoded, err := json.Marshal(row)
	if err != nil {
		return t.fault(t.kind + "_transport_invalid")
	}
	return t.write(ctx, clock, append(encoded, '\n'), dispatch)
}

func (t *transport) write(ctx context.Context, clock *ActivityClock, payload []byte, dispatch bool) error {
	if err := t.check(ctx, clock); err != nil {
		return err
	}
	if dispatch {
		t.issued = true
	}
	return t.failure(WriteAllWithIdle(ctx, t.process.Stdin, payload, clock))
}

func (t *transport) phase() DispatchPhase {
	if t.issued {
		return DispatchPhaseIssued
	}
	return DispatchPhasePreDispatch
}

func (t *transport) fault(code string) *BridgeError {
	return NewBridgeError(code, 502, t.phase(), nil)
}

func (t *transport) check(ctx context.Context, clock *ActivityClock) error {
	return t.failure(executionErr(ctx, clock))
}

func (t *transport) failure(err error) error {
	if err == nil {
		return nil
	}
	return executionFailure(t.kind, t.phase(), err)
}

func isWatchdogTimeout(err error) bool {
	return errors.Is(err, ErrIdleTimeout) || errors.Is(err, ErrTurnTimeout)
}

func executionFailure(kind string, phase DispatchPhase, err error) *BridgeError {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return NewBridgeError(kind+"_cancelled", 499, phase, err)
	case isWatchdogTimeout(err):
		return NewBridgeError(kind+"_timeout", 504, phase, err)
	default:
		return NewBridgeError(kind+"_transport_closed", 502, phase, nil)
	}
}

func preflightFailure(ctx context.Context, clock *ActivityClock, kind string) error {
	if err := executionErr(ctx, clock); err != nil {
		return executionFailure(kind, DispatchPhasePreDispatch, err)
	}
	return nil
}

func interrupted(err error) bool {
	return isWatchdogTimeout(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (t *transport) interrupt(row map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	payload, err := json.Marshal(row)
	if err != nil {
		return
	}
	_ = t.process.Stdin.SetWriteDeadline(time.Time{})
	_ = WriteAllWithIdle(ctx, t.process.Stdin, append(payload, '\n'), NewActivityClock(2*time.Second))
}

func (t *transport) cleanup(err *error) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	if reapErr := t.process.Reap(ctx, 3*time.Second, 3*time.Second); reapErr != nil {
		phase := DispatchPhaseUnknown
		if t.issued {
			phase = DispatchPhaseIssued
		}
		*err = NewBridgeError(t.kind+"_process_cleanup_unknown", 503, phase, ErrCleanupUnknown)
		return false
	}
	return true
}

func (w *workspace) start(ctx context.Context, clock *ActivityClock, stdoutByteActivity bool, opts ExecOptions, kind string, args []string, lineLimit, totalLimit int) (*transport, error) {
	p, err := w.startProcess(ctx, clock, stdoutByteActivity, opts, args)
	if err != nil {
		if stateErr := preflightFailure(ctx, clock, kind); stateErr != nil {
			return nil, stateErr
		}
		return nil, fault(kind+"_process_unavailable", 503)
	}
	if !stdoutByteActivity {
		p.Clock = nil
	}
	w.transport = &transport{process: p, kind: kind, lineLimit: lineLimit, totalLimit: totalLimit, stdoutByteActivity: stdoutByteActivity}
	return w.transport, nil
}

func (w workspace) startProcess(ctx context.Context, clock *ActivityClock, creditBytes bool, opts ExecOptions, args []string) (*IsolatedProcess, error) {
	cmd := exec.Command(opts.Executable, args...)
	cmd.Dir, cmd.Env = w.task, w.environment(opts)
	return startIsolatedProcess(ctx, cmd, clock, creditBytes)
}

func encodeJSON(v any) string {
	bytes, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(bytes)
}

func (p *IsolatedProcess) wait(ctx context.Context, clock *ActivityClock) error {
	return waitForDone(ctx, clock, p.done)
}

func preserveProbeBudget(ctx context.Context, clock *ActivityClock, err *error) {
	if budget := preflightFailure(ctx, clock, "codex"); budget != nil && !errors.Is(*err, ErrCleanupUnknown) {
		*err = budget
	}
}

// Probes never grant progress credit. Only the request clock can turn a
// best-effort probe failure into a deadline or cancellation error.
func (w *workspace) probe(ctx context.Context, opts ExecOptions, clock *ActivityClock, args []string, lineLimit, totalLimit int, accept func(string, int) bool, err *error) (failed bool) {
	probe := clock.probeClock()
	p, startErr := w.startProcess(ctx, probe, false, opts, args)
	if startErr != nil {
		return true
	}
	defer func() {
		t := transport{kind: "codex", process: p}
		if !t.cleanup(err) {
			w.retain, failed = true, true
		}
	}()
	for i, received := 0, 0; ; i++ {
		line, readErr := readLineWithClock(ctx, p.Stdout, probe, lineLimit, false)
		if readErr == io.EOF {
			return p.wait(ctx, probe) != nil || p.waitErr != nil
		}
		received += len(line)
		if readErr != nil || received > totalLimit || !accept(string(line), i) {
			return true
		}
	}
}
