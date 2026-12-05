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
	stopGrace         time.Duration
	killWait          time.Duration
}

func defaultFirstRuntimeOptions() firstRuntimeOptions {
	return firstRuntimeOptions{
		readyPollInterval: 150 * time.Millisecond,
		stopGrace:         10 * time.Second,
		killWait:          3 * time.Second,
	}
}

func (opts firstRuntimeOptions) stopOwner(ctx context.Context, root, config string) error {
	return supervisor.StopVerifiedOwner(ctx, root, config, opts.stopGrace, opts.killWait)
}

// FirstRuntimeHandle supports inspection and explicit shutdown of a supervised runtime.
type FirstRuntimeHandle struct {
	configPath string
	storeRoot  string
	attached   bool
	options    firstRuntimeOptions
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

// Shutdown cancels startup and stops the supervised process group or verified external owner.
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
	if h.Owned() {
		h.sup.MarkStopping()
	}
	if cancel != nil {
		cancel()
	}
	if h.Owned() {
		return h.sup.Stop(ctx)
	}
	if h.attached && h.storeRoot != "" && h.configPath != "" {
		return h.options.stopOwner(ctx, h.storeRoot, h.configPath)
	}
	return nil
}

type runtimeHandleRegistry struct {
	locks          sync.Map // canonical store -> *sync.Mutex
	mu             sync.Mutex
	handles        map[string]*FirstRuntimeHandle
	active         map[*FirstRuntimeHandle]struct{}
	nextStartupID  uint64
	startupCancels map[uint64]context.CancelFunc
}

var firstRuntimeHandles = &runtimeHandleRegistry{
	handles:        make(map[string]*FirstRuntimeHandle),
	active:         make(map[*FirstRuntimeHandle]struct{}),
	startupCancels: make(map[uint64]context.CancelFunc),
}

func (r *runtimeHandleRegistry) storeMutex(canonicalStore string) *sync.Mutex {
	mutex, _ := r.locks.LoadOrStore(canonicalStore, new(sync.Mutex))
	return mutex.(*sync.Mutex)
}

func (r *runtimeHandleRegistry) get(canonicalStore string) *FirstRuntimeHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handles[canonicalStore]
}

func (r *runtimeHandleRegistry) register(h *FirstRuntimeHandle) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[h] = struct{}{}
	r.handles[h.storeRoot] = h
}

func (r *runtimeHandleRegistry) unregister(h *FirstRuntimeHandle) {
	if h == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, h)
	if r.handles[h.storeRoot] == h {
		delete(r.handles, h.storeRoot)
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
		return resolved
	}
	return filepath.Clean(path)
}

// ShutdownAllFirstRuntimes cancels any in-flight runtime startups and cleanly shuts down
// every owned or attached supervised runtime tracked by this process.
// Intended as the explicit-quit shutdown hook for desktop callers.
func ShutdownAllFirstRuntimes(ctx context.Context) error {
	registry := firstRuntimeHandles
	registry.mu.Lock()
	cancels := slices.Collect(maps.Values(registry.startupCancels))
	handles := slices.Collect(maps.Keys(registry.active))
	registry.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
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
	if err := checkNativeStoreLocation(cfg.Root); err != nil {
		return err
	}
	return defaultFirstRuntimeOptions().stopOwner(ctx, cfg.Root, configPath)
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
	config, err := loadWritableRuntimeConfig(configPath)
	if err != nil {
		return supervisor.RecoverResult{}, err
	}
	return supervisor.RecoverStaleOwner(ctx, buildRecoverOptions(config, configPath))
}

