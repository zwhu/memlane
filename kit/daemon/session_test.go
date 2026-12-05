package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOwnerSessionLifecycle(t *testing.T) {
	store := t.TempDir()
	logPath := filepath.Join(store, "logs", "daemon.log")
	cfg := OwnerSessionConfig{StoreRoot: store, ConfigPath: filepath.Join(store, "runtime.json"),
		PhaseOnReady: "first_install_setup", LogLimitBytes: 128, MonitorInterval: 10 * time.Millisecond}
	session, err := AcquireOwnerSession(t.Context(), cfg)
	must(t, err)
	t.Cleanup(func() { must(t, session.Stop()) })
	assertOwner(t, store, true, true, "starting")
	if _, err := AcquireOwnerSession(t.Context(), cfg); !errors.Is(err, ErrOwnerLocked) {
		t.Fatalf("second owner: %v", err)
	}
	rec, err := cfg.LockConfig.VerifyOwnerRecord(t.Context(), store, cfg.ConfigPath)
	must(t, err)
	if rec.PID != os.Getpid() || session.Snapshot().State != StateStarting {
		t.Fatalf("starting owner: %+v", rec)
	}
	must(t, session.MarkReady())
	assertOwner(t, store, true, true, cfg.PhaseOnReady)
	if s := session.Snapshot(); s.State != StateReady || s.Phase != cfg.PhaseOnReady {
		t.Fatalf("ready snapshot: %+v", s)
	}

	log, err := OpenPrivateLog(logPath)
	must(t, err)
	_, err = log.WriteString(strings.Repeat("data\n", 40) + "Authorization: Bearer test-secret\n")
	must(t, err)
	must(t, log.Close())
	until(t, func() bool {
		data, err := os.ReadFile(logPath + ".previous")
		return err == nil && strings.Contains(string(data), "Bearer [REDACTED]") && !strings.Contains(string(data), "test-secret")
	})
	must(t, session.Stop())
	assertOwner(t, store, false, false, "")
	if s := session.Snapshot(); s.State != StateStopped || s.OwnerPID != 0 || s.Phase != "" {
		t.Fatalf("stopped snapshot: %+v", s)
	}
	if session.MarkReady() == nil {
		t.Fatal("stopped owner transitioned to ready")
	}
}

func TestSpawnDetached(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "launcher.log")
	cmd, err := SpawnDetached(SpawnOptions{Command: "/bin/sh",
		Args: []string{"-c", "echo launcher; echo diagnostic >&2; exec /bin/sleep 30"}, LogPath: logPath})
	must(t, err)
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	must(t, err)
	if pgid != cmd.Process.Pid {
		t.Fatalf("child pgid=%d, pid=%d", pgid, cmd.Process.Pid)
	}
	info, err := os.Stat(logPath)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("log mode %v", info.Mode())
	}
	until(t, func() bool {
		out, err := os.ReadFile(logPath)
		return err == nil && string(out) == "launcher\ndiagnostic\n"
	})
}

func TestRecoverStaleOwnerPreservesReceiptWhileLegacyGroupExists(t *testing.T) {
	store := t.TempDir()
	config := filepath.Join(store, "runtime.json")
	lock, err := AcquireOwner(store)
	must(t, err)
	t.Cleanup(func() { must(t, lock.Release()) })
	legacy := []byte(fmt.Sprintf(`{"store_root":%q,"config":%q,"pid":49001,"started":"old owner","observed_descendants":{"49002":"old launcher"}}`, store, config))
	must(t, os.WriteFile(lock.ReceiptPath(), legacy, 0o600))
	must(t, lock.Release())

	table := map[int]ProcessInfo{49003: {PID: 49003, PGID: 49002, Started: "surviving group member"}}
	opts := RecoverOptions{StoreRoot: store, ConfigPath: config, ProcessTable: func(context.Context) (map[int]ProcessInfo, error) {
		return table, nil
	}}
	if _, err := RecoverStaleOwner(t.Context(), opts); !errors.Is(err, ErrRecoveryRefused) {
		t.Fatalf("recovery with a surviving legacy group: %v", err)
	}
	if _, err := os.Stat(lock.ReceiptPath()); err != nil {
		t.Fatalf("recovery removed the receipt: %v", err)
	}
	clear(table)
	result, err := RecoverStaleOwner(t.Context(), opts)
	if err != nil || result.Status != "released" {
		t.Fatalf("recovery after group exit: %+v, %v", result, err)
	}
}
