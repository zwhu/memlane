package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestManagedInstallFailureRetainsExitCodeAndRedactsOutput(t *testing.T) {
	t.Parallel()
	err := runManaged(context.Background(), t.TempDir(), "/bin/sh", "-c", "echo 'API_KEY=private-value' >&2; exit 7")
	var failure *CommandFailure
	if !errors.As(err, &failure) || failure.ExitCode != 7 || strings.Contains(failure.Output, "private-value") {
		t.Fatal(err)
	}
}

func TestManagedInstallCancellationStopsOwnedProcessGroup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := runManaged(ctx, t.TempDir(), "/bin/sh", "-c", "sleep 30 & wait")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatal("owned install did not stop promptly", err)
	}
}

func TestManagedInstallMissingExecutableRetainsOriginalLaunchError(t *testing.T) {
	t.Parallel()
	err := runManaged(context.Background(), t.TempDir(), "/nonexistent/memlane-python")
	var failure *CommandFailure
	if !errors.As(err, &failure) || failure.ExitCode >= 0 || !strings.Contains(failure.Output, "no such file") {
		t.Fatal(err)
	}
}
