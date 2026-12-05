package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertOwner(t *testing.T, store string, locked, receipt bool, phase string) {
	t.Helper()
	got, err := InspectOwnerReadOnly(store)
	if err != nil || got.Locked != locked || got.HasReceipt != receipt || got.Record.Phase != phase {
		t.Fatalf("owner = %+v, %v; want locked=%t receipt=%t phase=%q", got, err, locked, receipt, phase)
	}
}

func TestLiveLogRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "worker.log")
	log, err := OpenPrivateLog(path)
	must(t, err)
	defer log.Close()
	before, err := log.Stat()
	must(t, err)
	const suffix = "Bearer default-secret\nX-Example: custom-secret\n"
	if got := RedactLogLine("X-Example: custom-secret"); got != "X-Example: custom-secret" {
		t.Fatalf("default redactor changed the custom header: %q", got)
	}
	redactor := NewLogRedactor(RedactPattern{}, RedactPattern{regexp.MustCompile("X-Example: .*"), "X-Example: [REDACTED]"})
	must(t, log.Truncate(DefaultLogLimitBytes))
	if _, err := log.WriteString("discarded partial credential\n" + suffix); err != nil {
		t.Fatal(err)
	}
	must(t, redactor.TrimServiceLogDir(filepath.Dir(path), 0))
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != 0 {
		t.Fatalf("live inode was replaced or not truncated: %v, %v", after, err)
	}
	previous, err := os.ReadFile(path + ".previous")
	must(t, err)
	if want := "Bearer [REDACTED]\nX-Example: [REDACTED]\n"; string(previous) != want {
		t.Fatalf("archived %d bytes, want %q", len(previous), want)
	}
	if _, err := log.WriteString("Bearer " + strings.Repeat("x", 64)); err != nil {
		t.Fatal(err)
	}
	if lines, err := (*LogRedactor)(nil).ReadLogTail(path, 1, 16); err != nil || len(lines) != 0 {
		t.Fatalf("partial credential exposed in tail: %v, %v", lines, err)
	}
}

func until(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLegacyReceiptBlocksNewOwnerUntilRecovery(t *testing.T) {
	store := t.TempDir()
	config := filepath.Join(store, "runtime.json")
	legacy := filepath.Join(store, ".memlane-dev-owner.json")
	raw := fmt.Appendf(nil, "{\"pid\":49001,\"started\":\"old\",\"phase\":\"ready\",\"config\":%q,\"official_data\":%q}", config, store)
	must(t, os.WriteFile(legacy, raw, 0o600))
	if _, err := AcquireOwner(store); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("legacy receipt did not block owner acquisition: %v", err)
	}
	inspect, err := InspectOwnerReadOnly(store)
	must(t, err)
	if !inspect.HasReceipt || inspect.Locked || inspect.Record.StoreRoot != store {
		t.Fatalf("unrecognized legacy owner: %+v", inspect)
	}
	result, err := RecoverStaleOwner(t.Context(), RecoverOptions{
		StoreRoot: store, ConfigPath: config,
		processRemains: func(context.Context, int, string) (bool, error) { return false, nil },
	})
	must(t, err)
	archived, err := os.ReadFile(result.Archive)
	must(t, err)
	if result.Status != "released" || string(archived) != string(raw) {
		t.Fatalf("original receipt was not archived: %+v", result)
	}
	assertOwner(t, store, false, false, "")
}