func (prepared FirstRuntime) launcher() (supervisor.ServiceSpec, error) {
	command := prepared.Executable
	var err error
	if command == "" {
		command, err = os.Executable()
	}
	if err != nil {
		return supervisor.ServiceSpec{}, err
	}
	if !filepath.IsAbs(command) {
		return supervisor.ServiceSpec{}, errors.New("首次运行入口必须为绝对路径")
	}
	return supervisor.ServiceSpec{
		Role: "launcher", Command: command, Args: []string{"daemon", "--config", prepared.ConfigPath},
		Dir: prepared.Resources, Env: firstRuntimeLauncherEnv(prepared.HostHome), LogPath: launcherLogPath(prepared.ConfigPath),
	}, nil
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
	if statusErr, ok := errors.AsType[*supervisor.HTTPStatusError](err); ok {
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
		if _, fatal := errors.AsType[fatalFirstRuntimeReadiness](err); fatal {
			return false, err
		}
		return false, nil
	}
	if statusErr, ok := errors.AsType[*supervisor.HTTPStatusError](err); !ok || statusErr.StatusCode != 404 {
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

// StartFirstRuntime starts or attaches to a supervised runtime, preserving it on timeout.
func StartFirstRuntime(ctx context.Context, prepared FirstRuntime) error {
	_, err := StartFirstRuntimeHandle(ctx, prepared)
	return err
}

// StartFirstRuntimeHandle starts or attaches to the service stack and returns a handle.
func StartFirstRuntimeHandle(ctx context.Context, prepared FirstRuntime, opts ...firstRuntimeOption) (*FirstRuntimeHandle, error) {
	ctx, release := TrackStartupContext(ctx)
	defer release()
	return startFirstRuntime(ctx, prepared, false, opts)
}

// StartFirstRuntimeDetached leaves the launcher running if readiness outlasts ctx.
func StartFirstRuntimeDetached(ctx context.Context, prepared FirstRuntime) error {
	_, err := startFirstRuntime(ctx, prepared, true, nil)
	return err
}

func startFirstRuntime(ctx context.Context, prepared FirstRuntime, detached bool, opts []firstRuntimeOption) (*FirstRuntimeHandle, error) {
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return nil, err
	}
	if detached && prepared.ActivationFile != "" {
		return nil, errors.New("detached runtime startup cannot perform activation")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prepared.ActivationFile != "" && prepared.ActivationFile != filepath.Join(config.Root, firstActivationFilename) {
		return nil, errors.New("首次启用回执位置不同")
	}

	options := resolveFirstRuntimeOptions(opts)
	canonicalStore, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if detached {
		return nil, startFirstRuntimeDetachedLocked(ctx, prepared, config)
	}
	if prepared.ActivationFile != "" {
		return startFirstRuntimeActivation(ctx, prepared, config, options, canonicalStore)
	}
	return startFirstRuntimeHandleLocked(ctx, prepared, config, options, canonicalStore)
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

var errFirstRuntimePending = errors.New("首次服务就绪尚未确认，进度及所有权记录已保留")

func interruptedStartup(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func launcherExitError(err error) error {
	if exited, ok := errors.AsType[*supervisor.ExitedBeforeReadyError](err); ok {
		return fmt.Errorf("首次运行入口退出，保留日志与原库：%v", exited)
	}
	return err
}

func awaitingOwner(phase string) bool {
	return phase == "" || phase == "starting" || phase == "first_install_setup" || phase == "ready"
}

// startFirstRuntimeHandleLocked requires both the store mutex and upgrade lock.
func startFirstRuntimeHandleLocked(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig, cfgOpts firstRuntimeOptions, canonicalStore string) (*FirstRuntimeHandle, error) {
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

	if existing.Owned() {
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
				if _, exited := errors.AsType[*supervisor.ExitedBeforeReadyError](err); exited {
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
		options: cfgOpts, attached: inspection.Locked,
	}
	if handle.attached {
		return handle.start(ctx, func(waitCtx context.Context) error {
			return supervisor.WaitReady(waitCtx, nil, readyCheck, 0, cfgOpts.readyPollInterval, false)
		})
	}
	firstRuntimeHandles.unregister(existing)
	if err := recoverRuntimeOwner(ctx, inspection, config, prepared.ConfigPath); err != nil {
		return nil, fmt.Errorf("首次服务所有权恢复未通过，保留现场：%w", err)
	}

	spec, err := prepared.launcher()
	if err != nil {
		return nil, err
	}
	phaseOnReady := "ready"
	if config.First.Setup {
		phaseOnReady = "first_install_setup"
	}

	spec.ReadyCheck, spec.HealthCheck = readyCheck, healthCheck
	spec.StopGrace, spec.KillWait = cfgOpts.stopGrace, cfgOpts.killWait
	handle.sup = supervisor.New(supervisor.Config{
		StoreRoot:         prepared.StoreRoot,
		ConfigPath:        prepared.ConfigPath,
		PhaseOnReady:      phaseOnReady,
		CompletionURL:     config.CompletionURL,
		ControlURL:        config.Control.URL,
		LogDir:            filepath.Dir(spec.LogPath),
		LogLimitBytes:     cfgOpts.logLimitBytes,
		MonitorInterval:   cfgOpts.monitorInterval,
		ReadyPollInterval: cfgOpts.readyPollInterval,
		HealthTimeout:     3 * time.Second,
		ExternalOwner:     true,
		KeepOnTimeout:     true,
	})
	return handle.start(ctx, func(startCtx context.Context) error {
		return handle.sup.Start(startCtx, []supervisor.ServiceSpec{spec})
	})
}

func recoverRuntimeOwner(ctx context.Context, inspection supervisor.OwnerInspection, config firstRuntimeConfig, configPath string) error {
	if !inspection.HasReceipt {
		return nil
	}
	_, err := supervisor.RecoverStaleOwner(ctx, buildRecoverOptions(config, configPath))
	return err
}

// Register before waiting or spawning so explicit shutdown can cancel startup.
func (h *FirstRuntimeHandle) start(ctx context.Context, wait func(context.Context) error) (*FirstRuntimeHandle, error) {
	ctx, cancel := context.WithCancel(ctx)
	h.cancelStart = cancel
	firstRuntimeHandles.register(h)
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
	return h, err
}

func validateFirstRuntimeLaunch(prepared FirstRuntime) (firstRuntimeConfig, error) {
	for _, path := range []string{prepared.ConfigPath, prepared.StoreRoot, prepared.Resources, prepared.HostHome} {
		if !filepath.IsAbs(path) {
			return firstRuntimeConfig{}, errors.New("首次运行参数必须为明确的绝对路径")
		}
	}
	config, err := loadWritableRuntimeConfig(prepared.ConfigPath)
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

// startFirstRuntimeDetachedLocked requires both the store mutex and upgrade lock.
func startFirstRuntimeDetachedLocked(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig) error {
	inspection, err := supervisor.InspectOwnerReadOnly(prepared.StoreRoot)
	if err != nil {
		return err
	}
	if inspection.Locked {
		return waitFirstRuntimeDetached(ctx, prepared.StoreRoot, prepared.ConfigPath, nil)
	}
	if err := recoverRuntimeOwner(ctx, inspection, config, prepared.ConfigPath); err != nil {
		return err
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
	spec, err := prepared.launcher()
	if err != nil {
		return err
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, spec.Env
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = cmd.Start()
	_ = logFile.Close()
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
			if err := inspectCompetingRuntimeOwner(storeRoot); err != nil {
				return err
			}
		}
		ready, readyErr := FirstRuntimeReady(ctx, configPath)
		if ready {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, fatal := errors.AsType[fatalFirstRuntimeReadiness](readyErr); fatal {
			return readyErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			if ready, _ := FirstRuntimeReady(ctx, configPath); ready {
				return nil
			}
			if inspectCompetingRuntimeOwner(storeRoot) == nil {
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

func inspectCompetingRuntimeOwner(storeRoot string) error {
	inspection, err := supervisor.InspectOwnerReadOnly(storeRoot)
	switch {
	case err != nil:
		return err
	case !inspection.Locked:
		return errors.New("competing runtime owner exited before readiness")
	case inspection.ReceiptErr != nil:
		return inspection.ReceiptErr
	case inspection.HasReceipt && !awaitingOwner(inspection.Record.Phase):
		return fmt.Errorf("competing runtime owner entered unexpected phase %q before readiness", inspection.Record.Phase)
	default:
		return nil
	}
}
