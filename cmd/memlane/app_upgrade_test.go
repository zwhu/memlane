package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/kit/daemon"
)

func TestDaemonOwnerConfigRecordsExecutableIdentityWithoutFirstInstall(t *testing.T) {
	store := t.TempDir()
	cfg := runtimeConfig{Path: filepath.Join(store, "runtime.json"), StoreRoot: store, GatewayURL: "http://127.0.0.1:18792"}
	ownerCfg := daemonOwnerConfig(cfg)
	var meta bootstrap.RuntimeOwnerMetadata
	require(t, json.Unmarshal(ownerCfg.OwnerMetadata, &meta))
	if meta.ExecutablePath == "" || len(meta.ExecutableHash) != 64 || meta.RuntimeConfig != cfg.Path {
		t.Fatalf("expected executable identity in non-first-install metadata, got %+v", meta)
	}
}

func TestDiskBinaryWatcherDetectsInPlaceReplacement(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "Memlane.app", "Contents", "MacOS", "Memlane")
	require(t, os.MkdirAll(filepath.Dir(exe), 0o700))
	require(t, os.WriteFile(exe, []byte("memlane-v1"), 0o700))

	// Tempdir .app paths must be disabled for host production configs, but enabled for matching tempdir configs.
	if w := newDiskBinaryWatcher(exe, "/Users/demo/Library/Application Support/Memlane/runtime.json"); w != nil {
		t.Fatalf("expected ephemeral .app watcher for host config to be nil, got %+v", w)
	}
	if w := newDiskBinaryWatcher("/usr/local/bin/memlane", filepath.Join(dir, "runtime.json")); w != nil {
		t.Fatalf("expected non-.app path watcher to be nil, got %+v", w)
	}

	watcher := newDiskBinaryWatcher(exe, filepath.Join(dir, "runtime.json"))
	if watcher == nil {
		t.Fatal("expected watcher for isolated tempdir .app bundle with tempdir config")
	}
	if watcher.CheckDiskChanged() {
		t.Fatal("unchanged file reported changed")
	}

	// Touching mtime with identical contents must not trigger a false upgrade.
	future := time.Now().Add(2 * time.Second)
	require(t, os.Chtimes(exe, future, future))
	if watcher.CheckDiskChanged() {
		t.Fatal("identical content with updated mtime reported changed")
	}

	// Atomic replace with different binary bytes must be detected immediately.
	staged := exe + ".new"
	require(t, os.WriteFile(staged, []byte("memlane-v2-upgraded"), 0o700))
	require(t, os.Rename(staged, exe))
	if !watcher.CheckDiskChanged() {
		t.Fatal("expected replaced binary to be detected as changed")
	}
	if !watcher.CheckDiskChanged() {
		t.Fatal("expected detected state to persist")
	}
}

func TestBuildRelaunchSpawnOptions(t *testing.T) {
	cfgPath := "/Users/demo/Library/Application Support/Memlane/runtime.json"
	bundleOpt := buildRelaunchSpawnOptions("/Applications/Memlane.app/Contents/MacOS/Memlane", cfgPath, nil)
	if bundleOpt.Command != "/bin/sh" || !slices.Contains(bundleOpt.Args, "/Applications/Memlane.app") ||
		!strings.Contains(bundleOpt.Args[1], "/usr/bin/open -n") ||
		bundleOpt.LogPath != "/Users/demo/Library/Application Support/Memlane/runtime-logs/relaunch.log" {
		t.Fatalf("unexpected bundle relaunch options: %+v", bundleOpt)
	}

	bundleArgsOpt := buildRelaunchSpawnOptions("/Applications/Memlane.app/Contents/MacOS/Memlane", cfgPath, []string{"--config", "/tmp/rt.json"})
	wantArgsTail := []string{"/Applications/Memlane.app", "app", "--config", "/tmp/rt.json"}
	if len(bundleArgsOpt.Args) < len(wantArgsTail) ||
		!slices.Equal(bundleArgsOpt.Args[len(bundleArgsOpt.Args)-len(wantArgsTail):], wantArgsTail) ||
		!strings.Contains(bundleArgsOpt.Args[1], "--args") || !filepath.IsAbs(bundleArgsOpt.LogPath) {
		t.Fatalf("unexpected bundle relaunch options with args: %+v", bundleArgsOpt)
	}

	// Fallback log path when configPath is empty must satisfy daemon.OpenPrivateLog (even when TMPDIR is /tmp).
	rawOpt := buildRelaunchSpawnOptions("/opt/memlane/bin/memlane", "", []string{"--config", "/tmp/rt.json"})
	if rawOpt.Command != "/bin/sh" || !slices.Contains(rawOpt.Args, "/opt/memlane/bin/memlane") ||
		!slices.Contains(rawOpt.Args, "app") || !filepath.IsAbs(rawOpt.LogPath) {
		t.Fatalf("unexpected raw relaunch options: %+v", rawOpt)
	}
	logFile, err := daemon.OpenPrivateLog(rawOpt.LogPath)
	require(t, err)
	require(t, logFile.Close())
}

