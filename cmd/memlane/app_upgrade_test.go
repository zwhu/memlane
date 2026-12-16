package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/app"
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

func TestInAppRelaunchArgsAlwaysExplicit(t *testing.T) {
	if got := inAppRelaunchArgs("", "/Users/demo/Library/Application Support/Memlane/runtime.json"); !slices.Equal(got, []string{"app"}) {
		t.Fatalf("default launch must pass explicit [app], got %v", got)
	}
	if got := inAppRelaunchArgs("  ", ""); !slices.Equal(got, []string{"app"}) {
		t.Fatalf("whitespace config flag must pass explicit [app], got %v", got)
	}
	if got := inAppRelaunchArgs("/tmp/custom/runtime.json", "/tmp/custom/runtime.json"); !slices.Equal(got, []string{"app", "--config", "/tmp/custom/runtime.json"}) {
		t.Fatalf("explicit config launch must pass [app --config <path>], got %v", got)
	}
}

func TestMyGoInAppUpdaterAdapterWiringAndRelaunch(t *testing.T) {
	var (
		inAppStaged       atomic.Bool
		relaunchAfterQuit atomic.Bool
		keepDaemonCalls   int
		gotRelaunchArgs   []string
		gotProgress       [][2]int64
	)
	relaunchAfterQuit.Store(true)

	expected := &app.InAppUpdate{Version: "0.1.0-beta.10", Notes: "fixes"}
	installErr := errors.New("network reset")

	adapter := newMyGoInAppUpdater(mygoInAppUpdaterConfig{
		probeEnabled: func() bool { return true },
		check: func(ctx context.Context) (*app.InAppUpdate, error) {
			return expected, nil
		},
		install: func(ctx context.Context, update *app.InAppUpdate, onProgress func(downloaded, total int64)) error {
			if installErr != nil {
				return installErr
			}
			if onProgress != nil {
				onProgress(512, 1024)
				onProgress(1024, 1024)
			}
			return nil
		},
		relaunch: func(args ...string) {
			gotRelaunchArgs = slices.Clone(args)
		},
		prepareRelaunchKeepDaemon: func() {
			keepDaemonCalls++
		},
		inAppUpdateStaged: &inAppStaged,
		relaunchAfterQuit: &relaunchAfterQuit,
		relaunchArgs:      inAppRelaunchArgs("/tmp/dev/runtime.json", "/tmp/dev/runtime.json"),
	})

	if !adapter.ProbeEnabled() {
		t.Fatal("expected ProbeEnabled() to return true")
	}
	upd, err := adapter.Check(context.Background())
	require(t, err)
	if upd != expected {
		t.Fatalf("expected %+v, got %+v", expected, upd)
	}

	// Failed install must not mark staged or clear relaunchAfterQuit.
	if err := adapter.Install(context.Background(), upd, nil); !errors.Is(err, installErr) {
		t.Fatalf("expected install error %v, got %v", installErr, err)
	}
	if inAppStaged.Load() || !relaunchAfterQuit.Load() {
		t.Fatalf("failed install must not stage update: staged=%v relaunchAfterQuit=%v", inAppStaged.Load(), relaunchAfterQuit.Load())
	}

	// Successful install marks inAppStaged=true and clears relaunchAfterQuit.
	installErr = nil
	require(t, adapter.Install(context.Background(), upd, func(downloaded, total int64) {
		gotProgress = append(gotProgress, [2]int64{downloaded, total})
	}))
	if !inAppStaged.Load() || relaunchAfterQuit.Load() {
		t.Fatalf("successful install must set inAppStaged=true and clear relaunchAfterQuit: staged=%v relaunchAfterQuit=%v", inAppStaged.Load(), relaunchAfterQuit.Load())
	}
	if len(gotProgress) != 2 || gotProgress[1] != [2]int64{1024, 1024} {
		t.Fatalf("unexpected progress callbacks: %v", gotProgress)
	}

	// Relaunch prepares keep-daemon, enforces mutual exclusion, and passes explicit args.
	relaunchAfterQuit.Store(true)
	require(t, adapter.Relaunch())
	if keepDaemonCalls != 1 {
		t.Fatalf("expected PrepareRelaunchKeepDaemon called once, got %d", keepDaemonCalls)
	}
	if !inAppStaged.Load() || relaunchAfterQuit.Load() {
		t.Fatalf("Relaunch must enforce staged=true and relaunchAfterQuit=false: staged=%v relaunchAfterQuit=%v", inAppStaged.Load(), relaunchAfterQuit.Load())
	}
	if !slices.Equal(gotRelaunchArgs, []string{"app", "--config", "/tmp/dev/runtime.json"}) {
		t.Fatalf("unexpected explicit relaunch args: %v", gotRelaunchArgs)
	}

	// Default adapter with empty relaunchArgs must still pass explicit ["app"], never 0-arg.
	var defaultArgs []string
	defaultAdapter := newMyGoInAppUpdater(mygoInAppUpdaterConfig{
		relaunch: func(args ...string) { defaultArgs = slices.Clone(args) },
	})
	require(t, defaultAdapter.Relaunch())
	if !slices.Equal(defaultArgs, []string{"app"}) {
		t.Fatalf("expected explicit [app] for empty relaunchArgs, got %v", defaultArgs)
	}
}

