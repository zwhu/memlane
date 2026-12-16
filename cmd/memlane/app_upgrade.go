package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/zwhu/memlane/app"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/kit/daemon"
)

type diskBinaryWatcher struct {
	path        string
	mu          sync.Mutex
	initialInfo os.FileInfo
	initialHash string
	detected    bool
}

// newDiskBinaryWatcher records the initial stat and SHA-256 of a managed .app
// bundle executable for configPath so wake-up events can detect in-place disk
// replacement without background polling.
func newDiskBinaryWatcher(exePath, configPath string) *diskBinaryWatcher {
	if !bootstrap.IsManagedAppBundleForConfig(exePath, configPath) {
		return nil
	}
	return newDiskBinaryWatcherForPath(exePath)
}

func newDiskBinaryWatcherForPath(exePath string) *diskBinaryWatcher {
	cleaned := filepath.Clean(exePath)
	info, err := os.Stat(cleaned)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		resolved = cleaned
	}
	var hash string
	if curPath, curErr := bootstrap.CurrentExecutablePath(); curErr == nil && curPath == resolved {
		hash, err = bootstrap.CurrentExecutableHash()
	} else {
		hash, err = bootstrap.FileSHA256(cleaned)
	}
	if err != nil || hash == "" {
		return nil
	}
	return &diskBinaryWatcher{
		path:        cleaned,
		initialInfo: info,
		initialHash: hash,
	}
}

func (w *diskBinaryWatcher) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// CheckDiskChanged performs a lightweight stat check and only hashes the file
// on disk when its inode, size, or modification time changed.
func (w *diskBinaryWatcher) CheckDiskChanged() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.detected {
		return true
	}
	info, err := os.Stat(w.path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if os.SameFile(w.initialInfo, info) &&
		info.Size() == w.initialInfo.Size() &&
		info.ModTime().Equal(w.initialInfo.ModTime()) {
		return false
	}
	newHash, err := bootstrap.FileSHA256(w.path)
	if err != nil || newHash == "" {
		return false
	}
	if newHash != w.initialHash {
		w.detected = true
		return true
	}
	w.initialInfo = info
	return false
}

const appRuntimeLogLimitBytes int64 = 4 * 1024 * 1024

func appLogPath(configPath string) string {
	if trimmed := strings.TrimSpace(configPath); trimmed != "" {
		if absCfg, err := filepath.Abs(trimmed); err == nil {
			return filepath.Join(filepath.Dir(absCfg), "runtime-logs", "app.log")
		}
	}
	return ""
}

func attachAppRuntimeLog(configPath string, stderr io.Writer) func() {
	path := appLogPath(configPath)
	if path == "" {
		return func() {}
	}
	_ = (*daemon.LogRedactor)(nil).TrimServiceLog(path, appRuntimeLogLimitBytes)
	file, err := daemon.OpenPrivateLog(path)
	if err != nil {
		return func() {}
	}
	prev := log.Writer()
	if stderr != nil {
		log.SetOutput(io.MultiWriter(stderr, file))
	} else {
		log.SetOutput(file)
	}
	return func() {
		log.SetOutput(prev)
		_ = file.Close()
	}
}

type diskUpdateCoordinator struct {
	watcher           *diskBinaryWatcher
	relaunchAfterQuit *atomic.Bool
	inAppUpdateStaged *atomic.Bool
	inAppRelaunch     func()
	updateUI          func(func())
	setPending        func(bool)
	requestQuit       func(stopServices bool)
	logf              func(string, ...any)

	relaunchStarted atomic.Bool
	checkRunning    atomic.Bool
	updateLogged    atomic.Bool
}

func (c *diskUpdateCoordinator) TriggerRelaunch() {
	if c == nil {
		return
	}
	if c.inAppUpdateStaged != nil && c.inAppUpdateStaged.Load() {
		if c.inAppRelaunch != nil {
			c.inAppRelaunch()
		}
		return
	}
	if !c.relaunchStarted.CompareAndSwap(false, true) {
		return
	}
	if c.relaunchAfterQuit != nil {
		c.relaunchAfterQuit.Store(true)
	}
	if c.logf != nil && c.watcher != nil {
		c.logf("触发应用重启以加载磁盘新版二进制（保留后台服务由新版热替换）：path=%s", c.watcher.Path())
	}
	// Keep the running local daemon alive across app relaunch so the new UI
	// hydrates immediately on launch and hot-swaps a stale daemon in place.
	if c.requestQuit != nil {
		c.requestQuit(false)
	}
}

