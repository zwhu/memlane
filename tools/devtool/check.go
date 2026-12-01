package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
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
	Mode, BaseRef, App                               string
	RacePkgs, Lock, Allow, AllowNewPy, AllowContract []string
	Jobs                                             int
	DryRun, JSON                                     bool
}

func parseCheckArgs(args []string) (checkOptions, error) {
	opts := checkOptions{Jobs: 3}
	appSet := false
	for i := 0; i < len(args); i++ {
		arg, value, assigned := strings.Cut(args[i], "=")
		switch arg {
		case "--changed", "--staged", "--pre-push", "--full", "--release":
			if assigned && arg != "--changed" {
				return opts, fmt.Errorf("unknown check argument %q", args[i])
			}
			if opts.Mode != "" {
				return opts, fmt.Errorf("verification mode flags are mutually exclusive")
			}
			opts.Mode = arg[2:]
			if arg == "--changed" {
				if !assigned && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					value = args[i]
				}
				opts.BaseRef = value
			}
		case "--dry-run", "--json":
			if assigned {
				return opts, fmt.Errorf("unknown check argument %q", args[i])
			}
			if arg == "--dry-run" {
				opts.DryRun = true
			} else {
				opts.JSON = true
			}
		case "--app", "--race-pkg", "--lock", "--allow", "--allow-new-py", "--allow-contract", "--jobs":
			if !assigned {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return opts, fmt.Errorf("%s requires a value", arg)
				}
				i++
				value = args[i]
			}
			switch arg {
			case "--app":
				opts.App, appSet = value, true
			case "--race-pkg":
				opts.RacePkgs = append(opts.RacePkgs, value)
			case "--lock":
				opts.Lock = append(opts.Lock, value)
			case "--allow":
				opts.Allow = append(opts.Allow, value)
			case "--allow-new-py":
				opts.AllowNewPy = append(opts.AllowNewPy, value)
			case "--allow-contract":
				opts.AllowContract = append(opts.AllowContract, value)
			case "--jobs":
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 {
					return opts, fmt.Errorf("--jobs must be >= 1")
				}
				opts.Jobs = n
			}
		default:
			return opts, fmt.Errorf("unknown check argument %q", args[i])
		}
	}
	if opts.Mode == "" {
		opts.Mode = "changed"
	}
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
			cmd := exec.Command(step.Command[0], step.Command[1:]...)
			cmd.Dir = root
			env := os.Environ()
			for key, value := range step.Env {
				env = setEnv(env, key, value)
			}
			cmd.Env = env
			output, err := cmd.CombinedOutput()
			if err == nil {
				return 0, string(output)
			}
			if failure, ok := err.(*exec.ExitError); ok && failure.ExitCode() > 0 {
				return failure.ExitCode(), string(output)
			}
			return 1, string(output) + err.Error()
		},
		runWrapped: func(args []string) int {
			return newTaskRunner(root).run(append([]string{"--", selfExe, "check"}, args...), os.Environ())
		},
	}
}

var goAllFiles = []string{
	"go.mod", "go.sum", "scripts/go.sh", "scripts/devtool.sh", "scripts/patches/mygo-antialiased.json",
	"runtime_assets.go", "arch_guard_test.go", "lint_gate_test.go",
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
	if nodeErr == nil && piErr == nil {
		if resolved, err := filepath.EvalSymlinks(pi); err == nil {
			for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
				loader := filepath.Join(dir, "dist/core/extensions/loader.js")
				if info, err := os.Stat(loader); err == nil && info.Mode().IsRegular() {
					return verification("pi_extension", node, "scripts/test_pi_extension.mjs", dir)
				}
				if dir == filepath.Dir(dir) {
					break
				}
			}
		}
	}
	return checkStep{Name: "pi_extension", Command: []string{}, Status: "skipped", Reason: "node or installed pi extension loader unavailable"}
}

