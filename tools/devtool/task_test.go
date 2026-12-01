package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testRunner(t *testing.T) taskRunner {
	t.Helper()
	return taskRunner{guard: testGuard(t), pollInterval: 20 * time.Millisecond, gracePeriod: time.Second}
}

func TestTaskReentryUsesExistingEnvironmentAndRoot(t *testing.T) {
	t.Parallel()
	r := testRunner(t)
	scratch := filepath.Join(r.guard.root, "outer")
	r.guard.diskFree = func(string) (uint64, error) { t.Fatal("nested task checked disk"); return 0, nil }
	env := []string{"MEMLANE_DISK_TASK=1", "TMPDIR=" + scratch, "EXPECT_ROOT=" + r.guard.root, "EXPECT_TEMP=" + scratch}
	code := r.run([]string{"--", "/bin/sh", "-c", `[ "$(pwd -P)" = "$EXPECT_ROOT" ] && [ "$TMPDIR" = "$EXPECT_TEMP" ] || exit 91; exit 42`}, env)
	if code != 42 {
		t.Fatalf("exit %d, want 42", code)
	}
}

func TestTaskPrivateTempAndExactExitCode(t *testing.T) {
	t.Parallel()
	for _, want := range []int{0, 23} {
		r := testRunner(t)
		record := filepath.Join(r.guard.root, "scratch")
		code := r.run([]string{"/bin/sh", "-c", `
   [ "$TMPDIR" = "$TMP/" ] && [ "$TEMP" = "$TMP" ] && [ "$MEMLANE_DISK_TASK" = 1 ] || exit 91
   [ -d "$TMP" ] && [ "$TMP" != "/outer" ] && [ -n "$MEMLANE_TASK_OWNER_PID" ] || exit 92
   printf '%s' "$TMP" > "$1" || exit 93
   exit "$2"
  `, "task", record, strconv.Itoa(want)}, []string{"TMPDIR=/outer"})
		if code != want {
			t.Fatalf("exit %d, want %d", code, want)
		}
		data, err := os.ReadFile(record)
		must(t, err)
		scratch := string(data)
		if filepath.Dir(scratch) != r.guard.tempDir || !strings.HasPrefix(filepath.Base(scratch), "memlane-task-") {
			t.Fatal(scratch)
		}
		existsTest(t, scratch, false)
		existsTest(t, filepath.Join(r.guard.root, "build/disk-cleanup/20261120-120000.json"), true)
	}
}

func TestTaskPreflightRejectsBeforeStartingCommand(t *testing.T) {
	t.Parallel()
	r := testRunner(t)
	r.guard.diskFree = func(string) (uint64, error) { return 49 * gib, nil }
	marker := filepath.Join(r.guard.root, "started")
	if code := r.run([]string{"/bin/sh", "-c", `touch "$1"`, "task", marker}, []string{}); code != 1 {
		t.Fatalf("exit %d", code)
	}
	existsTest(t, marker, false)
}

func TestTaskRuntimeDiskDropTerminatesProcessGroup(t *testing.T) {
	t.Parallel()
	r := testRunner(t)
	stderr, err := os.Create(filepath.Join(r.guard.root, "stderr"))
	must(t, err)
	defer stderr.Close()
	r.guard.stderr = stderr
	ready := filepath.Join(r.guard.root, "ready")
	terminated := filepath.Join(r.guard.root, "terminated")
	deadline := time.Now().Add(5 * time.Second)
	r.guard.diskFree = func(string) (uint64, error) {
		if _, err := os.Stat(ready); err == nil {
			return 54 * gib, nil
		}
		if time.Now().After(deadline) {
			return 54 * gib, nil
		}
		return 150 * gib, nil
	}
	code := r.run([]string{"/bin/sh", "-c", `
  trap 'wait "$worker"; exit 0' TERM
  (
   trap 'printf terminated > "$2"; exit 0' TERM
   : > "$1"
   while :; do /bin/sleep 10 & child=$!; wait "$child"; done
  ) &
  worker=$!
  wait "$worker"
 `, "task", ready, terminated}, []string{})
	diagnostics, err := os.ReadFile(stderr.Name())
	must(t, err)
	if code != 1 || !strings.Contains(string(diagnostics), "磁盘余量低于55 GiB") {
		t.Fatalf("exit %d: %s", code, diagnostics)
	}
	existsTest(t, terminated, true)
}
