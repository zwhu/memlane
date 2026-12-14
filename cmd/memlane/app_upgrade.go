package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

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
	updateUI          func(func())
	setPending        func(bool)
	requestQuit       func(stopServices bool)
	logf              func(string, ...any)

	relaunchStarted atomic.Bool
	checkRunning    atomic.Bool
	updateLogged    atomic.Bool
}

func (c *diskUpdateCoordinator) TriggerRelaunch() {
	if c == nil || !c.relaunchStarted.CompareAndSwap(false, true) {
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
	if c == nil || c.watcher == nil || c.relaunchStarted.Load() || !c.checkRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.checkRunning.Store(false)
		c.checkSync()
	}()
}

func (c *diskUpdateCoordinator) checkSync() {
	if c == nil || c.watcher == nil || c.relaunchStarted.Load() {
		return
	}
	if !c.watcher.CheckDiskChanged() {
		return
	}
	if c.logf != nil && c.updateLogged.CompareAndSwap(false, true) {
		c.logf("检测到磁盘应用二进制已更新，展示顶部重启生效横幅：path=%s", c.watcher.Path())
	}
	apply := func() {
		if c.relaunchStarted.Load() {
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
