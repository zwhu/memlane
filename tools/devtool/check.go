package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type checkOptions struct {
	guardOptions
	Mode, App    string
	RacePkgs     []string
	Jobs         int
	DryRun, JSON bool
}

func parseCheckArgs(args []string) (checkOptions, error) {
	opts := checkOptions{Jobs: 3}
	appSet := false
	toggles := map[string]*bool{"--dry-run": &opts.DryRun, "--json": &opts.JSON}
	repeated := map[string]*[]string{"--race-pkg": &opts.RacePkgs}
	for _, option := range opts.guardPatterns() {
		repeated[option.flag] = option.values
	}
	for i := 0; i < len(args); i++ {
		arg, value, assigned := strings.Cut(args[i], "=")
		next := i+1 < len(args) && !strings.HasPrefix(args[i+1], "-")
		option := repeated[arg]
		switch {
		case arg == "--changed" || !assigned && slices.Contains([]string{"--staged", "--pre-push", "--full", "--release"}, arg):
			if opts.Mode != "" {
				return opts, fmt.Errorf("verification mode flags are mutually exclusive")
			}
			opts.Mode = arg[2:]
			if arg == "--changed" && !assigned && next {
				i++
				value = args[i]
			}
			opts.BaseRef = value
		case !assigned && toggles[arg] != nil:
			*toggles[arg] = true
		case option != nil || arg == "--app" || arg == "--jobs":
			if !assigned {
				if !next {
					return opts, fmt.Errorf("%s requires a value", arg)
				}
				i++
				value = args[i]
			}
			switch arg {
			case "--app":
				opts.App, appSet = value, true
			case "--jobs":
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 {
					return opts, fmt.Errorf("--jobs must be >= 1")
				}
				opts.Jobs = n
			default:
				*option = append(*option, value)
			}
		default:
			return opts, fmt.Errorf("unknown check argument %q", args[i])
		}
	}
	opts.Mode = cmp.Or(opts.Mode, "changed")
	if appSet && opts.Mode != "release" {
		return opts, fmt.Errorf("--app requires --release")
	}
	return opts, nil
}

