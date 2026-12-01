package daemon

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSupervisorSecondServiceBindFailurePreservesStartupMode(t *testing.T) {
	for _, mode := range []string{"synchronous", "asynchronous"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			store := t.TempDir()
			sup := New(Config{StoreRoot: store, ConfigPath: filepath.Join(store, "runtime.json"), PhaseOnReady: "ready"})
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := sup.Stop(ctx); err != nil {
					t.Errorf("stop supervisor: %v", err)
				}
			})
			firstPID := 0
			lastReady := make(chan struct{}, 1)
			worker := func(role string) ServiceSpec {
				return ServiceSpec{Role: role, Command: "/bin/sleep", Args: []string{"30"},
					LogPath: filepath.Join(store, "logs", role+".log"), ReadyTimeout: 2 * time.Second,
					StopGrace: time.Second, KillWait: time.Second}
			}
			first, blocked, last := worker("first"), worker("blocked"), worker("last")
			first.ReadyCheck = func(context.Context) (bool, error) {
				for _, service := range sup.Snapshot().Services {
					if service.Role == first.Role {
						firstPID = service.PID
					}
				}
				return true, nil
			}
			blocked.BindURL = "http://" + listener.Addr().String()
			last.ReadyCheck = func(context.Context) (bool, error) {
				lastReady <- struct{}{}
				return true, nil
			}
			specs := []ServiceSpec{first, blocked, last}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			if mode == "synchronous" {
				err := sup.Start(ctx, specs)
				if !errors.Is(err, syscall.EADDRINUSE) || !strings.Contains(err.Error(), "service blocked bind check failed") {
					t.Fatalf("expected the second service's bind error, got %v", err)
				}
				if firstPID == 0 || ProcessGroupExists(firstPID) || len(lastReady) != 0 {
					t.Fatalf("failed sync startup did not roll back the first process and stop before the third: first PID=%d, third ready=%v", firstPID, len(lastReady) != 0)
				}
				inspection, err := InspectOwnerReadOnly(store)
				if err != nil || inspection.Locked || inspection.HasReceipt || sup.Snapshot().State != StateStopped {
					t.Fatalf("rollback retained owner state: inspection=%+v snapshot=%+v error=%v", inspection, sup.Snapshot(), err)
				}
				return
			}

			if err := sup.StartOwner(ctx); err != nil {
				t.Fatal(err)
			}
			events := make(chan ServiceStatus, 16)
			if err := sup.StartServicesAsync(ctx, specs, func(status ServiceStatus) { events <- status }); err != nil {
				t.Fatal(err)
			}
			ready := map[string]int{}
			var failure ServiceStatus
			for ready[last.Role] == 0 {
				select {
				case status := <-events:
					if status.State == StateReady {
						ready[status.Role] = status.PID
					} else if status.Role == blocked.Role {
						failure = status
					}
				case <-ctx.Done():
					t.Fatalf("async startup did not continue past the occupied port: snapshot=%+v failure=%+v", sup.Snapshot(), failure)
				}
			}
			if failure.State != StateExited || failure.PID != 0 || !strings.Contains(failure.LastError, "service blocked bind check failed") {
				t.Fatalf("async startup lost the blocked service's failure: %+v", failure)
			}
			inspection, err := InspectOwnerReadOnly(store)
			if err != nil || !inspection.Locked || !inspection.HasReceipt || inspection.Record.Phase != "starting" ||
				ready[first.Role] == 0 || !ProcessGroupExists(ready[first.Role]) || inspection.Record.ServiceChildren[first.Role] != ready[first.Role] ||
				inspection.Record.ServiceChildren[last.Role] != ready[last.Role] || inspection.Record.ServiceChildren[blocked.Role] != 0 {
				t.Fatalf("partial async startup lost its ownership or ready services: inspection=%+v ready=%v error=%v", inspection, ready, err)
			}
		})
	}
}
