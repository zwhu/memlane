package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSupervisorStopReapsGroupWhileSyncReadinessIsBlocked(t *testing.T) {
	store := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sup := testSupervisor(t, store, Config{ExternalOwner: true})
	entered, release := make(chan struct{}), make(chan struct{})
	releaseReady := sync.OnceFunc(func() { close(release) })
	defer releaseReady()

	spec := sleepingService(store, "worker")
	spec.ReadyCheck = func(context.Context) (bool, error) {
		close(entered)
		<-release
		return true, nil
	}
	startDone := make(chan error, 1)
	go func() { startDone <- sup.Start(ctx, []ServiceSpec{spec}) }()

	select {
	case <-entered:
	case err := <-startDone:
		t.Fatalf("start ended before the readiness check: %v", err)
	case <-ctx.Done():
		t.Fatal("start did not reach readiness")
	}
	pid := sup.Snapshot().Services[0].PID
	stopDone := make(chan error, 1)
	go func() { stopDone <- sup.Stop(ctx) }()
	select {
	case err := <-stopDone:
		if err != nil || ProcessGroupExists(pid) || sup.Snapshot().State != StateStopped {
			t.Fatalf("shutdown left process group %d or supervisor running: %v", pid, err)
		}
	case <-ctx.Done():
		t.Fatal("stop waited for the blocked readiness check")
	}
	releaseReady()
	select {
	case err := <-startDone:
		if !errors.Is(err, errSupervisorStopping) {
			t.Fatalf("start after stop = %v, want a stopped-supervisor error", err)
		}
	case <-ctx.Done():
		t.Fatal("start did not finish after readiness was released")
	}
}
