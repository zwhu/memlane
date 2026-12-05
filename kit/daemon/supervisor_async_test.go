package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testSupervisor(t *testing.T, store string, cfg Config) *Supervisor {
	t.Helper()
	cfg.StoreRoot, cfg.ConfigPath = store, filepath.Join(store, "runtime.json")
	sup := New(cfg)
	t.Cleanup(func() { stopSupervisor(t, sup) })
	return sup
}

func stopSupervisor(t *testing.T, sup *Supervisor) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, sup.Stop(ctx))
}

func sleepingService(store, role string) ServiceSpec {
	return ServiceSpec{Role: role, Command: "/bin/sleep", Args: []string{"30"},
		LogPath: filepath.Join(store, "logs", role+".log"), ReadyTimeout: 5 * time.Second,
		StopGrace: time.Second, KillWait: time.Second}
}

func assertOwner(t *testing.T, store string, locked, receipt bool, phase string) {
	t.Helper()
	got, err := InspectOwnerReadOnly(store)
	if err != nil || got.Locked != locked || got.HasReceipt != receipt || got.Record.Phase != phase {
		t.Fatalf("owner = %+v, %v; want locked=%t receipt=%t phase=%q", got, err, locked, receipt, phase)
	}
}

func TestSupervisorAsyncServiceLifecycle(t *testing.T) {
	for _, state := range []ServiceState{StateReady, StateExited} {
		t.Run(string(state), func(t *testing.T) {
			store := t.TempDir()
			sup := testSupervisor(t, store, Config{MonitorInterval: 50 * time.Millisecond, ReadyPollInterval: 20 * time.Millisecond})
			must(t, sup.StartOwner(t.Context()))
			assertOwner(t, store, true, true, "starting")

			spec := sleepingService(store, "engine")
			spec.ReadyCheck = func(context.Context) (bool, error) { return state == StateReady, nil }
			if state == StateExited {
				spec.Command, spec.Args = "/bin/sh", []string{"-c", "echo engine boom >&2; exit 2"}
			}
			events := make(chan ServiceStatus, 4)
			must(t, sup.StartServicesAsync(t.Context(), []ServiceSpec{spec}, func(st ServiceStatus) {
				if st.State == state {
					select {
					case events <- st:
					default:
					}
				}
			}))
			if got := receive(t, events); got.Role != spec.Role || got.State != state || got.PID <= 0 {
				t.Fatalf("event = %+v", got)
			}
			if state == StateReady {
				until(t, func() bool {
					insp, err := InspectOwnerReadOnly(store)
					return err == nil && insp.Record.Phase == "ready" && insp.Record.ServiceChildren[spec.Role] > 0
				})
			} else {
				time.Sleep(150 * time.Millisecond)
				assertOwner(t, store, true, true, "starting")
				snap := sup.Snapshot()
				if snap.State != StateExited || len(snap.Services) != 1 || snap.Services[0].State != StateExited {
					t.Fatalf("expected one exited service without restart, got %+v", snap)
				}
			}
			stopSupervisor(t, sup)
			assertOwner(t, store, false, false, "")
		})
	}
}

func TestSupervisorStopCancelsInFlightAsyncStartup(t *testing.T) {
	store := t.TempDir()
	sup := testSupervisor(t, store, Config{ReadyPollInterval: 20 * time.Millisecond})
	must(t, sup.StartOwner(t.Context()))
	entered := make(chan struct{})
	started := sync.OnceFunc(func() { close(entered) })
	spec := sleepingService(store, "engine")
	spec.ReadyTimeout = 30 * time.Second
	spec.ReadyCheck = func(context.Context) (bool, error) {
		started()
		return false, nil
	}
	must(t, sup.StartServicesAsync(t.Context(), []ServiceSpec{spec}, nil))
	receive(t, entered)
	stopSupervisor(t, sup)
	assertOwner(t, store, false, false, "")
}

func TestSupervisorRejectsMixingSyncAndAsyncStart(t *testing.T) {
	sup := testSupervisor(t, t.TempDir(), Config{})
	for _, active := range []bool{false, true} {
		if active {
			must(t, sup.Start(t.Context(), nil))
		}
		if err := sup.StartServicesAsync(t.Context(), nil, nil); err == nil {
			t.Fatalf("StartServicesAsync accepted synchronous supervisor (active=%t)", active)
		}
	}
	if err := sup.StartOwner(t.Context()); err == nil {
		t.Fatal("StartOwner accepted active supervisor")
	}
}

func TestSupervisorUpdateOwnerMetadataPersists(t *testing.T) {
	store := t.TempDir()
	sup := testSupervisor(t, store, Config{})
	must(t, sup.StartOwner(t.Context()))
	meta := json.RawMessage(`{"ResourcesHash":"deadbeef"}`)
	must(t, sup.UpdateOwnerMetadata(meta))
	rec, _, err := ReadOwnerRecord(store)
	if err != nil || !bytes.Equal(rec.Metadata, meta) {
		t.Fatalf("metadata = %s, %v; want %s", rec.Metadata, err, meta)
	}
}

