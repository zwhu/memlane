package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/daemon"
)

type FirstInstallation struct {
	Schema  int    `json:"schema"`
	StoreID string `json:"store_id"`
	Setup   bool   `json:"setup"`
}

type FirstRuntime struct {
	ConfigPath, StoreRoot, Resources, HostHome string
	Plan                                       Plan
	Executable                                 string
}

type firstRuntimeOptions struct {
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
	return daemon.Stop(ctx, daemon.StopOwnerOptions{StoreRoot: root, ConfigPath: config, Grace: opts.stopGrace, KillWait: opts.killWait})
}

// FirstRuntimeHandle tracks the daemon started or adopted by this desktop process.
type FirstRuntimeHandle struct {
	configPath, storeRoot string
	options               firstRuntimeOptions
	process               *os.Process
	done                  chan struct{}
	exitErr               error // published by closing done

	mu          sync.Mutex
	cancelStart context.CancelFunc
	stopping    bool
}

func (h *FirstRuntimeHandle) Owned() bool { return h != nil && h.process != nil }

func (h *FirstRuntimeHandle) exited() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

func (h *FirstRuntimeHandle) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.stopping = true
	if h.cancelStart != nil {
		h.cancelStart()
	}
	h.mu.Unlock()

	var err error
	if h.Owned() {
		err = daemon.StopDetached(ctx, h.process, h.done, h.options.stopGrace, h.options.killWait)
	} else {
		err = h.options.stopOwner(ctx, h.storeRoot, h.configPath)
	}
	if err == nil {
		firstRuntimeHandles.unregister(h)
	}
	return err
}

type runtimeHandleRegistry struct {
	locks          sync.Map // canonical store -> *sync.Mutex
	mu             sync.Mutex
	handles        map[string]*FirstRuntimeHandle
	nextStartupID  uint64
	startupCancels map[uint64]context.CancelFunc
}

var firstRuntimeHandles = &runtimeHandleRegistry{
	handles:        make(map[string]*FirstRuntimeHandle),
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

func (r *runtimeHandleRegistry) register(ctx context.Context, h *FirstRuntimeHandle, spec *daemon.SpawnOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if spec != nil {
		cmd, err := daemon.SpawnDetached(*spec)
		if err != nil {
			return err
		}
		h.process, h.done = cmd.Process, make(chan struct{})
		go func() {
			h.exitErr = cmd.Wait()
			close(h.done)
		}()
	}
	r.handles[h.storeRoot] = h
	return nil
}

func (r *runtimeHandleRegistry) unregister(h *FirstRuntimeHandle) {
	if h == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handles[h.storeRoot] == h {
		delete(r.handles, h.storeRoot)
	}
}

// TrackStartupContext derives a cancellable startup context that is canceled immediately
// when ShutdownAllFirstRuntimes runs, preventing in-flight setup/launch goroutines from
// spawning orphan background services during application quit.
func TrackStartupContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(cmp.Or(parent, context.Background()))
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
	for _, cancel := range registry.startupCancels {
		cancel()
	}
	handles := slices.Collect(maps.Values(registry.handles))
	registry.mu.Unlock()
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
	// External configurations may be readable to others.
	raw, err := readStateFile(configPath, 2<<20, false)
	var cfg struct {
		Root      string `json:"official_data"`
		StoreRoot string `json:"store_root"`
	}
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	cfg.Root = cmp.Or(cfg.StoreRoot, cfg.Root)
	if !filepath.IsAbs(cfg.Root) {
		return nil
	}
	if _, statErr := os.Stat(cfg.Root); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	if err := domain.ValidateStorePath(ctx, cfg.Root, configPath); err != nil {
		return err
	}
	return defaultFirstRuntimeOptions().stopOwner(ctx, cfg.Root, configPath)
}

