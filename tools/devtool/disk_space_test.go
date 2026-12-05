package main

import (
	"bytes"
	"encoding/json"
	"io"
	"iter"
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
	g.activeArgs, g.worktrees, g.mappedFiles = linesFixture(), linesFixture(), linesFixture()
	g.diskFree = func(string) (uint64, error) { return 150 * gib, nil }
	g.dirSize = func(string) (uint64, error) { return 100 * gib, nil }
	g.getenv = func(string) string { return "" }
	g.now = func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	g.stdout, g.stderr = io.Discard, io.Discard
	return g
}

func must(t *testing.T, err error) {
	t.Helper()
	require(t, err == nil, "%+v", err)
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
	data := result(json.Marshal(value)).must(t)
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
	runtime := atPath(filepath.Join(original, "initialization/client/official"))
	data, model := runtime("cognee"), runtime("components/embedding")
	database, weights := runtime("cognee/system/cognee_db"), runtime("components/embedding/model.onnx")
	old := filepath.Join(g.tempDir, "memlane-unused/model.onnx")
	for _, path := range []string{database, weights, old} {
		payloadTest(t, path)
	}
	root := atPath(g.root)
	alias, environment, config := root("official-alias"), root(".local/daily/environment.json"), root(".local/daily/runtime.json")
	must(t, os.Symlink(data, alias))
	jsonTest(t, environment, map[string]string{"HF_HOME": model, "DEFAULT_USER_PASSWORD": "synthetic-private"})
	jsonTest(t, config, map[string]string{"official_data": alias, "service_environment_file": environment})
	g.activeArgs = linesFixture("123 python official_service_dev.py --config " + config)
	receipt := result(g.pruneHistory()).must(t)
	require(t, slices.Contains(receipt.SkippedActive, original), "%+v", receipt)
	checkPaths(t, []string{database, weights}, []string{old})
}

func TestCacheDependencyAndInvalidConfigFailClosed(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	library := filepath.Join(g.root, ".cache/cognee-service-build/runtime/libpython.dylib")
	putTest(t, library, "preserved")
	config := filepath.Join(g.root, ".local/daily/runtime.json")
	jsonTest(t, config, map[string]string{"python": library})
	removed := result(g.trimCaches(0)).must(t)
	require(t, len(removed) == 0, "%+v", removed)
	putTest(t, config, "{broken-private-config")
	_, err := g.trimCaches(0)
	requireEqual(t, err, errRuntimeDependencies)
	existsTest(t, library, true)
}

func TestHistoryProtectsMappedDaemonAndExplicitDependencies(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	owner := filepath.Join(g.root, "build/owner/MemlaneOwner.app")
	dependency := filepath.Join(g.root, "build/dependency/MemlaneDependency.app")
	temporary := filepath.Join(g.tempDir, "memlane-owned/MemlaneRuntime.app")
	old := filepath.Join(g.root, "build/old/MemlaneOld.app")
	for _, path := range []string{owner, dependency, temporary, old} {
		mkdirTest(t, path)
	}
	putTest(t, g.dependencies, dependency+"\n"+filepath.Join(temporary, "Contents/bin/helper")+"\n")
	g.activeArgs = linesFixture("123 memlaned")
	g.mappedFiles = linesFixture("p123", "n"+filepath.Join(owner, "Contents/Resources/bin/memlaned"))
	result(g.pruneHistory()).must(t)
	checkPaths(t, []string{owner, dependency, temporary}, []string{old})
}

func TestPruningProtectsWorktreeLatestEvidenceAndActiveRoots(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	build := atPath(filepath.Join(g.root, "build"))
	for _, name := range []string{"old", "prototype", "latest", "active"} {
		payloadTest(t, build(name+"/model.onnx"))
		payloadTest(t, build(name+"/image.png"))
		putTest(t, build(name+"/report.json"), "{}")
	}
	app, outside, link := build("old/MemlaneP1.app"), filepath.Join(g.root, "outside"), build("old/link")
	writeTestFile(t, app, "tiny", "synthetic")
	payloadTest(t, outside)
	must(t, os.Symlink(outside, link))
	putTest(t, g.retained, build("latest")+"\n")
	g.worktrees, g.activeArgs = linesFixture(build("prototype")), linesFixture("123 "+build("active/daemon"))
	receipt := result(g.pruneHistory()).must(t)
	requireEqual(t, receipt.RemovedFiles, []string{build("old/model.onnx")})
	requireEqual(t, receipt.RemovedBundles, []string{app})
	requireEqual(t, receipt.LogicalBytes, uint64(8*1024*1024))
	checkPaths(t, []string{outside, link}, []string{app})
	for _, name := range []string{"old", "prototype", "latest", "active"} {
		checkPaths(t, []string{build(name + "/report.json"), build(name + "/image.png")}, nil)
		existsTest(t, build(name+"/model.onnx"), name != "old")
	}
}

