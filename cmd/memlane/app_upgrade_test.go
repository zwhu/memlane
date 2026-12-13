package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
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

	// Tempdir .app paths are ephemeral so production constructor disables watching.
	if w := newDiskBinaryWatcher(exe); w != nil {
		t.Fatalf("expected ephemeral path watcher to be nil, got %+v", w)
	}
	if w := newDiskBinaryWatcher("/usr/local/bin/memlane"); w != nil {
		t.Fatalf("expected non-.app path watcher to be nil, got %+v", w)
	}

	watcher := newDiskBinaryWatcherForPath(exe)
	if watcher == nil {
		t.Fatal("expected watcher for existing file")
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
	if !slices.Contains(bundleArgsOpt.Args, "--config") || !slices.Contains(bundleArgsOpt.Args, "/tmp/rt.json") ||
		!strings.Contains(bundleArgsOpt.Args[1], "--args") || !filepath.IsAbs(bundleArgsOpt.LogPath) {
		t.Fatalf("unexpected bundle relaunch options with args: %+v", bundleArgsOpt)
	}

	rawOpt := buildRelaunchSpawnOptions("/opt/memlane/bin/memlane", "", []string{"--config", "/tmp/rt.json"})
	if rawOpt.Command != "/bin/sh" || !slices.Contains(rawOpt.Args, "/opt/memlane/bin/memlane") ||
		!slices.Contains(rawOpt.Args, "app") || !filepath.IsAbs(rawOpt.LogPath) {
		t.Fatalf("unexpected raw relaunch options: %+v", rawOpt)
	}
}
