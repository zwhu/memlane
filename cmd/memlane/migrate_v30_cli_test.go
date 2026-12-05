package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/daemon"
)

func TestMigrateV30CLI(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(root string, want int, flags ...string) map[string]any {
		t.Helper()
		var output, stderr bytes.Buffer
		args := append([]string{"migrate-v30", "--store-root", root}, flags...)
		if code := runSetup(ctx, args, &output, &stderr); code != want {
			t.Fatalf("migrate exit %d, wanted %d, response %s", code, want, output.String())
		}
		if stderr.Len() > 0 || strings.Contains(output.String(), root) {
			t.Fatal("migration response leaked local details")
		}
		var result map[string]any
		check(json.Unmarshal(output.Bytes(), &result))
		return result
	}
	root := t.TempDir()
	legacy, err := legacymigrate.OpenV29ForTest(filepath.Join(root, "memlane.sqlite3"))
	check(err)
	check(legacy.Close())
	fixture, err := os.ReadFile(filepath.Join("..", "..", "core", "engine", "native", "testdata", "schema_v0.sql"))
	check(err)
	db, err := sql.Open("sqlite", filepath.Join(root, "memory.sqlite3"))
	check(err)
	_, err = db.ExecContext(ctx, string(fixture))
	check(err)
	check(db.Close())
	snapshot := func() map[string]string {
		t.Helper()
		entries, err := os.ReadDir(root)
		check(err)
		files := map[string]string{}
		for _, entry := range entries {
			if !entry.IsDir() {
				content, err := os.ReadFile(filepath.Join(root, entry.Name()))
				check(err)
				files[entry.Name()] = string(content)
			}
		}
		return files
	}
	before := snapshot()
	preview := run(root, 0)
	info := preview["inspection"].(map[string]any)
	if info["domain_version"] != float64(29) || info["native_version"] != float64(0) || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("dry run failed to report old versions without writing")
	}
	run(root, 2, "--dry-run", "--apply")
	owner, err := daemon.AcquireOwner(root)
	check(err)
	t.Cleanup(func() { check(owner.Release()) })
	before = snapshot()
	locked := run(root, 1, "--dry-run")["inspection"].(map[string]any)
	if locked["running_lock_blocked"] != true || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("dry run did not detect the lock without writing")
	}
	if run(root, 1, "--apply")["error"] != "store_locked" {
		t.Fatal("apply did not reject an active owner")
	}
	check(owner.Release())
	applied := run(root, 0, "--apply")["migration"].(map[string]any)
	if applied["target_version"] != float64(30) || applied["backup_retained"] != true {
		t.Fatal("apply did not report the target and backup")
	}
	backups := filepath.Join(root, "backups")
	entries, err := os.ReadDir(backups)
	check(err)
	if len(entries) != 1 || !entries[0].IsDir() {
		t.Fatal("expected one backup")
	}
	backup := filepath.Join(backups, entries[0].Name())
	t.Cleanup(func() { check(os.Chmod(backup, 0700)) })
	infoFile, err := os.Stat(filepath.Join(backup, "memory.sqlite3"))
	check(err)
	if infoFile.Mode().Perm()&0222 != 0 {
		t.Fatal("backup should be read-only")
	}
	before = snapshot()
	verified := run(root, 0, "--verify")["inspection"].(map[string]any)
	if len(verified["checks"].([]any)) != 3 || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("verify did not complete the three checks without writing")
	}
	if run(root, 0, "--apply")["migration"].(map[string]any)["already_migrated"] != true {
		t.Fatal("apply should be safely repeatable")
	}
	historical := t.TempDir()
	check(os.WriteFile(filepath.Join(historical, "cache.db"), nil, 0600))
	beforeEntries, err := os.ReadDir(historical)
	check(err)
	if run(historical, 1, "--dry-run")["inspection"].(map[string]any)["historical_store_blocked"] != true {
		t.Fatal("dry run did not detect a historical store")
	}
	run(historical, 1, "--apply")
	afterEntries, err := os.ReadDir(historical)
	check(err)
	if len(beforeEntries) != len(afterEntries) {
		t.Fatal("historical store was modified")
	}
}