func TestManagedProcessStopGroupSkipsClearedAndRecycledPID(t *testing.T) {
	// 1. After clean exit, groupCleared is set and StopGroup returns nil immediately.
	spec := sleepingService(t.TempDir(), "short-lived")
	spec.Command, spec.Args = "/bin/sh", []string{"-c", "exit 0"}
	proc, err := StartManagedProcess(spec, nil)
	must(t, err)
	receive(t, proc.Done())
	if !proc.groupCleared {
		t.Fatal("expected groupCleared=true after process group exited")
	}
	must(t, proc.StopGroup(t.Context(), time.Second, time.Second))

	// 2. Simulated PID reuse: done is closed, pid points to current live process
	//    with a different startIdentity -> StopGroup must NOT signal it and return nil.
	done := make(chan struct{})
	close(done)
	recycled := &ManagedProcess{
		pid:           os.Getpid(),
		startIdentity: "stale-kernel-start-identity-never-matches",
		done:          done,
		exited:        true,
	}
	must(t, recycled.StopGroup(t.Context(), time.Second, time.Second))
}

func TestCustomOwnershipFiles(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		name := "custom files"
		cfg := LockConfig{OwnerLockFilename: "owner.lock", OwnerReceiptFilename: "owner.json", UpgradeLockFilename: "upgrade.lock"}
		prefix := "owner-recovered-"
		if versioned {
			name, prefix = "custom codec", "archived-"
			cfg = LockConfig{RecoveredReceiptPrefix: prefix, Codec: versionedReceiptCodec()}
		}
		t.Run(name, func(t *testing.T) {
			store, err := filepath.EvalSymlinks(t.TempDir())
			must(t, err)
			inspection, err := cfg.InspectOwnerReadOnly(store)
			if err != nil || inspection.Locked || inspection.HasReceipt {
				t.Fatalf("empty store inspection = %+v, %v", inspection, err)
			}
			assertStoreFiles(t, store)

			lock, err := cfg.AcquireOwner(store)
			must(t, err)
			t.Cleanup(func() { must(t, lock.Release()) })
			if other, err := cfg.AcquireOwner(store); !errors.Is(err, ErrOwnerLocked) {
				_ = other.Release()
				t.Fatalf("second owner = %v", err)
			}
			checkUpgradeAndOwnerLocks(t, cfg, store)

			rec := OwnerRecord{PID: 1234, Started: "example start", StoreRoot: store,
				ConfigPath: filepath.Join(store, "config.json"), Metadata: json.RawMessage(`{"revision":2}`)}
			must(t, lock.WriteRecord(rec))
			got, raw, err := cfg.ReadOwnerRecord(store)
			fingerprint := OwnerFingerprint(rec)
			got.Started = "  " + got.Started + " "
			if err != nil || len(fingerprint) != 64 || OwnerFingerprint(got) != fingerprint ||
				got.StoreRoot != rec.StoreRoot || got.ConfigPath != rec.ConfigPath ||
				!bytes.Equal(got.Metadata, rec.Metadata) || got.Children == nil || got.ServiceChildren == nil {
				t.Fatalf("read owner = %+v, %v", got, err)
			}
			inspection, err = cfg.InspectOwner(store)
			if err != nil || !inspection.Locked || !inspection.HasReceipt || inspection.ReceiptErr != nil ||
				OwnerFingerprint(inspection.Record) != fingerprint {
				t.Fatalf("locked owner inspection = %+v, %v", inspection, err)
			}
			must(t, lock.Release())
			if other, err := cfg.AcquireOwner(store); !errors.Is(err, ErrRecoveryRequired) {
				_ = other.Release()
				t.Fatalf("owner with stale receipt = %v", err)
			}
			if versioned {
				defaultCodec := cfg
				defaultCodec.Codec = ReceiptCodec{}
				if _, _, err := defaultCodec.ReadOwnerRecord(store); err == nil {
					t.Fatal("default codec accepted a versioned receipt")
				}
			}
			result, err := RecoverStaleOwner(t.Context(), RecoverOptions{
				StoreRoot: store, ConfigPath: rec.ConfigPath, LockConfig: cfg,
				ProcessTable: func(context.Context) (map[int]ProcessInfo, error) { return nil, nil },
			})
			archive := filepath.Base(result.Archive)
			if err != nil || result.Status != "released" || !strings.HasPrefix(archive, prefix) {
				t.Fatalf("recovery = %+v, %v", result, err)
			}
			if archived, err := os.ReadFile(result.Archive); err != nil || !bytes.Equal(archived, raw) {
				t.Fatalf("archive = %q, %v", archived, err)
			}
			normalized, err := cfg.normalized()
			must(t, err)
			assertStoreFiles(t, store, archive, normalized.OwnerLockFilename, normalized.UpgradeLockFilename)
		})
	}
}

func assertStoreFiles(t *testing.T, store string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(store)
	must(t, err)
	slices.Sort(want)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Fatalf("store files = %v, want %v", names, want)
	}
}

