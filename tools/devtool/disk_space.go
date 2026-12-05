package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	gib               = uint64(1024 * 1024 * 1024)
	minPreFlightBytes = 50 * gib
	minRuntimeBytes   = 55 * gib
	cleanupDeferred   = "cleanup deferred: another managed task is active"
	compilerDeferred  = "cache cleanup deferred: compiler is active"
)

type diskGuard struct {
	root, tempDir     string
	diskFree, dirSize func(string) (uint64, error)
	activeArgs        func() ([]string, error)
	getenv            func(string) string
	stdout, stderr    io.Writer
}

func newDiskGuard(root string) diskGuard {
	return diskGuard{
		root: root, tempDir: os.TempDir(),
		diskFree: func(path string) (uint64, error) {
			var st syscall.Statfs_t
			if err := syscall.Statfs(path, &st); err != nil {
				return 0, err
			}
			return uint64(st.Bavail) * uint64(st.Bsize), nil
		},
		dirSize: directorySize,
		activeArgs: func() ([]string, error) {
			out, err := exec.Command("ps", "-axo", "pid=,args=").Output()
			return strings.Split(string(out), "\n"), err
		},
		getenv: os.Getenv, stdout: os.Stdout, stderr: os.Stderr,
	}
}

func directorySize(path string) (uint64, error) {
	out, err := exec.Command("du", "-sk", path).Output()
	if err != nil {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	var blocks uint64
	_, err = fmt.Sscanf(string(out), "%d", &blocks)
	return blocks * 1024, err
}

// Resolve the deepest existing prefix so missing leaves still match symlink aliases.
func canonicalPath(path string) string {
	resolved, err := resolvePrefix(path, true)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func pathContains(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func stripSeparator(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

func processWords(line string) []string {
	if words, err := shellWords(line); err == nil {
		return words
	}
	return strings.Fields(line)
}

func (g diskGuard) otherTasks(processes []string) bool {
	owner, self := g.getenv("MEMLANE_TASK_OWNER_PID"), strconv.Itoa(os.Getpid())
	for _, line := range processes {
		tokens := processWords(line)
		if len(tokens) < 3 || tokens[0] == owner || tokens[0] == self {
			continue
		}
		args := tokens[1:]
		switch filepath.Base(args[0]) {
		case "sh", "bash", "zsh":
			args = args[1:]
			if len(args) < 2 || !strings.HasSuffix("/"+args[0], "/scripts/devtool.sh") {
				continue
			}
		}
		if filepath.Base(args[0]) != "devtool" && !strings.HasSuffix("/"+args[0], "/scripts/devtool.sh") {
			continue
		}
		command := stripSeparator(args[2:])
		daemon := len(command) >= 3 && filepath.Base(command[0]) == "memlane" && slices.Equal(command[1:3], []string{"dev", "start"})
		if args[1] == "go-exec" || args[1] == "task" && !daemon {
			return true
		}
	}
	return false
}

func (g diskGuard) busy(path string, processes []string) bool {
	relative, _ := filepath.Rel(g.root, path)
	self := strconv.Itoa(os.Getpid())
	return slices.ContainsFunc(processes, func(line string) bool {
		fields := strings.Fields(line)
		return len(fields) >= 2 && fields[0] != self &&
			(strings.Contains(line, path) || strings.Contains(line, relative))
	})
}

func (g diskGuard) trimCaches(limit uint64, processes []string) ([]string, error) {
	for _, line := range processes {
		fields := processWords(line)
		if len(fields) >= 2 && filepath.Base(fields[1]) == "go" && pathContains(g.root, fields[1]) {
			return []string{compilerDeferred}, nil
		}
	}
	removed := []string{}
	cache := filepath.Join(g.root, ".cache")
	// Reject symlinks to caches shared by another worktree or stored under build.
	switch info, err := os.Lstat(cache); {
	case errors.Is(err, os.ErrNotExist), err == nil && !info.IsDir():
		return removed, nil
	case err != nil:
		return removed, err
	}
	for _, name := range []string{"go-build", "swift-icon"} {
		path := filepath.Join(cache, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && (!info.IsDir() || g.busy(path, processes)):
			continue
		case err != nil:
			return removed, err
		}
		size, err := g.dirSize(cache)
		if err != nil {
			return removed, err
		}
		free, err := g.diskFree(g.root)
		if err != nil || size <= limit && free >= minPreFlightBytes {
			return removed, err
		}
		if err := os.RemoveAll(path); err != nil {
			return removed, err
		}
		removed = append(removed, path)
	}
	return removed, nil
}

func lockExclusive(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for err = syscall.EINTR; err == syscall.EINTR; {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (g diskGuard) run(finish bool) int {
	return printError(g.stderr, 1, g.check(finish))
}

func (g diskGuard) check(finish bool) error {
	cache := filepath.Join(g.root, ".cache")
	if info, err := os.Lstat(cache); err == nil && !info.IsDir() {
		return fmt.Errorf("expected a real cache directory: %s", cache)
	}
	lock, err := lockExclusive(filepath.Join(cache, "disk-space.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	before, err := g.diskFree(g.root)
	if err != nil {
		return err
	}
	processes, err := g.activeArgs()
	if err != nil {
		return err
	}
	cleanup := []string{cleanupDeferred}
	if !g.otherTasks(processes) {
		limit := 10 * gib
		if finish {
			limit -= 2 * gib
		}
		if cleanup, err = g.trimCaches(limit, processes); err != nil {
			return err
		}
	}
	after, err := g.diskFree(g.root)
	if err != nil {
		return err
	}
	report := map[string]any{
		"free_before": before, "free_after": after,
		"minimum_free_bytes": minPreFlightBytes, "cache_cleanup": cleanup,
	}
	if err := json.NewEncoder(g.stdout).Encode(report); err != nil {
		return err
	}
	if after < minPreFlightBytes && !finish {
		return errors.New("磁盘不足50 GiB，已停止任务；请清理后再运行。不会删除源码、用户数据或活动目录。")
	}
	return nil
}

func runDiskSpace(args []string) int {
	flags := flag.NewFlagSet("disk-space", flag.ContinueOnError)
	flags.Bool("prune-history", false, "accepted for compatibility; historical builds are preserved")
	finish := flags.Bool("finish", false, "trim caches after a managed task")
	if code, ok := parseFlags(flags, args); !ok {
		return code
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	return inRepo(func(root string) int { return newDiskGuard(root).run(*finish) })
}
