package main

import (
	"os"
	"path/filepath"
	"sync"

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
// bundle executable so wake-up events can detect in-place disk replacement
// without background polling.
func newDiskBinaryWatcher(exePath string) *diskBinaryWatcher {
	if !bootstrap.IsManagedAppBundleExecutable(exePath) {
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
	hash, err := bootstrap.FileSHA256(cleaned)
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

func relaunchLogPath(configPath string) string {
	if configPath != "" && filepath.IsAbs(configPath) {
		return filepath.Join(filepath.Dir(configPath), "runtime-logs", "relaunch.log")
	}
	return filepath.Join(os.TempDir(), "memlane-relaunch.log")
}

func buildRelaunchSpawnOptions(exePath, configPath string, origArgs []string) daemon.SpawnOptions {
	cleaned := filepath.Clean(exePath)
	logPath := relaunchLogPath(configPath)
	if bundleRoot, ok := bootstrap.AppBundleRootFromExecutable(cleaned); ok {
		args := []string{"-c", `sleep 0.4; exec /usr/bin/open -n "$1"`, "_", bundleRoot}
		if len(origArgs) > 0 {
			args = append([]string{"-c", `bundle="$1"; shift; sleep 0.4; exec /usr/bin/open -n "$bundle" --args "$@"`, "_", bundleRoot}, origArgs...)
		}
		return daemon.SpawnOptions{
			Command: "/bin/sh",
			Args:    args,
			Dir:     filepath.Dir(bundleRoot),
			Env:     os.Environ(),
			LogPath: logPath,
		}
	}
	args := append([]string{"-c", `sleep 0.4; exec "$@"`, "_", cleaned, "app"}, origArgs...)
	return daemon.SpawnOptions{
		Command: "/bin/sh",
		Args:    args,
		Dir:     filepath.Dir(cleaned),
		Env:     os.Environ(),
		LogPath: logPath,
	}
}

func spawnRelaunchedApp(exePath, configPath string, origArgs []string) error {
	_, err := daemon.SpawnDetached(buildRelaunchSpawnOptions(exePath, configPath, origArgs))
	return err
}