func (c *diskUpdateCoordinator) CheckAsync() {
	if c == nil || c.watcher == nil || c.relaunchStarted.Load() ||
		(c.inAppUpdateStaged != nil && c.inAppUpdateStaged.Load()) ||
		!c.checkRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.checkRunning.Store(false)
		c.checkSync()
	}()
}

func (c *diskUpdateCoordinator) checkSync() {
	if c == nil || c.watcher == nil || c.relaunchStarted.Load() ||
		(c.inAppUpdateStaged != nil && c.inAppUpdateStaged.Load()) {
		return
	}
	if !c.watcher.CheckDiskChanged() {
		return
	}
	if c.logf != nil && c.updateLogged.CompareAndSwap(false, true) {
		c.logf("检测到磁盘应用二进制已更新，展示顶部重启生效横幅：path=%s", c.watcher.Path())
	}
	apply := func() {
		if c.relaunchStarted.Load() || (c.inAppUpdateStaged != nil && c.inAppUpdateStaged.Load()) {
			return
		}
		if c.setPending != nil {
			c.setPending(true)
		}
	}
	if c.updateUI != nil {
		c.updateUI(apply)
		return
	}
	apply()
}

// inAppRelaunchArgs returns explicit clean arguments for mygo.App.Relaunch so
// Launch Services never forwards stale os.Args (such as -psn_0_...).
func inAppRelaunchArgs(configFlag, configuration string) []string {
	if strings.TrimSpace(configFlag) == "" {
		return []string{"app"}
	}
	return []string{"app", "--config", cmp.Or(strings.TrimSpace(configuration), strings.TrimSpace(configFlag))}
}

// shouldSpawnDiskRelaunch gates the legacy disk-binary relaunch helper so it
// never races mygo.Updater's installAfterExit helper once an in-app update is staged.
func shouldSpawnDiskRelaunch(runErr error, relaunchAfterQuit, inAppUpdateStaged *atomic.Bool, diskWatcher *diskBinaryWatcher) bool {
	if runErr != nil || diskWatcher == nil || relaunchAfterQuit == nil || !relaunchAfterQuit.Load() {
		return false
	}
	if inAppUpdateStaged != nil && inAppUpdateStaged.Load() {
		return false
	}
	return true
}

func handleAppQuitCanceled(quitCoord *daemon.QuitCoordinator, desktop *app.App) {
	if quitCoord != nil {
		quitCoord.HandleQuitCanceled()
	}
	if desktop != nil {
		if desktop.Update != nil {
			desktop.Update(desktop.HandleInAppRelaunchCanceled)
		} else {
			desktop.HandleInAppRelaunchCanceled()
		}
	}
}

type mygoInAppUpdaterConfig struct {
	probeEnabled              func() bool
	check                     func(ctx context.Context) (*app.InAppUpdate, error)
	install                   func(ctx context.Context, update *app.InAppUpdate, onProgress func(downloaded, total int64)) error
	relaunch                  func(args ...string)
	prepareRelaunchKeepDaemon func()
	inAppUpdateStaged         *atomic.Bool
	relaunchAfterQuit         *atomic.Bool
	relaunchArgs              []string
	logf                      func(string, ...any)
}

type mygoInAppUpdater struct {
	probeEnabled              func() bool
	check                     func(ctx context.Context) (*app.InAppUpdate, error)
	install                   func(ctx context.Context, update *app.InAppUpdate, onProgress func(downloaded, total int64)) error
	relaunch                  func(args ...string)
	prepareRelaunchKeepDaemon func()
	inAppUpdateStaged         *atomic.Bool
	relaunchAfterQuit         *atomic.Bool
	relaunchArgs              []string
	logf                      func(string, ...any)
}

func newMyGoInAppUpdater(cfg mygoInAppUpdaterConfig) *mygoInAppUpdater {
	if cfg.probeEnabled == nil {
		cfg.probeEnabled = mygo.Updater.Enabled
	}
	if cfg.check == nil {
		cfg.check = func(ctx context.Context) (*app.InAppUpdate, error) {
			upd, err := mygo.Updater.Check(ctx)
			if err != nil || upd == nil {
				return nil, err
			}
			return &app.InAppUpdate{
				Version: upd.Version,
				Notes:   upd.Notes,
				Raw:     upd,
			}, nil
		}
	}
	if cfg.install == nil {
		cfg.install = func(ctx context.Context, update *app.InAppUpdate, onProgress func(downloaded, total int64)) error {
			if update == nil {
				return errors.New("missing update payload")
			}
			raw, ok := update.Raw.(*mygo.Update)
			if !ok || raw == nil {
				return errors.New("invalid mygo update payload")
			}
			return raw.Install(ctx, onProgress)
		}
	}
	if cfg.relaunch == nil {
		cfg.relaunch = mygo.App.Relaunch
	}
	args := slices.Clone(cfg.relaunchArgs)
	if len(args) == 0 {
		args = []string{"app"}
	}
	return &mygoInAppUpdater{
		probeEnabled:              cfg.probeEnabled,
		check:                     cfg.check,
		install:                   cfg.install,
		relaunch:                  cfg.relaunch,
		prepareRelaunchKeepDaemon: cfg.prepareRelaunchKeepDaemon,
		inAppUpdateStaged:         cfg.inAppUpdateStaged,
		relaunchAfterQuit:         cfg.relaunchAfterQuit,
		relaunchArgs:              args,
		logf:                      cfg.logf,
	}
}

