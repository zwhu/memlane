package main

import (
	"bytes"
	"encoding/json"
	"io"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testGuard(t *testing.T) diskGuard {
	t.Helper()
	g := newDiskGuard(canonicalPath(t.TempDir()))
	g.tempDir = filepath.Join(g.root, "temp")
	mkdirTest(t, g.tempDir)
	g.activeArgs = linesFixture()
	g.diskFree = func(string) (uint64, error) { return 150 * gib, nil }
	g.dirSize = func(string) (uint64, error) { return 100 * gib, nil }
	g.getenv = func(string) string { return "" }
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

func readTest(t *testing.T, path string) string {
	t.Helper()
	data := result(os.ReadFile(path)).must(t)
	return string(data)
}

func jsonTest(t *testing.T, path string, value any) {
	t.Helper()
	data := result(json.Marshal(value)).must(t)
	putTest(t, path, string(data))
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

func TestRelativeActivePathAndConcurrentTasks(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	path := filepath.Join(g.root, ".cache/go-build")
	require(t, g.busy(path, []string{"123 tool --out .cache/go-build"}), "relative active path missed")
	line := "123 /tmp/devtool task -- command"
	g.getenv = func(string) string { return "124" }
	for _, process := range []string{line, "123 devtool go-exec go build", "123 /bin/sh scripts/devtool.sh go-exec go build", "123 scripts/devtool.sh task -- command"} {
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
		requireEqual(t, g.run(false), tc.exit)
		if tc.exit != 0 {
			require(t, strings.Contains(stderr.String(), "磁盘不足50 GiB"), "%s", &stderr)
			continue
		}
		var report map[string]json.RawMessage
		must(t, json.Unmarshal(stdout.Bytes(), &report))
		require(t, len(report) == 4 && string(report["cache_cleanup"]) == "[]", "%s", &stdout)
	}
}

func TestCacheCleanupSkipsBusyAndSymlinkedPaths(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	root := atPath(g.root)
	protected := root("build/candidate/keep")
	putTest(t, protected, "artifact")
	putTest(t, root(".cache/go-build/entry"), "busy")
	must(t, os.Symlink(root("build/candidate"), root(".cache/swift-icon")))
	g.activeArgs = linesFixture("123 tool --out .cache/go-build")
	requireEqual(t, g.run(true), 0)
	for _, path := range []string{protected, root(".cache/go-build/entry"), root(".cache/swift-icon")} {
		existsTest(t, path, true)
	}
}

func TestFinishPreservesOutputForVerification(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	root := atPath(g.root)
	for _, rel := range []string{"build/candidate/Memlane.app/Contents/MacOS/memlane", "build/disk-cleanup/20261120-120000.json", ".cache/go-build/entry", ".cache/swift-icon/entry", ".cache/other/entry"} {
		putTest(t, root(rel), "fixture")
	}
	requireEqual(t, g.run(true), 0)
	for _, rel := range []string{"build/candidate/Memlane.app/Contents/MacOS/memlane", "build/disk-cleanup/20261120-120000.json", ".cache/other/entry"} {
		existsTest(t, root(rel), true)
	}
	existsTest(t, root(".cache/go-build"), false)
	existsTest(t, root(".cache/swift-icon"), false)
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