func TestRelativeActivePathAndConcurrentTasks(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	path := filepath.Join(g.root, "build/new-output")
	require(t, g.busy(path, []string{"123 python3 scripts/build-client.py --out build/new-output"}), "relative active path missed")
	line := "123 /usr/bin/python3 " + filepath.Join(g.root, "scripts/task.py") + " -- command"
	g.getenv = func(string) string { return "124" }
	for _, process := range []string{line, "123 /usr/bin/python3 scripts/task.py -- command", "123 /tmp/devtool task -- command", "123 devtool go-exec go build", "123 /bin/sh scripts/devtool.sh go-exec go build", "123 scripts/devtool.sh task -- command"} {
		require(t, g.otherTasks([]string{process}), "competing task missed: %s", process)
	}
	g.getenv = func(string) string { return "123" }
	require(t, !g.otherTasks([]string{line}), "owner counted as competitor")
}

func TestDiskSpacePreflightThreshold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		free uint64
		exit int
	}{
		{49 * gib, 1}, {50 * gib, 0},
	} {
		g := testGuard(t)
		var stdout, stderr bytes.Buffer
		g.stdout, g.stderr = &stdout, &stderr
		g.diskFree = func(string) (uint64, error) { return tc.free, nil }
		requireEqual(t, g.run(false, false), tc.exit)
		if tc.exit != 0 {
			require(t, strings.Contains(stderr.String(), "磁盘不足50 GiB"), "%s", &stderr)
			continue
		}
		var report map[string]json.RawMessage
		must(t, json.Unmarshal(stdout.Bytes(), &report))
		require(t, len(report) == 4 && string(report["cache_cleanup"]) == "[]", "%s", &stdout)
	}
}

func TestFinishPreservesOutputForVerification(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	root := atPath(g.root)
	output := []string{root("build/candidate/runtime/memlane-cognee-service"), root("build/candidate/runtime/libpython.dylib")}
	for _, path := range output {
		payloadTest(t, path)
	}
	requireEqual(t, g.run(false, true), 0)
	checkPaths(t, append(output, root("build/disk-cleanup/20261120-120000.json")), nil)
}

func checkPaths(t *testing.T, retained, removed []string) {
	t.Helper()
	for _, path := range retained {
		existsTest(t, path, true)
	}
	for _, path := range removed {
		existsTest(t, path, false)
	}
}

func atPath(root string) func(string) string {
	return func(rel string) string { return filepath.Join(root, rel) }
}

func require(t *testing.T, ok bool, message string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(message, args...)
	}
}

func expect(t *testing.T, ok bool, message string, args ...any) {
	t.Helper()
	if !ok {
		t.Errorf(message, args...)
	}
}

func putFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		putTest(t, filepath.Join(root, rel), content)
	}
}
func writeTestFile(t *testing.T, root, rel, source string) {
	t.Helper()
	putTest(t, filepath.Join(root, rel), source)
}

type testResult[T any] struct {
	value T
	err   error
}

func result[T any](value T, err error) testResult[T] { return testResult[T]{value, err} }
func (r testResult[T]) must(t *testing.T) T {
	t.Helper()
	must(t, r.err)
	return r.value
}
func (r testResult[T]) fails(t *testing.T, detail string) {
	t.Helper()
	requireError(t, r.err, detail)
}

func linesFixture(lines ...string) func() ([]string, error) {
	return func() ([]string, error) { return lines, nil }
}

func entryNames(entries []os.DirEntry) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, entry := range entries {
			if !yield(entry.Name()) {
				return
			}
		}
	}
}

func requireFields(t *testing.T, got, want map[string]any) {
	t.Helper()
	for key, value := range want {
		t.Run(key, func(t *testing.T) { requireEqual(t, got[key], value) })
	}
}
