package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	gib                     = uint64(1024 * 1024 * 1024)
	minPreFlightBytes       = 50 * gib
	minRuntimeBytes         = 55 * gib
	defaultReceiptRetention = 100
	cleanupDeferred         = "cleanup deferred: another managed task is active"
	compilerDeferred        = "cache cleanup deferred: compiler is active"
)

var receiptNameRE = regexp.MustCompile("^[0-9]{8}-[0-9]{6}\\.json$")
var errRuntimeDependencies = errors.New("daily runtime dependencies unavailable; cleanup refused")

type diskGuard struct {
	root, keep, retained, dependencies, tempDir, lockPath string
	diskFree, dirSize                                     func(string) (uint64, error)
	activeArgs, worktrees, mappedFiles                    func() ([]string, error)
	now                                                   func() time.Time
	getenv                                                func(string) string
	stdout, stderr                                        io.Writer
}

func newDiskGuard(root string) diskGuard {
	return diskGuard{
		root: root, keep: filepath.Join(root, "build/goal-agent-batch-window-20261110-002"),
		retained:     filepath.Join(root, "build/disk-cleanup/retained-package.txt"),
		dependencies: filepath.Join(root, "build/disk-cleanup/retained-dependencies.txt"),
		tempDir:      os.TempDir(), lockPath: filepath.Join(root, ".cache/disk-space.lock"),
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
		worktrees: func() ([]string, error) {
			out, err := exec.Command("git", "-C", root, "worktree", "list", "--porcelain").Output()
			var paths []string
			for line := range strings.SplitSeq(string(out), "\n") {
				if path, ok := strings.CutPrefix(line, "worktree "); ok && canonicalPath(path) != canonicalPath(root) {
					paths = append(paths, path)
				}
			}
			return paths, err
		},
		mappedFiles: func() ([]string, error) {
			out, err := exec.Command("/usr/sbin/lsof", "-n", "-P", "-a", "-c", "memlane", "-d", "txt", "-Fn").Output()
			var status *exec.ExitError
			if errors.As(err, &status) && status.ExitCode() == 1 && len(status.Stderr) == 0 {
				err = nil
			}
			return strings.Split(string(out), "\n"), err
		},
		now: time.Now, getenv: os.Getenv, stdout: os.Stdout, stderr: os.Stderr,
	}
}

func directorySize(path string) (uint64, error) {
	out, err := exec.Command("du", "-sk", path).Output()
	if err != nil {
		if missingPath(path) {
			return 0, nil
		}
		return 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, errors.New("du returned no directory size")
	}
	blocks, err := strconv.ParseUint(fields[0], 10, 64)
	return blocks * 1024, err
}

func expandHome(path string) string {
	if expanded, err := expandUserHome(path); err == nil {
		return expanded
	}
	return path
}

// Resolve the deepest existing prefix so missing leaves still match symlink aliases.
func canonicalPath(path string) string {
	resolved, err := resolvePath(path, true)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func pathContains(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func protectedPath(path string, deps []string) bool {
	path = canonicalPath(path)
	for _, dep := range deps {
		dep = canonicalPath(dep)
		if pathContains(path, dep) || pathContains(dep, path) {
			return true
		}
	}
	return false
}

func dependencyObject(raw []byte, optional bool) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if optional && (len(raw) == 0 || string(raw) == "null") {
		return nil, nil
	}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, errRuntimeDependencies
	}
	return fields, nil
}

func dependencyPath(raw json.RawMessage) (string, error) {
	var path string
	if len(raw) != 0 && json.Unmarshal(raw, &path) != nil {
		return "", errRuntimeDependencies
	}
	path = expandHome(path)
	if path != "" && (!filepath.IsAbs(path) || strings.ContainsRune(path, 0)) {
		return "", errRuntimeDependencies
	}
	return path, nil
}

