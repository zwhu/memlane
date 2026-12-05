package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller"
)

type FirstInstallation struct {
	Schema  int    `json:"schema"`
	StoreID string `json:"store_id"`
	Setup   bool   `json:"setup"`
}

type FirstRuntime struct {
	ConfigPath, StoreRoot, Resources, HostHome string
	Plan                                       Plan
	ActivationFile                             string
	Executable                                 string
}

// firstRuntimeOption customizes supervisor parameters used for a first-runtime lifecycle.
type firstRuntimeOption func(*firstRuntimeOptions)

type firstRuntimeOptions struct {
	logLimitBytes     int64
	monitorInterval   time.Duration
	readyPollInterval time.Duration
	healthFailureMax  int
	healthTimeout     time.Duration
	stopGrace         time.Duration
	killWait          time.Duration
}

func defaultFirstRuntimeOptions() firstRuntimeOptions {
	return firstRuntimeOptions{
		logLimitBytes:     supervisor.DefaultLogLimitBytes,
		monitorInterval:   time.Second,
		readyPollInterval: 150 * time.Millisecond,
		healthFailureMax:  3,
		healthTimeout:     3 * time.Second,
		stopGrace:         10 * time.Second,
		killWait:          3 * time.Second,
	}
}

// FirstRuntimeHandle exposes the supervisor handle and explicit graceful shutdown hook
// for a first-runtime instance. Callers retain full control over when to terminate
// (for example, explicit application quit rather than macOS window close/hide).
type FirstRuntimeHandle struct {
	configPath string
	storeRoot  string
	attached   bool
	stopGrace  time.Duration
	killWait   time.Duration
	sup        *supervisor.Supervisor

	mu                sync.Mutex
	cancelStart       context.CancelFunc
	shutdownRequested bool
}

// Owned reports whether this process launched and owns the supervised process group(s).
func (h *FirstRuntimeHandle) Owned() bool {
	return h != nil && h.sup != nil
}

// Snapshot returns the current aggregate supervisor and child service state.
func (h *FirstRuntimeHandle) Snapshot() supervisor.SupervisorSnapshot {
	if h == nil || h.sup == nil {
		return supervisor.SupervisorSnapshot{State: supervisor.StatePending}
	}
	return h.sup.Snapshot()
}

// Shutdown performs an idempotent explicit graceful shutdown (reverse-order SIGTERM -> SIGKILL
// for owned handles, or verified same-store owner shutdown for attached handles), cancels any
// in-flight startup wait, and unregisters the handle.
func (h *FirstRuntimeHandle) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	h.shutdownRequested = true
	cancel := h.cancelStart
	h.cancelStart = nil
	h.mu.Unlock()

	firstRuntimeHandles.unregister(h)
	if h.sup != nil {
		h.sup.MarkStopping()
	}
	if cancel != nil {
		cancel()
	}
	if h.Owned() {
		return h.sup.Stop(ctx)
	}
	if h.attached && h.storeRoot != "" && h.configPath != "" {
		return supervisor.StopVerifiedOwner(ctx, h.storeRoot, h.configPath, h.stopGrace, h.killWait)
	}
	return nil
}

type runtimeHandleRegistry struct {
	mu             sync.Mutex
	handles        map[string]*FirstRuntimeHandle
	active         map[*FirstRuntimeHandle]struct{}
	locks          map[string]*sync.Mutex
	nextStartupID  uint64
	startupCancels map[uint64]context.CancelFunc
}

var firstRuntimeHandles = &runtimeHandleRegistry{
	handles:        make(map[string]*FirstRuntimeHandle),
	active:         make(map[*FirstRuntimeHandle]struct{}),
	locks:          make(map[string]*sync.Mutex),
	startupCancels: make(map[uint64]context.CancelFunc),
}

func (r *runtimeHandleRegistry) storeMutex(canonicalStore string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.locks[canonicalStore]
	if m == nil {
		m = &sync.Mutex{}
		r.locks[canonicalStore] = m
	}
	return m
}

func (r *runtimeHandleRegistry) get(canonicalStore string) *FirstRuntimeHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handles[canonicalStore]
}

