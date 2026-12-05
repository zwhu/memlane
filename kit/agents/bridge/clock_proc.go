package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func executionClockFromContext(ctx context.Context) *ActivityClock {
	clock, _ := ctx.Value(executionClockKey{}).(*ActivityClock)
	return clock
}

func prepareExecution(ctx context.Context, opts ExecOptions, req *ParsedRequest, kind string) (ExecOptions, *ActivityClock, error) {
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
	clock := executionClockFromContext(ctx)
	if clock == nil {
		clock = NewExecutionClock(opts.IdleTimeout, opts.TurnTimeout)
	}
	return opts, clock, preflightFailure(ctx, clock, kind)
}

func (c *ActivityClock) checkExpiryLocked(now time.Duration) error {
	if c.expiredErr != nil {
		return c.expiredErr
	}
	idleExpired, hardExpired := now >= c.idleAt, c.hasHard && now >= c.hardAt
	switch {
	case hardExpired && (!idleExpired || c.hardAt <= c.idleAt):
		c.expiredErr = ErrTurnTimeout
	case idleExpired:
		c.expiredErr = ErrIdleTimeout
	}
	return c.expiredErr
}

func (c *ActivityClock) Touch() { c.TryTouch() }

func (c *ActivityClock) TryTouch() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.checkExpiryLocked(now) != nil {
		return false
	}
	c.idleAt = deadlineAfter(now, c.idleTimeout)
	return true
}

// Reset changes the idle interval while the clock is live.
func (c *ActivityClock) Reset(timeout time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.checkExpiryLocked(now) == nil {
		c.idleTimeout, c.idleAt = timeout, deadlineAfter(now, timeout)
	}
}

func (c *ActivityClock) remainingLocked(now time.Duration) time.Duration {
	remaining := c.idleAt - now
	if c.hasHard {
		remaining = min(remaining, c.hardAt-now)
	}
	return remaining
}

func (c *ActivityClock) Remaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.checkExpiryLocked(now) != nil {
		return 0
	}
	return c.remainingLocked(now)
}

func (c *ActivityClock) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkExpiryLocked(c.now())
}

func (c *ActivityClock) Expired() bool { return c.Err() != nil }

func (c *ActivityClock) nextWait() (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if err := c.checkExpiryLocked(now); err != nil {
		return 0, err
	}
	return min(c.remainingLocked(now), c.maxWaitStep), nil
}

func (c *ActivityClock) probeClock() *ActivityClock {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	remaining := min(5*time.Second, c.remainingLocked(now))
	return &ActivityClock{now: c.now, idleAt: now + remaining, maxWaitStep: c.maxWaitStep}
}

func executionErr(ctx context.Context, clock *ActivityClock) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return clock.Err()
}

type idleResult[T any] struct {
	value T
	err   error
}

func withIdle[T any](ctx context.Context, clock *ActivityClock, operation func() (T, error)) (T, error) {
	return withCancelableIdle(ctx, clock, operation, nil)
}

func withCancelableIdle[T any](ctx context.Context, clock *ActivityClock, operation func() (T, error), interrupt func() bool) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	next, err := clock.nextWait()
	if err != nil {
		return zero, err
	}
	done := make(chan idleResult[T], 1)
	go func() { v, err := operation(); done <- idleResult[T]{v, err} }()
	timer := time.NewTimer(next)
	defer timer.Stop()
	stop := func() {
		if interrupt != nil && interrupt() {
			<-done
		}
	}
	for {
		select {
		case <-ctx.Done():
			stop()
			return zero, ctx.Err()
		case result := <-done:
			if err := executionErr(ctx, clock); err != nil {
				return zero, err
			}
			return result.value, result.err
		case <-timer.C:
			if err := ctx.Err(); err != nil {
				stop()
				return zero, err
			}
			next, err := clock.nextWait()
			if err != nil {
				stop()
				return zero, err
			}
			timer.Reset(next)
		}
	}
}

