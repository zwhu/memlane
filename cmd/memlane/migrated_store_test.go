package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMigratedStoreStartupRequiresRecordedDirectoryAndBusinessDatabase(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	t.Setenv("HOME", home)
	old := filepath.Join(home, "old")
	newRoot := filepath.Join(home, ".memlane", "library")
	state := filepath.Join(filepath.Dir(newRoot), ".library-migration")
	require(t, os.MkdirAll(state, 0o700))
	require(t, os.Mkdir(newRoot, 0o700))
	require(t, os.Symlink(newRoot, old))
	info, err := os.Stat(newRoot)
	require(t, err)
	stat := info.Sys().(*syscall.Stat_t)
	receipt, err := json.Marshal(map[string]any{"old": old, "new": newRoot, "device": uint32(stat.Dev), "inode": stat.Ino})
	require(t, err)
	require(t, os.WriteFile(filepath.Join(state, "migration.json"), receipt, 0o600))
	db := make([]byte, 100)
	copy(db, "SQLite format 3\x00")
	require(t, os.WriteFile(filepath.Join(newRoot, "memlane.sqlite3"), db, 0o600))
	require(t, (runtimeConfig{StoreRoot: newRoot, OfficialData: old}).validateMigratedStore())
	require(t, (runtimeConfig{StoreRoot: filepath.Join(home, "isolated")}).validateMigratedStore())
	if err := (runtimeConfig{StoreRoot: old, OfficialData: home}).validateMigratedStore(); err == nil || !strings.Contains(err.Error(), "目录身份不同") {
		t.Fatalf("divergent engine and business library were accepted: %v", err)
	}

	require(t, os.Remove(old))
	require(t, (runtimeConfig{StoreRoot: newRoot, OfficialData: newRoot}).validateMigratedStore())
	require(t, os.Rename(newRoot, old))
	require(t, os.Symlink(old, newRoot))
	cfg := runtimeConfig{StoreRoot: old, OfficialData: newRoot}
	require(t, cfg.validateMigratedStore())
	require(t, os.Remove(filepath.Join(old, "memlane.sqlite3")))
	if err := cfg.validateMigratedStore(); err == nil || !strings.Contains(err.Error(), "业务数据库") {
		t.Fatalf("startup with missing SQLite file = %v", err)
	}
	nativeCfg := runtimeConfig{Engine: "native", ExplicitStore: newRoot, ExplicitGateway: "http://127.0.0.1:18790"}
	if err := serveDaemon(t.Context(), nativeCfg, false, io.Discard); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
		t.Fatalf("native daemon accepted legacy path: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(old, "memlane.sqlite3")); !os.IsNotExist(err) {
		t.Fatalf("startup created a replacement SQLite database: %v", err)
	}
	require(t, os.Remove(newRoot))
	require(t, os.Rename(old, filepath.Join(home, "displaced")))
	if err := cfg.validateMigratedStore(); err == nil || !strings.Contains(err.Error(), "无法访问已迁移记忆库") {
		t.Fatalf("startup with missing physical library = %v", err)
	}
	if err := serveDaemon(t.Context(), nativeCfg, false, io.Discard); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
		t.Fatalf("native daemon accepted legacy path: %v", err)
	}
	if _, err := os.Lstat(newRoot); !os.IsNotExist(err) {
		t.Fatalf("native daemon created a replacement library: %v", err)
	}

	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("startup created a replacement library: %v", err)
	}
}