func (r *runtimeHandleRegistry) register(h *FirstRuntimeHandle, replace bool) {
	if h == nil || h.storeRoot == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[h] = struct{}{}
	if replace || r.handles[h.storeRoot] == nil {
		r.handles[h.storeRoot] = h
	}
}

func (r *runtimeHandleRegistry) unregister(h *FirstRuntimeHandle) {
	if h == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, h)
	if h.storeRoot != "" && r.handles[h.storeRoot] == h {
		delete(r.handles, h.storeRoot)
	}
}

func (r *runtimeHandleRegistry) all() []*FirstRuntimeHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Every preferred handle is also registered as active.
	return slices.Collect(maps.Keys(r.active))
}

func (r *runtimeHandleRegistry) cancelAllStartups() {
	r.mu.Lock()
	cancels := slices.Collect(maps.Values(r.startupCancels))
	r.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// TrackStartupContext derives a cancellable startup context that is canceled immediately
// when ShutdownAllFirstRuntimes runs, preventing in-flight setup/launch goroutines from
// spawning orphan background services during application quit.
func TrackStartupContext(parent context.Context) (context.Context, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	registry := firstRuntimeHandles
	registry.mu.Lock()
	registry.nextStartupID++
	id := registry.nextStartupID
	registry.startupCancels[id] = cancel
	registry.mu.Unlock()
	return ctx, func() {
		registry.mu.Lock()
		delete(registry.startupCancels, id)
		registry.mu.Unlock()
		cancel()
	}
}

func canonicalRuntimePath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// ShutdownAllFirstRuntimes cancels any in-flight runtime startups and cleanly shuts down
// every owned or attached supervised runtime tracked by this process.
// Intended as the explicit-quit shutdown hook for desktop callers.
func ShutdownAllFirstRuntimes(ctx context.Context) error {
	firstRuntimeHandles.cancelAllStartups()
	handles := firstRuntimeHandles.all()
	var errs []error
	for _, h := range handles {
		errs = append(errs, h.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

// ShutdownExternalRuntime stops a verified external owner holding the store referenced by
// configPath (for example, after keep-alive quit + reopen or a pre-existing dev launcher).
func ShutdownExternalRuntime(ctx context.Context, configPath string) error {
	if !filepath.IsAbs(configPath) {
		return nil
	}
	f, err := os.OpenFile(configPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 {
		return nil
	}
	raw := make([]byte, info.Size())
	if _, err := f.Read(raw); err != nil {
		return nil
	}
	var cfg struct {
		Root      string `json:"official_data"`
		StoreRoot string `json:"store_root"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	cfg.Root = cmp.Or(cfg.StoreRoot, cfg.Root)
	if !filepath.IsAbs(cfg.Root) {
		return nil
	}
	if _, statErr := os.Stat(cfg.Root); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	opts := defaultFirstRuntimeOptions()
	return supervisor.StopVerifiedOwner(ctx, cfg.Root, configPath, opts.stopGrace, opts.killWait)
}

func buildRecoverOptions(config firstRuntimeConfig, configPath string) supervisor.RecoverOptions {
	options := supervisor.RecoverOptions{StoreRoot: config.Root, ConfigPath: configPath}
	for _, raw := range []string{config.CompletionURL, config.Control.URL} {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			options.CheckURLs = append(options.CheckURLs, trimmed)
		}
	}
	for _, target := range []string{config.GenerationFile, config.Control.RegistryFile} {
		if target == "" || !filepath.IsAbs(target) {
			continue
		}
		if info, err := os.Stat(filepath.Dir(target)); err == nil && info.IsDir() {
			options.LockFiles = append(options.LockFiles, target+".lock")
		}
	}
	return options
}

// RecoverFirstRuntimeOwner safely archives a stale .memlane-dev-owner.json receipt
// after confirming via internal/supervisor that no recorded process, port, or lock remains active.
func RecoverFirstRuntimeOwner(ctx context.Context, configPath string) (supervisor.RecoverResult, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return supervisor.RecoverResult{}, err
	}
	return supervisor.RecoverStaleOwner(ctx, buildRecoverOptions(config, configPath))
}

func firstRuntimeLaunchCommand(prepared FirstRuntime) (command string, args []string, err error) {
	command = prepared.Executable
	if command == "" {
		command, err = os.Executable()
	}
	if err == nil && !filepath.IsAbs(command) {
		err = errors.New("首次运行入口必须为绝对路径")
	}
	return command, []string{"daemon", "--config", prepared.ConfigPath}, err
}

func (config firstRuntimeConfig) checkControl(ctx context.Context, endpoint string) (map[string]any, error) {
	return loopbackJSON(ctx, config.Control.URL, endpoint, config.Control.TokenFile)
}

func loopbackJSON(ctx context.Context, origin, endpoint, tokenFile string) (map[string]any, error) {
	validOrigin, err := supervisor.ValidateLoopbackURL(origin)
	if err != nil {
		return nil, fatalFirstRuntimeReadiness{errors.New("首次服务地址必须为明确的本机端口")}
	}
	token, err := aiinstaller.PrivateRead(tokenFile)
	if err != nil {
		return nil, err
	}
	result, err := supervisor.LoopbackGetJSON(
		ctx, validOrigin, endpoint, map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(token))}, 3*time.Second,
	)
	var statusErr *supervisor.HTTPStatusError
	if errors.As(err, &statusErr) {
		err = fmt.Errorf("首次服务身份核对返回 %d: %w", statusErr.StatusCode, err)
	}
	return result, err
}

// Configuration and identity errors cannot be resolved by waiting for the APIs.
type fatalFirstRuntimeReadiness struct{ error }

func (err fatalFirstRuntimeReadiness) Unwrap() error { return err.error }

func runtimeOwnerPID(receipt map[string]any) int {
	if pid, ok := receipt["owner_pid"].(float64); ok && pid > 0 {
		return int(pid)
	}
	return 0
}

func FirstRuntimeReady(ctx context.Context, configPath string) (bool, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return false, fatalFirstRuntimeReadiness{err}
	}
	owner, err := supervisor.VerifyOwnerRecord(ctx, config.Root, configPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case errors.Is(err, supervisor.ErrOwnerMismatch):
		return false, fatalFirstRuntimeReadiness{fmt.Errorf("首次服务所有权记录不同，保留现场: %w", err)}
	case errors.Is(err, supervisor.ErrOwnerProcessChanged):
		return false, fatalFirstRuntimeReadiness{fmt.Errorf("首次服务所有者已变化，保留原记录等待核对: %w", err)}
	case err != nil:
		return false, err
	case owner.Phase == "" || !awaitingOwner(owner.Phase):
		return false, nil
	}
	health, err := config.checkControl(ctx, "/api/health")
	if err == nil {
		healthOwnerPID := runtimeOwnerPID(health)
		if healthOwnerPID == 0 {
			if mon, monErr := config.checkControl(ctx, "/v1/runtime/monitor"); monErr == nil {
				healthOwnerPID = runtimeOwnerPID(mon)
			}
		}
		if healthOwnerPID != owner.PID {
			return false, nil
		}
		gatewayOK, found := health["gateway_ok"]
		if !found {
			gatewayOK = health["ok"]
		}
		if gatewayOK == true && health["engine_ok"] == true {
			return true, nil
		}
		if health["status"] == "exited" {
			detail, _ := health["engine_error"].(string)
			detail = cmp.Or(detail, "记忆引擎在就绪前退出")
			return false, fatalFirstRuntimeReadiness{errors.New(RedactInstallerText(detail))}
		}
		return false, nil
	}
	if owner.Phase == "starting" {
		var fatal fatalFirstRuntimeReadiness
		if errors.As(err, &fatal) {
			return false, err
		}
		return false, nil
	}
	var statusErr *supervisor.HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != 404 {
		return false, err
	}
	projects, err := config.checkControl(ctx, "/v1/projects")
	if err != nil {
		return false, err
	}
	if _, ok := projects["revision"].(float64); !ok {
		return false, errors.New("首次管理服务回执不完整")
	}
	return true, nil
}

// StartFirstRuntime keeps the dev owner's existing process and recovery rules
// while delegating owner inspection/recovery, Setsid process-group lifecycle,
// live-inode log truncation/redaction, and readiness/health monitoring to internal/supervisor.
// A timeout does not kill or replace an owner whose startup is still in flight.
func StartFirstRuntime(ctx context.Context, prepared FirstRuntime) error {
	_, err := StartFirstRuntimeHandle(ctx, prepared)
	return err
}

// StartFirstRuntimeHandle starts (or attaches to) the first-runtime service stack
// via internal/supervisor and returns a handle supporting status inspection and explicit graceful shutdown.
func StartFirstRuntimeHandle(ctx context.Context, prepared FirstRuntime, opts ...firstRuntimeOption) (*FirstRuntimeHandle, error) {
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prepared.ActivationFile != "" && prepared.ActivationFile != filepath.Join(prepared.StoreRoot, firstActivationFilename) {
		return nil, errors.New("首次启用回执位置不同")
	}

	cfgOpts := resolveFirstRuntimeOptions(opts)
	canonicalStore, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return startFirstRuntimeHandleLocked(ctx, prepared, config, cfgOpts, canonicalStore)
}

func lockFirstRuntimeStore(storeRoot string) (string, func(), error) {
	canonicalStore := canonicalRuntimePath(storeRoot)
	storeMu := firstRuntimeHandles.storeMutex(canonicalStore)
	storeMu.Lock()
	upgradeLock, err := supervisor.AcquireUpgradeLock(storeRoot)
	if err != nil {
		storeMu.Unlock()
		return "", nil, err
	}
	return canonicalStore, func() {
		_ = upgradeLock.Release()
		storeMu.Unlock()
	}, nil
}

// startFirstRuntimeHandleLocked requires both the store mutex and upgrade lock.
var errFirstRuntimePending = errors.New("首次服务就绪尚未确认，进度及所有权记录已保留")

func interruptedStartup(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func launcherExitError(err error) error {
	var exited *supervisor.ExitedBeforeReadyError
	if errors.As(err, &exited) {
		return fmt.Errorf("首次运行入口退出，保留日志与原库：%v", exited)
	}
	return err
}

func awaitingOwner(phase string) bool {
	return phase == "" || phase == "starting" || phase == "first_install_setup" || phase == "ready"
}

func startFirstRuntimeHandleLocked(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig, cfgOpts firstRuntimeOptions, canonicalStore string) (*FirstRuntimeHandle, error) {
	if prepared.ActivationFile != "" {
		return startFirstRuntimeActivation(ctx, prepared, config, cfgOpts, canonicalStore)
	}
	readyCheck := func(checkCtx context.Context) (bool, error) {
		return FirstRuntimeReady(checkCtx, prepared.ConfigPath)
	}
	healthCheck := func(checkCtx context.Context) error {
		ready, readyErr := readyCheck(checkCtx)
		if readyErr != nil {
			return readyErr
		}
		if !ready {
			return errors.New("first runtime not ready")
		}
		return nil
	}

	existing := firstRuntimeHandles.get(canonicalStore)
	inspection, err := supervisor.InspectOwner(prepared.StoreRoot)
	if err != nil {
		return nil, err
	}

	if existing != nil && existing.Owned() {
		snap := existing.Snapshot()
		if snap.State == supervisor.StateStarting || snap.State == supervisor.StateReady || snap.State == supervisor.StateDegraded {
			// Reuse this process's in-flight or live handle instead of spawning a duplicate
			// launcher (even if an earlier attempt timed out before the daemon acquired the flock).
			waitOwnedReady := func(checkCtx context.Context) (bool, error) {
				ready, err := readyCheck(checkCtx)
				if errors.Is(err, supervisor.ErrOwnerProcessChanged) {
					// The process wait receipt may arrive a tick after the owner's
					// kernel lock disappears. Let WaitReady report the child exit.
					owner, inspectErr := supervisor.InspectOwnerReadOnly(prepared.StoreRoot)
					if inspectErr == nil && !owner.Locked && owner.HasReceipt &&
						len(snap.Services) == 1 && owner.Record.PID == snap.Services[0].PID {
						return false, nil
					}
				}
				return ready, err
			}
			if err := existing.sup.WaitReady(ctx, waitOwnedReady); err != nil {
				if interruptedStartup(err) {
					return existing, errFirstRuntimePending
				}
				var exitErr *supervisor.ExitedBeforeReadyError
				if errors.As(err, &exitErr) {
					_ = existing.Shutdown(context.Background())
					return nil, launcherExitError(err)
				}
				return nil, err
			}
			return existing, nil
		}
		// Reap any dead monitor before inspecting and recovering the store.
		_ = existing.Shutdown(context.Background())
		existing = nil
	}
	handle := &FirstRuntimeHandle{
		configPath: prepared.ConfigPath, storeRoot: canonicalStore,
		stopGrace: cfgOpts.stopGrace, killWait: cfgOpts.killWait,
	}
	if inspection.Locked {
		handle.attached = true
		return handle.start(ctx, func(waitCtx context.Context) error {
			return supervisor.WaitReady(waitCtx, nil, readyCheck, 0, cfgOpts.readyPollInterval, false)
		})
	}
	if existing != nil && !existing.Owned() {
		firstRuntimeHandles.unregister(existing)
	}
	if inspection.HasReceipt {
		if _, recErr := supervisor.RecoverStaleOwner(ctx, buildRecoverOptions(config, prepared.ConfigPath)); recErr != nil {
			return nil, fmt.Errorf("首次服务所有权恢复未通过，保留现场：%w", recErr)
		}
	}

	logPath := launcherLogPath(prepared.ConfigPath)

	command, arguments, err := firstRuntimeLaunchCommand(prepared)
	if err != nil {
		return nil, err
	}
	phaseOnReady := "ready"
	if config.First.Setup {
		phaseOnReady = "first_install_setup"
	}

	sup := supervisor.New(supervisor.Config{
		StoreRoot:         prepared.StoreRoot,
		ConfigPath:        prepared.ConfigPath,
		PhaseOnReady:      phaseOnReady,
		CompletionURL:     config.CompletionURL,
		ControlURL:        config.Control.URL,
		GenerationMode:    config.GenerationMode,
		LogDir:            filepath.Dir(logPath),
		LogLimitBytes:     cfgOpts.logLimitBytes,
		MonitorInterval:   cfgOpts.monitorInterval,
		ReadyPollInterval: cfgOpts.readyPollInterval,
		HealthFailureMax:  cfgOpts.healthFailureMax,
		HealthTimeout:     cfgOpts.healthTimeout,
		ExternalOwner:     true,
		KeepOnTimeout:     true,
	})

	spec := supervisor.ServiceSpec{
		Role:          "launcher",
		Command:       command,
		Args:          arguments,
		Dir:           prepared.Resources,
		Env:           firstRuntimeLauncherEnv(prepared.HostHome),
		LogPath:       logPath,
		LogLimitBytes: cfgOpts.logLimitBytes,
		ReadyCheck:    readyCheck,
		HealthCheck:   healthCheck,
		StopGrace:     cfgOpts.stopGrace,
		KillWait:      cfgOpts.killWait,
	}

	handle.sup = sup
	return handle.start(ctx, func(startCtx context.Context) error {
		return sup.Start(startCtx, []supervisor.ServiceSpec{spec})
	})
}

// Register before waiting or spawning so explicit shutdown can cancel startup.
func (h *FirstRuntimeHandle) start(ctx context.Context, wait func(context.Context) error) (*FirstRuntimeHandle, error) {
	ctx, cancel := context.WithCancel(ctx)
	h.cancelStart = cancel
	firstRuntimeHandles.register(h, h.attached)
	err := wait(ctx)
	cancel()

	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancelStart = nil
	if h.shutdownRequested && (!h.attached || err != nil) {
		firstRuntimeHandles.unregister(h)
		return nil, context.Canceled
	}
	if interruptedStartup(err) && (h.attached || h.Snapshot().State != supervisor.StateStopped) {
		err = errFirstRuntimePending
	} else if err != nil {
		firstRuntimeHandles.unregister(h)
		if !h.attached {
			err = launcherExitError(err)
		}
		return nil, err
	}
	if !h.attached {
		firstRuntimeHandles.register(h, true)
	}
	return h, err
}

func validateFirstRuntimeLaunch(prepared FirstRuntime) (firstRuntimeConfig, error) {
	for _, path := range []string{prepared.ConfigPath, prepared.StoreRoot, prepared.Resources, prepared.HostHome} {
		if !filepath.IsAbs(path) {
			return firstRuntimeConfig{}, errors.New("首次运行参数必须为明确的绝对路径")
		}
	}
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		return config, err
	}
	if config.Root != prepared.StoreRoot {
		return config, errors.New("首次运行参数与原配置不同，未启动")
	}
	return config, nil
}

func resolveFirstRuntimeOptions(opts []firstRuntimeOption) firstRuntimeOptions {
	cfgOpts := defaultFirstRuntimeOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfgOpts)
		}
	}
	return cfgOpts
}

func launcherLogPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "runtime-logs", "launcher.log")
}

func firstRuntimeLauncherEnv(home string) []string {
	envPath := cmp.Or(os.Getenv("PATH"), "/usr/bin:/bin:/usr/sbin:/sbin")
	return []string{
		"HOME=" + home,
		"PATH=" + filepath.Join(home, ".local/bin") + ":" + envPath,
		"LANG=en_US.UTF-8",
	}

}

// StartFirstRuntimeDetached leaves the launcher running if readiness outlasts ctx.
func StartFirstRuntimeDetached(ctx context.Context, prepared FirstRuntime) error {
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return err
	}
	if prepared.ActivationFile != "" {
		return errors.New("detached runtime startup cannot perform activation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return startFirstRuntimeDetachedLocked(ctx, prepared, config)
}

// startFirstRuntimeDetachedLocked requires both the store mutex and upgrade lock.
func startFirstRuntimeDetachedLocked(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig) error {
	inspection, err := supervisor.InspectOwnerReadOnly(prepared.StoreRoot)
	if err != nil {
		return err
	}
	if inspection.Locked {
		return waitFirstRuntimeDetached(ctx, prepared.StoreRoot, prepared.ConfigPath, nil)
	}
	if inspection.HasReceipt {
		if _, err := supervisor.RecoverStaleOwner(ctx, buildRecoverOptions(config, prepared.ConfigPath)); err != nil {
			return err
		}
	}
	logPath := launcherLogPath(prepared.ConfigPath)
	if err := validateManagedResourcePath(filepath.Dir(logPath)); err != nil {
		return err
	}
	logFile, err := supervisor.OpenPrivateLog(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	if err := supervisor.TrimServiceLog(logPath, supervisor.DefaultLogLimitBytes); err != nil {
		return err
	}
	command, args, err := firstRuntimeLaunchCommand(prepared)
	if err != nil {
		return err
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = prepared.Resources
	cmd.Env = firstRuntimeLauncherEnv(prepared.HostHome)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = ctx.Err()
	if err == nil {
		err = cmd.Start()
	}
	logFile.Close()
	if err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return waitFirstRuntimeDetached(ctx, prepared.StoreRoot, prepared.ConfigPath, exited)
}

func waitFirstRuntimeDetached(ctx context.Context, storeRoot, configPath string, exited <-chan error) error {
	ticker := time.NewTicker(defaultFirstRuntimeOptions().readyPollInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if exited == nil {
			insp, err := supervisor.InspectOwnerReadOnly(storeRoot)
			switch {
			case err != nil:
				return err
			case !insp.Locked:
				return errors.New("competing runtime owner exited before readiness")
			case insp.ReceiptErr != nil:
				return insp.ReceiptErr
			case insp.HasReceipt && !awaitingOwner(insp.Record.Phase):
				return fmt.Errorf("competing runtime owner entered unexpected phase %q before readiness", insp.Record.Phase)
			}
		}
		ready, readyErr := FirstRuntimeReady(ctx, configPath)
		if ready {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var fatal fatalFirstRuntimeReadiness
		if errors.As(readyErr, &fatal) {
			return readyErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			if ready, _ := FirstRuntimeReady(ctx, configPath); ready {
				return nil
			}
			insp, inspErr := supervisor.InspectOwnerReadOnly(storeRoot)
			if inspErr == nil && insp.Locked && (!insp.HasReceipt || insp.ReceiptErr == nil) && awaitingOwner(insp.Record.Phase) {
				exited = nil
				continue
			}
			if err != nil {
				return fmt.Errorf("detached runtime launcher exited before readiness: %w", err)
			}
			return errors.New("detached runtime launcher exited before readiness")
		case <-ticker.C:
		}
	}
}