func (u *mygoInAppUpdater) ProbeEnabled() bool {
	if u == nil || u.probeEnabled == nil {
		return false
	}
	return u.probeEnabled()
}

func (u *mygoInAppUpdater) Check(ctx context.Context) (*app.InAppUpdate, error) {
	if u == nil || u.check == nil {
		return nil, errors.New("in-app updater unavailable")
	}
	return u.check(ctx)
}

func (u *mygoInAppUpdater) Install(ctx context.Context, update *app.InAppUpdate, onProgress func(downloaded, total int64)) error {
	if u == nil || u.install == nil {
		return errors.New("in-app updater unavailable")
	}
	if err := u.install(ctx, update, onProgress); err != nil {
		return err
	}
	if u.inAppUpdateStaged != nil {
		u.inAppUpdateStaged.Store(true)
	}
	if u.relaunchAfterQuit != nil {
		u.relaunchAfterQuit.Store(false)
	}
	if u.logf != nil && update != nil {
		u.logf("应用内更新已暂存，等待重启生效：version=%s", update.Version)
	}
	return nil
}

func (u *mygoInAppUpdater) Relaunch() error {
	if u == nil || u.relaunch == nil {
		return errors.New("in-app updater unavailable")
	}
	if u.inAppUpdateStaged != nil {
		u.inAppUpdateStaged.Store(true)
	}
	if u.relaunchAfterQuit != nil {
		u.relaunchAfterQuit.Store(false)
	}
	if u.prepareRelaunchKeepDaemon != nil {
		u.prepareRelaunchKeepDaemon()
	}
	if u.logf != nil {
		u.logf("触发应用内更新重启（保留后台服务由新版热替换）：args=%v", u.relaunchArgs)
	}
	u.relaunch(u.relaunchArgs...)
	return nil
}

func relaunchLogPath(configPath string) string {
	if trimmed := strings.TrimSpace(configPath); trimmed != "" {
		if absCfg, err := filepath.Abs(trimmed); err == nil {
			return filepath.Join(filepath.Dir(absCfg), "runtime-logs", "relaunch.log")
		}
	}
	tmp := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	return filepath.Join(filepath.Clean(tmp), fmt.Sprintf("memlane-relaunch-%d", os.Getuid()), "relaunch.log")
}

func buildRelaunchSpawnOptions(exePath, configPath string, origArgs []string) daemon.SpawnOptions {
	cleaned := filepath.Clean(exePath)
	logPath := relaunchLogPath(configPath)
	if bundleRoot, ok := bootstrap.AppBundleRootFromExecutable(cleaned); ok {
		args := []string{"-c", `sleep 0.4; exec /usr/bin/open -n "$1"`, "_", bundleRoot}
		if len(origArgs) > 0 {
			appArgs := origArgs
			if appArgs[0] != "app" {
				appArgs = append([]string{"app"}, origArgs...)
			}
			args = append([]string{"-c", `bundle="$1"; shift; sleep 0.4; exec /usr/bin/open -n "$bundle" --args "$@"`, "_", bundleRoot}, appArgs...)
		}
		return daemon.SpawnOptions{
			Command: "/bin/sh",
			Args:    args,
			Dir:     filepath.Dir(bundleRoot),
			Env:     os.Environ(),
			LogPath: logPath,
		}
	}
	appArgs := origArgs
	if len(appArgs) == 0 || appArgs[0] != "app" {
		appArgs = append([]string{"app"}, origArgs...)
	}
	args := append([]string{"-c", `sleep 0.4; exec "$@"`, "_", cleaned}, appArgs...)
	return daemon.SpawnOptions{
		Command: "/bin/sh",
		Args:    args,
		Dir:     filepath.Dir(cleaned),
		Env:     os.Environ(),
		LogPath: logPath,
	}
}

func spawnRelaunchedApp(exePath, configPath string, origArgs []string) error {
	cmd, err := daemon.SpawnDetached(buildRelaunchSpawnOptions(exePath, configPath, origArgs))
	if err != nil {
		return err
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return nil
}
