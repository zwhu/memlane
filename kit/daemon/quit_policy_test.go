package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuitKeepAliveAndExplicitOverride(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		keepAlive, explicit, stop bool
		wantStops, wantPrevent    int32
	}{
		{"keep alive", true, false, false, 0, 0},
		{"stop on quit", false, false, true, 1, 1},
		{"explicit stop", true, true, true, 1, 0},
		{"explicit keep alive", false, true, false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stops, prevented atomic.Int32
			quit := make(chan struct{}, 1)
			coordinator := NewQuitCoordinator(QuitCoordinatorConfig{
				KeepAlive: func() bool { return tc.keepAlive },
				Shutdown: func(ctx context.Context) error {
					stops.Add(1)
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > DefaultShutdownTimeout {
						return errors.New("invalid shutdown deadline")
					}
					return nil
				},
				RequestQuit: func() { quit <- struct{}{} },
			})
			prevent := func() { prevented.Add(1) }
			if tc.explicit {
				coordinator.RequestQuit(tc.stop)
			} else {
				coordinator.HandleBeforeQuit(prevent)
			}
			if tc.explicit || tc.stop {
				receive(t, quit)
			}
			if tc.explicit {
				coordinator.HandleBeforeQuit(prevent)
			}

			if stops.Load() != tc.wantStops || prevented.Load() != tc.wantPrevent ||
				!coordinator.IsQuitting() || coordinator.LastShutdownError() != nil {
				t.Fatalf("stops=%d prevented=%d quitting=%v error=%v",
					stops.Load(), prevented.Load(), coordinator.IsQuitting(), coordinator.LastShutdownError())
			}
		})
	}
}

func TestQuitRefusesPanicThenRetries(t *testing.T) {
	var calls atomic.Int32
	logs := make(chan string, 1)
	failures := make(chan error, 1)
	quit := make(chan struct{}, 1)
	coordinator := NewQuitCoordinator(QuitCoordinatorConfig{
		Shutdown: func(context.Context) error {
			if calls.Add(1) == 1 {
				panic("callback panic")
			}
			return nil
		},
		RequestQuit:         func() { quit <- struct{}{} },
		Logf:                func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) },
		ShutdownErrorFormat: "stop failed (%v)",
		PanicErrorFormat:    "panic reported (%v)",
	})
	coordinator.SetOnShutdownError(func(err error) { failures <- err })
	coordinator.SetRefuseQuitOnShutdownError(true)
	coordinator.RequestQuit(true)
	err := receive(t, failures)
	if err == nil || !strings.Contains(err.Error(), "panic reported (callback panic)") ||
		coordinator.LastShutdownError() != err || !coordinator.ShutdownFailed() || coordinator.IsQuitting() {
		t.Fatalf("panic refusal = %v, failed=%v, quitting=%v",
			err, coordinator.ShutdownFailed(), coordinator.IsQuitting())
	}
	if got := receive(t, logs); got != "stop failed (panic reported (callback panic))" {
		t.Fatalf("shutdown log = %q", got)
	}
	select {
	case <-quit:
		t.Fatal("quit requested after refused shutdown")
	default:
	}
	coordinator.RequestQuit(true)
	receive(t, quit)
	if !coordinator.IsQuitting() || coordinator.ShutdownFailed() || coordinator.LastShutdownError() != nil || calls.Load() != 2 {
		t.Fatalf("retry failed, calls=%d, error=%v", calls.Load(), coordinator.LastShutdownError())
	}
}

func TestQuitPrepareRelaunchKeepDaemonAndCancel(t *testing.T) {
	var stops, prevented atomic.Int32
	quit := make(chan struct{}, 2)
	coordinator := NewQuitCoordinator(QuitCoordinatorConfig{
		KeepAlive: func() bool { return false },
		Shutdown: func(context.Context) error {
			stops.Add(1)
			return nil
		},
		RequestQuit: func() { quit <- struct{}{} },
	})
	prevent := func() { prevented.Add(1) }

	// PrepareRelaunchKeepDaemon lets HandleBeforeQuit proceed without stopping daemon
	// even when KeepAlive() is false.
	coordinator.PrepareRelaunchKeepDaemon()
	coordinator.HandleBeforeQuit(prevent)
	if stops.Load() != 0 || prevented.Load() != 0 || !coordinator.IsQuitting() {
		t.Fatalf("after PrepareRelaunchKeepDaemon: stops=%d prevented=%d quitting=%v",
			stops.Load(), prevented.Load(), coordinator.IsQuitting())
	}

	// If the relaunch quit is canceled, HandleQuitCanceled clears skipStopOnQuit and quitting.
	coordinator.HandleQuitCanceled()
	if coordinator.IsQuitting() {
		t.Fatal("expected IsQuitting() == false after HandleQuitCanceled")
	}

	// Subsequent Cmd+Q must NOT skip shutdown: it must prevent default, run Shutdown, and request quit.
	coordinator.HandleBeforeQuit(prevent)
	receive(t, quit)
	if stops.Load() != 1 || prevented.Load() != 1 || !coordinator.IsQuitting() {
		t.Fatalf("after cancel -> Cmd+Q: stops=%d prevented=%d quitting=%v",
			stops.Load(), prevented.Load(), coordinator.IsQuitting())
	}
}

func TestQuitHandleQuitCanceledIgnoredDuringActiveShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	quit := make(chan struct{}, 1)
	coordinator := NewQuitCoordinator(QuitCoordinatorConfig{
		KeepAlive: func() bool { return false },
		Shutdown: func(context.Context) error {
			close(started)
			<-release
			return nil
		},
		RequestQuit: func() { quit <- struct{}{} },
	})

	var prevented atomic.Int32
	coordinator.HandleBeforeQuit(func() { prevented.Add(1) })
	receive(t, started)
	// Simulates mygo firing OnQuitCanceled while shutdown is running.
	coordinator.HandleQuitCanceled()
	close(release)
	receive(t, quit)
	if prevented.Load() != 1 || !coordinator.IsQuitting() {
		t.Fatalf("prevented=%d quitting=%v", prevented.Load(), coordinator.IsQuitting())
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for callback")
		return *new(T)
	}
}
