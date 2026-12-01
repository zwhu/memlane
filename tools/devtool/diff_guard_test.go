package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func devtoolGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	output, err := gitOutput(root, args...)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func devtoolRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	devtoolGit(t, root, "init", "-q")
	for rel, source := range files {
		writeDevtoolFixture(t, root, rel, source)
	}
	devtoolGit(t, root, "add", ".")
	devtoolGit(t, root, "-c", "user.name=Devtool Test", "-c", "user.email=devtool@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "baseline", "--allow-empty")
	return root
}

func guardForTest(t *testing.T, root string, opts guardOptions) guardReport {
	t.Helper()
	report, err := diffGuard(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func guardHasBlock(report guardReport, code, rel string, line int) bool {
	return slices.ContainsFunc(report.Blocks, func(b guardBlock) bool { return b.Code == code && b.Path == rel && (line == 0 || b.Line == line) })
}

func guardHasAudit(report guardReport, kind, rel string, line int) bool {
	return slices.ContainsFunc(report.Audits, func(a guardAudit) bool { return a.Kind == kind && a.Path == rel && (line == 0 || a.Line == line) })
}

func allGuardLines(source string) map[int]bool {
	lines := map[int]bool{}
	for i := range strings.Count(source, "\n") + 1 {
		lines[i+1] = true
	}
	return lines
}

func TestDiffGuardTierAClassification(t *testing.T) {
	for _, rel := range []string{"kit/ui/a.go", "app/a.go", "core/a.go", "cmd/a.go", "internal/a.go", "tools/devtool/a.go", "tools/devtool/release/a.go"} {
		if !isTierAProduction(rel) {
			t.Errorf("expected Tier A: %s", rel)
		}
	}
	for _, rel := range []string{"tools/devtool/a_test.go", "core/a_test.go", "docs/a.go", "scripts/mod.py", "arch_guard_test.go", "runtime_assets.go", "tools/other/a.go"} {
		if isTierAProduction(rel) {
			t.Errorf("unexpected Tier A: %s", rel)
		}
	}
}

func TestDiffGuardGoErrorsCommentsAndAudits(t *testing.T) {
	const rel = "internal/demo/sample.go"
	source := `package demo
import "time"
func run() error {
    _ = "TODO inside string is ok"
    _ = "memlane:allow-guard(string is not a waiver)"
    // WORKAROUND: quick patch
    if err != nil {}
    if err != nil {
      /* comment-only body */
    }
    if err != nil { return nil }
    for { if err != nil { continue }; if err != nil { break } }
    time.Sleep(time.Second)
    // memlane:allow-guard(documented)
    if err != nil {}
    if err != nil {} // memlane:allow-guard(another reason)
    // memlane:allow-guard()
    return nil
}
`
	var report guardReport
	report.analyzeGo(rel, source, "", allGuardLines(source), false)
	for _, want := range []struct {
		code string
		line int
	}{{"DG003", 6}, {"DG002", 7}, {"DG002", 8}, {"DG003", 17}} {
		if !guardHasBlock(report, want.code, rel, want.line) {
			t.Errorf("missing block %+v: %+v", want, report.Blocks)
		}
	}
	if len(report.Blocks) != 4 {
		t.Fatalf("unexpected blocks %+v", report.Blocks)
	}
	for _, want := range []struct {
		kind string
		line int
	}{
		{"new_import", 2}, {"go_err_swallow_candidate", 11}, {"go_err_swallow_candidate", 12},
		{"fallback_or_sleep", 13}, {"allow_guard", 14}, {"allow_guard", 16},
	} {
		if !guardHasAudit(report, want.kind, rel, want.line) {
			t.Errorf("missing audit %+v: %+v", want, report.Audits)
		}
	}
}

func TestDiffGuardGoImportBoundaries(t *testing.T) {
	root := memlaneModule
	cognee := root + "/core/engine/cognee"
	cases := []struct {
		rel, imported string
		blocked       bool
	}{
		{"tools/devtool/main.go", "golang.org/x/sys/unix", true},
		{"tools/devtool/release/build_release.go", "github.com/pkg/errors", true},
		{"tools/devtool/main.go", "C", true},
		{"tools/devtool/release/build_release.go", root + "/kit/daemon", true},
		{"tools/devtool/site/prepare_release_site.go", "crypto/sha256", false},
		{"kit/sample.go", root, true},
		{"kit/sample.go", root + "/core", true},
		{"kit/sample.go", root + "/core/domain", true},
		{"kit/sample.go", root + "/app", true},
		{"kit/sample.go", root + "/app/shell", true},
		{"kit/sample.go", root + "/internal", true},
		{"kit/sample.go", root + "/internal/setup", true},
		{"kit/sample.go", root + "/kit/ui", false},
		{"kit/sample.go", root + "/coreutils", false},
		{"kit/sample.go", root + "-other/core", false},
		{"core/domain/sample.go", root + "/app", true},
		{"core/domain/sample.go", root + "/app/shell", true},
		{"core/domain/sample.go", root + "/kit/ui", true},
		{"core/domain/sample.go", root + "/kit/ui/theme", true},
		{"core/domain/sample.go", root + "/kit/uikit", false},
		{"core/domain/sample.go", root + "/kit/agents", false},
		{"core/domain/sample.go", cognee, true},
		{"core/gateway/sample.go", cognee + "/client", true},
		{"core/engine/other/sample.go", cognee, true},
		{"core/engine/cognee_extra/sample.go", cognee, true},
		{"app/sample.go", cognee, true},
		{"kit/sample.go", cognee, true},
		{"internal/sample.go", cognee, true},
		{"internal/sample.go", cognee + "tools", false},
		{"core/engine/cognee/sample.go", cognee + "/client", true},
		{"core/engine/cognee/client/sample.go", cognee, true},
		{"core/engine/factory.go", cognee, true},
		{"cmd/memlane/main.go", cognee + "/client", true},
		{"cmd/memlane/main.go", cognee, true},
		{"core/engine/cognee/sample.go", cognee, true},
		{"cmd/memlane/daemon.go", root + "/core/engine/native", false},
		{"core/engine/native/store.go", root + "/core/engine", false},
		{"core/gateway/files.go", root + "/core/engine/native", true},
		{"core/engine/native/completer.go", root + "/core/gateway/completion", true},
		{"core/engine/native/store.go", root + "/kit/agents", true},
		{"core/engine/native/store.go", root + "/internal/bootstrap", true},
		{"core/engine/native/store.go", root + "/core/engine/other", true},
		{"core/engine/native/store.go", root, true},
		{"core/engine/native/store.go", root + "/core/domain", true},
		{"core/engine/native/store.go", root + "/core/engine/native/sub", false},
		{"app/sample.go", root + "/core/domain", false},
		{"kit/sample_test.go", root + "/core/domain", false},
		{"tools/devtool/main.go", root, true},
		{"tools/devtool/main.go", root + "/core", true},
		{"tools/devtool/main.go", root + "/tools/devtool/release", false},
		{"tools/devtool/main.go", "os/exec", false},
		{"app/sample.go", root + "/tools/devtool", true},
		{"runtime_assets.go", root + "/tools/devtool/release", true},
		{"tools/sample.go", cognee, true},
		{"core/engine/factory.go", root + "/core/engine/native/sub", false},
		{"core/engine/sub/sample.go", root + "/core/engine/native/sub", true},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%02d/%s/%s", i, tc.rel, tc.imported), func(t *testing.T) {
			for _, syntax := range []struct {
				format string
				line   int
			}{
				{"import %q", 2}, {"import alias %q // trailing comment", 2},
				{"import (\n . %q // trailing comment\n)", 3}, {"import (\n _ /* alias comment */ %q\n)", 3},
			} {
				source := "package sample\n" + fmt.Sprintf(syntax.format, tc.imported) + "\n"
				var report guardReport
				report.analyzeGo(tc.rel, source, "", map[int]bool{syntax.line: true}, false)
				if len(report.Blocks) > 1 || guardHasBlock(report, "DG006", tc.rel, syntax.line) != tc.blocked {
					t.Fatalf("%s: blocks %+v, want blocked=%t", source, report.Blocks, tc.blocked)
				}
				if len(report.Audits) != 1 || !guardHasAudit(report, "new_import", tc.rel, syntax.line) {
					t.Fatalf("%s: audits %+v", source, report.Audits)
				}
			}
		})
	}
}

