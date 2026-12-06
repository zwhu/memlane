package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func isolatedCheckRunner(root string) checkRunner {
	return checkRunner{
		root: root, selfExe: "/tool/devtool",
		getenv:            func(string) string { return "1" },
		lookPath:          func(string) (string, error) { return "", os.ErrNotExist },
		collectGitChanges: gitChangesFixture(nil),
		execStep:          func(checkStep) (int, string) { panic("unexpected command execution") },
		runWrapped:        func([]string) int { panic("unexpected task wrapper") },
	}
}

func checkPlanForTest(t *testing.T, r checkRunner, args ...string) checkReceipt {
	t.Helper()
	opts := result(parseCheckArgs(args)).must(t)
	return result(r.buildPlan(opts)).must(t)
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
		flags, mode, base string
		jobs              int
	}{
		{"", "changed", "", 3}, {"--changed --json", "changed", "", 3}, {"--staged", "staged", "", 3},
		{"--changed baseline --jobs 7", "changed", "baseline", 7},
		{"--changed=baseline --jobs=2", "changed", "baseline", 2}, {"--changed=baseline --jobs 2", "changed", "baseline", 2},
	} {
		got := result(parseCheckArgs(strings.Fields(tc.flags))).must(t)
		require(t, got.Mode == tc.mode && got.BaseRef == tc.base && got.Jobs == tc.jobs, "%q: %+v", tc.flags, got)
	}
	for _, invalid := range []string{
		"--changed baseline --staged", "--changed --staged", "--full --release", "--pre-push --staged",
		"--jobs 0", "--jobs bad", "--jobs", "--app Memlane.app", "--release --app", "--unknown",
		"--jobs=0", "--jobs=", "--app=Memlane.app", "--staged=baseline", "--json=true",
	} {
		_, err := parseCheckArgs(strings.Fields(invalid))
		expect(t, err != nil, "accepted %q", invalid)
	}
}

func TestCheckFullAndPrePushStageOrder(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	for _, tc := range []struct {
		flags, pkg string
		checks     []string
	}{
		{"--full --race-pkg ./kit/daemon", "./...", []string{"lint diff_guard", "go_vet go_test go_race", "pi_extension"}},
		{"--pre-push", "./tools/devtool/...", []string{"lint", "go_test"}},
	} {
		plan := checkPlanForTest(t, r, strings.Fields(tc.flags)...)
		requireEqual(t, len(plan.Stages), len(tc.checks))
		for i, stage := range plan.Stages {
			var names []string
			for _, step := range stage.Checks {
				names = append(names, step.Name)
			}
			requireEqual(t, stage.Stage, i+1)
			requireEqual(t, names, strings.Fields(tc.checks[i]))
		}
		commands := checkCommands(plan)
		requireEqual(t, commands["go_test"].Command, []string{"sh", "scripts/go.sh", "test", "-count=1", tc.pkg})
		if plan.Mode == "full" {
			requireEqual(t, commands["go_race"].Env, map[string]string{"CGO_ENABLED": "1"})
			pi := commands["pi_extension"]
			require(t, pi.Status == "skipped" && pi.Reason != "", "%+v", pi)
		}
	}
}