func TestDiskUpdateCoordinatorShowsBannerAndKeepsDaemonOnRelaunch(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "Memlane.app", "Contents", "MacOS", "Memlane")
	require(t, os.MkdirAll(filepath.Dir(exe), 0o700))
	require(t, os.WriteFile(exe, []byte("memlane-v1"), 0o700))

	watcher := newDiskBinaryWatcher(exe, filepath.Join(dir, "runtime.json"))
	if watcher == nil {
		t.Fatal("expected disk watcher")
	}

	var (
		relaunchAfterQuit atomic.Bool
		pendingSet        int
		quitCalls         int
		stopServicesArg   = true
		logs              []string
	)
	coord := &diskUpdateCoordinator{
		watcher:           watcher,
		relaunchAfterQuit: &relaunchAfterQuit,
		setPending: func(pending bool) {
			if pending {
				pendingSet++
			}
		},
		requestQuit: func(stopServices bool) {
			quitCalls++
			stopServicesArg = stopServices
		},
		logf: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	}

	// No change yet: neither banner nor quit.
	coord.checkSync()
	if pendingSet != 0 || quitCalls != 0 || relaunchAfterQuit.Load() {
		t.Fatalf("unexpected action before change: pending=%d quit=%d relaunch=%v", pendingSet, quitCalls, relaunchAfterQuit.Load())
	}

	// Replace binary on disk: must surface banner instead of silently killing the foreground window.
	staged := exe + ".new"
	require(t, os.WriteFile(staged, []byte("memlane-v2"), 0o700))
	require(t, os.Rename(staged, exe))
	coord.checkSync()
	coord.checkSync()
	if pendingSet != 2 || quitCalls != 0 || relaunchAfterQuit.Load() {
		t.Fatalf("disk update must show banner without silent quit: pending=%d quit=%d relaunch=%v", pendingSet, quitCalls, relaunchAfterQuit.Load())
	}
	if len(logs) != 1 {
		t.Fatalf("expected deduplicated detection log, got %v", logs)
	}

	// User confirms relaunch: must keep background daemon alive (stopServices=false) and be idempotent.
	coord.TriggerRelaunch()
	coord.TriggerRelaunch()
	if !relaunchAfterQuit.Load() || quitCalls != 1 || stopServicesArg {
		t.Fatalf("expected idempotent relaunch with stopServices=false, got relaunch=%v quitCalls=%d stopServices=%v",
			relaunchAfterQuit.Load(), quitCalls, stopServicesArg)
	}
}

func TestAttachAppRuntimeLogWritesPrivateLog(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	var stderr bytes.Buffer
	cleanup := attachAppRuntimeLog(cfgPath, &stderr)
	log.Printf("app-runtime-log-smoke-marker")
	cleanup()

	logPath := appLogPath(cfgPath)
	info, err := os.Stat(logPath)
	require(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions for %s, got %o", logPath, info.Mode().Perm())
	}
	data, err := os.ReadFile(logPath)
	require(t, err)
	if !strings.Contains(string(data), "app-runtime-log-smoke-marker") || !strings.Contains(stderr.String(), "app-runtime-log-smoke-marker") {
		t.Fatalf("expected marker in both app.log and stderr, file=%q stderr=%q", string(data), stderr.String())
	}
}