func (g diskGuard) retainedDependencies() ([]string, error) {
	var protected []string
	data, err := os.ReadFile(g.dependencies)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if path := strings.TrimSpace(line); path != "" {
			protected = append(protected, canonicalPath(relativeTo(g.root, expandHome(path))))
		}
	}
	configPath := filepath.Join(g.root, ".local/daily/runtime.json")
	data, err = os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) && missingPath(configPath) {
		return protected, nil
	}
	if err != nil {
		return nil, errRuntimeDependencies
	}
	config, err := dependencyObject(data, false)
	if err != nil {
		return nil, err
	}
	protected = append(protected, canonicalPath(configPath))
	add := func(raw json.RawMessage) error {
		path, err := dependencyPath(raw)
		if path != "" {
			protected = append(protected, canonicalPath(path))
		}
		return err
	}
	configKeys := []string{"store_root", "official_data", "official_source", "official_archive", "python", "graph_assets",
		"service_environment_file", "token_file", "completion_token_file", "codex_executable", "auth_home", "opencode_plugin_dir"}
	projectKeys := []string{"plugin_dir", "registry_file", "management_token_file"}
	fields := config
	for _, scope := range []struct {
		keys  []string
		child string
	}{{configKeys, "project_control"}, {projectKeys, "agent_control_token_files"}} {
		for _, key := range scope.keys {
			if err := add(fields[key]); err != nil {
				return nil, err
			}
		}
		fields, err = dependencyObject(fields[scope.child], true)
		if err != nil {
			return nil, err
		}
	}
	for _, raw := range fields {
		if err := add(raw); err != nil {
			return nil, err
		}
	}
	if path, _ := dependencyPath(config["service_environment_file"]); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, errRuntimeDependencies
		}
		fields, err := dependencyObject(data, false)
		if err != nil {
			return nil, err
		}
		for _, key := range []string{"HF_HOME", "ENOLA_PATH", "TIKTOKEN_CACHE_DIR"} {
			if err := add(fields[key]); err != nil {
				return nil, err
			}
		}
	}
	return protected, nil
}

func isScript(path, name string) bool {
	return path == "scripts/"+name || strings.HasSuffix(path, "/scripts/"+name)
}

func stripSeparator(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

func longLivedDev(args []string) bool {
	args = stripSeparator(args)
	if len(args) >= 2 && strings.Contains(filepath.Base(args[0]), "python") {
		args = args[1:]
	}
	if len(args) >= 3 && filepath.Base(args[0]) == "memlane" && args[1] == "dev" {
		return args[2] == "start"
	}
	if len(args) == 0 || !isScript(args[0], "dev.py") {
		return false
	}
	for i := 1; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--config", "--component-root", "--uv":
			i++
		default:
			if !strings.HasPrefix(arg, "-") {
				return arg == "start" || arg == "setup"
			}
		}
	}
	return true
}

func shellName(name string) bool { return name == "sh" || name == "bash" || name == "zsh" }
func devtoolName(path string) bool {
	return filepath.Base(path) == "devtool" || isScript(path, "devtool.sh")
}

func (g diskGuard) otherTasks(processes []string) bool {
	owner := g.getenv("MEMLANE_TASK_OWNER_PID")
	for _, line := range processes {
		tokens, err := shellWords(line)
		if err != nil {
			tokens = strings.Fields(line)
		}
		if len(tokens) < 3 || tokens[0] == owner || tokens[0] == strconv.Itoa(os.Getpid()) {
			continue
		}
		args := tokens[1:]
		name := filepath.Base(args[0])
		switch {
		case strings.Contains(name, "python") && isScript(args[1], "task.py"):
			if !longLivedDev(args[2:]) {
				return true
			}
			continue
		case shellName(name) && isScript(args[1], "devtool.sh"):
			args = args[1:]
		}
		if len(args) >= 2 && devtoolName(args[0]) &&
			(args[1] == "go-exec" || args[1] == "task" && !longLivedDev(args[2:])) {
			return true
		}
	}
	return false
}

func (g diskGuard) inUse(path string, protected, processes []string) bool {
	return protectedPath(path, protected) || g.busy(path, processes)
}