func TestCheckReleaseAppResolution(t *testing.T) {
	root := t.TempDir()
	const app = "Release.app"
	writeTestFile(t, root, app+"/Contents/Info.plist", `<?xml version="1.0"?>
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
	resolved := result(filepath.EvalSymlinks(root)).must(t)
	requireEqual(t, step.Env["MEMLANE_RELEASE_SMOKE_BIN"], filepath.Join(resolved, app, "Contents", "MacOS", "Memlane & Beta"))
	plain := checkCommands(checkPlanForTest(t, r, "--release"))["release_contract_smoke"]
	require(t, len(plain.Env) == 0, "%+v", plain)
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
			expect(t, !(root != r.root || staged != tc.staged || base != tc.base), "git arguments %q %t %q", root, staged, base)
			return map[string]string{"docs/guide.md": "M"}, nil
		}
		scope := []string{"--lock", "app/*", "--lock", "kit/", "--allow", "docs/", "--allow-new-py", "scripts/new.py", "--allow-contract", "core/hooks/contract_test.go"}
		plan := checkPlanForTest(t, r, append(tc.flags, scope...)...)
		want := append([]string{r.selfExe, "diff-guard"}, append(tc.want, scope...)...)
		require(t, !(calls != 1 || len(plan.Stages) != 1 || !slices.Equal(checkCommands(plan)["diff_guard"].Command, want)), "plan %+v", plan)
	}
}

func TestCheckTargetPackagesAndEscalation(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	putFiles(t, r.root, map[string]string{"core/hooks/present.go": "package hooks", "cmd/memlane/hook.go": "package main"})
	r.collectGitChanges = gitChangesFixture(map[string]string{"core/hooks/adapter.go": "D", "cmd/memlane/hook.go": "M", "core/gone/only.go": "D"})
	plan := checkPlanForTest(t, r, "--changed")
	requireEqual(t, checkCommands(plan)["go_test"].Command, strings.Fields("sh scripts/go.sh test -count=1 ./cmd/memlane ./core/hooks"))
	requireEqual(t, plan.DeletedFiles, []string{"core/gone/only.go", "core/hooks/adapter.go"})
	for _, rel := range strings.Fields("go.mod go.sum scripts/go.sh scripts/devtool.sh scripts/patches/mygo-antialiased.json internal/runtimeassets/assets.go tools/devtool/arch_guard_test.go tools/devtool/lint_gate_test.go core/hooks/assets/pi/index.ts") {
		r.collectGitChanges = gitChangesFixture(map[string]string{rel: "D"})
		plan := checkPlanForTest(t, r, "--changed")
		requireEqual(t, checkCommands(plan)["go_test"].Command, strings.Fields("sh scripts/go.sh test -count=1 ./..."))
		requireEqual(t, plan.EscalationReasons, []string{rel})
		requireEqual(t, plan.DeletedFiles, []string{rel})
	}
	r.collectGitChanges = gitChangesFixture(nil)
	steps := checkCommands(checkPlanForTest(t, r, "--race-pkg", "./kit", "--race-pkg", "./kit"))
	requireEqual(t, len(steps), 3)
	requireEqual(t, steps["go_race"].Command, strings.Fields("sh scripts/go.sh test -race -count=1 ./kit"))
}

func gitChangesFixture(changes map[string]string) func(string, bool, string) (map[string]string, error) {
	return func(string, bool, string) (map[string]string, error) { return changes, nil }
}

func dryRunReceipt(t *testing.T, r checkRunner, code int, flags ...string) checkReceipt {
	t.Helper()
	var stdout, stderr bytes.Buffer
	r.stdout, r.stderr = &stdout, &stderr
	got := r.run(append([]string{"--dry-run", "--json"}, flags...))
	require(t, got == code, "exit %d, want %d: %s", got, code, &stderr)
	var receipt checkReceipt
	must(t, json.Unmarshal(stdout.Bytes(), &receipt))
	return receipt
}

func TestCheckDryRunUsesSelfExecutable(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	receipt := dryRunReceipt(t, r, 0, "--pre-push")
	steps := checkCommands(receipt)
	require(t, receipt.OK && receipt.DryRun && len(steps) == 2 && steps["go_test"].Status == "", "receipt %+v", receipt)
	requireEqual(t, steps["lint"].Command, []string{r.selfExe, "lint"})
}

func TestCheckPiLoaderDiscoveryAndTargeting(t *testing.T) {
	root := t.TempDir()
	r := isolatedCheckRunner(root)
	entry := filepath.Join(root, "package", "dist", "nested", "cli.js")
	writeTestFile(t, root, "package/dist/nested/cli.js", "")
	writeTestFile(t, root, "package/dist/core/extensions/loader.js", "")
	pi := filepath.Join(root, "pi")
	must(t, os.Symlink(entry, pi))
	r.lookPath = func(name string) (string, error) {
		return map[string]string{"node": "/tool/node", "pi": pi}[name], nil
	}
	r.collectGitChanges = gitChangesFixture(map[string]string{"scripts/test_pi_extension.mjs": "M"})
	step := checkCommands(checkPlanForTest(t, r, "--changed"))["pi_extension"]
	resolved := result(filepath.EvalSymlinks(filepath.Join(root, "package"))).must(t)
	require(t, slices.Equal(step.Command, []string{"/tool/node", "scripts/test_pi_extension.mjs", resolved}), "%+v", step)
}

func TestCheckProcessArtifactRejectionAndDryRunNoWrapper(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	r.getenv = func(string) string { return "" }
	r.collectGitChanges = gitChangesFixture(map[string]string{"docs/process/README.md": "M", "docs/process/run.log": "A", "docs/process/old.log": "D"})
	receipt := dryRunReceipt(t, r, 1)
	if receipt.OK || !slices.Equal(receipt.ForbiddenPaths, []string{"docs/process/run.log"}) ||
		!slices.Equal(receipt.DeletedFiles, []string{"docs/process/old.log"}) || len(receipt.Stages) != 0 {
		t.Fatalf("receipt %+v", receipt)
	}
}

func TestCheckDirectExecutionUsesTaskWrapper(t *testing.T) {
	r := isolatedCheckRunner(t.TempDir())
	r.getenv = func(name string) string {
		expect(t, name == "MEMLANE_DISK_TASK", "unexpected env variable %s", name)
		return ""
	}
	args := []string{"--full", "--json"}
	r.runWrapped = func(got []string) int {
		expect(t, slices.Equal(got, args), "wrapper arguments %v", got)
		return 42
	}
	requireEqual(t, r.run(args), 42)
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
	requireEqual(t, r.executeStages(stages, 3), 7)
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
	steps := []checkStep{verification("first"), verification("second"), verification("third")}
	done := make(chan int, 1)
	go func() { done <- r.executeStages([]checkStage{{1, "static", steps}}, 2) }()
	first, second := awaitTest(t, started), awaitTest(t, started)
	require(t, first != "third" && second != "third", "check limit exceeded: %s, %s", first, second)
	release <- struct{}{}
	requireEqual(t, awaitTest(t, started), "third")
	release <- struct{}{}
	release <- struct{}{}
	requireEqual(t, awaitTest(t, done), 0)
	for _, step := range steps {
		expect(t, step.Output == step.Name, "%+v", step)
	}
}

func awaitTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for check")
		var zero T
		return zero
	}
}

func TestCheckGitStatusDeletionsAndUntrackedRespectIndex(t *testing.T) {
	root := devtoolRepo(t, map[string]string{"old.py": "pass", "change.go": "package sample\n"})
	devtoolGit(t, root, "rm", "old.py")
	writeTestFile(t, root, "staged file.md", "new")
	devtoolGit(t, root, "add", "staged file.md")
	writeTestFile(t, root, "change.go", "package sample\nvar Changed bool\n")
	writeTestFile(t, root, "new space.py", "pass")
	for _, tc := range []struct {
		staged bool
		base   string
		want   map[string]string
	}{
		{true, "", map[string]string{"old.py": "D", "staged file.md": "A"}},
		{false, "HEAD", map[string]string{"old.py": "D", "staged file.md": "A", "change.go": "M", "new space.py": "A"}},
	} {
		got, err := collectGitChanges(root, tc.staged, tc.base)
		require(t, err == nil && maps.Equal(got, tc.want), "staged %t: %v, %v", tc.staged, got, err)
	}
	if _, err := collectGitChanges(root, false, "invalid-baseline"); err == nil {
		t.Fatal("accepted invalid base ref")
	}
}
