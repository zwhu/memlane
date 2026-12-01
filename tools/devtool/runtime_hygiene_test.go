package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDeferredFinishSkipsNewReceiptAndPrunesOldOnes(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	logDir := filepath.Join(g.root, "build/disk-cleanup")
	metadata := []string{"retained-package.txt", "retained-dependencies.txt", "manual-audit.json"}
	for _, name := range metadata {
		putTest(t, filepath.Join(logDir, name), "keep\n")
	}
	receiptNamedDir := filepath.Join(logDir, "20261101-000000.json")
	mkdirTest(t, receiptNamedDir)
	link := filepath.Join(logDir, "20261101-000001.json")
	must(t, os.Symlink(filepath.Join(logDir, metadata[0]), link))
	var names []string
	for i := range 105 {
		name := fmt.Sprintf("20261110-00%02d%02d.json", i/60, i%60)
		names = append(names, name)
		putTest(t, filepath.Join(logDir, name), "{}")
	}
	g.activeArgs = func() ([]string, error) { return []string{"999999 devtool task -- command"}, nil }
	if g.run(false, true) != 0 {
		t.Fatal("finish failed")
	}
	entries, err := os.ReadDir(logDir)
	must(t, err)
	var regular []string
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			regular = append(regular, entry.Name())
		}
	}
	want := append(names[5:], metadata...)
	slices.Sort(want)
	if !slices.Equal(regular, want) {
		t.Fatalf("receipts: %v", regular)
	}
	existsTest(t, receiptNamedDir, true)
	existsTest(t, link, true)
}

func TestDevDaemonsDoNotBlockCleanupButCompetingTasksAndCompilersDo(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	task, dev := filepath.Join(g.root, "scripts/task.py"), filepath.Join(g.root, "scripts/dev.py")
	daemons := []string{
		"100 /usr/bin/python3 " + task + " -- /usr/bin/python3 " + dev + " start --config /tmp/runtime.json",
		"101 python3 scripts/task.py -- python3 scripts/dev.py start --no-ui",
		"102 python3 " + task + " -- python3 " + dev + " --config /tmp/runtime.json",
		"103 python3 scripts/task.py -- python3 scripts/dev.py setup --config /tmp/runtime.json",
		"104 devtool task -- /tmp/memlane dev start",
		"105 /bin/sh scripts/devtool.sh task -- memlane dev start",
	}
	if g.otherTasks(daemons) {
		t.Fatal("daemon counted as a competing task")
	}
	for _, line := range []string{
		"200 /usr/bin/python3 " + task + " -- sh scripts/go.sh test ./...",
		"201 python3 scripts/task.py -- python3 -m unittest",
		"202 python3 " + task + " -- python3 " + dev + " prepare --component-root /tmp/c",
	} {
		if !g.otherTasks(append(slices.Clone(daemons), line)) {
			t.Fatalf("task missed: %s", line)
		}
	}
	g.activeArgs = func() ([]string, error) {
		return []string{"300 " + filepath.Join(g.root, ".local/toolchains/go-1.27.4/go/bin/go") + " test ./..."}, nil
	}
	result, err := g.trimCaches(0)
	must(t, err)
	if !slices.Equal(result, []string{compilerDeferred}) {
		t.Fatal(result)
	}
}

func TestRetainedDependenciesProtectProjectControlAndOpenCode(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	config := filepath.Join(g.root, ".local/daily/runtime.json")
	daily := filepath.Dir(config)
	plugin, opencode := filepath.Join(g.root, "plugins/project"), filepath.Join(g.root, "plugins/opencode")
	registry, token := filepath.Join(daily, "projects.json"), filepath.Join(daily, "mgmt.token")
	agentA, agentB := filepath.Join(daily, "agent-a.token"), filepath.Join(daily, "agent-b.token")
	store := filepath.Join(g.root, "store")
	jsonTest(t, config, map[string]any{
		"store_root": store, "opencode_plugin_dir": opencode,
		"project_control": map[string]any{"plugin_dir": plugin, "registry_file": registry, "management_token_file": token,
			"agent_control_token_files": map[string]string{"codex": agentA, "opencode": agentB}},
	})
	deps, err := g.retainedDependencies()
	must(t, err)
	for _, path := range []string{plugin, opencode, registry, token, agentA, agentB, store} {
		if !slices.Contains(deps, path) || !protectedPath(path, deps) {
			t.Errorf("dependency missed: %s", path)
		}
	}
	jsonTest(t, config, map[string]any{"project_control": map[string]string{"plugin_dir": "relative/plugin"}})
	if _, err := g.retainedDependencies(); err != errRuntimeDependencies {
		t.Fatalf("relative path accepted: %v", err)
	}
}