func (g diskGuard) busy(path string, processes []string) bool {
	relative := path
	if path != g.root && pathContains(g.root, path) {
		relative, _ = filepath.Rel(g.root, path)
	}
	for _, line := range processes {
		if !strings.Contains(line, path) && !strings.Contains(line, relative) {
			continue
		}
		if strings.Contains(line, "disk-space") || strings.Contains(line, "python3 -") || strings.Contains(line, "/bin/zsh -lc") {
			continue
		}
		// Match executables, so unrelated artifact paths containing devtool stay protected.
		fields := strings.Fields(line)
		if len(fields) >= 2 && (filepath.Base(fields[1]) == "devtool" || filepath.Base(fields[1]) == "devtool.sh" ||
			len(fields) >= 3 && shellName(filepath.Base(fields[1])) && isScript(fields[2], "devtool.sh")) {
			continue
		}
		return true
	}
	return false
}

func pruneCleanupReceipts(logDir string, keep int) ([]string, error) {
	removed := []string{}
	entries, err := readOptionalDir(logDir)
	if err != nil {
		return nil, err
	}
	var receipts []string
	for _, entry := range entries {
		if !receiptNameRE.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			receipts = append(receipts, filepath.Join(logDir, entry.Name()))
		}
	}
	for _, path := range receipts[:max(0, len(receipts)-max(0, keep))] {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, path)
	}
	return removed, nil
}

type historyCleanup struct {
	RemovedFiles   []string `json:"removed_files"`
	RemovedBundles []string `json:"removed_bundles"`
	SkippedActive  []string `json:"skipped_active"`
	LogicalBytes   uint64   `json:"logical_bytes"`
}

func (g diskGuard) retainedPackage(build string) (string, error) {
	data, err := os.ReadFile(g.retained)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if path := strings.TrimSpace(string(data)); err == nil && path != "" {
		path = canonicalPath(relativeTo(g.root, path))
		if info, err := os.Stat(path); err == nil && info.IsDir() && path != build && pathContains(build, path) {
			return path, nil
		}
	}
	return g.keep, nil
}

func (g diskGuard) pruneHistory() (historyCleanup, error) {
	report := historyCleanup{RemovedFiles: []string{}, RemovedBundles: []string{}, SkippedActive: []string{}}
	processes, err := g.activeArgs()
	if err != nil {
		return report, err
	}
	protected, err := g.retainedDependencies()
	if err != nil {
		return report, err
	}
	trees, err := g.worktrees()
	if err != nil {
		return report, err
	}
	protected = append(protected, trees...)
	build := filepath.Join(g.root, "build")
	resolvedBuild := canonicalPath(build)
	keep, err := g.retainedPackage(resolvedBuild)
	if err != nil {
		return report, err
	}
	protected = append(protected, keep)
	mapped, err := g.mappedFiles()
	if err != nil {
		return report, err
	}
	for _, line := range mapped {
		path, ok := strings.CutPrefix(line, "n")
		if !ok || !filepath.IsAbs(path) {
			continue
		}
		for dir := filepath.Dir(canonicalPath(path)); dir != resolvedBuild && pathContains(resolvedBuild, dir); dir = filepath.Dir(dir) {
			if filepath.Ext(dir) == ".app" {
				protected = append(protected, dir)
				break
			}
		}
	}
	var targets []string
	for _, location := range []struct{ dir, prefix string }{{build, ""}, {g.tempDir, "memlane-"}} {
		entries, err := readOptionalDir(location.dir)
		if err != nil {
			return report, err
		}
		for _, entry := range entries {
			if entry.IsDir() && (location.dir == build || strings.HasPrefix(entry.Name(), location.prefix)) {
				targets = append(targets, filepath.Join(location.dir, entry.Name()))
			}
		}
	}
	for _, target := range targets {
		if g.inUse(target, protected, processes) {
			report.SkippedActive = append(report.SkippedActive, target)
			continue
		}
		err := filepath.WalkDir(target, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch name := entry.Name(); {
			case entry.IsDir() && name == ".git":
				return filepath.SkipDir
			case entry.IsDir() && strings.HasPrefix(name, "Memlane") && strings.HasSuffix(name, ".app"):
				return report.pruneBundle(path, g.busy(path, processes))
			case entry.IsDir(), entry.Type()&os.ModeSymlink != 0:
				return nil
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".json", ".jsonl", ".md", ".html", ".svg", ".log", ".txt":
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && info.Size() >= 8*1024*1024 {
				if err := os.Remove(path); err != nil {
					return err
				}
				report.RemovedFiles = append(report.RemovedFiles, path)
				report.LogicalBytes += uint64(info.Size())
			}
			return nil
		})
		if err != nil {
			return report, err
		}
	}
	return report, nil
}