type checkStep struct {
	Name           string            `json:"name"`
	Command        []string          `json:"command"`
	Env            map[string]string `json:"env,omitempty"`
	Status         string            `json:"status,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	ReturnCode     *int              `json:"returncode,omitempty"`
	Output         string            `json:"output,omitempty"`
	ElapsedSeconds *float64          `json:"elapsed_s,omitempty"`
}

type checkStage struct {
	Stage  int         `json:"stage"`
	Name   string      `json:"name"`
	Checks []checkStep `json:"checks"`
}

type checkReceipt struct {
	OK                bool         `json:"ok"`
	Mode              string       `json:"mode"`
	DryRun            bool         `json:"dry_run"`
	ChangedFiles      []string     `json:"changed_files"`
	DeletedFiles      []string     `json:"deleted_files"`
	EscalationReasons []string     `json:"escalation_reasons"`
	ForbiddenPaths    []string     `json:"forbidden_paths"`
	Stages            []checkStage `json:"stages"`
	Error             string       `json:"error,omitempty"`
}

type checkRunner struct {
	root, selfExe     string
	getenv            func(string) string
	lookPath          func(string) (string, error)
	collectGitChanges func(string, bool, string) (map[string]string, error)
	execStep          func(checkStep) (int, string)
	runWrapped        func([]string) int
	stdout, stderr    io.Writer
}

func newCheckRunner(root, selfExe string) checkRunner {
	return checkRunner{
		root: root, selfExe: selfExe, getenv: os.Getenv, lookPath: exec.LookPath,
		collectGitChanges: collectGitChanges, stdout: os.Stdout, stderr: os.Stderr,
		execStep: func(step checkStep) (int, string) {
			cmd := commandIn(root, step.Command[0], step.Command[1:]...)
			env := os.Environ()
			for key, value := range step.Env {
				env = setEnv(env, key, value)
			}
			cmd.Env = env
			output, err := cmd.CombinedOutput()
			code, runErr := commandExit(err, 0)
			if runErr != nil || code < 0 {
				return 1, string(output) + err.Error()
			}
			return code, string(output)
		},
		runWrapped: func(args []string) int {
			return newTaskRunner(root).run(append([]string{"--", selfExe, "check"}, args...), os.Environ())
		},
	}
}

var goAllFiles = []string{
	"go.mod", "go.sum", "scripts/go.sh", "scripts/devtool.sh", "scripts/patches/mygo-antialiased.json",
	"internal/runtimeassets/assets.go", "tools/devtool/arch_guard_test.go", "tools/devtool/lint_gate_test.go",
}

func verification(name string, command ...string) checkStep {
	return checkStep{Name: name, Command: command}
}

func goVerification(name string, args ...string) checkStep {
	return verification(name, append([]string{"sh", "scripts/go.sh"}, args...)...)
}

func (r checkRunner) piExtensionStep() checkStep {
	node, nodeErr := r.lookPath("node")
	pi, piErr := r.lookPath("pi")
	if resolved, err := filepath.EvalSymlinks(pi); nodeErr == nil && piErr == nil && err == nil {
		dir := findAncestor(func(dir string) bool {
			return isRegular(filepath.Join(dir, "dist/core/extensions/loader.js"), true)
		}, filepath.Dir(resolved))
		if dir != "" {
			return verification("pi_extension", node, "scripts/test_pi_extension.mjs", dir)
		}
	}
	return checkStep{Name: "pi_extension", Command: []string{}, Status: "skipped", Reason: "node or installed pi extension loader unavailable"}
}

func (r checkRunner) appExecutable(value string) (string, error) {
	value, err := expandUserHome(value)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(r.root, value)
	}
	value, err = filepath.Abs(value)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(value)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	value = cmp.Or(resolved, value)
	info, err := os.Stat(value)
	switch {
	case err != nil && !os.IsNotExist(err):
		return "", err
	case filepath.Ext(value) != ".app" || info == nil || !info.IsDir():
		return value, nil
	}
	infoStrings, err := readPlist(value, false)
	if err != nil {
		return "", err
	}
	if name := infoStrings["CFBundleExecutable"]; validExecutableName(name) {
		return filepath.Join(value, "Contents", "MacOS", name), nil
	}
	return "", fmt.Errorf("invalid CFBundleExecutable in %s", value)
}

func (r checkRunner) buildPlan(opts checkOptions) (checkReceipt, error) {
	plan := checkReceipt{Mode: opts.Mode, DryRun: opts.DryRun, ChangedFiles: []string{}, DeletedFiles: []string{},
		EscalationReasons: []string{}, ForbiddenPaths: []string{}, Stages: []checkStage{}}
	var changes map[string]string
	if opts.Mode == "changed" || opts.Mode == "staged" {
		var err error
		changes, err = r.collectGitChanges(r.root, opts.Mode == "staged", opts.BaseRef)
		if err != nil {
			return plan, err
		}
	}
	plan.ChangedFiles = sortedKeys(changes)
	dirs := map[string]bool{}
	piChanged := false
	for _, rel := range plan.ChangedFiles {
		if changes[rel] == "D" {
			plan.DeletedFiles = append(plan.DeletedFiles, rel)
		} else if strings.HasPrefix(rel, "docs/process/") && rel != "docs/process/README.md" {
			plan.ForbiddenPaths = append(plan.ForbiddenPaths, rel)
		}
		if slices.Contains(goAllFiles, rel) || strings.HasPrefix(rel, "core/hooks/assets/") || strings.HasPrefix(rel, "core/profiles/prompts/") {
			plan.EscalationReasons = append(plan.EscalationReasons, rel)
		}
		piChanged = piChanged || rel == "scripts/test_pi_extension.mjs" || strings.HasPrefix(rel, "core/hooks/assets/pi/")
		if strings.HasSuffix(rel, ".go") {
			dirs[path.Dir(rel)] = true
		}
	}
	if len(plan.ForbiddenPaths) > 0 {
		return plan, fmt.Errorf("forbidden process artifact paths: %s", strings.Join(plan.ForbiddenPaths, ", "))
	}
	static := checkStage{1, "static", []checkStep{verification("lint", r.selfExe, "lint")}}
	if opts.Mode != "pre-push" {
		args := []string{r.selfExe, "diff-guard"}
		if opts.Mode == "staged" {
			args = append(args, "--staged")
		} else if opts.BaseRef != "" {
			args = append(args, "--base", opts.BaseRef)
		}
		for _, pattern := range opts.guardPatterns() {
			for _, value := range *pattern.values {
				args = append(args, pattern.flag, value)
			}
		}
		static.Checks = append(static.Checks, verification("diff_guard", args...))
	}
	plan.Stages = append(plan.Stages, static)
	full := opts.Mode == "full" || opts.Mode == "release"
	var goChecks []checkStep
	if opts.Mode == "pre-push" {
		goChecks = []checkStep{goVerification("go_test", "test", "-count=1", "./tools/devtool/...")}
	} else {
		packages := []string{"./..."}
		if !full && len(plan.EscalationReasons) == 0 {
			packages = nil
			for _, dir := range sortedKeys(dirs) {
				entries, err := os.ReadDir(filepath.Join(r.root, dir))
				if err != nil && !os.IsNotExist(err) {
					return plan, err
				}
				if slices.ContainsFunc(entries, func(e os.DirEntry) bool {
					return !e.IsDir() && strings.HasSuffix(e.Name(), ".go")
				}) {
					if dir != "." {
						dir = "./" + dir
					}
					packages = append(packages, dir)
				}
			}
		}
		if len(packages) > 0 {
			goChecks = append(goChecks, goVerification("go_vet", append([]string{"vet"}, packages...)...),
				goVerification("go_test", append([]string{"test", "-count=1"}, packages...)...))
		}
		if race := slices.Compact(slices.Sorted(slices.Values(opts.RacePkgs))); len(race) > 0 {
			step := goVerification("go_race", append([]string{"test", "-race", "-count=1"}, race...)...)
			step.Env = map[string]string{"CGO_ENABLED": "1"}
			goChecks = append(goChecks, step)
		}
	}
	if len(goChecks) > 0 {
		plan.Stages = append(plan.Stages, checkStage{2, "go", goChecks})
	}
	if full || piChanged {
		plan.Stages = append(plan.Stages, checkStage{3, "suites", []checkStep{r.piExtensionStep()}})
	}
	if opts.Mode == "release" {
		smoke := goVerification("release_contract_smoke", releaseSmokeArgs...)
		if opts.App != "" {
			bin, err := r.appExecutable(opts.App)
			if err != nil {
				return plan, err
			}
			smoke.Env = map[string]string{"MEMLANE_RELEASE_SMOKE_BIN": bin}
		}
		plan.Stages = append(plan.Stages, checkStage{4, "release", []checkStep{smoke}})
	}
	return plan, nil
}

func (r checkRunner) executeStages(stages []checkStage, jobs int) int {
	code := 0
	for _, stage := range stages {
		if code != 0 {
			for i := range stage.Checks {
				stage.Checks[i].Status, stage.Checks[i].Reason = "skipped", "earlier stage failed"
			}
			continue
		}
		var group sync.WaitGroup
		slots := make(chan struct{}, max(1, min(jobs, len(stage.Checks))))
		for i := range stage.Checks {
			step := &stage.Checks[i]
			if step.Status == "skipped" {
				continue
			}
			slots <- struct{}{}
			group.Go(func() {
				defer func() { <-slots }()
				start := time.Now()
				status, output := r.execStep(*step)
				elapsed := time.Since(start).Round(time.Millisecond).Seconds()
				step.ReturnCode, step.Output, step.ElapsedSeconds = &status, output, &elapsed
				step.Status = executionStatus(status == 0)
			})
		}
		group.Wait()
		firstFailure := slices.IndexFunc(stage.Checks, func(step checkStep) bool {
			return step.ReturnCode != nil && *step.ReturnCode != 0
		})
		if firstFailure >= 0 {
			code = *stage.Checks[firstFailure].ReturnCode
		}
	}
	return code
}

func (r checkRunner) run(args []string) int {
	opts, err := parseCheckArgs(args)
	if err != nil {
		return printError(r.stderr, 2, err)
	}
	if !opts.DryRun && r.getenv("MEMLANE_DISK_TASK") != "1" {
		return r.runWrapped(args)
	}
	receipt, err := r.buildPlan(opts)
	code := 0
	if err != nil {
		code = 1
		receipt.Error = err.Error()
	} else if !opts.DryRun {
		code = r.executeStages(receipt.Stages, opts.Jobs)
	}
	receipt.OK = code == 0
	if opts.JSON {
		return writeCommandReport(r.stdout, r.stderr, receipt, true, code)
	}
	if err != nil {
		return printError(r.stderr, 1, err)
	}
	for _, stage := range receipt.Stages {
		for _, step := range stage.Checks {
			detail := step.Status
			switch {
			case step.Reason != "":
				detail += " " + step.Reason
			case opts.DryRun:
				detail = strings.Join(step.Command, " ")
			}
			fmt.Fprintf(r.stdout, "Stage %d %s %s\n", stage.Stage, step.Name, detail)
			if step.Status == "failed" && step.Output != "" {
				fmt.Fprintln(r.stdout, strings.TrimRight(step.Output, "\n"))
			}
		}
	}
	return code
}

func runCheck(args []string) int {
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		fmt.Println("usage: devtool check [--changed [BASE_REF] | --staged | --pre-push | --full | --release [--app PATH]] [--race-pkg PKG] [--lock PAT] [--allow PAT] [--allow-new-py PAT] [--allow-contract PAT] [--jobs N] [--dry-run] [--json]")
		return 0
	}
	return inRepo(func(root string) int {
		exe, err := os.Executable()
		if err != nil {
			return printError(os.Stderr, 1, err)
		}
		return newCheckRunner(root, exe).run(args)
	})
}
