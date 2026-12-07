package bridge

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/daemon"
)

const defaultSleepThreshold = 15 * time.Second

type clockSample struct {
	monotonic time.Duration
	uptime    time.Duration
}

var errLineLimit = errors.New("process output limit")

type ActivityClock struct {
	mu                  sync.Mutex
	sample              func() clockSample
	lastMonotonic       time.Duration
	lastUptime          time.Duration
	sleepThreshold      time.Duration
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
	return newActivityClockWithSampler(idleTimeout, turnTimeout, nil, 0, defaultSleepThreshold)
}

func newActivityClock(idleTimeout, turnTimeout time.Duration, now func() time.Duration, maxWaitStep time.Duration) *ActivityClock {
	var sample func() clockSample
	if now != nil {
		sample = func() clockSample {
			t := now()
			return clockSample{monotonic: t, uptime: t}
		}
	}
	return newActivityClockWithSampler(idleTimeout, turnTimeout, sample, maxWaitStep, defaultSleepThreshold)
}

func newActivityClockWithSampler(idleTimeout, turnTimeout time.Duration, sample func() clockSample, maxWaitStep, sleepThreshold time.Duration) *ActivityClock {
	if sample == nil {
		sample = sampleClock
	}
	if maxWaitStep <= 0 {
		maxWaitStep = 10 * time.Second
	}
	if sleepThreshold <= 0 {
		sleepThreshold = defaultSleepThreshold
	}
	start := sample()
	return &ActivityClock{
		sample:         sample,
		lastMonotonic:  start.monotonic,
		lastUptime:     start.uptime,
		sleepThreshold: sleepThreshold,
		idleTimeout:    idleTimeout,
		idleAt:         deadlineAfter(start.monotonic, idleTimeout),
		hasHard:        turnTimeout > 0,
		hardAt:         deadlineAfter(start.monotonic, turnTimeout),
		maxWaitStep:    maxWaitStep,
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
	opts.BridgeKind = cmp.Or(opts.BridgeKind, kind)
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

func (c *ActivityClock) remainingLocked(s clockSample) (time.Duration, error) {
	mono := max(c.lastMonotonic, s.monotonic)
	uptime := max(c.lastUptime, s.uptime)
	sleepGap := (mono - c.lastMonotonic) - (uptime - c.lastUptime)
	c.lastMonotonic = mono
	c.lastUptime = uptime
	if c.expiredErr == nil && c.sleepThreshold > 0 && sleepGap >= c.sleepThreshold {
		c.expiredErr = ErrSystemSleep
	}
	deadline, cause := c.nextDeadline()
	if c.expiredErr == nil && mono >= deadline {
		c.expiredErr = cause
	}
	if c.expiredErr != nil {
		return 0, c.expiredErr
	}
	return deadline - mono, nil
}

func (c *ActivityClock) Touch()         { c.TryTouch() }
func (c *ActivityClock) TryTouch() bool { return c.renew(nil) }

// Reset changes the idle interval while the clock is live.
func (c *ActivityClock) Reset(timeout time.Duration) { c.renew(&timeout) }

func (c *ActivityClock) renew(timeout *time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.remainingLocked(c.sample()); err != nil {
		return false
	}
	if timeout != nil {
		c.idleTimeout = *timeout
	}
	c.idleAt = deadlineAfter(c.lastMonotonic, c.idleTimeout)
	return true
}

func (c *ActivityClock) remaining() (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remainingLocked(c.sample())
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
	_, _ = c.remainingLocked(c.sample())
	deadline, _ := c.nextDeadline()
	return &ActivityClock{
		sample:         c.sample,
		lastMonotonic:  c.lastMonotonic,
		lastUptime:     c.lastUptime,
		sleepThreshold: c.sleepThreshold,
		idleAt:         min(deadline, deadlineAfter(c.lastMonotonic, 5*time.Second)),
		maxWaitStep:    c.maxWaitStep,
		expiredErr:     c.expiredErr,
	}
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
	var timer *time.Timer
	for {
		next, err := clock.nextWait()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		if timer == nil {
			timer = time.NewTimer(next)
			defer timer.Stop()
		} else {
			timer.Reset(next)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return executionErr(ctx, clock)
		case <-timer.C:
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
	} else {
		clock = nil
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
