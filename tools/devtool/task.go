package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type taskRunner struct {
	guard                     diskGuard
	pollInterval, gracePeriod time.Duration
	stdin                     io.Reader
}

func newTaskRunner(root string) taskRunner {
	return taskRunner{guard: newDiskGuard(root), pollInterval: 2 * time.Second, gracePeriod: 10 * time.Second, stdin: os.Stdin}
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], key+"="); ok {
			return value
		}
	}
	return ""
}

func setEnv(env []string, key, value string) []string {
	updated := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, key+"=") {
			updated = append(updated, entry)
		}
	}
	return append(updated, key+"="+value)
}

func (r taskRunner) exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	fmt.Fprintln(r.guard.stderr, err)
	return 1
}

func (r taskRunner) run(args, env []string) int {
	args = stripSeparator(args)
	if len(args) == 0 {
		fmt.Fprintln(r.guard.stderr, "usage: devtool task -- command [args...]")
		return 2
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = r.guard.root
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.stdin, r.guard.stdout, r.guard.stderr
	cmd.Env = env
	if envValue(env, "MEMLANE_DISK_TASK") == "1" {
		return r.exitCode(cmd.Run())
	}

	owner := strconv.Itoa(os.Getpid())
	cmd.Env = setEnv(cmd.Env, "MEMLANE_TASK_OWNER_PID", owner)
	getenv := r.guard.getenv
	r.guard.getenv = func(key string) string {
		if key == "MEMLANE_TASK_OWNER_PID" {
			return owner
		}
		return getenv(key)
	}
	if code := r.guard.run(false, false); code != 0 {
		return code
	}
	defer r.guard.run(false, true)
	scratch, err := os.MkdirTemp(r.guard.tempDir, "memlane-task-")
	if err != nil {
		return r.exitCode(err)
	}
	defer os.RemoveAll(scratch)
	cmd.Env = setEnv(cmd.Env, "TMPDIR", scratch+"/")
	cmd.Env = setEnv(cmd.Env, "TMP", scratch)
	cmd.Env = setEnv(cmd.Env, "TEMP", scratch)
	cmd.Env = setEnv(cmd.Env, "MEMLANE_DISK_TASK", "1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Bound Wait when descendants inherit pipes from a caller-supplied writer.
	cmd.WaitDelay = r.pollInterval
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return r.exitCode(err)
	}
	group := -cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	defer func() {
		terminateGroup(group, r.gracePeriod)
		if !waited {
			<-done
		}
	}()

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case err := <-done:
			waited = true
			if errors.Is(err, exec.ErrWaitDelay) {
				return cmd.ProcessState.ExitCode()
			}
			return r.exitCode(err)
		case received := <-signals:
			sig := received.(syscall.Signal)
			_ = syscall.Kill(group, sig)
			// Give the child time to handle the original signal before cleanup.
			grace := time.NewTimer(r.gracePeriod)
			select {
			case <-done:
				waited = true
			case <-grace.C:
				_ = syscall.Kill(group, syscall.SIGKILL)
			}
			grace.Stop()
			return 128 + int(sig)
		case <-timer.C:
			free, err := r.guard.diskFree(r.guard.root)
			if err != nil {
				return r.exitCode(err)
			}
			if free < minRuntimeBytes {
				fmt.Fprintln(r.guard.stderr, "磁盘余量低于55 GiB，停止任务以保护50 GiB安全空间。")
				return 1
			}
			timer.Reset(r.pollInterval)
		}
	}
}

func terminateGroup(group int, grace time.Duration) {
	if err := syscall.Kill(group, syscall.SIGTERM); err != nil {
		return
	}
	timeout := time.NewTimer(grace)
	defer timeout.Stop()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-timeout.C:
			_ = syscall.Kill(group, syscall.SIGKILL)
			return
		case <-poll.C:
			if errors.Is(syscall.Kill(group, 0), syscall.ESRCH) {
				return
			}
		}
	}
}

func runTask(args []string) int {
	root, err := repoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return newTaskRunner(root).run(args, os.Environ())
}
