package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
			for _, line := range strings.Split(string(out), "\n") {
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
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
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
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

// Resolve the deepest existing prefix so missing leaves still match symlink aliases.
func canonicalPath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	prefix := absolute
	var suffix string
	for {
		if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return absolute
		}
		suffix = filepath.Join(filepath.Base(prefix), suffix)
		prefix = parent
	}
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

func readJSONObject(data []byte) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return nil, errRuntimeDependencies
	}
	return object, nil
}

func dependencyPath(value json.RawMessage) (string, error) {
	if len(value) == 0 {
		return "", nil
	}
	var path string
	if err := json.Unmarshal(value, &path); err != nil {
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
	for _, line := range strings.Split(string(data), "\n") {
		if path := strings.TrimSpace(line); path != "" {
			path = expandHome(path)
			if !filepath.IsAbs(path) {
				path = filepath.Join(g.root, path)
			}
			protected = append(protected, canonicalPath(path))
		}
	}
	configPath := filepath.Join(g.root, ".local/daily/runtime.json")
	data, err = os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(configPath); errors.Is(statErr, os.ErrNotExist) {
			return protected, nil
		}
	}
	if err != nil {
		return nil, errRuntimeDependencies
	}
	config, err := readJSONObject(data)
	if err != nil {
		return nil, err
	}
	protected = append(protected, canonicalPath(configPath))
	add := func(object map[string]json.RawMessage, keys ...string) error {
		for _, key := range keys {
			path, err := dependencyPath(object[key])
			if err != nil {
				return err
			}
			if path != "" {
				protected = append(protected, canonicalPath(path))
			}
		}
		return nil
	}
	if err := add(config, "store_root", "official_data", "official_source", "official_archive", "python", "graph_assets", "service_environment_file", "token_file", "completion_token_file", "codex_executable", "auth_home", "opencode_plugin_dir"); err != nil {
		return nil, err
	}
	if raw := config["project_control"]; len(raw) != 0 && string(raw) != "null" {
		project, err := readJSONObject(raw)
		if err != nil {
			return nil, err
		}
		if err := add(project, "plugin_dir", "registry_file", "management_token_file"); err != nil {
			return nil, err
		}
		if raw := project["agent_control_token_files"]; len(raw) != 0 && string(raw) != "null" {
			tokens, err := readJSONObject(raw)
			if err != nil {
				return nil, err
			}
			for key := range tokens {
				if err := add(tokens, key); err != nil {
					return nil, err
				}
			}
		}
	}
	if path, _ := dependencyPath(config["service_environment_file"]); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, errRuntimeDependencies
		}
		environment, err := readJSONObject(data)
		if err != nil {
			return nil, err
		}
		if err := add(environment, "HF_HOME", "ENOLA_PATH", "TIKTOKEN_CACHE_DIR"); err != nil {
			return nil, err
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
	skipValue := false
	for _, arg := range args[1:] {
		if skipValue {
			skipValue = false
			continue
		}
		switch arg {
		case "--config", "--component-root", "--uv":
			skipValue = true
		default:
			if !strings.HasPrefix(arg, "-") {
				return arg == "start" || arg == "setup"
			}
		}
	}
	return true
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
		if strings.Contains(name, "python") && isScript(args[1], "task.py") {
			if !longLivedDev(args[2:]) {
				return true
			}
			continue
		}
		if (name == "sh" || name == "bash" || name == "zsh") && isScript(args[1], "devtool.sh") {
			args = args[1:]
		}
		if len(args) < 2 || (filepath.Base(args[0]) != "devtool" && !isScript(args[0], "devtool.sh")) {
			continue
		}
		if args[1] == "go-exec" || (args[1] == "task" && !longLivedDev(args[2:])) {
			return true
		}
	}
	return false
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
		// Identify wrappers by executable, so an unrelated path containing devtool
		// does not hide a process actually using an artifact.
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			switch filepath.Base(fields[1]) {
			case "devtool", "devtool.sh":
				continue
			case "sh", "bash", "zsh":
				if len(fields) >= 3 && isScript(fields[2], "devtool.sh") {
					continue
				}
			}
		}
		return true
	}
	return false
}

func pruneCleanupReceipts(logDir string, keep int) ([]string, error) {
	removed := []string{}
	info, err := os.Lstat(logDir)
	if errors.Is(err, os.ErrNotExist) {
		return removed, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return removed, nil
	}
	entries, err := os.ReadDir(logDir)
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
	keep := g.keep
	data, err := os.ReadFile(g.retained)
	if err == nil && strings.TrimSpace(string(data)) != "" {
		candidate := strings.TrimSpace(string(data))
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(g.root, candidate)
		}
		candidate = canonicalPath(candidate)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() &&
			candidate != canonicalPath(build) && pathContains(canonicalPath(build), candidate) {
			keep = candidate
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	protected = append(protected, keep)
	mapped, err := g.mappedFiles()
	if err != nil {
		return report, err
	}
	resolvedBuild := canonicalPath(build)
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
	for _, dir := range []string{build, g.tempDir} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return report, err
		}
		if !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return report, err
		}
		for _, entry := range entries {
			if entry.IsDir() && (dir == build || strings.HasPrefix(entry.Name(), "memlane-")) {
				targets = append(targets, filepath.Join(dir, entry.Name()))
			}
		}
	}
	for _, target := range targets {
		if protectedPath(target, protected) || g.busy(target, processes) {
			report.SkippedActive = append(report.SkippedActive, target)
			continue
		}
		err := filepath.WalkDir(target, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == ".git" {
					return filepath.SkipDir
				}
				if strings.HasPrefix(entry.Name(), "Memlane") && strings.HasSuffix(entry.Name(), ".app") {
					if g.busy(path, processes) {
						report.SkippedActive = append(report.SkippedActive, path)
					} else {
						if err := os.RemoveAll(path); err != nil {
							return err
						}
						report.RemovedBundles = append(report.RemovedBundles, path)
					}
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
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

func (g diskGuard) trimCaches(limit uint64) ([]string, error) {
	protected, err := g.retainedDependencies()
	if err != nil {
		return nil, err
	}
	processes, err := g.activeArgs()
	if err != nil {
		return nil, err
	}
	for _, line := range processes {
		fields := strings.Fields(line)
		if len(fields) < 2 || !pathContains(g.root, fields[1]) {
			continue
		}
		switch filepath.Base(fields[1]) {
		case "go", "rustc", "cargo", "uv":
			return []string{compilerDeferred}, nil
		}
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
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if !info.IsDir() || protectedPath(path, protected) || g.busy(path, processes) {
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
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EINTR) {
			file.Close()
			return nil, err
		}
	}
}

func (g diskGuard) run(prune, finish bool) int {
	if err := g.check(prune, finish); err != nil {
		fmt.Fprintln(g.stderr, err)
		return 1
	}
	return 0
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
	if deferred {
		report["cache_cleanup"] = []string{cleanupDeferred}
	} else {
		if prune {
			history, err := g.pruneHistory()
			if err != nil {
				return err
			}
			report["history"] = history
		}
		limit := 10 * gib
		if finish {
			limit = 8 * gib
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
			data, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return err
			}
			if err := writeChanged(filepath.Join(logDir, g.now().Format("20060102-150405")+".json"), append(data, '\n')); err != nil {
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
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	root, err := repoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return newDiskGuard(root).run(*prune, *finish)
}
