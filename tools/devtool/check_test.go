package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func isolatedCheckRunner(root string) checkRunner {
	return checkRunner{
		root: root, selfExe: "/tool/devtool",
		getenv:            func(string) string { return "1" },
		lookPath:          func(string) (string, error) { return "", os.ErrNotExist },
		collectGitChanges: func(string, bool, string) (map[string]string, error) { return nil, nil },
		execStep:          func(checkStep) (int, string) { panic("unexpected command execution") },
		runWrapped:        func([]string) int { panic("unexpected task wrapper") },
	}
}

func checkPlanForTest(t *testing.T, r checkRunner, args ...string) checkReceipt {
	t.Helper()
	opts, err := parseCheckArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.buildPlan(opts)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func checkCommands(plan checkReceipt) map[string]checkStep {
	steps := map[string]checkStep{}
	for _, stage := range plan.Stages {
		for _, step := range stage.Checks {
			steps[step.Name] = step
		}
	}
	return steps
}

func TestCheckArgs(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		mode, base string
		jobs       int
	}{
		{nil, "changed", "", 3},
		{[]string{"--changed", "--json"}, "changed", "", 3},
		{[]string{"--changed", "baseline", "--jobs", "7"}, "changed", "baseline", 7},
		{[]string{"--changed=baseline", "--jobs=2"}, "changed", "baseline", 2},
		{[]string{"--changed=baseline", "--jobs", "2"}, "changed", "baseline", 2},
		{[]string{"--staged"}, "staged", "", 3},
	} {
		got, err := parseCheckArgs(tc.args)
		if err != nil || got.Mode != tc.mode || got.BaseRef != tc.base || got.Jobs != tc.jobs {
			t.Errorf("%v: %+v, %v", tc.args, got, err)
		}
	}
	for _, args := range [][]string{
		{"--changed", "baseline", "--staged"}, {"--changed", "--staged"}, {"--full", "--release"}, {"--pre-push", "--staged"},
		{"--jobs", "0"}, {"--jobs", "bad"}, {"--jobs"}, {"--app", "Memlane.app"}, {"--release", "--app"}, {"--unknown"},
		{"--jobs=0"}, {"--jobs="}, {"--app=Memlane.app"}, {"--staged=baseline"}, {"--json=true"},
	} {
		if _, err := parseCheckArgs(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCheckFullAndPrePushStageOrder(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	for _, tc := range []struct {
		flags  []string
		checks [][]string
	}{
		{[]string{"--full", "--race-pkg", "./kit/daemon"}, [][]string{{"lint", "diff_guard"}, {"go_vet", "go_test", "go_race"}, {"pi_extension"}}},
		{[]string{"--pre-push"}, [][]string{{"lint"}, {"go_test"}}},
	} {
		plan := checkPlanForTest(t, r, tc.flags...)
		if len(plan.Stages) != len(tc.checks) {
			t.Fatalf("stages %+v", plan.Stages)
		}
		for i, stage := range plan.Stages {
			var names []string
			for _, step := range stage.Checks {
				names = append(names, step.Name)
			}
			if stage.Stage != i+1 || !slices.Equal(names, tc.checks[i]) {
				t.Fatalf("stage %+v, want %v", stage, tc.checks[i])
			}
		}
		commands := checkCommands(plan)
		pkg := "./..."
		if plan.Mode == "pre-push" {
			pkg = "./tools/devtool/..."
		}
		if !slices.Equal(commands["go_test"].Command, []string{"sh", "scripts/go.sh", "test", "-count=1", pkg}) {
			t.Fatal(commands["go_test"])
		}
		if plan.Mode == "full" && (!maps.Equal(commands["go_race"].Env, map[string]string{"CGO_ENABLED": "1"}) ||
			commands["pi_extension"].Status != "skipped" || commands["pi_extension"].Reason == "") {
			t.Fatal(commands)
		}
	}
}

func TestCheckReleaseAppResolution(t *testing.T) {
	root := t.TempDir()
	const app = "Release.app"
	writeDevtoolFixture(t, root, app+"/Contents/Info.plist", `<?xml version="1.0"?>
<plist version="1.0"><dict>
 <key>Other</key><dict><key>CFBundleExecutable</key><string>Wrong</string></dict>
 <key>CFBundleExecutable</key><string>Memlane &amp; Beta</string>
</dict></plist>`)
	r := isolatedCheckRunner(root)
	plan := checkPlanForTest(t, r, "--release", "--app", app)
	step := checkCommands(plan)["release_contract_smoke"]
	if len(plan.Stages) != 4 || plan.Stages[3].Stage != 4 || plan.Stages[3].Name != "release" ||
		!slices.Equal(step.Command, []string{"sh", "scripts/go.sh", "test", "-count=1", "-run", "TestReleaseContractSmoke", "./cmd/memlane"}) {
		t.Fatalf("release stage %+v", plan.Stages)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := step.Env["MEMLANE_RELEASE_SMOKE_BIN"]; got != filepath.Join(resolved, app, "Contents", "MacOS", "Memlane & Beta") {
		t.Fatal(got)
	}
	plain := checkCommands(checkPlanForTest(t, r, "--release"))["release_contract_smoke"]
	if len(plain.Env) != 0 {
		t.Fatal(plain)
	}
}

func TestCheckDiffGuardForwarding(t *testing.T) {
	for _, tc := range []struct {
		flags, want []string
		staged      bool
		base        string
	}{
		{[]string{"--changed", "baseline"}, []string{"--base", "baseline"}, false, "baseline"},
		{[]string{"--staged"}, []string{"--staged"}, true, ""},
	} {
		r := isolatedCheckRunner(t.TempDir())
		calls := 0
		r.collectGitChanges = func(root string, staged bool, base string) (map[string]string, error) {
			calls++
			if root != r.root || staged != tc.staged || base != tc.base {
				t.Errorf("git arguments %q %t %q", root, staged, base)
			}
			return map[string]string{"docs/guide.md": "M"}, nil
		}
		scope := []string{"--lock", "app/*", "--lock", "kit/", "--allow", "docs/", "--allow-new-py", "scripts/new.py", "--allow-contract", "core/hooks/contract_test.go"}
		plan := checkPlanForTest(t, r, append(tc.flags, scope...)...)
		want := append([]string{r.selfExe, "diff-guard"}, append(tc.want, scope...)...)
		if calls != 1 || len(plan.Stages) != 1 || !slices.Equal(checkCommands(plan)["diff_guard"].Command, want) {
			t.Fatalf("plan %+v", plan)
		}
	}
}

func TestCheckTargetPackagesAndEscalation(t *testing.T) {
	root := t.TempDir()
	r := isolatedCheckRunner(root)
	writeDevtoolFixture(t, root, "core/hooks/present.go", "package hooks\n")
	writeDevtoolFixture(t, root, "cmd/memlane/hook.go", "package main\n")
	r.collectGitChanges = func(string, bool, string) (map[string]string, error) {
		return map[string]string{"core/hooks/adapter.go": "D", "cmd/memlane/hook.go": "M", "core/gone/only.go": "D"}, nil
	}
	plan := checkPlanForTest(t, r, "--changed")
	if got := checkCommands(plan)["go_test"].Command; !slices.Equal(got, []string{"sh", "scripts/go.sh", "test", "-count=1", "./cmd/memlane", "./core/hooks"}) {
		t.Fatal(got)
	}
	if !slices.Equal(plan.DeletedFiles, []string{"core/gone/only.go", "core/hooks/adapter.go"}) {
		t.Fatal(plan.DeletedFiles)
	}
	for _, rel := range []string{"go.mod", "go.sum", "scripts/go.sh", "scripts/devtool.sh", "scripts/patches/mygo-antialiased.json", "runtime_assets.go", "arch_guard_test.go", "lint_gate_test.go", "engine/agents/pi/index.ts"} {
		r.collectGitChanges = func(string, bool, string) (map[string]string, error) { return map[string]string{rel: "D"}, nil }
		plan := checkPlanForTest(t, r, "--changed")
		if !slices.Equal(checkCommands(plan)["go_test"].Command, []string{"sh", "scripts/go.sh", "test", "-count=1", "./..."}) ||
			!slices.Equal(plan.EscalationReasons, []string{rel}) || !slices.Equal(plan.DeletedFiles, []string{rel}) {
			t.Fatalf("%s: %+v", rel, plan)
		}
	}
	r.collectGitChanges = func(string, bool, string) (map[string]string, error) { return nil, nil }
	race := checkCommands(checkPlanForTest(t, r, "--race-pkg", "./kit", "--race-pkg", "./kit"))
	if len(race) != 3 || !slices.Equal(race["go_race"].Command, []string{"sh", "scripts/go.sh", "test", "-race", "-count=1", "./kit"}) {
		t.Fatal(race)
	}
}

func TestCheckDryRunUsesSelfExecutable(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	var stdout, stderr bytes.Buffer
	r.stdout, r.stderr = &stdout, &stderr
	if code := r.run([]string{"--pre-push", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	var receipt checkReceipt
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	steps := checkCommands(receipt)
	if !receipt.OK || !receipt.DryRun || !slices.Equal(steps["lint"].Command, []string{r.selfExe, "lint"}) ||
		len(steps) != 2 || steps["go_test"].Status != "" {
		t.Fatalf("receipt %+v", receipt)
	}
}

func TestCheckPiLoaderDiscoveryAndTargeting(t *testing.T) {
	root := t.TempDir()
	r := isolatedCheckRunner(root)
	entry := filepath.Join(root, "package", "dist", "nested", "cli.js")
	writeDevtoolFixture(t, root, "package/dist/nested/cli.js", "")
	writeDevtoolFixture(t, root, "package/dist/core/extensions/loader.js", "")
	pi := filepath.Join(root, "pi")
	if err := os.Symlink(entry, pi); err != nil {
		t.Fatal(err)
	}
	r.lookPath = func(name string) (string, error) {
		switch name {
		case "node":
			return "/tool/node", nil
		case "pi":
			return pi, nil
		default:
			return "", os.ErrNotExist
		}
	}
	r.collectGitChanges = func(string, bool, string) (map[string]string, error) {
		return map[string]string{"scripts/test_pi_extension.mjs": "M"}, nil
	}
	step := checkCommands(checkPlanForTest(t, r, "--changed"))["pi_extension"]
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, "package"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(step.Command, []string{"/tool/node", "scripts/test_pi_extension.mjs", resolved}) {
		t.Fatal(step)
	}
}

func TestCheckProcessArtifactRejectionAndDryRunNoWrapper(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	var stdout, stderr bytes.Buffer
	r.stdout, r.stderr = &stdout, &stderr
	r.getenv = func(string) string { return "" }
	r.collectGitChanges = func(string, bool, string) (map[string]string, error) {
		return map[string]string{"docs/process/README.md": "M", "docs/process/run.log": "A", "docs/process/old.log": "D"}, nil
	}
	if code := r.run([]string{"--dry-run", "--json"}); code != 1 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	var receipt checkReceipt
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.OK || !slices.Equal(receipt.ForbiddenPaths, []string{"docs/process/run.log"}) ||
		!slices.Equal(receipt.DeletedFiles, []string{"docs/process/old.log"}) || len(receipt.Stages) != 0 {
		t.Fatalf("receipt %+v", receipt)
	}
}

func TestCheckDirectExecutionUsesTaskWrapper(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	r.getenv = func(name string) string {
		if name != "MEMLANE_DISK_TASK" {
			t.Errorf("unexpected env variable %s", name)
		}
		return ""
	}
	args := []string{"--full", "--json"}
	r.runWrapped = func(got []string) int {
		if !slices.Equal(got, args) {
			t.Errorf("wrapper arguments %v", got)
		}
		return 42
	}
	if got := r.run(args); got != 42 {
		t.Fatalf("exit %d", got)
	}
}

func TestCheckFailedStagePreservesExitAndSkipsDependents(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	stages := []checkStage{
		{1, "static", []checkStep{verification("lint", "lint"), verification("guard", "diff-guard")}},
		{2, "go", []checkStep{verification("go", "go")}},
		{3, "suites", []checkStep{{Name: "pi", Status: "skipped", Reason: "missing"}}},
	}
	var calls atomic.Int32
	r.execStep = func(step checkStep) (int, string) {
		calls.Add(1)
		if step.Name == "lint" {
			return 7, "details"
		}
		return 8, "other details"
	}
	if code := r.executeStages(stages, 3); code != 7 {
		t.Fatal(code)
	}
	lint := stages[0].Checks[0]
	if calls.Load() != 2 || lint.Output != "details" || lint.Status != "failed" || lint.ElapsedSeconds == nil ||
		stages[0].Checks[1].Name != "guard" || stages[1].Checks[0].Status != "skipped" ||
		stages[2].Checks[0].Reason != "earlier stage failed" {
		t.Fatalf("stages %+v", stages)
	}
}

func TestCheckStageConcurrencyLimit(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	started := make(chan string, 3)
	release := make(chan struct{}, 3)
	defer close(release)
	r.execStep = func(step checkStep) (int, string) {
		started <- step.Name
		<-release
		return 0, step.Name
	}
	steps := []checkStep{verification("first", "first"), verification("second", "second"), verification("third", "third")}
	done := make(chan int, 1)
	go func() { done <- r.executeStages([]checkStage{{1, "static", steps}}, 2) }()
	next := func() string {
		t.Helper()
		select {
		case name := <-started:
			return name
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent check did not start")
		}
		return ""
	}
	first, second := next(), next()
	if first == "third" || second == "third" {
		t.Fatal("check limit exceeded")
	}
	release <- struct{}{}
	if got := next(); got != "third" {
		t.Fatal(got)
	}
	release <- struct{}{}
	release <- struct{}{}
	select {
	case code := <-done:
		if code != 0 || steps[0].Output != "first" || steps[1].Output != "second" || steps[2].Output != "third" {
			t.Fatalf("exit %d: %+v", code, steps)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stage did not finish")
	}
}

func TestCheckGitStatusDeletionsAndUntrackedRespectIndex(t *testing.T) {
	root := devtoolRepo(t, map[string]string{"old.py": "pass", "change.go": "package sample\n"})
	devtoolGit(t, root, "rm", "old.py")
	writeDevtoolFixture(t, root, "staged file.md", "new")
	devtoolGit(t, root, "add", "staged file.md")
	writeDevtoolFixture(t, root, "change.go", "package sample\nvar Changed bool\n")
	writeDevtoolFixture(t, root, "new space.py", "pass")
	for _, tc := range []struct {
		staged bool
		base   string
		want   map[string]string
	}{
		{true, "", map[string]string{"old.py": "D", "staged file.md": "A"}},
		{false, "HEAD", map[string]string{"old.py": "D", "staged file.md": "A", "change.go": "M", "new space.py": "A"}},
	} {
		got, err := collectGitChanges(root, tc.staged, tc.base)
		if err != nil || !maps.Equal(got, tc.want) {
			t.Fatalf("staged %t: %v, %v", tc.staged, got, err)
		}
	}
	if _, err := collectGitChanges(root, false, "invalid-baseline"); err == nil {
		t.Fatal("accepted invalid base ref")
	}
}