func checkUpgradeAndOwnerLocks(t *testing.T, cfg LockConfig, store string) {
	t.Helper()
	normalized, err := cfg.normalized()
	must(t, err)
	locked, exists, err := ProbeFileLockedReadOnly(filepath.Join(store, normalized.OwnerLockFilename))
	if err != nil || !locked || !exists {
		t.Fatalf("owner lock probe = %v, %v, %v", locked, exists, err)
	}
	upgrade, err := cfg.AcquireUpgradeLock(store)
	must(t, err)
	t.Cleanup(func() { must(t, upgrade.Release()) })
	if other, err := cfg.AcquireUpgradeLock(store); !errors.Is(err, ErrUpgradeLocked) {
		_ = other.Release()
		t.Fatalf("second upgrade = %v", err)
	}
}

func versionedReceiptCodec() ReceiptCodec {
	return ReceiptCodec{
		Marshal: func(rec OwnerRecord) ([]byte, error) {
			raw, err := json.Marshal(rec)
			return append([]byte("v1:"), raw...), err
		},
		Unmarshal: func(raw []byte) (OwnerRecord, error) {
			body, ok := bytes.CutPrefix(raw, []byte("v1:"))
			if !ok {
				return OwnerRecord{}, errors.New("receipt version missing")
			}
			return unmarshalOwnerRecord(body)
		},
	}
}

func TestLockConfigRejectsNonBaseNames(t *testing.T) {
	for _, cfg := range []LockConfig{
		{OwnerLockFilename: "."},
		{OwnerReceiptFilename: ".."},
		{RecoveredReceiptPrefix: "../archive-"},
		{UpgradeLockFilename: "other/upgrade"},
		{ActivationLockFilename: `other\activation`},
	} {
		store := t.TempDir()
		if lock, err := cfg.AcquireOwner(store); err == nil {
			_ = lock.Release()
			t.Fatalf("accepted invalid configuration %+v", cfg)
		}
		assertStoreFiles(t, store)
	}
}

func TestProcessGroupLifecycle(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "worker.log")
	redactor := NewLogRedactor(customHeaderPattern())
	proc, err := StartManagedProcess(ServiceSpec{
		Role: "worker", Command: "/bin/sh", LogPath: logPath, LogRedactor: redactor,
		Args: []string{"-c", `trap 'wait; exit 0' TERM; /bin/sleep 60 & echo "$!"; echo 'X-Example: hidden'; wait`},
	}, nil)
	must(t, err)
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		must(t, proc.StopGroup(ctx, time.Second, time.Second))
	}
	t.Cleanup(stop)
	pgid, err := syscall.Getpgid(proc.PID())
	if err != nil || pgid != proc.PID() {
		t.Fatalf("group leader PGID = %d, PID = %d, err = %v", pgid, proc.PID(), err)
	}
	var childPID int
	until(t, func() bool {
		lines, err := redactor.ReadLogTail(logPath, 10, 1024)
		if err != nil || len(lines) < 2 {
			return false
		}
		childPID, err = strconv.Atoi(lines[0])
		return err == nil && childPID > 1
	})
	childGroup, err := syscall.Getpgid(childPID)
	if err != nil || childGroup != pgid {
		t.Fatalf("subchild PGID = %d, want %d, err = %v", childGroup, pgid, err)
	}
	stop()
	if ProcessGroupExists(pgid) || !errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH) {
		t.Fatal("process group or subchild survived shutdown")
	}
	status := proc.Status()
	if status.State != StateStopped || !strings.Contains(strings.Join(status.TailLines, "\n"), "X-Example: [REDACTED]") {
		t.Fatalf("final status = %+v", status)
	}
}

func TestHealthDebouncesAndRecovers(t *testing.T) {
	store := t.TempDir()
	probes := make(chan chan error)
	sup := testSupervisor(t, store, Config{ExternalOwner: true, MonitorInterval: 5 * time.Millisecond,
		HealthFailureMax: 2, HealthTimeout: 5 * time.Second})
	spec := sleepingService(store, "worker")
	spec.HealthCheck = func(ctx context.Context) error {
		reply := make(chan error, 1)
		select {
		case probes <- reply:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-reply:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	must(t, sup.Start(t.Context(), []ServiceSpec{spec}))

	failed := errors.New("unhealthy")
	reply := receive(t, probes)
	for _, step := range []struct {
		probeErr error
		state    ServiceState
	}{
		{failed, StateReady}, {nil, StateReady}, {failed, StateReady},
		{failed, StateDegraded}, {nil, StateReady},
	} {
		reply <- step.probeErr
		reply = receive(t, probes)
		snapshot := sup.Snapshot()
		if snapshot.State != step.state || snapshot.Services[0].State != step.state {
			t.Fatalf("health state = %+v, want %s", snapshot, step.state)
		}
	}
}

func customHeaderPattern() RedactPattern {
	return RedactPattern{
		Pattern: regexp.MustCompile(`(?i)(X-Example:[ \t]*)\S+`), Replacement: `${1}[REDACTED]`,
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
	redactor := NewLogRedactor(RedactPattern{}, customHeaderPattern())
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
	if lines, err := ReadLogTail(path, 1, 16); err != nil || len(lines) != 0 {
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