func (r checkRunner) appExecutable(value string) (string, error) {
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		value = filepath.Join(home, strings.TrimPrefix(value, "~"))
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(r.root, value)
	}
	value, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(value); resolveErr == nil {
		value = resolved
	} else if !os.IsNotExist(resolveErr) {
		return "", resolveErr
	}
	info, err := os.Stat(value)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if filepath.Ext(value) != ".app" || info == nil || !info.IsDir() {
		return value, nil
	}
	plistPath := filepath.Join(value, "Contents", "Info.plist")
	data, err := os.ReadFile(plistPath)
	if err != nil {
		return "", err
	}
	if bytes.HasPrefix(data, []byte("bplist")) {
		data, err = exec.Command("plutil", "-convert", "xml1", "-o", "-", plistPath).Output()
		if err != nil {
			return "", fmt.Errorf("convert %s: %w", plistPath, err)
		}
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var plist struct {
		Dict struct {
			Entries []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"dict"`
	}
	if err := decoder.Decode(&plist); err != nil {
		return "", err
	}
	for i, entry := range plist.Dict.Entries {
		if entry.XMLName.Local != "key" || entry.Text != "CFBundleExecutable" {
			continue
		}
		if i+1 < len(plist.Dict.Entries) {
			next := plist.Dict.Entries[i+1]
			name := next.Text
			if next.XMLName.Local == "string" && name != "" && name != "." && name != ".." && filepath.Base(name) == name {
				return filepath.Join(value, "Contents", "MacOS", name), nil
			}
		}
		break
	}
	return "", fmt.Errorf("invalid CFBundleExecutable in %s", value)
}

func (r checkRunner) buildPlan(opts checkOptions) (checkReceipt, error) {
	plan := checkReceipt{Mode: opts.Mode, DryRun: opts.DryRun, ChangedFiles: []string{}, DeletedFiles: []string{},
		EscalationReasons: []string{}, ForbiddenPaths: []string{}, Stages: []checkStage{}}
	changes := map[string]string{}
	if opts.Mode == "changed" || opts.Mode == "staged" {
		var err error
		changes, err = r.collectGitChanges(r.root, opts.Mode == "staged", opts.BaseRef)
		if err != nil {
			return plan, err
		}
	}
	plan.ChangedFiles = append(plan.ChangedFiles, slices.Sorted(maps.Keys(changes))...)
	dirs := map[string]bool{}
	piChanged := false
	for _, rel := range plan.ChangedFiles {
		if changes[rel] == "D" {
			plan.DeletedFiles = append(plan.DeletedFiles, rel)
		} else if strings.HasPrefix(rel, "docs/process/") && rel != "docs/process/README.md" {
			plan.ForbiddenPaths = append(plan.ForbiddenPaths, rel)
		}
		if slices.Contains(goAllFiles, rel) || strings.HasPrefix(rel, "engine/") {
			plan.EscalationReasons = append(plan.EscalationReasons, rel)
		}
		piChanged = piChanged || rel == "scripts/test_pi_extension.mjs" || strings.HasPrefix(rel, "engine/agents/pi/")
		if strings.HasSuffix(rel, ".go") {
			dirs[path.Dir(rel)] = true
		}
	}
	if len(plan.ForbiddenPaths) > 0 {
		return plan, fmt.Errorf("forbidden process artifact paths: %s", strings.Join(plan.ForbiddenPaths, ", "))
	}
	static := checkStage{Stage: 1, Name: "static", Checks: []checkStep{verification("lint", r.selfExe, "lint")}}
	if opts.Mode != "pre-push" {
		args := []string{r.selfExe, "diff-guard"}
		if opts.Mode == "staged" {
			args = append(args, "--staged")
		} else if opts.BaseRef != "" {
			args = append(args, "--base", opts.BaseRef)
		}
		for _, option := range []struct {
			flag   string
			values []string
		}{
			{"--lock", opts.Lock}, {"--allow", opts.Allow}, {"--allow-new-py", opts.AllowNewPy}, {"--allow-contract", opts.AllowContract},
		} {
			for _, value := range option.values {
				args = append(args, option.flag, value)
			}
		}
		static.Checks = append(static.Checks, verification("diff_guard", args...))
	}
	plan.Stages = append(plan.Stages, static)
	full := opts.Mode == "full" || opts.Mode == "release"
	var goChecks []checkStep
	if opts.Mode == "pre-push" {
		goChecks = append(goChecks, goVerification("go_test", "test", "-count=1", "./tools/devtool/..."))
	} else {
		var packages []string
		if full || len(plan.EscalationReasons) > 0 {
			packages = []string{"./..."}
		} else {
			for _, dir := range slices.Sorted(maps.Keys(dirs)) {
				entries, err := os.ReadDir(filepath.Join(r.root, dir))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return plan, err
				}
				if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return !e.IsDir() && strings.HasSuffix(e.Name(), ".go") }) {
					pkg := dir
					if dir != "." {
						pkg = "./" + dir
					}
					packages = append(packages, pkg)
				}
			}
		}
		if len(packages) > 0 {
			goChecks = append(goChecks, goVerification("go_vet", append([]string{"vet"}, packages...)...),
				goVerification("go_test", append([]string{"test", "-count=1"}, packages...)...))
		}
		if len(opts.RacePkgs) > 0 {
			race := slices.Clone(opts.RacePkgs)
			slices.Sort(race)
			step := goVerification("go_race", append([]string{"test", "-race", "-count=1"}, slices.Compact(race)...)...)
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
		smoke := goVerification("release_contract_smoke", "test", "-count=1", "-run", "TestReleaseContractSmoke", "./cmd/memlane")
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
				step.Status = "passed"
				if status != 0 {
					step.Status = "failed"
				}
			})
		}
		group.Wait()
		for _, step := range stage.Checks {
			if code == 0 && step.ReturnCode != nil {
				code = *step.ReturnCode
			}
		}
	}
	return code
}

func (r checkRunner) run(args []string) int {
	opts, err := parseCheckArgs(args)
	if err != nil {
		fmt.Fprintln(r.stderr, err)
		return 2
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
		encoder := json.NewEncoder(r.stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(receipt); err != nil {
			fmt.Fprintln(r.stderr, err)
			return 1
		}
	} else if err != nil {
		fmt.Fprintln(r.stderr, err)
	} else {
		for _, stage := range receipt.Stages {
			for _, step := range stage.Checks {
				detail := step.Status
				if step.Reason != "" {
					detail += " " + step.Reason
				} else if opts.DryRun {
					detail = strings.Join(step.Command, " ")
				}
				fmt.Fprintf(r.stdout, "Stage %d %s %s\n", stage.Stage, step.Name, detail)
				if step.Status == "failed" && step.Output != "" {
					fmt.Fprintln(r.stdout, strings.TrimRight(step.Output, "\n"))
				}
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
	root, err := repoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	selfExe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return newCheckRunner(root, selfExe).run(args)
}
