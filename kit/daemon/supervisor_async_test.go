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

func TestSupervisorStartOwnerAndAsyncServicesReady(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")
	sup := New(Config{
		StoreRoot:         store,
		ConfigPath:        cfgPath,
		PhaseOnReady:      "ready",
		MonitorInterval:   50 * time.Millisecond,
		ReadyPollInterval: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := sup.StartOwner(ctx); err != nil {
		t.Fatalf("StartOwner: %v", err)
	}
	defer func() { _ = sup.Stop(context.Background()) }()

	insp, err := InspectOwnerReadOnly(store)
	if err != nil || !insp.Locked || !insp.HasReceipt || insp.Record.Phase != "starting" {
		t.Fatalf("expected locked starting receipt after StartOwner, got %+v err=%v", insp, err)
	}

	readyCh := make(chan ServiceStatus, 4)
	spec := ServiceSpec{
		Role:    "cognee-engine",
		Command: "/bin/sleep",
		Args:    []string{"30"},
		LogPath: filepath.Join(store, "logs", "engine.log"),
		ReadyCheck: func(context.Context) (bool, error) {
			return true, nil
		},
		ReadyTimeout: 5 * time.Second,
		StopGrace:    2 * time.Second,
		KillWait:     time.Second,
	}
	if err := sup.StartServicesAsync(ctx, []ServiceSpec{spec}, func(st ServiceStatus) {
		if st.State == StateReady {
			select {
			case readyCh <- st:
			default:
			}
		}
	}); err != nil {
		t.Fatalf("StartServicesAsync: %v", err)
	}

	select {
	case st := <-readyCh:
		if st.Role != "cognee-engine" || st.State != StateReady || st.PID <= 0 {
			t.Fatalf("unexpected ready status: %+v", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for async service ready; snap=%+v", sup.Snapshot())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		insp, err = InspectOwnerReadOnly(store)
		if err == nil && insp.Record.Phase == "ready" && insp.Record.ServiceChildren["cognee-engine"] > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if insp.Record.Phase != "ready" || insp.Record.ServiceChildren["cognee-engine"] <= 0 {
		t.Fatalf("owner record not updated to ready: %+v", insp.Record)
	}

	if err := sup.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	insp, err = InspectOwnerReadOnly(store)
	if err != nil || insp.Locked || insp.HasReceipt {
		t.Fatalf("expected clean unlock and receipt removal after Stop, got %+v err=%v", insp, err)
	}
}

func TestSupervisorStartServicesAsyncFailureKeepsOwnerAliveNoAutoRestart(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")
	sup := New(Config{
		StoreRoot:         store,
		ConfigPath:        cfgPath,
		PhaseOnReady:      "ready",
		MonitorInterval:   50 * time.Millisecond,
		ReadyPollInterval: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := sup.StartOwner(ctx); err != nil {
		t.Fatalf("StartOwner: %v", err)
	}
	defer func() { _ = sup.Stop(context.Background()) }()

	var mu sync.Mutex
	var events []ServiceStatus
	exitedCh := make(chan ServiceStatus, 4)
	spec := ServiceSpec{
		Role:         "cognee-engine",
		Command:      "/bin/sh",
		Args:         []string{"-c", "echo engine boom >&2; exit 2"},
		LogPath:      filepath.Join(store, "logs", "engine.log"),
		ReadyCheck:   func(context.Context) (bool, error) { return false, nil },
		ReadyTimeout: 5 * time.Second,
		StopGrace:    time.Second,
		KillWait:     time.Second,
	}
	if err := sup.StartServicesAsync(ctx, []ServiceSpec{spec}, func(st ServiceStatus) {
		mu.Lock()
		events = append(events, st)
		mu.Unlock()
		if st.State == StateExited {
			select {
			case exitedCh <- st:
			default:
			}
		}
	}); err != nil {
		t.Fatalf("StartServicesAsync: %v", err)
	}

	select {
	case st := <-exitedCh:
		if st.State != StateExited || st.Role != "cognee-engine" {
			t.Fatalf("unexpected exited status: %+v", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for exited event; snap=%+v", sup.Snapshot())
	}

	// Owner lock must remain held so the gateway stays alive, and child must not auto-restart.
	time.Sleep(150 * time.Millisecond)
	insp, err := InspectOwnerReadOnly(store)
	if err != nil || !insp.Locked {
		t.Fatalf("expected owner lock to remain held after child exit, got %+v err=%v", insp, err)
	}
	snap := sup.Snapshot()
	if snap.State != StateExited || len(snap.Services) != 1 || snap.Services[0].State != StateExited {
		t.Fatalf("expected single exited service without restart, got %+v", snap)
	}
}

func TestSupervisorStopCancelsInFlightAsyncStartup(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")
	sup := New(Config{
		StoreRoot:         store,
		ConfigPath:        cfgPath,
		ReadyPollInterval: 20 * time.Millisecond,
	})
	if err := sup.StartOwner(context.Background()); err != nil {
		t.Fatalf("StartOwner: %v", err)
	}
	startedCh := make(chan struct{}, 1)
	spec := ServiceSpec{
		Role:    "cognee-engine",
		Command: "/bin/sleep",
		Args:    []string{"30"},
		LogPath: filepath.Join(store, "logs", "engine.log"),
		ReadyCheck: func(context.Context) (bool, error) {
			select {
			case startedCh <- struct{}{}:
			default:
			}
			return false, nil
		},
		ReadyTimeout: 30 * time.Second,
		StopGrace:    time.Second,
		KillWait:     time.Second,
	}
	if err := sup.StartServicesAsync(context.Background(), []ServiceSpec{spec}, nil); err != nil {
		t.Fatalf("StartServicesAsync: %v", err)
	}
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("async startup never reached ReadyCheck")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.Stop(stopCtx); err != nil {
		t.Fatalf("Stop during in-flight async startup: %v", err)
	}
	insp, err := InspectOwnerReadOnly(store)
	if err != nil || insp.Locked || insp.HasReceipt {
		t.Fatalf("expected clean unlock after Stop, got %+v err=%v", insp, err)
	}
}

func TestSupervisorRejectsMixingSyncAndAsyncStart(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")

	// 1. StartServicesAsync without prior StartOwner must fail.
	sup1 := New(Config{StoreRoot: store, ConfigPath: cfgPath})
	if err := sup1.StartServicesAsync(context.Background(), nil, nil); err == nil {
		t.Fatal("expected StartServicesAsync without StartOwner to fail")
	}

	// 2. StartServicesAsync after sync Start must fail.
	sup2 := New(Config{StoreRoot: store, ConfigPath: cfgPath})
	if err := sup2.Start(context.Background(), nil); err != nil {
		t.Fatalf("sync Start: %v", err)
	}
	defer func() { _ = sup2.Stop(context.Background()) }()
	if err := sup2.StartServicesAsync(context.Background(), nil, nil); err == nil {
		t.Fatal("expected StartServicesAsync after sync Start to fail")
	}
	if err := sup2.StartOwner(context.Background()); err == nil {
		t.Fatal("expected StartOwner after sync Start to fail")
	}
}

func TestSupervisorUpdateOwnerMetadataPersists(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")
	sup := New(Config{StoreRoot: store, ConfigPath: cfgPath})
	if err := sup.StartOwner(context.Background()); err != nil {
		t.Fatalf("StartOwner: %v", err)
	}
	defer func() { _ = sup.Stop(context.Background()) }()

	meta := json.RawMessage(`{"ResourcesHash":"deadbeef"}`)
	if err := sup.UpdateOwnerMetadata(meta); err != nil {
		t.Fatalf("UpdateOwnerMetadata: %v", err)
	}
	rec, _, err := ReadOwnerRecord(store)
	if err != nil {
		t.Fatalf("ReadOwnerRecord: %v", err)
	}
	if string(rec.Metadata) != string(meta) {
		t.Fatalf("metadata = %s, want %s", rec.Metadata, meta)
	}
}

func TestManagedProcessStopGroupSkipsClearedAndRecycledPID(t *testing.T) {
	// 1. After clean exit, groupCleared is set and StopGroup returns nil immediately.
	logBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	proc, err := StartManagedProcess(ServiceSpec{
		Role:    "short-lived",
		Command: "/bin/sh",
		Args:    []string{"-c", "exit 0"},
		LogPath: filepath.Join(logBase, "logs", "short.log"),
	}, nil)
	if err != nil {
		t.Fatalf("StartManagedProcess: %v", err)
	}
	<-proc.done
	proc.mu.Lock()
	cleared := proc.groupCleared
	proc.mu.Unlock()
	if !cleared {
		t.Fatal("expected groupCleared=true after process group exited")
	}
	if err := proc.StopGroup(context.Background(), time.Second, time.Second); err != nil {
		t.Fatalf("StopGroup on cleared process: %v", err)
	}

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
	if err := recycled.StopGroup(context.Background(), time.Second, time.Second); err != nil {
		t.Fatalf("StopGroup on recycled PID must return nil without signalling: %v", err)
	}
}

func TestCustomOwnershipFiles(t *testing.T) {
	store, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := LockConfig{
		OwnerLockFilename: "owner.lock", OwnerReceiptFilename: "owner.json", UpgradeLockFilename: "upgrade.lock",
	}
	inspection, err := cfg.InspectOwnerReadOnly(store)
	if err != nil || inspection.Locked || inspection.HasReceipt {
		t.Fatalf("empty store inspection = %+v, %v", inspection, err)
	}
	if entries, err := os.ReadDir(store); err != nil || len(entries) != 0 {
		t.Fatalf("read-only probe changed the store: %v, %v", entries, err)
	}
	lock, err := cfg.AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if other, err := cfg.AcquireOwner(store); !errors.Is(err, ErrOwnerLocked) {
		_ = other.Release()
		t.Fatalf("second owner = %v", err)
	}
	locked, exists, err := ProbeFileLockedReadOnly(filepath.Join(store, cfg.OwnerLockFilename))
	if err != nil || !locked || !exists {
		t.Fatalf("owner lock probe = %v, %v, %v", locked, exists, err)
	}
	upgrade, err := cfg.AcquireUpgradeLock(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgrade.Release() })
	if other, err := cfg.AcquireUpgradeLock(store); !errors.Is(err, ErrUpgradeLocked) {
		_ = other.Release()
		t.Fatalf("second upgrade = %v", err)
	}

	rec := OwnerRecord{
		PID: 1234, Started: "example start", StoreRoot: store,
		ConfigPath: filepath.Join(store, "config.json"), Metadata: json.RawMessage(`{"revision":2}`),
	}
	if err := lock.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	got, raw, err := cfg.ReadOwnerRecord(store)
	if err != nil || got.StoreRoot != rec.StoreRoot || got.ConfigPath != rec.ConfigPath ||
		!bytes.Equal(got.Metadata, rec.Metadata) || got.Children == nil || got.ServiceChildren == nil {
		t.Fatalf("read owner = %+v, %v", got, err)
	}
	fingerprint := OwnerFingerprint(rec)
	got.Started = "  " + got.Started + " "
	if len(fingerprint) != 64 || OwnerFingerprint(got) != fingerprint {
		t.Fatal("fingerprint did not normalize the start identity")
	}
	inspection, err = cfg.InspectOwner(store)
	if err != nil || !inspection.Locked || !inspection.HasReceipt || inspection.ReceiptErr != nil ||
		OwnerFingerprint(inspection.Record) != fingerprint {
		t.Fatalf("locked owner inspection = %+v, %v", inspection, err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if other, err := cfg.AcquireOwner(store); !errors.Is(err, ErrRecoveryRequired) {
		_ = other.Release()
		t.Fatalf("owner with stale receipt = %v", err)
	}
	result, err := RecoverStaleOwner(t.Context(), RecoverOptions{
		StoreRoot: store, ConfigPath: rec.ConfigPath, LockConfig: cfg,
		ProcessTable: func(context.Context) (map[int]ProcessInfo, error) { return nil, nil },
	})
	archive := filepath.Base(result.Archive)
	if err != nil || result.Status != "released" || !strings.HasPrefix(archive, "owner-recovered-") {
		t.Fatalf("recovery = %+v, %v", result, err)
	}
	if archived, err := os.ReadFile(result.Archive); err != nil || !bytes.Equal(archived, raw) {
		t.Fatalf("archive = %q, %v", archived, err)
	}
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{archive, cfg.OwnerLockFilename, cfg.UpgradeLockFilename}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("store files = %v, want %v", names, want)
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
		if entries, err := os.ReadDir(store); err != nil || len(entries) != 0 {
			t.Fatalf("validation mutated the store: %v, %v", entries, err)
		}
	}
}

func TestReceiptCodecAndExplicitArchivePrefix(t *testing.T) {
	store := t.TempDir()
	cfg := LockConfig{
		RecoveredReceiptPrefix: "archived-",
		Codec: ReceiptCodec{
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
		},
	}
	lock, err := cfg.AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	rec := OwnerRecord{PID: 4321, StoreRoot: store, ConfigPath: filepath.Join(store, "settings.json")}
	if err := lock.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadOwnerRecord(store); err == nil {
		t.Fatal("default codec accepted a versioned receipt")
	}
	result, err := RecoverStaleOwner(t.Context(), RecoverOptions{
		StoreRoot: store, ConfigPath: rec.ConfigPath, LockConfig: cfg,
		ProcessTable: func(context.Context) (map[int]ProcessInfo, error) { return nil, nil },
	})
	if err != nil || !strings.HasPrefix(filepath.Base(result.Archive), "archived-") {
		t.Fatalf("recovery with custom codec = %+v, %v", result, err)
	}
}

func TestProcessGroupLifecycle(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "worker.log")
	redactor := NewLogRedactor(customHeaderPattern())
	proc, err := StartManagedProcess(ServiceSpec{
		Role: "worker", Command: "/bin/sh", LogPath: logPath, LogRedactor: redactor,
		Args: []string{"-c", `trap 'wait; exit 0' TERM; /bin/sleep 60 & echo "$!"; echo 'X-Example: hidden'; wait`},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := proc.StopGroup(ctx, time.Second, time.Second); err != nil {
			t.Error(err)
		}
	})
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
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := proc.StopGroup(ctx, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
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
	sup := New(Config{
		StoreRoot: store, ConfigPath: filepath.Join(store, "config.json"), ExternalOwner: true,
		MonitorInterval: 5 * time.Millisecond, HealthFailureMax: 2, HealthTimeout: 5 * time.Second,
	})
	err := sup.Start(t.Context(), []ServiceSpec{{
		Role: "worker", Command: "/bin/sleep", Args: []string{"60"},
		LogPath: filepath.Join(store, "logs", "worker.log"),
		HealthCheck: func(ctx context.Context) error {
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
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := sup.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	nextProbe := func() chan error {
		t.Helper()
		select {
		case reply := <-probes:
			return reply
		case <-time.After(5 * time.Second):
			t.Fatal("health probe did not arrive")
			return nil
		}
	}
	failed := errors.New("unhealthy")
	reply := nextProbe()
	for _, step := range []struct {
		probeErr error
		state    ServiceState
	}{
		{failed, StateReady}, {nil, StateReady}, {failed, StateReady},
		{failed, StateDegraded}, {nil, StateReady},
	} {
		reply <- step.probeErr
		reply = nextProbe()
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
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	before, err := log.Stat()
	if err != nil {
		t.Fatal(err)
	}
	const suffix = "Bearer default-secret\nX-Example: custom-secret\n"
	if got := RedactLogLine("X-Example: custom-secret"); got != "X-Example: custom-secret" {
		t.Fatalf("default redactor changed the custom header: %q", got)
	}
	redactor := NewLogRedactor(RedactPattern{}, customHeaderPattern())
	if err := log.Truncate(DefaultLogLimitBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := log.WriteString("discarded partial credential\n" + suffix); err != nil {
		t.Fatal(err)
	}
	if err := redactor.TrimServiceLogDir(filepath.Dir(path), 0); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != 0 {
		t.Fatalf("live inode was replaced or not truncated: %v, %v", after, err)
	}
	previous, err := os.ReadFile(path + ".previous")
	if err != nil {
		t.Fatal(err)
	}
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