func TestDiffGuardImportParsingAndAddedLines(t *testing.T) {
	const rel = "kit/sample.go"
	source := "package sample\n" +
		"// import \"ignored\"\n" +
		"/*\nimport \"ignored\"\n*/\n" +
		"import (alias /* interleaved */ \"fmt\"; _ \"time\")\n" +
		"import `net/http`\n" +
		"import \"github.com/zwhu/memlane/\\x63ore\" // memlane:allow-guard(reviewed)\n" +
		"func run() { _ = `\nimport \"github.com/zwhu/memlane/internal\"\n` }\n"
	var report guardReport
	report.analyzeGo(rel, source, "", allGuardLines(source), false)
	if len(report.Blocks) != 1 || !guardHasBlock(report, "DG006", rel, 8) {
		t.Fatalf("blocks %+v", report.Blocks)
	}
	var lines []int
	for _, audit := range report.Audits {
		if audit.Kind == "new_import" {
			lines = append(lines, audit.Line)
		}
	}
	if !slices.Equal(lines, []int{6, 6, 7, 8}) || !guardHasAudit(report, "allow_guard", rel, 8) {
		t.Fatalf("audits %+v", report.Audits)
	}
	report = guardReport{}
	report.analyzeGo(rel, source, "", map[int]bool{7: true}, false)
	if len(report.Blocks) != 0 || len(report.Audits) != 1 {
		t.Fatalf("unchanged import affected: %+v", report)
	}
}