func (r *historyCleanup) pruneBundle(path string, busy bool) error {
	if busy {
		r.SkippedActive = append(r.SkippedActive, path)
	} else if err := os.RemoveAll(path); err != nil {
		return err
	} else {
		r.RemovedBundles = append(r.RemovedBundles, path)
	}
	return filepath.SkipDir
}

func (g diskGuard) trimCaches(limit uint64) ([]string, error) {
	protected, err := g.retainedDependencies()
	if err != nil {
		return nil, err
	}
	processes, err := g.activeArgs()
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(processes, func(line string) bool {
		fields := strings.Fields(line)
		return len(fields) >= 2 && pathContains(g.root, fields[1]) &&
			slices.Contains([]string{"go", "rustc", "cargo", "uv"}, filepath.Base(fields[1]))
	}) {
		return []string{compilerDeferred}, nil
	}
	removed := []string{}
	cache := filepath.Join(g.root, ".cache")
	if info, err := os.Lstat(cache); err == nil && !info.IsDir() {
		return removed, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	for _, name := range []string{"go-build", "cognee-target", "cognee-service-build", "python-worker-build", "uv", "swift-icon"} {
		path := filepath.Join(cache, name)
		directory, err := optionalDirectory(path)
		if err != nil {
			return removed, err
		}
		if !directory || g.inUse(path, protected, processes) {
			continue
		}
		size, err := g.dirSize(cache)
		if err != nil {
			return removed, err
		}
		free, err := g.diskFree(g.root)
		if err != nil {
			return removed, err
		}
		if size <= limit && free >= minPreFlightBytes {
			break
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
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		switch err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err {
		case nil:
			return file, nil
		case syscall.EINTR:
		default:
			file.Close()
			return nil, err
		}
	}
}

func (g diskGuard) run(prune, finish bool) int {
	return reportError(g.stderr, g.check(prune, finish))
}

func (g diskGuard) check(prune, finish bool) error {
	lock, err := lockExclusive(g.lockPath)
	if err != nil {
		return err
	}
	defer lock.Close()
	before, err := g.diskFree(g.root)
	if err != nil {
		return err
	}
	report := map[string]any{"free_before": before, "minimum_free_bytes": minPreFlightBytes}
	processes, err := g.activeArgs()
	if err != nil {
		return err
	}
	deferred := g.otherTasks(processes)
	report["cache_cleanup"] = []string{cleanupDeferred}
	if !deferred {
		if prune {
			history, err := g.pruneHistory()
			if err != nil {
				return err
			}
			report["history"] = history
		}
		limit := 10 * gib
		if finish {
			limit -= 2 * gib
		}
		removed, err := g.trimCaches(limit)
		if err != nil {
			return err
		}
		report["cache_cleanup"] = removed
	}
	after, err := g.diskFree(g.root)
	if err != nil {
		return err
	}
	report["free_after"] = after
	if prune || finish {
		logDir := filepath.Join(g.root, "build/disk-cleanup")
		if prune || !deferred {
			receipt := filepath.Join(logDir, g.now().Format("20060102-150405")+".json")
			if err := writeReceipt(receipt, report); err != nil {
				return err
			}
		}
		if _, err := pruneCleanupReceipts(logDir, defaultReceiptRetention); err != nil {
			return err
		}
	}
	delete(report, "history")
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
	prune := flags.Bool("prune-history", false, "prune unused historical build artifacts")
	finish := flags.Bool("finish", false, "trim caches after a managed task")
	if code, ok := parseFlags(flags, args); !ok {
		return code
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	return inRepo(func(root string) int { return newDiskGuard(root).run(*prune, *finish) })
}