func waitForDone(ctx context.Context, clock *ActivityClock, done <-chan struct{}) error {
	// Cancel the local waiter when the clock expires, even if done stays open.
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := withIdle(ctx, clock, func() (struct{}, error) {
		select {
		case <-done:
			return struct{}{}, nil
		case <-waitCtx.Done():
			return struct{}{}, waitCtx.Err()
		}
	})
	return err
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
	stdin, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdout, out, err := os.Pipe()
	if err != nil {
		stdin.Close()
		in.Close()
		return nil, err
	}
	stderr, diag, err := os.Pipe()
	if err != nil {
		stdin.Close()
		in.Close()
		stdout.Close()
		out.Close()
		return nil, err
	}
	defer stdin.Close()
	defer out.Close()
	defer diag.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, diag
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = executionErr(ctx, clock)
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		in.Close()
		stdout.Close()
		stderr.Close()
		return nil, err
	}
	var reader io.Reader = stdout
	if stdoutByteActivity {
		reader = activityReader{stdout, clock}
	}
	p := &IsolatedProcess{PID: cmd.Process.Pid, Stdin: in, Stdout: bufio.NewReader(reader),
		Clock: clock, stdout: stdout, stderr: stderr, done: make(chan struct{}), drained: make(chan struct{})}
	go func() { p.waitErr = cmd.Wait(); close(p.done) }()
	go func() {
		defer close(p.drained)
		var buf [4096]byte
		for {
			n, err := stderr.Read(buf[:])
			p.diagnostic.Write(buf[:min(n, max(0, 16384-p.diagnostic.Len()))])
			if err != nil {
				return
			}
		}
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
	// A child can exit between the existence check and the signal. Poll the
	// group until the grace interval expires, including when signaling fails.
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
	select {
	case <-p.done:
		return !daemon.ProcessGroupExists(p.PID)
	default:
		return false
	}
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

type workspace struct{ root, home, private, task string }

func createWorkspace(opts ExecOptions, privateName string) (workspace, error) {
	root, err := os.MkdirTemp(opts.WorkspaceRoot, opts.TempPrefix+"-")
	if err != nil {
		return workspace{}, err
	}
	w := workspace{root, filepath.Join(root, "home"), filepath.Join(root, privateName), filepath.Join(root, "task")}
	for _, path := range []string{w.home, w.private, w.task} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return workspace{}, errors.Join(err, os.RemoveAll(root))
		}
	}
	return w, nil
}

func (w workspace) environment(opts ExecOptions, extra ...string) []string {
	env := []string{"HOME=" + w.home, "TMPDIR=" + w.root, "PATH=" + buildChildPath(opts)}
	for _, key := range []string{"LANG", "LC_ALL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"} {
		if value := opts.Environ(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	env = append(env, extra...)
	return append(env, opts.ProcessingEnvKey+"=1")
}

// buildChildPath keeps the isolated bridge PATH minimal while preserving the
// pre-symlink launcher directory (e.g. nvm/volta/Homebrew bin holding `node`)
// and, for `#!/usr/bin/env <interp>` scripts, the single directory owning that
// interpreter if it is not already reachable in the minimal PATH.
func buildChildPath(opts ExecOptions) string {
	seen := make(map[string]bool, 6)
	dirs := make([]string, 0, 6)
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if seen[dir] {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	if opts.Executable != "" {
		addDir(filepath.Dir(opts.Executable))
	}
	addDir(opts.LauncherDir)
	if interp := envShebangInterpreter(opts.Executable); interp != "" {
		if !executableInDirs(interp, append(append([]string(nil), dirs...), "/usr/bin", "/bin")) && opts.Environ != nil {
			if dir := findInterpreterDir(interp, opts.Environ("PATH")); dir != "" {
				addDir(dir)
			}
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

func executableInDirs(name string, dirs []string) bool {
	for _, dir := range dirs {
		if dir != "" && isExecutableRegular(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

func findInterpreterDir(name, rawPath string) string {
	for _, dir := range filepath.SplitList(rawPath) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if isExecutableRegular(filepath.Join(dir, name)) {
			if resolved, err := filepath.EvalSymlinks(dir); err == nil && filepath.IsAbs(resolved) {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(dir)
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
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, errLineLimit) {
			if t.kind == "codex" {
				if errors.Is(err, errLineLimit) {
					return nil, t.fault("codex_output_limit")
				}
				return nil, t.fault("codex_transport_closed")
			}
			return nil, t.fault(t.kind + "_transport_closed_or_limit")
		}
		return nil, t.ioError(err)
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
	if err := WriteAllWithIdle(ctx, t.process.Stdin, payload, clock); err != nil {
		return t.ioError(err)
	}
	return nil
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
	if err := executionErr(ctx, clock); err != nil {
		return t.ioError(err)
	}
	return nil
}

func (t *transport) ioError(err error) error {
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

func (t *transport) interrupted(err error) bool {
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

func startTransport(ctx context.Context, clock *ActivityClock, stdoutByteActivity bool, opts ExecOptions, w workspace, kind string, args, env []string, lineLimit, totalLimit int) (*transport, error) {
	cmd := exec.Command(opts.Executable, args...)
	cmd.Dir, cmd.Env = w.task, env
	p, err := startIsolatedProcess(ctx, cmd, clock, stdoutByteActivity)
	if err != nil {
		if stateErr := preflightFailure(ctx, clock, kind); stateErr != nil {
			return nil, stateErr
		}
		return nil, fault(kind+"_process_unavailable", 503)
	}
	if !stdoutByteActivity {
		p.Clock = nil
	}
	return &transport{process: p, kind: kind, lineLimit: lineLimit, totalLimit: totalLimit, stdoutByteActivity: stdoutByteActivity}, nil
}

func encodeJSON(v any) string {
	bytes, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(bytes)
}

func writePrivate(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("private workspace write: %w", err)
	}
	return nil
}