func TestDiffGuardPythonFreezeAndScope(t *testing.T) {
	root := devtoolRepo(t, map[string]string{"scripts/mod.py": "pass\n"})
	paths := []string{
		"app/new.py", "cmd/new.py", "core/new.py", "engine/new.py", "engines/new.py",
		"internal/new.py", "kit/new.py", "new.py", "scripts/test_mod.py", "web/new.py", "scripts/diff_guard.py",
		"scripts/hack.PY", "Mixed.Py",
	}
	for _, rel := range paths {
		writeDevtoolFixture(t, root, rel, "pass\n")
	}
	for _, opts := range []guardOptions{
		{},
		{AllowNewPy: []string{"*"}},
		{AllowNewPy: []string{"app/", "scripts/*.py", "web/", "cmd/new.py", "core/*"}},
	} {
		report := guardForTest(t, root, opts)
		if len(report.Blocks) != len(paths) {
			t.Fatalf("allow-new-py %v: blocks %+v", opts.AllowNewPy, report.Blocks)
		}
		for _, rel := range paths {
			if !guardHasBlock(report, "DG005", rel, 1) || guardHasAudit(report, "approved_new_py", rel, 1) {
				t.Errorf("allow-new-py %v: expected DG005 for %s", opts.AllowNewPy, rel)
			}
		}
	}
	report := guardForTest(t, root, guardOptions{Lock: []string{"scripts/test_mod.py", "web/"}, Allow: []string{"scripts/", "kit/*.py"}})
	for _, rel := range []string{"scripts/test_mod.py", "web/new.py", "new.py"} {
		if !guardHasBlock(report, "DG004", rel, 1) {
			t.Errorf("scope block missing: %s", rel)
		}
	}
	for _, rel := range []string{"kit/new.py", "scripts/diff_guard.py"} {
		if guardHasBlock(report, "DG004", rel, 1) {
			t.Errorf("scope rejected: %s", rel)
		}
	}
}

func TestDiffGuardGitWorktreeAndIndex(t *testing.T) {
	const changed = "core/sample space.go"
	const gone = "notes/deleted.md"
	const newFile = "internal/untracked space.go"
	root := devtoolRepo(t, map[string]string{
		changed: "package sample\nfunc f() { if err != nil {} }\n",
		gone:    "Baseline\n",
	})
	writeDevtoolFixture(t, root, changed, "package sample\nfunc f() { if err != nil {} }\nfunc g() {}\n")
	devtoolGit(t, root, "add", changed)
	writeDevtoolFixture(t, root, changed, "package sample\nfunc f() { if err != nil {} }\nfunc g() { if err != nil {} }\n")
	writeDevtoolFixture(t, root, newFile, "package sample\n// FIXME: revise\n")
	if err := os.Remove(filepath.Join(root, gone)); err != nil {
		t.Fatal(err)
	}
	work := guardForTest(t, root, guardOptions{BaseRef: "HEAD"})
	if !slices.Equal(work.ChangedFiles, []string{changed, newFile, gone}) || !guardHasBlock(work, "DG002", changed, 3) ||
		guardHasBlock(work, "DG002", changed, 2) || !guardHasBlock(work, "DG003", newFile, 2) {
		t.Fatalf("worktree %+v", work)
	}
	index := guardForTest(t, root, guardOptions{Staged: true})
	if !index.OK || !slices.Equal(index.ChangedFiles, []string{changed}) || !slices.Equal(index.ScannedTierAFiles, []string{changed}) {
		t.Fatalf("index %+v", index)
	}
	index = guardForTest(t, root, guardOptions{Staged: true, Lock: []string{changed}})
	if !guardHasBlock(index, "DG004", changed, 1) {
		t.Fatalf("locked index %+v", index)
	}
}

