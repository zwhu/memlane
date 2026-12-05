package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyStoreAliasesNeverCreateReplacementLibrary(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	t.Setenv("HOME", home)
	old := filepath.Join(home, "old")
	newRoot := filepath.Join(home, ".memlane", "library")
	require(t, os.MkdirAll(old, 0o700))
	require(t, os.MkdirAll(filepath.Dir(newRoot), 0o700))
	require(t, os.Symlink(old, newRoot))
	nativeCfg := runtimeConfig{Engine: "native", ExplicitStore: newRoot, ExplicitGateway: "http://127.0.0.1:18790"}
	if err := serveDaemon(t.Context(), nativeCfg, io.Discard); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
		t.Fatalf("native daemon accepted legacy path: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(old, "memlane.sqlite3")); !os.IsNotExist(err) {
		t.Fatalf("startup created a replacement SQLite database: %v", err)
	}
	require(t, os.Remove(newRoot))
	require(t, os.Rename(old, filepath.Join(home, "displaced")))
	if err := serveDaemon(t.Context(), nativeCfg, io.Discard); err == nil || !strings.Contains(err.Error(), "overlaps with Cognee library") {
		t.Fatalf("native daemon accepted legacy path: %v", err)
	}
	if _, err := os.Lstat(newRoot); !os.IsNotExist(err) {
		t.Fatalf("native daemon created a replacement library: %v", err)
	}

	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("startup created a replacement library: %v", err)
	}
}