func buildRecoverOptions(config firstRuntimeConfig, configPath string) daemon.RecoverOptions {
	options := daemon.RecoverOptions{StoreRoot: config.Root, ConfigPath: configPath}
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

// RecoverFirstRuntimeOwner archives a stale receipt after verifying its owner has exited.
func RecoverFirstRuntimeOwner(ctx context.Context, configPath string) (daemon.RecoverResult, error) {
	config, err := loadWritableRuntimeConfig(configPath)
	if err != nil {
		return daemon.RecoverResult{}, err
	}
	return daemon.RecoverStaleOwner(ctx, buildRecoverOptions(config, configPath))
}

func (prepared FirstRuntime) launcher() (daemon.SpawnOptions, error) {
	command := prepared.Executable
	var err error
	if command == "" {
		command, err = os.Executable()
	}
	if err != nil {
		return daemon.SpawnOptions{}, err
	}
	if !filepath.IsAbs(command) {
		return daemon.SpawnOptions{}, errors.New("首次运行入口必须为绝对路径")
	}
	return daemon.SpawnOptions{
		Command: command, Args: []string{"daemon", "--config", prepared.ConfigPath},
		Dir: prepared.Resources, Env: firstRuntimeLauncherEnv(prepared.HostHome), LogPath: launcherLogPath(prepared.ConfigPath),
	}, nil
}

func (config firstRuntimeConfig) checkControl(ctx context.Context, endpoint string) (map[string]any, error) {
	validOrigin, err := daemon.ValidateLoopbackURL(config.Control.URL)
	if err != nil {
		return nil, fatalFirstRuntimeReadiness{errors.New("首次服务地址必须为明确的本机端口")}
	}
	token, err := privateRead(config.Control.ManagementTokenFile)
	if err != nil {
		return nil, err
	}
	return daemon.LoopbackGetJSON(ctx, validOrigin, endpoint,
		map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(token))}, 3*time.Second)
}

// Configuration and identity errors cannot be resolved by waiting for the APIs.
type fatalFirstRuntimeReadiness struct{ error }

func (err fatalFirstRuntimeReadiness) Unwrap() error { return err.error }

func FirstRuntimeReady(ctx context.Context, configPath string) (bool, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return false, fatalFirstRuntimeReadiness{err}
	}
	ready, _, err := config.runtimeHealth(ctx, configPath)
	return ready, err
}

func (config firstRuntimeConfig) runtimeHealth(ctx context.Context, configPath string) (bool, map[string]any, error) {
	owner, err := daemon.VerifyOwnerRecord(ctx, config.Root, configPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil, nil
	case errors.Is(err, daemon.ErrOwnerMismatch):
		return false, nil, fatalFirstRuntimeReadiness{fmt.Errorf("首次服务所有权记录不同，保留现场: %w", err)}
	case errors.Is(err, daemon.ErrOwnerProcessChanged):
		return false, nil, fatalFirstRuntimeReadiness{fmt.Errorf("首次服务所有者已变化，保留原记录等待核对: %w", err)}
	case err != nil:
		return false, nil, err
	case owner.Phase == "" || !awaitingOwner(owner.Phase):
		return false, nil, nil
	}
	health, err := config.checkControl(ctx, "/api/health")
	if err == nil {
		pid, _ := health["owner_pid"].(float64)
		if pid <= 0 {
			if mon, monErr := config.checkControl(ctx, "/api/runtime/monitor"); monErr == nil {
				pid, _ = mon["owner_pid"].(float64)
			}
		}
		if int(pid) != owner.PID {
			return false, nil, nil
		}
		if (health["gateway_ok"] == true || health["gateway_ok"] == nil && health["ok"] == true) && health["engine_ok"] == true {
			return true, health, nil
		}
		if health["status"] == "exited" {
			detail, _ := health["engine_error"].(string)
			return false, nil, fatalFirstRuntimeReadiness{errors.New(RedactInstallerText(cmp.Or(detail, "记忆引擎在就绪前退出")))}
		}
		return false, health, nil
	}
	if owner.Phase == "starting" {
		if _, fatal := errors.AsType[fatalFirstRuntimeReadiness](err); fatal {
			return false, nil, err
		}
		return false, nil, nil
	}
	if statusErr, ok := errors.AsType[*daemon.HTTPStatusError](err); !ok || statusErr.StatusCode != 404 {
		return false, nil, err
	}
	projects, err := config.checkControl(ctx, "/api/projects")
	if err != nil {
		return false, nil, err
	}
	if _, ok := projects["revision"].(float64); !ok {
		return false, nil, errors.New("首次管理服务回执不完整")
	}
	return true, nil, nil
}

func StartFirstRuntimeDetached(ctx context.Context, prepared FirstRuntime) error {
	_, err := startFirstRuntime(ctx, prepared, defaultFirstRuntimeOptions())
	return err
}

func startFirstRuntime(ctx context.Context, prepared FirstRuntime, opts firstRuntimeOptions) (*FirstRuntimeHandle, error) {
	ctx, release := TrackStartupContext(ctx)
	defer release()
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return nil, err
	}
	store, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return launchFirstRuntime(ctx, prepared, config, opts, store)
}

func lockFirstRuntimeStore(storeRoot string) (string, func(), error) {
	canonicalStore := canonicalRuntimePath(storeRoot)
	storeMu := firstRuntimeHandles.storeMutex(canonicalStore)
	storeMu.Lock()
	upgradeLock, err := daemon.AcquireUpgradeLock(storeRoot)
	if err != nil {
		storeMu.Unlock()
		return "", nil, err
	}
	return canonicalStore, func() {
		_ = upgradeLock.Release()
		storeMu.Unlock()
	}, nil
}