func TestDiffGuardProtectedPaths(t *testing.T) {
	for _, rel := range []string{"core/hooks/contract_test.go", "core/hooks/antigravity_contract_test.go", "core/engine/cognee/contract_test.go", "core/gateway/contract_regression_test.go", "core/gateway/acl_contract_regression_test.go", "app/gateway_wire_parity_test.go", "core/hooks/testdata/host/config.json"} {
		if !isProtectedContractPath(rel) {
			t.Errorf("unprotected %s", rel)
		}
	}
	for _, rel := range []string{"core/hooks/adapter_test.go", "core/gateway/hooks_inbox_test.go", "app/shell/layout_test.go", "core/hooks/contract.go"} {
		if isProtectedContractPath(rel) {
			t.Errorf("protected %s", rel)
		}
	}
}

func TestDiffGuardContractDeletionsAndRename(t *testing.T) {
	const retired = "core/engine/cognee/contract_test.go"
	const contract = "core/hooks/contract_test.go"
	const fixture = "core/hooks/testdata/host/config.json"
	const moved = "core/hooks/ordinary_test.go"
	root := devtoolRepo(t, map[string]string{retired: "package cognee\n", contract: "package hooks\n", fixture: "{}"})
	devtoolGit(t, root, "rm", retired, fixture)
	devtoolGit(t, root, "mv", contract, moved)
	for _, staged := range []bool{false, true} {
		report := guardForTest(t, root, guardOptions{Staged: staged})
		if !guardHasAudit(report, "retired_contract_deleted", retired, 1) || !guardHasBlock(report, "DG007", contract, 1) ||
			!guardHasBlock(report, "DG007", fixture, 1) || len(report.Blocks) != 2 {
			t.Fatalf("staged %t: %+v", staged, report)
		}
		report = guardForTest(t, root, guardOptions{Staged: staged, AllowContract: []string{"*"}})
		if !report.OK || !guardHasAudit(report, "approved_contract_change", contract, 1) || !guardHasAudit(report, "approved_contract_change", fixture, 1) {
			t.Fatalf("waived staged %t: %+v", staged, report)
		}
	}
}

func TestDiffGuardContractSkipsTagsAndRemovedTests(t *testing.T) {
	const rel = "core/gateway/acl_contract_regression_test.go"
	baseline := "package gateway\nimport \"testing\"\nfunc TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\n"
	root := devtoolRepo(t, map[string]string{rel: baseline})
	clean := baseline + "var sample = `\n//go:build never\n// +build never\nt.SkipNow()\n`\n"
	writeDevtoolFixture(t, root, rel, clean)
	if report := guardForTest(t, root, guardOptions{}); !report.OK {
		t.Fatalf("literal caused blocks: %+v", report.Blocks)
	}
	changed := `//go:build never
// +build never

package gateway
import "testing"
func TestA(t *testing.T) {
 t.Skip("disabled")
 t.Skipf("disabled")
 // memlane:allow-guard(platform constraint)
 t.SkipNow()
}
`
	writeDevtoolFixture(t, root, rel, changed)
	devtoolGit(t, root, "add", rel)
	writeDevtoolFixture(t, root, rel, clean)
	if report := guardForTest(t, root, guardOptions{}); !report.OK {
		t.Fatalf("clean worktree: %+v", report)
	}
	report := guardForTest(t, root, guardOptions{Staged: true})
	for _, line := range []int{1, 2, 4, 7, 8} {
		if !guardHasBlock(report, "DG007", rel, line) {
			t.Errorf("missing block on line %d: %+v", line, report.Blocks)
		}
	}
	if len(report.Blocks) != 5 || !guardHasAudit(report, "contract_skip_exempted", rel, 10) {
		t.Fatalf("report %+v", report)
	}
	report = guardForTest(t, root, guardOptions{Staged: true, AllowContract: []string{rel}})
	count := 0
	for _, a := range report.Audits {
		if a.Kind == "approved_contract_change" {
			count++
		}
	}
	if !report.OK || count != 6 {
		t.Fatalf("waived report %+v", report)
	}
}
