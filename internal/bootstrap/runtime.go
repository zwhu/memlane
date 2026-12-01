package bootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

type tailWriter struct{ data []byte }

func (w *tailWriter) Write(p []byte) (int, error) {
	n := len(p)
	const limit = 64 * 1024
	if len(p) >= limit {
		w.data = append(w.data[:0], p[len(p)-limit:]...)
	} else {
		w.data = append(w.data, p...)
		if len(w.data) > limit {
			w.data = append([]byte(nil), w.data[len(w.data)-limit:]...)
		}
	}
	return n, nil
}

type CommandFailure = aiinstaller.CommandFailure

func runManaged(ctx context.Context, root, executable string, args ...string) error {
	return runManagedInDir(ctx, root, root, executable, nil, args...)
}

func runManagedInDir(ctx context.Context, root, dir, executable string, env []string, args ...string) error {
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "TMPDIR=" + root, "LANG=en_US.UTF-8", "UV_NO_CONFIG=1", "UV_PYTHON_DOWNLOADS=never", "PYTHONDONTWRITEBYTECODE=1", "HF_HUB_OFFLINE=1"}
	cmd.Env = append(cmd.Env, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	output := &tailWriter{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else {
			return &CommandFailure{ExitCode: code, Output: RedactInstallerText(err.Error() + "\n" + string(output.data))}
		}
		return &CommandFailure{ExitCode: code, Output: RedactInstallerText(string(output.data))}
	}
	return nil
}