func TestInAppUpdateStagedMutuallyExclusiveWithDiskUpdateCoordinator(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "Memlane.app", "Contents", "MacOS", "Memlane")
	require(t, os.MkdirAll(filepath.Dir(exe), 0o700))
	require(t, os.WriteFile(exe, []byte("memlane-v1"), 0o700))

	watcher := newDiskBinaryWatcher(exe, filepath.Join(dir, "runtime.json"))
	if watcher == nil {
		t.Fatal("expected disk watcher")
	}

	// Replace binary on disk.
	staged := exe + ".new"
	require(t, os.WriteFile(staged, []byte("memlane-v2"), 0o700))
	require(t, os.Rename(staged, exe))

	var (
		inAppStaged       atomic.Bool
		relaunchAfterQuit atomic.Bool
		pendingSet        int
		diskQuitCalls     int
		inAppRelaunchHit  int
	)
	inAppStaged.Store(true)

	coord := &diskUpdateCoordinator{
		watcher:           watcher,
		relaunchAfterQuit: &relaunchAfterQuit,
		inAppUpdateStaged: &inAppStaged,
		inAppRelaunch: func() {
			inAppRelaunchHit++
		},
		setPending: func(pending bool) {
			if pending {
				pendingSet++
			}
		},
		requestQuit: func(stopServices bool) {
			diskQuitCalls++
		},
	}

	// When inAppUpdateStaged is true, disk check is skipped and TriggerRelaunch delegates to inAppRelaunch.
	coord.checkSync()
	if pendingSet != 0 {
		t.Fatalf("expected disk check skipped when inAppUpdateStaged=true, pendingSet=%d", pendingSet)
	}
	coord.TriggerRelaunch()
	if inAppRelaunchHit != 1 || diskQuitCalls != 0 || relaunchAfterQuit.Load() {
		t.Fatalf("expected TriggerRelaunch to route to inAppRelaunch without disk quit: inApp=%d diskQuit=%d relaunchAfterQuit=%v",
			inAppRelaunchHit, diskQuitCalls, relaunchAfterQuit.Load())
	}

	// Post-Run spawn gate must block spawnRelaunchedApp whenever inAppUpdateStaged is true.
	relaunchAfterQuit.Store(true)
	if shouldSpawnDiskRelaunch(nil, &relaunchAfterQuit, &inAppStaged, watcher) {
		t.Fatal("shouldSpawnDiskRelaunch must return false when inAppUpdateStaged=true")
	}
	inAppStaged.Store(false)
	if !shouldSpawnDiskRelaunch(nil, &relaunchAfterQuit, &inAppStaged, watcher) {
		t.Fatal("shouldSpawnDiskRelaunch must return true for external disk replacement when inAppUpdateStaged=false")
	}
}

func TestHandleAppQuitCanceledRestoresQuitCoordinator(t *testing.T) {
	var (
		shutdownCalled atomic.Int32
		quitCalled     atomic.Int32
	)
	shutdownDone := make(chan struct{})
	quitCoord := newQuitCoordinator(
		func() bool { return false }, // KeepAliveOnQuit == false
		func(ctx context.Context) error {
			shutdownCalled.Add(1)
			close(shutdownDone)
			return nil
		},
		func() { quitCalled.Add(1) },
		2*time.Second,
		nil,
	)

	// Simulate staged in-app relaunch preparing keep-daemon, followed by OS/window canceling quit.
	quitCoord.PrepareRelaunchKeepDaemon()
	desktop := app.New(app.Config{ClientStateFile: filepath.Join(t.TempDir(), "client-state.json")}, nil)
	handleAppQuitCanceled(quitCoord, desktop)

	// Subsequent normal Cmd+Q must NOT skip stopping services (PreventDefault must be called to run shutdown).
	prevented := false
	quitCoord.HandleBeforeQuit(func() { prevented = true })
	if !prevented {
		t.Fatal("expected HandleBeforeQuit to prevent immediate quit and run daemon shutdown after OnQuitCanceled")
	}
	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown after canceled relaunch")
	}
	if shutdownCalled.Load() != 1 {
		t.Fatalf("expected daemon shutdown once, got %d", shutdownCalled.Load())
	}
}
