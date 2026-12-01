package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testGuard(t *testing.T) diskGuard {
	t.Helper()
	g := newDiskGuard(canonicalPath(t.TempDir()))
	g.tempDir = filepath.Join(g.root, "temp")
	mkdirTest(t, g.tempDir)
	empty := func() ([]string, error) { return nil, nil }
	g.activeArgs, g.worktrees, g.mappedFiles = empty, empty, empty
	g.diskFree = func(string) (uint64, error) { return 150 * gib, nil }
	g.dirSize = func(string) (uint64, error) { return 100 * gib, nil }
	g.getenv = func(string) string { return "" }
	g.now = func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	g.stdout, g.stderr = io.Discard, io.Discard
	return g
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mkdirTest(t *testing.T, path string) {
	t.Helper()
	must(t, os.MkdirAll(path, 0755))
}

func putTest(t *testing.T, path, body string) {
	t.Helper()
	mkdirTest(t, filepath.Dir(path))
	must(t, os.WriteFile(path, []byte(body), 0600))
}

func jsonTest(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	must(t, err)
	putTest(t, path, string(data))
}

func payloadTest(t *testing.T, path string) {
	t.Helper()
	putTest(t, path, "")
	must(t, os.Truncate(path, 8*1024*1024))
}

func existsTest(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if want {
		must(t, err)
	} else if !os.IsNotExist(err) {
		t.Fatalf("%s should be absent, stat error: %v", path, err)
	}
}

func TestDailyOfficialDataAndModelSurvive(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	original := filepath.Join(g.tempDir, "memlane-original")
	runtime := filepath.Join(original, "initialization/client/official")
	data, model := filepath.Join(runtime, "cognee"), filepath.Join(runtime, "components/embedding")
	database, weights := filepath.Join(data, "system/cognee_db"), filepath.Join(model, "model.onnx")
	old := filepath.Join(g.tempDir, "memlane-unused/model.onnx")
	for _, path := range []string{database, weights, old} {
		payloadTest(t, path)
	}
	alias := filepath.Join(g.root, "official-alias")
	must(t, os.Symlink(data, alias))
	environment := filepath.Join(g.root, ".local/daily/environment.json")
	config := filepath.Join(g.root, ".local/daily/runtime.json")
	jsonTest(t, environment, map[string]string{"HF_HOME": model, "DEFAULT_USER_PASSWORD": "synthetic-private"})
	jsonTest(t, config, map[string]string{"official_data": alias, "service_environment_file": environment})
	g.activeArgs = func() ([]string, error) {
		return []string{"123 python official_service_dev.py --config " + config}, nil
	}
	result, err := g.pruneHistory()
	must(t, err)
	existsTest(t, database, true)
	existsTest(t, weights, true)
	existsTest(t, old, false)
	if !slices.Contains(result.SkippedActive, original) {
		t.Fatal(result)
	}
}

func TestExplicitDependenciesProtectTemporaryRuntime(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	runtime := filepath.Join(g.tempDir, "memlane-owned/MemlaneRuntime.app")
	mkdirTest(t, runtime)
	putTest(t, g.dependencies, filepath.Join(runtime, "Contents/bin/helper")+"\n")
	_, err := g.pruneHistory()
	must(t, err)
	existsTest(t, runtime, true)
}

func TestCacheDependencyAndInvalidConfigFailClosed(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	library := filepath.Join(g.root, ".cache/cognee-service-build/runtime/libpython.dylib")
	putTest(t, library, "preserved")
	config := filepath.Join(g.root, ".local/daily/runtime.json")
	jsonTest(t, config, map[string]string{"python": library})
	removed, err := g.trimCaches(0)
	must(t, err)
	if len(removed) != 0 {
		t.Fatal(removed)
	}
	putTest(t, config, "{broken-private-config")
	if _, err := g.trimCaches(0); err != errRuntimeDependencies {
		t.Fatalf("unexpected error: %v", err)
	}
	existsTest(t, library, true)
}

func TestMappedDaemonAndExplicitDependenciesSurvive(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	owner := filepath.Join(g.root, "build/owner/MemlaneOwner.app")
	dependency := filepath.Join(g.root, "build/dependency/MemlaneDependency.app")
	old := filepath.Join(g.root, "build/old/MemlaneOld.app")
	for _, path := range []string{owner, dependency, old} {
		mkdirTest(t, path)
	}
	putTest(t, g.dependencies, dependency+"\n")
	g.activeArgs = func() ([]string, error) { return []string{"123 memlaned"}, nil }
	g.mappedFiles = func() ([]string, error) {
		return []string{"p123", "n" + filepath.Join(owner, "Contents/Resources/bin/memlaned")}, nil
	}
	_, err := g.pruneHistory()
	must(t, err)
	existsTest(t, owner, true)
	existsTest(t, dependency, true)
	existsTest(t, old, false)
}

func TestPruningProtectsWorktreeLatestEvidenceAndActiveRoots(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	build := filepath.Join(g.root, "build")
	for _, name := range []string{"old", "prototype", "latest", "active"} {
		folder := filepath.Join(build, name)
		payloadTest(t, filepath.Join(folder, "model.onnx"))
		payloadTest(t, filepath.Join(folder, "image.png"))
		putTest(t, filepath.Join(folder, "report.json"), "{}")
	}
	app := filepath.Join(build, "old/MemlaneP1.app")
	putTest(t, filepath.Join(app, "tiny"), "synthetic")
	outside := filepath.Join(g.root, "outside")
	payloadTest(t, outside)
	link := filepath.Join(build, "old/link")
	must(t, os.Symlink(outside, link))
	putTest(t, g.retained, filepath.Join(build, "latest")+"\n")
	g.worktrees = func() ([]string, error) { return []string{filepath.Join(build, "prototype")}, nil }
	g.activeArgs = func() ([]string, error) { return []string{"123 " + filepath.Join(build, "active/daemon")}, nil }
	result, err := g.pruneHistory()
	must(t, err)
	if !slices.Equal(result.RemovedFiles, []string{filepath.Join(build, "old/model.onnx")}) ||
		!slices.Equal(result.RemovedBundles, []string{app}) || result.LogicalBytes != 8*1024*1024 {
		t.Fatal(result)
	}
	existsTest(t, outside, true)
	existsTest(t, link, true)
	existsTest(t, app, false)
	for _, name := range []string{"old", "prototype", "latest", "active"} {
		folder := filepath.Join(build, name)
		existsTest(t, filepath.Join(folder, "report.json"), true)
		existsTest(t, filepath.Join(folder, "image.png"), true)
		existsTest(t, filepath.Join(folder, "model.onnx"), name != "old")
	}
}

func TestRelativeActivePathAndConcurrentTasks(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	path := filepath.Join(g.root, "build/new-output")
	if !g.busy(path, []string{"123 python3 scripts/build-client.py --out build/new-output"}) {
		t.Fatal("relative active path missed")
	}
	line := "123 /usr/bin/python3 " + filepath.Join(g.root, "scripts/task.py") + " -- command"
	g.getenv = func(string) string { return "124" }
	for _, process := range []string{line, "123 /usr/bin/python3 scripts/task.py -- command", "123 /tmp/devtool task -- command", "123 devtool go-exec go build", "123 /bin/sh scripts/devtool.sh go-exec go build", "123 scripts/devtool.sh task -- command"} {
		if !g.otherTasks([]string{process}) {
			t.Fatalf("competing task missed: %s", process)
		}
	}
	g.getenv = func(string) string { return "123" }
	if g.otherTasks([]string{line}) {
		t.Fatal("owner counted as competitor")
	}
}

func TestLowSpaceRejectsTask(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	var stderr bytes.Buffer
	g.stderr = &stderr
	g.diskFree = func(string) (uint64, error) { return 49 * gib, nil }
	if g.run(false, false) != 1 || !strings.Contains(stderr.String(), "磁盘不足50 GiB") {
		t.Fatal(stderr.String())
	}
}

func TestSufficientSpacePermitsTask(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	var stdout bytes.Buffer
	g.stdout = &stdout
	g.diskFree = func(string) (uint64, error) { return 50 * gib, nil }
	if g.run(false, false) != 0 {
		t.Fatal("threshold rejected")
	}
	var report map[string]json.RawMessage
	must(t, json.Unmarshal(stdout.Bytes(), &report))
	if len(report) != 4 || !bytes.Equal(report["cache_cleanup"], []byte("[]")) {
		t.Fatal(stdout.String())
	}
}

func TestFinishPreservesOutputForVerification(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	output := filepath.Join(g.root, "build/candidate/runtime")
	for _, name := range []string{"memlane-cognee-service", "libpython.dylib"} {
		payloadTest(t, filepath.Join(output, name))
	}
	if g.run(false, true) != 0 {
		t.Fatal("finish failed")
	}
	for _, name := range []string{"memlane-cognee-service", "libpython.dylib"} {
		existsTest(t, filepath.Join(output, name), true)
	}
	existsTest(t, filepath.Join(g.root, "build/disk-cleanup/20261120-120000.json"), true)
}