func awaitingOwner(phase string) bool {
	return phase == "" || phase == "starting" || phase == "first_install_setup" || phase == "ready"
}

// launchFirstRuntime runs under the store's startup and upgrade locks.
func launchFirstRuntime(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig, opts firstRuntimeOptions, store string) (*FirstRuntimeHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h := firstRuntimeHandles.get(store)
	if h != nil && h.configPath != prepared.ConfigPath {
		return nil, daemon.ErrOwnerMismatch
	}
	if h != nil && h.exited() {
		firstRuntimeHandles.unregister(h)
		h = nil
	}
	if h == nil {
		inspection, err := daemon.InspectOwnerReadOnly(store)
		if err != nil {
			return nil, err
		}
		h = &FirstRuntimeHandle{configPath: prepared.ConfigPath, storeRoot: store, options: opts}
		var spawn *daemon.SpawnOptions
		if !inspection.Locked {
			if inspection.HasReceipt {
				if _, err := daemon.RecoverStaleOwner(ctx, buildRecoverOptions(config, prepared.ConfigPath)); err != nil {
					return nil, fmt.Errorf("首次服务所有权恢复未通过，保留现场：%w", err)
				}
			}
			spec, err := prepared.launcher()
			if err != nil {
				return nil, err
			}
			if err := validateManagedResourcePath(filepath.Dir(spec.LogPath)); err != nil {
				return nil, err
			}
			if err := launcherLogRedactor.TrimServiceLog(spec.LogPath, daemon.DefaultLogLimitBytes); err != nil {
				return nil, err
			}
			spawn = &spec
		}
		if err := firstRuntimeHandles.register(ctx, h, spawn); err != nil {
			return nil, err
		}
	}

	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return nil, context.Canceled
	}
	h.cancelStart = cancel
	h.mu.Unlock()

	err := waitFirstRuntime(wait, h, opts.readyPollInterval)
	h.mu.Lock()
	h.cancelStart = nil
	stopping := h.stopping
	h.mu.Unlock()
	switch {
	case stopping:
		return nil, context.Canceled
	case err == nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return h, err
	default:
		// An owned launcher may still need explicit shutdown after a terminal probe error.
		if !h.Owned() || h.exited() {
			firstRuntimeHandles.unregister(h)
		}
		return nil, err
	}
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

func waitFirstRuntime(ctx context.Context, h *FirstRuntimeHandle, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	done := h.done
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if done == nil {
			if err := inspectCompetingRuntimeOwner(h.storeRoot); err != nil {
				return err
			}
		}
		ready, err := FirstRuntimeReady(ctx, h.configPath)
		if ready {
			return ctx.Err()
		}
		if _, fatal := errors.AsType[fatalFirstRuntimeReadiness](err); fatal {
			if done == nil || !errors.Is(err, daemon.ErrOwnerProcessChanged) {
				return err
			}
			// An owned child may have exited immediately before Wait publishes its result.
			in, inspectErr := daemon.InspectOwnerReadOnly(h.storeRoot)
			if inspectErr != nil || in.Locked || in.Record.PID != h.process.Pid {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			if inspectCompetingRuntimeOwner(h.storeRoot) == nil {
				done = nil
				continue
			}
			exitErr := cmp.Or(h.exitErr, errors.New("daemon exited before readiness"))
			return fmt.Errorf("首次运行入口退出，保留日志与原库：%w", exitErr)
		case <-ticker.C:
		}
	}
}

func inspectCompetingRuntimeOwner(storeRoot string) error {
	inspection, err := daemon.InspectOwnerReadOnly(storeRoot)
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

var launcherLogRedactor = daemon.NewLogRedactor(daemon.RedactPattern{
	Pattern: regexp.MustCompile(`(?i)(X-Memlane-Management[ \t]*:[ \t]*)\S+`), Replacement: "${1}[REDACTED]",
})

func ReadLauncherLogTail(path string, lines int, bytes int64) ([]string, error) {
	return launcherLogRedactor.ReadLogTail(path, lines, bytes)
}

func RedactLauncherLogLine(line string) string {
	return launcherLogRedactor.RedactLine(line)
}

func ConfigureLauncherLogs(cfg *daemon.OwnerSessionConfig) {
	cfg.LogDir = filepath.Dir(launcherLogPath(cfg.ConfigPath))
	cfg.LogRedactor = launcherLogRedactor
}
